/*
Copyright 2025 The Scion Authors.
*/

package telemetry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	colmetricpb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricpb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// metricFlushInterval is the minimum interval between metric exports to Cloud
// Monitoring. This prevents sampling-rate violations when multiple short-lived
// processes (hooks) send metrics in rapid succession.
const metricFlushInterval = 15 * time.Second

const (
	metricMaxAttempts = 20
	metricMaxAge      = 5 * time.Minute

	// Each async span/log export queue owns at most a quarter of the shared
	// admissionBudget (entries, records and bytes, including the batch in
	// flight), so one stalled signal leaves headroom for metrics and the
	// sibling signal instead of exhausting the whole budget.
	asyncExportQueueEntries = maxRetainedEntries / 4
	asyncExportQueueRecords = maxRetainedRecords / 4
	asyncExportQueueBytes   = maxRetainedBytes / 4
	asyncExportTimeout      = intakeDeadline
	// asyncExportMaxAge drops queued batches that waited longer than this
	// behind a stalled backend, mirroring metricMaxAge.
	asyncExportMaxAge = metricMaxAge
	// asyncExportStopBudget caps the share of the Stop deadline spent
	// draining span/log queues (at most half of the remaining time); the
	// drain runs concurrently with the final metric flush.
	asyncExportStopBudget = 5 * time.Second
	// asyncExportCancelGrace bounds how long Stop waits for workers to unwind
	// after their export context is canceled. A worker blocked in a call that
	// ignores its context (Cloud Logging Logger.Flush) leaves Stop incomplete.
	asyncExportCancelGrace = 200 * time.Millisecond
)

type spanExportItem struct {
	spans      []*tracepb.ResourceSpans
	bytes      int
	count      int
	enqueuedAt time.Time
}

type logExportItem struct {
	logs       []*logspb.ResourceLogs
	bytes      int
	count      int
	enqueuedAt time.Time
}

// asyncQueueUsage is one async export queue's share of admissionBudget,
// counting queued batches and the batch in flight. Guarded by asyncExportMu.
type asyncQueueUsage struct {
	bytes, records, entries int
}

type metricAdmission struct {
	bytes, records int
	at             time.Time
	streams        []metricStreamKey
}

// Pipeline orchestrates the telemetry collection and forwarding.
type Pipeline struct {
	config *Config
	// loopbackConfig is a copy of config whose GRPCPort/HTTPPort are the
	// ports the receiver actually bound (they differ when config asks for
	// port 0). Set by Start once the receiver listens; config's ports are
	// never mutated so a restart re-binds against the configured ports
	// (Start may clear config.CloudEnabled when cloud export is disabled
	// or degraded).
	loopbackConfig     atomic.Pointer[Config]
	nativeMeteringOnly atomic.Bool // when true, native harness logs/metrics/spans are never forwarded to the cloud exporter
	receiver           *Receiver
	exporter           *CloudExporter
	policy             *receiverPolicy
	mu                 sync.Mutex
	running            bool
	cloudInitDegraded  bool         // true when cloud export failed/misconfigured at Start while Hub usage sink kept the pipeline running
	shutdownErr        error        // preserves a completed one-shot SDK shutdown failure
	deliveryState      atomic.Value // string; readable without taking the lifecycle mutex
	diagnosticMu       sync.Mutex
	diagnosticLast     time.Time
	diagnosticCancel   context.CancelFunc
	diagnosticDone     chan struct{}
	healthCancel       context.CancelFunc
	exportErrors       otelmetric.Int64Counter
	meter              otelmetric.Meter
	retryConfig        RetryConfig
	usageDeriver       atomic.Pointer[UsageDeriver]
	agyTailer          atomic.Pointer[AntigravitySQLiteTailer]
	agyDetectVersion   func(context.Context) (string, error) // optional override for tests; nil uses detectAgyVersionManaged
	agyActiveAtStop    atomic.Bool                           // preserved across Pipeline.Stop so emitFinalHealth still reports sqlite_native enabled
	driftLatched       atomic.Bool                           // preserved across Pipeline.Stop after agyTailer is swapped nil
	analytics          analyticsState                        // agent.usage outbox + drainer (analytics_drainer.go)
	health             healthEmitter                         // telemetry.health events (health.go)
	sessionUsageSink   atomic.Pointer[SessionUsageSink]
	// suppressDirectOTel is true when the Hub usage sink is active and the Hub
	// advertised suppress_direct_otel=true (Tokenomics P2.2 D3). When true,
	// handleMetrics strips gen_ai.api.calls and scion.usage.tokens before
	// direct export while leaving traces, logs, non-canonical metrics, and raw
	// native metrics policy unchanged.
	// suppressMu serializes suppression flips (flush-then-flip) against
	// UsageDeriver's in-memory recordAnalytics+record pair so increments
	// derived under one decision are flushed through handleMetrics before the
	// flag swaps. handleMetrics and any path reachable from a flushed
	// canonical-counter batch must NEVER acquire suppressMu.
	suppressMu         sync.RWMutex
	suppressDirectOTel atomic.Bool
	// apiOutcomeObserver receives model API outcomes (api_outcome.go).
	apiOutcomeObserver atomic.Pointer[APIOutcomeObserver]
	intakeMu           sync.Mutex
	intakeClosed       bool
	intakeActive       int
	intakeDone         chan struct{}

	metricsDropWarned        sync.Once
	logsDropWarned           sync.Once
	spansDropWarned          sync.Once
	policyRejectedSpans      atomic.Int64
	policyRejectedLogs       atomic.Int64
	policyRejectedDataPoints atomic.Int64
	policyRejectedRequests   atomic.Int64

	metricStateMu                                                  sync.Mutex
	metricExportMu                                                 sync.Mutex
	metricStreams                                                  *metricStreams
	metricPossibleEnds                                             map[cloudMetricIdentity]uint64
	metricPending                                                  []*metricpb.ResourceMetrics
	metricDirtyAdmissions, metricPendingAdmissions                 []metricAdmission
	metricPendingAttempts                                          int
	metricNow                                                      func() time.Time
	metricRejectedPoints                                           atomic.Int64
	metricFlushCtx                                                 context.Context
	metricFlushCnl                                                 context.CancelFunc
	metricExportCtx                                                context.Context
	metricExportCnl                                                context.CancelFunc
	metricLastFlush                                                time.Time
	metricFlushWg                                                  sync.WaitGroup
	asyncExportMu                                                  sync.Mutex
	asyncExportClosed                                              bool
	asyncExportQueueCap                                            int // optional entry-cap override for tests; 0 uses asyncExportQueueEntries
	spanExportCh                                                   chan spanExportItem
	logExportCh                                                    chan logExportItem
	spanQueueUsage, logQueueUsage                                  asyncQueueUsage
	asyncExportCnl                                                 context.CancelFunc
	asyncExportDone                                                chan struct{} // closed when both workers exit; cleared once a Stop observes it
	budget                                                         admissionBudget
	spanDiagnostics, metricDiagnostics, logDiagnostics             signalDiagnostics
	metricDirtyBytes, metricDirtyRecords, metricDirtyEntries       int
	metricPendingBytes, metricPendingRecords, metricPendingEntries int
	metricBatchSequence, metricPendingSequence                     uint64

	authStandDown authStandDown
}

var canonicalUsageCounterMetrics = map[string]bool{
	telemetrycontract.MetricAPICalls:    true,
	telemetrycontract.MetricUsageTokens: true,
}

// SuppressDirectOTel reports whether direct container export of the two
// canonical usage counters (gen_ai.api.calls, scion.usage.tokens) is currently
// suppressed in favor of Hub OTel re-emission.
func (p *Pipeline) SuppressDirectOTel() bool {
	if p == nil {
		return false
	}
	return p.suppressDirectOTel.Load()
}

func (p *Pipeline) withSuppressReadLock(fn func()) {
	if p == nil {
		fn()
		return
	}
	p.suppressMu.RLock()
	defer p.suppressMu.RUnlock()
	fn()
}

func (p *Pipeline) setSuppressDirectOTel(suppress bool) {
	if p == nil {
		return
	}
	if p.suppressDirectOTel.Load() == suppress {
		return
	}
	p.suppressMu.Lock()
	defer p.suppressMu.Unlock()
	if p.suppressDirectOTel.Load() == suppress {
		return
	}
	// Flush-then-flip: force-flush any pending deltas in the usage deriver
	// through handleMetrics under the OLD suppression decision before swapping
	// the flag, so increments derived under one decision are neither stripped
	// nor exported under the other.
	//
	// Deadlock invariant: handleMetrics reads suppressDirectOTel atomically
	// and never acquires suppressMu; ProcessResourceMetrics skips
	// usageMetricScope batches so flushed canonical counters cannot re-enter
	// suppressMu.RLock.
	if deriver := p.usageDeriver.Load(); deriver != nil {
		flushCtx, cancel := context.WithTimeout(context.Background(), usageDeriverFlushTimeout)
		if err := deriver.ForceFlush(flushCtx); err != nil {
			deriver.recordSuppressFlushFailure()
			log.Warn("Usage deriver flush before suppression switch failed (suppressed=%t): %v", suppress, err)
		}
		cancel()
	}
	p.suppressDirectOTel.Store(suppress)
	log.Info("Direct container export of canonical usage counters suppressed=%t", suppress)
}

func (p *Pipeline) now() time.Time {
	if p.metricNow != nil {
		return p.metricNow()
	}
	return time.Now()
}

// New creates a new telemetry pipeline.
// Returns nil if telemetry is not enabled.
func New() *Pipeline {
	config := LoadConfig()
	if !config.Enabled {
		return nil
	}
	return &Pipeline{
		config:      config,
		policy:      newReceiverPolicy(config),
		retryConfig: DefaultRetryConfig(),
	}
}

// NewWithConfig creates a new telemetry pipeline with explicit configuration.
func NewWithConfig(config *Config) *Pipeline {
	if config == nil || !config.Enabled {
		return nil
	}
	return &Pipeline{
		config:      config,
		policy:      newReceiverPolicy(config),
		retryConfig: DefaultRetryConfig(),
	}
}

// UsageActivation is the outcome of Pipeline.ActivateUsageSource. Every
// value other than UsageActivated names the reason activation was skipped,
// so callers can explain to operators why pipeline-side usage collection
// stayed off.
type UsageActivation string

const (
	// UsageActivated means a native deriver or SQLite native tailer was built
	// and started.
	UsageActivated UsageActivation = "activated"
	// UsageActivationNotNative means the requested source is neither
	// UsageSourceNative nor UsageSourceSQLiteNative, so there is nothing for
	// the pipeline to activate.
	UsageActivationNotNative UsageActivation = "source is not native"
	// UsageActivationRuntimeEnvPrecedence means SCION_USAGE_SOURCE is
	// present in this process's environment (even if empty), and so wins.
	UsageActivationRuntimeEnvPrecedence UsageActivation = "runtime SCION_USAGE_SOURCE takes precedence"
	// UsageActivationNotRunning is returned when the pipeline is nil, has
	// not been started, has been stopped, or has no bound loopback config
	// (which cannot happen once Start has succeeded).
	UsageActivationNotRunning UsageActivation = "telemetry pipeline is not running"
	// UsageActivationAlreadyActive means a deriver with rules or an active
	// SQLite native tailer is already in place and is left untouched.
	UsageActivationAlreadyActive UsageActivation = "native usage derivation is already active"
	// UsageActivationNoHarnessRule means SCION_HARNESS has no matching rule
	// for the requested usage source (no native rule, or non-antigravity for
	// sqlite_native).
	UsageActivationNoHarnessRule UsageActivation = "harness has no native usage rule"
	// UsageActivationAnalyticsDisabled means sqlite_native could not start
	// because no analytics outbox sink is active.
	UsageActivationAnalyticsDisabled UsageActivation = "analytics outbox is not enabled"
)

