/*
Copyright 2025 The Scion Authors.
*/

package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/dialects"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/handlers"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/telemetry"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"go.opentelemetry.io/otel"
	otellog "go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

var (
	hookDialect string
	hookData    string
)

// hookCmd represents the hook command
var hookCmd = &cobra.Command{
	Use:   "hook [event]",
	Short: "Process harness hook events",
	Long: `The hook command processes events from agent harnesses (Claude Code, Gemini CLI, Codex).

It normalizes events from different harness formats (dialects) and updates agent
status, logs events, and performs other hook-related actions.

Events are received via stdin as JSON data. The --dialect flag specifies which
harness format to use for parsing.

Examples:
  # Process a Claude Code event from stdin
  echo '{"hook_event_name": "PreToolUse", "tool_name": "Bash"}' | sciontool hook --dialect=claude

  # Process a Gemini CLI event
  echo '{"hook_event_name": "BeforeTool", "tool_name": "shell"}' | sciontool hook --dialect=gemini

  # Use the ask_user subcommand
  sciontool hook ask_user "What should I do next?"

  # Use the task_completed subcommand
  sciontool hook task_completed "Implemented feature X"`,
	Args: cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		defer recoverHookPanic()
		if len(args) > 0 {
			// Handle subcommands: ask_user, task_completed
			switch args[0] {
			case "ask_user":
				message := "Input requested"
				if hookData != "" {
					message = hookData
				}
				runAskUser(message)
				return
			case "task_completed":
				message := "Task completed"
				if hookData != "" {
					message = hookData
				}
				runTaskCompleted(message)
				return
			default:
				// Treat as event name (for legacy compatibility)
				runHookWithEvent(args[0])
				return
			}
		}

		// Default: process JSON from stdin
		if err := runHookFromStdin(); err != nil {
			log.Error("Hook processing failed: %v", err)
			os.Exit(1)
		}
	},
}

func init() {
	rootCmd.AddCommand(hookCmd)

	hookCmd.Flags().StringVar(&hookDialect, "dialect", "claude",
		"Harness dialect for event parsing (claude, gemini, codex)")
	hookCmd.Flags().StringVar(&hookData, "data", "",
		"Additional data for subcommands")

	// Add subcommands for direct invocation
	hookCmd.AddCommand(askUserCmd)
	hookCmd.AddCommand(taskCompletedCmd)
}

// askUserCmd represents the ask_user subcommand
var askUserCmd = &cobra.Command{
	Use:   "ask_user [message]",
	Short: "Signal that the agent is waiting for user input",
	Args:  cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		defer recoverHookPanic()
		message := "Input requested"
		if len(args) > 0 {
			message = args[0]
		}
		runAskUser(message)
	},
}

// taskCompletedCmd represents the task_completed subcommand
var taskCompletedCmd = &cobra.Command{
	Use:   "task_completed [message]",
	Short: "Signal that the agent has completed its task",
	Args:  cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		defer recoverHookPanic()
		message := "Task completed"
		if len(args) > 0 {
			message = args[0]
		}
		runTaskCompleted(message)
	},
}

// hookExit exits the process. Tests replace it.
var hookExit = os.Exit

// recoverHookPanic, deferred at the top of a hook command's Run, turns a
// panic into a logged error and exit code 1. An unrecovered panic exits
// with code 2, which some harnesses read as a hook result with its own
// meaning (Copilot, for example, then adds the hook's stdout to the model
// context). A runtime fatal error cannot be recovered and still exits 2.
func recoverHookPanic() {
	r := recover()
	if r == nil {
		return
	}
	log.Error("Hook panicked: panic_type=%T", r)
	hookExit(1)
}

// runHookFromStdin processes hook events from stdin.
func runHookFromStdin() error {
	// Check if stdin has data
	stat, _ := os.Stdin.Stat()
	if (stat.Mode() & os.ModeCharDevice) != 0 {
		// Stdin is a terminal, no data to process
		return nil
	}

	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fmt.Errorf("reading stdin: %w", err)
	}

	if len(data) == 0 {
		return nil
	}

	return processHookData(data)
}

// runHookWithEvent processes an event named on the command line
// (`sciontool hook <event> --dialect=...`). Harnesses that register their
// hooks this way (Copilot) still pipe the event's JSON payload on stdin, so
// the payload is read when there is one and merged under the explicit event
// name. Without a payload the event is synthetic, as before.
func runHookWithEvent(eventName string) {
	jsonData := positionalEventData(eventName, readOptionalStdin(os.Stdin, positionalStdinWait))
	if err := processHookData(jsonData); err != nil {
		log.Error("Hook processing failed: %v", err)
		os.Exit(1)
	}
}

