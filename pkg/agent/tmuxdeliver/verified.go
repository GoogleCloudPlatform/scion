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

package tmuxdeliver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
)

// Result outcomes (load-bearing wire contract between `sciontool deliver` and
// the runtime broker / hub; design §3.3, §10).
const (
	OutcomeDelivered       = "delivered"
	OutcomeUnconfirmed     = "unconfirmed"
	OutcomeNotReadyTimeout = "not_ready_timeout"
	OutcomePasteFailed     = "paste_failed"
	OutcomeDisabled        = "disabled"
)

// Result stages (in addition to StageSubmit / StageExtraSubmit in deliver.go).
const (
	StageReady   = "ready"
	StageLock    = "lock"
	StagePaste   = "paste"
	StageConfirm = "confirm"
)

// Result is the structured outcome of DeliverVerified and the single JSON line
// written to stdout by `sciontool deliver`.
type Result struct {
	V         int        `json:"v"`
	Outcome   string     `json:"outcome"`
	Stage     string     `json:"stage"`
	Verified  bool       `json:"verified"`
	Verify    string     `json:"verify,omitempty"`
	Attempts  int        `json:"attempts"`
	ReadyMS   int64      `json:"ready_ms"`
	ConfirmMS int64      `json:"confirm_ms"`
	ReadyDiag *ReadyDiag `json:"ready_diag,omitempty"`
	// Err carries the underlying error for in-process callers (such as the
	// Conduit deliver-message route); it is never serialized on the wire.
	Err error `json:"-"`
}

// PaneDiagnostic is a harness-declared pane diagnostic pattern evaluated when
// ReadyPanePattern does not match during readiness checks (design §4.2.1).
type PaneDiagnostic struct {
	Code    string
	Pattern string
	Clear   bool
}

// VerifiedSpec carries the resolved readiness and delivery parameters for
// DeliverVerified. Plain value fields keep tmuxdeliver a leaf package.
type VerifiedSpec struct {
	ReadyStrategy        string
	ReadySettle          time.Duration
	ReadyTimeout         time.Duration
	ReadyPanePattern     string
	ReadyPaneDiagnostics []PaneDiagnostic

	Disabled         bool
	SubmitKeys       []string
	ExtraSubmits     int
	ExtraSubmitDelay time.Duration
	InterruptKeys    []string

	Verify        string
	VerifyEvents  []string
	VerifyTimeout time.Duration
	Retries       int

	// StrictHookReadiness disables the verify=none blind-paste fallback when
	// ReadyStrategy == "hook" and readiness times out with missing marker or
	// missing session (gated by lifecycle.session_start_stall_detection in
	// SCION_HUB_EXPERIMENTS).
	StrictHookReadiness bool
}

// VerifiedOptions configures DeliverVerified's I/O and clock dependencies.
type VerifiedOptions struct {
	Runner        Runner
	Interrupt     bool
	SkipReadyWait bool
	BufferName    string

	// ReadyDeadline, when non-zero, caps the readiness wait at this absolute
	// instant (used by the Conduit deliver-message route to enforce its hard
	// stop before the first visible step).
	ReadyDeadline time.Time

	// ConfirmDeadline, when non-zero, bounds the confirmation wait and retry
	// loop so the caller (e.g. Conduit deliver-message under HubDeliverTimeout)
	// answers before its upstream RPC deadline. A retry is skipped when the
	// remaining budget before ConfirmDeadline is shorter than VerifyTimeout.
	ConfirmDeadline time.Time

	// FileOwnerUID and FileOwnerGID, when FileOwnerUID > 0 and the process is
	// running as root (e.g. sciontool init's Conduit route), chown newly
	// created container-local files (/tmp/scion-deliver.lock,
	// /tmp/scion-ready-timedout) to the harness user so exec-path `sciontool
	// deliver` calls can share them under fs.protected_regular>=1.
	FileOwnerUID int
	FileOwnerGID int

	InitRunPath       string
	ReadyMarkerPath   string
	ReadyTimedOutPath string
	PromptEventsPath  string
	LockPath          string
	AgentInfoPath     string

	// IsBusy overrides local agent-info.json and hook-event busy detection when
	// non-nil.
	IsBusy func() bool

	// ReadyPollInterval and ConfirmPollInterval override the default poll
	// cadences (100ms ready, 50ms confirm).
	ReadyPollInterval   time.Duration
	ConfirmPollInterval time.Duration

	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) bool
}

const (
	defaultVerifiedReadyPoll   = 100 * time.Millisecond
	defaultVerifiedConfirmPoll = 50 * time.Millisecond
	maxReadFileBytes           = 4096
	maxClearBSpace             = 8
	maxClearTailNonBlankLines  = 4

	hubExperimentsEnv                    = "SCION_HUB_EXPERIMENTS"
	experimentSessionStartStallDetection = "lifecycle.session_start_stall_detection"
)

func hubExperimentEnabled(getenv func(string) string, name string) bool {
	if getenv == nil || name == "" {
		return false
	}
	for _, entry := range strings.Split(getenv(hubExperimentsEnv), ",") {
		if strings.TrimSpace(entry) == name {
			return true
		}
	}
	return false
}

type readyClearCtxKey struct{}

func withReadyClearContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, readyClearCtxKey{}, true)
}

// IsReadyClearContext reports whether ctx originates from an in-container
// readiness auto-clear send-keys call (whitespace-only BSpace under the
// delivery lock). Callers wrapping Runner (such as the Conduit route's
// trackingRunner) must not count auto-clear keys as visible message delivery.
func IsReadyClearContext(ctx context.Context) bool {
	v, _ := ctx.Value(readyClearCtxKey{}).(bool)
	return v
}

var (
	sessionCreatedArgv = []string{"tmux", "display-message", "-p", "-t", Session + ":", "#{session_created}"}
	hasSessionArgv     = []string{"tmux", "has-session", "-t", Session}
	capturePaneArgv    = []string{"tmux", "capture-pane", "-p", "-t", Target}
	trailingRuleRE     = regexp.MustCompile(`(?m)^─{10,}`)
	trailingPromptRE   = regexp.MustCompile(`(?m)^>`)
)

// DeliverVerified runs the full in-container verified delivery sequence
// (design §3.3):
//  1. Wait for harness readiness with millisecond precision (no blind paste
//     on timeout when Verify != "none").
//  2. Acquire flock(/tmp/scion-deliver.lock) to serialise across processes.
//  3. Snapshot /tmp/scion-prompt-events seq and whether the harness is busy.
//  4. Paste and submit via Deliver.
//  5. When Verify == "hook" and the harness was already busy before paste,
//     return OutcomeDelivered (StageConfirm, verified=false, verify="busy")
//     immediately after paste+submit without waiting VerifyTimeout. Otherwise
//     wait up to VerifyTimeout for seq > seq0.
//  6. If unconfirmed: retry from step 1 up to Retries times when idle and still
//     idle; otherwise return OutcomeUnconfirmed.
func DeliverVerified(ctx context.Context, spec VerifiedSpec, text string, opts VerifiedOptions) Result {
	res := Result{V: 1}
	if spec.Disabled {
		res.Outcome = OutcomeDisabled
		res.Stage = StageReady
		return res
	}

	now := opts.Now
	if now == nil {
		now = time.Now
	}
	sleep := opts.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	initRunPath := opts.InitRunPath
	if initRunPath == "" {
		initRunPath = state.HarnessInitRunFile
	}
	readyMarkerPath := opts.ReadyMarkerPath
	if readyMarkerPath == "" {
		readyMarkerPath = state.HarnessReadyFile
	}
	readyTimedOutPath := opts.ReadyTimedOutPath
	if readyTimedOutPath == "" {
		readyTimedOutPath = state.HarnessReadyTimedOutFile
	}
	promptEventsPath := opts.PromptEventsPath
	if promptEventsPath == "" {
		promptEventsPath = state.HarnessPromptEventsFile
	}
	lockPath := opts.LockPath
	if lockPath == "" {
		lockPath = state.HarnessDeliverLockFile
	}
	readyPoll := opts.ReadyPollInterval
	if readyPoll <= 0 {
		readyPoll = defaultVerifiedReadyPoll
	}
	confirmPoll := opts.ConfirmPollInterval
	if confirmPoll <= 0 {
		confirmPoll = defaultVerifiedConfirmPoll
	}
	var checkBusy func(nonce string) bool
	if opts.IsBusy != nil {
		checkBusy = func(string) bool { return opts.IsBusy() }
	} else {
		infoPath := opts.AgentInfoPath
		if infoPath == "" {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				infoPath = filepath.Join(home, "agent-info.json")
			}
		}
		checkBusy = func(nonce string) bool {
			return agentInfoIsBusy(infoPath) || promptEventsHookIsBusy(promptEventsPath, nonce)
		}
	}

	verifyMode := spec.Verify
	if verifyMode == "" {
		verifyMode = state.DeliveryVerifyNone
	}
	verifyTimeout := spec.VerifyTimeout
	if verifyTimeout <= 0 {
		verifyTimeout = state.DefaultDeliveryVerifyTimeout
	}
	maxAttempts := 1
	if verifyMode == state.DeliveryVerifyHook && spec.Retries > 0 {
		maxAttempts = 1 + spec.Retries
	}

	submitKeys := spec.SubmitKeys
	if len(submitKeys) == 0 {
		submitKeys = []string{"Enter"}
	}
	reqOp := OpPaste
	if opts.Interrupt {
		reqOp = OpInterruptPaste
	}
	if text == "" {
		if opts.Interrupt {
			reqOp = OpInterruptSubmit
		} else {
			reqOp = OpSubmitOnly
		}
	}

	var totalReady time.Duration
	var totalConfirm time.Duration
	var firstSeq0 int64
	var haveFirstSeq0 bool
	pastedAttempts := 0

	// The container's own verify spec is authoritative: SkipReadyWait only
	// applies when verification is disabled (verify=none).
	skipReadyWait := opts.SkipReadyWait && verifyMode == state.DeliveryVerifyNone

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		res.Attempts = attempt

		// 1. Wait for readiness (ms precision), unless skipReadyWait is set
		// (e.g. interrupt on verify=none).
		var nonce string
		if skipReadyWait {
			if raw, ok := ReadRegularFileBounded(initRunPath, maxReadFileBytes); ok {
				if run, parsed := state.ParseInitRunSpec(raw); parsed {
					nonce = run.Nonce
				}
			}
		} else {
			readyStart := now()
			var readyOK bool
			var readyStrategy string
			var diag ReadyDiag
			readyOK, nonce, readyStrategy, diag = waitReadyInContainer(ctx, opts.Runner, spec, verifyMode, opts.ReadyDeadline, initRunPath, readyMarkerPath, readyTimedOutPath, lockPath, opts.FileOwnerUID, opts.FileOwnerGID, readyPoll, now, sleep)
			totalReady += now().Sub(readyStart)
			res.ReadyMS = totalReady.Milliseconds()
			if !readyOK {
				if pastedAttempts > 0 {
					// A prior attempt already pasted and submitted; never return
					// not_ready_timeout (which would trigger Hub hold + redrive
					// and a duplicate paste).
					res.Attempts = pastedAttempts
					res.Outcome = OutcomeUnconfirmed
					res.Stage = StageConfirm
					res.Verified = false
					return res
				}
				if ctx.Err() != nil {
					res.Outcome = OutcomeNotReadyTimeout
					res.Stage = StageReady
					res.Err = ctx.Err()
					return res
				}
				if verifyMode != state.DeliveryVerifyNone {
					// Never paste blind when verification is enabled (design §3.3).
					res.Outcome = OutcomeNotReadyTimeout
					res.Stage = StageReady
					if diag.Reason != "" {
						d := diag
						res.ReadyDiag = &d
					}
					return res
				}
				if spec.StrictHookReadiness &&
					readyStrategy == state.ReadyStrategyHook &&
					(diag.Reason == ReadyReasonMarkerMissing || diag.Reason == ReadyReasonNoSession) {
					// Never paste blind into a hook-ready harness whose session
					// has not reached SessionStart when session-start stall
					// detection is enabled (ptone/scion#13099).
					res.Outcome = OutcomeNotReadyTimeout
					res.Stage = StageReady
					d := diag
					res.ReadyDiag = &d
					return res
				}
				// verify == "none": preserve legacy blind-paste-on-timeout behavior.
			}
		}

		// 2. Acquire cross-process delivery lock, bounded by the caller's
		// ready/confirm deadlines in addition to ctx so a contended lock cannot
		// outlive the route budget.
		var lockDeadline time.Time
		if pastedAttempts == 0 && !opts.ReadyDeadline.IsZero() {
			lockDeadline = opts.ReadyDeadline
		}
		if !opts.ConfirmDeadline.IsZero() && (lockDeadline.IsZero() || opts.ConfirmDeadline.Before(lockDeadline)) {
			lockDeadline = opts.ConfirmDeadline
		}
		unlock, lockErr := acquireDeliverLock(ctx, lockPath, opts.FileOwnerUID, opts.FileOwnerGID, lockDeadline, now, sleep)
		if lockErr != nil {
			if pastedAttempts > 0 {
				res.Attempts = pastedAttempts
				res.Outcome = OutcomeUnconfirmed
				res.Stage = StageConfirm
				res.Verified = false
				return res
			}
			res.Outcome = OutcomePasteFailed
			res.Stage = StageLock
			res.Err = lockErr
			return res
		}

		// 3. Snapshot confirm counter & busy state before pasting.
		// Preserve attempt 1's baseline across retries so a late confirmation
		// landing between the confirm deadline and the retry is detected
		// before pasting a duplicate.
		var seq0 int64
		var busyBefore bool
		if verifyMode == state.DeliveryVerifyHook && text != "" {
			curSeq, curEv := readPromptEventSeq(promptEventsPath, nonce, spec.VerifyEvents)
			if !haveFirstSeq0 {
				firstSeq0 = curSeq
				haveFirstSeq0 = true
			} else if curSeq > firstSeq0 {
				unlock()
				res.Attempts = attempt - 1
				res.Outcome = OutcomeDelivered
				res.Stage = StageConfirm
				res.Verified = true
				if curEv != "" {
					res.Verify = "hook:" + curEv
				} else {
					res.Verify = "hook"
				}
				return res
			}
			seq0 = firstSeq0
			busyBefore = checkBusy(nonce)
		}

		// 4. Paste and submit. On retry (attempt > 1), downgrade
		// OpInterruptPaste to OpPaste so interrupt keys are sent at most once.
		attemptOp := reqOp
		attemptInterruptKeys := spec.InterruptKeys
		if attempt > 1 && attemptOp == OpInterruptPaste {
			attemptOp = OpPaste
			attemptInterruptKeys = nil
		}
		bufName := opts.BufferName
		if bufName == "" {
			bufName = fmt.Sprintf("scion-del-%d-%d", now().UnixNano(), attempt)
		} else if attempt > 1 {
			bufName = fmt.Sprintf("%s-r%d", bufName, attempt)
		}
		req := Request{
			Op:               attemptOp,
			Text:             text,
			BufferName:       bufName,
			SubmitKeys:       submitKeys,
			ExtraSubmits:     spec.ExtraSubmits,
			ExtraSubmitDelay: spec.ExtraSubmitDelay,
			InterruptKeys:    attemptInterruptKeys,
		}
		deliverErr := Deliver(ctx, opts.Runner, req)
		if deliverErr != nil {
			unlock()
			if pastedAttempts > 0 {
				res.Attempts = pastedAttempts
				res.Outcome = OutcomeUnconfirmed
				res.Stage = StageConfirm
				res.Verified = false
				return res
			}
			res.Outcome = OutcomePasteFailed
			res.Stage = StagePaste
			res.Err = deliverErr
			if pe, ok := deliverErr.(*PartialError); ok {
				res.Stage = pe.Stage
			}
			return res
		}
		pastedAttempts = attempt

		if verifyMode != state.DeliveryVerifyHook || text == "" {
			unlock()
			res.Outcome = OutcomeDelivered
			res.Stage = StageSubmit
			res.Verified = false
			res.Verify = state.DeliveryVerifyNone
			return res
		}

		// When the harness was already busy before paste, do not sleep for
		// VerifyTimeout holding the delivery lock waiting for a turn-start hook
		// that a mid-turn harness will not emit. Return immediately with
		// verify="busy".
		if busyBefore {
			unlock()
			res.Outcome = OutcomeDelivered
			res.Stage = StageConfirm
			res.Verified = false
			res.Verify = "busy"
			return res
		}

		// 5. Confirm via /tmp/scion-prompt-events.
		confirmStart := now()
		confirmDeadline := confirmStart.Add(verifyTimeout)
		if !opts.ConfirmDeadline.IsZero() && opts.ConfirmDeadline.Before(confirmDeadline) {
			confirmDeadline = opts.ConfirmDeadline
		}
		confirmed := false
		confirmedEvent := ""
		for {
			curSeq, curEv := readPromptEventSeq(promptEventsPath, nonce, spec.VerifyEvents)
			if curSeq > seq0 {
				confirmed = true
				confirmedEvent = curEv
				break
			}
			rem := confirmDeadline.Sub(now())
			if rem <= 0 {
				break
			}
			if !sleep(ctx, min(confirmPoll, rem)) {
				break
			}
		}
		totalConfirm += now().Sub(confirmStart)
		res.ConfirmMS = totalConfirm.Milliseconds()

		if confirmed {
			unlock()
			res.Outcome = OutcomeDelivered
			res.Stage = StageConfirm
			res.Verified = true
			if confirmedEvent != "" {
				res.Verify = "hook:" + confirmedEvent
			} else {
				res.Verify = "hook"
			}
			return res
		}

		// 6. Unconfirmed: retry when still idle; otherwise return unconfirmed.
		busyAfter := checkBusy(nonce)
		unlock()

		if ctx.Err() != nil {
			res.Outcome = OutcomeUnconfirmed
			res.Stage = StageConfirm
			res.Verified = false
			return res
		}
		hasConfirmBudget := opts.ConfirmDeadline.IsZero() || opts.ConfirmDeadline.Sub(now()) >= verifyTimeout
		if !busyAfter && attempt < maxAttempts && hasConfirmBudget {
			continue
		}

		res.Outcome = OutcomeUnconfirmed
		res.Stage = StageConfirm
		res.Verified = false
		return res
	}

	res.Outcome = OutcomeUnconfirmed
	res.Stage = StageConfirm
	res.Verified = false
	return res
}