// ActivateUsageSource enables pipeline-side usage collection (the native OTLP
// deriver for UsageSourceNative, or the Antigravity SQLite tailer for
// UsageSourceSQLiteNative) on an already-running pipeline when the usage
// source is selected after Start, e.g. by a container-script provisioner's env
// overlay, which sciontool init loads only after the receiver is up
// (ptone/scion#3391). Without this, Start's environment-only check sees the
// source unset and pipeline-side usage collection stays off for the lifetime
// of the process.
//
// It is deliberately narrow:
//   - only UsageSourceNative and UsageSourceSQLiteNative activate anything;
//     every other value (including "hooks", which the hook subprocess handles
//     on its own) is ignored;
//   - if SCION_USAGE_SOURCE is present in this process's environment, even
//     with an empty value, it wins. This matches the additive overlay merge,
//     which keeps any existing key for the harness child, so Start has
//     already made the authoritative choice;
//   - an already-active deriver or tailer is left untouched, so usage is never
//     counted twice;
//   - SCION_HARNESS gating still applies: a harness with no matching rule (or
//     a non-antigravity harness for sqlite_native) stays a no-op;
//   - activation is refused before Start and after Stop (this assumes Stop
//     completed; sciontool init activates once, before any Stop).
//
// It returns UsageActivated when the deriver or tailer was started, and
// otherwise the reason it was skipped.
func (p *Pipeline) ActivateUsageSource(ctx context.Context, source string) (UsageActivation, error) {
	if source != UsageSourceNative && source != telemetrycontract.UsageSourceSQLiteNative {
		return UsageActivationNotNative, nil
	}
	// Known limitation (predates ptone/scion#3391): the supervisor applies
	// fetched hub secret overrides after the overlay merge, replacing the
	// empty runtime placeholders. A secret named SCION_USAGE_SOURCE would
	// therefore reach the child while this check sees only the empty
	// placeholder and keeps native usage off. Usage sources are not secrets,
	// so this is not supported.
	if _, ok := os.LookupEnv("SCION_USAGE_SOURCE"); ok {
		return UsageActivationRuntimeEnvPrecedence, nil
	}
	if p == nil {
		return UsageActivationNotRunning, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.running {
		return UsageActivationNotRunning, nil
	}
	if source == telemetrycontract.UsageSourceSQLiteNative {
		if os.Getenv("SCION_HARNESS") != "antigravity" {
			return UsageActivationNoHarnessRule, nil
		}
		if p.agyTailer.Load() != nil {
			return UsageActivationAlreadyActive, nil
		}
		if p.analytics.sqliteNative == nil {
			return UsageActivationAnalyticsDisabled, nil
		}
		if err := p.startAgySQLiteTailerLocked(ctx); err != nil {
			return "", fmt.Errorf("starting antigravity sqlite tailer: %w", err)
		}
		return UsageActivated, nil
	}
	if current := p.usageDeriver.Load(); current != nil && len(current.rules) > 0 {
		return UsageActivationAlreadyActive, nil
	}
	loopbackConfig := p.loopbackConfig.Load()
	if loopbackConfig == nil {
		return UsageActivationNotRunning, nil
	}
	deriver, err := newUsageDeriverForSource(ctx, loopbackConfig, source)
	if err != nil {
		return "", fmt.Errorf("creating usage deriver: %w", err)
	}
	deriver.sessionUsage = p.forwardSessionUsage
	deriver.apiOutcome = p.forwardAPIOutcome
	deriver.analytics = p.analytics.native
	deriver.suppressGuard = p.withSuppressReadLock
	if len(deriver.rules) == 0 {
		return UsageActivationNoHarnessRule, nil
	}
	// p.mu serializes this with Start and Stop, the only other writers, so
	// a plain Store cannot overwrite a deriver activated concurrently.
	// handleLogs and handleMetrics Load the pointer per request; an
	// in-flight request that loaded the old no-op deriver derives nothing.
	p.usageDeriver.Store(deriver)
	return UsageActivated, nil
}

// SetAgyVersionDetector overrides the agy binary version detector used when
// this pipeline starts its Antigravity SQLite tailer. Intended for tests that
// run without a system-installed agy binary; nil restores the default managed
// detector (detectAgyVersionManaged).
func (p *Pipeline) SetAgyVersionDetector(fn func(context.Context) (string, error)) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.agyDetectVersion = fn
	p.mu.Unlock()
}

// startAgySQLiteTailerLocked starts the Antigravity local SQLite usage tailer
// whenever an analytics sink (Hub usage outbox and/or GCP analytics) is active.
// Neither nativeMeteringOnly nor cloudInitDegraded blocks it:
//   - nativeMeteringOnly only suppresses forwarding non-sciontool OTLP signals
//     to the cloud exporter; the SQLite tailer emits only sciontool's own
//     agent.usage metering events, which are intended to flow under metering
//     policy.
//   - cloudInitDegraded means cloud export failed/was misconfigured at Start
//     while the Hub usage sink kept the pipeline running; Hub-only metering
//     (including sqlite_native) intentionally continues operating while
//     deliveryState remains "degraded".
func (p *Pipeline) startAgySQLiteTailerLocked(ctx context.Context) error {
	if p.analytics.sqliteNative == nil {
		log.Debug("Antigravity SQLite tailer not started: analytics outbox is disabled")
		return nil
	}
	agentHome := p.analytics.agentHome
	if agentHome == "" {
		agentHome, _ = os.UserHomeDir()
	}
	hasCloudExporter := p.exporter.routesMetrics()
	tailer := NewAntigravitySQLiteTailer(AntigravitySQLiteConfig{
		AgentHome:      agentHome,
		WakeOwner:      p.analytics.owner,
		Analytics:      p.analytics.sqliteNative,
		LoopbackConfig: p.loopbackConfig.Load(),
		DetectVersion:  p.agyDetectVersion,
		OTelExportActive: func() bool {
			return hasCloudExporter && !p.SuppressDirectOTel()
		},
		SessionUsage: p.forwardSessionUsage,
	})
	if err := tailer.Start(ctx); err != nil {
		return err
	}
	p.agyTailer.Store(tailer)
	return nil
}

