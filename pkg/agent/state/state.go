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

// Package state defines the canonical agent state types used throughout the
// scion platform. All other packages should import these types rather than
// defining their own status/state constants.
package state

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// ShellHarnessName is the reserved name of the built-in shell execution
// container harness (ptone/scion#8812). Defined in pkg/agent/state so
// sciontool PID-1 paths can share it without importing pkg/config.
const ShellHarnessName = "shell"

// HarnessExitCodeFile is the container-local path where the tmux agent-window
// wrapper records the harness's real exit code, read by `sciontool init`.
// There is one agent per container, so a fixed path is safe. It is a shared
// contract: the runtime writes the file and `sciontool init` reads it to
// recover the authoritative harness exit code (the harness runs as a tmux
// grandchild whose exit code is otherwise invisible to the supervisor).
const HarnessExitCodeFile = "/tmp/scion-harness-exit-code"

// HarnessTailFile is the container-local path where the tmux agent-window
// wrapper saves the last lines of the harness pane once the harness exits,
// before it writes HarnessExitCodeFile. `sciontool init` appends the last
// non-empty lines to the crash reason ("Agent crashed with exit code N:
// <tail>"), so a reader that waits on the exit-code file also sees the
// tail. Like HarnessExitCodeFile it is a shared runtime/init contract.
const HarnessTailFile = "/tmp/scion-harness-tail"

// HarnessInitRunFile is the container-local path where `sciontool init`
// records the current init run, written at the start of each run before the
// tmux session is created. Line 1 is "nonce=HEX mode=hook" or
// "nonce=HEX mode=settle" (see FormatInitRun / ParseInitRun); hosts that
// predate the ready spec read only this line. An optional line 2 carries the
// resolved ready spec (see FormatInitRunSpec / ParseInitRunSpec). The agent
// runtime reads it to decide when the harness is ready for a pasted message.
const HarnessInitRunFile = "/tmp/scion-init-run"

// HarnessReadyFile is the container-local path where `sciontool hook` records
// that the harness has emitted its first qualifying hook event for the current
// init run. It holds one line, "nonce=HEX", copying the nonce from
// HarnessInitRunFile. A marker whose nonce differs belongs to an earlier run.
const HarnessReadyFile = "/tmp/scion-harness-ready"

// Harness readiness modes recorded in HarnessInitRunFile.
const (
	// ReadyModeHook means the harness reports readiness through its hooks:
	// the runtime waits for HarnessReadyFile to carry the current nonce.
	ReadyModeHook = "hook"
	// ReadyModeSettle means the harness has no usable early hook: the runtime
	// waits until the tmux session has existed for a fixed settle period.
	ReadyModeSettle = "settle"
)

// Harness readiness timing. These constants are the single readiness rule
// shared by the runtime message buffer (which waits before pasting a message)
// and `sciontool init` (which reports the agent as working, ending the
// initializing activity).
const (
	// ReadySettleSession is how long the tmux session must exist before a
	// settle-mode harness (or one with no init-run file) counts as ready.
	ReadySettleSession = 8 * time.Second
	// ReadyDeadline bounds the wait for a hook-mode ready marker. At the
	// deadline the runtime pastes a buffered message anyway and init reports
	// the agent as working, so no agent stays initializing forever.
	ReadyDeadline = 90 * time.Second
	// ReadySettleHook is how long the runtime waits after a fresh hook-mode
	// ready marker before pasting, so the harness's input has mounted.
	ReadySettleHook = 1500 * time.Millisecond
	// ReadySettleIdle is how long an idle-strategy harness (e.g. the built-in
	// execution container) settles before transitioning initializing -> idle.
	ReadySettleIdle = 1 * time.Second
)

// Ready strategies, the values of a harness-config ready block's strategy
// and of api.ReadySpec.Strategy.
const (
	// ReadyStrategyHook: the harness is ready once the ready marker for the
	// current run is written (by a session-start hook) plus the settle.
	ReadyStrategyHook = "hook"
	// ReadyStrategyDelay: the harness is ready once its tmux session has
	// existed for the settle period (transitions initializing -> working).
	ReadyStrategyDelay = "delay"
	// ReadyStrategyIdle: the harness is ready once its tmux session has
	// existed for the settle period, and transitions initializing -> idle
	// rather than working (used by the built-in execution container).
	ReadyStrategyIdle = "idle"
	// ReadyCapabilityPane is advertised in `sciontool deliver --capabilities`
	// `ready` to indicate support for optional ready.pane_pattern gating
	// (ANDed with ready.strategy; not itself a ready.strategy value).
	ReadyCapabilityPane = "pane"
)

// Limits on ready spec values, shared by harness-config validation and by
// the readers of the init-run file and SCION_HARNESS_READY.
const (
	MaxReadySettle           = 60 * time.Second
	MinReadyTimeout          = 10 * time.Second
	MaxReadyTimeout          = 10 * time.Minute
	MaxReadyPanePatternBytes = 512
	MaxReadyPaneDiagnostics  = 4
)

var readyDiagCodeRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

// HarnessReadyEnv names the environment variable that carries the resolved
// ready spec from the broker to `sciontool init`, in the JSON form written by
// FormatReadySpecEnv.
const HarnessReadyEnv = "SCION_HARNESS_READY"

// HarnessDeliveryEnv names the environment variable that carries the resolved
// delivery spec from the broker to `sciontool deliver`, in the JSON form
// written by FormatDeliverySpecEnv.
const HarnessDeliveryEnv = "SCION_HARNESS_DELIVERY"

// HarnessPromptEventsFile is written by `sciontool hook` on prompt-submit and
// model-start events and read by `tmuxdeliver.DeliverVerified` to confirm that
// a pasted prompt was accepted by the harness.
const HarnessPromptEventsFile = "/tmp/scion-prompt-events"

// HarnessDeliverLockFile serialises in-container deliveries across
// `sciontool deliver`, the Conduit deliver-message route, and interrupts.
const HarnessDeliverLockFile = "/tmp/scion-deliver.lock"

// HarnessReadyTimedOutFile records the init-run nonce once a hook-mode
// readiness wait has timed out under verify=none, so subsequent deliveries
// in the same run do not re-wait the full deadline (matching broker-side
// WaitRunTimedOut).
const HarnessReadyTimedOutFile = "/tmp/scion-ready-timedout"

// Delivery verification modes and limits, shared by harness-config validation
// and in-container delivery verification.
const (
	DeliveryVerifyNone = "none"
	DeliveryVerifyHook = "hook"

	DeliveryVerifyEventPromptSubmit = "prompt-submit"
	DeliveryVerifyEventModelStart   = "model-start"

	DefaultDeliveryVerifyTimeout = 10 * time.Second
	MinDeliveryVerifyTimeout     = 1 * time.Second
	MaxDeliveryVerifyTimeout     = 60 * time.Second
	DefaultDeliveryRetries       = 1
	MaxDeliveryRetries           = 3
)