// waitReadyInContainer waits for the harness readiness rule in-container with
// millisecond precision. Returns (ready, nonce, diag), where diag records the
// reason readiness was not met on the final poll before the deadline.
func waitReadyInContainer(
	ctx context.Context,
	runner Runner,
	spec VerifiedSpec,
	verifyMode string,
	hardStop time.Time,
	initRunPath, readyMarkerPath, readyTimedOutPath, lockPath string,
	fileOwnerUID, fileOwnerGID int,
	pollInterval time.Duration,
	now func() time.Time,
	sleep func(context.Context, time.Duration) bool,
) (bool, string, string, ReadyDiag) {
	strategy := spec.ReadyStrategy
	settle := spec.ReadySettle
	timeout := spec.ReadyTimeout

	var paneRE *regexp.Regexp
	var paneDiags []compiledPaneDiag
	if spec.ReadyPanePattern != "" {
		re, err := regexp.Compile(spec.ReadyPanePattern)
		if err != nil {
			return false, "", strategy, ReadyDiag{Reason: ReadyReasonPanePatternInvalid}
		}
		paneRE = re
		for _, d := range spec.ReadyPaneDiagnostics {
			if d.Code == "" || d.Pattern == "" {
				continue
			}
			dre, err := regexp.Compile(d.Pattern)
			if err != nil {
				continue
			}
			paneDiags = append(paneDiags, compiledPaneDiag{
				code:       d.Code,
				re:         dre,
				clear:      d.Clear,
				clearGroup: dre.SubexpIndex("clear"),
			})
		}
	}

	// Read init-run file if present to obtain nonce and any image-side spec.
	nonce := ""
	if raw, ok := ReadRegularFileBounded(initRunPath, maxReadFileBytes); ok {
		if run, parsed := state.ParseInitRunSpec(raw); parsed {
			nonce = run.Nonce
			if strategy == "" {
				strategy = run.Spec.Strategy
			}
			if run.HasSpec {
				if settle <= 0 {
					settle = run.Spec.Settle
				}
				if timeout <= 0 && run.Mode == state.ReadyModeHook {
					timeout = run.Spec.Timeout
				}
			}
		}
	}
	if strategy == "" {
		strategy = state.ReadyStrategyDelay
	}
	def := state.DefaultReadySpec(strategy)
	if settle < 0 {
		settle = def.Settle
	}
	if timeout <= 0 {
		if strategy == state.ReadyStrategyHook {
			timeout = def.Timeout
		} else {
			// Bound delay-strategy session wait by at least settle + 30s so a
			// missing tmux session or unmounted pane doesn't hang forever.
			timeout = settle + 30*time.Second
		}
	}

	// Under verify=none in hook mode, match broker-side WaitRunTimedOut: if an
	// earlier delivery for this init-run nonce already timed out and the ready
	// marker is still absent, do not re-wait the full deadline.
	if verifyMode == state.DeliveryVerifyNone && strategy == state.ReadyStrategyHook && nonce != "" {
		if _, readyNow := readReadyMarkerTime(readyMarkerPath, nonce); !readyNow {
			if rawTO, ok := ReadRegularFileBounded(readyTimedOutPath, maxReadFileBytes); ok {
				if toNonce, parsed := state.ParseReadyMarker(rawTO); parsed && toNonce == nonce {
					return false, nonce, strategy, ReadyDiag{Reason: ReadyReasonMarkerMissing}
				}
			}
		}
	}

	start := now()
	specDeadline := start.Add(timeout)
	deadline := specDeadline
	if !hardStop.IsZero() && hardStop.Before(deadline) {
		deadline = hardStop
	}

	var lastDiag ReadyDiag
	cleared := false
	checkPane := func() (bool, ReadyDiag) {
		matched, captured, err := probePane(ctx, runner, paneRE)
		if matched {
			return true, ReadyDiag{}
		}
		if err != nil {
			return false, ReadyDiag{Reason: ReadyReasonPaneCaptureFailed, Cleared: cleared}
		}
		diag, clearDiag := classifyUnmatchedPane(captured, paneDiags)
		diag.Cleared = cleared
		if clearDiag != nil && !cleared {
			didClear, reDiag, readyAfterRecapture := tryAutoClearPane(
				ctx, runner, paneRE, paneDiags, *clearDiag,
				lockPath, fileOwnerUID, fileOwnerGID,
				deadline, now, sleep,
			)
			if readyAfterRecapture {
				return true, ReadyDiag{}
			}
			if didClear {
				cleared = true
				diag.Cleared = true
			} else if reDiag != nil {
				reDiag.Cleared = cleared
				diag = *reDiag
			}
		}
		return false, diag
	}
	for {
		// Re-read init-run file if we didn't have a nonce yet.
		if nonce == "" {
			if raw, ok := ReadRegularFileBounded(initRunPath, maxReadFileBytes); ok {
				if run, parsed := state.ParseInitRunSpec(raw); parsed {
					nonce = run.Nonce
				}
			}
		}

		sessionCreated, hasSess := probeSessionCreated(ctx, runner)
		if !hasSess {
			lastDiag = ReadyDiag{Reason: ReadyReasonNoSession, Cleared: cleared}
		} else if strategy == state.ReadyStrategyHook {
			if markerAt, ok := readReadyMarkerTime(readyMarkerPath, nonce); ok {
				elapsed := now().Sub(markerAt)
				if elapsed < settle {
					lastDiag = ReadyDiag{Reason: ReadyReasonSettling, Cleared: cleared}
					remSettle := settle - elapsed
					remDeadline := deadline.Sub(now())
					if remDeadline <= 0 {
						return false, nonce, strategy, lastDiag
					}
					if !sleep(ctx, min(remSettle, remDeadline)) {
						return false, nonce, strategy, lastDiag
					}
					continue
				}
				if paneRE == nil {
					return true, nonce, strategy, ReadyDiag{}
				}
				ready, diag := checkPane()
				if ready {
					return true, nonce, strategy, ReadyDiag{}
				}
				lastDiag = diag
			} else {
				lastDiag = ReadyDiag{Reason: ReadyReasonMarkerMissing, Cleared: cleared}
			}
		} else if sessionCreated > 0 {
			// Delay / idle strategy: wait until session_created + settle.
			elapsed := now().Sub(time.Unix(sessionCreated, 0))
			if elapsed >= settle {
				if paneRE == nil {
					return true, nonce, strategy, ReadyDiag{}
				}
				ready, diag := checkPane()
				if ready {
					return true, nonce, strategy, ReadyDiag{}
				}
				lastDiag = diag
			} else {
				lastDiag = ReadyDiag{Reason: ReadyReasonSettling, Cleared: cleared}
				remSettle := settle - elapsed
				remDeadline := deadline.Sub(now())
				if remDeadline <= 0 {
					return false, nonce, strategy, lastDiag
				}
				if !sleep(ctx, min(remSettle, remDeadline)) {
					return false, nonce, strategy, lastDiag
				}
				// Re-check on next iteration.
				continue
			}
		} else {
			lastDiag = ReadyDiag{Reason: ReadyReasonSessionUnknownStart, Cleared: cleared}
		}

		if ctx.Err() != nil {
			return false, nonce, strategy, ReadyDiag{}
		}
		rem := deadline.Sub(now())
		if rem <= 0 {
			// Only record the per-run timeout memo when the harness's own
			// readiness deadline expired (not an earlier caller hard stop).
			if verifyMode == state.DeliveryVerifyNone && strategy == state.ReadyStrategyHook && nonce != "" && readyTimedOutPath != "" && !now().Before(specDeadline) {
				_ = writeFileNoFollow(readyTimedOutPath, []byte(state.FormatReadyMarker(nonce)), 0o644, fileOwnerUID, fileOwnerGID)
			}
			lastDiag.Cleared = cleared
			return false, nonce, strategy, lastDiag
		}
		if !sleep(ctx, min(pollInterval, rem)) {
			lastDiag.Cleared = cleared
			return false, nonce, strategy, lastDiag
		}
	}
}