// positionalStdinWait bounds how long the positional event path waits for a
// stdin payload. A harness writes its payload at once and closes stdin; the
// wait only matters when stdin is a pipe that nobody writes to or closes,
// and then the event is processed without a payload instead of blocking the
// hook. A variable only so tests can shorten it.
var positionalStdinWait = 500 * time.Millisecond

// readOptionalStdin returns the first JSON value on in, or nil when there is
// none: in is a terminal (or another character device such as /dev/null),
// it is empty, it does not hold valid JSON, or no complete value arrives
// within wait. It returns as soon as one complete value has been read, so a
// harness that writes its payload and keeps stdin open does not lose it.
// It never blocks for longer than wait. On a timeout the reading goroutine
// is abandoned; the hook process exits shortly after.
func readOptionalStdin(in *os.File, wait time.Duration) []byte {
	if in == nil {
		return nil
	}
	stat, err := in.Stat()
	if err != nil || stat.Mode()&os.ModeCharDevice != 0 {
		return nil
	}
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		// Decode one value rather than read to EOF: the decoder returns
		// once the value is complete, whether or not stdin is closed.
		var raw json.RawMessage
		err := json.NewDecoder(io.LimitReader(in, maxPositionalStdinBytes+1)).Decode(&raw)
		done <- result{raw, err}
	}()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case r := <-done:
		if errors.Is(r.err, io.EOF) {
			return nil // empty (or whitespace-only) stdin: no payload
		}
		if r.err != nil {
			log.Error("Hook: stdin payload is not valid JSON (or exceeds %d bytes), ignoring it: %v", maxPositionalStdinBytes, r.err)
			return nil
		}
		return r.data
	case <-timer.C:
		log.Warn("Hook: no complete stdin payload within %s, processing the event without it", wait)
		return nil
	}
}

// maxPositionalStdinBytes bounds the stdin payload read on the positional
// event path, so a runaway writer cannot exhaust the hook's memory.
const maxPositionalStdinBytes = 8 << 20

// positionalEventData builds the event JSON for the positional event path:
// the stdin payload, when it is a JSON object, with hook_event_name set to
// eventName (the explicit event wins over any name in the payload). An
// empty, malformed or non-object payload is ignored (logged), so the event
// is still processed, as a synthetic event.
func positionalEventData(eventName string, payload []byte) []byte {
	data := map[string]interface{}{}
	if len(bytes.TrimSpace(payload)) > 0 {
		if err := json.Unmarshal(payload, &data); err != nil || data == nil {
			log.Error("Hook: stdin payload for %s is not a JSON object, ignoring it: %v", eventName, err)
			data = map[string]interface{}{}
		}
	}
	data["hook_event_name"] = eventName
	jsonData, _ := json.Marshal(data)
	return jsonData
}

// hookHubBudget bounds the total time one hook process spends on Hub
// calls: the status update, the limits count report, and the session-end
// metrics report all share it. Each call is also capped on its own, but the
// caps used to add up (10-15s with a black-holed Hub) past harness hook
// timeouts (antigravity 10s; opencode and grok-build 5s). Together with
// telemetry's own bound (about 0.75s) this keeps a hook under 5s.
// The calls run in order, so a slow earlier call (the status update) can use
// up the budget and the later ones (limits counts, session-end metrics) are
// then dropped. That is acceptable: those are informational, and
// limits_exceeded and the final stop status are reported by sciontool init.
const hookHubBudget = 3 * time.Second

// shutdownSessionReportTimeout bounds the Hub call with which sciontool init
// reports a session still open at shutdown (reportOpenSessionAtShutdown,
// session_backstop.go): the session-end metrics report that a hook process
// never made because session-end did not fire. It is the init-side
// counterpart of hookHubBudget. Together with the session state lock wait
// (2s) it keeps that backstop well inside the runtime's default 10s stop
// grace period. A variable only so tests can shorten it.
var shutdownSessionReportTimeout = 3 * time.Second

// isHookSuppressed reports whether the current process is an auxiliary container
// exec (such as `claude mcp login` or `claude mcp get`) whose harness hooks must
// not mutate main-agent lifecycle state, accounting, or telemetry.
func isHookSuppressed() bool {
	v := strings.TrimSpace(os.Getenv(envpolicy.HookSuppressEnvVar))
	if v == "1" || strings.EqualFold(v, "true") {
		return true
	}
	return strings.TrimSpace(os.Getenv(envpolicy.MCPAuthNonceEnvVar)) != ""
}