// Start starts the telemetry pipeline.
func (p *Pipeline) Start(ctx context.Context) error {
	if p == nil {
		return nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.running {
		return fmt.Errorf("pipeline already running")
	}

	// Log credential resolution for diagnostics
	if p.config.GCPCredentialsFile != "" {
		source := "env"
		if envVal := os.Getenv(EnvGCPCredentials); envVal == "" {
			source = "well-known-path"
		}
		slog.Info("telemetry pipeline credential resolution",
			"credentials_file", p.config.GCPCredentialsFile,
			"source", source,
			"project_id", p.config.ProjectID,
			"provider", p.config.CloudProvider,
			"cloud_configured", p.config.IsCloudConfigured(),
		)
	} else if p.config.IsCloudConfigured() {
		slog.Info("telemetry pipeline credential resolution",
			"credentials_file", "",
			"source", "adc",
			"project_id", p.config.ProjectID,
			"provider", p.config.CloudProvider,
			"cloud_configured", true,
		)
	}

	cloudInitDegraded := false
	// Create cloud exporter if configured
	if p.config.IsCloudConfigured() {
		// Log credential source for diagnostics. ADC (Application Default
		// Credentials) is the standard GCP best practice, so we don't warn
		// about it. We only warn when credentials are resolved via the
		// well-known file path fallback, which is less reliable than an
		// explicit environment variable.
		if p.config.IsGCP() && p.config.GCPCredentialsFile != "" {
			if envVal := os.Getenv(EnvGCPCredentials); envVal == "" {
				slog.Warn("telemetry credentials loaded from well-known path fallback, not environment variable",
					"credentials_file", p.config.GCPCredentialsFile,
					"project_id", p.config.ProjectID,
					"hint", fmt.Sprintf("set %s to make credential source explicit", EnvGCPCredentials),
				)
			}
		}

		exporter, err := NewCloudExporter(ctx, p.config)
		if err != nil {
			if p.analytics.hubSinkCfg != nil {
				// Hub usage metering must not depend on the cloud exporter starting:
				// disable cloud export, surface degraded delivery state in telemetry
				// health/diagnostics, and continue starting the Hub usage sink,
				// outbox, and loopback receiver.
				cloudInitDegraded = true
				p.config.CloudEnabled = false
				slog.Error("telemetry cloud exporter failed to start; continuing with Hub usage metering only",
					"error", err,
					"provider", p.config.CloudProvider,
					"delivery_state", "degraded",
				)
			} else {
				p.deliveryState.Store("failed")
				p.logDeliverySnapshot(true)
				return fmt.Errorf("failed to create cloud exporter: %w", err)
			}
		} else {
			p.exporter = exporter
			p.attachGCPAsyncLogErrorHook(exporter.gcpExporter)
			mode := "OTLP"
			if p.config.IsGCP() {
				mode = "GCP-native"
				if p.config.Endpoint != "" {
					log.Info("Cloud endpoint %q is ignored in GCP-native mode (SDKs use built-in endpoints)", p.config.Endpoint)
				}
			}
			log.Info("Cloud exporter initialized (%s, project: %s)", mode, p.config.ProjectID)
		}
	} else {
		switch {
		case p.config.CloudEnabled && p.config.isGCPBlockedWithoutCredentials():
			// Hub-wide GCP telemetry may be enabled on an agent running in
			// metadata mode block without an assigned service account or
			// telemetry key file. Disable cloud export cleanly and keep the
			// local pipeline (and hub-reported counts) running instead of
			// failing Start or logging repeated ADC auth errors (ptone/scion#8494).
			p.config.CloudEnabled = false
			slog.Info("telemetry cloud export disabled: GCP metadata mode is block and no telemetry credentials file is present; assign a service account (--service-account) or configure the scion-telemetry-gcp-credentials secret (SCION_OTEL_GCP_CREDENTIALS)",
				"metadata_mode", p.config.MetadataMode,
				"provider", p.config.CloudProvider,
			)
		case p.config.CloudEnabled && p.config.CloudEnabledExplicit:
			if p.analytics.hubSinkCfg != nil {
				// Cloud export was asked for explicitly without a destination,
				// but Hub usage metering is active: surface the misconfiguration
				// via degraded delivery state and continue running the Hub sink
				// and loopback receiver.
				cloudInitDegraded = true
				p.config.CloudEnabled = false
				if p.config.IsGCP() && p.config.ProjectID == "" {
					slog.Warn("telemetry cloud export disabled — GCP mode requires a project ID; continuing with Hub usage metering only",
						"env_checked", EnvProjectID,
						"delivery_state", "degraded",
					)
				} else {
					slog.Warn("telemetry cloud export explicitly enabled without a configured destination; continuing with Hub usage metering only",
						"delivery_state", "degraded",
					)
				}
			} else {
				// Cloud export was asked for explicitly but has nowhere to go:
				// a real misconfiguration, so the pipeline refuses to start.
				p.deliveryState.Store("failed")
				p.logDeliverySnapshot(true)
				if p.config.IsGCP() && p.config.ProjectID == "" {
					slog.Warn("telemetry cloud export disabled — GCP mode requires a project ID", "env_checked", EnvProjectID)
				}
				return fmt.Errorf("cloud telemetry enabled but destination is not configured")
			}
		case p.config.CloudEnabled:
			// Cloud export is on only by default and no destination is
			// configured: leave it off and run the local pipeline, the
			// same as with cloud export disabled (ptone/scion#7104).
			// CloudEnabled is cleared so intake, delivery state and Stop
			// all behave exactly as they do with cloud export disabled;
			// left set, intake would reject every batch as "cloud
			// exporter unavailable".
			p.config.CloudEnabled = false
			if p.config.IsGCP() && p.config.ProjectID == "" {
				slog.Warn("telemetry cloud export disabled — GCP mode requires a project ID", "env_checked", EnvProjectID)
			} else {
				slog.Info("telemetry cloud export disabled: no destination configured")
			}
		default:
			slog.Info("telemetry cloud export disabled")
		}
	}

	// Start analytics outbox/drainer whenever either the Hub usage sink or a
	// GCP exporter is active.
	var gcpExporter *GCPExporter
	if p.exporter != nil {
		gcpExporter = p.exporter.gcpExporter
	}
	p.analytics.supportedSignals = p.supportedUsageSignals
	p.analytics.onSuppressChanged = p.setSuppressDirectOTel
	p.analytics.isSuppressed = p.SuppressDirectOTel
	p.analytics.schemaDrift = p.schemaDriftDetected
	p.analytics.start(ctx, gcpExporter)

	// Start asynchronous span and log export workers before opening intake so
	// loopback callers (including short-lived hook commands bounded by
	// HookExportTimeout) are never coupled to remote cloud RPC latency.
	if p.exporter != nil {
		p.startAsyncExporters()
	}

	// Create receiver with span and metric handlers
	p.intakeMu.Lock()
	p.intakeClosed = false
	p.intakeDone = nil
	p.intakeMu.Unlock()
	p.receiver = NewReceiver(p.config, p.acceptSpans, WithMetricHandler(p.acceptMetrics), WithLogHandler(p.acceptLogs))

	// Start receiver
	if err := p.receiver.Start(ctx); err != nil {
		p.deliveryState.Store("failed")
		p.logDeliverySnapshot(true)
		p.drainAsyncExports(ctx)
		p.analytics.stop(ctx)
		if p.exporter != nil {
			_ = p.exporter.Shutdown(ctx)
		}
		return fmt.Errorf("failed to start receiver: %w", err)
	}

	// Construct the usage deriver after the receiver is listening, since it
	// exports over loopback back into this same receiver (design §3.3). A
	// harness with no matching rule, or SCION_USAGE_SOURCE unset, yields a
	// cheap no-op deriver (D4/D10); only a construction failure is logged.
	// Start is not the only decision point: when SCION_USAGE_SOURCE is absent
	// from this process's environment (a present key wins even when empty),
	// init can later activate native usage from the provisioner's env overlay
	// via ActivateUsageSource (ptone/scion#3391).
	// p.usageDeriver is an atomic.Pointer: a log request can arrive
	// concurrently with this Store, between receiver.Start returning above
	// and this assignment running, and handleLogs's Load must never race it.
	// In-process loopback producers (this deriver, initSelfMetrics, and
	// init.go's lifecycle providers via Config) dial the receiver's bound
	// gRPC port, not the configured one: with SCION_OTEL_GRPC_PORT=0 the
	// configured port is 0 and the receiver listens on an ephemeral port.
	grpcPort, httpPort := p.receiver.BoundPorts()
	loopbackConfig := *p.config
	loopbackConfig.GRPCPort, loopbackConfig.HTTPPort = grpcPort, httpPort
	p.loopbackConfig.Store(&loopbackConfig)
	if deriver, err := NewUsageDeriver(ctx, &loopbackConfig); err != nil {
		log.Error("Failed to create usage deriver: %v", err)
	} else {
		deriver.sessionUsage = p.forwardSessionUsage
		deriver.apiOutcome = p.forwardAPIOutcome
		deriver.analytics = p.analytics.native
		deriver.suppressGuard = p.withSuppressReadLock
		p.usageDeriver.Store(deriver)
	}

	p.cloudInitDegraded = cloudInitDegraded
	p.agyActiveAtStop.Store(false)
	p.driftLatched.Store(false)
	p.running = true
	if os.Getenv("SCION_HARNESS") == "antigravity" && os.Getenv("SCION_USAGE_SOURCE") == telemetrycontract.UsageSourceSQLiteNative {
		if err := p.startAgySQLiteTailerLocked(ctx); err != nil {
			log.Error("Failed to start antigravity SQLite tailer: %v", err)
		}
	}
	if cloudInitDegraded {
		p.deliveryState.Store("degraded")
	} else {
		p.deliveryState.Store("running")
	}
	p.startDiagnosticSnapshots(ctx)
	p.startHealth(ctx, gcpExporter, p.analytics.handles())
	// After startHealth, so the first snapshot shows this run's analytics.
	p.logDeliverySnapshot(true)

	// Start metric flush goroutine for batching exports to Cloud Monitoring.
	if p.exporter.routesMetrics() {
		p.metricFlushCtx, p.metricFlushCnl = context.WithCancel(ctx)
		p.metricExportCtx, p.metricExportCnl = context.WithCancel(ctx)
		p.metricFlushWg.Add(1)
		go func() {
			defer p.metricFlushWg.Done()
			p.metricFlushLoop()
		}()
	}

	// Register pipeline health gauge and export error counter.
	if p.config.IsCloudConfigured() && p.exporter.routesMetrics() {
		p.initSelfMetrics(ctx)
	}

	log.Info("Telemetry pipeline started (gRPC: %d, HTTP: %d)", grpcPort, httpPort)

	return nil
}

// FlushSQLiteUsage runs a bounded synchronous final poll and shutdown of the
// Antigravity SQLite tailer (if active) ahead of Pipeline.Stop, so any final
// DB rows flushed as the harness exited reach the SessionUsageSink before the
// init shutdown backstop reports the open session. Safe to call when p is nil
// or no SQLite tailer is active; idempotent with Pipeline.Stop (which swaps
// agyTailer to nil and preserves agyActiveAtStop / driftLatched).
func (p *Pipeline) FlushSQLiteUsage(ctx context.Context) {
	if p == nil {
		return
	}
	if tailer := p.agyTailer.Swap(nil); tailer != nil {
		p.agyActiveAtStop.Store(true)
		pollCtx, cancel := context.WithTimeout(ctx, usageDeriverFlushTimeout)
		defer cancel()
		if err := tailer.Stop(pollCtx); err != nil && !errors.Is(err, context.Canceled) {
			log.Debug("Antigravity SQLite tailer shutdown error: %v", err)
		}
		if tailer.SchemaDriftDetected() {
			p.driftLatched.Store(true)
		}
	}
}

// Stop stops the telemetry pipeline.
func (p *Pipeline) Stop(ctx context.Context) error {
	if p == nil {
		return nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.running {
		return nil
	}

	// Shut the usage deriver down first, before intake/receiver close (R-2):
	// its Shutdown does a final ForceFlush over its loopback connection back
	// into this same receiver, which must still be listening for that flush
	// to land in the still-open pipeline and reach the exporter via
	// flushMetricsOnStop below. Shutting it down after the receiver closes
	// (as an earlier version of this fix did) makes that flush retry against
	// a dead loopback for its own timeout — measured at 10s — and loses the
	// final increment entirely. This also runs ahead of every early-return
	// branch further down in Stop, so a slow or incomplete pipeline shutdown
	// never skips it.
	// Stop periodic health snapshots first, so none observes the deriver
	// between its release and captureFinalUsage below.
	p.stopHealthLoop()
	if deriver := p.usageDeriver.Swap(nil); deriver != nil {
		deriverCtx, cancel := context.WithTimeout(ctx, usageDeriverFlushTimeout)
		if err := deriver.Shutdown(deriverCtx); err != nil {
			log.Error("Usage deriver shutdown error: %v", err)
		}
		cancel()
		p.captureFinalUsage(deriver)
	}
	// Shut the Antigravity SQLite tailer down before intake/receiver close so
	// its final PollOnce appends any last DB rows to the still-open analytics
	// outbox AND flushes any buffered scion.usage.tokens increments over
	// loopback into the still-open receiver before flushMetricsOnStop runs.
	// Capture active status and drift latch before clearing agyTailer so the
	// final health event and heartbeat remain accurate.
	p.FlushSQLiteUsage(ctx)

	var errs []error
	intakeDone := p.closeIntake()
	if p.diagnosticCancel != nil {
		p.diagnosticCancel()
		<-p.diagnosticDone
		p.diagnosticCancel = nil
		p.diagnosticDone = nil
	}

	// Stop health gauge ticker
	if p.healthCancel != nil {
		p.healthCancel()
		p.healthCancel = nil
	}

	// Stop new periodic flushes without canceling an export already in flight.
	if p.metricFlushCnl != nil {
		p.metricFlushCnl()
		p.metricFlushCnl = nil
	}
	flushDone := make(chan struct{})
	go func() {
		p.metricFlushWg.Wait()
		close(flushDone)
	}()
	select {
	case <-flushDone:
	case <-ctx.Done():
		// The caller's deadline is the bound for a healthy in-flight export.
		if p.metricExportCnl != nil {
			p.metricExportCnl()
		}
		<-flushDone
	}
	if p.metricExportCnl != nil {
		p.metricExportCnl()
		p.metricExportCnl = nil
	}
	if p.receiver != nil {
		if err := p.receiver.Stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("receiver stop error: %w", err))
		}
	}
	select {
	case <-intakeDone:
	default:
		select {
		case <-intakeDone:
		case <-ctx.Done():
			p.deliveryState.Store("degraded")
			p.logDeliverySnapshot(true)
			return fmt.Errorf("telemetry shutdown incomplete: %w; %d receiver handlers still active", ctx.Err(), p.activeIntake())
		}
	}
	if p.receiver != nil {
		// A forced gRPC Stop may have returned while a pre-handler RecvMsg
		// still owns a processing slot. That worker cannot touch pipeline
		// resources after the gate closes, but it must finish before a later
		// Stop call can claim a clean drain.
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for len(p.receiver.decodeSlots) != 0 {
			select {
			case <-ctx.Done():
				p.deliveryState.Store("degraded")
				p.logDeliverySnapshot(true)
				return fmt.Errorf("telemetry shutdown incomplete: %w; %d receiver processing slots still active", ctx.Err(), len(p.receiver.decodeSlots))
			case <-ticker.C:
			}
		}
	}
	// Drain the span/log export queues concurrently with the final metric
	// flush (their exporters and state are independent). The drain gets a
	// capped share of ctx so stalled span/log backends cannot starve metrics,
	// the analytics drain, final health or exporter shutdown.
	drainCtx, drainCancel := context.WithTimeout(ctx, asyncExportDrainBudget(ctx, time.Now()))
	asyncDrained := make(chan bool, 1)
	go func() { asyncDrained <- p.drainAsyncExports(drainCtx) }()
	p.flushMetricsOnStop(ctx)
	asyncComplete := <-asyncDrained
	asyncDrainErr := drainCtx.Err()
	drainCancel()
	p.metricStateMu.Lock()
	residualPending := len(p.metricPending)
	residualDirty := 0
	if p.metricStreams != nil {
		for _, stream := range p.metricStreams.streams {
			if stream.dirty {
				residualDirty++
			}
		}
	}
	if residualPending != 0 || residualDirty != 0 || p.metricPendingEntries+p.metricDirtyEntries != 0 {
		forcedRecords := p.metricPendingRecords + p.metricDirtyRecords
		p.metricDiagnostics.terminal(forcedRecords, terminalCanceled, 0)
		p.recordFinalResidual(forcedRecords)
		log.Error("Telemetry metric shutdown residual: %d pending streams, %d newer dirty streams, %d terminal unconfirmed admitted points", residualPending, residualDirty, forcedRecords)
		errs = append(errs, fmt.Errorf("metric shutdown residual: pending=%d dirty=%d", residualPending, residualDirty))
	}
	p.budget.release(p.metricPendingBytes+p.metricDirtyBytes, p.metricPendingRecords+p.metricDirtyRecords, p.metricPendingEntries+p.metricDirtyEntries)
	p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries = 0, 0, 0
	p.metricDirtyBytes, p.metricDirtyRecords, p.metricDirtyEntries = 0, 0, 0
	p.metricPendingAdmissions, p.metricDirtyAdmissions = nil, nil
	p.metricPendingAttempts = 0
	p.metricPending = nil
	p.metricPendingSequence = 0
	p.metricStreams = nil
	p.metricStateMu.Unlock()
	if unconfirmed := p.spanDiagnostics.unconfirmed.Load() + p.metricDiagnostics.unconfirmed.Load() + p.logDiagnostics.unconfirmed.Load(); unconfirmed > 0 {
		errs = append(errs, fmt.Errorf("telemetry delivery unconfirmed for %d admitted records", unconfirmed))
	}

	// Final bounded analytics drain while the exporter is still open.
	p.analytics.stop(ctx)
	// Final health snapshot: after the final metric flush and analytics
	// drain (it reports their outcome), before the exporter closes. A stop
	// that already has errors is reported as degraded (set again below).
	if len(errs) > 0 || !asyncComplete {
		p.deliveryState.Store("degraded")
	}
	p.emitFinalHealth(ctx)

	if !asyncComplete {
		// A worker is still inside an export call that ignores cancellation
		// (Cloud Logging Logger.Flush takes no context). Keep the exporter
		// open and the pipeline running so a later Stop can finish cleanup
		// once the worker returns, as for an incomplete client Close below.
		p.logDeliverySnapshot(true)
		return fmt.Errorf("telemetry shutdown incomplete: %w; async span/log export workers still active", asyncDrainErr)
	}

	// Shutdown exporter to flush any buffered spans
	if p.exporter != nil {
		if err := p.exporter.Shutdown(ctx); err != nil {
			if p.shutdownErr == nil {
				p.shutdownErr = fmt.Errorf("exporter shutdown error: %w", err)
				log.Error("Telemetry exporter shutdown error: %v", err)
			} else if p.exporter.shutdownComplete() {
				// A later completed Close can report a distinct terminal error.
				errs = append(errs, fmt.Errorf("exporter shutdown error: %w", err))
				log.Error("Telemetry exporter shutdown error: %v", err)
			}
		}
		if !p.exporter.shutdownComplete() {
			// Intake and receiver are closed, but a client whose Close has not
			// started remains owned until a later Stop can finish cleanup.
			p.deliveryState.Store("degraded")
			p.logDeliverySnapshot(true)
			return fmt.Errorf("telemetry shutdown incomplete: %w", p.shutdownErr)
		}
	}

	p.running = false
	if len(errs) > 0 || p.shutdownErr != nil || p.cloudInitDegraded {
		p.deliveryState.Store("degraded")
	} else {
		if p.config != nil && !p.config.CloudEnabled {
			p.deliveryState.Store("disabled")
		} else {
			p.deliveryState.Store("configured")
		}
	}
	p.logDeliverySnapshot(true)
	log.Info("Telemetry pipeline stopped")

	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

// Receiver handlers acquire this gate before touching pipeline state or the
// exporter. Shutdown closes the gate first and keeps resources alive until all
// previously admitted handlers return. A forced Stop may return incomplete;
// another Stop call can finish cleanup after the handlers unwind.
func (p *Pipeline) beginIntake() error {
	p.intakeMu.Lock()
	defer p.intakeMu.Unlock()
	if p.intakeClosed {
		return status.Error(codes.Unavailable, "telemetry receiver is stopping")
	}
	p.intakeActive++
	return nil
}

func (p *Pipeline) endIntake() {
	p.intakeMu.Lock()
	defer p.intakeMu.Unlock()
	p.intakeActive--
	if p.intakeClosed && p.intakeActive == 0 && p.intakeDone != nil {
		close(p.intakeDone)
		p.intakeDone = nil
	}
}

func (p *Pipeline) closeIntake() <-chan struct{} {
	p.intakeMu.Lock()
	defer p.intakeMu.Unlock()
	if p.intakeDone == nil {
		p.intakeDone = make(chan struct{})
		if p.intakeActive == 0 {
			close(p.intakeDone)
		}
	}
	p.intakeClosed = true
	return p.intakeDone
}

func (p *Pipeline) activeIntake() int {
	p.intakeMu.Lock()
	defer p.intakeMu.Unlock()
	return p.intakeActive
}

func (p *Pipeline) acceptSpans(ctx context.Context, spans []*tracepb.ResourceSpans) error {
	if err := p.beginIntake(); err != nil {
		return err
	}
	defer p.endIntake()
	return p.handleSpans(ctx, spans)
}

func (p *Pipeline) acceptMetrics(ctx context.Context, metrics []*metricpb.ResourceMetrics) error {
	if err := p.beginIntake(); err != nil {
		return err
	}
	defer p.endIntake()
	return p.handleMetrics(ctx, metrics)
}

func (p *Pipeline) acceptLogs(ctx context.Context, logs []*logspb.ResourceLogs) error {
	if err := p.beginIntake(); err != nil {
		return err
	}
	defer p.endIntake()
	return p.handleLogs(ctx, logs)
}

// SetNativeMeteringOnly restricts native harness signals (any OTLP resource
// whose service.name is not "sciontool") to local usage derivation only:
// after the usage deriver inspects them, native harness logs, metrics, and
// spans are dropped rather than forwarded to any cloud exporter. sciontool's
// own spans, logs, metrics, and analytics continue flowing normally.
func (p *Pipeline) SetNativeMeteringOnly(enabled bool) {
	if p == nil {
		return
	}
	p.nativeMeteringOnly.Store(enabled)
}

// NativeMeteringOnly reports whether native harness signals are restricted
// to local usage metering only (not forwarded to any cloud exporter).
func (p *Pipeline) NativeMeteringOnly() bool {
	if p == nil {
		return false
	}
	return p.nativeMeteringOnly.Load()
}

func isSciontoolResource(res *resourcepb.Resource) bool {
	if res == nil {
		return false
	}
	for _, kv := range res.GetAttributes() {
		if kv.GetKey() == "service.name" {
			return kv.GetValue().GetStringValue() == "sciontool"
		}
	}
	return false
}

func filterSciontoolSpans(spans []*tracepb.ResourceSpans) []*tracepb.ResourceSpans {
	out := make([]*tracepb.ResourceSpans, 0, len(spans))
	for _, rs := range spans {
		if isSciontoolResource(rs.GetResource()) {
			out = append(out, rs)
		}
	}
	return out
}

func filterSciontoolMetrics(metrics []*metricpb.ResourceMetrics) []*metricpb.ResourceMetrics {
	out := make([]*metricpb.ResourceMetrics, 0, len(metrics))
	for _, rm := range metrics {
		if isSciontoolResource(rm.GetResource()) {
			out = append(out, rm)
		}
	}
	return out
}

// isGeminiCLINativeMetricResource reports whether res is a native metric
// resource emitted by Gemini CLI itself (service.name="gemini-cli") inside a
// gemini-cli agent container (authoritative scion.harness="gemini-cli").
//
// Unlike Claude Code and Codex, @google/gemini-cli's OpenTelemetry SDK
// unconditionally wires a PeriodicExportingMetricReader into NodeSDK whenever
// OTLP telemetry is enabled, ignoring OTEL_METRICS_EXPORTER=none. Its native
// metric batches carry Node.js resource attributes (host.*, process.*,
// service.version, session.id) outside the Cloud Monitoring allowlist.
// Canonical usage (gen_ai.api.calls and scion.usage.tokens) is derived from
// Gemini CLI's OTLP log events under service.name="sciontool", so filtering
// Gemini CLI's native metric batches on GCP avoids periodic InvalidArgument
// rejections without losing usage or hook metrics. Generic OTLP forwarding is
// unchanged.
func isGeminiCLINativeMetricResource(res *resourcepb.Resource) bool {
	if res == nil {
		return false
	}
	sawServiceName := false
	sawHarness := false
	for _, kv := range res.GetAttributes() {
		switch kv.GetKey() {
		case "service.name":
			if kv.GetValue().GetStringValue() != "gemini-cli" {
				return false
			}
			sawServiceName = true
		case "scion.harness":
			if kv.GetValue().GetStringValue() != "gemini-cli" {
				return false
			}
			sawHarness = true
		}
	}
	return sawServiceName && sawHarness
}

func filterGeminiCLINativeMetrics(metrics []*metricpb.ResourceMetrics) []*metricpb.ResourceMetrics {
	out := make([]*metricpb.ResourceMetrics, 0, len(metrics))
	for _, rm := range metrics {
		if isGeminiCLINativeMetricResource(rm.GetResource()) {
			continue
		}
		out = append(out, rm)
	}
	return out
}

func filterSciontoolLogs(logs []*logspb.ResourceLogs) []*logspb.ResourceLogs {
	out := make([]*logspb.ResourceLogs, 0, len(logs))
	for _, rl := range logs {
		if isSciontoolResource(rl.GetResource()) {
			out = append(out, rl)
		}
	}
	return out
}

// DeliveryState reports the local destination lifecycle without implying that
// an intake acknowledgment proves remote delivery.
func (p *Pipeline) DeliveryState() string {
	if p == nil {
		return "disabled"
	}
	if state := p.deliveryState.Load(); state != nil {
		return state.(string)
	}
	if p.config == nil || !p.config.CloudEnabled {
		return "disabled"
	}
	return "configured"
}

// IsRunning returns true if the pipeline is running.
func (p *Pipeline) IsRunning() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running
}

