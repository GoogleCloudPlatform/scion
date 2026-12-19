// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package trigger

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// Trigger drainer, fire budget, and maintenance defaults (Stage 1 §4.3, §4.4,
// §6.1, §6.3, §6.4, rev 7.2, rev 7.4).
const (
	DefaultPollInterval   = 2 * time.Second
	DefaultHandlerTimeout = 150 * time.Second
	DefaultLeaseDuration  = 180 * time.Second
	DefaultMaxRows        = 500_000
	DefaultBatchSize      = 4
	DefaultMaxAge         = 72 * time.Hour
	DefaultMaxPermanent   = 5

	DefaultPerFireTimeout          = 30 * time.Second
	DefaultEventRuleBudget         = time.Second
	DefaultSystemOneEventAllowance = 2 * time.Second
	MaxSystemOneEventAllowance     = 5 * time.Second
	DefaultEventCompileBudget      = triggerrule.EventCompileBudget
	FireLeaseHorizon               = 10 * time.Minute
	HistoryRetention               = 7 * 24 * time.Hour
	MaxFireSubjectBytes            = 256

	DefaultReapBatchLimit      = 500
	DefaultReconcileBatchLimit = 500

	ExecutorKindTriggerDrainer   = "trigger_drainer"
	ExecutorIDPrefixTriggerEvent = "trigger_event:"

	// Content-free generic error texts persisted on trigger_events / trigger_fires.
	ErrEventDroppedByQueueLimits         = "dropped by queue limits"
	ErrEventProcessingFailed             = "processing failed"
	ErrFireRuleBudgetExhausted           = "rule budget exhausted"
	ErrFireRuleCompileBudgetExhausted    = triggerrule.SkipReasonCompileBudgetExhausted
	ErrFireRuleEvaluationFailed          = "rule evaluation failed"
	ErrFireRuleUncertain                 = "rule uncertain"
	ErrFireRuleNoLongerCompiles          = "rule no longer compiles"
	ErrFireSourceAssociationUnauthorized = "source association not authorized"
	ErrFireRecordedAuthorityRefused      = "author lacks trigger.create"
	AuditReasonInitiatorNotAuthorized    = "initiator_not_authorized"
	ErrFireSubjectBusy                   = "subject busy"
	ErrFireSubjectDispatchInProgress     = "subject dispatch in progress"
	ErrFireCoalesced                     = "coalesced"
	ErrFireCoalesceCancelled             = "coalesce cancelled"
	ErrFireDeferCancelled                = "defer cancelled"
	ErrFireStaleEvent                    = "stale event"
	ErrFireReapedDuringCoalesce          = "hub restarted during coalesce"
	ErrFireReapedDuringDefer             = "hub restarted during defer"
	ErrFireTargetAgentStillStarting      = "target agent still starting"
	ErrFireRateLimit                     = "rate limit"
	ErrFireConcurrencyLimit              = "concurrency limit"
	ErrFireProjectTriggerAgentCap        = "project trigger-agent cap"
	ErrFireEventTooOld                   = "event_too_old"

	// ReuseDeferBackoff is the bounded retry delay when a reuse target agent's
	// create launch is still in flight (Stage 3 §6.2 rev 1.16).
	ReuseDeferBackoff = 10 * time.Second
	// ReuseDeferTimeout bounds total deferral since the fire's first handling
	// before failing with ErrFireTargetAgentStillStarting.
	ReuseDeferTimeout = 10 * time.Minute

	// Closed-set skipped-fire metric reasons (§6.5, Stage 2 §7.4). Free-text
	// errors are never emitted as metric labels.
	FireSkipReasonRuleBudgetExhausted        = "rule_budget_exhausted"
	FireSkipReasonRuleCompileBudgetExhausted = "rule_compile_budget_exhausted"
	FireSkipReasonRuleEvaluationFailed       = "rule_evaluation_failed"
	FireSkipReasonRuleUncertain              = "rule_uncertain"
	FireSkipReasonRuleNoLongerCompiles       = "rule_no_longer_compiles"
	FireSkipReasonSubjectBusy                = "subject_busy"
	FireSkipReasonSubjectDispatchInProgress  = "subject_dispatch_in_progress"
	FireSkipReasonCoalesced                  = "coalesced"
	FireSkipReasonCoalesceCancelled          = "coalesce_cancelled"
	FireSkipReasonDeferCancelled             = "defer_cancelled"
	FireSkipReasonAgentNameInUse             = "agent_name_in_use"
	FireSkipReasonCommentRateLimited         = "comment_rate_limited"
	FireSkipReasonOfflineQueueFull           = "offline_queue_full"
	FireSkipReasonTriggerChanged             = "trigger_changed"
	FireSkipReasonEventDeleted               = "event_deleted"
	FireSkipReasonTargetDeleted              = "target_deleted"
	FireSkipReasonTargetNotRunning           = "target_not_running"
	FireSkipReasonRateLimit                  = "rate_limit"
	FireSkipReasonConcurrency                = "concurrency"
	FireSkipReasonProjectCap                 = "project_cap"
	FireSkipReasonEventTooOld                = "event_too_old"
	FireSkipReasonOther                      = "other"
)

// FireSkipReasons returns the closed set of skipped-fire metric reason labels
// in canonical order. Metrics recorders use this as the single source of truth
// so newly added FireSkipReason* constants are never silently bucketed as "other".
func FireSkipReasons() []string {
	return []string{
		FireSkipReasonRuleBudgetExhausted,
		FireSkipReasonRuleCompileBudgetExhausted,
		FireSkipReasonRuleEvaluationFailed,
		FireSkipReasonRuleUncertain,
		FireSkipReasonRuleNoLongerCompiles,
		FireSkipReasonSubjectBusy,
		FireSkipReasonSubjectDispatchInProgress,
		FireSkipReasonCoalesced,
		FireSkipReasonCoalesceCancelled,
		FireSkipReasonDeferCancelled,
		FireSkipReasonAgentNameInUse,
		FireSkipReasonCommentRateLimited,
		FireSkipReasonOfflineQueueFull,
		FireSkipReasonTriggerChanged,
		FireSkipReasonEventDeleted,
		FireSkipReasonTargetDeleted,
		FireSkipReasonTargetNotRunning,
		FireSkipReasonRateLimit,
		FireSkipReasonConcurrency,
		FireSkipReasonProjectCap,
		FireSkipReasonEventTooOld,
		FireSkipReasonOther,
	}
}

// FormatEventTooOldError formats the content-free skipped-fire error text
// for an event that exceeded the trigger's maximum event age bound.
func FormatEventTooOldError(ageSeconds, maxAgeSeconds int64) string {
	return fmt.Sprintf("%s: {\"age_seconds\":%d,\"max_age_seconds\":%d}", ErrFireEventTooOld, ageSeconds, maxAgeSeconds)
}

// IsEventTooOldReason reports whether errMsg is an event_too_old skip reason.
func IsEventTooOldReason(errMsg string) bool {
	trimmed := strings.TrimSpace(errMsg)
	return trimmed == ErrFireEventTooOld || strings.HasPrefix(trimmed, ErrFireEventTooOld+":")
}

// NormalizeFireSkipReason maps a skipped trigger fire's persisted error text
// onto a closed-set metric label value so label cardinality stays bounded.
func NormalizeFireSkipReason(errMsg string) string {
	if IsEventTooOldReason(errMsg) {
		return FireSkipReasonEventTooOld
	}
	switch strings.TrimSpace(errMsg) {
	case ErrFireRuleBudgetExhausted:
		return FireSkipReasonRuleBudgetExhausted
	case ErrFireRuleCompileBudgetExhausted:
		return FireSkipReasonRuleCompileBudgetExhausted
	case ErrFireRuleEvaluationFailed:
		return FireSkipReasonRuleEvaluationFailed
	case ErrFireRuleUncertain:
		return FireSkipReasonRuleUncertain
	case ErrFireRuleNoLongerCompiles:
		return FireSkipReasonRuleNoLongerCompiles
	case ErrFireSubjectBusy:
		return FireSkipReasonSubjectBusy
	case ErrFireSubjectDispatchInProgress:
		return FireSkipReasonSubjectDispatchInProgress
	case ErrFireCoalesced:
		return FireSkipReasonCoalesced
	case ErrFireCoalesceCancelled:
		return FireSkipReasonCoalesceCancelled
	case ErrFireDeferCancelled:
		return FireSkipReasonDeferCancelled
	case "agent name in use":
		return FireSkipReasonAgentNameInUse
	case "comment rate limited":
		return FireSkipReasonCommentRateLimited
	case ErrFireOfflineQueueFull:
		return FireSkipReasonOfflineQueueFull
	case ErrFireTriggerChanged:
		return FireSkipReasonTriggerChanged
	case ErrFireEventDeleted:
		return FireSkipReasonEventDeleted
	case ErrFireTargetDeleted:
		return FireSkipReasonTargetDeleted
	case ErrFireTargetNotRunning:
		return FireSkipReasonTargetNotRunning
	case ErrFireRateLimit:
		return FireSkipReasonRateLimit
	case ErrFireConcurrencyLimit:
		return FireSkipReasonConcurrency
	case ErrFireProjectTriggerAgentCap:
		return FireSkipReasonProjectCap
	default:
		return FireSkipReasonOther
	}
}

// DispatcherMetrics observes terminal trigger fire outcomes with bounded labels.
// skipReason is empty for non-skipped statuses and a FireSkipReason* constant
// when status == store.TriggerFireStatusSkipped.
type DispatcherMetrics interface {
	RecordTriggerFire(actionType, status, skipReason string)
}

// NoMatchMetrics is an optional interface that DispatcherMetrics implementations
// may satisfy to observe persisted no-match event summaries and rate-limit
// sampling with bounded source_kind labels (ptone/scion#9780 P2).
type NoMatchMetrics interface {
	RecordNoMatchEvent(sourceKind string, sampled bool)
}

// Core is the narrow capability interface package hub/trigger consumes from
// package hub without importing package hub (Stage 1 §11 D-S1-1(c)).
type Core interface {
	Fire(ctx context.Context, req hubfire.FireRequest) hubfire.FireOutcome
	Experiment(name string) bool
}

// FireAdmitter is an optional interface Core implementations may satisfy so
// long-running trigger fires (such as message --wake) register with hub
// shutdown admission and receive hub shutdown-abort signals while remaining
// bounded by itemCtx (the queue item's lifetime, Stage 1 ledger L3).
//
// admittedCtx preserves the caller's per-fire deadline alongside any abort
// values; abortCtx carries ONLY the real abort signal (hub shutdown + queue
// item lifetime, never the per-fire deadline) so Detach can outlive a wake
// resume longer than PerFireTimeout without outliving shutdown or itemCtx.
type FireAdmitter interface {
	AdmitFire(ctx, itemCtx context.Context) (admittedCtx, abortCtx context.Context, cleanup func(), ok bool)
}

// SourceAuthorizer is an optional interface Core implementations may satisfy
// to verify source-level authorization (such as external app installation
// association on the project) once per event before any
// matched rule fires. Returning authorized == false with err == nil records
// every matched candidate fire on the event as refused and marks the event
// processed; returning a non-nil err treats the check as interrupted (for
// example drainer context cancellation) so the queue item retries. For source
// kinds with SourceKindPolicy.RequiresAssociationAuth, a Core that does not
// implement SourceAuthorizer fails closed with a retryable internal error
// rather than firing.
type SourceAuthorizer interface {
	AuthorizeEventSource(ctx context.Context, ev *store.TriggerEvent) (authorized bool, err error)
}

// RecordedAuthorityChecker is an optional interface Core implementations may
// satisfy to verify a System One-bearing trigger's recorded authorizing
// principal before any model evaluation or egress (T2 M1). Returning a
// non-empty refusal with err == nil records a zero-I/O refused fire; returning
// a non-nil err retries the queue item with backoff without recording a
// terminal refusal and with zero provider I/O. Never called for CEL-only
// triggers.
type RecordedAuthorityChecker interface {
	CheckRecordedAuthority(ctx context.Context, tr *store.Trigger) (refusal string, err error)
}