// processHookData parses and handles hook event data.
func processHookData(data []byte) error {
	if isHookSuppressed() {
		return nil
	}

	var rawData map[string]interface{}
	if err := json.Unmarshal(data, &rawData); err != nil {
		return fmt.Errorf("parsing JSON: %w", err)
	}

	// One Hub client and one deadline for every Hub call this process makes.
	hubBudget, cancelHubBudget := context.WithTimeout(context.Background(), hookHubBudget)
	defer cancelHubBudget()
	hubClient := hub.NewClient()

	// Create processor with handlers
	processor := hooks.NewHarnessProcessor()

	// Register built-in dialects first, then let a harness-bundled dialect.yaml
	// override the requested dialect by name if one is present.
	dialects.RegisterBuiltins(processor)
	var mappingDialect *dialects.MappingDialect
	if md, err := dialects.DiscoverMappingDialect(hookDialect); err == nil {
		processor.RegisterDialect(md)
		mappingDialect = md
	}

	// Register handlers
	statusHandler := handlers.NewStatusHandler()
	loggingHandler := handlers.NewLoggingHandler()
	promptHandler := handlers.NewPromptHandler()
	hubHandler := handlers.NewHubHandlerForClient(hubClient).WithBudget(hubBudget)
	limitsHandler := handlers.NewLimitsHandler(hubHandler)

	processor.AddHandler(statusHandler.Handle)
	// The ready marker is written right after the local status write, so
	// a reader that sees the marker (sciontool init's readiness watcher)
	// knows this event's activity is already in agent-info.json. It still
	// comes before the Hub post, so it is not delayed by the Hub budget,
	// and Dispatch runs every handler, so a failed status write does not
	// stop it. Local file write only; never fails or delays the hook.
	processor.AddHandler(func(ev *hooks.Event) error {
		markHarnessReadyFn(ev)
		recordPromptEventFn(ev)
		return nil
	})
	// Turn-start marker and pending model/tool error, read by sciontool
	// init's harness_error watchdogs. Local file writes only.
	turnMarks := &handlers.TurnMarkHandler{TurnEventsPath: turnEventsFilePath, PendingErrorPath: pendingHarnessErrorFilePath}
	processor.AddHandler(turnMarks.Handle)
	processor.AddHandler(loggingHandler.Handle)
	processor.AddHandler(promptHandler.Handle)

	// Add Hub handler if configured
	if hubHandler != nil {
		processor.AddHandler(hubHandler.Handle)
	}

	// Add limits handler if any limits are configured
	if limitsHandler != nil {
		processor.AddHandler(limitsHandler.Handle)
	}

	event, err := processor.ParseRaw(rawData, hookDialect)
	if err != nil {
		return err
	}
	if err := processor.Dispatch(event); err != nil {
		return err
	}

	// Emit the response JSON that the harness expects on stdout BEFORE any
	// telemetry export. The response depends only on the dialect, and some
	// harnesses (antigravity: 10s) kill a hook that has not answered in time,
	// which fails the tool call. Telemetry must never delay the answer.
	if err := writeHookResponse(hookStdout, mappingDialect, rawData); err != nil {
		return err
	}

	// Wake the live Antigravity SQLite tailer in sciontool init immediately
	// after PostInvocation (model-end) without delaying the hook response.
	if strings.EqualFold(event.Name, hooks.EventModelEnd) &&
		os.Getenv("SCION_USAGE_SOURCE") == telemetrycontract.UsageSourceSQLiteNative {
		telemetry.NotifyAgySQLiteWake(hookHomeDir())
	}

	// Wake the Track 2 trajectory shipper in sciontool init on Claude
	// SessionEnd (immediate) and Stop (debounced ~15s) without blocking the
	// hook on state.lock or Hub network I/O.
	if event.Dialect == "claude" {
		switch {
		case strings.EqualFold(event.Name, hooks.EventSessionEnd):
			trajectory.NotifyWake(hookHomeDir(), trajectory.WakeSessionEnd)
		case strings.EqualFold(event.Name, hooks.EventAgentEnd):
			trajectory.NotifyWake(hookHomeDir(), trajectory.WakeModelEnd)
		}
	}

	runHookTelemetry(hubBudget, event, hubClient)
	return nil
}