// Config returns the pipeline configuration. Once Start has bound the
// receiver, the returned copy carries the bound GRPCPort and HTTPPort, so
// loopback providers built from it dial the live receiver even when the
// configured ports were 0. Callers must not mutate the result.
func (p *Pipeline) Config() *Config {
	if p == nil {
		return nil
	}
	if cfg := p.loopbackConfig.Load(); cfg != nil {
		return cfg
	}
	return p.config
}

// handleSpans processes incoming spans from the receiver.
func (p *Pipeline) handleSpans(ctx context.Context, resourceSpans []*tracepb.ResourceSpans) error {
	bytes, spanCount := encodedSize(resourceSpans), int(countSpans(resourceSpans))
	if bytes > maxDecodedBytes {
		return status.Error(codes.ResourceExhausted, "trace request exceeds message limit")
	}
	if spanCount == 0 {
		return nil
	}
	if err := p.budget.reserve(bytes, spanCount); err != nil {
		p.spanDiagnostics.rejected.Add(int64(spanCount))
		return err
	}
	committed := false
	defer func() {
		if !committed {
			p.budget.release(bytes, spanCount, 1)
		}
	}()
	// Clone and transform at the receiver boundary before any destination sees
	// the batch. The processed value remains immutable across export retries.
	decision := p.policy.processSpans(resourceSpans)
	if decision.Reason != "" {
		p.spanDiagnostics.rejected.Add(decision.Rejected)
		p.policyRejectedRequests.Add(1)
		p.policyRejectedSpans.Add(decision.Rejected)
		log.Error("Rejected %d spans at telemetry receiver: %s", decision.Rejected, decision.Reason)
		return status.Error(codes.InvalidArgument, decision.Reason)
	}
	filtered := decision.Data
	p.spanDiagnostics.filtered.Add(decision.Filtered)
	if p.nativeMeteringOnly.Load() {
		before := countSpans(filtered)
		filtered = filterSciontoolSpans(filtered)
		if dropped := before - countSpans(filtered); dropped > 0 {
			p.spanDiagnostics.filtered.Add(dropped)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	if p.config.CloudEnabled && p.exporter == nil {
		return status.Error(codes.Unavailable, "cloud exporter unavailable")
	}

	// Count total spans for logging
	processedBytes, processedCount := encodedSize(filtered), int(countSpans(filtered))
	if err := p.budget.resize(bytes, spanCount, processedBytes, processedCount); err != nil {
		p.spanDiagnostics.rejected.Add(int64(spanCount))
		return err
	}
	bytes, spanCount = processedBytes, processedCount

	// Forward to cloud exporter if available.
	// When the pipeline's async export workers are active, enqueue onto the
	// bounded span queue and transfer admission-budget ownership so loopback
	// intake returns promptly without tying remote RPCs to the caller context.
	if p.exporter.routesSpans() {
		handled, queued, err := p.tryEnqueueSpanExport(spanExportItem{
			spans: filtered,
			bytes: bytes,
			count: spanCount,
		})
		if err != nil {
			return err
		}
		if handled {
			committed = queued
			return nil
		}
		p.spanDiagnostics.accepted.Add(int64(spanCount))
		return p.exportSpansBatch(ctx, filtered, spanCount, false)
	}

	p.spanDiagnostics.accepted.Add(int64(spanCount))
	p.spanDiagnostics.dropped.Add(int64(spanCount))
	p.spansDropWarned.Do(func() {
		if p.exporter != nil {
			log.Info("Received %d spans; the telemetry destination takes logs only (%s), so spans are dropped", spanCount, EnvLogEndpoint)
			return
		}
		log.Error("Received %d spans but cloud exporter is not configured — spans will be dropped. Set SCION_GCP_PROJECT_ID or configure telemetry.cloud", spanCount)
	})

	return nil
}

// exportSpansBatch forwards one policy-processed span batch with bounded
// pipeline retries. Underlying SDK and transport calls may have their own
// retry policy within ctx; this count is not a network-attempt guarantee.
func (p *Pipeline) exportSpansBatch(ctx context.Context, filtered []*tracepb.ResourceSpans, spanCount int, alreadyQueued bool) error {
	allow, isProbe := p.allowCloudExport("spans")
	if !allow {
		p.spanDiagnostics.dropped.Add(int64(spanCount))
		return nil
	}
	if !alreadyQueued {
		p.spanDiagnostics.queued.Add(int64(spanCount))
	}
	err := retryExport(ctx, p.retryConfig, "spans", p.spanDiagnostics.countedAttempt(func() error {
		return p.exporter.ExportProtoSpans(ctx, filtered)
	}))
	if err != nil {
		p.spanDiagnostics.failed.Add(1)
		reason, rejected := terminalExportReason(err)
		if rejected < 0 {
			rejected = 0
		}
		p.spanDiagnostics.terminal(spanCount, reason, rejected)
		p.recordExportError(ctx, "spans", err)
		if !p.recordCloudExportOutcome("spans", err, isProbe) {
			log.Error("Failed to export spans to cloud: %v", err)
		}
		return err
	}
	p.recordCloudExportOutcome("spans", nil, isProbe)
	p.spanDiagnostics.success(spanCount)
	log.Debug("Exported %d spans to cloud", spanCount)
	return nil
}

// handleMetrics buffers incoming metrics for periodic export to Cloud Monitoring.
// Metrics are accumulated and flushed at metricFlushInterval to avoid
// sampling-rate violations from rapid writes (e.g. multiple hook processes).
func (p *Pipeline) handleMetrics(ctx context.Context, resourceMetrics []*metricpb.ResourceMetrics) error {
	bytes, records := encodedSize(resourceMetrics), countMetricPoints(resourceMetrics)
	if bytes > maxDecodedBytes {
		return status.Error(codes.ResourceExhausted, "metric request exceeds message limit")
	}
	// Even a request with no supported points must pass kind validation. An
	// unsupported Summary or ExponentialHistogram must never look like an empty
	// successful request merely because the stream accumulator cannot count it.
	for _, rm := range resourceMetrics {
		for _, sm := range rm.GetScopeMetrics() {
			for _, metric := range sm.GetMetrics() {
				if metric == nil {
					p.metricDiagnostics.rejected.Add(int64(records))
					return status.Error(codes.InvalidArgument, "nil metric")
				}
				if _, _, _, err := metricKind(metric); err != nil {
					p.metricDiagnostics.rejected.Add(int64(records))
					return status.Error(codes.InvalidArgument, err.Error())
				}
			}
		}
	}
	if records == 0 {
		return nil
	}
	// The usage deriver sees every request whose wire format is valid, on the
	// raw pre-policy input — mirroring handleLogs's validateLogs guard, even
	// though processMetrics has no per-metric filter to route around (design
	// §3.3). Matched metric names are consumed below, after policy
	// processing, on the GCP path only. Gated on HasMetricRule so a harness
	// with no metric-sourced rule (every one except copilot today) pays
	// neither this extra validateMetrics pass nor ProcessResourceMetrics's
	// walk over the batch.
	var matchedUsageMetrics map[string]bool
	if deriver := p.usageDeriver.Load(); deriver.HasMetricRule() {
		if err := validateMetrics(resourceMetrics); err == nil {
			matchedUsageMetrics = deriver.ProcessResourceMetrics(ctx, resourceMetrics)
		}
	}
	if err := p.budget.reserve(bytes, records); err != nil {
		p.metricDiagnostics.rejected.Add(int64(records))
		return err
	}
	committed := false
	defer func() {
		if !committed {
			p.budget.release(bytes, records, 1)
		}
	}()
	decision := p.policy.processMetrics(resourceMetrics)
	if decision.Reason != "" {
		p.metricDiagnostics.rejected.Add(decision.Rejected)
		p.policyRejectedRequests.Add(1)
		p.policyRejectedDataPoints.Add(decision.Rejected)
		log.Error("Rejected %d metric data points at telemetry receiver: %s", decision.Rejected, decision.Reason)
		return status.Error(codes.InvalidArgument, decision.Reason)
	}
	processed := decision.Data
	p.metricDiagnostics.filtered.Add(decision.Filtered)
	if len(matchedUsageMetrics) > 0 && p.config.IsGCP() {
		// Design §3.3 "Consume semantics for metric-sourced rules": on GCP,
		// matched native metrics are removed here, before metricStreams.add,
		// so they are neither rejected (which would fail the whole request)
		// nor admitted. Generic OTLP leaves processed untouched, so they are
		// forwarded as-is alongside the canonical counters the deriver just
		// emitted over loopback.
		processed = stripMatchedUsageMetrics(processed, matchedUsageMetrics)
	}
	if p.config.IsGCP() {
		// Gemini CLI's NodeSDK has no working native-metrics opt-out and sends
		// non-allowlisted resource attributes (host.*, process.*,
		// service.version, session.id) every export interval; drop only its
		// native metric batches on GCP while preserving sciontool metrics,
		// generic OTLP forwarding, and admission rejection for other producers.
		before := countMetricPoints(processed)
		processed = filterGeminiCLINativeMetrics(processed)
		if dropped := before - countMetricPoints(processed); dropped > 0 {
			p.metricDiagnostics.filtered.Add(int64(dropped))
		}
	}
	if p.nativeMeteringOnly.Load() {
		before := countMetricPoints(processed)
		processed = filterSciontoolMetrics(processed)
		if dropped := before - countMetricPoints(processed); dropped > 0 {
			p.metricDiagnostics.filtered.Add(int64(dropped))
		}
	}
	if p.suppressDirectOTel.Load() {
		// Tokenomics P2.2 (D3): when the Hub usage sink is active and the Hub
		// re-emits canonical counters to a configured sink, suppress direct
		// container export of gen_ai.api.calls and scion.usage.tokens while
		// keeping traces, logs, non-canonical metrics, and raw native metrics
		// policy unchanged. Runs after nativeMeteringOnly so sciontool-derived
		// canonical counters remain subject to suppression in metering-only mode.
		processed = stripMatchedUsageMetrics(processed, canonicalUsageCounterMetrics)
	}
	if len(processed) == 0 {
		return nil
	}
	if p.config.CloudEnabled && p.exporter == nil {
		return status.Error(codes.Unavailable, "cloud exporter unavailable")
	}

	if p.exporter.routesMetrics() {
		processedBytes, processedRecords := encodedSize(processed), countMetricPoints(processed)
		if err := p.budget.resize(bytes, records, processedBytes, processedRecords); err != nil {
			p.metricDiagnostics.rejected.Add(int64(records))
			return err
		}
		bytes, records = processedBytes, processedRecords
		p.metricStateMu.Lock()
		p.ensureMetricStreamsLocked()
		candidate := p.metricStreams.clone()
		if err := candidate.add(processed); err != nil {
			p.metricDiagnostics.rejected.Add(int64(records))
			p.metricStreams.rejected[err.Error()]++
			p.metricRejectedPoints.Add(int64(countMetricPoints(processed)))
			p.metricStateMu.Unlock()
			return status.Error(codes.InvalidArgument, err.Error())
		}
		changed := make([]metricStreamKey, 0, len(candidate.streams))
		for key, current := range candidate.streams {
			prior := p.metricStreams.streams[key]
			if prior == nil || current.dirty != prior.dirty || !proto.Equal(current.metric, prior.metric) {
				changed = append(changed, key)
			}
		}
		if p.config.IsGCP() {
			for _, key := range changed {
				entry := candidate.streams[key]
				if entry.hook {
					continue
				}
				mappedEnd := mappedMonitoringEnd(entry)
				if previous := p.metricPossibleEnds[entry.cloudKey]; previous != 0 && (mappedEnd < previous || mappedEnd-previous < uint64(5*time.Second)) {
					p.metricDiagnostics.rejected.Add(int64(records))
					p.metricStateMu.Unlock()
					return status.Error(codes.InvalidArgument, "unsupported Cloud Monitoring sampling interval")
				}
			}
		}
		p.metricStreams = candidate
		for key := range p.metricPossibleEnds {
			if _, active := candidate.cloudIdentities[key]; !active {
				delete(p.metricPossibleEnds, key)
			}
		}
		if len(changed) == 0 {
			// A duplicate or older point made no stream state eligible for
			// export. It owns no retained request entry or delivery credit.
			p.metricDiagnostics.filtered.Add(int64(records))
			p.metricStateMu.Unlock()
			return nil
		}
		committed = true
		p.metricDiagnostics.accepted.Add(int64(records))
		p.metricDiagnostics.queued.Add(int64(records))
		p.metricDirtyBytes += bytes
		p.metricDirtyRecords += records
		p.metricDirtyEntries++
		p.metricDirtyAdmissions = append(p.metricDirtyAdmissions, metricAdmission{bytes: bytes, records: records, at: p.now(), streams: changed})
		p.metricStateMu.Unlock()
		log.Debug("Accepted %d policy-processed resource metric batches", len(processed))
	} else {
		p.metricDiagnostics.accepted.Add(int64(records))
		p.metricDiagnostics.dropped.Add(int64(records))
		metricCount := 0
		for _, rm := range processed {
			for _, sm := range rm.ScopeMetrics {
				metricCount += len(sm.Metrics)
			}
		}
		p.metricsDropWarned.Do(func() {
			if p.exporter != nil {
				log.Info("Received %d metrics; the telemetry destination takes logs only (%s), so metrics are dropped", metricCount, EnvLogEndpoint)
				return
			}
			log.Error("Received %d metrics but cloud exporter is not configured — metrics will be dropped. Set SCION_GCP_PROJECT_ID or configure telemetry.cloud", metricCount)
		})
	}

	return nil
}

// metricFlushLoop periodically flushes metric streams to Cloud Monitoring.
func (p *Pipeline) metricFlushLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-p.metricFlushCtx.Done():
			return
		case <-ticker.C:
			p.flushMetricBuffer(p.metricExportCtx, false)
		}
	}
}