type compiledPaneDiag struct {
	code       string
	re         *regexp.Regexp
	clear      bool
	clearGroup int
}

// matchClearCandidate checks whether captured ends with a clearable match for d
// and returns the newline count in the named "clear" capture group. It inspects
// the LAST match in captured and rejects it if another horizontal rule, prompt
// line, or more than maxClearTailNonBlankLines non-blank lines follow it, so an
// earlier scrollback quote of an empty composer cannot trigger a clear when the
// active composer at the bottom of the pane contains real text.
func matchClearCandidate(captured string, d compiledPaneDiag) (int, bool) {
	if !d.clear || d.clearGroup < 0 {
		return 0, false
	}
	matches := d.re.FindAllStringSubmatchIndex(captured, -1)
	if len(matches) == 0 {
		return 0, false
	}
	last := matches[len(matches)-1]
	gStart, gEnd := last[2*d.clearGroup], last[2*d.clearGroup+1]
	if gStart < 0 || gEnd <= gStart {
		return 0, false
	}
	clearText := captured[gStart:gEnd]
	if strings.TrimSpace(clearText) != "" {
		return 0, false
	}
	newlines := strings.Count(clearText, "\n")
	if newlines < 1 {
		return 0, false
	}
	after := captured[last[1]:]
	if trailingRuleRE.MatchString(after) || trailingPromptRE.MatchString(after) {
		return 0, false
	}
	if countNonBlankLines(after) > maxClearTailNonBlankLines {
		return 0, false
	}
	return newlines, true
}

