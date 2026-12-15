/*
Copyright 2026 The Scion Authors.
*/

package telemetry

// usage_analytics.go builds agent.usage analytics events (WP2 design
// sections 3 and 4) from the accepted usage increments of both producers --
// the native UsageDeriver and the hook TelemetryHandler -- and appends them
// to the analytics outbox. Only allowlisted fields are read: never bodies,
// prompts, raw attributes, environment beyond identity, or credentials.

import (
	"errors"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
)

// UsageRuleSchemaVersion is source_schema_version for every normalization
// rule at introduction. Bump a rule's value when its mapping changes.
const UsageRuleSchemaVersion = "1"

// UsageObservation is one accepted usage increment in event form. Token
// pointers are nil when the source did not report the category.
type UsageObservation struct {
	SourceKind    string
	Identity      string // telemetrycontract.SourceIdentity*
	SourceEventID string // "" for SourceIdentityNone
	SourceTime    time.Time
	EventTime     time.Time
	Model         string // the payload's own model, "" if none
	SessionID     string
	Status        string
	Calls         int64

	Input, Output, CacheRead, CacheWrite, Reasoning *int64
	ReasoningOverlapsOutput                         bool
	InputDerivation                                 string
	TokenStatus                                     string
	MalformedFields                                 []string

	IntervalStart, IntervalEnd time.Time
	Temporality                string

	ReportedCostMicros *int64
	HarnessVersion     string
}

// UsageAnalytics appends usage observations to one or more outboxes (teeing
// to both the GCP and Hub outboxes in dual-run mode). A nil *UsageAnalytics is
// a valid no-op (analytics disabled).
type UsageAnalytics struct {
	outbox      *AnalyticsOutbox
	usageSource string
	now         func() time.Time

	// openOnce/open defer opening the primary outbox to the first Record (hook
	// processes: only a model-end event pays for the open and flock).
	// failDir is the primary outbox directory, used to persist append_failed
	// lock-free when the open itself fails.
	openOnce  sync.Once
	open      func() (*AnalyticsOutbox, error)
	failDir   string
	failOwner *OutboxOwner

	// metaMu guards hubOutbox, hubDir, hubOwner, hubOnly, runID, and onRecord.
	// In in-process dual-run, hubOutbox is attached directly (and cleared on
	// 404 revocation). In hook subprocesses, hubDir is set and checked via
	// isHubOutboxActiveDir so hooks discover Hub activation and revocation
	// from disk without creating the Hub outbox when inactive.
	metaMu       sync.RWMutex
	hubOutbox    *AnalyticsOutbox
	hubDir       string
	hubOwner     *OutboxOwner
	hubOnly      bool
	runID        string
	onRecord     func(time.Time)
	isSuppressed func() bool

	disabled                   atomic.Bool
	droppedNoIdentity, invalid atomic.Int64
}

// NewUsageAnalytics returns a producer for usageSource
// (telemetrycontract.UsageSourceNative or UsageSourceHooks), or nil if
// outbox is nil.
func NewUsageAnalytics(outbox *AnalyticsOutbox, usageSource string) *UsageAnalytics {
	if outbox == nil {
		return nil
	}
	return &UsageAnalytics{outbox: outbox, usageSource: usageSource, now: time.Now}
}

// NewDualUsageAnalytics returns a producer that tees every observation to both
// gcpOutbox (primary) and hubOutbox (secondary, independent cap/counters).
// If either outbox is nil, it falls back to the non-nil one.
func NewDualUsageAnalytics(gcpOutbox, hubOutbox *AnalyticsOutbox, usageSource string) *UsageAnalytics {
	if gcpOutbox == nil {
		return NewUsageAnalytics(hubOutbox, usageSource)
	}
	if hubOutbox == nil {
		return NewUsageAnalytics(gcpOutbox, usageSource)
	}
	return &UsageAnalytics{
		outbox:      gcpOutbox,
		hubOutbox:   hubOutbox,
		usageSource: usageSource,
		now:         time.Now,
	}
}

// NewLazyUsageAnalytics returns a producer that opens the outbox at dir
// (owned by owner, see OpenAnalyticsOutboxOwned) only on the first Record.
// If the open fails (for example a lock timeout while another process
// holds the outbox), every Record still leaves persisted, lock-free
// append_failed evidence in dir when dir exists, and returns the error.
func NewLazyUsageAnalytics(dir string, owner *OutboxOwner, usageSource string) *UsageAnalytics {
	return &UsageAnalytics{
		open:        func() (*AnalyticsOutbox, error) { return OpenAnalyticsOutboxOwned(dir, owner) },
		failDir:     dir,
		failOwner:   owner,
		usageSource: usageSource,
		now:         time.Now,
	}
}

// NewLazyHookUsageAnalytics returns a hook-path producer for agentHome that
// performs no I/O until the first Record. When gcpEnabled is true, it writes
// to the GCP outbox (<agentHome>/.scion/analytics-outbox) and tees to the Hub
// outbox (<agentHome>/.scion/analytics-outbox-hub) whenever the Hub outbox is
// marked active on disk. When gcpEnabled is false (Hub-only mode), it writes
// only to the Hub outbox while it is marked active on disk.
func NewLazyHookUsageAnalytics(agentHome string, gcpEnabled bool, owner *OutboxOwner) *UsageAnalytics {
	return NewLazyHookUsageAnalyticsForSource(agentHome, gcpEnabled, owner, telemetrycontract.UsageSourceHooks)
}