// PromptEvents is the JSON schema of HarnessPromptEventsFile.
type PromptEvents struct {
	Nonce    string           `json:"nonce"`
	Seq      int64            `json:"seq"`
	AtMS     int64            `json:"at_ms"`
	Event    string           `json:"event,omitempty"`
	EventSeq map[string]int64 `json:"event_seq,omitempty"`
	// LastHook records the most recent normalized turn/model/tool hook event
	// (e.g. "model-start", "model-end", "tool-start", "tool-end", "agent-end")
	// so busy detection can treat an unmatched *-start hook as busy (design §3.3).
	LastHook string `json:"last_hook,omitempty"`
}

// HarnessDeliveryDisabledEnv names the broker-written environment variable
// derived from the resolved harness's DeliverySpec.Disabled. When set to "1"
// (or "true"), sciontool refuses to register the deliver-message control route
// regardless of SCION_HARNESS or start env (ptone/scion#8812 §3.4 S5).
const HarnessDeliveryDisabledEnv = "SCION_HARNESS_DELIVERY_DISABLED"

// StartCmdEnvVar is the environment variable that carries the container path to
// the agent-private start command script written by the runtime (for Kubernetes
// and FUSE-mounted container runtimes).
const StartCmdEnvVar = "SCION_START_CMD"

// StartCmdFileRelPath is the path relative to the agent's home directory where
// the runtime writes the start command script (mode 0600, owned by the agent
// user).
const StartCmdFileRelPath = ".scion/start-cmd"

// FUSEStartCmdExecSuffix is the exact trailing shell command emitted by
// pkg/runtime/common.go (buildCommonRunArgs) when FUSE mounts wrap the tmux
// start command, and matched by sciontool init's resolveShellStartCmdArgs to
// resolve SCION_START_CMD from PID 1's environment before workload isolation
// strips SCION_* variables. Defined once here so runtime and sciontool stay
// in lockstep.
const FUSEStartCmdExecSuffix = `exec sh "$SCION_START_CMD"`

// HarnessDeliveryDisabled reports whether the broker-written
// HarnessDeliveryDisabledEnv signal disables message delivery for this
// container.
func HarnessDeliveryDisabled(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	v := strings.TrimSpace(getenv(HarnessDeliveryDisabledEnv))
	return v == "1" || strings.EqualFold(v, "true")
}

// IsShellHarnessEnv reports whether SCION_HARNESS names the reserved "shell"
// harness. Combined with the broker-written DeliverySpec / ReadySpec signals
// via logical OR, it preserves defence-in-depth refusals when a newer image
// runs under an older broker that predates HarnessDeliveryDisabledEnv without
// allowing start env to weaken those refusals.
func IsShellHarnessEnv(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	return strings.TrimSpace(getenv("SCION_HARNESS")) == ShellHarnessName
}

// ReadySpecIsIdle reports whether the broker-written HarnessReadyEnv signal
// declares ReadyStrategyIdle (used by execution containers for attached-terminal
// liveness and pane-tail suppression, so start env SCION_HARNESS cannot toggle
// them).
func ReadySpecIsIdle(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	raw := strings.TrimSpace(getenv(HarnessReadyEnv))
	if raw == "" {
		return false
	}
	spec, err := ParseReadySpecEnv(raw)
	return err == nil && spec.Strategy == ReadyStrategyIdle
}

// IsShellExecContainerEnv reports whether the container environment describes
// a shell execution container. It keys on the broker-written
// SCION_HARNESS_READY signal (ReadySpecIsIdle) whenever present so start-env
// SCION_HARNESS cannot spoof or weaken shell-ness, falling back to
// IsShellHarnessEnv only when SCION_HARNESS_READY is absent (older brokers).
func IsShellExecContainerEnv(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	if strings.TrimSpace(getenv(HarnessReadyEnv)) != "" {
		return ReadySpecIsIdle(getenv)
	}
	return IsShellHarnessEnv(getenv)
}

// LivenessHarnessRootDepthEnv names the environment variable a harness
// config sets (in its env map) when the harness's TUI is not the direct
// child of the agent window's wrapper: it is how many process levels below
// the wrapper the liveness sampler treats as the harness itself (default 1).
// Codex sets 2: its npm launcher (node bin/codex.js) spawns the native TUI
// as a child. It travels in the existing env map, not a new config.yaml
// key, so the bundled config still validates on older binaries
// (ptone/scion#5196).
const LivenessHarnessRootDepthEnv = "SCION_LIVENESS_HARNESS_ROOT_DEPTH"

// LivenessHarnessRootDepthHintEnv is the harness-publishable hint equivalent
// of LivenessHarnessRootDepthEnv. When both are set, LivenessHarnessRootDepthEnv
// wins.
const LivenessHarnessRootDepthHintEnv = "HARNESS_HINT_LIVENESS_ROOT_DEPTH"

// WakeOnBackgroundExitEnv names the environment variable that enables or
// disables sciontool init's background-exit wake nudge when an agent is
// blocked and a tracked background process exits without follow-up turn
// activity (ptone/scion#10929). When set to a non-empty value, it overrides
// WakeOnBackgroundExitHintEnv ("1"/"true" enables; any other value disables).
const WakeOnBackgroundExitEnv = "SCION_WAKE_ON_BG_EXIT"

// WakeOnBackgroundExitHintEnv is the harness-publishable hint equivalent of
// WakeOnBackgroundExitEnv. Claude sets it to "true" because Claude Code can
// miss background-shell completion notifications while blocked.
const WakeOnBackgroundExitHintEnv = "HARNESS_HINT_WAKE_ON_BG_EXIT"

// WakeOnBackgroundExitEnabled reports whether background-exit wake nudging is
// enabled for the container. WakeOnBackgroundExitEnv takes precedence over
// WakeOnBackgroundExitHintEnv when non-empty.
func WakeOnBackgroundExitEnabled(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	if raw := strings.TrimSpace(getenv(WakeOnBackgroundExitEnv)); raw != "" {
		return raw == "1" || strings.EqualFold(raw, "true")
	}
	raw := strings.TrimSpace(getenv(WakeOnBackgroundExitHintEnv))
	return raw == "1" || strings.EqualFold(raw, "true")
}

