/*
Copyright 2026 The Scion Authors.
*/

package telemetry

// analytics_drainer.go runs in the long-lived sciontool pipeline and moves
// agent.usage events from the Hub outbox to Scion Hub usage ingest: it pins
// the hub ID from the hub's public /healthz (or capability probe), finalizes
// staging lines into ready lines, sends batches and periodic meter-health
// heartbeats in order with bounded backoff, and expires the occurrence index.
// It runs when Hub usage ingest is active; otherwise analytics is disabled
// (AnalyticsDisabledNoHubSink).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// AnalyticsDisabledNoHubSink is the analytics_disabled_reason when Hub usage
// ingest is not active (e.g., capability probe returned negative or Hub is
// unconfigured). Analytics events are then neither written nor sent.
const AnalyticsDisabledNoHubSink = telemetrycontract.AnalyticsDisabledNoHubSink

const (
	analyticsBackoffMin       = time.Second
	analyticsBackoffMax       = 5 * time.Minute
	analyticsIndexExpiryEvery = 10 * time.Minute
	analyticsHubIDTimeout     = 5 * time.Second
	// analyticsRelocationConfirm debounces a hub ID that differs from the
	// pin: it is recorded as a relocation only when a resolution at least
	// this long after the first sighting agrees (false-positive
	// mitigation for transient misroutes, not an identity proof).
	analyticsRelocationConfirm = 5 * time.Minute
	// analyticsSendTimeout bounds one send so a stalled RPC cannot hold
	// the drain loop until Stop.
	analyticsSendTimeout = 30 * time.Second
	// analyticsStopBudget caps the final drain at shutdown; it also never
	// takes more than half of the caller's remaining budget, so the
	// exporter flush that follows keeps its share.
	analyticsStopBudget = 5 * time.Second
	// Within the Hub's final-drain budget, reserve a bounded slice for the
	// terminal meter-health heartbeat (final_state=final|incomplete) so a slow
	// batch drain cannot starve the final heartbeat that closes meter_health.
	analyticsHubFinalHeartbeatShareDivisor = 4
	analyticsHubFinalHeartbeatMinBudget    = 250 * time.Millisecond
	analyticsHubFinalHeartbeatMaxBudget    = 1 * time.Second
)

// HubIDResolver returns the hub's own ID, or an error if it cannot be
// determined now.
type HubIDResolver func(ctx context.Context) (string, error)

// NewHealthzHubIDResolver resolves the hub ID from the hub's public
// GET <endpoint>/healthz: the top-level hub_id of a hub server, or hub.hub_id
// of a combined web server's composite response. It never sends
// credentials.
func NewHealthzHubIDResolver(endpoint string, client *http.Client) HubIDResolver {
	if client == nil {
		client = &http.Client{Timeout: analyticsHubIDTimeout}
	}
	return func(ctx context.Context) (string, error) {
		if endpoint == "" {
			return "", errors.New("hub endpoint is not configured")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(endpoint, "/")+"/healthz", nil)
		if err != nil {
			return "", err
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", err
		}
		// A degraded/unhealthy hub still reports its identity, so the
		// status code is not required to be 200 as long as the body names
		// the hub.
		var health struct {
			HubID string `json:"hub_id"`
			Hub   *struct {
				HubID string `json:"hub_id"`
			} `json:"hub"`
		}
		if err := json.Unmarshal(body, &health); err != nil {
			return "", fmt.Errorf("hub /healthz returned HTTP %d without a JSON body", resp.StatusCode)
		}
		id := health.HubID
		if id == "" && health.Hub != nil {
			id = health.Hub.HubID
		}
		if strings.TrimSpace(id) == "" {
			return "", fmt.Errorf("hub /healthz (HTTP %d) does not report hub_id", resp.StatusCode)
		}
		return strings.TrimSpace(id), nil
	}
}