func countNonBlankLines(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// classifyUnmatchedPane evaluates harness-declared pane diagnostics in declared
// order after pane_pattern fails to match. The first matching diagnostic wins;
// otherwise it falls back to ReadyReasonPaneUnmatched. Both carry Detail.
// When the winning diagnostic has Clear enabled and passes matchClearCandidate,
// it is also returned as the second value.
func classifyUnmatchedPane(captured string, diags []compiledPaneDiag) (ReadyDiag, *compiledPaneDiag) {
	detail := FormatReadyDetail(captured)
	for i := range diags {
		d := &diags[i]
		if d.clear {
			if _, ok := matchClearCandidate(captured, *d); ok {
				return ReadyDiag{
					Reason: d.code,
					Detail: detail,
				}, d
			}
			continue
		}
		if d.re.MatchString(captured) {
			return ReadyDiag{
				Reason: d.code,
				Detail: detail,
			}, nil
		}
	}
	return ReadyDiag{
		Reason: ReadyReasonPaneUnmatched,
		Detail: detail,
	}, nil
}

// tryAutoClearPane acquires the cross-process delivery lock, re-captures and
// re-verifies the pane under the lock, and sends min(newlines, maxClearBSpace)
// BSpace keys in a single tmux send-keys invocation (design §4.5.2).
// Any change between captures, lock error, or deadline expiry aborts cleanly
// without sending keys.
func tryAutoClearPane(
	ctx context.Context,
	runner Runner,
	paneRE *regexp.Regexp,
	paneDiags []compiledPaneDiag,
	clearDiag compiledPaneDiag,
	lockPath string,
	fileOwnerUID, fileOwnerGID int,
	deadline time.Time,
	now func() time.Time,
	sleep func(context.Context, time.Duration) bool,
) (didClear bool, reDiag *ReadyDiag, ready bool) {
	if runner == nil || ctx.Err() != nil {
		return false, nil, false
	}
	if !deadline.IsZero() && !now().Before(deadline) {
		return false, nil, false
	}
	unlock, err := acquireDeliverLock(ctx, lockPath, fileOwnerUID, fileOwnerGID, deadline, now, sleep)
	if err != nil {
		return false, nil, false
	}
	defer unlock()

	matched, recaptured, err := probePane(ctx, runner, paneRE)
	if matched {
		return false, nil, true
	}
	if err != nil {
		return false, &ReadyDiag{Reason: ReadyReasonPaneCaptureFailed}, false
	}
	newlines, ok := matchClearCandidate(recaptured, clearDiag)
	if !ok {
		d, _ := classifyUnmatchedPane(recaptured, paneDiags)
		return false, &d, false
	}
	if ctx.Err() != nil || (!deadline.IsZero() && !now().Before(deadline)) {
		return false, nil, false
	}

	count := min(newlines, maxClearBSpace)
	argv := make([]string, 0, 4+count)
	argv = append(argv, "tmux", "send-keys", "-t", Target)
	for range count {
		argv = append(argv, "BSpace")
	}
	pctx, cancel := context.WithTimeout(withReadyClearContext(ctx), ReadyProbeTimeout)
	defer cancel()
	_, _ = runner.Run(pctx, argv, nil)
	return true, nil, false
}

func probePane(ctx context.Context, runner Runner, re *regexp.Regexp) (bool, string, error) {
	if runner == nil || re == nil {
		return false, "", nil
	}
	pctx, cancel := context.WithTimeout(ctx, ReadyProbeTimeout)
	defer cancel()
	out, err := runner.Run(pctx, capturePaneArgv, nil)
	if err != nil {
		return false, "", err
	}
	return re.MatchString(out), out, nil
}

func probeSessionCreated(ctx context.Context, runner Runner) (int64, bool) {
	if runner == nil {
		return 0, false
	}
	pctx, cancel := context.WithTimeout(ctx, ReadyProbeTimeout)
	defer cancel()
	if _, err := runner.Run(pctx, hasSessionArgv, nil); err != nil {
		return 0, false
	}
	out, err := runner.Run(pctx, sessionCreatedArgv, nil)
	if err != nil {
		return 0, true
	}
	created, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil || created <= 0 {
		return 0, true
	}
	return created, true
}

// readReadyMarkerTime reads readyMarkerPath (no-follow, regular file) and
// returns its millisecond-precision timestamp when its nonce matches (or when
// expectedNonce is empty). Falls back to file mtime if an older marker omits
// at_ms.
func readReadyMarkerTime(path, expectedNonce string) (time.Time, bool) {
	raw, ok := ReadRegularFileBounded(path, maxReadFileBytes)
	if !ok {
		return time.Time{}, false
	}
	nonce, at, hasTime, parsed := state.ParseReadyMarkerWithTime(raw)
	if !parsed {
		return time.Time{}, false
	}
	if expectedNonce != "" && nonce != expectedNonce {
		return time.Time{}, false
	}
	if hasTime {
		return at, true
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}

// readPromptEventSeq returns the current confirmation sequence number for the
// configured verifyEvents (or overall seq if verifyEvents is empty or event_seq
// is absent) and the most recent event name.
func readPromptEventSeq(path, expectedNonce string, verifyEvents []string) (int64, string) {
	raw, ok := ReadRegularFileBounded(path, maxReadFileBytes)
	if !ok {
		return 0, ""
	}
	var pe state.PromptEvents
	if err := json.Unmarshal([]byte(raw), &pe); err != nil {
		return 0, ""
	}
	if expectedNonce != "" && pe.Nonce != expectedNonce {
		return 0, ""
	}
	if len(verifyEvents) == 0 || len(pe.EventSeq) == 0 {
		return pe.Seq, pe.Event
	}
	var total int64
	matchedEvent := ""
	for _, ev := range verifyEvents {
		if c := pe.EventSeq[ev]; c > 0 {
			total += c
			if pe.Event == ev || matchedEvent == "" {
				matchedEvent = ev
			}
		}
	}
	return total, matchedEvent
}

func agentInfoIsBusy(path string) bool {
	if path == "" {
		return false
	}
	raw, ok := ReadRegularFileBounded(path, 64*1024)
	if !ok {
		return false
	}
	var info struct {
		Activity string `json:"activity"`
	}
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		return false
	}
	switch state.Activity(strings.ToLower(strings.TrimSpace(info.Activity))) {
	case state.ActivityWorking, state.ActivityThinking, state.ActivityExecuting:
		return true
	default:
		return false
	}
}

// promptEventsHookIsBusy reports whether the most recent lifecycle hook in
// HarnessPromptEventsFile for expectedNonce was an active *-start event
// (model-start, tool-start, agent-start) with no subsequent *-end event
// (design §3.3 step 3).
func promptEventsHookIsBusy(path, expectedNonce string) bool {
	if path == "" {
		return false
	}
	raw, ok := ReadRegularFileBounded(path, maxReadFileBytes)
	if !ok {
		return false
	}
	var pe state.PromptEvents
	if err := json.Unmarshal([]byte(raw), &pe); err != nil {
		return false
	}
	if expectedNonce != "" && pe.Nonce != expectedNonce {
		return false
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(pe.LastHook)), "-start")
}