// expireMetricAdmissions runs with metricExportMu held. A terminal pending
// snapshot leaves the cumulative baseline intact; only its admitted ownership
// and immutable retry state are removed.
func (p *Pipeline) expireMetricAdmissions(now time.Time) {
	p.metricStateMu.Lock()
	defer p.metricStateMu.Unlock()
	if len(p.metricPendingAdmissions) != 0 && !now.Before(p.metricPendingAdmissions[0].at.Add(metricMaxAge)) {
		p.disposeMetricPending(terminalAgeLimit)
	}
	if len(p.metricDirtyAdmissions) == 0 {
		return
	}
	kept := p.metricDirtyAdmissions[:0]
	expiredStreams := make(map[metricStreamKey]struct{})
	for _, admission := range p.metricDirtyAdmissions {
		if now.Before(admission.at.Add(metricMaxAge)) {
			kept = append(kept, admission)
			continue
		}
		p.metricDiagnostics.terminal(admission.records, terminalAgeLimit, 0)
		p.budget.release(admission.bytes, admission.records, 1)
		p.metricDirtyBytes -= admission.bytes
		p.metricDirtyRecords -= admission.records
		p.metricDirtyEntries--
		for _, key := range admission.streams {
			expiredStreams[key] = struct{}{}
		}
	}
	p.metricDirtyAdmissions = kept
	for _, admission := range kept {
		for _, key := range admission.streams {
			delete(expiredStreams, key)
		}
	}
	if p.metricStreams != nil {
		for key := range expiredStreams {
			if entry := p.metricStreams.streams[key]; entry != nil {
				entry.dirty = false
			}
		}
	}
}