// DefaultReadySpec returns the ready spec used for strategy when no value is
// configured: the readiness constants above. An unknown strategy gets the
// delay defaults.
func DefaultReadySpec(strategy string) api.ReadySpec {
	switch strategy {
	case ReadyStrategyHook:
		return api.ReadySpec{Strategy: ReadyStrategyHook, Settle: ReadySettleHook, Timeout: ReadyDeadline}
	case ReadyStrategyIdle:
		return api.ReadySpec{Strategy: ReadyStrategyIdle, Settle: ReadySettleIdle}
	default:
		return api.ReadySpec{Strategy: ReadyStrategyDelay, Settle: ReadySettleSession}
	}
}

// ReadyModeForStrategy returns the init-run line 1 mode for a ready
// strategy: ReadyModeHook for hook, ReadyModeSettle otherwise.
func ReadyModeForStrategy(strategy string) string {
	if strategy == ReadyStrategyHook {
		return ReadyModeHook
	}
	return ReadyModeSettle
}

// CheckReadySpec reports whether spec is a complete, in-range ready spec: a
// known strategy, a settle within [0, MaxReadySettle], and a timeout within
// [MinReadyTimeout, MaxReadyTimeout] for hook or zero for delay.
func CheckReadySpec(spec api.ReadySpec) error {
	switch spec.Strategy {
	case ReadyStrategyHook:
		if spec.Timeout < MinReadyTimeout || spec.Timeout > MaxReadyTimeout {
			return fmt.Errorf("ready timeout %s out of range [%s, %s]", spec.Timeout, MinReadyTimeout, MaxReadyTimeout)
		}
	case ReadyStrategyDelay, ReadyStrategyIdle:
		if spec.Timeout != 0 {
			return fmt.Errorf("ready timeout %s not allowed with strategy %q", spec.Timeout, spec.Strategy)
		}
	default:
		return fmt.Errorf("unknown ready strategy %q", spec.Strategy)
	}
	if spec.Settle < 0 || spec.Settle > MaxReadySettle {
		return fmt.Errorf("ready settle %s out of range [0, %s]", spec.Settle, MaxReadySettle)
	}
	if spec.PanePattern != "" {
		if len(spec.PanePattern) > MaxReadyPanePatternBytes {
			return fmt.Errorf("ready pane_pattern length %d exceeds max %d", len(spec.PanePattern), MaxReadyPanePatternBytes)
		}
		if _, err := regexp.Compile(spec.PanePattern); err != nil {
			return fmt.Errorf("ready pane_pattern is not a valid regex: %w", err)
		}
	}
	if err := CheckReadyPaneDiagnostics(spec.PaneDiagnostics); err != nil {
		return err
	}
	return nil
}

// CheckReadyPaneDiagnostics validates harness-declared pane diagnostic entries:
// at most MaxReadyPaneDiagnostics entries, unique reason codes matching
// ^[a-z][a-z0-9_]{0,47}$, non-empty regex patterns <= MaxReadyPanePatternBytes
// that compile under RE2, and a (?P<clear>...) named group whenever Clear is true.
func CheckReadyPaneDiagnostics(diags []api.PaneDiagnostic) error {
	if len(diags) > MaxReadyPaneDiagnostics {
		return fmt.Errorf("ready pane_diagnostics has %d entries, exceeds max %d", len(diags), MaxReadyPaneDiagnostics)
	}
	seen := make(map[string]struct{}, len(diags))
	for i, d := range diags {
		if !readyDiagCodeRE.MatchString(d.Code) {
			return fmt.Errorf("ready pane_diagnostics[%d].code %q must match ^[a-z][a-z0-9_]{0,47}$", i, d.Code)
		}
		if _, dup := seen[d.Code]; dup {
			return fmt.Errorf("ready pane_diagnostics[%d]: duplicate code %q", i, d.Code)
		}
		seen[d.Code] = struct{}{}
		if d.Pattern == "" {
			return fmt.Errorf("ready pane_diagnostics[%d].pattern must not be empty", i)
		}
		if len(d.Pattern) > MaxReadyPanePatternBytes {
			return fmt.Errorf("ready pane_diagnostics[%d].pattern length %d exceeds max %d", i, len(d.Pattern), MaxReadyPanePatternBytes)
		}
		re, err := regexp.Compile(d.Pattern)
		if err != nil {
			return fmt.Errorf("ready pane_diagnostics[%d].pattern is not a valid regex: %w", i, err)
		}
		if d.Clear && re.SubexpIndex("clear") < 0 {
			return fmt.Errorf("ready pane_diagnostics[%d]: clear=true requires a (?P<clear>...) named group", i)
		}
	}
	return nil
}

// FormatInitRun renders the HarnessInitRunFile content for nonce and mode,
// including the trailing newline.
func FormatInitRun(nonce, mode string) string {
	return "nonce=" + nonce + " mode=" + mode + "\n"
}

// readyPaneDiagWire is the JSON form of a pane diagnostic in readySpecWire.
type readyPaneDiagWire struct {
	Code    string `json:"code"`
	Pattern string `json:"pattern"`
	Clear   bool   `json:"clear,omitempty"`
}

// readySpecWire is the JSON form of a ready spec in HarnessReadyEnv. The
// broker and the image are different binaries that can be of different
// versions, so the names and units are fixed here rather than taken from the
// Go type: whole milliseconds, as in the init-run file's line 2.
type readySpecWire struct {
	Strategy        string              `json:"strategy"`
	SettleMs        int64               `json:"settle_ms"`
	TimeoutMs       int64               `json:"timeout_ms"`
	PanePattern     string              `json:"pane_pattern,omitempty"`
	PaneDiagnostics []readyPaneDiagWire `json:"pane_diagnostics,omitempty"`
}

// FormatReadySpecEnv renders spec as the HarnessReadyEnv value, for example
// {"strategy":"hook","settle_ms":1500,"timeout_ms":90000}.
func FormatReadySpecEnv(spec api.ReadySpec) string {
	var wireDiags []readyPaneDiagWire
	if len(spec.PaneDiagnostics) > 0 {
		wireDiags = make([]readyPaneDiagWire, len(spec.PaneDiagnostics))
		for i, d := range spec.PaneDiagnostics {
			wireDiags[i] = readyPaneDiagWire{
				Code:    d.Code,
				Pattern: d.Pattern,
				Clear:   d.Clear,
			}
		}
	}
	b, _ := json.Marshal(readySpecWire{
		Strategy:        spec.Strategy,
		SettleMs:        spec.Settle.Milliseconds(),
		TimeoutMs:       spec.Timeout.Milliseconds(),
		PanePattern:     spec.PanePattern,
		PaneDiagnostics: wireDiags,
	})
	return string(b)
}