// NewLazyHookUsageAnalyticsForSource is like NewLazyHookUsageAnalytics but
// stamps events with the caller-supplied usageSource (for example
// UsageSourceSQLiteNative when PostInvocation hooks own calls alongside the
// SQLite token tailer).
func NewLazyHookUsageAnalyticsForSource(agentHome string, gcpEnabled bool, owner *OutboxOwner, usageSource string) *UsageAnalytics {
	if usageSource == "" {
		usageSource = telemetrycontract.UsageSourceHooks
	}
	gcpDir := AnalyticsOutboxDirFor(agentHome)
	hubDir := HubAnalyticsOutboxDirFor(agentHome)
	if !gcpEnabled {
		return &UsageAnalytics{
			failDir:     hubDir,
			failOwner:   owner,
			hubDir:      hubDir,
			hubOwner:    owner,
			hubOnly:     true,
			usageSource: usageSource,
			now:         time.Now,
		}
	}
	return &UsageAnalytics{
		open:        func() (*AnalyticsOutbox, error) { return OpenAnalyticsOutboxOwned(gcpDir, owner) },
		failDir:     gcpDir,
		failOwner:   owner,
		hubDir:      hubDir,
		hubOwner:    owner,
		usageSource: usageSource,
		now:         time.Now,
	}
}

// newFailedUsageAnalytics is a producer whose outbox could not be opened
// (pipeline start): it records nothing but leaves the same evidence per
// accepted increment as a failed lazy open.
func newFailedUsageAnalytics(dir string, owner *OutboxOwner, openErr error, usageSource string) *UsageAnalytics {
	return &UsageAnalytics{
		open:        func() (*AnalyticsOutbox, error) { return nil, openErr },
		failDir:     dir,
		failOwner:   owner,
		usageSource: usageSource,
		now:         time.Now,
	}
}

// recordOpenFailure persists one append_failed byte in failDir (lock-free;
// the lock may be what failed). Without an existing directory nothing can
// be persisted and only the per-process invalid counter remains.
func (a *UsageAnalytics) recordOpenFailure() {
	if a.failDir == "" {
		return
	}
	if info, err := os.Stat(a.failDir); err != nil || !info.IsDir() {
		return
	}
	// With the owner, so a counter file created by root (sciontool init)
	// stays writable for agent-user hook processes.
	newOutboxHandle(a.failDir, a.failOwner).bumpAppendFailed()
}

// Dir is the producer's outbox directory: the open outbox's, or for a
// producer whose outbox could not be opened, the directory its loss
// evidence is written to ("" if none).
func (a *UsageAnalytics) Dir() string {
	if a == nil {
		return ""
	}
	if a.outbox != nil { // never opens a lazy outbox (a getter has no side effects)
		return a.outbox.Dir()
	}
	return a.failDir
}

func (a *UsageAnalytics) ensureOpen() error {
	a.openOnce.Do(func() {
		if a.outbox == nil && a.open != nil {
			o, err := a.open()
			if err != nil {
				log.Debug("Usage analytics outbox unavailable: %v", err)
				return
			}
			a.outbox = o
		}
	})
	if a.outbox == nil {
		return errors.New("analytics: outbox unavailable")
	}
	return nil
}

// AnalyticsEnabledForHooks reports whether a hook process should write
// analytics events: when the Hub usage ingest sink is active
// (SCION_USAGE_HUB_INGEST=1) or when the pipeline's GCP exporter (and so the
// drainer) is configured. Otherwise analytics is disabled
// (AnalyticsDisabledNoGCPExporter) and nothing is written.
func AnalyticsEnabledForHooks(cfg *Config) bool {
	if cfg == nil || !cfg.Enabled {
		return false
	}
	if util.ParseBoolEnv(EnvUsageHubIngest, false) {
		return true
	}
	return cfg.IsCloudConfigured() && cfg.IsGCP()
}

// errNoAgentIdentity is returned when SCION_AGENT_ID is unset: the event
// would have no stable producer namespace, so it is not written.
var errNoAgentIdentity = errors.New("analytics: SCION_AGENT_ID is unset; usage event not written")

// Retryable refusal errors returned by RecordUnique when an outbox cannot
// accept an event temporarily (overflow or relocated hold) so replayable
// producers withhold cursor commits and retry once space or relocation clears.
// AppendOversize is deliberately NOT mapped here: a single line over the cap
// can never succeed and is skipped terminally.
var (
	ErrAnalyticsOutboxOverflow         = errors.New("analytics outbox: overflow (retryable)")
	ErrAnalyticsOutboxRelocatedRefused = errors.New("analytics outbox: refused while relocated (retryable)")
)

func retryableOutcomeError(outcome AppendOutcome) error {
	switch outcome {
	case AppendOverflow:
		return ErrAnalyticsOutboxOverflow
	case AppendRefusedRelocated:
		return ErrAnalyticsOutboxRelocatedRefused
	default:
		return nil
	}
}

func (a *UsageAnalytics) setRunAndActivity(runID string, onRecord func(time.Time)) {
	if a == nil {
		return
	}
	a.metaMu.Lock()
	a.runID = runID
	a.onRecord = onRecord
	a.metaMu.Unlock()
}