// disposeMetricPending requires metricStateMu and metricExportMu. The later
// dirty state, if any, retains its original admission timestamps.
func (p *Pipeline) disposeMetricPending(reason terminalReason) {
	p.metricDiagnostics.terminal(p.metricPendingRecords, reason, 0)
	p.budget.release(p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries)
	p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries = 0, 0, 0
	p.metricPendingAdmissions = nil
	p.metricPendingAttempts = 0
	p.metricPending = nil
	p.metricPendingSequence = 0
	if p.metricStreams != nil {
		p.metricStreams.clearPendingMarker()
	}
}

// flushMetricsOnStop waits for the next safe Cloud write slot when the caller
// has enough time. A short deadline leaves state intact for the residual error.
func (p *Pipeline) flushMetricsOnStop(ctx context.Context) {
	for ctx.Err() == nil {
		p.metricStateMu.Lock()
		hasWork := len(p.metricPending) != 0 || p.metricStreams != nil && p.metricStreams.hasDirty()
		nextFlush := p.metricLastFlush.Add(metricFlushInterval)
		p.metricStateMu.Unlock()
		if !hasWork {
			return
		}
		if !p.exporter.routesMetrics() {
			return
		}
		if p.isAuthStandingDown("metrics") {
			p.metricStateMu.Lock()
			dropped := p.metricPendingRecords + p.metricDirtyRecords
			if dropped > 0 {
				p.metricDiagnostics.dropped.Add(int64(dropped))
			}
			p.budget.release(p.metricPendingBytes+p.metricDirtyBytes, dropped, p.metricPendingEntries+p.metricDirtyEntries)
			p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries = 0, 0, 0
			p.metricDirtyBytes, p.metricDirtyRecords, p.metricDirtyEntries = 0, 0, 0
			p.metricPendingAdmissions, p.metricDirtyAdmissions = nil, nil
			p.metricPendingAttempts = 0
			p.metricPending = nil
			p.metricPendingSequence = 0
			if p.metricStreams != nil {
				for _, stream := range p.metricStreams.streams {
					stream.dirty = false
				}
				p.metricStreams.clearPendingMarker()
			}
			p.metricStateMu.Unlock()
			return
		}
		if delay := time.Until(nextFlush); delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
		// A retryable failure retains the immutable pending snapshot. Recheck
		// work and wait for the next post-completion cadence slot while the
		// caller still has time; terminal and successful calls clear ownership.
		if !p.flushMetricBuffer(ctx, false) {
			// A clock-ineligible whole batch must not make Stop spin after
			// the ordinary cadence target has passed.
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return
			}
		}
	}
}

// ensureMetricStreamsLocked lazily creates the cumulative stream state with
// the provider mode and clock this pipeline uses. Both the admission path
// and the flush loop may be first to need it — the flush loop ticks every
// second from Start, so it usually wins — and whichever creates it must set
// gcp, or every later stream is admitted without the GCP-only guards and
// hook counters get no collector epoch (a zero cumulative start time that
// Cloud Monitoring rejects). Caller holds metricStateMu.
func (p *Pipeline) ensureMetricStreamsLocked() {
	if p.metricStreams != nil {
		return
	}
	p.metricStreams = newMetricStreams()
	p.metricStreams.gcp = p.config.IsGCP()
	p.metricStreams.now = p.now
}

// flushMetricBuffer exports one immutable cumulative snapshot at a time.
//
// Cloud Monitoring requires at least five seconds between point end times in
// one series. The longer metricFlushInterval spaces exporter calls; snapshotGCP
// separately checks end-time eligibility. Tests may force a flush; shutdown
// observes the cadence and reports residual state if it cannot drain safely.
func (p *Pipeline) flushMetricBuffer(ctx context.Context, force bool) bool {
	p.metricExportMu.Lock()
	defer p.metricExportMu.Unlock()
	p.expireMetricAdmissions(p.now())
	p.metricStateMu.Lock()
	sinceLastFlush := p.now().Sub(p.metricLastFlush)
	if !force && sinceLastFlush < metricFlushInterval {
		p.metricStateMu.Unlock()
		log.Debug("Skipping metric flush — last export was %v ago (minimum %v)", sinceLastFlush.Round(time.Millisecond), metricFlushInterval)
		return false
	}
	p.ensureMetricStreamsLocked()
	if len(p.metricPending) == 0 {
		if p.config.IsGCP() {
			batch, ends, eligible := p.metricStreams.snapshotGCP(p.now(), p.metricPossibleEnds)
			if !eligible {
				p.metricStateMu.Unlock()
				return false
			}
			p.metricPending = batch
			if p.metricPossibleEnds == nil {
				p.metricPossibleEnds = make(map[cloudMetricIdentity]uint64)
			}
			for key, end := range ends {
				p.metricPossibleEnds[key] = end
			}
		} else {
			p.metricPending = p.metricStreams.snapshot()
		}
		if len(p.metricPending) != 0 {
			p.metricBatchSequence++
			p.metricPendingSequence = p.metricBatchSequence
		}
		p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries = p.metricDirtyBytes, p.metricDirtyRecords, p.metricDirtyEntries
		p.metricPendingAdmissions, p.metricDirtyAdmissions = p.metricDirtyAdmissions, nil
		p.metricPendingAttempts = 0
		p.metricDirtyBytes, p.metricDirtyRecords, p.metricDirtyEntries = 0, 0, 0
	}
	batch := p.metricPending
	sequence := p.metricPendingSequence
	p.metricStateMu.Unlock()

	if len(batch) == 0 {
		p.metricStateMu.Lock()
		p.budget.release(p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries)
		p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries = 0, 0, 0
		p.metricPendingAdmissions = nil
		p.metricPendingAttempts = 0
		p.metricPendingSequence = 0
		p.metricStateMu.Unlock()
		return false
	}
	if !p.exporter.routesMetrics() {
		return false
	}

	allow, isProbe := p.allowCloudExport("metrics")
	if !allow {
		p.metricStateMu.Lock()
		p.metricLastFlush = p.now()
		p.metricDiagnostics.dropped.Add(int64(p.metricPendingRecords))
		p.budget.release(p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries)
		p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries = 0, 0, 0
		p.metricPendingAdmissions = nil
		p.metricPendingAttempts = 0
		p.metricPending = nil
		p.metricPendingSequence = 0
		if p.metricStreams != nil {
			p.metricStreams.clearPendingMarker()
		}
		p.metricStateMu.Unlock()
		return false
	}
	probeCompleted := false
	if isProbe {
		defer func() {
			if !probeCompleted {
				p.releaseCloudExportProbe("metrics")
			}
		}()
	}

	metricCount := 0
	for _, rm := range batch {
		for _, sm := range rm.ScopeMetrics {
			metricCount += len(sm.Metrics)
		}
	}

	// Each cadence slot makes exactly one pipeline exporter invocation. The
	// immutable snapshot remains pending for a later slot on transient failure.
	p.metricStateMu.Lock()
	if p.metricPendingAttempts >= metricMaxAttempts {
		p.disposeMetricPending(terminalAttemptLimit)
		p.metricStateMu.Unlock()
		return false
	}
	remaining := metricMaxAge
	if len(p.metricPendingAdmissions) != 0 {
		remaining = p.metricPendingAdmissions[0].at.Add(metricMaxAge).Sub(p.now())
	}
	p.metricPendingAttempts++
	retry := p.metricPendingAttempts > 1
	p.metricStateMu.Unlock()
	if remaining <= 0 {
		p.metricStateMu.Lock()
		p.metricPendingAttempts--
		p.disposeMetricPending(terminalAgeLimit)
		p.metricStateMu.Unlock()
		return false
	}
	attemptCtx, cancel := context.WithTimeout(ctx, remaining)
	p.metricDiagnostics.attempts.Add(1)
	if retry {
		p.metricDiagnostics.retries.Add(1)
	}
	err := p.exporter.ExportProtoMetrics(attemptCtx, batch)
	cancel()
	p.metricStateMu.Lock()
	p.metricLastFlush = p.now()
	p.metricStateMu.Unlock()
	if err != nil {
		p.metricDiagnostics.failed.Add(1)
		p.markDeliveryDegraded()
		// Do not create another error-counter point when that diagnostic stream
		// itself failed. The local log remains the failure signal.
		if !metricBatchContains(batch, pipelineMetricScope, "scion.telemetry.export.errors") {
			p.recordExportError(ctx, "metrics", err)
		}
		probeCompleted = true
		if !p.recordCloudExportOutcome("metrics", err, isProbe) {
			log.Error("Failed to export %d metric streams to cloud: %v", metricCount, err)
		}
		if !isRetryable(err) {
			p.metricStateMu.Lock()
			reason, rejected := terminalExportReason(err)
			if rejected > int64(p.metricPendingRecords) {
				rejected = int64(p.metricPendingRecords)
			}
			p.disposeMetricPending(reason)
			p.metricDiagnostics.backendRejected.Add(rejected)
			p.metricStateMu.Unlock()
		} else {
			p.metricStateMu.Lock()
			if p.metricPendingAttempts >= metricMaxAttempts {
				p.disposeMetricPending(terminalAttemptLimit)
			} else if len(p.metricPendingAdmissions) != 0 && !p.now().Before(p.metricPendingAdmissions[0].at.Add(metricMaxAge)) {
				p.disposeMetricPending(terminalAgeLimit)
			}
			p.metricStateMu.Unlock()
		}
		return false
	}
	probeCompleted = true
	p.recordCloudExportOutcome("metrics", nil, isProbe)
	p.metricStateMu.Lock()
	p.metricDiagnostics.success(p.metricPendingRecords)
	p.metricPending = nil
	p.metricPendingSequence = 0
	p.metricPendingAdmissions = nil
	p.metricPendingAttempts = 0
	p.budget.release(p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries)
	p.metricPendingBytes, p.metricPendingRecords, p.metricPendingEntries = 0, 0, 0
	p.metricStreams.clearPendingMarker()
	p.metricStateMu.Unlock()
	log.Info("Telemetry metric batch confirmed sequence=%d digest=%s resource_metrics=%d points=%d", sequence, metricBatchDigest(batch), len(batch), countMetricPoints(batch))
	log.Debug("Exported %d metric streams to cloud", metricCount)
	return true
}