// EventEvaluationOutcome summarizes the candidate-loop outcome for an event
// before it is marked processed.
type EventEvaluationOutcome struct {
	MatchCount      int
	FireCount       int
	AnyFireRecorded bool
}

// PostEvaluationHook is an optional interface Core implementations may satisfy
// to observe an event once after all candidate rules have been evaluated (and
// before the event is marked processed).
type PostEvaluationHook interface {
	OnEventEvaluated(ctx context.Context, ev *store.TriggerEvent, outcome EventEvaluationOutcome, attempts int)
}

// SourceEnricher is an optional interface Core implementations may satisfy to
// enrich a trigger event with source-fetched facts once per event before rule
// evaluation (Stage 3 §5.5). It aliases source.Enricher so the drainer and
// provider-free source seam share the exact same interface type.
type SourceEnricher = source.Enricher

// ReuseMessageRenderer is an optional interface Core implementations may
// satisfy to render a dispatch_agent trigger's reuseMessage template slot
// (triggertemplate.SlotMessage) with full project/source template variables
// for subject_mode="reuse" delivery (Stage 3 §6.2).
type ReuseMessageRenderer interface {
	RenderReuseMessage(ctx context.Context, req hubfire.FireRequest) (text string, refusal *hubfire.FireOutcome, err error)
}

// PreFireRefuser is an optional interface Core implementations may satisfy to
// refuse a matched trigger fire before fire-row claiming, coalescing, deferral,
// or subject reuse (for example, source-specific bot/own-App identity guards).
// Returning refused == true records the fire as refused with the sanitized
// reason (and optional auditReason) and skips claiming, coalescing, and reuse.
type PreFireRefuser interface {
	PreFireRefusal(ctx context.Context, tr *store.Trigger, act store.TriggerAction, ev *hubfire.FireEvent) (reason, auditReason string, refused bool)
}

// FireOutcomeNotifier is an optional interface Core implementations may satisfy
// to send failure notifications (Stage 2 §10) after a terminal trigger_fires
// row has been persisted, always outside any database transaction.
type FireOutcomeNotifier interface {
	NotifyFireOutcome(ctx context.Context, tr *store.Trigger, fire *store.TriggerFire, outcome hubfire.FireOutcome)
}

// RepeatedErrorPolicy is an optional interface Core implementations may satisfy
// to react to a persisted error outcome after counters were flushed, outside any tx.
type RepeatedErrorPolicy interface {
	AfterErrorOutcome(ctx context.Context, triggerID, eventID, fireID string)
}

type triggerActionKey struct {
	triggerID   string
	actionIndex int
}

func firstTriggerActionType(tr *store.Trigger) string {
	if tr == nil {
		return "unknown"
	}
	if actions, err := Actions(*tr); err == nil && len(actions) > 0 {
		return actions[0].Type
	}
	if t := strings.TrimSpace(tr.ActionType); t != "" {
		return t
	}
	return "unknown"
}

// DispatcherConfig configures a trigger event Dispatcher.
type DispatcherConfig struct {
	Core               Core
	Store              store.TriggerStore
	Storage            func() storage.Storage
	SubjectClaims      SubjectClaims
	SourceKinds        map[string]SourceKindPolicy
	Queue              durablequeue.Queue
	TxRunner           func(ctx context.Context, fn func(ctx context.Context, tx store.Tx, ts store.TriggerStore) error) error
	Rules              *triggerrule.Rules
	RuleMetrics        RuleEvalMetrics
	FireAudit          FireAuditSink
	PerFireTimeout     time.Duration
	RuleBudget         time.Duration
	SystemOneAllowance time.Duration
	CompileBudget      time.Duration
	Metrics            DispatcherMetrics
	Logger             *slog.Logger
	Now                func() time.Time
	// RuleNow is a test-only clock override for ruleengine eval/compile timing.
	// Production callers must leave RuleNow nil.
	RuleNow func() time.Time
}

// DrainerOptions configures a durablequeue.Drainer driving a Dispatcher.
type DrainerOptions struct {
	QueueStore          store.DurableQueueStore
	Queue               durablequeue.Queue
	Owner               string
	PollInterval        time.Duration
	LeaseDuration       time.Duration
	HandlerTimeout      time.Duration
	BatchSize           int
	MaxRows             int
	MaxPermanent        int
	MaxAge              time.Duration
	MaintenanceInterval time.Duration
	ShutdownBudget      time.Duration
	Metrics             durablequeue.Metrics
}

// Dispatcher consumes trigger.event items from durablequeue, matches active
// triggers, claims idempotent trigger_fires rows, invokes Core.Fire, and marks
// trigger_events rows processed (§6.3).
//
// Rule evaluation uses pkg/ruleengine's shared ChainRun (with engine-level
// post-return deadline enforcement, L1) over one aggregate per-event
// BudgetTracker shared across CEL and System One elements. Without a memo,
// redelivery re-evaluates from element 1; a crash after a provider call may
// repeat the provider call (t2-p2-trigger-binding-amendment §2.8).
type Dispatcher struct {
	core               Core
	store              store.TriggerStore
	storageFn          func() storage.Storage
	claims             SubjectClaims
	sourceKinds        map[string]SourceKindPolicy
	queue              durablequeue.Queue
	txRunner           func(ctx context.Context, fn func(ctx context.Context, tx store.Tx, ts store.TriggerStore) error) error
	rules              *triggerrule.Rules
	ruleMetrics        RuleEvalMetrics
	fireAudit          FireAuditSink
	perFireTimeout     time.Duration
	ruleBudget         time.Duration
	systemOneAllowance time.Duration
	compileBudget      time.Duration
	metrics            DispatcherMetrics
	logger             *slog.Logger
	now                func() time.Time
	ruleNow            func() time.Time
	noMatchLimiter     *noMatchLimiter
	noMatchSummaryFn   func([]CandidateTrace, int, int) ([]byte, bool)

	statsMu       sync.Mutex
	evalStats     map[RuleEvalKey]RuleEvalBucket
	compileMisses map[string]int64
}

// NewDispatcher validates cfg and constructs a Dispatcher.
func NewDispatcher(cfg DispatcherConfig) (*Dispatcher, error) {
	if cfg.Core == nil {
		return nil, errors.New("trigger: dispatcher requires Core")
	}
	if cfg.Store == nil {
		return nil, errors.New("trigger: dispatcher requires Store")
	}
	perFire := cfg.PerFireTimeout
	if perFire <= 0 {
		perFire = DefaultPerFireTimeout
	}
	ruleBudget := cfg.RuleBudget
	if ruleBudget <= 0 {
		ruleBudget = DefaultEventRuleBudget
	}
	soAllowance := cfg.SystemOneAllowance
	if soAllowance < 0 {
		return nil, fmt.Errorf("trigger: SystemOneAllowance must be >= 0, got %s", soAllowance)
	}
	if soAllowance == 0 {
		soAllowance = DefaultSystemOneEventAllowance
	}
	if soAllowance > MaxSystemOneEventAllowance {
		return nil, fmt.Errorf("trigger: SystemOneAllowance %s exceeds maximum %s", soAllowance, MaxSystemOneEventAllowance)
	}
	compileBudget := cfg.CompileBudget
	if compileBudget <= 0 {
		compileBudget = DefaultEventCompileBudget
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	fireAudit := cfg.FireAudit
	if fireAudit == nil {
		fireAudit = NewSlogAuditSink(SlogAuditConfig{Now: nowFn})
	}
	return &Dispatcher{
		core:               cfg.Core,
		store:              cfg.Store,
		storageFn:          cfg.Storage,
		claims:             cfg.SubjectClaims,
		sourceKinds:        maps.Clone(cfg.SourceKinds),
		queue:              cfg.Queue,
		txRunner:           cfg.TxRunner,
		rules:              cfg.Rules,
		ruleMetrics:        cfg.RuleMetrics,
		fireAudit:          fireAudit,
		perFireTimeout:     perFire,
		ruleBudget:         ruleBudget,
		systemOneAllowance: soAllowance,
		compileBudget:      compileBudget,
		metrics:            cfg.Metrics,
		logger:             logger,
		now:                nowFn,
		ruleNow:            cfg.RuleNow,
		noMatchLimiter:     newNoMatchLimiter(DefaultNoMatchSummaryLimitPerWindow, DefaultNoMatchSummaryWindow, DefaultNoMatchLimiterMaxEntries),
		noMatchSummaryFn:   BuildNoMatchSummary,
		evalStats:          make(map[RuleEvalKey]RuleEvalBucket),
		compileMisses:      make(map[string]int64),
	}, nil
}

// RuleEvalStats returns a point-in-time snapshot of per-(dialect, class) rule
// evaluation counts and durations observed by this Dispatcher.
func (d *Dispatcher) RuleEvalStats() map[RuleEvalKey]RuleEvalBucket {
	if d == nil {
		return nil
	}
	d.statsMu.Lock()
	defer d.statsMu.Unlock()
	out := make(map[RuleEvalKey]RuleEvalBucket, len(d.evalStats))
	maps.Copy(out, d.evalStats)
	return out
}

func (d *Dispatcher) recordRuleEval(ctx context.Context, dialect, class string, elapsed time.Duration) {
	if d == nil {
		return
	}
	dName := normalizeMetricDialect(dialect, d.rules)
	cName := normalizeMetricClass(class)
	dur := max(elapsed, time.Duration(0))

	d.statsMu.Lock()
	key := RuleEvalKey{Dialect: dName, Class: cName}
	b := d.evalStats[key]
	b.Count++
	b.TotalDuration += dur
	d.evalStats[key] = b
	d.statsMu.Unlock()

	if d.ruleMetrics != nil {
		d.ruleMetrics.ObserveRuleEval(ctx, dName, cName, dur)
	}
}

func (d *Dispatcher) recordFireMetric(actionType, status, errMsg string) {
	if d == nil || d.metrics == nil {
		return
	}
	skipReason := ""
	if status == store.TriggerFireStatusSkipped {
		skipReason = NormalizeFireSkipReason(errMsg)
	}
	d.metrics.RecordTriggerFire(actionType, status, skipReason)
}

func (d *Dispatcher) recordNoMatchMetric(sourceKind string, sampled bool) {
	if d == nil || d.metrics == nil {
		return
	}
	if nm, ok := d.metrics.(NoMatchMetrics); ok {
		nm.RecordNoMatchEvent(sourceKind, sampled)
	}
}

// RuleCompileMissStats returns a point-in-time snapshot of per-dialect rule
// cache compile misses observed by this Dispatcher.
func (d *Dispatcher) RuleCompileMissStats() map[string]int64 {
	if d == nil {
		return nil
	}
	d.statsMu.Lock()
	defer d.statsMu.Unlock()
	out := make(map[string]int64, len(d.compileMisses))
	maps.Copy(out, d.compileMisses)
	return out
}

func (d *Dispatcher) recordRuleCompileMiss(ctx context.Context, dialect string) {
	if d == nil {
		return
	}
	dName := normalizeMetricDialect(dialect, d.rules)

	d.statsMu.Lock()
	d.compileMisses[dName]++
	d.statsMu.Unlock()

	if cm, ok := d.ruleMetrics.(RuleCompileMissMetrics); ok {
		cm.ObserveRuleCompileMiss(ctx, dName)
	}
}

// NewDrainer constructs the trigger.event durablequeue.Drainer with Stage 1
// §6.1 / §6.3 / rev 7.2 / rev 7.4 bounds: HandlerTimeout 150s, LeaseDuration
// 180s, MaxRows 500_000 (explicit), BatchSize 4, MaxAge 72h, MaxPermanent 5,
// Enabled gated on Core.Experiment(experiments.Triggers), and OnDrop marking
// dropped trigger_events rows failed.
func (d *Dispatcher) NewDrainer(opts DrainerOptions) (*durablequeue.Drainer, error) {
	if d == nil {
		return nil, errors.New("trigger: dispatcher is nil")
	}
	if opts.QueueStore == nil {
		return nil, errors.New("trigger: drainer requires QueueStore")
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = DefaultPollInterval
	}
	handlerTimeout := opts.HandlerTimeout
	if handlerTimeout <= 0 {
		handlerTimeout = DefaultHandlerTimeout
	}
	leaseDur := opts.LeaseDuration
	if leaseDur <= 0 {
		leaseDur = DefaultLeaseDuration
	}
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	maxRows := opts.MaxRows
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}
	maxPerm := opts.MaxPermanent
	if maxPerm <= 0 {
		maxPerm = DefaultMaxPermanent
	}
	maxAge := opts.MaxAge
	if maxAge <= 0 {
		maxAge = DefaultMaxAge
	}
	// Startup validation (t2-p2-trigger-binding-amendment §2.6): ensure
	// HandlerTimeout > max event tracker budget + per-fire budget and
	// HandlerTimeout < LeaseDuration so a setting change cannot break lease
	// bounds.
	minHandler := d.ruleBudget + d.systemOneAllowance + d.perFireTimeout
	if handlerTimeout <= minHandler {
		return nil, fmt.Errorf("trigger: HandlerTimeout (%s) must exceed ruleBudget + systemOneAllowance + perFireTimeout (%s)", handlerTimeout, minHandler)
	}
	if handlerTimeout >= leaseDur {
		return nil, fmt.Errorf("trigger: HandlerTimeout (%s) must be less than LeaseDuration (%s)", handlerTimeout, leaseDur)
	}

	return durablequeue.NewDrainer(durablequeue.DrainerConfig{
		Store:   opts.QueueStore,
		Queue:   opts.Queue,
		Kind:    EventQueueKind,
		Handler: d.HandleItem,
		Owner:   opts.Owner,
		Enabled: func() bool {
			return d.core.Experiment(experiments.Triggers)
		},
		PollInterval:        poll,
		LeaseDuration:       leaseDur,
		HandlerTimeout:      handlerTimeout,
		BatchSize:           batchSize,
		FairByProject:       true,
		MaxRows:             maxRows,
		MaxPermanent:        maxPerm,
		MaxAge:              maxAge,
		MaintenanceInterval: opts.MaintenanceInterval,
		ShutdownBudget:      opts.ShutdownBudget,
		OnDrop:              d.onQueueDrop,
		Metrics:             opts.Metrics,
		Logger:              d.logger,
		Now:                 d.now,
	})
}

