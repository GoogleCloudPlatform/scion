/*
Copyright 2026 The Scion Authors.
*/

package telemetry

// health.go holds in-process usage-source capability metadata and local
// analytics diagnostic snapshots used by diagnostics.go and Hub meter_health
// heartbeats (supported_signals, schema_drift). Container-direct
// telemetry.health Cloud Logging export has been retired (Tokenomics P10.1).

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// UsageSourceSelection is the usage-source decision as the pipeline knows
// it. It is computed from the process environment (which wins when the key
// is present) and the provisioner's env overlay, reported by init through
// Pipeline.SettleUsageSource.
type UsageSourceSelection struct {
	Settled      bool
	Source       string // effective SCION_USAGE_SOURCE value, may be "" or unrecognized
	Origin       string // telemetrycontract.UsageSourceOrigin*
	NativePolicy string // "enabled", "disabled", "metering", or "" (overlay marker)
}

// resolveUsageSelection applies the runtime-env precedence rule of
// Pipeline.ActivateUsageSource: a SCION_USAGE_SOURCE key in the process
// environment wins even when empty; otherwise the overlay's value; else
// unset.
func resolveUsageSelection(lookupEnv func(string) (string, bool), overlay map[string]string, nativePolicy string) UsageSourceSelection {
	sel := UsageSourceSelection{Settled: true, NativePolicy: nativePolicy, Origin: telemetrycontract.UsageSourceOriginUnset}
	if v, ok := lookupEnv("SCION_USAGE_SOURCE"); ok {
		sel.Source, sel.Origin = v, telemetrycontract.UsageSourceOriginRuntimeEnv
	} else if v, ok := overlay["SCION_USAGE_SOURCE"]; ok {
		sel.Source, sel.Origin = v, telemetrycontract.UsageSourceOriginOverlay
	}
	return sel
}

// usageCapabilityTable is the static capability table from adapter evidence at
// this revision: what the adapter CAN report, not what a given record did.
var usageCapabilityTable = map[string]struct {
	caps        []string
	granularity string
}{
	"native/claude": {[]string{"calls", "input", "output", "cache_read", "cache_write", "reported_cost"}, telemetrycontract.UsageGranularityRequest},
	"native/codex":  {[]string{"calls", "input", "output", "cache_read", "cache_write", "reasoning"}, telemetrycontract.UsageGranularityRequest},
	"native/gemini-cli": {
		[]string{"calls", "input", "output", "cache_read", "reasoning"}, telemetrycontract.UsageGranularityRequest,
	},
	"native/copilot":            {[]string{"calls", "input", "output", "cache_read", "cache_write"}, telemetrycontract.UsageGranularityInterval},
	"native/antigravity":        {[]string{"calls", "input", "output", "cache_read", "cache_write", "reasoning"}, telemetrycontract.UsageGranularityRequest},
	"hooks/antigravity":         {[]string{"calls"}, telemetrycontract.UsageGranularityInvocation},
	"sqlite_native/antigravity": {[]string{"calls", "input", "output", "cache_read", "cache_write", "reasoning"}, telemetrycontract.UsageGranularityRequest},
}

// countingSend wraps the analytics batch send function and counts retries: a
// send of the same first line as the immediately preceding failed send.
type countingSend struct {
	batchSend AnalyticsBatchSendFunc

	mu         sync.Mutex
	lastFailed [sha256.Size]byte
	hasFailed  bool
	retries    atomic.Int64
}

func newCountingBatchSend(send AnalyticsBatchSendFunc) *countingSend {
	return &countingSend{batchSend: send}
}

// SendBatch implements AnalyticsBatchSendFunc, counting batch retries by
// hashing the first line of each batch.
func (c *countingSend) SendBatch(ctx context.Context, lines [][]byte) (BatchSendOutcome, error) {
	var sum [sha256.Size]byte
	if len(lines) > 0 {
		sum = sha256.Sum256(lines[0])
		c.mu.Lock()
		if c.hasFailed && sum == c.lastFailed {
			c.retries.Add(1)
		}
		c.mu.Unlock()
	}
	out, err := c.batchSend(ctx, lines)
	if len(lines) > 0 {
		c.mu.Lock()
		c.hasFailed, c.lastFailed = err != nil, sum
		c.mu.Unlock()
	}
	return out, err
}