// ParseReadySpecEnv parses a HarnessReadyEnv value and checks it with
// CheckReadySpec. Unknown fields are ignored, so a newer broker can add
// fields; a missing field reads as zero.
func ParseReadySpecEnv(raw string) (api.ReadySpec, error) {
	var w readySpecWire
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		return api.ReadySpec{}, fmt.Errorf("%s is not valid JSON: %w", HarnessReadyEnv, err)
	}
	maxMs := MaxReadyTimeout.Milliseconds()
	if w.SettleMs < 0 || w.SettleMs > maxMs || w.TimeoutMs < 0 || w.TimeoutMs > maxMs {
		return api.ReadySpec{}, fmt.Errorf("%s values out of range: settle_ms=%d timeout_ms=%d", HarnessReadyEnv, w.SettleMs, w.TimeoutMs)
	}
	var diags []api.PaneDiagnostic
	if len(w.PaneDiagnostics) > 0 {
		diags = make([]api.PaneDiagnostic, len(w.PaneDiagnostics))
		for i, d := range w.PaneDiagnostics {
			diags[i] = api.PaneDiagnostic{
				Code:    d.Code,
				Pattern: d.Pattern,
				Clear:   d.Clear,
			}
		}
	}
	spec := api.ReadySpec{
		Strategy:        w.Strategy,
		Settle:          time.Duration(w.SettleMs) * time.Millisecond,
		Timeout:         time.Duration(w.TimeoutMs) * time.Millisecond,
		PanePattern:     w.PanePattern,
		PaneDiagnostics: diags,
	}
	if err := CheckReadySpec(spec); err != nil {
		return api.ReadySpec{}, err
	}
	return spec, nil
}

// deliverySpecWire is the JSON form of a delivery spec in HarnessDeliveryEnv
// and `sciontool deliver --spec-json`. Field names and millisecond units are
// fixed for mixed-version broker/image compatibility.
type deliverySpecWire struct {
	Disabled                bool     `json:"disabled,omitempty"`
	SubmitKeys              []string `json:"submit_keys,omitempty"`
	ExtraSubmits            int      `json:"extra_submits"`
	ExtraSubmitDelayMs      int64    `json:"extra_submit_delay_ms"`
	EscapeJSONSlashCommands bool     `json:"escape_json_slash_commands,omitempty"`
	Verify                  string   `json:"verify,omitempty"`
	VerifyEvents            []string `json:"verify_events,omitempty"`
	VerifyTimeoutMs         int64    `json:"verify_timeout_ms,omitempty"`
	Retries                 int      `json:"retries"`
}

// FormatDeliverySpecEnv renders spec as the HarnessDeliveryEnv value.
func FormatDeliverySpecEnv(spec api.DeliverySpec) string {
	verify := spec.Verify
	if verify == "" {
		verify = DeliveryVerifyNone
	}
	b, _ := json.Marshal(deliverySpecWire{
		Disabled:                spec.Disabled,
		SubmitKeys:              spec.SubmitKeys,
		ExtraSubmits:            spec.ExtraSubmits,
		ExtraSubmitDelayMs:      spec.ExtraSubmitDelay.Milliseconds(),
		EscapeJSONSlashCommands: spec.EscapeJSONSlashCommands,
		Verify:                  verify,
		VerifyEvents:            spec.VerifyEvents,
		VerifyTimeoutMs:         spec.VerifyTimeout.Milliseconds(),
		Retries:                 spec.Retries,
	})
	return string(b)
}

// ParseDeliverySpecEnv parses a HarnessDeliveryEnv / --spec-json value.
// Unknown fields are ignored for forward compatibility.
func ParseDeliverySpecEnv(raw string) (api.DeliverySpec, error) {
	var w deliverySpecWire
	if err := json.Unmarshal([]byte(raw), &w); err != nil {
		return api.DeliverySpec{}, fmt.Errorf("%s is not valid JSON: %w", HarnessDeliveryEnv, err)
	}
	verify := w.Verify
	if verify == "" {
		verify = DeliveryVerifyNone
	}
	if verify != DeliveryVerifyNone && verify != DeliveryVerifyHook {
		return api.DeliverySpec{}, fmt.Errorf("%s: unknown verify mode %q", HarnessDeliveryEnv, verify)
	}
	verifyTimeout := DefaultDeliveryVerifyTimeout
	if w.VerifyTimeoutMs < 0 {
		return api.DeliverySpec{}, fmt.Errorf("%s: verify_timeout_ms=%d must be non-negative", HarnessDeliveryEnv, w.VerifyTimeoutMs)
	}
	if w.VerifyTimeoutMs > 0 {
		verifyTimeout = time.Duration(w.VerifyTimeoutMs) * time.Millisecond
		if verifyTimeout < MinDeliveryVerifyTimeout || verifyTimeout > MaxDeliveryVerifyTimeout {
			return api.DeliverySpec{}, fmt.Errorf("%s: verify_timeout_ms=%d out of range", HarnessDeliveryEnv, w.VerifyTimeoutMs)
		}
	}
	retries := w.Retries
	if retries < 0 || retries > MaxDeliveryRetries {
		return api.DeliverySpec{}, fmt.Errorf("%s: retries=%d out of range [0, %d]", HarnessDeliveryEnv, retries, MaxDeliveryRetries)
	}
	submitKeys := w.SubmitKeys
	if len(submitKeys) == 0 && !w.Disabled {
		submitKeys = []string{"Enter"}
	}
	if w.ExtraSubmits < 0 || w.ExtraSubmitDelayMs < 0 {
		return api.DeliverySpec{}, fmt.Errorf("%s: negative extra submit settings", HarnessDeliveryEnv)
	}
	return api.DeliverySpec{
		Disabled:                w.Disabled,
		SubmitKeys:              submitKeys,
		ExtraSubmits:            w.ExtraSubmits,
		ExtraSubmitDelay:        time.Duration(w.ExtraSubmitDelayMs) * time.Millisecond,
		EscapeJSONSlashCommands: w.EscapeJSONSlashCommands,
		Verify:                  verify,
		VerifyEvents:            w.VerifyEvents,
		VerifyTimeout:           verifyTimeout,
		Retries:                 retries,
	}, nil
}

// FormatInitRunSpec renders the two-line HarnessInitRunFile content for
// nonce and spec, including the trailing newline. Line 1 is exactly
// FormatInitRun(nonce, ReadyModeForStrategy(spec.Strategy)); line 2 is
// "strategy=S settle_ms=N deadline_ms=N".
func FormatInitRunSpec(nonce string, spec api.ReadySpec) string {
	return FormatInitRun(nonce, ReadyModeForStrategy(spec.Strategy)) +
		"strategy=" + spec.Strategy +
		" settle_ms=" + strconv.FormatInt(spec.Settle.Milliseconds(), 10) +
		" deadline_ms=" + strconv.FormatInt(spec.Timeout.Milliseconds(), 10) + "\n"
}