func metricBatchContains(rms []*metricpb.ResourceMetrics, scopeName, name string) bool {
	for _, rm := range rms {
		for _, sm := range rm.GetScopeMetrics() {
			if sm.GetScope().GetName() != scopeName {
				continue
			}
			for _, metric := range sm.GetMetrics() {
				if metric.GetName() == name {
					return true
				}
			}
		}
	}
	return false
}

func metricBatchDigest(batch []*metricpb.ResourceMetrics) string {
	encoded, err := (proto.MarshalOptions{Deterministic: true}).Marshal(&colmetricpb.ExportMetricsServiceRequest{ResourceMetrics: batch})
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:])
}

func countMetricPoints(rms []*metricpb.ResourceMetrics) int {
	count := 0
	for _, rm := range rms {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				count += len(m.GetSum().GetDataPoints()) + len(m.GetGauge().GetDataPoints()) + len(m.GetHistogram().GetDataPoints()) + len(m.GetSummary().GetDataPoints()) + len(m.GetExponentialHistogram().GetDataPoints())
			}
		}
	}
	return count
}

func encodedSize[T proto.Message](messages []T) int {
	size := 0
	for _, message := range messages {
		size += proto.Size(message)
	}
	return size
}

// handleLogs processes incoming logs from the receiver.
func (p *Pipeline) handleLogs(ctx context.Context, resourceLogs []*logspb.ResourceLogs) error {
	bytes, logCount := encodedSize(resourceLogs), int(countLogs(resourceLogs))
	if bytes > maxDecodedBytes {
		return status.Error(codes.ResourceExhausted, "log request exceeds message limit")
	}
	if logCount == 0 {
		return nil
	}
	// The usage deriver sees every request the policy admits, before its
	// event filter can drop a record (design §3.3, AC-1.4): it must not
	// depend on Filter.Include, and derivation happens independently of
	// whether the raw logs go on to export successfully. It runs after
	// validateLogs so a request the policy would reject outright is never
	// derived from — policy.processLogs re-validates below, which is
	// deterministic and cheap on typical log batch sizes.
	if err := validateLogs(resourceLogs); err == nil {
		p.usageDeriver.Load().ProcessResourceLogs(ctx, resourceLogs)
	}
	if err := p.budget.reserve(bytes, logCount); err != nil {
		p.logDiagnostics.rejected.Add(int64(logCount))
		return err
	}
	committed := false
	defer func() {
		if !committed {
			p.budget.release(bytes, logCount, 1)
		}
	}()
	decision := p.policy.processLogs(resourceLogs)
	if decision.Reason != "" {
		p.logDiagnostics.rejected.Add(decision.Rejected)
		p.policyRejectedRequests.Add(1)
		p.policyRejectedLogs.Add(decision.Rejected)
		log.Error("Rejected %d log records at telemetry receiver: %s", decision.Rejected, decision.Reason)
		return status.Error(codes.InvalidArgument, decision.Reason)
	}
	processed := decision.Data
	p.logDiagnostics.filtered.Add(decision.Filtered)
	if p.nativeMeteringOnly.Load() {
		before := countLogs(processed)
		processed = filterSciontoolLogs(processed)
		if dropped := before - countLogs(processed); dropped > 0 {
			p.logDiagnostics.filtered.Add(dropped)
		}
	}
	if len(processed) == 0 {
		return nil
	}
	if p.config.CloudEnabled && p.exporter == nil {
		return status.Error(codes.Unavailable, "cloud exporter unavailable")
	}

	// Count total log records for logging
	processedBytes, processedCount := encodedSize(processed), int(countLogs(processed))
	if err := p.budget.resize(bytes, logCount, processedBytes, processedCount); err != nil {
		p.logDiagnostics.rejected.Add(int64(logCount))
		return err
	}
	bytes, logCount = processedBytes, processedCount

	// Forward to cloud exporter if available.
	// When the pipeline's async export workers are active, enqueue onto the
	// bounded log queue and transfer admission-budget ownership so loopback
	// intake returns promptly without waiting on remote RPCs or logSlot.
	if p.exporter != nil {
		handled, queued, err := p.tryEnqueueLogExport(logExportItem{
			logs:  processed,
			bytes: bytes,
			count: logCount,
		})
		if err != nil {
			return err
		}
		if handled {
			committed = queued
			return nil
		}
		p.logDiagnostics.accepted.Add(int64(logCount))
		return p.exportLogsBatch(ctx, processed, logCount, false)
	}

	p.logDiagnostics.accepted.Add(int64(logCount))
	p.logDiagnostics.dropped.Add(int64(logCount))
	p.logsDropWarned.Do(func() {
		log.Error("Received %d log records but cloud exporter is not configured — logs will be dropped. Set SCION_GCP_PROJECT_ID or configure telemetry.cloud", logCount)
	})

	return nil
}

// exportLogsBatch forwards one policy-processed log batch with bounded
// pipeline retries (see exportSpansBatch for double-retry layering rationale).
func (p *Pipeline) exportLogsBatch(ctx context.Context, processed []*logspb.ResourceLogs, logCount int, alreadyQueued bool) error {
	allow, isProbe := p.allowCloudExport("logs")
	if !allow {
		p.logDiagnostics.dropped.Add(int64(logCount))
		return nil
	}
	if !alreadyQueued {
		p.logDiagnostics.queued.Add(int64(logCount))
	}
	err := retryExport(ctx, p.retryConfig, "logs", p.logDiagnostics.countedAttempt(func() error {
		return p.exporter.ExportProtoLogs(ctx, processed)
	}))
	if err != nil {
		p.logDiagnostics.failed.Add(1)
		reason, rejected := terminalExportReason(err)
		p.logDiagnostics.terminal(logCount, reason, rejected)
		p.recordExportError(ctx, "logs", err)
		if !p.recordCloudExportOutcome("logs", err, isProbe) && !p.isAuthStandingDown("logs") {
			log.Error("Failed to export logs to cloud: %v", err)
		}
		return err
	}
	p.recordCloudExportOutcome("logs", nil, isProbe)
	p.logDiagnostics.success(logCount)
	log.Debug("Exported %d log records to cloud", logCount)
	return nil
}

// asyncQueueEntryCap is the per-signal async export queue entry cap,
// including the batch in flight.
func (p *Pipeline) asyncQueueEntryCap() int {
	if p.asyncExportQueueCap > 0 {
		return p.asyncExportQueueCap
	}
	return asyncExportQueueEntries
}

// asyncExportDrainBudget is min(asyncExportStopBudget, half of the time left
// before ctx's deadline), so the span/log drain inside Stop leaves time for
// the analytics drain, final health and exporter shutdown that follow it.
func asyncExportDrainBudget(ctx context.Context, now time.Time) time.Duration {
	budget := asyncExportStopBudget
	if deadline, ok := ctx.Deadline(); ok {
		if half := deadline.Sub(now) / 2; half < budget {
			budget = half
		}
	}
	if budget < 0 {
		budget = 0
	}
	return budget
}

func (p *Pipeline) startAsyncExporters() {
	p.asyncExportMu.Lock()
	defer p.asyncExportMu.Unlock()
	if p.spanExportCh != nil || p.logExportCh != nil || p.asyncExportDone != nil {
		return
	}
	queueCap := p.asyncQueueEntryCap()
	spanCh := make(chan spanExportItem, queueCap)
	logCh := make(chan logExportItem, queueCap)
	exportCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(2)
	go p.spanExportLoop(spanCh, exportCtx, &workers)
	go p.logExportLoop(logCh, exportCtx, &workers)
	go func() {
		workers.Wait()
		close(done)
	}()
	p.asyncExportClosed = false
	p.spanExportCh = spanCh
	p.logExportCh = logCh
	p.spanQueueUsage, p.logQueueUsage = asyncQueueUsage{}, asyncQueueUsage{}
	p.asyncExportCnl = cancel
	p.asyncExportDone = done
}