// ResolveSpecOptions parameterizes ResolveVerifiedSpec for both in-container
// callers (`sciontool deliver` and the Conduit `deliver-message` route).
type ResolveSpecOptions struct {
	Getenv   func(string) string
	SpecJSON string // optional --spec-json override (`sciontool deliver`)

	// InitRunPath, when non-empty and SCION_HARNESS_READY is unset, falls back
	// to the image-side ready spec on line 2 of the init-run file.
	InitRunPath string

	// FallbackReady* supply readiness timings when neither SCION_HARNESS_READY
	// nor InitRunPath provides a ready spec (Conduit route request.Ready).
	FallbackReadyStrategy string
	FallbackReadySettle   time.Duration
	FallbackReadyTimeout  time.Duration

	// Request-level overrides (used by the Conduit route, which takes submit,
	// extra-submit, and interrupt keys from DeliverRequest).
	OverrideSubmitKeys  []string
	OverrideExtraSubmit bool
	ExtraSubmits        int
	ExtraSubmitDelay    time.Duration
	InterruptKeys       []string

	// WarnLog, when non-nil, logs malformed env warnings.
	WarnLog func(format string, args ...any)
}

// ResolveVerifiedSpec builds a VerifiedSpec from container environment
// (SCION_HARNESS_READY, SCION_HARNESS_DELIVERY) and caller-specific overrides.
// Shared by `sciontool deliver` and the Conduit deliver-message route so both
// apply identical parsing, defaults, and fallback semantics.
func ResolveVerifiedSpec(opts ResolveSpecOptions) (VerifiedSpec, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if state.HarnessDeliveryDisabled(getenv) || state.IsShellExecContainerEnv(getenv) {
		return VerifiedSpec{Disabled: true}, nil
	}

	var readyStrategy, readyPanePattern string
	var readySettle, readyTimeout time.Duration
	var readyPaneDiagnostics []PaneDiagnostic
	if rawReady := strings.TrimSpace(getenv(state.HarnessReadyEnv)); rawReady != "" {
		if parsed, err := state.ParseReadySpecEnv(rawReady); err == nil {
			readyStrategy = parsed.Strategy
			readySettle = parsed.Settle
			readyTimeout = parsed.Timeout
			readyPanePattern = parsed.PanePattern
			if len(parsed.PaneDiagnostics) > 0 {
				readyPaneDiagnostics = make([]PaneDiagnostic, len(parsed.PaneDiagnostics))
				for i, d := range parsed.PaneDiagnostics {
					readyPaneDiagnostics[i] = PaneDiagnostic{
						Code:    d.Code,
						Pattern: d.Pattern,
						Clear:   d.Clear,
					}
				}
			}
		}
	}
	if readyStrategy == "" && opts.InitRunPath != "" {
		if raw, ok := ReadRegularFileBounded(opts.InitRunPath, 256); ok {
			if run, parsed := state.ParseInitRunSpec(raw); parsed && run.HasSpec {
				readyStrategy = run.Spec.Strategy
				readySettle = run.Spec.Settle
				readyTimeout = run.Spec.Timeout
			}
		}
	}
	if readyStrategy == "" && opts.FallbackReadyStrategy != "" {
		readyStrategy = opts.FallbackReadyStrategy
		readySettle = opts.FallbackReadySettle
		readyTimeout = opts.FallbackReadyTimeout
	}

	submitKeys := []string{"Enter"}
	extraSubmits := 2
	extraSubmitDelay := 300 * time.Millisecond
	verify := state.DeliveryVerifyNone
	var verifyEvents []string
	verifyTimeout := state.DefaultDeliveryVerifyTimeout
	retries := state.DefaultDeliveryRetries
	disabled := false

	if rawDel := strings.TrimSpace(getenv(state.HarnessDeliveryEnv)); rawDel != "" {
		if parsed, err := state.ParseDeliverySpecEnv(rawDel); err == nil {
			disabled = parsed.Disabled
			submitKeys = parsed.SubmitKeys
			extraSubmits = parsed.ExtraSubmits
			extraSubmitDelay = parsed.ExtraSubmitDelay
			verify = parsed.Verify
			verifyEvents = parsed.VerifyEvents
			verifyTimeout = parsed.VerifyTimeout
			retries = parsed.Retries
		} else if opts.WarnLog != nil {
			opts.WarnLog("failed to parse %s, using defaults (verify=none): %v", state.HarnessDeliveryEnv, err)
		}
	}
	if strings.TrimSpace(opts.SpecJSON) != "" {
		parsed, err := state.ParseDeliverySpecEnv(opts.SpecJSON)
		if err != nil {
			return VerifiedSpec{}, fmt.Errorf("parse --spec-json: %w", err)
		}
		disabled = parsed.Disabled
		submitKeys = parsed.SubmitKeys
		extraSubmits = parsed.ExtraSubmits
		extraSubmitDelay = parsed.ExtraSubmitDelay
		verify = parsed.Verify
		verifyEvents = parsed.VerifyEvents
		verifyTimeout = parsed.VerifyTimeout
		retries = parsed.Retries
	}

	if len(opts.OverrideSubmitKeys) > 0 {
		submitKeys = opts.OverrideSubmitKeys
	}
	if opts.OverrideExtraSubmit {
		extraSubmits = opts.ExtraSubmits
		extraSubmitDelay = opts.ExtraSubmitDelay
	}

	return VerifiedSpec{
		ReadyStrategy:        readyStrategy,
		ReadySettle:          readySettle,
		ReadyTimeout:         readyTimeout,
		ReadyPanePattern:     readyPanePattern,
		ReadyPaneDiagnostics: readyPaneDiagnostics,
		Disabled:             disabled,
		SubmitKeys:           submitKeys,
		ExtraSubmits:         extraSubmits,
		ExtraSubmitDelay:     extraSubmitDelay,
		InterruptKeys:        opts.InterruptKeys,
		Verify:               verify,
		VerifyEvents:         verifyEvents,
		VerifyTimeout:        verifyTimeout,
		Retries:              retries,
		StrictHookReadiness:  hubExperimentEnabled(getenv, experimentSessionStartStallDetection),
	}, nil
}