// FormatReadyMarker renders the HarnessReadyFile content for nonce,
// including the trailing newline.
func FormatReadyMarker(nonce string) string {
	return "nonce=" + nonce + "\n"
}

// FormatReadyMarkerAt renders the HarnessReadyFile content for nonce with a
// millisecond-precision unix timestamp on line 2. Line 1 stays byte-identical
// to FormatReadyMarker ("nonce=HEX\n") so older brokers that read `head -n 1`
// and require a single field continue to parse it.
func FormatReadyMarkerAt(nonce string, at time.Time) string {
	return "nonce=" + nonce + "\nat_ms=" + strconv.FormatInt(at.UnixMilli(), 10) + "\n"
}

// ParseInitRun parses line 1 of HarnessInitRunFile content; any later line
// is ignored. ok is false when line 1 is not a well-formed line with a hex
// nonce and a known mode; callers treat that as "no init-run file".
func ParseInitRun(content string) (nonce, mode string, ok bool) {
	line1, _, _ := strings.Cut(content, "\n")
	fields, ok := parseReadinessFields(line1)
	if !ok || len(fields) != 2 {
		return "", "", false
	}
	nonce, mode = fields["nonce"], fields["mode"]
	if !validNonce(nonce) || (mode != ReadyModeHook && mode != ReadyModeSettle) {
		return "", "", false
	}
	return nonce, mode, true
}

// InitRunSpec is HarnessInitRunFile content parsed by ParseInitRunSpec.
type InitRunSpec struct {
	// Nonce and Mode are line 1's values.
	Nonce string
	Mode  string
	// HasSpec reports whether the file has a line 2. Without one (an image
	// older than the ready spec), Spec is the defaults for Mode and readers
	// use their own timings.
	HasSpec bool
	// Spec is line 2's ready spec, every field checked against the limits.
	Spec api.ReadySpec
}

// ParseInitRunSpec parses HarnessInitRunFile content: line 1 as ParseInitRun
// does, which must be valid for ok, and the optional line 2. Line 1's mode
// decides the strategy: a line 2 strategy that is unknown or disagrees with
// it is replaced by the strategy for the mode. In line 2, unknown keys and
// tokens without "=" are ignored (so later fields can be added), the first
// of a repeated key wins, and a missing, malformed or out-of-range value
// becomes the strategy's default. The delay strategy has no deadline.
func ParseInitRunSpec(content string) (InitRunSpec, bool) {
	nonce, mode, ok := ParseInitRun(content)
	if !ok {
		return InitRunSpec{}, false
	}
	res := InitRunSpec{Nonce: nonce, Mode: mode}
	strategy := ReadyStrategyDelay
	if mode == ReadyModeHook {
		strategy = ReadyStrategyHook
	}
	_, rest, _ := strings.Cut(content, "\n")
	line2, _, _ := strings.Cut(rest, "\n")
	line2 = strings.TrimSuffix(line2, "\r")
	fields := map[string]string{}
	for _, tok := range strings.Fields(line2) {
		if key, val, found := strings.Cut(tok, "="); found {
			if _, seen := fields[key]; !seen {
				fields[key] = val
			}
		}
	}
	res.HasSpec = strings.TrimSpace(line2) != ""
	if s := fields["strategy"]; s == ReadyStrategyHook || s == ReadyStrategyDelay || s == ReadyStrategyIdle {
		if ReadyModeForStrategy(s) == mode {
			strategy = s
		}
	}
	res.Spec = DefaultReadySpec(strategy)
	if d, ok := parseMillis(fields["settle_ms"]); ok && d <= MaxReadySettle {
		res.Spec.Settle = d
	}
	if strategy == ReadyStrategyHook {
		if d, ok := parseMillis(fields["deadline_ms"]); ok && d >= MinReadyTimeout && d <= MaxReadyTimeout {
			res.Spec.Timeout = d
		}
	}
	return res, true
}

// parseMillis parses a non-negative decimal count of milliseconds.
func parseMillis(s string) (time.Duration, bool) {
	if s == "" || len(s) > 9 {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || strings.HasPrefix(s, "+") {
		return 0, false
	}
	return time.Duration(n) * time.Millisecond, true
}

// ParseReadyMarker parses line 1 of HarnessReadyFile content. ok is false when
// line 1 is not a well-formed single-field "nonce=HEX" line. Any optional
// second line (such as "at_ms=MS") is ignored.
func ParseReadyMarker(content string) (nonce string, ok bool) {
	line1, _, _ := strings.Cut(content, "\n")
	fields, ok := parseReadinessFields(line1)
	if !ok || len(fields) != 1 || !validNonce(fields["nonce"]) {
		return "", false
	}
	return fields["nonce"], true
}

// ParseReadyMarkerWithTime parses HarnessReadyFile content, returning the
// nonce from line 1 and, when present on line 2, the unix-millisecond
// timestamp written by markHarnessReady. Accepts both one-line (old image)
// and two-line markers.
func ParseReadyMarkerWithTime(content string) (nonce string, at time.Time, hasTime bool, ok bool) {
	line1, rest, hasRest := strings.Cut(content, "\n")
	nonce, ok = ParseReadyMarker(line1)
	if !ok {
		return "", time.Time{}, false, false
	}
	if !hasRest {
		return nonce, time.Time{}, false, true
	}
	line2, _, _ := strings.Cut(rest, "\n")
	line2 = strings.TrimSuffix(line2, "\r")
	if strings.TrimSpace(line2) == "" {
		return nonce, time.Time{}, false, true
	}
	fields, ok2 := parseReadinessFields(line2)
	if !ok2 || len(fields) != 1 {
		return nonce, time.Time{}, false, true
	}
	rawMS, exists := fields["at_ms"]
	if !exists {
		return nonce, time.Time{}, false, true
	}
	ms, err := strconv.ParseInt(rawMS, 10, 64)
	if err != nil || ms <= 0 || strings.HasPrefix(rawMS, "+") {
		return nonce, time.Time{}, false, true
	}
	return nonce, time.UnixMilli(ms), true, true
}

// maxNonceLen bounds an accepted nonce; writers use 32 hex characters.
const maxNonceLen = 64

func parseReadinessFields(content string) (map[string]string, bool) {
	content = strings.TrimSuffix(content, "\n")
	if content == "" || strings.ContainsAny(content, "\n\r\x00") {
		return nil, false
	}
	fields := map[string]string{}
	for _, tok := range strings.Split(content, " ") {
		key, val, found := strings.Cut(tok, "=")
		if !found || key == "" {
			return nil, false
		}
		if _, dup := fields[key]; dup {
			return nil, false
		}
		fields[key] = val
	}
	return fields, true
}

func validNonce(n string) bool {
	if n == "" || len(n) > maxNonceLen {
		return false
	}
	for i := 0; i < len(n); i++ {
		if !isLowerHex(n[i]) {
			return false
		}
	}
	return true
}

// isLowerHex reports whether c is 0-9 or a-f.
func isLowerHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}