// AnalyticsDrainer periodically finalizes and sends Hub outbox events and
// meter-health heartbeats.
type AnalyticsDrainer struct {
	hubOutbox         *AnalyticsOutbox
	hubSink           *HubUsageSink
	batchSend         AnalyticsBatchSendFunc
	resolve           HubIDResolver
	heartbeatInterval time.Duration
	lastHubContact    time.Time
	onHubRevoked      func()

	interval time.Duration
	now      func() time.Time

	mu            sync.Mutex
	hubBackoff    time.Duration
	hubRetryAfter time.Time
	hubRevoked    bool
	lastHubDrain  time.Time
	lastExpiry    time.Time

	// resolveBackoff/resolveAfter pace hub ID resolution while unresolved
	// (drainer goroutine only).
	resolveBackoff time.Duration
	resolveAfter   time.Time
	// resolved is set once this process resolved the hub ID and passed it
	// to PinHubID (drainer goroutine only). hubMu guards verifiedHub (the
	// resolution, when it equals the pin: this process's finalize
	// authorization) and observedHub (the resolution, whatever the pin).
	resolved bool
	// candidate/candidateSince track an unconfirmed mismatch: a resolution
	// differing from the pin is recorded as a relocation only when a later
	// resolution, at least analyticsRelocationConfirm after the first,
	// agrees; a resolution equal to the pin in between clears it.
	candidate      string
	candidateSince time.Time
	// lastFinalizeWarn rate-limits the unexpected-finalize-failure warning
	// (drainer goroutine only).
	lastFinalizeWarn time.Time
	hubMu            sync.Mutex
	verifiedHub      string
	observedHub      string

	cancel context.CancelFunc
	done   chan struct{}
}

// NewHubAnalyticsDrainer builds a drainer that ships finalized usage batches
// and periodic empty meter-health heartbeats to the Scion Hub from hubOutbox
// via sink. With a nil resolve the drainer never verifies a hub, so it
// finalizes nothing (provisional lines are held); already-final ready lines
// still drain.
func NewHubAnalyticsDrainer(hubOutbox *AnalyticsOutbox, sink *HubUsageSink, resolve HubIDResolver) *AnalyticsDrainer {
	if sink == nil {
		return nil
	}
	if hubOutbox == nil {
		hubOutbox = sink.outbox
	}
	return newHubAnalyticsDrainerWithSend(hubOutbox, sink, sink.SendBatch, resolve)
}

func newHubAnalyticsDrainerWithSend(hubOutbox *AnalyticsOutbox, sink *HubUsageSink, batchSend AnalyticsBatchSendFunc, resolve HubIDResolver) *AnalyticsDrainer {
	hubOutbox.markHubActive()
	bounded := func(ctx context.Context, lines [][]byte) (BatchSendOutcome, error) {
		sctx, cancel := context.WithTimeout(ctx, analyticsSendTimeout)
		defer cancel()
		return batchSend(sctx, lines)
	}
	return &AnalyticsDrainer{
		hubOutbox:         hubOutbox,
		hubSink:           sink,
		batchSend:         bounded,
		resolve:           resolve,
		interval:          sink.cfg.drainInterval(),
		heartbeatInterval: sink.cfg.heartbeatInterval(),
		now:               time.Now,
	}
}

// HubOutbox returns the Hub usage outbox managed by this drainer, or nil when
// the Hub sink is not active.
func (d *AnalyticsDrainer) HubOutbox() *AnalyticsOutbox {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hubOutbox
}

// ObservedHubID returns the hub ID this process resolved, whatever the
// outbox pin says, or "" before the first successful resolution. It is
// process-fixed: the drainer resolves once per process and never replaces
// the value (a later hub change in a live process is not a supported path
// and is not re-resolved). It is published only after PinHubID returned,
// i.e. after the pin comparison and any relocated/hub_mismatch write
// completed under the outbox lock, so a LedgerSnapshot taken after a
// non-empty read sees the relocation marker if one was written.
func (d *AnalyticsDrainer) ObservedHubID() string {
	if d == nil {
		return ""
	}
	d.hubMu.Lock()
	defer d.hubMu.Unlock()
	return d.observedHub
}