func (d *Dispatcher) onQueueDrop(ctx context.Context, dropped []durablequeue.Item, reason string) {
	errMsg := ErrEventDroppedByQueueLimits
	if reason == durablequeue.DropReasonPoison {
		errMsg = ErrEventProcessingFailed
	}
	now := d.now().UTC()
	for _, it := range dropped {
		if it.DedupKey == "" {
			continue
		}
		if err := d.store.MarkTriggerEventFailed(ctx, it.DedupKey, now, errMsg); err != nil &&
			!errors.Is(err, store.ErrNotFound) && !errors.Is(err, store.ErrInvalidInput) {
			d.logger.Warn("trigger: failed to mark dropped event failed",
				"eventID", it.DedupKey, "reason", reason, "error", err)
		}
	}
}

// HandleItem processes one leased trigger.event queue item (§6.3).
func (d *Dispatcher) HandleItem(ctx context.Context, item durablequeue.Item, lease durablequeue.Lease) durablequeue.Result {
	var qp EventQueuePayload
	if err := json.Unmarshal(item.Payload, &qp); err != nil || qp.Version != EventQueuePayloadVersion || qp.EventID == "" {
		return durablequeue.Result{
			Permanent: true,
			Err:       errors.New("trigger: invalid event queue payload"),
		}
	}

	ev, err := d.store.GetTriggerEvent(ctx, qp.EventID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return durablequeue.Result{Done: true}
		}
		d.logger.Warn("trigger: failed to load trigger event", "eventID", qp.EventID, "error", err)
		return durablequeue.Result{Err: errors.New("trigger: load event failed")}
	}
	if ev.Status != store.TriggerEventStatusPending {
		return durablequeue.Result{Done: true}
	}
	sourcePolicy, ok := d.sourceKindPolicy(ev.SourceKind)
	if !ok {
		// Fail closed for unregistered source kinds so a missing policy
		// registration can never bypass association authorization or gates.
		d.logger.Warn("trigger: unregistered source kind",
			"sourceKind", ev.SourceKind, "eventID", ev.ID, "projectID", ev.ProjectID)
		return durablequeue.Result{
			RetryAt: d.now().UTC().Add(time.Minute),
			Err:     errors.New("trigger: unregistered source kind"),
		}
	}
	if !d.isSourceKindEnabled(ctx, sourcePolicy) {
		// While a source kind's gate is off, queued events wait without
		// counting toward poison drops.
		return durablequeue.Result{
			RetryAt: d.now().UTC().Add(time.Minute),
			Err:     errors.New("trigger: source kind disabled"),
		}
	}

	candidates, err := d.loadActiveTriggers(ctx, ev.ProjectID, ev.SourceKind, ev.SourceID)
	if err != nil {
		d.logger.Warn("trigger: failed to list active triggers",
			"eventID", ev.ID, "projectID", ev.ProjectID, "sourceKind", ev.SourceKind, "sourceID", ev.SourceID, "error", err)
		return durablequeue.Result{Err: errors.New("trigger: list candidates failed")}
	}

	baseEventPtr := FireEventFromStored(ev, nil)
	trigPtrs := make([]*store.Trigger, len(candidates))
	for i := range candidates {
		trigPtrs[i] = &candidates[i]
	}

	var (
		sourceAuth SourceAuthorizer
		enricher   SourceEnricher
		recAuth    RecordedAuthorityChecker
	)
	if sa, ok := d.core.(SourceAuthorizer); ok {
		sourceAuth = sa
	}
	if enr, ok := d.core.(SourceEnricher); ok {
		enricher = enr
	}
	if ra, ok := d.core.(RecordedAuthorityChecker); ok {
		recAuth = ra
	}

	eventRuleBudget := d.ruleBudget
	if anyMatchingCandidateHasSystemOne(candidates, ev.Type) {
		eventRuleBudget += d.systemOneAllowance
	}

	onBeforeIO := func(ioCtx context.Context) error {
		if lease == nil {
			return nil
		}
		held, lErr := lease.Renew(ioCtx)
		if lErr != nil {
			return errors.New("trigger: renew queue lease failed")
		}
		if !held {
			return errors.New("trigger: queue lease lost")
		}
		return nil
	}

	evalRes, evalErr := Evaluate(ctx, EvalInput{
		Event:         baseEventPtr,
		StoredEvent:   ev,
		Triggers:      trigPtrs,
		Budget:        eventRuleBudget,
		CompileBudget: d.compileBudget,
		Mode:          EvalLive,
	}, EvalDeps{
		Rules:                    d.rules,
		Store:                    d.store,
		SubjectClaims:            d.claims,
		SourcePolicy:             &sourcePolicy,
		Experiment:               d.core.Experiment,
		SourceAuthorizer:         sourceAuth,
		SourceEnricher:           enricher,
		RecordedAuthorityChecker: recAuth,
		Logger:                   d.logger,
		Now:                      d.now,
		RuleNow:                  d.ruleNow,
		OnBeforeIO:               onBeforeIO,
		OnEnriched: func(eCtx context.Context, attrs map[string]string, lists map[string][]string) error {
			ev.Attributes = attrs
			ev.Lists = lists
			if uErr := d.store.UpdateTriggerEventAttributes(eCtx, ev.ID, ev.Attributes, ev.Lists); uErr != nil &&
				!errors.Is(uErr, store.ErrNotFound) {
				d.logger.Warn("trigger: failed to persist enriched event attributes",
					"eventID", ev.ID, "projectID", ev.ProjectID, "error", uErr)
				return errors.New("trigger: persist enriched attributes failed")
			}
			return nil
		},
		OnRuleEval: func(eCtx context.Context, dialect, class string, elapsed time.Duration) {
			d.recordRuleEval(eCtx, dialect, class, elapsed)
		},
		OnCompileMiss: func(dialect string) {
			d.recordRuleCompileMiss(ctx, dialect)
		},
	})
	if evalErr != nil {
		return durablequeue.Result{Err: evalErr}
	}

	baseEvent := *evalRes.EnrichedEvent
	var rawPayload []byte
	if ev.Payload != "" {
		rawPayload = []byte(ev.Payload)
	}

	var (
		matchCount            int
		fireCount             int
		hadAnyFire            bool
		webhookEPChecked      bool
		webhookEP             *store.WebhookEndpoint
		earliestRetryAt       time.Time
		stillCoalescingFires  = make(map[triggerActionKey]bool)
		overflowPreviewLoaded bool
		overflowPreview       []byte
	)

	for _, cand := range evalRes.Candidates {
		if ctx.Err() != nil {
			return durablequeue.Result{Err: errors.New("trigger: event handler canceled")}
		}
		tr := cand.TriggerObj
		if tr == nil {
			continue
		}

		switch cand.Outcome {
		case CandidateOutcomeNoMatch:
			continue
		case CandidateOutcomeSkipped:
			if cand.SourceRefused || cand.RefusedByAuthority {
				if cand.SourceRefused || cand.CountAsMatch {
					matchCount++
				}
				hadAnyFire = true
				if rErr := d.recordDirectFire(
					ctx, tr, ev, cand.FireSubject,
					store.TriggerFireStatusRefused, cand.SkipReason,
					cand.MatchedThrough, cand.DecidedDialect, cand.RuleTraceJSON, cand.AuditReason,
				); rErr != nil {
					return durablequeue.Result{Err: errors.New("trigger: record refused fire failed")}
				}
				continue
			}
			if cand.Reason == CandidateReasonCorruptActions {
				matchCount++
			}
			hadAnyFire = true
			if rErr := d.recordDirectFire(
				ctx, tr, ev, cand.FireSubject,
				store.TriggerFireStatusSkipped, cand.SkipReason,
				cand.MatchedThrough, cand.DecidedDialect, cand.RuleTraceJSON, cand.AuditReason,
			); rErr != nil {
				return durablequeue.Result{Err: errors.New("trigger: record skipped fire failed")}
			}
			continue
		case CandidateOutcomeMatched:
			// Proceed to side-effect execution below.
		default:
			continue
		}

		matchCount++
		hadAnyFire = true

		matchedThrough := cand.MatchedThrough
		decidedDialect := cand.DecidedDialect
		ruleTraceStr := cand.RuleTraceJSON
		fireSubject := cand.FireSubject
		actions := cand.ResolvedActs

		trigRef := hubfire.FireTriggerRef{
			ID:                      tr.ID,
			Name:                    tr.Name,
			SubjectMode:             tr.SubjectMode,
			MaxFiresPerMinute:       tr.MaxFiresPerMinute,
			MaxConcurrentDispatches: tr.MaxConcurrentDispatches,
			MaxEventAgeSeconds:      tr.MaxEventAgeSeconds,
			FireSubject:             fireSubject,
		}

		isErrStatus := func(s string) bool {
			return s == store.TriggerFireStatusFailed ||
				s == store.TriggerFireStatusRefused ||
				s == store.TriggerFireStatusExpired
		}
		isConsecErrStatus := func(s string) bool {
			return s == store.TriggerFireStatusFailed ||
				s == store.TriggerFireStatusRefused
		}
		var (
			trigRecordedCount    int
			trigAggStatus        string
			trigAggErr           string
			trigAggTime          time.Time
			hasNonNeutralConsec  bool
			nonNeutralErrStatus  string
			nonNeutralErrFireID  string
			hasUnflushedTerminal bool
			hasUnflushedNeutral  bool
			unflushedErrStatus   string
			unflushedErrFireID   string
		)
		notePriorTerminal := func(existing *store.TriggerFire) {
			if existing != nil && !existing.CounterFlushed {
				hasUnflushedTerminal = true
				if unflushedErrStatus == "" && isConsecErrStatus(existing.Status) {
					unflushedErrStatus = existing.Status
					unflushedErrFireID = existing.ID
				}
			}
		}
		recordTrigOutcome := func(status, errMsg, fireID string, at time.Time, neutral ...bool) {
			isNeutral := len(neutral) > 0 && neutral[0]
			trigRecordedCount++
			if at.After(trigAggTime) {
				trigAggTime = at
			}
			if !isNeutral && isConsecErrStatus(status) && !hasNonNeutralConsec {
				hasNonNeutralConsec = true
				nonNeutralErrStatus = status
				nonNeutralErrFireID = fireID
			}
			switch {
			case trigAggStatus == "":
				trigAggStatus = status
				trigAggErr = errMsg
			case isErrStatus(status):
				if !isErrStatus(trigAggStatus) {
					trigAggStatus = status
					trigAggErr = errMsg
				}
			case status == store.TriggerFireStatusFired && !isErrStatus(trigAggStatus):
				trigAggStatus = status
				trigAggErr = ""
			}
		}
		flushTrigCounters := func() {
			if trigRecordedCount == 0 && !hasUnflushedTerminal {
				return
			}
			writeCtx, cancelWrite := storeWriteContext(ctx)
			defer cancelWrite()
			neutralFlush := !hasNonNeutralConsec && unflushedErrStatus == "" && (isConsecErrStatus(trigAggStatus) || hasUnflushedNeutral)
			var flushOpts []store.FireCounterOption
			if neutralFlush {
				flushOpts = []store.FireCounterOption{{NeutralForAutoPause: true}}
			}
			if rErr := d.store.FlushTriggerEventCounters(writeCtx, tr.ID, ev.ID, trigAggTime, trigAggStatus, trigAggErr, flushOpts...); rErr != nil {
				d.logger.Warn("trigger: failed to update trigger fire counters",
					"triggerID", tr.ID, "eventID", ev.ID, "error", rErr)
				return
			}
			if neutralFlush {
				return
			}
			policyStatus := ""
			policyFireID := ""
			switch {
			case hasNonNeutralConsec:
				policyStatus = nonNeutralErrStatus
				policyFireID = nonNeutralErrFireID
			case unflushedErrStatus != "":
				policyStatus = unflushedErrStatus
				policyFireID = unflushedErrFireID
			}
			d.afterErrorOutcome(writeCtx, tr.ID, ev.ID, policyFireID, policyStatus)
		}

		// Shared per-(trigger, event) rate-limit decision so all sibling actions
		// of one matched event agree on admission (action-arrays §3.5).
		var eventRateDecision hubfire.EventRateDecision
		trigRef.RateDecision = &eventRateDecision

		for actionIdx, act := range actions {
			if ctx.Err() != nil {
				flushTrigCounters()
				return durablequeue.Result{Err: errors.New("trigger: event handler canceled")}
			}

			actionTrigRef := trigRef
			actionTrigRef.ActionIndex = actionIdx
			actionTrigRef.HasSystemOne = cand.HasSystemOne
			actionTrigRef.RuleProposalsSnapshot = cand.RuleProposalsSnapshot

			// Refuse guarded actions for stale events (attributes.stale == "true")
			// from a replay-protected source. Passive actions (message) still
			// receive stale events. Checked per action before coalescing or
			// subject reuse so stale deliveries never coalesce, wake, or dispatch,
			// while passive sibling actions still run.
			if ActionSubjectToPreFireGuards(act) && ev.Attributes["stale"] == "true" {
				replayProtected, rpErr := d.isEventSourceReplayProtected(ctx, ev, &webhookEPChecked, &webhookEP)
				if rpErr != nil {
					flushTrigCounters()
					d.logger.Warn("trigger: failed to check source replay protection for stale event",
						"eventID", ev.ID, "sourceKind", ev.SourceKind, "sourceID", ev.SourceID, "error", rpErr)
					return durablequeue.Result{Err: errors.New("trigger: stale check failed")}
				}
				if replayProtected {
					claimedDirect, directFireID, rErr := d.recordActionDirectFire(
						ctx, tr, ev, actionIdx, act.Type, fireSubject,
						store.TriggerFireStatusRefused, ErrFireStaleEvent,
						matchedThrough, decidedDialect, ruleTraceStr, "stale_event", false,
					)
					if rErr != nil {
						flushTrigCounters()
						return durablequeue.Result{Err: errors.New("trigger: record refused fire failed")}
					}
					if claimedDirect {
						recordTrigOutcome(store.TriggerFireStatusRefused, ErrFireStaleEvent, directFireID, d.now().UTC(), true)
					} else {
						hasUnflushedTerminal = true
						hasUnflushedNeutral = true
					}
					continue
				}
			}

			// Source-specific pre-fire refusals (e.g. own-App / unknown-identity
			// bot guards) run per action after stale refusal so refusal reasons stay
			// deterministic, and before claiming, coalescing, deferral, or subject reuse.
			if refuser, ok := d.core.(PreFireRefuser); ok {
				if reason, auditReason, refused := refuser.PreFireRefusal(ctx, tr, act, &baseEvent); refused {
					status := store.TriggerFireStatusRefused
					if IsEventTooOldReason(reason) {
						status = store.TriggerFireStatusSkipped
					}
					claimedDirect, directFireID, rErr := d.recordActionDirectFire(
						ctx, tr, ev, actionIdx, act.Type, fireSubject,
						status, reason,
						matchedThrough, decidedDialect, ruleTraceStr, auditReason, false,
					)
					if rErr != nil {
						flushTrigCounters()
						return durablequeue.Result{Err: errors.New("trigger: record refused fire failed")}
					}
					if claimedDirect {
						recordTrigOutcome(status, reason, directFireID, d.now().UTC(), true)
					} else {
						hasUnflushedTerminal = true
						if isConsecErrStatus(status) {
							hasUnflushedNeutral = true
						}
					}
					continue
				}
			}

			if lease != nil {
				held, lErr := lease.Renew(ctx)
				if lErr != nil {
					flushTrigCounters()
					return durablequeue.Result{Err: errors.New("trigger: renew queue lease failed")}
				}
				if !held {
					flushTrigCounters()
					return durablequeue.Result{Err: errors.New("trigger: queue lease lost")}
				}
			}
			claimNow := d.now().UTC()
			fire := store.TriggerFire{
				ID:                   uuid.NewString(),
				ProjectID:            tr.ProjectID,
				TriggerID:            tr.ID,
				EventID:              ev.ID,
				Subject:              fireSubject,
				ActionType:           act.Type,
				ActionIndex:          actionIdx,
				Status:               store.TriggerFireStatusFiring,
				MatchedThrough:       matchedThrough,
				DecidedDialect:       decidedDialect,
				RuleTrace:            ruleTraceStr,
				ExecutorKind:         ExecutorKindTriggerDrainer,
				ExecutorID:           ExecutorIDPrefixTriggerEvent + ev.ID,
				LeaseUntil:           claimNow.Add(FireLeaseHorizon),
				StartedAt:            claimNow,
				CreatedAt:            claimNow,
				InitiatorAttribution: tr.InitiatorAttribution,
			}

			var (
				claimed     bool
				promoted    bool
				skippedBusy bool
				existing    *store.TriggerFire
				cErr        error
			)
			if tr.CoalesceWindowSeconds > 0 {
				notBefore := claimNow.Add(time.Duration(tr.CoalesceWindowSeconds) * time.Second)
				var superseded []store.TriggerFire
				claimed, promoted, superseded, existing, cErr = d.store.ClaimTriggerFireCoalescing(ctx, &fire, ErrFireCoalesced, claimNow, notBefore)
				if len(superseded) > 0 {
					writeCtx, cancelWrite := storeWriteContext(ctx)
					for _, sf := range superseded {
						d.recordFireMetric(sf.ActionType, store.TriggerFireStatusSkipped, ErrFireCoalesced)
						if rErr := d.store.FlushTriggerEventCounters(writeCtx, tr.ID, sf.EventID, claimNow, store.TriggerFireStatusSkipped, ErrFireCoalesced); rErr != nil {
							d.logger.Warn("trigger: failed to update superseded coalesced fire counters",
								"triggerID", tr.ID, "fireID", sf.ID, "error", rErr)
						}
						if d.fireAudit != nil {
							d.fireAudit.RecordFire(writeCtx, FireAuditRecord{
								ProjectID:      tr.ProjectID,
								TriggerID:      tr.ID,
								EventID:        sf.EventID,
								FireID:         sf.ID,
								ActionIndex:    sf.ActionIndex,
								ActionType:     sf.ActionType,
								Status:         store.TriggerFireStatusSkipped,
								MatchedThrough: sf.MatchedThrough,
								DecidedDialect: sf.DecidedDialect,
								Reason:         FireSkipReasonCoalesced,
							})
						}
					}
					cancelWrite()
				}
				if cErr != nil {
					flushTrigCounters()
					d.logger.Warn("trigger: failed to claim coalescing trigger fire",
						"eventID", ev.ID, "triggerID", tr.ID, "actionIndex", actionIdx, "error", cErr)
					return durablequeue.Result{Err: errors.New("trigger: claim fire failed")}
				}
				if !claimed {
					if existing != nil && (existing.Status == store.TriggerFireStatusCoalescing || existing.Status == store.TriggerFireStatusDeferred) {
						stillCoalescingFires[triggerActionKey{tr.ID, actionIdx}] = true
						retryAt := notBefore
						if existing.NotBefore != nil && !existing.NotBefore.IsZero() {
							retryAt = existing.NotBefore.UTC()
						}
						if earliestRetryAt.IsZero() || retryAt.Before(earliestRetryAt) {
							earliestRetryAt = retryAt
						}
					} else if existing != nil {
						if existing.Status == store.TriggerFireStatusFired {
							fireCount++
						}
						// ClaimTriggerFireCoalescing only returns existing matched by
						// EventID ∧ TriggerID ∧ ActionIndex (other events' rows come back
						// only in superseded); guard EventID defensively.
						if existing.EventID == ev.ID &&
							existing.Status != store.TriggerFireStatusCoalescing &&
							existing.Status != store.TriggerFireStatusDeferred &&
							existing.Status != store.TriggerFireStatusFiring {
							notePriorTerminal(existing)
						}
					}
					continue
				}
				if !promoted {
					stillCoalescingFires[triggerActionKey{tr.ID, actionIdx}] = true
					if earliestRetryAt.IsZero() || notBefore.Before(earliestRetryAt) {
						earliestRetryAt = notBefore
					}
					continue
				}
			} else {
				// Stage 1 PR 4 fire-level skip applies to non-dispatch actions;
				// dispatch_agent and exec actions with subject mode "skip" use
				// persistent subject claims (§5.6, P8) inside their action Fire so the
				// claim outlives the firing row for the lifetime of the agent or exec run.
				if tr.SubjectMode == store.TriggerSubjectModeSkip &&
					!ActionIsDispatchClass(act) &&
					act.Type != store.TriggerActionExec {
					claimed, skippedBusy, existing, cErr = d.store.ClaimTriggerFireSubjectSkip(ctx, &fire, ErrFireSubjectBusy, claimNow)
				} else {
					claimed, existing, cErr = d.store.ClaimTriggerFire(ctx, &fire)
				}
				if cErr != nil {
					flushTrigCounters()
					d.logger.Warn("trigger: failed to claim trigger fire",
						"eventID", ev.ID, "triggerID", tr.ID, "actionIndex", actionIdx, "error", cErr)
					return durablequeue.Result{Err: errors.New("trigger: claim fire failed")}
				}
				if !claimed && isCoalescingOrReapedFire(existing) {
					// Existing coalescing, deferred, or reaped-pending row while
					// coalesce_window is 0 (e.g. edited to 0 mid-window or reuse
					// deferral re-handle): route through the promote/revive path.
					claimed, promoted, _, existing, cErr = d.store.ClaimTriggerFireCoalescing(ctx, &fire, ErrFireCoalesced, claimNow, claimNow)
					if cErr != nil {
						flushTrigCounters()
						d.logger.Warn("trigger: failed to promote pending trigger fire",
							"eventID", ev.ID, "triggerID", tr.ID, "actionIndex", actionIdx, "error", cErr)
						return durablequeue.Result{Err: errors.New("trigger: claim fire failed")}
					}
					if !claimed {
						if existing != nil && (existing.Status == store.TriggerFireStatusCoalescing || existing.Status == store.TriggerFireStatusDeferred) {
							stillCoalescingFires[triggerActionKey{tr.ID, actionIdx}] = true
							retryAt := claimNow
							if existing.NotBefore != nil && !existing.NotBefore.IsZero() {
								retryAt = existing.NotBefore.UTC()
							}
							if earliestRetryAt.IsZero() || retryAt.Before(earliestRetryAt) {
								earliestRetryAt = retryAt
							}
						} else if existing != nil {
							if existing.Status == store.TriggerFireStatusFired {
								fireCount++
							}
							// ClaimTriggerFireCoalescing only returns existing matched by
							// EventID ∧ TriggerID ∧ ActionIndex (other events' rows come back
							// only in superseded); guard EventID defensively.
							if existing.EventID == ev.ID &&
								existing.Status != store.TriggerFireStatusCoalescing &&
								existing.Status != store.TriggerFireStatusDeferred &&
								existing.Status != store.TriggerFireStatusFiring {
								notePriorTerminal(existing)
							}
						}
						continue
					}
					if !promoted {
						stillCoalescingFires[triggerActionKey{tr.ID, actionIdx}] = true
						if earliestRetryAt.IsZero() || claimNow.Before(earliestRetryAt) {
							earliestRetryAt = claimNow
						}
						continue
					}
				} else if !claimed {
					// Display-only counter: on a lost-lease re-handle, if an earlier
					// attempt's claimed row is still in status "firing" (or transitions to
					// "fired" after this check), fire_count on trigger_events can
					// undercount; trigger_fires rows remain the authoritative fire log.
					if existing != nil {
						if existing.Status == store.TriggerFireStatusFired {
							fireCount++
						}
						if existing.Status != store.TriggerFireStatusCoalescing &&
							existing.Status != store.TriggerFireStatusDeferred &&
							existing.Status != store.TriggerFireStatusFiring {
							notePriorTerminal(existing)
						}
					}
					continue
				}
				if skippedBusy {
					recordTrigOutcome(store.TriggerFireStatusSkipped, ErrFireSubjectBusy, "", claimNow)
					if d.fireAudit != nil {
						writeCtx, cancelWrite := storeWriteContext(ctx)
						d.fireAudit.RecordFire(writeCtx, FireAuditRecord{
							ProjectID:      tr.ProjectID,
							TriggerID:      tr.ID,
							EventID:        ev.ID,
							FireID:         fire.ID,
							ActionIndex:    actionIdx,
							ActionType:     act.Type,
							Status:         store.TriggerFireStatusSkipped,
							MatchedThrough: fire.MatchedThrough,
							DecidedDialect: fire.DecidedDialect,
						})
						cancelWrite()
					}
					d.notifyFireOutcome(ctx, tr, &fire, store.TriggerFireStatusSkipped, ErrFireSubjectBusy)
					continue
				}
			}

			if ev.PayloadRef != "" && !overflowPreviewLoaded {
				overflowPreviewLoaded = true
				if d.storageFn != nil {
					if stor := d.storageFn(); stor != nil {
						prev, pErr := ReadOverflowPayloadPreview(ctx, stor, ev.ProjectID, ev.PayloadRef, DefaultOverflowDownloadTimeout)
						if pErr != nil {
							d.logger.Warn("trigger: failed to read overflow payload preview for delivery",
								"eventID", ev.ID, "payloadRef", ev.PayloadRef, "error", pErr)
						} else {
							overflowPreview = prev
						}
					}
				}
			}

			fireAttempts := fire.Attempts
			tracker := newTriggerFireTracker(ctx, d.core)
			req := hubfire.FireRequest{
				ProjectID: tr.ProjectID,
				Authority: hubfire.RecordedAuthority{
					Attribution:    tr.InitiatorAttribution,
					Ceiling:        tr.AuthorityCeiling,
					DefinitionKind: hubfire.DefinitionKindTrigger,
					DefinitionID:   tr.ID,
					FireID:         fire.ID,
				},
				ActionType: act.Type,
				Payload:    act.Payload,
				Event: &hubfire.FireEvent{
					ID:             ev.ID,
					ProjectID:      ev.ProjectID,
					SourceKind:     ev.SourceKind,
					SourceID:       ev.SourceID,
					Type:           ev.Type,
					Subject:        ev.Subject,
					OccurredAt:     ev.OccurredAt,
					ReceivedAt:     ev.ReceivedAt,
					Attributes:     maps.Clone(ev.Attributes),
					Lists:          cloneStringListMap(ev.Lists),
					Payload:        rawPayload,
					PayloadPreview: overflowPreview,
					PayloadBytes:   ev.PayloadBytes,
					PayloadRef:     ev.PayloadRef,
					FactsJSON:      []byte(ev.Facts),
					MaxFactsBytes:  store.MaxTriggerEventFactsBytes,
					Origin:         ev.Origin,
					Trigger:        &actionTrigRef,
				},
				Executor: hubfire.ExecutorContext{
					Kind: ExecutorKindTriggerDrainer,
					ID:   ExecutorIDPrefixTriggerEvent + ev.ID,
				},
				FireAt:         ev.ReceivedAt,
				Attempts:       item.Attempts,
				Tracked:        tracker,
				FireAttempts:   &fireAttempts,
				BeforeDelivery: d.beforeDeliveryGate(fire.ID, fire.Attempts),
				Match:          MatchProvenanceFromTrace(cand.Elements, cand.DecidedDialect),
			}

			fireCtx, cancelFire := context.WithTimeout(ctx, d.perFireTimeout)
			var out hubfire.FireOutcome
			if earlyRefusal, earlyErr := d.earlyRecheckAgentSystemOneBeforeFire(fireCtx, tr, cand.HasSystemOne, cand.RuleProposalsSnapshot, recAuth); earlyErr != nil {
				cancelFire()
				flushTrigCounters()
				d.logger.Warn("trigger: action-time recorded authority check failed",
					"triggerID", tr.ID, "actionIndex", actionIdx, "fireID", fire.ID, "error", earlyErr)
				return durablequeue.Result{Err: errors.New("trigger: action-time authority check failed")}
			} else if earlyRefusal != "" {
				out = hubfire.FireOutcome{
					Status: hubfire.FireStatusRefused,
					Error:  earlyRefusal,
				}
			} else {
				switch tr.SubjectMode {
				case store.TriggerSubjectModeSkip:
					// Stage 3 §6.5 & action-arrays §3.2: single liveness check across
					// firing|coalescing rows and live subject claims per (trigger, actionIdx, subject);
					// dispatch_agent's atomic Claim inside Fire remains the backstop
					// for concurrent replicas.
					if ActionIsDispatchClass(act) || promoted {
						includeFiring := !ActionIsDispatchClass(act)
						live, _, lErr := d.subjectLive(fireCtx, tr.ID, actionIdx, fireSubject, fire.ID, includeFiring)
						if lErr != nil {
							d.logger.Warn("trigger: subjectLive check failed",
								"triggerID", tr.ID, "actionIndex", actionIdx, "fireID", fire.ID, "error", lErr)
							out = hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "fire failed"}
						} else if live {
							out = hubfire.FireOutcome{Status: hubfire.FireStatusSkipped, Error: ErrFireSubjectBusy}
						} else {
							out = d.core.Fire(fireCtx, req)
						}
					} else {
						out = d.core.Fire(fireCtx, req)
					}

				case store.TriggerSubjectModeReuse:
					// Stage 3 §6.2 (rev 1.16), §6.5, action-arrays §3.2, ptone/scion#9135 &
					// ptone/scion#10795: reuse (claim lookup, deferral, wake delivery) applies
					// to dispatch_agent and message actions with offline="start" at their own
					// action_index; a reuse on one action never blocks a sibling action.
					if !ActionIsDispatchClass(act) {
						out = d.core.Fire(fireCtx, req)
						break
					}
					isOfflineStartMsg := act.Type == store.TriggerActionMessage
					_, claim, lErr := d.subjectLive(fireCtx, tr.ID, actionIdx, fireSubject, fire.ID, false)
					var (
						deferFire   bool
						deferReason string
						deferLog    string
						deferAgent  string
					)
					switch {
					case lErr != nil:
						d.logger.Warn("trigger: subjectLive check failed for reuse",
							"triggerID", tr.ID, "actionIndex", actionIdx, "fireID", fire.ID, "error", lErr)
						out = hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "fire failed"}
					case claim != nil && claim.AgentID != "":
						if reuseTargetLaunchInFlight(claim.Agent, claimNow) {
							deferFire = true
							deferReason = ErrFireTargetAgentStillStarting
							deferLog = "trigger: failed to defer reuse fire for launching agent"
							deferAgent = claim.AgentID
							break
						}
						if isOfflineStartMsg {
							out = d.fireOfflineStartReuseMessage(fireCtx, req, claim.AgentID)
						} else {
							out = d.fireReuseMessage(fireCtx, req, claim.AgentID)
						}
						if out.TargetAgentID == "" {
							out.TargetAgentID = claim.AgentID
						}
					case claim != nil && claim.AgentID == "":
						// Case 1 (ptone/scion#9135): fresh unbound claim (another replica
						// mid-create). Defer non-terminally with RetryAt using the rev 1.16
						// mechanism instead of skipping "subject dispatch in progress".
						deferFire = true
						deferReason = ErrFireSubjectDispatchInProgress
						deferLog = "trigger: failed to defer reuse fire for in-progress dispatch"
					default:
						out = d.core.Fire(fireCtx, req)
						// Case 2 (ptone/scion#9135): lost the atomic Claim race inside
						// dispatch_agent's Fire ("subject busy"). Defer non-terminally with
						// RetryAt so the next pass delivers to the winner's bound agent (or
						// dispatches anew if the winner's claim was released).
						if out.Status == hubfire.FireStatusSkipped && out.Error == ErrFireSubjectBusy {
							deferFire = true
							deferReason = ErrFireSubjectDispatchInProgress
							deferLog = "trigger: failed to defer reuse fire after claim race"
						}
					}
					if deferFire {
						retryAt, timeoutOut, dErr := d.deferReuseFire(ctx, &fire, claimNow, deferReason)
						if dErr != nil {
							cancelFire()
							flushTrigCounters()
							d.logger.Warn(deferLog,
								"triggerID", tr.ID, "actionIndex", actionIdx, "fireID", fire.ID, "agentID", deferAgent, "error", dErr)
							return durablequeue.Result{Err: errors.New("trigger: defer fire failed")}
						}
						if timeoutOut != nil {
							out = *timeoutOut
							break
						}
						if !retryAt.IsZero() {
							stillCoalescingFires[triggerActionKey{tr.ID, actionIdx}] = true
							if earliestRetryAt.IsZero() || retryAt.Before(earliestRetryAt) {
								earliestRetryAt = retryAt
							}
						}
						cancelFire()
						continue
					}

				default:
					out = d.core.Fire(fireCtx, req)
				}
			}
			cancelFire()

			if out.Status == hubfire.FireStatusLeaseLost {
				// Pre-delivery marker CAS affected 0 rows (lease lost or row
				// moved), or detached exec admission saw event closed: do
				// nothing further to the row, fireCount, or fireAudit; record
				// lease_lost metric (ptone/scion#10607, ptone/scion#10778).
				d.recordFireMetric(act.Type, hubfire.FireStatusLeaseLost.String(), "")
				continue
			}

			statusStr := normalizeFireStatus(out.Status, out.Error)
			finishedAt := d.now().UTC()

			if out.Status == hubfire.FireStatusWaiting {
				writeCtx, cancelWrite := storeWriteContext(ctx)
				parkErr := d.parkWaitingFire(writeCtx, tracker, tr, ev, &fire, act, out, finishedAt)
				cancelWrite()
				if parkErr != nil {
					flushTrigCounters()
					d.logger.Warn("trigger: failed to park waiting trigger fire",
						"fireID", fire.ID, "eventID", ev.ID, "triggerID", tr.ID, "actionIndex", actionIdx, "error", parkErr)
					return durablequeue.Result{Err: errors.New("trigger: park waiting fire failed")}
				}
				continue
			}

			writeCtx, cancelWrite := storeWriteContext(ctx)
			if out.Detached {
				// Detached actions (such as admitted exec runs) own their
				// trigger_fires outcome CAS and trigger counters in the same
				// transaction as the run record (em-2 invariant (b)); never
				// overwrite trigger_fires here, only start the tracker handoff.
				d.recordFireMetric(act.Type, statusStr, out.Error)
				if statusStr == store.TriggerFireStatusFired {
					fireCount++
				}
				if d.fireAudit != nil {
					d.fireAudit.RecordFire(writeCtx, FireAuditRecord{
						ProjectID:      tr.ProjectID,
						TriggerID:      tr.ID,
						EventID:        ev.ID,
						FireID:         fire.ID,
						ActionIndex:    actionIdx,
						ActionType:     act.Type,
						Status:         statusStr,
						MatchedThrough: fire.MatchedThrough,
						DecidedDialect: fire.DecidedDialect,
						DeliveredVia:   out.DeliveredVia,
					})
				}
				if out.AfterRecord != nil {
					out.AfterRecord(writeCtx)
				}
				cancelWrite()
				continue
			}
			var (
				finished  bool
				finishErr error
			)
			tracker.record(func() {
				finished, finishErr = d.store.FinishClaimedTriggerFire(writeCtx, fire.ID, statusStr, out.ResultRef, out.TargetAgentID, out.Error, finishedAt, fire.Attempts, out.DeliveredVia)
			})
			if finishErr != nil {
				cancelWrite()
				flushTrigCounters()
				d.logger.Warn("trigger: failed to finish trigger fire",
					"fireID", fire.ID, "eventID", ev.ID, "triggerID", tr.ID, "actionIndex", actionIdx, "error", finishErr)
				return durablequeue.Result{Err: errors.New("trigger: finish fire failed")}
			}
			if finished {
				if out.HistoryIncluded > 0 || out.HistoryBytes > 0 || out.HistoryTruncated {
					if hErr := d.store.RecordTriggerFireHistory(writeCtx, fire.ID, out.HistoryIncluded, out.HistoryBytes, out.HistoryTruncated); hErr != nil {
						d.logger.Warn("trigger: failed to record fire history metadata",
							"fireID", fire.ID, "eventID", ev.ID, "triggerID", tr.ID, "error", hErr)
					}
				}
				d.recordFireMetric(act.Type, statusStr, out.Error)
				if statusStr == store.TriggerFireStatusFired {
					fireCount++
				}
				recordTrigOutcome(statusStr, out.Error, fire.ID, finishedAt)
				if d.fireAudit != nil {
					d.fireAudit.RecordFire(writeCtx, FireAuditRecord{
						ProjectID:        tr.ProjectID,
						TriggerID:        tr.ID,
						EventID:          ev.ID,
						FireID:           fire.ID,
						ActionIndex:      actionIdx,
						ActionType:       act.Type,
						Status:           statusStr,
						MatchedThrough:   fire.MatchedThrough,
						DecidedDialect:   fire.DecidedDialect,
						DeliveredVia:     out.DeliveredVia,
						HistoryIncluded:  out.HistoryIncluded,
						HistoryBytes:     out.HistoryBytes,
						HistoryTruncated: out.HistoryTruncated,
					})
				}
				d.notifyFireOutcome(writeCtx, tr, &fire, statusStr, out.Error)
				if out.AfterRecord != nil {
					out.AfterRecord(writeCtx)
				}
			}
			cancelWrite()
		}
		flushTrigCounters()
	}

	if ctx.Err() != nil {
		return durablequeue.Result{Err: errors.New("trigger: event handler canceled")}
	}
	if err := d.cancelStrandedCoalescingFires(ctx, ev, stillCoalescingFires); err != nil {
		d.logger.Warn("trigger: failed to cancel stranded coalescing fires",
			"eventID", ev.ID, "error", err)
		return durablequeue.Result{Err: errors.New("trigger: cancel stranded coalescing fires failed")}
	}
	if !earliestRetryAt.IsZero() {
		return durablequeue.Result{RetryAt: earliestRetryAt}
	}
	if hook, ok := d.core.(PostEvaluationHook); ok {
		hook.OnEventEvaluated(ctx, ev, EventEvaluationOutcome{
			MatchCount:      matchCount,
			FireCount:       fireCount,
			AnyFireRecorded: hadAnyFire,
		}, item.Attempts)
	}
	processedAt := d.now().UTC()
	var processedOpts []store.EventProcessedOption
	var noMatchSampled bool
	if matchCount == 0 && len(evalRes.Candidates) > 0 &&
		d.core != nil &&
		d.core.Experiment(experiments.Triggers) &&
		d.core.Experiment(experiments.TriggerNoMatchTrace) {
		var summary []byte
		if d.noMatchLimiter.Allow(ev.ProjectID, ev.SourceKind, ev.SourceID, processedAt) {
			builder := d.noMatchSummaryFn
			if builder == nil {
				builder = BuildNoMatchSummary
			}
			summary, _ = builder(evalRes.Candidates, DefaultNoMatchCandidateLimit, DefaultNoMatchSummaryCapBytes)
		} else {
			noMatchSampled = true
			summary = BuildSampledNoMatchSummary(len(evalRes.Candidates))
		}
		if len(summary) > store.MaxTriggerEventNoMatchSummaryBytes {
			d.logger.Warn("trigger: dropping oversize no-match summary",
				"eventID", ev.ID, "projectID", ev.ProjectID, "bytes", len(summary))
		} else if len(summary) > 0 {
			processedOpts = []store.EventProcessedOption{{NoMatchSummary: summary}}
		}
	}
	markErr := d.store.MarkTriggerEventProcessed(ctx, ev.ID, processedAt, matchCount, fireCount, processedOpts...)
	if markErr != nil && !errors.Is(markErr, store.ErrNotFound) {
		d.logger.Warn("trigger: failed to mark event processed", "eventID", ev.ID, "error", markErr)
		return durablequeue.Result{Err: errors.New("trigger: mark event processed failed")}
	}
	if markErr == nil && len(processedOpts) > 0 {
		d.recordNoMatchMetric(ev.SourceKind, noMatchSampled)
	}
	return durablequeue.Result{Done: true}
}