// Phase represents the infrastructure lifecycle phase of an agent.
// Phase is controlled by platform operations (broker commands, heartbeats,
// container events) — not by the LLM agent itself.
type Phase string

const (
	PhaseCreated      Phase = "created"
	PhaseProvisioning Phase = "provisioning"
	PhaseCloning      Phase = "cloning"
	PhaseStarting     Phase = "starting"
	PhaseRunning      Phase = "running"
	PhaseSuspended    Phase = "suspended"
	PhaseStopping     Phase = "stopping"
	PhaseStopped      Phase = "stopped"
	PhaseError        Phase = "error"
	// PhaseHalted is terminal: the platform ended a run that should still
	// be running (preempted, evicted, OOM-killed, or its container went
	// missing). The detail is the agent's exit reason. Unlike stopped it is
	// never a run the user or the agent ended, and unlike error it is not a
	// harness crash. A start resumes it like a start from stopped.
	PhaseHalted Phase = "halted"
)

// allPhases is the internal list; Phases() returns a copy.
var allPhases = []Phase{
	PhaseCreated,
	PhaseProvisioning,
	PhaseCloning,
	PhaseStarting,
	PhaseRunning,
	PhaseSuspended,
	PhaseStopping,
	PhaseStopped,
	PhaseError,
	PhaseHalted,
}

// Phases returns a copy of all valid Phase values.
func Phases() []Phase {
	out := make([]Phase, len(allPhases))
	copy(out, allPhases)
	return out
}

// Ordinal returns the forward-progress ordering of a phase.
// Higher values represent later lifecycle stages.
// Returns 0 for terminal or special phases (stopped, error, halted, suspended,
// stopping)
// where regression checks do not apply.
func (p Phase) Ordinal() int {
	switch p {
	case PhaseCreated:
		return 1
	case PhaseProvisioning:
		return 2
	case PhaseCloning:
		return 3
	case PhaseStarting:
		return 4
	case PhaseRunning:
		return 5
	default:
		return 0
	}
}

// IsActivePhase reports whether this phase is part of the forward-progress
// lifecycle (created through running). Regression guards apply only between
// active phases — terminal phases (stopped, error) and special phases
// (suspended, stopping) are excluded.
func (p Phase) IsActivePhase() bool {
	return p.Ordinal() > 0
}

// String implements fmt.Stringer.
func (p Phase) String() string { return string(p) }

// IsValid reports whether p is one of the defined Phase constants.
func (p Phase) IsValid() bool {
	for _, v := range allPhases {
		if p == v {
			return true
		}
	}
	return false
}

// Validate returns an error if p is not a valid Phase.
func (p Phase) Validate() error {
	if p.IsValid() {
		return nil
	}
	return fmt.Errorf("invalid phase: %q", p)
}

// Activity represents what a running agent is doing.
// Activity is only meaningful when Phase == PhaseRunning.
type Activity string

const (
	// ActivityInitializing means the container and harness process are up
	// but the harness has not yet shown it is reading input. `sciontool init`
	// reports it at start and replaces it with working once the harness is
	// ready (see ReadyDeadline). Displayed as "starting".
	ActivityInitializing    Activity = "initializing"
	ActivityWorking         Activity = "working"
	ActivityThinking        Activity = "thinking"
	ActivityExecuting       Activity = "executing"
	ActivityWaitingForInput Activity = "waiting_for_input"
	ActivityBlocked         Activity = "blocked"
	ActivityCompleted       Activity = "completed"
	ActivityLimitsExceeded  Activity = "limits_exceeded"
	ActivityStalled         Activity = "stalled"
	ActivityOffline         Activity = "offline"
	ActivityCrashed         Activity = "crashed"

	// ActivityIdle is agent-reported only (`sciontool status idle`): the
	// agent has no known future action until new work arrives, for example
	// between assignments or after answering a message when no task was
	// assigned. Unlike blocked it waits on no specific event. The platform
	// never infers it.
	ActivityIdle Activity = "idle"

	// ActivityHarnessError means the harness process is alive at its prompt
	// but reported that a model, API or auth error ended its turn. The
	// reason is in Detail.Message. It is sticky and is cleared by the next
	// turn-progress hook (a new message makes the harness retry). Only
	// sciontool sets it, from a harness signal; a dead harness is
	// PhaseError instead. Displayed as "harness error".
	ActivityHarnessError Activity = "harness_error"

	// ActivityQuotaExhausted means the harness process is alive at its
	// prompt but model calls failed with HTTP 429 / RESOURCE_EXHAUSTED
	// quota or rate-limit exhaustion. The reason (plus any parsed
	// retry-after hint) is in Detail.Message. It shares harness_error's
	// sticky, suspend-eligible, and turn-progress clearing semantics,
	// while surfacing distinctly in status, notifications, CLI, and web UI.
	// Displayed as "quota exhausted".
	ActivityQuotaExhausted Activity = "quota_exhausted"

	// ActivityDegenerateOutput means the harness process is alive but
	// emitting degenerate repeated-token output (such as repeated
	// <end_of_image> sentinel tokens or a stuck repetition loop). The
	// reason is in Detail.Message. It is sticky and cleared by the next
	// turn-progress hook, and eligible for idle auto-suspend. Displayed as
	// "degenerate output".
	ActivityDegenerateOutput Activity = "degenerate_output"
)

// IsGracefulStopExitCode reports shell exit codes for SIGHUP, SIGINT and
// SIGTERM. Callers must separately establish that shutdown was requested.
func IsGracefulStopExitCode(code int) bool {
	return code == 129 || code == 130 || code == 143
}

// ExitReason describes why an agent process terminated. Unlike Activity
// (self-reported by the agent), ExitReason is runtime- or hub-derived and
// set by the platform when it observes a container/process exit. The
// signaled reason can also be reported by the agent.
type ExitReason string