// VerifiedHubID returns this process's usage finalize authorization: the
// resolved hub ID when it equals the outbox pin, else "" (unresolved, or
// relocated: it is never set on a mismatch). Published under the same rule
// as ObservedHubID. finalize still re-checks the persisted relocation
// marker under the outbox lock.
func (d *AnalyticsDrainer) VerifiedHubID() string {
	if d == nil {
		return ""
	}
	d.hubMu.Lock()
	defer d.hubMu.Unlock()
	return d.verifiedHub
}

// Start runs the drain loop in a goroutine until Stop.
func (d *AnalyticsDrainer) Start(ctx context.Context) {
	if d == nil {
		return
	}
	ctx, d.cancel = context.WithCancel(ctx)
	d.done = make(chan struct{})
	go func() {
		defer close(d.done)
		ticker := time.NewTicker(d.interval)
		defer ticker.Stop()
		for {
			d.RunOnce(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// Stop ends the loop, then makes one final bounded drain attempt within
// ctx (graceful stop). Events still pending stay in the outbox.
//
// Delivery is at-least-once: canceling the loop context may abort an
// in-flight HTTP POST whose outcome is unknown to the client, leaving the
// outbox cursor unadvanced so the final drain replays the same ready line
// with its immutable event_id. The Hub usage ingest endpoint deduplicates
// replays by (hub_id, event_id).
func (d *AnalyticsDrainer) Stop(ctx context.Context) {
	if d == nil {
		return
	}
	if d.cancel != nil {
		d.cancel()
		<-d.done
	}
	d.mu.Lock()
	d.hubRetryAfter = time.Time{} // the final attempt ignores backoff
	d.mu.Unlock()
	d.runOnce(ctx, true)
}

// RunOnce performs one drain step: resolve the hub ID once per process
// (pinning it, verifying it against the pin, or recording a relocation),
// finalize if verified, send (unless backing off), and occasionally expire
// the index. It returns the number of lines sent.
func (d *AnalyticsDrainer) RunOnce(ctx context.Context) int {
	if d == nil {
		return 0
	}
	return d.runOnce(ctx, false)
}

// runOnce is RunOnce; final (the stop pass) skips index expiry so the pass
// stays within the stop budget.
func (d *AnalyticsDrainer) runOnce(ctx context.Context, final bool) int {
	if ctx.Err() != nil {
		return 0
	}
	// Resolve once per process, even when a pin is on disk: provisional
	// lines are finalized only under a hub this process verified, and a
	// home now under a different hub is recorded as relocated once a
	// later resolution confirms it (see analyticsRelocationConfirm).
	hubOutbox := d.HubOutbox()
	if !d.resolved && d.resolve != nil && hubOutbox != nil && !d.now().Before(d.resolveAfter) {
		rctx, cancel := context.WithTimeout(ctx, analyticsHubIDTimeout)
		id, err := d.resolve(rctx)
		cancel()
		pinned := ""
		if err == nil {
			pinned, err = hubOutbox.PinHubID(id)
		}
		confirmed := err == nil && pinned == id
		relocated := false
		var parkedCount int64
		if err == nil && pinned != id {
			switch {
			case d.candidate != id:
				// First sighting (or a different hub): wait for agreement.
				d.candidate, d.candidateSince = id, d.now()
				d.resolveAfter = d.candidateSince.Add(analyticsRelocationConfirm)
				log.Debug("Analytics drainer: hub %q differs from the pinned hub %q; confirming", id, pinned)
			case d.now().Before(d.candidateSince.Add(analyticsRelocationConfirm)):
				d.resolveAfter = d.candidateSince.Add(analyticsRelocationConfirm)
			default:
				parkedCount, err = hubOutbox.relocateToHub(id)
				confirmed = err == nil
				relocated = err == nil
			}
		}
		switch {
		case err != nil:
			// Back off like sends do (1 s .. 5 min), so an agent whose hub
			// never reports hub_id does not poll /healthz every interval.
			if d.resolveBackoff == 0 {
				d.resolveBackoff = analyticsBackoffMin
			} else if d.resolveBackoff *= 2; d.resolveBackoff > analyticsBackoffMax {
				d.resolveBackoff = analyticsBackoffMax
			}
			d.resolveAfter = d.now().Add(d.resolveBackoff)
			log.Debug("Analytics drainer: hub ID not resolved yet (retry in %s): %v", d.resolveBackoff, err)
		case !confirmed:
			// Unconfirmed mismatch: nothing published, finalize held; the
			// next resolution is scheduled above.
		default:
			d.resolveBackoff, d.resolveAfter = 0, time.Time{}
			d.candidate, d.candidateSince = "", time.Time{}
			d.resolved = true
			d.hubMu.Lock()
			d.observedHub = id
			d.verifiedHub = id
			d.hubMu.Unlock()
			if relocated {
				log.Warn("Analytics outbox relocated from hub %q to %q: parked %d pending event(s) and started new reporting period", pinned, id, parkedCount)
			}
		}
	}

	if verified := d.VerifiedHubID(); verified != "" && hubOutbox != nil && !d.HubRevoked() {
		// Re-checked under the outbox lock (another process may have
		// recorded a relocation since this one verified).
		if _, err := hubOutbox.finalize(ctx, verified); err != nil {
			switch {
			case errors.Is(err, ErrAnalyticsOutboxRelocated), errors.Is(err, ErrAnalyticsHubNotVerified), ctx.Err() != nil:
				log.Debug("Analytics drainer: finalize: %v", err)
			default:
				// Unexpected: finalize (rotation or commit) failed (counted
				// in FinalizeFailures); warn at most every
				// analyticsBackoffMax.
				hubOutbox.finalizeFailures.Add(1)
				if now := d.now(); d.lastFinalizeWarn.IsZero() || now.Sub(d.lastFinalizeWarn) >= analyticsBackoffMax {
					d.lastFinalizeWarn = now
					log.Warn("Analytics drainer: finalize failed; provisional usage stays held: %v", err)
				}
			}
		}
	}

	sent := 0
	if hubOutbox != nil && d.hubSink != nil {
		d.mu.Lock()
		revoked := d.hubRevoked
		hubWaiting := d.now().Before(d.hubRetryAfter)
		onRevoked := d.onHubRevoked
		d.mu.Unlock()
		if !revoked {
			var hubBudget time.Duration
			if final {
				hubBudget = hubFinalPhaseBudget(ctx)
			}

			var hubDrainErr error
			hubSent := 0
			revokeHub := func() {
				log.Warn("Analytics drainer: Hub usage ingest returned 404 (capability revoked); disabling Hub sink")
				hubOutbox.clearHubActive()
				if onRevoked != nil {
					onRevoked()
				}
				d.mu.Lock()
				d.hubRevoked = true
				d.hubBackoff, d.hubRetryAfter = 0, time.Time{}
				d.mu.Unlock()
			}
			// When a hub resolver is configured, wait until the current hub is
			// verified before draining the Hub outbox, so pre-move ready events
			// from an old hub are never sent to the new hub during the
			// confirmation window.
			verifiedForHub := d.VerifiedHubID()
			hubPinReady := d.resolve == nil || verifiedForHub != ""
			if !hubWaiting && hubPinReady {
				drainCtx := ctx
				var drainCancel context.CancelFunc
				if final && hubBudget > 0 {
					hbReserve := hubFinalHeartbeatReserve(hubBudget)
					drainBudget := hubBudget - hbReserve
					if drainBudget <= 0 {
						drainBudget = hubBudget / 2
					}
					drainCtx, drainCancel = context.WithTimeout(ctx, drainBudget)
				}
				var parkErr error
				if verifiedForHub != "" && hubOutbox.hasParkedForHub(verifiedForHub) {
					var parkSent int
					parkSent, parkErr = hubOutbox.drainParkedBatchForHub(drainCtx, verifiedForHub, d.hubSink.cfg.maxBatchEvents(), d.hubSink.EffectiveMaxBatchBytes(), d.batchSend)
					hubSent += parkSent
				}
				if errors.Is(parkErr, ErrUsageIngestRevoked) {
					hubDrainErr = parkErr
				} else {
					activeSent, activeErr := hubOutbox.DrainBatch(drainCtx, d.hubSink.cfg.maxBatchEvents(), d.hubSink.EffectiveMaxBatchBytes(), d.batchSend)
					hubSent += activeSent
					if errors.Is(activeErr, ErrUsageIngestRevoked) {
						hubDrainErr = activeErr
					} else {
						hubDrainErr = errors.Join(parkErr, activeErr)
					}
				}
				if drainCancel != nil {
					drainCancel()
				}
				sent += hubSent
				if errors.Is(hubDrainErr, ErrUsageIngestRevoked) {
					revokeHub()
					revoked = true
				} else {
					d.mu.Lock()
					if hubDrainErr != nil && drainCtx.Err() == nil && ctx.Err() == nil {
						if d.hubBackoff == 0 {
							d.hubBackoff = analyticsBackoffMin
						} else if d.hubBackoff *= 2; d.hubBackoff > analyticsBackoffMax {
							d.hubBackoff = analyticsBackoffMax
						}
						d.hubRetryAfter = d.now().Add(d.hubBackoff)
						log.Debug("Analytics drainer: hub send failed, retrying in %s: %v", d.hubBackoff, hubDrainErr)
					} else if hubDrainErr == nil {
						d.hubBackoff, d.hubRetryAfter = 0, time.Time{}
						if hubSent > 0 {
							now := d.now()
							d.lastHubContact = now
							d.lastHubDrain = now
						}
					}
					d.mu.Unlock()
				}
			}

			if !revoked && ctx.Err() == nil {
				if final {
					finalState := telemetrycontract.MeterFinalStateFinal
					if hubDrainErr != nil {
						finalState = telemetrycontract.MeterFinalStateIncomplete
					} else if pending, _, perr := hubOutbox.pendingBytes(); perr != nil || pending > 0 {
						finalState = telemetrycontract.MeterFinalStateIncomplete
					}
					hctx, cancel := context.WithTimeout(ctx, analyticsSendTimeout)
					if herr := d.hubSink.SendHeartbeat(hctx, finalState); herr != nil {
						log.Debug("Analytics drainer: final heartbeat failed: %v", herr)
					}
					cancel()
				} else if !hubWaiting && hubDrainErr == nil && d.heartbeatInterval > 0 {
					d.mu.Lock()
					due := d.lastHubContact.IsZero() || d.now().Sub(d.lastHubContact) >= d.heartbeatInterval
					d.mu.Unlock()
					if due {
						hctx, cancel := context.WithTimeout(ctx, analyticsSendTimeout)
						herr := d.hubSink.SendHeartbeat(hctx, "")
						cancel()
						if errors.Is(herr, ErrUsageIngestRevoked) {
							revokeHub()
						} else {
							d.mu.Lock()
							if herr != nil && ctx.Err() == nil {
								if d.hubBackoff == 0 {
									d.hubBackoff = analyticsBackoffMin
								} else if d.hubBackoff *= 2; d.hubBackoff > analyticsBackoffMax {
									d.hubBackoff = analyticsBackoffMax
								}
								d.hubRetryAfter = d.now().Add(d.hubBackoff)
								log.Debug("Analytics drainer: heartbeat failed, retrying in %s: %v", d.hubBackoff, herr)
							} else if herr == nil {
								d.hubBackoff, d.hubRetryAfter = 0, time.Time{}
								d.lastHubContact = d.now()
							}
							d.mu.Unlock()
						}
					}
				}
			}
		}
	}

	if !final && ctx.Err() == nil && hubOutbox != nil && d.now().Sub(d.lastExpiry) >= analyticsIndexExpiryEvery {
		if _, err := hubOutbox.ExpireIndex(); err == nil {
			d.lastExpiry = d.now()
		}
	}
	return sent
}

// HubRevoked reports whether the Hub usage sink was disabled mid-run after
// receiving HTTP 404 (capability revoked).
func (d *AnalyticsDrainer) HubRevoked() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hubRevoked
}

// Backoff reports the Hub sink's current retry backoff (zero when healthy).
func (d *AnalyticsDrainer) Backoff() time.Duration {
	return d.HubBackoff()
}

// HubBackoff reports the Hub usage sink's current retry backoff (zero when healthy).
func (d *AnalyticsDrainer) HubBackoff() time.Duration {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hubBackoff
}

// LastHubDrain reports the timestamp of the last successful non-empty batch
// drain to the Hub, or the zero time if no batch has drained yet.
func (d *AnalyticsDrainer) LastHubDrain() time.Time {
	if d == nil {
		return time.Time{}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastHubDrain
}

// HubState reports the Hub usage sink's current operational state ("active",
// "degraded", or "revoked"), or "" when the Hub sink is not configured.
func (d *AnalyticsDrainer) HubState() string {
	if d == nil {
		return ""
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hubRevoked {
		return telemetrycontract.HubAnalyticsStateRevoked
	}
	if d.hubSink == nil {
		return ""
	}
	if d.hubBackoff > 0 {
		return telemetrycontract.HubAnalyticsStateDegraded
	}
	return telemetrycontract.HubAnalyticsStateActive
}

// hubFinalPhaseBudget returns the shutdown budget allocated to the Hub sink's
// final pass (batch drain + terminal heartbeat).
func hubFinalPhaseBudget(ctx context.Context) time.Duration {
	remaining := analyticsStopBudget
	if dl, ok := ctx.Deadline(); ok {
		remaining = time.Until(dl)
	}
	if remaining <= 0 {
		return 0
	}
	return remaining
}

// hubFinalHeartbeatReserve returns the portion of hubBudget reserved for the
// terminal meter-health heartbeat so a slow batch drain cannot starve it.
func hubFinalHeartbeatReserve(hubBudget time.Duration) time.Duration {
	reserve := hubBudget / analyticsHubFinalHeartbeatShareDivisor
	if reserve < analyticsHubFinalHeartbeatMinBudget {
		reserve = analyticsHubFinalHeartbeatMinBudget
	}
	if reserve > analyticsHubFinalHeartbeatMaxBudget {
		reserve = analyticsHubFinalHeartbeatMaxBudget
	}
	return reserve
}

// analyticsHubEndpoint is the hub endpoint sciontool uses, from the agent
// environment.
func analyticsHubEndpoint() string {
	for _, key := range []string{"SCION_HUB_ENDPOINT", "SCION_HUB_URL"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

// analyticsState is the pipeline's analytics wiring: the Hub outbox, the
// native producer handed to the UsageDeriver, and the drainer. Its zero
// value is "disabled"; only start enables it.
type analyticsState struct {
	native         *UsageAnalytics
	sqliteNative   *UsageAnalytics
	drainer        *AnalyticsDrainer
	disabledReason string
	// send counts drainer send retries for local diagnostics.
	send            *countingSend
	hubOutboxFailed bool

	// agentHome, hubOutboxDir and owner locate the Hub outbox and tailer state
	// under the AGENT home and name their owner (Pipeline.SetAnalyticsOutbox);
	// resolver overrides the hub ID resolver (tests).
	agentHome         string
	hubOutboxDir      string
	owner             *OutboxOwner
	resolver          HubIDResolver
	hubSinkCfg        *HubUsageSinkConfig
	supportedSignals  func() []string
	schemaDrift       func() bool
	onSuppressChanged func(bool)
	isSuppressed      func() bool
}

// SetHubUsageSink configures the pipeline's analytics outbox to drain usage
// batches and meter-health heartbeats to the Scion Hub. Must be called before
// Start.
func (p *Pipeline) SetHubUsageSink(cfg HubUsageSinkConfig) {
	if p == nil || cfg.Post == nil {
		return
	}
	c := cfg
	p.analytics.hubSinkCfg = &c
}

// SetAnalyticsOutbox points the pipeline's analytics outbox at the agent
// home and names the agent user that must own it. sciontool init calls it
// before Start: init runs as root with HOME=/root, while hook processes run
// as the agent user with HOME=<agent home>, so the outbox must be resolved
// from the agent home explicitly and its files chowned to the agent user.
func (p *Pipeline) SetAnalyticsOutbox(agentHome string, uid, gid int) {
	if p == nil {
		return
	}
	p.analytics.agentHome = agentHome
	p.analytics.hubOutboxDir = HubAnalyticsOutboxDirFor(agentHome)
	p.analytics.owner = &OutboxOwner{UID: uid, GID: gid}
}

// SetHubIDResolver configures the hub ID resolver used by the analytics
// drainer. When unset, it falls back to the HubID from the capability probe
// or NewHealthzHubIDResolver.
func (p *Pipeline) SetHubIDResolver(resolve HubIDResolver) {
	if p == nil {
		return
	}
	p.analytics.resolver = resolve
}

// AnalyticsOutboxDir returns the outbox directory the pipeline uses (for
// diagnostics), or "".
func (p *Pipeline) AnalyticsOutboxDir() string {
	if p == nil {
		return ""
	}
	return p.analytics.native.Dir() // nil-safe; the evidence dir when failed
}

func (a *analyticsState) resolvedHubDir() string {
	if a.hubOutboxDir != "" {
		return a.hubOutboxDir
	}
	// Not set by init (tests, or a pipeline run as the agent user):
	// this process's own home.
	home, _ := os.UserHomeDir()
	return HubAnalyticsOutboxDirFor(home)
}

// start enables analytics when the Hub usage sink is active. Any failure
// leaves analytics disabled with a reason; it never fails the pipeline.
func (a *analyticsState) start(ctx context.Context) {
	if a.drainer != nil {
		return
	}
	hubDir := a.resolvedHubDir()
	if a.hubSinkCfg == nil {
		// Clear any stale active marker from an earlier run without creating
		// the Hub outbox directory.
		ClearHubOutboxActive(hubDir)
		a.disabledReason = AnalyticsDisabledNoHubSink
		return
	}
	a.startDrainer(ctx, hubDir)
}

func (a *analyticsState) startDrainer(ctx context.Context, hubDir string) {
	onSuppressChanged := a.onSuppressChanged
	setSuppress := func(v bool) {
		if onSuppressChanged != nil {
			onSuppressChanged(v)
		}
	}
	resolver := a.resolver
	if resolver == nil && a.hubSinkCfg != nil && a.hubSinkCfg.HubID != "" {
		hubID := a.hubSinkCfg.HubID
		resolver = func(context.Context) (string, error) { return hubID, nil }
	}
	if resolver == nil {
		resolver = NewHealthzHubIDResolver(analyticsHubEndpoint(), nil)
	}

	hubOutbox, err := openAnalyticsOutboxTolerant(hubDir, a.owner)
	if err != nil {
		a.hubOutboxFailed = true
		a.disabledReason = telemetrycontract.AnalyticsDisabledOutboxUnavailable
		a.native = newFailedUsageAnalytics(hubDir, a.owner, err, telemetrycontract.UsageSourceNative)
		log.Error("Usage analytics disabled: %v", err)
		return
	}
	a.hubOutboxFailed = false
	cfg := *a.hubSinkCfg
	if cfg.SupportedSignals == nil && a.supportedSignals != nil {
		cfg.SupportedSignals = a.supportedSignals
	}
	if cfg.SchemaDriftDetected == nil && a.schemaDrift != nil {
		cfg.SchemaDriftDetected = a.schemaDrift
	}
	applySuppress := func(v bool) {
		setSuppress(v)
		hubOutbox.setHubSuppress(v)
	}
	cfg.OnSuppressChanged = applySuppress
	if cfg.IsSuppressed == nil && a.isSuppressed != nil {
		cfg.IsSuppressed = a.isSuppressed
	}
	sink := NewHubUsageSink(hubOutbox, cfg)
	a.native = NewUsageAnalytics(hubOutbox, telemetrycontract.UsageSourceNative)
	a.native.setRunAndActivity(cfg.RunID, sink.NoteActivity)
	a.native.setDirectOTelSuppressedFn(a.isSuppressed)
	a.sqliteNative = NewUsageAnalytics(hubOutbox, telemetrycontract.UsageSourceSQLiteNative)
	a.sqliteNative.setRunAndActivity(cfg.RunID, sink.NoteActivity)
	a.sqliteNative.setDirectOTelSuppressedFn(a.isSuppressed)
	a.send = newCountingBatchSend(sink.SendBatch)
	a.drainer = newHubAnalyticsDrainerWithSend(hubOutbox, sink, a.send.SendBatch, resolver)
	applySuppress(cfg.SuppressDirectOTel)
	native := a.native
	sqliteNative := a.sqliteNative
	a.drainer.onHubRevoked = func() {
		applySuppress(false)
		native.detach()
		sqliteNative.detach()
	}
	a.drainer.Start(ctx)
	a.disabledReason = ""
}

// stop ends the drainer after one final drain bounded by its own sub-deadline:
// at most analyticsStopBudget and at most half of ctx's remaining time, so the
// exporter shutdown that follows keeps its share.
func (a *analyticsState) stop(ctx context.Context) {
	if a.drainer == nil {
		return
	}
	budget := analyticsStopBudget
	if dl, ok := ctx.Deadline(); ok {
		if half := time.Until(dl) / 2; half < budget {
			budget = half
		}
	}
	if budget < 0 {
		budget = 0
	}
	sctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	a.drainer.Stop(sctx)
	a.drainer = nil
}

// AnalyticsLedger returns the analytics outbox's on-disk ledger snapshot and
// in-process counters; ok is false when analytics is disabled.
func (p *Pipeline) AnalyticsLedger() (disk OutboxLedger, mem AnalyticsOutboxStats, ok bool, err error) {
	if p == nil || p.analytics.native == nil {
		return OutboxLedger{}, AnalyticsOutboxStats{}, false, nil
	}
	o := p.analytics.native.Outbox()
	if o == nil {
		return OutboxLedger{}, AnalyticsOutboxStats{}, false, nil
	}
	disk, err = o.LedgerSnapshot()
	return disk, o.MemoryStats(), true, err
}

// HubAnalyticsLedger returns the Hub usage outbox's on-disk ledger snapshot
// and in-process counters; ok is false when the Hub sink is not active.
func (p *Pipeline) HubAnalyticsLedger() (disk OutboxLedger, mem AnalyticsOutboxStats, ok bool, err error) {
	if p == nil || p.analytics.drainer == nil {
		return OutboxLedger{}, AnalyticsOutboxStats{}, false, nil
	}
	o := p.analytics.drainer.HubOutbox()
	if o == nil {
		return OutboxLedger{}, AnalyticsOutboxStats{}, false, nil
	}
	disk, err = o.LedgerSnapshot()
	return disk, o.MemoryStats(), true, err
}