func (d *Dispatcher) sourceKindPolicy(kind string) (SourceKindPolicy, bool) {
	if d != nil && d.sourceKinds != nil {
		if p, ok := d.sourceKinds[kind]; ok {
			return p, true
		}
	}
	return LookupSourceKind(kind)
}

func (d *Dispatcher) isSourceKindEnabled(ctx context.Context, policy SourceKindPolicy) bool {
	var exp func(string) bool
	if d != nil && d.core != nil {
		exp = d.core.Experiment
	}
	return isSourceKindPolicyEnabled(ctx, policy, exp)
}

// deferReuseFire defers a reuse fire row non-terminally with bounded backoff
// (ReuseDeferBackoff) and a bounded total wait (ReuseDeferTimeout) counted from
// first deferral (Stage 3 §6.2 rev 1.16, ptone/scion#9135). When the total wait
// has elapsed, it returns a terminal failed FireOutcome with reason.
func (d *Dispatcher) deferReuseFire(
	ctx context.Context,
	fire *store.TriggerFire,
	claimNow time.Time,
	reason string,
) (retryAt time.Time, timeoutOut *hubfire.FireOutcome, err error) {
	firstDeferred := claimNow
	if fire.DeferredAt != nil && !fire.DeferredAt.IsZero() {
		firstDeferred = fire.DeferredAt.UTC()
		if claimNow.Sub(firstDeferred) >= ReuseDeferTimeout {
			return time.Time{}, &hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  reason,
			}, nil
		}
	}
	nextRetry := claimNow.Add(ReuseDeferBackoff)
	if deadline := firstDeferred.Add(ReuseDeferTimeout); nextRetry.After(deadline) {
		nextRetry = deadline
	}
	writeCtx, cancelWrite := storeWriteContext(ctx)
	deferred, dErr := d.store.DeferTriggerFire(writeCtx, fire.ID, firstDeferred, nextRetry, nextRetry.Add(FireLeaseHorizon), reason)
	cancelWrite()
	if dErr != nil {
		return time.Time{}, nil, dErr
	}
	if !deferred {
		return time.Time{}, nil, nil
	}
	return nextRetry, nil, nil
}