const (
	ExitReasonCrashed        ExitReason = "crashed"
	ExitReasonLimitsExceeded ExitReason = "limits_exceeded"
	// ExitReasonPreempted is set when a Kubernetes pod's DisruptionTarget
	// condition reports PreemptionByScheduler: the scheduler evicted the
	// agent pod to make room for a higher-priority pod.
	ExitReasonPreempted ExitReason = "preempted"
	// ExitReasonEvicted is set when a Kubernetes pod was removed by any
	// other disruption path: the pod status reason Evicted (kubelet
	// node-pressure eviction), or a DisruptionTarget condition reason other
	// than PreemptionByScheduler (for example TerminationByKubelet,
	// EvictionByEvictionAPI, or another disruption-controller reason).
	ExitReasonEvicted ExitReason = "evicted"
	// ExitReasonOOMKilled is set when the agent container was terminated
	// for exceeding its memory limit (Kubernetes container termination
	// reason OOMKilled). It is a crash, not a disruption: the workload
	// exceeded its own limit, so a relaunch without a change hits it again.
	ExitReasonOOMKilled ExitReason = "oom_killed"
	// ExitReasonSignaled records a graceful stop after a termination signal.
	// The agent reports it, or the Hub infers it from a requested stop and
	// the corresponding shell exit code. It is not halt evidence. It only fills an empty exit
	// reason, and it is cleared when the agent next moves to starting or
	// running.
	ExitReasonSignaled ExitReason = "signaled"
)

// IsValid reports whether r is a recognised ExitReason value.
// Empty string is valid (no reason given). Related values are grouped onto
// their own case line rather than listed in one combined case.
func (r ExitReason) IsValid() bool {
	if r == ExitReasonContainerMissing {
		return true
	}
	switch r {
	case "":
		return true
	case ExitReasonCrashed, ExitReasonLimitsExceeded:
		return true
	case ExitReasonPreempted, ExitReasonEvicted:
		return true
	case ExitReasonOOMKilled:
		return true
	case ExitReasonSignaled:
		return true
	}
	return false
}

// exitReasonLabels are the display labels of the exit reasons a halted
// agent can carry (and of the other known reasons), so text shown to users
// names a reason from a fixed set and never repeats a reported value
// verbatim.
var exitReasonLabels = map[ExitReason]string{
	ExitReasonCrashed:          "crashed",
	ExitReasonLimitsExceeded:   "limits exceeded",
	ExitReasonPreempted:        "preempted",
	ExitReasonEvicted:          "evicted",
	ExitReasonOOMKilled:        "out of memory",
	ExitReasonContainerMissing: "container lost",
	ExitReasonSignaled:         "signal",
}

// Label returns the label of r for display: a fixed phrase
// for each known reason, and "unknown" for anything else, including no
// reason (a halt always records one).
func (r ExitReason) Label() string {
	if l, ok := exitReasonLabels[r]; ok {
		return l
	}
	return "unknown"
}

// ExitReasonContainerMissing is set by the Hub when the agent's runtime
// broker keeps reporting a complete runtime inventory that no longer contains
// the agent's container (for example a Kubernetes pod removed by a node
// drain), so the agent cannot still be running.
const ExitReasonContainerMissing ExitReason = "container_missing"

// allActivities is the internal list; Activities() returns a copy.
var allActivities = []Activity{
	ActivityInitializing,
	ActivityWorking,
	ActivityThinking,
	ActivityExecuting,
	ActivityWaitingForInput,
	ActivityBlocked,
	ActivityIdle,
	ActivityCompleted,
	ActivityLimitsExceeded,
	ActivityStalled,
	ActivityOffline,
	ActivityCrashed,
	ActivityHarnessError,
	ActivityQuotaExhausted,
	ActivityDegenerateOutput,
}

// Activities returns a copy of all valid Activity values.
func Activities() []Activity {
	out := make([]Activity, len(allActivities))
	copy(out, allActivities)
	return out
}

// String implements fmt.Stringer.
func (a Activity) String() string { return string(a) }

// IsValid reports whether a is one of the defined Activity constants or empty.
// An empty activity is valid (it means no activity is set, e.g. when phase != running).
func (a Activity) IsValid() bool {
	if a == "" {
		return true
	}
	for _, v := range allActivities {
		if a == v {
			return true
		}
	}
	return false
}

// Validate returns an error if a is not a valid Activity.
func (a Activity) Validate() error {
	if a.IsValid() {
		return nil
	}
	return fmt.Errorf("invalid activity: %q", a)
}

// IsSticky reports whether this activity resists being overwritten by normal
// event-driven updates. Sticky activities are only cleared by "new work" events
// (prompt-submit, agent-start, session-start); harness_error is also cleared
// by any other turn-progress event (model-start, tool-start).
func (a Activity) IsSticky() bool {
	switch a {
	case ActivityWaitingForInput, ActivityBlocked, ActivityIdle, ActivityCompleted, ActivityLimitsExceeded, ActivityCrashed,
		ActivityHarnessError, ActivityQuotaExhausted, ActivityDegenerateOutput:
		return true
	}
	return false
}

// IsSuspendEligible reports whether an agent holding this activity may be
// auto-suspended by the hub's idle policy once the grace period has passed.
// It is the only list of suspend-eligible activities: blocked and
// waiting_for_input wait on a specific event and are never eligible.
// harness_error is eligible because an idle-suspended agent auto-wakes on
// new work so a message still makes the harness retry.
func (a Activity) IsSuspendEligible() bool {
	switch a {
	case ActivityIdle, ActivityCompleted, ActivityHarnessError, ActivityQuotaExhausted, ActivityDegenerateOutput:
		return true
	}
	return false
}

// SuspendEligibleActivities returns the string values of all Activity
// constants for which IsSuspendEligible reports true.
func SuspendEligibleActivities() []string {
	var out []string
	for _, a := range allActivities {
		if a.IsSuspendEligible() {
			out = append(out, string(a))
		}
	}
	return out
}

// IsRetainedOnSuspend reports whether this activity survives a transition to
// PhaseSuspended so that operators can tell what state the agent was in when
// suspended. All other activities are cleared on suspend. Comparison is
// case-insensitive.
func (a Activity) IsRetainedOnSuspend() bool {
	switch Activity(strings.ToLower(string(a))) {
	case ActivityIdle, ActivityCompleted, ActivityHarnessError, ActivityQuotaExhausted, ActivityDegenerateOutput:
		return true
	}
	return false
}

// RetainedSuspendActivity returns the canonical lowercase activity to preserve
// on transition to PhaseSuspended, or "" when the activity should be cleared.
// For a stalled agent, the candidate is stalledFrom rather than stalled itself.
func RetainedSuspendActivity(activity, stalledFrom Activity) Activity {
	candidate := Activity(strings.ToLower(string(activity)))
	if candidate == ActivityStalled {
		candidate = Activity(strings.ToLower(string(stalledFrom)))
	}
	if candidate.IsRetainedOnSuspend() {
		return candidate
	}
	return ""
}