func (a *UsageAnalytics) setHubOutbox(hubOutbox *AnalyticsOutbox, runID string, onRecord func(time.Time)) {
	if a == nil {
		return
	}
	a.metaMu.Lock()
	a.hubOutbox = hubOutbox
	a.runID = runID
	a.onRecord = onRecord
	a.metaMu.Unlock()
}

func (a *UsageAnalytics) clearHubOutbox() {
	if a == nil {
		return
	}
	a.metaMu.Lock()
	a.hubOutbox = nil
	a.onRecord = nil
	a.metaMu.Unlock()
}

// detach disables further Record appends on this producer (used in Hub-only
// mode after a 404 capability revocation) while keeping the underlying outbox
// handle readable for diagnostics and ledger snapshots.
func (a *UsageAnalytics) detach() {
	if a == nil {
		return
	}
	a.disabled.Store(true)
	a.metaMu.Lock()
	a.hubOutbox = nil
	a.onRecord = nil
	a.metaMu.Unlock()
}

// IsDisabled reports whether this producer is nil or has been detached
// (for example after a Hub 404 capability revocation in Hub-only mode).
func (a *UsageAnalytics) IsDisabled() bool {
	return a == nil || a.disabled.Load()
}

// HubOutbox returns the tee Hub outbox when attached, or nil.
func (a *UsageAnalytics) HubOutbox() *AnalyticsOutbox {
	if a == nil {
		return nil
	}
	a.metaMu.RLock()
	defer a.metaMu.RUnlock()
	return a.hubOutbox
}

// resolveHubOutbox returns the active Hub outbox for teeing (or as sole target
// in Hub-only lazy hook mode). For lazy hook handles (hubDir != ""), it checks
// the on-disk active marker so activation and 404 revocation are discovered
// across processes without creating the Hub outbox when inactive.
func (a *UsageAnalytics) resolveHubOutbox() (*AnalyticsOutbox, bool, error) {
	a.metaMu.RLock()
	hubDir := a.hubDir
	hubOutbox := a.hubOutbox
	a.metaMu.RUnlock()

	if hubDir == "" {
		return hubOutbox, hubOutbox != nil, nil
	}
	if !isHubOutboxActiveDir(hubDir) {
		if hubOutbox != nil {
			a.metaMu.Lock()
			if !isHubOutboxActiveDir(a.hubDir) {
				a.hubOutbox = nil
			}
			a.metaMu.Unlock()
		}
		return nil, false, nil
	}
	if hubOutbox != nil {
		return hubOutbox, true, nil
	}
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	if !isHubOutboxActiveDir(a.hubDir) {
		a.hubOutbox = nil
		return nil, false, nil
	}
	if a.hubOutbox != nil {
		return a.hubOutbox, true, nil
	}
	o, err := OpenAnalyticsOutboxOwned(a.hubDir, a.hubOwner)
	if err != nil {
		log.Debug("Hub usage analytics outbox unavailable: %v", err)
		return nil, true, err
	}
	a.hubOutbox = o
	return o, true, nil
}

// Record builds the event for obs and appends it to every active outbox.
// Safe on nil. In dual-run mode, a clone of the event is teed to the Hub
// outbox independently so a Hub outbox overflow or I/O error never affects
// the primary GCP outbox outcome or counters.
func (a *UsageAnalytics) Record(obs UsageObservation) (AppendOutcome, error) {
	return a.record(obs, false)
}

// RecordUnique is like Record, except:
//  1. Appends use AppendUsageUnique so any replay carrying an already-indexed
//     (namespace, source_kind, source_event_id) is skipped atomically as
//     AppendCertainDuplicate without minting a second event_id.
//  2. Policy for dual-sink (GCP + Hub) replayable producers: unlike Record
//     (used by non-replayable native/hook producers where Hub tee errors are
//     swallowed so GCP is unaffected), RecordUnique surfaces any active-sink
//     open or append error via errors.Join(primaryErr, hubErr). Callers then
//     withhold cursor/dedupe commit and replay on the next poll; whichever
//     sink already succeeded skips the replay as AppendCertainDuplicate while
//     the failed sink appends the event once. When both sinks succeed, the
//     returned outcome is AppendWritten if either sink wrote a new line.
func (a *UsageAnalytics) RecordUnique(obs UsageObservation) (AppendOutcome, error) {
	return a.record(obs, true)
}