// hookStdout is where hook responses are written. Tests replace it to
// observe when the response is written relative to telemetry export.
var hookStdout io.Writer = os.Stdout

// writeHookResponse writes the response declared by the dialect for this
// event, if any. Dialects that don't declare a responses section (e.g.
// claude) produce no output, preserving backward compatibility. os.Stdout is
// unbuffered, so the response reaches the harness as soon as this returns.
func writeHookResponse(w io.Writer, mappingDialect *dialects.MappingDialect, rawData map[string]interface{}) error {
	if mappingDialect == nil {
		return nil
	}
	rawEventName := mappingDialect.EventName(rawData)
	if rawEventName == "" {
		return nil
	}
	resp := mappingDialect.Response(rawEventName)
	if resp == nil {
		return nil
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		return fmt.Errorf("writing hook response: %w", err)
	}
	return nil
}

// hookOTelErrorHandler logs OTel SDK errors (failed exports) at debug level.
var hookOTelErrorHandler = otel.ErrorHandlerFunc(func(err error) {
	log.Debug("Hook telemetry export dropped: %v", err)
})

// runHookTelemetry exports the hook event as telemetry to the loopback
// receiver, if telemetry is enabled. It runs after the response is written
// and is best effort: exports are bounded by telemetry.HookExportTimeout and
// telemetry.HookShutdownTimeout, are not retried, and a failure is logged at
// debug level only. It never writes to stdout and never fails the hook.
// When the Hub client is configured it also persists session counts and, on
// session-end, reports the session summary to the Hub (bounded by
// sessionMetricsReportTimeout and by hubBudget, the hook's shared Hub
// deadline).
func runHookTelemetry(hubBudget context.Context, event *hooks.Event, hubClient *hub.Client) {
	cfg := telemetry.LoadConfig()
	if cfg == nil || !cfg.Enabled {
		return
	}

	// The OTel SDK reports failed exports to its global error handler, which
	// by default logs to stderr. In the hook a missing receiver is expected
	// (for example when the pipeline failed to start), so keep it at debug.
	// This is process-wide and deliberately not restored: otel pins the
	// default handler's delegate to the first handler ever set, so a restore
	// would not take effect anyway. The hook subcommands run in their own
	// short-lived process, so sciontool init is unaffected.
	otel.SetErrorHandler(hookOTelErrorHandler)

	redactor := telemetry.NewRedactor(cfg.Redaction)

	// Synchronous, bounded providers for the short-lived hook process.
	ctx := context.Background()
	providers, err := telemetry.NewHookProviders(ctx, cfg)
	if err != nil {
		log.Error("Failed to create telemetry providers: %v", err)
	}
	if providers != nil {
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), telemetry.HookShutdownTimeout)
			defer cancel()
			if err := providers.Shutdown(shutdownCtx); err != nil {
				log.Debug("Hook telemetry shutdown incomplete: %v", err)
			}
		}()
	}

	var tp trace.TracerProvider
	var lp otellog.LoggerProvider
	var mp metric.MeterProvider
	if providers != nil {
		tp = providers.TracerProvider
		lp = providers.LoggerProvider
		if providers.MeterProvider != nil {
			mp = providers.MeterProvider
		}
	}

	telemetryHandler := handlers.NewTelemetryHandler(tp, lp, redactor, mp)
	telemetryHandler.Analytics = hookUsageAnalytics(cfg)
	telemetryHandler.MuseTurnUsageStateRequired = true
	if home := hookHomeDir(); home != "" {
		telemetryHandler.MuseTurnUsageStatePath = filepath.Join(home, ".scion", "muse-turn-usage.json")
	}
	wireSessionMetrics(hubBudget, telemetryHandler, hubClient, hookHomeDir())
	if err := telemetryHandler.Handle(event); err != nil {
		log.Debug("Hook telemetry handler: %v", err)
	}
}

// runAskUser updates status to waiting for input.
func runAskUser(message string) {
	statusHandler := handlers.NewStatusHandler()
	loggingHandler := handlers.NewLoggingHandler()
	hubHandler := handlers.NewHubHandler()

	// Update activity to waiting_for_input (sticky, marked as ask-user)
	if err := statusHandler.UpdateActivityWithSource(state.ActivityWaitingForInput, "", handlers.ActivitySourceAskUser); err != nil {
		log.Error("Failed to update status: %v", err)
	}

	// Log the event
	logMessage := fmt.Sprintf("Agent requested input: %s", message)
	if err := loggingHandler.LogEvent(string(state.ActivityWaitingForInput), logMessage); err != nil {
		log.Error("Failed to log event: %v", err)
	}

	// Send status to Hub
	if hubHandler != nil {
		if err := hubHandler.ReportWaitingForInput(message); err != nil {
			log.Error("Failed to report to Hub: %v", err)
		}
	}

	fmt.Fprintf(os.Stderr, "[sciontool] Agent asked: %s\n", message)
}