// drainAsyncExports closes the span/log queues and waits until the workers
// have exported every admitted batch. When ctx ends first, it cancels the
// export context and gives the workers asyncExportCancelGrace to unwind
// (remaining queued batches are recorded as canceled). It returns false when
// a worker is still blocked in an export call that ignores its context; the
// worker state is kept so a later call can wait for the same worker again.
func (p *Pipeline) drainAsyncExports(ctx context.Context) bool {
	p.asyncExportMu.Lock()
	p.asyncExportClosed = true
	if p.spanExportCh != nil {
		close(p.spanExportCh)
		p.spanExportCh = nil
	}
	if p.logExportCh != nil {
		close(p.logExportCh)
		p.logExportCh = nil
	}
	done, cancel := p.asyncExportDone, p.asyncExportCnl
	p.asyncExportMu.Unlock()
	if done == nil {
		return true
	}

	select {
	case <-done:
	case <-ctx.Done():
		cancel()
		grace := time.NewTimer(asyncExportCancelGrace)
		defer grace.Stop()
		select {
		case <-done:
		case <-grace.C:
			return false
		}
	}
	cancel()
	p.asyncExportMu.Lock()
	if p.asyncExportDone == done {
		p.asyncExportDone = nil
		p.asyncExportCnl = nil
	}
	p.asyncExportMu.Unlock()
	return true
}

// asyncQueueAdmission checks one batch against a signal queue's share of
// admissionBudget. A batch larger than the whole share can never fit, so it
// is rejected without RetryInfo. Caller holds asyncExportMu.
func (p *Pipeline) asyncQueueAdmission(signal string, usage asyncQueueUsage, bytes, records int) error {
	if bytes > asyncExportQueueBytes || records > asyncExportQueueRecords {
		return status.Errorf(codes.ResourceExhausted, "telemetry %s batch exceeds export queue budget", signal)
	}
	if usage.entries+1 > p.asyncQueueEntryCap() || usage.bytes+bytes > asyncExportQueueBytes || usage.records+records > asyncExportQueueRecords {
		return transientOverload("telemetry " + signal + " export queue full")
	}
	return nil
}

func (p *Pipeline) tryEnqueueSpanExport(item spanExportItem) (handled, committed bool, err error) {
	p.asyncExportMu.Lock()
	defer p.asyncExportMu.Unlock()
	if p.asyncExportClosed {
		return true, false, status.Error(codes.Unavailable, "telemetry receiver is stopping")
	}
	ch := p.spanExportCh
	if ch == nil {
		return false, false, nil
	}
	if p.isAuthStandingDown("spans") {
		p.spanDiagnostics.accepted.Add(int64(item.count))
		p.spanDiagnostics.dropped.Add(int64(item.count))
		return true, false, nil
	}
	if err := p.asyncQueueAdmission("span", p.spanQueueUsage, item.bytes, item.count); err != nil {
		p.spanDiagnostics.rejected.Add(int64(item.count))
		return true, false, err
	}
	item.enqueuedAt = p.now()
	select {
	case ch <- item:
	default:
		p.spanDiagnostics.rejected.Add(int64(item.count))
		return true, false, transientOverload("telemetry span export queue full")
	}
	p.spanQueueUsage.add(item.bytes, item.count)
	p.spanDiagnostics.accepted.Add(int64(item.count))
	p.spanDiagnostics.queued.Add(int64(item.count))
	return true, true, nil
}

func (p *Pipeline) tryEnqueueLogExport(item logExportItem) (handled, committed bool, err error) {
	p.asyncExportMu.Lock()
	defer p.asyncExportMu.Unlock()
	if p.asyncExportClosed {
		return true, false, status.Error(codes.Unavailable, "telemetry receiver is stopping")
	}
	ch := p.logExportCh
	if ch == nil {
		return false, false, nil
	}
	if p.isAuthStandingDown("logs") {
		p.logDiagnostics.accepted.Add(int64(item.count))
		p.logDiagnostics.dropped.Add(int64(item.count))
		return true, false, nil
	}
	if err := p.asyncQueueAdmission("log", p.logQueueUsage, item.bytes, item.count); err != nil {
		p.logDiagnostics.rejected.Add(int64(item.count))
		return true, false, err
	}
	item.enqueuedAt = p.now()
	select {
	case ch <- item:
	default:
		p.logDiagnostics.rejected.Add(int64(item.count))
		return true, false, transientOverload("telemetry log export queue full")
	}
	p.logQueueUsage.add(item.bytes, item.count)
	p.logDiagnostics.accepted.Add(int64(item.count))
	p.logDiagnostics.queued.Add(int64(item.count))
	return true, true, nil
}

func (u *asyncQueueUsage) add(bytes, records int) {
	u.bytes += bytes
	u.records += records
	u.entries++
}

// finishAsyncExport returns one exported or discarded batch's share to its
// queue and to admissionBudget.
func (p *Pipeline) finishAsyncExport(usage *asyncQueueUsage, bytes, records int) {
	p.asyncExportMu.Lock()
	usage.bytes -= bytes
	usage.records -= records
	usage.entries--
	p.asyncExportMu.Unlock()
	p.budget.release(bytes, records, 1)
}

// asyncExportDiscard reports whether a dequeued batch must be dropped instead
// of exported: Stop canceled the workers, or it waited past asyncExportMaxAge.
func (p *Pipeline) asyncExportDiscard(exportCtx context.Context, enqueuedAt time.Time) (terminalReason, bool) {
	if exportCtx.Err() != nil {
		return terminalCanceled, true
	}
	if p.now().Sub(enqueuedAt) > asyncExportMaxAge {
		return terminalAgeLimit, true
	}
	return 0, false
}

func (p *Pipeline) spanExportLoop(ch <-chan spanExportItem, exportCtx context.Context, workers *sync.WaitGroup) {
	defer workers.Done()
	for item := range ch {
		if reason, discard := p.asyncExportDiscard(exportCtx, item.enqueuedAt); discard {
			p.spanDiagnostics.terminal(item.count, reason, 0)
		} else {
			batchCtx, cancel := context.WithTimeout(exportCtx, asyncExportTimeout)
			_ = p.exportSpansBatch(batchCtx, item.spans, item.count, true)
			cancel()
		}
		p.finishAsyncExport(&p.spanQueueUsage, item.bytes, item.count)
	}
}

func (p *Pipeline) logExportLoop(ch <-chan logExportItem, exportCtx context.Context, workers *sync.WaitGroup) {
	defer workers.Done()
	for item := range ch {
		if reason, discard := p.asyncExportDiscard(exportCtx, item.enqueuedAt); discard {
			p.logDiagnostics.terminal(item.count, reason, 0)
		} else {
			batchCtx, cancel := context.WithTimeout(exportCtx, asyncExportTimeout)
			_ = p.exportLogsBatch(batchCtx, item.logs, item.count, true)
			cancel()
		}
		p.finishAsyncExport(&p.logQueueUsage, item.bytes, item.count)
	}
}

// initSelfMetrics creates a minimal MeterProvider for self-monitoring metrics
// (pipeline health gauge and export error counter) and starts the health ticker.
func (p *Pipeline) initSelfMetrics(ctx context.Context) {
	providers, err := NewProviders(ctx, p.Config(), true)
	if err != nil || providers == nil || providers.MeterProvider == nil {
		log.Debug("Could not create MeterProvider for pipeline self-metrics: %v", err)
		p.meter = noop.Meter{}
	} else {
		// Shut down TracerProvider and LoggerProvider immediately — we only
		// need the MeterProvider for self-monitoring metrics.
		if providers.TracerProvider != nil {
			_ = providers.TracerProvider.Shutdown(ctx)
		}
		if providers.LoggerProvider != nil {
			_ = providers.LoggerProvider.Shutdown(ctx)
		}
		p.meter = providers.MeterProvider.Meter("github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry")
	}

	p.exportErrors, err = p.meter.Int64Counter("scion.telemetry.export.errors",
		otelmetric.WithDescription("Count of telemetry export failures by signal type"),
		otelmetric.WithUnit("{error}"),
	)
	if err != nil {
		log.Debug("Failed to create export error counter: %v", err)
	}

	p.startHealthGauge(ctx, providers)
}

// startHealthGauge registers the scion.telemetry.pipeline.status gauge and
// starts a background ticker that reports value 1 every 60 seconds.
func (p *Pipeline) startHealthGauge(ctx context.Context, providers *Providers) {
	gauge, err := p.meter.Int64Gauge("scion.telemetry.pipeline.status",
		otelmetric.WithDescription("Pipeline health status (1=running)"),
		otelmetric.WithUnit("{status}"),
	)
	if err != nil {
		log.Debug("Failed to create pipeline health gauge: %v", err)
		if providers != nil && providers.MeterProvider != nil {
			_ = providers.MeterProvider.Shutdown(ctx)
		}
		return
	}

	attrs := otelmetric.WithAttributes(
		attribute.String("scion.telemetry.provider", p.config.CloudProvider),
		attribute.String("scion.telemetry.project_id", p.config.ProjectID),
	)

	healthCtx, cancel := context.WithCancel(ctx)
	p.healthCancel = cancel

	gauge.Record(healthCtx, 1, attrs)

	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-healthCtx.Done():
				if providers != nil && providers.MeterProvider != nil {
					shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = providers.MeterProvider.Shutdown(shutdownCtx)
					shutdownCancel()
				}
				return
			case <-ticker.C:
				gauge.Record(healthCtx, 1, attrs)
			}
		}
	}()
}

// recordExportError increments the export error counter if registered.
func (p *Pipeline) recordExportError(ctx context.Context, signal string, err error) {
	p.markDeliveryDegraded()
	if p.exportErrors == nil {
		return
	}
	p.exportErrors.Add(ctx, 1,
		otelmetric.WithAttributes(
			attribute.String("signal", signal),
			attribute.String("error_type", classifyError(err)),
		),
	)
}

// classifyError buckets an export error into a category for metric attributes.
func classifyError(err error) string {
	if err == nil {
		return "none"
	}

	var partial *partialSuccessError
	if errors.As(err, &partial) && partial.causeClass != "" {
		switch partial.causeClass {
		case "auth", "quota", "timeout":
			return partial.causeClass
		}
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "timeout"
	}

	var gapiErr *googleapi.Error
	if errors.As(err, &gapiErr) {
		switch gapiErr.Code {
		case 401, 403:
			return "auth"
		case 429:
			return "quota"
		}
	}

	// Structured gRPC status check — GCP-native SDKs (Cloud Trace,
	// Monitoring, Logging) return gRPC status errors, not googleapi.Error.
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.Unauthenticated, codes.PermissionDenied:
			return "auth"
		case codes.ResourceExhausted:
			return "quota"
		case codes.DeadlineExceeded:
			return "timeout"
		}
	}

	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "unauthorized") || strings.Contains(msg, "unauthenticated") || strings.Contains(msg, "permission denied"):
		return "auth"
	case strings.Contains(msg, "quota") || strings.Contains(msg, "rate limit") || strings.Contains(msg, "resource exhausted"):
		return "quota"
	case strings.Contains(msg, "deadline exceeded") || strings.Contains(msg, "timeout"):
		return "timeout"
	}

	return "other"
}