func (a *UsageAnalytics) record(obs UsageObservation, uniqueByEventID bool) (AppendOutcome, error) {
	if a == nil || a.disabled.Load() {
		return AppendDisabled, nil
	}
	appendFn := func(o *AnalyticsOutbox, ev *telemetrycontract.UsageEvent) (AppendOutcome, error) {
		if uniqueByEventID {
			return o.AppendUsageUnique(ev)
		}
		return o.AppendUsage(ev)
	}
	a.metaMu.RLock()
	onRecord := a.onRecord
	hubOnly := a.hubOnly
	a.metaMu.RUnlock()
	if onRecord != nil {
		t := obs.EventTime
		if t.IsZero() {
			t = a.now()
		}
		onRecord(t)
	}
	ev, err := a.build(obs)
	if err != nil {
		if errors.Is(err, errNoAgentIdentity) {
			a.droppedNoIdentity.Add(1)
		} else {
			a.invalid.Add(1)
		}
		return AppendDisabled, err
	}
	if hubOnly {
		hubOutbox, active, herr := a.resolveHubOutbox()
		if !active {
			return AppendDisabled, nil
		}
		if herr != nil {
			a.invalid.Add(1)
			a.recordOpenFailure()
			return AppendDisabled, herr
		}
		outcome, err := appendFn(hubOutbox, ev)
		if err != nil {
			a.invalid.Add(1)
		} else if uniqueByEventID {
			if rerr := retryableOutcomeError(outcome); rerr != nil {
				return outcome, rerr
			}
		}
		return outcome, err
	}

	// Clone before primary AppendUsage mutates ledger fields in place so the
	// Hub outbox assigns its own independent epoch, seq, and occurrence state.
	hubEv := *ev

	outcome := AppendDisabled
	var primaryErr error
	if oerr := a.ensureOpen(); oerr != nil {
		a.invalid.Add(1)
		a.recordOpenFailure()
		primaryErr = oerr
	} else {
		outcome, primaryErr = appendFn(a.outbox, ev)
		if primaryErr != nil {
			a.invalid.Add(1)
		} else if uniqueByEventID {
			primaryErr = retryableOutcomeError(outcome)
		}
	}

	hubOutcome := AppendDisabled
	var hubErr error
	hubAppended := false
	if hubOutbox, active, herr := a.resolveHubOutbox(); active {
		if herr != nil {
			hubErr = herr
			a.metaMu.RLock()
			hDir, hOwner := a.hubDir, a.hubOwner
			a.metaMu.RUnlock()
			if hDir != "" {
				if info, serr := os.Stat(hDir); serr == nil && info.IsDir() {
					newOutboxHandle(hDir, hOwner).bumpAppendFailed()
				}
			}
		} else if hubOutbox != nil {
			hubAppended = true
			hubOutcome, hubErr = appendFn(hubOutbox, &hubEv)
			if hubErr == nil && uniqueByEventID {
				hubErr = retryableOutcomeError(hubOutcome)
			}
		}
	}

	if uniqueByEventID {
		if primaryErr != nil || hubErr != nil {
			return outcome, errors.Join(primaryErr, hubErr)
		}
		if hubAppended && outcome != AppendWritten && hubOutcome == AppendWritten {
			outcome = AppendWritten
		}
		return outcome, nil
	}

	return outcome, primaryErr
}

// DroppedNoIdentity and Invalid are per-process counters for diagnostics.
func (a *UsageAnalytics) setDirectOTelSuppressedFn(fn func() bool) {
	if a == nil {
		return
	}
	a.metaMu.Lock()
	a.isSuppressed = fn
	a.metaMu.Unlock()
}

func (a *UsageAnalytics) directOTelSuppressed() bool {
	if a == nil {
		return false
	}
	a.metaMu.RLock()
	fn := a.isSuppressed
	hubDir := a.hubDir
	a.metaMu.RUnlock()
	if fn != nil {
		return fn()
	}
	if hubDir != "" {
		return isHubOutboxSuppressDir(hubDir)
	}
	return false
}

func (a *UsageAnalytics) DroppedNoIdentity() int64 {
	if a == nil {
		return 0
	}
	return a.droppedNoIdentity.Load()
}

// Invalid counts events that could not be appended (outbox unavailable or
// an append error); the outbox's own counters break the latter down.
func (a *UsageAnalytics) Invalid() int64 {
	if a == nil {
		return 0
	}
	return a.invalid.Load()
}

// Outbox returns the producer's primary outbox, opening it if lazy; nil if it
// cannot be opened.
func (a *UsageAnalytics) Outbox() *AnalyticsOutbox {
	if a == nil {
		return nil
	}
	a.metaMu.RLock()
	hubOnly := a.hubOnly
	a.metaMu.RUnlock()
	if hubOnly {
		o, active, err := a.resolveHubOutbox()
		if !active || err != nil {
			return nil
		}
		return o
	}
	if a.ensureOpen() != nil {
		return nil
	}
	return a.outbox
}