// runTaskCompleted updates status to completed.
func runTaskCompleted(message string) {
	statusHandler := handlers.NewStatusHandler()
	loggingHandler := handlers.NewLoggingHandler()
	hubHandler := handlers.NewHubHandler()

	// Update activity to completed (sticky)
	if err := statusHandler.UpdateActivity(state.ActivityCompleted, ""); err != nil {
		log.Error("Failed to update status: %v", err)
	}

	// Log the event
	logMessage := fmt.Sprintf("Agent completed task: %s", message)
	if err := loggingHandler.LogEvent(string(state.ActivityCompleted), logMessage); err != nil {
		log.Error("Failed to log event: %v", err)
	}

	// Send status to Hub
	if hubHandler != nil {
		if err := hubHandler.ReportTaskCompleted(message); err != nil {
			log.Error("Failed to report to Hub: %v", err)
		}
	}

	fmt.Fprintf(os.Stderr, "[sciontool] Agent completed: %s\n", message)
}

// sessionMetricsReportTimeout bounds the session summary report a hook
// process sends to the Hub on session-end.
const sessionMetricsReportTimeout = 5 * time.Second

// wireSessionMetrics connects a hook process's telemetry handler to Hub
// session-metrics reporting. Each hook event runs in a new process, so the
// session's counts are kept in a state file under home between events (see
// handlers.FileSessionState), and the process that handles session-end
// reports the summary. The report's deadline is derived from parent (the
// hook's shared Hub budget). Nothing is wired when the Hub client is not
// configured or no home directory is known.
//
// When the usage source holds session reports (SCION_USAGE_SOURCE=native or
// sqlite_native), session-end does not send immediately: the report is held so
// that usage exported or tailed after session-end is added to it first, and
// sciontool init (or a later hook process) sends it
// (handlers.FileSessionState.HoldReports).
func wireSessionMetrics(parent context.Context, h *handlers.TelemetryHandler, client *hub.Client, home string) {
	if h == nil || client == nil || !client.IsConfigured() || home == "" {
		return
	}
	store := handlers.NewFileSessionState(home)
	store.HoldReports = telemetry.HoldsSessionReports()
	h.SessionState = store
	h.OnSessionEnd = func(summary telemetry.SessionSummary) {
		ctx, cancel := context.WithTimeout(parent, sessionMetricsReportTimeout)
		defer cancel()
		payload := hub.SummaryToMetricsPayload(summary)
		payload.UsageEventsEnabled = telemetry.IsHubOutboxActive(home)
		if err := client.ReportMetrics(ctx, payload); err != nil {
			log.Error("Failed to report session metrics to hub: %v", err)
			return
		}
		log.Info("Session metrics reported to hub for session %s", summary.SessionID)
	}
}

// hookHomeDir returns the agent's home directory for hook state files.
func hookHomeDir() string {
	if home := os.Getenv("HOME"); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return home
}

// hookUsageAnalytics returns the hook-path agent.usage producer, or nil when
// analytics is disabled: hook usage not selected (SCION_USAGE_SOURCE is not
// "hooks") or neither GCP exporter nor Hub usage ingest is active. It does no
// I/O until the first usage event is recorded, at which point it writes to
// every active sink's outbox (GCP and/or Hub, discovering Hub activation from
// disk).
func hookUsageAnalytics(cfg *telemetry.Config) *telemetry.UsageAnalytics {
	src := os.Getenv("SCION_USAGE_SOURCE")
	if (src != telemetrycontract.UsageSourceHooks && src != telemetrycontract.UsageSourceSQLiteNative) || !telemetry.AnalyticsEnabledForHooks(cfg) {
		return nil
	}
	// Opened lazily: only a model-end event pays for the open and flock.
	// The directory is under the agent home (the hook runs as the agent user,
	// HOME=<agent home>), the same home init resolves for the pipeline.
	gcpEnabled := cfg != nil && cfg.IsCloudConfigured() && cfg.IsGCP()
	return telemetry.NewLazyHookUsageAnalyticsForSource(hookHomeDir(), gcpEnabled, nil, src)
}