// Retries returns the retry count. Safe on nil.
func (c *countingSend) Retries() int64 {
	if c == nil {
		return 0
	}
	return c.retries.Load()
}

// healthState holds the settled usage-source selection and analytics handles
// read by local diagnostics and Hub meter_health heartbeats.
type healthState struct {
	mu               sync.Mutex
	selection        UsageSourceSelection
	analyticsHandles analyticsHandles
}

// analyticsHandles are the analytics objects local diagnostics read,
// captured once at start so later lifecycle changes cannot race them.
type analyticsHandles struct {
	native          *UsageAnalytics
	drainer         *AnalyticsDrainer
	send            *countingSend
	disabledReason  string
	hubOutboxFailed bool
}

// counters builds the analytics fields from the outbox's typed accessors only:
// MemoryStats (in-memory atomics) and LedgerSnapshot (every disk value read
// once under the outbox lock). A LedgerSnapshot error, including a lock
// timeout, sets StatsFailed: the disk-derived fields are then omitted.
func (h analyticsHandles) counters(now time.Time) telemetrycontract.HealthAnalyticsCounters {
	outbox := h.native.Outbox()
	if outbox == nil {
		return telemetrycontract.HealthAnalyticsCounters{StatsFailed: true, DroppedNoIdentity: h.native.DroppedNoIdentity(), Invalid: h.native.Invalid()}
	}
	s := outbox.MemoryStats()
	observed, verifiedBefore := h.drainer.ObservedHubID(), h.drainer.VerifiedHubID()
	ledger, err := outbox.LedgerSnapshot()
	c := telemetrycontract.HealthAnalyticsCounters{
		Appended:          s.Appended,
		CertainDuplicates: s.CertainDuplicates,
		Overflow:          s.Overflow,
		AppendFailed:      s.AppendFailed,
		DroppedNoIdentity: h.native.DroppedNoIdentity(),
		Finalized:         s.Finalized,
		Delivered:         s.Delivered,
		SendFailures:      s.SendFailures,
		SendRetries:       h.send.Retries(),
		Torn:              s.Torn,
		HubIDMismatch:     s.HubIDMismatch,
		Conflicts:         s.Conflicts,
		Quarantined:       s.Quarantined,
		DeadLetters:       s.DeadLetters,
		SyncUncertain:     s.SyncUncertain,
		CorruptIntents:    s.CorruptIntents,
		Invalid:           h.native.Invalid(),
		Unresolved:        s.Unresolved,
		InvalidLines:      s.InvalidLines,
		CommitDeferred:    s.CommitDeferred,
		StatsFailed:       err != nil,
	}
	if h.drainer != nil {
		c.RetryBackoffMs = h.drainer.Backoff().Milliseconds()
	}
	if err != nil {
		return c
	}
	c.OverflowTotal, c.OversizeTotal = ledger.OverflowTotal, ledger.OversizeTotal
	c.AppendFailedTotal, c.DeadLettersTotal = ledger.AppendFailedTotal, ledger.DeadLettersTotal
	c.SyncUncertainTotal, c.CommitDeferredTotal = ledger.SyncUncertainTotal, ledger.CommitDeferredTotal
	c.Held = ledger.Held
	c.PendingBytes, c.RetainedBytes = ledger.PendingBytes, ledger.RetainedBytes
	c.ProducerEpoch, c.ProducerSeqLast = ledger.Epoch, ledger.LastSeq
	c.Outbox = outboxSubject(ledger, observed, verifiedBefore, h.drainer.VerifiedHubID())
	if ledger.PendingBytes > 0 && !ledger.OldestPending.IsZero() {
		age := now.Sub(ledger.OldestPending).Milliseconds()
		if age < 0 {
			age = 0
		}
		c.OldestPendingFileAgeMs = &age
	}
	return c
}