// reuseTargetLaunchInFlight reports whether agent a is in a launch state that
// wakeAgentForDM refuses (aligned with launchStartRefusal and wake_dm.go's
// pre-running phases): incomplete create, active in-flight launch before its
// deadline, or any pre-running phase (created..starting).
func reuseTargetLaunchInFlight(a *store.Agent, now time.Time) bool {
	if a == nil || !a.DeletedAt.IsZero() {
		return false
	}
	if a.IsIncompleteCreate() {
		return true
	}
	if a.IsInFlight() && (a.LaunchDeadline.IsZero() || now.Before(a.LaunchDeadline)) {
		return true
	}
	return store.InFlightPhases[a.Phase]
}

func isCoalescingOrReapedFire(f *store.TriggerFire) bool {
	if f == nil {
		return false
	}
	if f.Status == store.TriggerFireStatusCoalescing || f.Status == store.TriggerFireStatusDeferred {
		return true
	}
	return f.Status == store.TriggerFireStatusFailed &&
		(f.Error == ErrFireReapedDuringCoalesce || f.Error == ErrFireReapedDuringDefer)
}

// cancelStrandedCoalescingFires explicitly skips any coalescing, deferred, or
// reaped-pending fire rows for ev whose trigger is no longer actively pending
// in this pass (e.g., the trigger was paused/deleted or its match rules/types
// were edited mid-window so it no longer matches). Without this, those rows
// would stay live for skip/reuse until reaped as hub-restart failures.
func (d *Dispatcher) cancelStrandedCoalescingFires(ctx context.Context, ev *store.TriggerEvent, stillCoalescing map[triggerActionKey]bool) error {
	hasPending, err := d.store.HasPendingTriggerFiresForEvent(ctx, ev.ID)
	if err != nil {
		return err
	}
	if !hasPending {
		return nil
	}
	now := d.now().UTC()
	writeCtx, cancelWrite := storeWriteContext(ctx)
	defer cancelWrite()
	cursor := ""
	for {
		list, lErr := d.store.ListTriggerFires(ctx, store.TriggerFireFilter{EventID: ev.ID}, store.ListOptions{
			Limit:          100,
			Cursor:         cursor,
			SkipTotalCount: true,
		})
		if lErr != nil {
			return lErr
		}
		if list == nil || len(list.Items) == 0 {
			return nil
		}
		for i := range list.Items {
			ef := &list.Items[i]
			if !isCoalescingOrReapedFire(ef) || stillCoalescing[triggerActionKey{ef.TriggerID, ef.ActionIndex}] {
				continue
			}
			cancelErr := ErrFireCoalesceCancelled
			cancelReason := FireSkipReasonCoalesceCancelled
			if ef.Status == store.TriggerFireStatusDeferred ||
				(ef.Status == store.TriggerFireStatusFailed && ef.Error == ErrFireReapedDuringDefer) {
				cancelErr = ErrFireDeferCancelled
				cancelReason = FireSkipReasonDeferCancelled
			}
			cancelled, cErr := d.store.FinishPendingTriggerFire(writeCtx, ef.ID, store.TriggerFireStatusSkipped, cancelErr, "", "", "", now)
			if cErr != nil {
				return cErr
			}
			if !cancelled {
				continue
			}
			d.recordFireMetric(ef.ActionType, store.TriggerFireStatusSkipped, cancelErr)
			if rErr := d.store.FlushTriggerEventCounters(writeCtx, ef.TriggerID, ef.EventID, now, store.TriggerFireStatusSkipped, cancelErr); rErr != nil &&
				!errors.Is(rErr, store.ErrNotFound) {
				d.logger.Warn("trigger: failed to update cancelled pending fire counters",
					"triggerID", ef.TriggerID, "fireID", ef.ID, "error", rErr)
			}
			if d.fireAudit != nil {
				d.fireAudit.RecordFire(writeCtx, FireAuditRecord{
					ProjectID:      ef.ProjectID,
					TriggerID:      ef.TriggerID,
					EventID:        ef.EventID,
					FireID:         ef.ID,
					ActionIndex:    ef.ActionIndex,
					ActionType:     ef.ActionType,
					Status:         store.TriggerFireStatusSkipped,
					MatchedThrough: ef.MatchedThrough,
					DecidedDialect: ef.DecidedDialect,
					Reason:         cancelReason,
				})
			}
		}
		if list.NextCursor == "" {
			return nil
		}
		cursor = list.NextCursor
	}
}