func (a *UsageAnalytics) build(obs UsageObservation) (*telemetrycontract.UsageEvent, error) {
	agentID := strings.TrimSpace(os.Getenv("SCION_AGENT_ID"))
	if agentID == "" {
		return nil, errNoAgentIdentity
	}
	projectID := projectkeys.ProjectIDFromEnv(os.Getenv)
	now := a.now()
	eventTime := obs.EventTime
	if eventTime.IsZero() {
		eventTime = now
	}
	// event_id, epoch, seq, occurrence and hub_id are assigned by the
	// outbox under its lock.
	env := telemetrycontract.NewEnvelope(telemetrycontract.EventTypeUsage, "pending", usageProducerNamespace(projectID, agentID), eventTime, now)
	env.ProjectID = projectID
	env.AgentID = agentID
	env.BrokerID = os.Getenv("SCION_BROKER_ID")
	env.LaunchID = os.Getenv("SCION_LAUNCH_ID")
	env.ProducerBuild = version.Short()
	env.HarnessVersion = obs.HarnessVersion

	// Prefer SCION_LAUNCH_ID (the container's own run_id, shared with hook
	// subprocesses and the X-Scion-Run-Id header); fall back to a.runID only
	// when SCION_LAUNCH_ID is unset. Using one source prevents epoch
	// oscillation between native and hook appenders.
	runID := strings.TrimSpace(os.Getenv("SCION_LAUNCH_ID"))
	if runID == "" {
		a.metaMu.RLock()
		runID = strings.TrimSpace(a.runID)
		a.metaMu.RUnlock()
	}

	model, modelSource := resolveModelWithSource(obs.Model)
	ev := &telemetrycontract.UsageEvent{
		Envelope:            env,
		UsageSource:         a.usageSource,
		SourceKind:          obs.SourceKind,
		SourceSchemaVersion: UsageRuleSchemaVersion,
		SourceEventID:       obs.SourceEventID,
		SourceIdentity:      obs.Identity,
		RunID:               runID,
		Harness:             os.Getenv("SCION_HARNESS"),
		Model:               model,
		ModelSource:         modelSource,
		SessionID:           obs.SessionID,
		Status:              obs.Status,
		Calls:               obs.Calls,
		Input:               obs.Input,
		Output:              obs.Output,
		CacheRead:           obs.CacheRead,
		CacheWrite:          obs.CacheWrite,
		Reasoning:           obs.Reasoning,
		TokenStatus:         obs.TokenStatus,
		MalformedFields:     append([]string{}, obs.MalformedFields...), // always written
		ReportedCostMicros:  obs.ReportedCostMicros,
	}
	if a.directOTelSuppressed() {
		sup := true
		ev.DirectOTelSuppressed = &sup
	}
	if ev.Harness == "" {
		ev.Harness = "unknown"
	}
	if obs.Input != nil {
		ev.InputDerivation = obs.InputDerivation
	}
	if obs.Reasoning != nil && obs.ReasoningOverlapsOutput {
		t := true
		ev.ReasoningOverlapsOutput = &t
	}
	if !obs.SourceTime.IsZero() {
		ev.SourceTime = obs.SourceTime.UTC().Format(time.RFC3339Nano)
	}
	if obs.Temporality != "" {
		if !obs.IntervalStart.IsZero() {
			ev.IntervalStart = telemetrycontract.FormatTS(obs.IntervalStart)
		}
		ev.IntervalEnd = telemetrycontract.FormatTS(obs.IntervalEnd)
		ev.Temporality = obs.Temporality
	}
	if obs.ReportedCostMicros != nil {
		ev.ReportedCostCurrency = "USD"
		ev.ReportedCostSource = "harness"
	}
	if ev.SourceIdentity == "" {
		ev.SourceIdentity = telemetrycontract.SourceIdentityNone
	}
	if ev.SourceIdentity == telemetrycontract.SourceIdentityNone {
		ev.SourceEventID = ""
	}
	return ev, nil
}

// usageProducerNamespace is the stable producer namespace for usage events
// (design section 3): project and agent scoped, never host or process.
func usageProducerNamespace(projectID, agentID string) string {
	if projectID == "" {
		return "sciontool/agent/" + agentID
	}
	return "sciontool/project/" + projectID + "/agent/" + agentID
}

// resolveModelWithSource applies telemetrycontract.ResolveModelLabel's
// precedence and reports which input won.
func resolveModelWithSource(native string) (model, source string) {
	if strings.TrimSpace(native) != "" {
		return telemetrycontract.ResolveModelLabel(native, ""), telemetrycontract.ModelSourceEvent
	}
	if configured := os.Getenv("SCION_MODEL"); strings.TrimSpace(configured) != "" {
		return telemetrycontract.ResolveModelLabel("", configured), telemetrycontract.ModelSourceConfigured
	}
	return telemetrycontract.UnknownModel, telemetrycontract.ModelSourceUnknown
}

// trustedRequestID returns the record's request_id if it passes the
// source-specific shape check for scope, else "".
func trustedRequestID(scopeName string, attrs []*commonpb.KeyValue) string {
	if scopeName != claudeUsageScope {
		return ""
	}
	if id := logAttrString(attrs, "request_id"); telemetrycontract.IsTrustedClaudeRequestID(id) {
		return id
	}
	return ""
}

// logRecordIdentity derives the source identity of a native log record
// (design section 4): a verified request ID, else a composite over scope,
// event name, record time (time_unix_nano, else observed_time_unix_nano)
// and the canonical attribute key, else none.
func logRecordIdentity(scopeName, eventName string, record *logspb.LogRecord) (identity, sourceEventID string) {
	if id := trustedRequestID(scopeName, record.GetAttributes()); id != "" {
		return telemetrycontract.SourceIdentityRequestID, telemetrycontract.NativeRequestIDHash(scopeName, eventName, id)
	}
	recordTime := record.GetTimeUnixNano()
	if recordTime == 0 {
		recordTime = record.GetObservedTimeUnixNano()
	}
	attrs, err := canonicalAttrs(record.GetAttributes())
	if err != nil || (recordTime == 0 && len(record.GetAttributes()) == 0) {
		return telemetrycontract.SourceIdentityNone, ""
	}
	return telemetrycontract.SourceIdentityComposite, "cmp1:" + lengthPrefixedHash(scopeName, eventName, strconv.FormatUint(recordTime, 10), attrs)
}