// outboxSubject builds the outbox-subject group from one locked ledger read.
func outboxSubject(ledger OutboxLedger, observed, verifiedBefore, verifiedAfter string) *telemetrycontract.HealthOutboxSubject {
	if observed == "" || ledger.PinnedHubID == "" {
		return nil
	}
	o := &telemetrycontract.HealthOutboxSubject{
		PinnedHubID:           ledger.PinnedHubID,
		HubMismatchTotal:      ledger.HubMismatchTotal,
		RelocatedRefusedTotal: ledger.RelocatedRefusedTotal,
		RelocatedUndelivered:  ledger.RelocatedUndelivered,
		RelocatedHubCount:     ledger.RelocatedHubCount,
	}
	switch {
	case ledger.RelocatedHubID != "":
		relocated := true
		o.Relocated = &relocated
	case verifiedBefore != "" && verifiedBefore == verifiedAfter && verifiedBefore == ledger.PinnedHubID:
		relocated := false
		o.Relocated = &relocated
	}
	return o
}

// SettleUsageSource records the usage-source decision once init has loaded
// the provisioner's env overlay (overlay may be nil), so Hub meter_health
// heartbeats report accurate supported_signals. Only SCION_USAGE_SOURCE is
// read from overlay. Safe on nil and before Start.
func (p *Pipeline) SettleUsageSource(overlay map[string]string, nativePolicy string) {
	if p == nil {
		return
	}
	sel := resolveUsageSelection(os.LookupEnv, overlay, nativePolicy)
	h := &p.health
	h.mu.Lock()
	h.selection = sel
	h.mu.Unlock()
}

// initDiagnostics records the run's analytics handles for local diagnostics
// and settles SCION_USAGE_SOURCE from runtime env if present. Called from
// Start with p.mu held, after the analytics state and usage deriver are set up.
func (p *Pipeline) initDiagnostics(handles analyticsHandles) {
	h := &p.health
	h.mu.Lock()
	h.analyticsHandles = handles
	_, runtimeKey := os.LookupEnv("SCION_USAGE_SOURCE")
	if runtimeKey && !h.selection.Settled {
		h.selection = resolveUsageSelection(os.LookupEnv, nil, "")
	}
	h.mu.Unlock()
}

// AnalyticsDiagnostics returns the analytics outbox counters (in-memory and
// one ledger read, which takes the outbox flock with up to a 2 s wait), or
// ok=false when analytics is disabled (with the reason).
func (p *Pipeline) AnalyticsDiagnostics() (counters telemetrycontract.HealthAnalyticsCounters, ok bool, disabledReason string) {
	if p == nil {
		return counters, false, ""
	}
	h := &p.health
	h.mu.Lock()
	handles := h.analyticsHandles
	h.mu.Unlock()
	if !handles.enabled() {
		return counters, false, handles.disabledReason
	}
	return handles.counters(time.Now()), true, ""
}

// HubAnalyticsDiagnostics returns the Hub usage sink's health, backlog,
// dead-letter counters, and last successful drain timestamp (including one
// ledger read on the Hub outbox), or ok=false when the Hub sink is not
// configured.
func (p *Pipeline) HubAnalyticsDiagnostics() (telemetrycontract.HealthHubAnalytics, bool) {
	if p == nil {
		return telemetrycontract.HealthHubAnalytics{}, false
	}
	h := &p.health
	h.mu.Lock()
	handles := h.analyticsHandles
	h.mu.Unlock()
	ha, ok := handles.hubCounters(time.Now())
	if !ok || ha == nil {
		return telemetrycontract.HealthHubAnalytics{}, false
	}
	return *ha, true
}