func (d *Dispatcher) isEventSourceReplayProtected(
	ctx context.Context,
	ev *store.TriggerEvent,
	checked *bool,
	cachedEP **store.WebhookEndpoint,
) (bool, error) {
	return checkEventSourceReplayProtected(ctx, d.store, ev, checked, cachedEP)
}

// subjectLive computes whether (triggerID, subject) is currently live across
// all three live states (Stage 3 §6.5):
//  1. A bound live subject claim (SubjectClaims.Live, lazily releasing
//     terminal/soft-deleted/missing agents),
//  2. A fresh unbound active subject claim (agent_id == "" and < 5 min old,
//     another replica mid-create, §6.2), or
//  3. A fire row in firing|coalescing for (triggerID, subject) excluding
//     excludeFireID.
//
// Returns the active claim (if any) so reuse needs no second lookup.
func (d *Dispatcher) subjectLive(ctx context.Context, triggerID string, actionIndex int, subject, excludeFireID string, includeFiring bool) (bool, *Claim, error) {
	now := d.now().UTC()
	if d.claims != nil {
		liveClaim, err := d.claims.Live(ctx, triggerID, actionIndex, subject)
		if err != nil {
			return false, nil, err
		}
		if liveClaim != nil {
			return true, liveClaim, nil
		}
		activeClaim, err := d.store.GetActiveTriggerSubjectClaim(ctx, triggerID, actionIndex, subject)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return false, nil, err
		}
		if activeClaim != nil && activeClaim.AgentID == "" && !activeClaim.ClaimedAt.Before(now.Add(-AbandonedClaimTTL)) {
			return true, activeClaim, nil
		}
	}
	liveFire, err := d.store.HasLiveTriggerFireForSubjectExcluding(ctx, triggerID, actionIndex, subject, excludeFireID, includeFiring, now)
	if err != nil {
		return false, nil, err
	}
	return liveFire, nil, nil
}