// logRecordSourceTime is the record's own time at full precision:
// time_unix_nano, else observed_time_unix_nano, else the event.timestamp
// attribute.
func logRecordSourceTime(record *logspb.LogRecord) time.Time {
	if ns := record.GetTimeUnixNano(); ns != 0 {
		return time.Unix(0, int64(ns)).UTC()
	}
	if ns := record.GetObservedTimeUnixNano(); ns != 0 {
		return time.Unix(0, int64(ns)).UTC()
	}
	if s := logAttrString(record.GetAttributes(), "event.timestamp"); s != "" {
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// tokenField is one source token attribute read with presence.
type tokenField struct {
	n         int64
	present   bool
	malformed bool
}

func readTokenField(attrs []*commonpb.KeyValue, key string) tokenField {
	if !logAttrPresent(attrs, key) {
		return tokenField{}
	}
	n, err := logAttrInt(attrs, key)
	if err != nil {
		return tokenField{present: true, malformed: true}
	}
	return tokenField{n: n, present: true}
}

func (f tokenField) ok() bool { return f.present && !f.malformed }

func (f tokenField) ptr() *int64 {
	if !f.ok() {
		return nil
	}
	n := f.n
	return &n
}

func int64Ptr(n int64) *int64 { return &n }

// tokenStatusOf classifies the source's defined token fields.
func tokenStatusOf(fields ...tokenField) string {
	present, malformed := 0, false
	for _, f := range fields {
		if f.present {
			present++
		}
		if f.malformed {
			malformed = true
		}
	}
	switch {
	case malformed:
		return telemetrycontract.TokenStatusMalformed
	case present == len(fields):
		return telemetrycontract.TokenStatusReported
	case present == 0:
		return telemetrycontract.TokenStatusNotReported
	default:
		return telemetrycontract.TokenStatusPartial
	}
}

func malformedNames(keys []string, fields []tokenField) []string {
	var out []string
	for i, f := range fields {
		if f.malformed {
			out = append(out, keys[i])
		}
	}
	return out
}

// errorObservation is the event form of a failed call: no tokens.
func errorObservation(sourceKind string) UsageObservation {
	return UsageObservation{
		SourceKind:  sourceKind,
		Status:      telemetrycontract.StatusError,
		Calls:       1,
		TokenStatus: telemetrycontract.TokenStatusNotReported,
	}
}

// claudeObservation: Claude reports exclusive counts, so input is
// "reported"; no reasoning field exists, so reasoning is unknown.
func claudeObservation(eventName string, attrs []*commonpb.KeyValue) UsageObservation {
	if eventName == "api_error" {
		obs := errorObservation("claude.api_error")
		obs.SessionID = logAttrString(attrs, "session.id")
		return obs
	}
	keys := []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens"}
	fields := make([]tokenField, len(keys))
	for i, k := range keys {
		fields[i] = readTokenField(attrs, k)
	}
	obs := UsageObservation{
		SourceKind:      "claude.api_request",
		SessionID:       logAttrString(attrs, "session.id"),
		Status:          telemetrycontract.StatusSuccess,
		Calls:           1,
		Input:           fields[0].ptr(),
		Output:          fields[1].ptr(),
		CacheRead:       fields[2].ptr(),
		CacheWrite:      fields[3].ptr(),
		InputDerivation: telemetrycontract.InputDerivationReported,
		TokenStatus:     tokenStatusOf(fields...),
		MalformedFields: malformedNames(keys, fields),
	}
	if cost := readTokenField(attrs, "cost_usd_micros"); cost.ok() {
		obs.ReportedCostMicros = cost.ptr()
	}
	return obs
}

// codexObservation: input_token_count is inclusive of cached and
// cache-write tokens, so input is derived only when all three are present
// and consistent; output includes reasoning.
func codexObservation(attrs []*commonpb.KeyValue, kind string) UsageObservation {
	switch kind {
	case "response_failed":
		return errorObservation("codex.response_failed")
	case "api_request_failed":
		return errorObservation("codex.api_request_failed")
	}
	keys := []string{"input_token_count", "output_token_count", "cached_token_count", "cache_write_token_count", "reasoning_token_count"}
	fields := make([]tokenField, len(keys))
	for i, k := range keys {
		fields[i] = readTokenField(attrs, k)
	}
	input, output, cached, cacheWrite, reasoning := fields[0], fields[1], fields[2], fields[3], fields[4]
	if input.ok() && cached.ok() && cacheWrite.ok() && (cached.n > input.n || cacheWrite.n > input.n-cached.n) {
		// Inconsistent subsets: the three related fields are unusable.
		input.malformed, cached.malformed, cacheWrite.malformed = true, true, true
		fields[0], fields[2], fields[3] = input, cached, cacheWrite
	}
	obs := UsageObservation{
		SourceKind:              "codex.response_completed",
		Status:                  telemetrycontract.StatusSuccess,
		Calls:                   1,
		Output:                  output.ptr(),
		CacheRead:               cached.ptr(),
		CacheWrite:              cacheWrite.ptr(),
		Reasoning:               reasoning.ptr(),
		ReasoningOverlapsOutput: true,
		TokenStatus:             tokenStatusOf(fields...),
		MalformedFields:         malformedNames(keys, fields),
	}
	if input.ok() && cached.ok() && cacheWrite.ok() {
		obs.Input = int64Ptr(input.n - cached.n - cacheWrite.n)
		obs.InputDerivation = telemetrycontract.InputDerivationDerived
	}
	return obs
}

// geminiObservation: prompt includes cached content; output is candidates
// plus thoughts (canonical output includes reasoning); tool-use prompt
// tokens are input.
func geminiObservation(eventName string, attrs []*commonpb.KeyValue) UsageObservation {
	if eventName == geminiCLIAPIErrorEvent {
		obs := errorObservation("gemini-cli.api_error")
		obs.SessionID = logAttrString(attrs, "session.id")
		return obs
	}
	keys := []string{"input_token_count", "output_token_count", "cached_content_token_count", "thoughts_token_count", "tool_token_count"}
	fields := make([]tokenField, len(keys))
	for i, k := range keys {
		fields[i] = readTokenField(attrs, k)
	}
	prompt, candidates, cached, thoughts, tool := fields[0], fields[1], fields[2], fields[3], fields[4]
	if prompt.ok() && cached.ok() && cached.n > prompt.n {
		prompt.malformed, cached.malformed = true, true
		fields[0], fields[2] = prompt, cached
	}
	obs := UsageObservation{
		SourceKind:              "gemini-cli.api_response",
		SessionID:               logAttrString(attrs, "session.id"),
		Status:                  telemetrycontract.StatusSuccess,
		Calls:                   1,
		CacheRead:               cached.ptr(),
		Reasoning:               thoughts.ptr(),
		ReasoningOverlapsOutput: true,
		TokenStatus:             tokenStatusOf(fields...),
		MalformedFields:         malformedNames(keys, fields),
	}
	if prompt.ok() && cached.ok() && tool.ok() {
		obs.Input = int64Ptr(prompt.n - cached.n + tool.n)
		obs.InputDerivation = telemetrycontract.InputDerivationDerived
	}
	if candidates.ok() && thoughts.ok() {
		obs.Output = int64Ptr(candidates.n + thoughts.n)
	}
	return obs
}

// grokBuildObservation: input_tokens is inclusive of cache_read_tokens (and
// assumed inclusive of cache_creation_tokens; unverified live since only 0 was
// observed on Vertex AI xai/grok-4.6), so input is derived only when all three
// are present and consistent. output_tokens is exclusive of reasoning_tokens,
// so canonical output is output_tokens + reasoning_tokens when both are present
// (canonical output includes reasoning).
func grokBuildObservation(eventName string, attrs []*commonpb.KeyValue) UsageObservation {
	if eventName == grokBuildAPIErrorEvent {
		obs := errorObservation("grok-build.api_error")
		obs.SessionID = logAttrString(attrs, "session.id")
		return obs
	}
	keys := []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens", "reasoning_tokens"}
	fields := make([]tokenField, len(keys))
	for i, k := range keys {
		fields[i] = readTokenField(attrs, k)
	}
	input, output, cached, cacheWrite, reasoning := fields[0], fields[1], fields[2], fields[3], fields[4]
	if input.ok() && cached.ok() && cacheWrite.ok() && (cached.n > input.n || cacheWrite.n > input.n-cached.n) {
		input.malformed, cached.malformed, cacheWrite.malformed = true, true, true
		fields[0], fields[2], fields[3] = input, cached, cacheWrite
	}
	if output.ok() && reasoning.ok() && reasoning.n > math.MaxInt64-output.n {
		output.malformed, reasoning.malformed = true, true
		fields[1], fields[4] = output, reasoning
	}
	obs := UsageObservation{
		SourceKind:              "grok-build.api_request",
		SessionID:               logAttrString(attrs, "session.id"),
		Status:                  telemetrycontract.StatusSuccess,
		Calls:                   1,
		CacheRead:               cached.ptr(),
		CacheWrite:              cacheWrite.ptr(),
		Reasoning:               reasoning.ptr(),
		ReasoningOverlapsOutput: true,
		TokenStatus:             tokenStatusOf(fields...),
		MalformedFields:         malformedNames(keys, fields),
	}
	if input.ok() && cached.ok() && cacheWrite.ok() {
		obs.Input = int64Ptr(input.n - cached.n - cacheWrite.n)
		obs.InputDerivation = telemetrycontract.InputDerivationDerived
	}
	if output.ok() && reasoning.ok() {
		obs.Output = int64Ptr(output.n + reasoning.n)
	}
	return obs
}

// antigravityObservation: gen_ai.usage.input_tokens is already exclusive of
// cache_read (reported), and gen_ai.usage.output_tokens is already inclusive
// of antigravity.usage.thinking_output_tokens (reasoning overlaps output).
func antigravityObservation(record *logspb.LogRecord, attrs []*commonpb.KeyValue) UsageObservation {
	if isAntigravityError(record) {
		obs := errorObservation("antigravity.gen_ai.usage")
		obs.SessionID = logAttrString(attrs, "gen_ai.conversation.id")
		return obs
	}
	keys := []string{
		"gen_ai.usage.input_tokens",
		"gen_ai.usage.output_tokens",
		"gen_ai.usage.cache_read.input_tokens",
		"gen_ai.usage.cache_creation.input_tokens",
		"antigravity.usage.thinking_output_tokens",
	}
	fields := make([]tokenField, len(keys))
	for i, k := range keys {
		fields[i] = readTokenField(attrs, k)
	}
	return UsageObservation{
		SourceKind:              "antigravity.gen_ai.usage",
		SessionID:               logAttrString(attrs, "gen_ai.conversation.id"),
		Status:                  telemetrycontract.StatusSuccess,
		Calls:                   1,
		Input:                   fields[0].ptr(),
		Output:                  fields[1].ptr(),
		CacheRead:               fields[2].ptr(),
		CacheWrite:              fields[3].ptr(),
		Reasoning:               fields[4].ptr(),
		ReasoningOverlapsOutput: true,
		InputDerivation:         telemetrycontract.InputDerivationReported,
		TokenStatus:             tokenStatusOf(fields...),
		MalformedFields:         malformedNames(keys, fields),
	}
}

// harnessVersionFromAttrs reads the harness version a native source
// reports: codex's app.version attribute, else the resource's
// service.version (Claude Code, Grok Build, Antigravity).
func harnessVersionFromAttrs(recordAttrs, resourceAttrs []*commonpb.KeyValue) string {
	if v := logAttrString(recordAttrs, "app.version"); v != "" {
		return v
	}
	return logAttrString(resourceAttrs, "service.version")
}

// logObservation builds the event form of a native log increment accepted
// by the rule for harness.
func logObservation(harness, scopeName, eventName string, record *logspb.LogRecord, resourceAttrs []*commonpb.KeyValue, inc usageIncrement) UsageObservation {
	attrs := record.GetAttributes()
	var obs UsageObservation
	switch harness {
	case "claude":
		obs = claudeObservation(eventName, attrs)
	case "codex":
		kind := "response_completed"
		switch {
		case eventName == codexAPIRequestEventName:
			kind = "api_request_failed"
		case inc.Status == telemetrycontract.StatusError:
			kind = "response_failed"
		}
		obs = codexObservation(attrs, kind)
		obs.SessionID = logAttrString(attrs, "conversation.id")
	case "gemini-cli":
		obs = geminiObservation(eventName, attrs)
	case "grok-build":
		obs = grokBuildObservation(eventName, attrs)
	case "antigravity":
		obs = antigravityObservation(record, attrs)
	default:
		obs = UsageObservation{SourceKind: harness + "." + eventName, Status: inc.Status, Calls: inc.Calls, TokenStatus: telemetrycontract.TokenStatusNotReported}
	}
	obs.Model = inc.Model
	obs.Identity, obs.SourceEventID = logRecordIdentity(scopeName, eventName, record)
	obs.SourceTime = logRecordSourceTime(record)
	obs.EventTime = obs.SourceTime
	obs.HarnessVersion = harnessVersionFromAttrs(attrs, resourceAttrs)
	return obs
}

// metricObservation builds the event form of a metric-sourced increment
// (copilot). Calls and tokens arrive as separate increments, so they are
// separate events with distinct source kinds. A token category absent from
// the batch is unknown, and input (inclusive at the source) is derived only
// when both cache categories were reported.
func metricObservation(inc usageIncrement, fingerprint string) UsageObservation {
	obs := UsageObservation{
		Identity:      telemetrycontract.SourceIdentityMetricInterval,
		SourceEventID: "met1:" + fingerprint,
		Model:         inc.Model,
		Status:        inc.Status,
		Calls:         inc.Calls,
		Temporality:   inc.temporality,
	}
	if inc.intervalEndNanos != 0 {
		obs.IntervalEnd = time.Unix(0, int64(inc.intervalEndNanos)).UTC()
		obs.SourceTime = obs.IntervalEnd
		obs.EventTime = obs.IntervalEnd
	}
	// An unknown interval start is omitted (interval_end and temporality
	// still mark the event as metric-derived, never per-request).
	if inc.intervalStartNanos != 0 {
		obs.IntervalStart = time.Unix(0, int64(inc.intervalStartNanos)).UTC()
	}
	if obs.IntervalEnd.IsZero() {
		obs.Temporality = ""
	} else if obs.Temporality == "" {
		obs.Temporality = telemetrycontract.TemporalityDelta
	}
	if inc.rawTokens == nil {
		obs.SourceKind = "copilot.metrics.calls"
		obs.TokenStatus = telemetrycontract.TokenStatusNotReported
		return obs
	}
	obs.SourceKind = "copilot.metrics.tokens"
	get := func(tokenType string) tokenField {
		n, ok := inc.rawTokens[tokenType]
		return tokenField{n: n, present: ok}
	}
	input, output := get(telemetrycontract.TokenTypeInput), get(telemetrycontract.TokenTypeOutput)
	cacheRead, cacheWrite := get(telemetrycontract.TokenTypeCacheRead), get(telemetrycontract.TokenTypeCacheWrite)
	reasoning := get(telemetrycontract.TokenTypeReasoning)
	fields := []tokenField{input, output, cacheRead, cacheWrite, reasoning}
	keys := []string{"input_tokens", "output_tokens", "cache_read.input_tokens", "cache_write.input_tokens", "reasoning.output_tokens"}
	if input.ok() && cacheRead.ok() && cacheWrite.ok() && cacheRead.n+cacheWrite.n > input.n {
		fields[0].malformed, fields[2].malformed, fields[3].malformed = true, true, true
	}
	obs.Output = fields[1].ptr()
	obs.CacheRead = fields[2].ptr()
	obs.CacheWrite = fields[3].ptr()
	obs.Reasoning = fields[4].ptr()
	obs.ReasoningOverlapsOutput = true
	obs.TokenStatus = tokenStatusOf(fields...)
	obs.MalformedFields = malformedNames(keys, fields)
	if fields[0].ok() && fields[2].ok() && fields[3].ok() {
		obs.Input = int64Ptr(input.n - cacheRead.n - cacheWrite.n)
		obs.InputDerivation = telemetrycontract.InputDerivationDerived
	}
	return obs
}

// CompositeSourceEventID returns a versioned composite source_event_id over
// parts (length-prefixed, so no two part lists collide). Producers outside
// this package (the hook handler) use it for vetted composite identities.
func CompositeSourceEventID(parts ...string) string {
	return "cmp1:" + lengthPrefixedHash(parts...)
}