// hubCounters reads the Hub usage sink's state, in-memory counters, and one
// locked ledger snapshot. Returns (nil, false) when the Hub sink is not
// configured.
func (h analyticsHandles) hubCounters(now time.Time) (*telemetrycontract.HealthHubAnalytics, bool) {
	state := h.drainer.HubState()
	if state == "" && !h.hubOutboxFailed {
		return nil, false
	}
	if h.hubOutboxFailed {
		return &telemetrycontract.HealthHubAnalytics{
			State:       telemetrycontract.HubAnalyticsStateDegraded,
			StatsFailed: true,
		}, true
	}
	outbox := h.drainer.HubOutbox()
	if outbox == nil {
		return &telemetrycontract.HealthHubAnalytics{
			State:       state,
			StatsFailed: true,
		}, true
	}
	s := outbox.MemoryStats()
	ha := &telemetrycontract.HealthHubAnalytics{
		State:          state,
		Delivered:      s.Delivered,
		SendFailures:   s.SendFailures,
		DeadLetters:    s.DeadLetters,
		RetryBackoffMs: h.drainer.HubBackoff().Milliseconds(),
	}
	if last := h.drainer.LastHubDrain(); !last.IsZero() {
		ha.LastDrainAt = telemetrycontract.FormatTS(last)
	}
	ledger, err := outbox.LedgerSnapshot()
	if err != nil {
		ha.StatsFailed = true
		return ha, true
	}
	pending, retained := ledger.PendingBytes, ledger.RetainedBytes
	deadTotal, overflowTotal, appendFailedTotal := ledger.DeadLettersTotal, ledger.OverflowTotal, ledger.AppendFailedTotal
	relocUndelivered, relocHubCount := ledger.RelocatedUndelivered, ledger.RelocatedHubCount
	held := ledger.Held
	ha.PendingBytes = &pending
	ha.RetainedBytes = &retained
	ha.Held = &held
	ha.DeadLettersTotal = &deadTotal
	ha.OverflowTotal = &overflowTotal
	ha.AppendFailedTotal = &appendFailedTotal
	ha.RelocatedUndelivered = &relocUndelivered
	ha.RelocatedHubCount = &relocHubCount
	if ledger.PendingBytes > 0 && !ledger.OldestPending.IsZero() {
		age := now.Sub(ledger.OldestPending).Milliseconds()
		if age < 0 {
			age = 0
		}
		ha.OldestPendingFileAgeMs = &age
	}
	return ha, true
}

// hubAnalyticsMemory is the in-memory Hub analytics view (no outbox lock),
// for inline diagnostic snapshots.
type hubAnalyticsMemory struct {
	State          string
	LastDrainAt    string
	Delivered      int64
	SendFailures   int64
	DeadLetters    int64
	RetryBackoffMs int64
}

func (h analyticsHandles) hubMemory() (hubAnalyticsMemory, bool) {
	state := h.drainer.HubState()
	if state == "" && !h.hubOutboxFailed {
		return hubAnalyticsMemory{}, false
	}
	if h.hubOutboxFailed {
		return hubAnalyticsMemory{State: telemetrycontract.HubAnalyticsStateDegraded}, true
	}
	m := hubAnalyticsMemory{
		State:          state,
		RetryBackoffMs: h.drainer.HubBackoff().Milliseconds(),
	}
	if last := h.drainer.LastHubDrain(); !last.IsZero() {
		m.LastDrainAt = telemetrycontract.FormatTS(last)
	}
	if outbox := h.drainer.HubOutbox(); outbox != nil {
		s := outbox.MemoryStats()
		m.Delivered, m.SendFailures, m.DeadLetters = s.Delivered, s.SendFailures, s.DeadLetters
	}
	return m, true
}

// analyticsMemory is the in-memory analytics counter set (no disk values),
// for local diagnostics only.
type analyticsMemory struct {
	Appended, CertainDuplicates, Overflow, AppendFailed, DroppedNoIdentity, Invalid int64
	Finalized, Delivered, SendFailures, SendRetries, Torn, InvalidLines             int64
	HubIDMismatch, Conflicts, Quarantined, DeadLetters                              int64
	SyncUncertain, CorruptIntents, Unresolved, CommitDeferred                       int64
}