type reuseMessagePayload struct {
	AgentID string `json:"agentId"`
	Message string `json:"message"`
	Wake    bool   `json:"wake"`
}

func (d *Dispatcher) fireReuseMessage(ctx context.Context, req hubfire.FireRequest, agentID string) hubfire.FireOutcome {
	var text string
	if renderer, ok := d.core.(ReuseMessageRenderer); ok {
		rendered, refusal, err := renderer.RenderReuseMessage(ctx, req)
		if err != nil {
			d.logger.Warn("trigger: failed to render reuseMessage",
				"fireID", req.Authority.FireID, "triggerID", req.Authority.DefinitionID, "error", err)
			return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "fire failed"}
		}
		if refusal != nil {
			return *refusal
		}
		text = rendered
	} else {
		var p struct {
			ReuseMessage string `json:"reuseMessage"`
		}
		_ = json.Unmarshal([]byte(req.Payload), &p)
		text = p.ReuseMessage
	}
	if strings.TrimSpace(text) == "" {
		if req.Event != nil && req.Event.Subject != "" {
			text = fmt.Sprintf("New %s event on %s", req.Event.Type, req.Event.Subject)
		} else if req.Event != nil && req.Event.Type != "" {
			text = fmt.Sprintf("New %s event", req.Event.Type)
		} else {
			text = "New trigger event"
		}
	}

	rawMsg, err := json.Marshal(reuseMessagePayload{
		AgentID: agentID,
		Message: text,
		Wake:    true,
	})
	if err != nil {
		return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "fire failed"}
	}

	msgReq := req
	msgReq.ActionType = store.TriggerActionMessage
	msgReq.Payload = string(rawMsg)
	return d.core.Fire(ctx, msgReq)
}

func (d *Dispatcher) fireOfflineStartReuseMessage(ctx context.Context, req hubfire.FireRequest, agentID string) hubfire.FireOutcome {
	var raw map[string]any
	if err := json.Unmarshal([]byte(req.Payload), &raw); err != nil || raw == nil {
		return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "fire failed"}
	}
	raw["agentId"] = agentID
	delete(raw, "agentName")
	raw["offline"] = "skip"
	raw["wake"] = true
	encoded, err := json.Marshal(raw)
	if err != nil {
		return hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "fire failed"}
	}
	msgReq := req
	msgReq.ActionType = store.TriggerActionMessage
	msgReq.Payload = string(encoded)
	return d.core.Fire(ctx, msgReq)
}

func (d *Dispatcher) earlyRecheckAgentSystemOneBeforeFire(
	ctx context.Context,
	tr *store.Trigger,
	hasSystemOne bool,
	preEvalFlagOn bool,
	recAuth RecordedAuthorityChecker,
) (string, error) {
	if !hasSystemOne || !IsAgentInitiatedTrigger(tr) {
		return "", nil
	}
	if !preEvalFlagOn || d.core == nil || !d.core.Experiment(experiments.RuleProposals) {
		return ErrFireRecordedAuthorityRefused, nil
	}
	if recAuth == nil {
		return "", errors.New("trigger: recorded authority checker unavailable")
	}
	return recAuth.CheckRecordedAuthority(ctx, tr)
}

func (d *Dispatcher) loadActiveTriggers(ctx context.Context, projectID, sourceKind, sourceID string) ([]store.Trigger, error) {
	filter := store.TriggerFilter{
		ProjectID:  projectID,
		SourceKind: sourceKind,
		Status:     store.TriggerStatusActive,
	}
	if policy, ok := d.sourceKindPolicy(sourceKind); ok && policy.MatchesAnySourceID {
		// Rules for app-shaped sources store source_id = "" ("any associated
		// resource in the project"), while events carry the installation/tenant
		// ID in source_id. Match source_id IN ('', ev.SourceID) when configured
		// by SourceKindPolicy; generic webhook lookups remain exact equality.
		if sourceID == "" {
			filter.SourceIDs = []string{""}
		} else {
			filter.SourceIDs = []string{"", sourceID}
		}
	} else {
		filter.SourceID = sourceID
	}

	var (
		all    []store.Trigger
		cursor string
	)
	for {
		res, err := d.store.ListTriggers(ctx, filter, store.ListOptions{
			Limit:  store.MaxTriggersPerProject,
			Cursor: cursor,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, res.Items...)
		if res.NextCursor == "" || len(res.Items) == 0 {
			// SEC-3b2-02: evaluate candidates oldest-first (CreatedAt ASC, ID ASC)
			// so a newly authored slow trigger cannot exhaust the shared per-event
			// budget ahead of pre-existing triggers on the same source.
			slices.SortFunc(all, func(a, b store.Trigger) int {
				if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
					return c
				}
				return cmp.Compare(a.ID, b.ID)
			})
			return all, nil
		}
		cursor = res.NextCursor
	}
}

func (d *Dispatcher) recordDirectFire(
	ctx context.Context,
	tr *store.Trigger,
	ev *store.TriggerEvent,
	subject, status, errMsg, matchedThrough, decidedDialect, ruleTrace, auditReason string,
) error {
	_, _, err := d.recordActionDirectFire(
		ctx, tr, ev, 0, firstTriggerActionType(tr),
		subject, status, errMsg, matchedThrough, decidedDialect, ruleTrace, auditReason, true,
	)
	return err
}

func (d *Dispatcher) recordActionDirectFire(
	ctx context.Context,
	tr *store.Trigger,
	ev *store.TriggerEvent,
	actionIndex int,
	actionType string,
	subject, status, errMsg, matchedThrough, decidedDialect, ruleTrace, auditReason string,
	updateCounter bool,
) (bool, string, error) {
	now := d.now().UTC()
	fire := store.TriggerFire{
		ID:                   uuid.NewString(),
		ProjectID:            tr.ProjectID,
		TriggerID:            tr.ID,
		EventID:              ev.ID,
		Subject:              subject,
		ActionType:           actionType,
		ActionIndex:          actionIndex,
		Status:               status,
		Error:                errMsg,
		MatchedThrough:       matchedThrough,
		DecidedDialect:       decidedDialect,
		RuleTrace:            ruleTrace,
		ExecutorKind:         ExecutorKindTriggerDrainer,
		ExecutorID:           ExecutorIDPrefixTriggerEvent + ev.ID,
		LeaseUntil:           now.Add(FireLeaseHorizon),
		StartedAt:            now,
		FinishedAt:           &now,
		CreatedAt:            now,
		InitiatorAttribution: tr.InitiatorAttribution,
	}
	claimed, existing, err := d.store.ClaimTriggerFire(ctx, &fire)
	if err != nil {
		return false, "", err
	}
	if !claimed && isCoalescingOrReapedFire(existing) {
		// On a coalescing/deferred re-handle, preserve the real skip/refusal
		// reason (eval/compile budget, corrupt rule, stale event, unauthorized
		// source) instead of letting cancelStrandedCoalescingFires relabel it
		// as "coalesce cancelled".
		finished, fErr := d.store.FinishPendingTriggerFire(ctx, existing.ID, status, errMsg, matchedThrough, decidedDialect, ruleTrace, now)
		if fErr != nil {
			return false, "", fErr
		}
		if finished {
			claimed = true
			fire.ID = existing.ID
		}
	}
	if claimed {
		d.recordFireMetric(actionType, status, errMsg)
		if updateCounter {
			if rErr := d.store.FlushTriggerEventCounters(ctx, tr.ID, ev.ID, now, status, errMsg); rErr != nil {
				d.logger.Warn("trigger: failed to record direct fire counter",
					"triggerID", tr.ID, "fireID", fire.ID, "error", rErr)
			} else {
				d.afterErrorOutcome(ctx, tr.ID, ev.ID, fire.ID, status)
			}
		}
		if d.fireAudit != nil {
			d.fireAudit.RecordFire(ctx, FireAuditRecord{
				ProjectID:      tr.ProjectID,
				TriggerID:      tr.ID,
				EventID:        ev.ID,
				FireID:         fire.ID,
				ActionIndex:    actionIndex,
				ActionType:     actionType,
				Status:         status,
				MatchedThrough: matchedThrough,
				DecidedDialect: decidedDialect,
				Reason:         auditReason,
			})
		}
		d.notifyFireOutcome(ctx, tr, &fire, status, errMsg)
	}
	return claimed, fire.ID, nil
}

func (d *Dispatcher) notifyFireOutcome(ctx context.Context, tr *store.Trigger, fire *store.TriggerFire, status, errMsg string) {
	if d == nil || d.core == nil || fire == nil {
		return
	}
	notifier, ok := d.core.(FireOutcomeNotifier)
	if !ok {
		return
	}
	notifier.NotifyFireOutcome(ctx, tr, fire, hubfire.FireOutcome{
		Status: hubfire.FireStatus(status),
		Error:  errMsg,
	})
}

func (d *Dispatcher) afterErrorOutcome(ctx context.Context, triggerID, eventID, fireID, status string) {
	if d == nil || d.core == nil {
		return
	}
	if status != store.TriggerFireStatusFailed && status != store.TriggerFireStatusRefused {
		return
	}
	policy, ok := d.core.(RepeatedErrorPolicy)
	if !ok {
		return
	}
	policy.AfterErrorOutcome(ctx, triggerID, eventID, fireID)
}

func normalizeFireStatus(st hubfire.FireStatus, errMsg string) string {
	switch st {
	case hubfire.FireStatusFired:
		return store.TriggerFireStatusFired
	case hubfire.FireStatusWaiting:
		return store.TriggerFireStatusWaiting
	case hubfire.FireStatusFailed:
		return store.TriggerFireStatusFailed
	case hubfire.FireStatusRefused:
		return store.TriggerFireStatusRefused
	case hubfire.FireStatusSkipped:
		return store.TriggerFireStatusSkipped
	case hubfire.FireStatusExpired:
		return store.TriggerFireStatusExpired
	default:
		if errMsg != "" {
			return store.TriggerFireStatusFailed
		}
		return store.TriggerFireStatusFired
	}
}

func deriveFireSubject(raw string) string {
	if len(raw) <= MaxFireSubjectBytes {
		return raw
	}
	cut := MaxFireSubjectBytes
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	return raw[:cut]
}