// IsRetainedOnStop reports whether this non-terminal activity survives a
// transition to PhaseStopped so a subsequent resume or restart knows the prior
// run completed (ptone/scion#8900). Comparison is case-insensitive.
func (a Activity) IsRetainedOnStop() bool {
	return Activity(strings.ToLower(string(a))) == ActivityCompleted
}

// RetainedStopActivity returns the canonical lowercase activity to preserve on
// transition to PhaseStopped (terminal activities or completed; computed from
// stalledFrom when stalled), or "" when the activity should be cleared.
func RetainedStopActivity(activity, stalledFrom Activity) Activity {
	candidate := Activity(strings.ToLower(string(activity)))
	if candidate == ActivityStalled {
		candidate = Activity(strings.ToLower(string(stalledFrom)))
	}
	if candidate.IsTerminal() || candidate.IsRetainedOnStop() {
		return candidate
	}
	return ""
}

// RetainedHaltActivity returns ActivityCompleted when the agent's prior
// activity (or stalledFrom when stalled) was completed, or "" otherwise.
// Terminal activities (crashed, limits_exceeded) are cleared on halt because
// the halt exit reason explains how the run ended; completed is retained so a
// subsequent resume or restart knows the prior run finished (ptone/scion#8900).
func RetainedHaltActivity(activity, stalledFrom Activity) Activity {
	candidate := Activity(strings.ToLower(string(activity)))
	if candidate == ActivityStalled {
		candidate = Activity(strings.ToLower(string(stalledFrom)))
	}
	if candidate.IsRetainedOnStop() {
		return candidate
	}
	return ""
}

// IsTerminal reports whether this activity represents a terminal outcome that
// survives the phase transition to stopped. Terminal activities carry
// information about HOW the agent stopped and are valid when phase is stopped.
func (a Activity) IsTerminal() bool {
	switch a {
	case ActivityCrashed, ActivityLimitsExceeded:
		return true
	}
	return false
}

// ImpliesRunning reports whether this activity implies the agent must be in
// PhaseRunning. Used for auto-correcting a stale pre-running phase when the
// agent is clearly active.
func (a Activity) ImpliesRunning() bool {
	switch a {
	case ActivityWorking, ActivityThinking, ActivityExecuting,
		ActivityWaitingForInput, ActivityBlocked, ActivityIdle, ActivityCompleted, ActivityHarnessError, ActivityQuotaExhausted, ActivityDegenerateOutput:
		return true
	}
	return false
}

// IsPlatformSet reports whether this activity is set by the platform (scheduler)
// rather than by the agent itself.
func (a Activity) IsPlatformSet() bool {
	switch a {
	case ActivityStalled, ActivityOffline:
		return true
	}
	return false
}

// Detail provides freeform context about the current activity.
type Detail struct {
	ToolName    string `json:"toolName,omitempty"`
	Message     string `json:"message,omitempty"`
	TaskSummary string `json:"taskSummary,omitempty"`
}

// AgentState is the complete, canonical state representation for an agent.
type AgentState struct {
	Phase    Phase    `json:"phase"`
	Activity Activity `json:"activity,omitempty"`
	Detail   Detail   `json:"detail,omitempty"`
}

// AcceptsInput reports whether the agent's harness is ready to read input:
// the phase is running and the activity is set and is not initializing.
// Images that predate the initializing activity report working at start, so
// they count as ready at once.
//
// AcceptsInput only changes delivery timing (for example whether an
// interrupt is pasted at once or buffered until the harness is ready); it
// must not be used to reject or drop a message for a running agent.
func (s AgentState) AcceptsInput() bool {
	return s.Phase == PhaseRunning && s.Activity != "" && s.Activity != ActivityInitializing
}

// DisplayLabel returns the user-facing label for an activity. It differs
// from the raw value only for initializing, which is shown as "starting",
// and harness_error, which is shown as "harness error". Use it in display
// code keyed on activity; the legacy Status string comes from DisplayStatus
// instead.
func (a Activity) DisplayLabel() string {
	switch a {
	case ActivityInitializing:
		return "starting"
	case ActivityHarnessError:
		return "harness error"
	case ActivityQuotaExhausted:
		return "quota exhausted"
	case ActivityDegenerateOutput:
		return "degenerate output"
	}
	return string(a)
}

// DisplayStatus returns a single human-readable status string for backward
// compatibility and simple display. When phase is running and an activity is
// set, the activity is returned; otherwise the phase is returned.
//
// Running with the initializing activity returns "running": the legacy
// Status string feeds older hubs and CLIs, which must keep treating the agent
// as running exactly as before the initializing activity existed.
func (s AgentState) DisplayStatus() string {
	if s.Phase == PhaseRunning && s.Activity == ActivityInitializing {
		return string(PhaseRunning)
	}
	if s.Phase == PhaseRunning && s.Activity != "" {
		return string(s.Activity)
	}
	if s.Phase == PhaseStopped && s.Activity.IsTerminal() {
		return string(s.Activity)
	}
	return string(s.Phase)
}

// StalledNoHookActivityHint is the status message set by the Hub stall
// detector when an agent stalls without having reported any harness hook
// event since start (ptone/scion#4556).
// Keep in sync with STALLED_NO_HOOK_ACTIVITY_HINT in web/src/shared/agent-state-display.ts.
const StalledNoHookActivityHint = "no harness activity since start; check harness credentials/task"

// IsPreHookStartupMessage reports whether msg is one of the startup status
// messages emitted by sciontool init or its readiness watcher before any
// harness hook event has been observed.
func IsPreHookStartupMessage(msg string) bool {
	switch msg {
	case "Agent started",
		"Harness started",
		"Harness readiness not confirmed by deadline; assuming ready":
		return true
	default:
		return false
	}
}

// Validate checks cross-field constraints on the agent state.
// Activity is meaningful when phase is running, when phase is stopped with a
// terminal or retained-on-stop activity, when phase is halted with a
// retained-on-stop activity, or when phase is suspended with a retained
// activity.
func (s AgentState) Validate() error {
	if err := s.Phase.Validate(); err != nil {
		return err
	}
	if err := s.Activity.Validate(); err != nil {
		return err
	}
	if s.Activity != "" && s.Phase != PhaseRunning {
		validStopped := s.Phase == PhaseStopped && (s.Activity.IsTerminal() || s.Activity.IsRetainedOnStop())
		validHalted := s.Phase == PhaseHalted && s.Activity.IsRetainedOnStop()
		validSuspended := s.Phase == PhaseSuspended && s.Activity.IsRetainedOnSuspend()
		if !validStopped && !validHalted && !validSuspended {
			return fmt.Errorf("activity %q is not valid when phase is %q (must be %q)", s.Activity, s.Phase, PhaseRunning)
		}
	}
	return nil
}