// memory reads the in-memory counters only (MemoryStats; no outbox lock).
func (h analyticsHandles) memory() analyticsMemory {
	m := analyticsMemory{DroppedNoIdentity: h.native.DroppedNoIdentity(), Invalid: h.native.Invalid(), SendRetries: h.send.Retries()}
	outbox := h.native.Outbox()
	if outbox == nil {
		return m
	}
	s := outbox.MemoryStats()
	m.Appended, m.CertainDuplicates, m.Overflow, m.AppendFailed = s.Appended, s.CertainDuplicates, s.Overflow, s.AppendFailed
	m.Finalized, m.Delivered, m.SendFailures, m.Torn, m.InvalidLines = s.Finalized, s.Delivered, s.SendFailures, s.Torn, s.InvalidLines
	m.HubIDMismatch, m.Conflicts, m.Quarantined, m.DeadLetters = s.HubIDMismatch, s.Conflicts, s.Quarantined, s.DeadLetters
	m.SyncUncertain, m.CorruptIntents, m.Unresolved, m.CommitDeferred = s.SyncUncertain, s.CorruptIntents, s.Unresolved, s.CommitDeferred
	return m
}

// metricRejectReasons returns up to limit metric reject reasons with
// counts, most frequent first (local log only; reasons may name metrics).
func (p *Pipeline) metricRejectReasons(limit int) string {
	p.metricStateMu.Lock()
	var reasons map[string]uint64
	if p.metricStreams != nil {
		reasons = make(map[string]uint64, len(p.metricStreams.rejected))
		for k, v := range p.metricStreams.rejected {
			reasons[k] = v
		}
	}
	p.metricStateMu.Unlock()
	type kv struct {
		k string
		v uint64
	}
	list := make([]kv, 0, len(reasons))
	for k, v := range reasons {
		list = append(list, kv{k, v})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].v != list[j].v {
			return list[i].v > list[j].v
		}
		return list[i].k < list[j].k
	})
	if len(list) > limit {
		list = list[:limit]
	}
	parts := make([]string, len(list))
	for i, e := range list {
		parts[i] = fmt.Sprintf("%q:%d", e.k, e.v)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// handles returns the analytics objects local diagnostics read.
func (a *analyticsState) handles() analyticsHandles {
	return analyticsHandles{
		native:          a.native,
		drainer:         a.drainer,
		send:            a.send,
		disabledReason:  a.disabledReason,
		hubOutboxFailed: a.hubOutboxFailed,
	}
}

// enabled reports whether analytics is enabled: a producer exists and no
// disabled reason was recorded.
func (h analyticsHandles) enabled() bool {
	return h.native != nil && h.disabledReason == ""
}

// supportedUsageSignals returns the usage signal categories this pipeline's
// active usage source and harness can report (from usageCapabilityTable).
// When schema drift has been latched by a live tailer, tokens are no longer
// reported and the producer degrades to calls_only (["calls"]).
func (p *Pipeline) supportedUsageSignals() []string {
	if p == nil {
		return nil
	}
	if p.schemaDriftDetected() {
		return []string{"calls"}
	}
	p.health.mu.Lock()
	sel := p.health.selection
	p.health.mu.Unlock()

	source := sel.Source
	if !sel.Settled || source == "" {
		source = os.Getenv("SCION_USAGE_SOURCE")
	}
	harness := os.Getenv("SCION_HARNESS")
	if entry, ok := usageCapabilityTable[source+"/"+harness]; ok {
		return append([]string(nil), entry.caps...)
	}
	return nil
}

// schemaDriftDetected reports whether any active live tailer (such as the
// Antigravity SQLite tailer) has latched a schema drift condition.
func (p *Pipeline) schemaDriftDetected() bool {
	if p == nil {
		return false
	}
	if p.driftLatched.Load() {
		return true
	}
	if tailer := p.agyTailer.Load(); tailer != nil && tailer.SchemaDriftDetected() {
		return true
	}
	return false
}