func cloneStringListMap(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for k, v := range in {
		if v == nil {
			out[k] = nil
			continue
		}
		cp := make([]string, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

func storeWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() == nil {
		return ctx, func() {}
	}
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// triggerFireTracker implements hubfire.FireTracker for a single trigger fire
// inside an active trigger.event queue item (§5.4, §6.3, rev 7.2).
//
// Detach strips the per-fire 30s deadline while keeping the queue item's 150s
// deadline, lease-loss cancellation, and any hub shutdown-abort cancellation so
// a wake fire never outlives its queue item.
type triggerFireTracker struct {
	itemCtx context.Context
	core    Core

	mu       sync.Mutex
	abortCtx context.Context

	once sync.Once
}

func newTriggerFireTracker(itemCtx context.Context, core Core) *triggerFireTracker {
	return &triggerFireTracker{
		itemCtx: itemCtx,
		core:    core,
	}
}

func (t *triggerFireTracker) Detach(ctx context.Context) (context.Context, context.CancelFunc) {
	dctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopItem := context.AfterFunc(t.itemCtx, cancel)

	t.mu.Lock()
	abortCtx := t.abortCtx
	t.mu.Unlock()
	var stopAbort func() bool
	if abortCtx != nil {
		stopAbort = context.AfterFunc(abortCtx, cancel)
	}

	cleanup := func() {
		stopItem()
		if stopAbort != nil {
			stopAbort()
		}
		cancel()
	}
	if deadline, ok := t.itemCtx.Deadline(); ok {
		tctx, tcancel := context.WithDeadline(dctx, deadline)
		return tctx, func() {
			tcancel()
			cleanup()
		}
	}
	return dctx, cleanup
}

func (t *triggerFireTracker) Admit(ctx context.Context) (context.Context, func(), bool) {
	if t.itemCtx.Err() != nil {
		return ctx, func() {}, false
	}
	if adm, ok := t.core.(FireAdmitter); ok {
		admittedCtx, abortCtx, done, admitted := adm.AdmitFire(ctx, t.itemCtx)
		if !admitted {
			return ctx, func() {}, false
		}
		t.mu.Lock()
		t.abortCtx = abortCtx
		t.mu.Unlock()
		return admittedCtx, done, true
	}
	return ctx, func() {}, true
}

func (t *triggerFireTracker) record(write func()) bool {
	ran := false
	t.once.Do(func() {
		ran = true
		if write != nil {
			write()
		}
	})
	return ran
}

// MaintenanceResult reports counts from one hourly trigger maintenance pass.
type MaintenanceResult struct {
	FiresReaped           int
	EventsReconciled      int
	EventsPurged          int
	FiresPurged           int
	OverflowObjectsPurged int
	OverflowOrphansSwept  int
	OverflowDeleteErrors  int
	ClaimsReleased        int
	ClaimsPurged          int
	RotatedSecretsPurged  int
	ChatBindingsPurged    int
	ChatSweepSkipped      bool
	ChatSweepSkipReason   string
}

// MaintenanceOptions configures optional overflow-object maintenance behaviour.
type MaintenanceOptions struct {
	// OrphanMinAge overrides DefaultOverflowOrphanMinAge when positive.
	// Set to a negative duration in tests to sweep immediately without a grace window.
	OrphanMinAge time.Duration
	Logger       *slog.Logger
	// ReclaimFires enables pre-delivery marker reclaim of expired-lease
	// retry-drainer firing rows (gated by hub.trigger_fire_reclaim, ptone/scion#10607).
	ReclaimFires bool
}

// RunMaintenance executes the hourly trigger maintenance pass without object
// storage (legacy entry point for callers/tests without overflow storage).
func RunMaintenance(ctx context.Context, ts store.TriggerStore, now time.Time) (MaintenanceResult, error) {
	return RunMaintenanceWithStorage(ctx, ts, nil, now, MaintenanceOptions{})
}

// RunMaintenanceWithStorage executes the hourly trigger maintenance pass (§4.3,
// §6.4, rev 7.4; Stage 2 §4.4, §5.6, §8):
//  1. Reaps expired firing rows (lease_until <= now) to failed "hub restarted during fire".
//  2. Reconciles pending trigger_events older than DefaultMaxAge (72h) with no
//     trigger.event queue item to failed "dropped by queue limits".
//  3. Purges terminal trigger_fires and trigger_events older than
//     HistoryRetention (7 days), deleting any associated overflow payload objects
//     from stor (failures logged and retried on the next hourly sweep).
//  4. Sweeps orphan overflow payload objects under trigger-events/ that have no
//     matching trigger_events row and are older than the orphan grace window.
//  5. Releases active trigger_subject_claims whose agent is terminal
//     (stopped|error|halted) or deleted.
//  6. Deletes released trigger_subject_claims older than HistoryRetention (7 days).
//  7. Purges retired webhook endpoint signing secret rows past the 24h rotation grace window.
func RunMaintenanceWithStorage(ctx context.Context, ts store.TriggerStore, stor storage.Storage, now time.Time, opts MaintenanceOptions) (MaintenanceResult, error) {
	var out MaintenanceResult
	if ts == nil {
		return out, fmt.Errorf("%w: trigger store is nil", store.ErrInvalidInput)
	}
	now = now.UTC()
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	var errs []error
	var (
		reaped int
		err    error
	)
	if opts.ReclaimFires {
		reaped, err = ts.ReapExpiredTriggerFiresWithOptions(ctx, now, DefaultReapBatchLimit, store.ReapTriggerFiresOptions{
			ReclaimUndelivered: true,
		})
	} else {
		reaped, err = ts.ReapExpiredTriggerFires(ctx, now, DefaultReapBatchLimit)
	}
	out.FiresReaped = reaped
	if err != nil {
		errs = append(errs, fmt.Errorf("reap expired trigger fires: %w", err))
	}

	reconciled, err := ts.ReconcileOrphanedPendingTriggerEvents(
		ctx,
		EventQueueKind,
		now.Add(-DefaultMaxAge),
		now,
		ErrEventDroppedByQueueLimits,
		DefaultReconcileBatchLimit,
	)
	out.EventsReconciled = reconciled
	if err != nil {
		errs = append(errs, fmt.Errorf("reconcile orphaned pending trigger events: %w", err))
	}

	eventsPurged, firesPurged, purgedRefs, err := ts.PurgeOldTriggerHistoryWithPayloadRefs(ctx, now.Add(-HistoryRetention))
	out.EventsPurged = eventsPurged
	out.FiresPurged = firesPurged
	if err != nil {
		errs = append(errs, fmt.Errorf("purge old trigger history: %w", err))
	} else if stor != nil && len(purgedRefs) > 0 {
		delCount, delErrs := PurgeOverflowObjects(ctx, stor, purgedRefs, logger)
		out.OverflowObjectsPurged = delCount
		out.OverflowDeleteErrors += delErrs
	}

	if stor != nil {
		minAge := opts.OrphanMinAge
		if minAge == 0 {
			minAge = DefaultOverflowOrphanMinAge
		} else if minAge < 0 {
			minAge = 0
		}
		swept, sweepErrs, sErr := SweepOrphanOverflowObjects(ctx, ts, stor, now, minAge, logger)
		out.OverflowOrphansSwept = swept
		out.OverflowDeleteErrors += sweepErrs
		if sErr != nil {
			errs = append(errs, fmt.Errorf("sweep orphan overflow payload objects: %w", sErr))
		}
	}

	claimsReleased, err := ts.ReleaseTerminalTriggerSubjectClaims(ctx, now)
	out.ClaimsReleased = claimsReleased
	if err != nil {
		errs = append(errs, fmt.Errorf("release terminal trigger subject claims: %w", err))
	}

	claimsPurged, err := ts.PurgeOldTriggerSubjectClaims(ctx, now.Add(-HistoryRetention))
	out.ClaimsPurged = claimsPurged
	if err != nil {
		errs = append(errs, fmt.Errorf("purge old trigger subject claims: %w", err))
	}

	secretsPurged, err := ts.PurgeExpiredRotatedWebhookSecrets(ctx, now, store.WebhookSecretRotationGraceWindow)
	out.RotatedSecretsPurged = secretsPurged
	if err != nil {
		errs = append(errs, fmt.Errorf("purge expired rotated webhook secrets: %w", err))
	}

	// triggers-arch H2 ruling + R-P3-5: backstop sweep for chat trigger bindings
	// whose conversation is missing/soft-deleted and direct opt-in rows whose
	// project no longer exists. Uses explicit capability probing (preferring
	// store.ChatTriggerBindingStoreProvider) with an observable skip when no
	// chat-binding backing store is available; never swallows panics.
	bDel, eDel, fDel, oDel, oErrs, chatSkipped, chatSkipReason, chatErr := sweepOrphanChatTriggerBindings(ctx, ts, stor, logger)
	out.ChatBindingsPurged += bDel
	out.EventsPurged += eDel
	out.FiresPurged += fDel
	out.OverflowObjectsPurged += oDel
	out.OverflowDeleteErrors += oErrs
	out.ChatSweepSkipped = chatSkipped
	out.ChatSweepSkipReason = chatSkipReason
	if chatErr != nil {
		errs = append(errs, chatErr)
	}

	return out, errors.Join(errs...)
}

func resolveChatTriggerBindingStore(ts store.TriggerStore) (store.ChatTriggerBindingStore, string) {
	if p, ok := ts.(store.ChatTriggerBindingStoreProvider); ok && p != nil && !isNilReflectValue(reflect.ValueOf(p)) {
		cb := p.ChatTriggerBindingStore()
		if cb == nil || isNilReflectValue(reflect.ValueOf(cb)) {
			return nil, "chat_trigger_binding_store_provider_nil"
		}
		return cb, ""
	}
	cb, ok := ts.(store.ChatTriggerBindingStore)
	if !ok || cb == nil || isNilReflectValue(reflect.ValueOf(cb)) {
		return nil, "chat_trigger_binding_store_unsupported"
	}
	return cb, ""
}

func sweepOrphanChatTriggerBindings(ctx context.Context, ts store.TriggerStore, stor storage.Storage, logger *slog.Logger) (bindingsPurged, eventsPurged, firesPurged, overflowPurged, overflowErrs int, skipped bool, skipReason string, err error) {
	cbStore, reason := resolveChatTriggerBindingStore(ts)
	if cbStore == nil {
		if logger == nil {
			logger = slog.Default()
		}
		logger.Warn("trigger maintenance: skipping orphan chat trigger binding sweep", "reason", reason)
		return 0, 0, 0, 0, 0, true, reason, nil
	}

	var errs []error
	orphanConvIDs, oErr := cbStore.ListOrphanChatTriggerBindingConversationIDs(ctx)
	if oErr != nil {
		errs = append(errs, fmt.Errorf("list orphan chat trigger bindings: %w", oErr))
	} else {
		for _, convID := range orphanConvIDs {
			bDel, eDel, fDel, dErr := cbStore.DeleteChatTriggerDataForConversation(ctx, convID)
			bindingsPurged += bDel
			eventsPurged += eDel
			firesPurged += fDel
			if dErr != nil {
				errs = append(errs, fmt.Errorf("delete orphan chat trigger data for conversation %s: %w", convID, dErr))
			}
		}
	}

	orphanProjectIDs, dpErr := cbStore.ListOrphanChatTriggerDirectOptInProjectIDs(ctx)
	if dpErr != nil {
		errs = append(errs, fmt.Errorf("list orphan chat trigger direct opt-ins: %w", dpErr))
	} else {
		var allPayloadRefs []string
		for _, projectID := range orphanProjectIDs {
			oDel, eDel, fDel, pRefs, dErr := cbStore.DeleteChatTriggerDirectDataForProject(ctx, projectID)
			bindingsPurged += oDel
			eventsPurged += eDel
			firesPurged += fDel
			allPayloadRefs = append(allPayloadRefs, pRefs...)
			if dErr != nil {
				errs = append(errs, fmt.Errorf("delete orphan chat trigger direct data for project %s: %w", projectID, dErr))
			}
		}
		if stor != nil && len(allPayloadRefs) > 0 {
			overflowPurged, overflowErrs = PurgeOverflowObjects(ctx, stor, allPayloadRefs, logger)
		}
	}
	return bindingsPurged, eventsPurged, firesPurged, overflowPurged, overflowErrs, false, "", errors.Join(errs...)
}

func isNilReflectValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}
