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

package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
)

func TestDeliverCapabilities(t *testing.T) {
	runCaps := func(t *testing.T) string {
		t.Helper()
		prev := deliverCapabilitiesFlag
		prevSpec := deliverSpecJSON
		deliverCapabilitiesFlag = true
		deliverSpecJSON = ""
		t.Cleanup(func() {
			deliverCapabilitiesFlag = prev
			deliverSpecJSON = prevSpec
		})

		var out bytes.Buffer
		deliverCmd.SetOut(&out)
		t.Cleanup(func() { deliverCmd.SetOut(nil) })

		if err := runDeliver(deliverCmd, nil); err != nil {
			t.Fatalf("runDeliver --capabilities: %v", err)
		}
		return strings.TrimSpace(out.String())
	}

	t.Run("default verify none and old broker struct compat", func(t *testing.T) {
		t.Setenv(state.HarnessDeliveryEnv, "")
		t.Setenv(state.HarnessDeliveryDisabledEnv, "")

		raw := runCaps(t)
		var caps deliverCapabilities
		if err := json.Unmarshal([]byte(raw), &caps); err != nil {
			t.Fatalf("unmarshal capabilities %q: %v", raw, err)
		}
		if caps.V != 1 {
			t.Fatalf("caps.V = %d, want 1", caps.V)
		}
		if len(caps.Verify) != 2 || caps.Verify[0] != "none" || caps.Verify[1] != "hook" {
			t.Fatalf("caps.Verify = %v, want [none hook]", caps.Verify)
		}
		if len(caps.Ready) != 3 || caps.Ready[0] != "hook" || caps.Ready[1] != "delay" || caps.Ready[2] != "pane" {
			t.Fatalf("caps.Ready = %v, want [hook delay pane]", caps.Ready)
		}
		if caps.ResolvedVerify != state.DeliveryVerifyNone {
			t.Fatalf("caps.ResolvedVerify = %q, want %q", caps.ResolvedVerify, state.DeliveryVerifyNone)
		}

		// Golden backward-compatibility test: older brokers unmarshaling into
		// the original 3-field struct ignore the additive resolved_verify field.
		var oldBrokerCaps struct {
			V      int      `json:"v"`
			Verify []string `json:"verify"`
			Ready  []string `json:"ready"`
		}
		if err := json.Unmarshal([]byte(raw), &oldBrokerCaps); err != nil {
			t.Fatalf("old broker struct unmarshal %q: %v", raw, err)
		}
		if oldBrokerCaps.V != 1 || len(oldBrokerCaps.Verify) != 2 || len(oldBrokerCaps.Ready) != 3 {
			t.Fatalf("old broker struct mismatch: %+v", oldBrokerCaps)
		}
	})

	t.Run("verify hook from SCION_HARNESS_DELIVERY", func(t *testing.T) {
		t.Setenv(state.HarnessDeliveryDisabledEnv, "")
		t.Setenv(state.HarnessDeliveryEnv, state.FormatDeliverySpecEnv(api.DeliverySpec{
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 10 * time.Second,
			Retries:       1,
		}))

		raw := runCaps(t)
		var caps deliverCapabilities
		if err := json.Unmarshal([]byte(raw), &caps); err != nil {
			t.Fatalf("unmarshal capabilities %q: %v", raw, err)
		}
		if caps.ResolvedVerify != state.DeliveryVerifyHook {
			t.Fatalf("caps.ResolvedVerify = %q, want %q (raw=%s)", caps.ResolvedVerify, state.DeliveryVerifyHook, raw)
		}
	})

	t.Run("disabled omits resolved_verify", func(t *testing.T) {
		t.Setenv(state.HarnessDeliveryDisabledEnv, "1")
		raw := runCaps(t)
		if strings.Contains(raw, "resolved_verify") {
			t.Fatalf("expected resolved_verify to be omitted when disabled, got %q", raw)
		}
	})
}

func TestMarkHarnessReady_IgnoresCompactSessionStart(t *testing.T) {
	dir := t.TempDir()
	origInit := initRunFilePath
	origReady := harnessReadyFilePath
	t.Cleanup(func() {
		initRunFilePath = origInit
		harnessReadyFilePath = origReady
	})

	initRunFilePath = filepath.Join(dir, "init-run")
	harnessReadyFilePath = filepath.Join(dir, "ready")

	if _, err := writeInitRunFile(api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   1500 * time.Millisecond,
		Timeout:  90 * time.Second,
	}); err != nil {
		t.Fatalf("writeInitRunFile: %v", err)
	}

	// Compact SessionStart before any ready marker exists must NOT create one.
	markHarnessReady(&hooks.Event{
		Name: hooks.EventSessionStart,
		Data: hooks.EventData{Source: "compact"},
	})
	if _, err := os.Stat(harnessReadyFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected compact SessionStart (Data.Source) not to write ready marker, stat err=%v", err)
	}

	markHarnessReady(&hooks.Event{
		Name: hooks.EventSessionStart,
		Data: hooks.EventData{Raw: map[string]any{"source": "compact"}},
	})
	if _, err := os.Stat(harnessReadyFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected compact SessionStart (Raw.source) not to write ready marker, stat err=%v", err)
	}

	// Non-compact SessionStart writes the ready marker.
	markHarnessReady(&hooks.Event{
		Name: hooks.EventSessionStart,
		Data: hooks.EventData{Source: "startup"},
	})
	if _, err := os.Stat(harnessReadyFilePath); err != nil {
		t.Fatalf("expected startup SessionStart to write ready marker: %v", err)
	}
}

func TestRecordPromptEventAndMsReadyMarker(t *testing.T) {
	dir := t.TempDir()
	origInit := initRunFilePath
	origReady := harnessReadyFilePath
	origEvents := promptEventsFilePath
	origNow := readyNowFn
	t.Cleanup(func() {
		initRunFilePath = origInit
		harnessReadyFilePath = origReady
		promptEventsFilePath = origEvents
		readyNowFn = origNow
	})

	initRunFilePath = filepath.Join(dir, "init-run")
	harnessReadyFilePath = filepath.Join(dir, "ready")
	promptEventsFilePath = filepath.Join(dir, "prompt-events")

	fixed := time.Unix(1700000100, 900*int64(time.Millisecond))
	readyNowFn = func() time.Time { return fixed }

	nonce, err := writeInitRunFile(api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   1500 * time.Millisecond,
		Timeout:  90 * time.Second,
	})
	if err != nil {
		t.Fatalf("writeInitRunFile: %v", err)
	}

	// markHarnessReady writes a two-line marker: line 1 byte-identical
	// "nonce=HEX" for older brokers (which read head -n 1 and require a single
	// field), line 2 "at_ms=MS" for millisecond settle.
	markHarnessReady(&hooks.Event{Name: hooks.EventSessionStart})
	rawMarker, err := os.ReadFile(harnessReadyFilePath)
	if err != nil {
		t.Fatalf("read ready marker: %v", err)
	}
	// Golden backward-compat check: apply the base one-field rule on line 1.
	line1 := string(bytes.Split(rawMarker, []byte("\n"))[0])
	if line1 != "nonce="+nonce {
		t.Fatalf("line 1 of ready marker = %q, want %q (must stay single-field for old brokers)", line1, "nonce="+nonce)
	}
	if fields := bytes.Fields([]byte(line1)); len(fields) != 1 {
		t.Fatalf("line 1 must have exactly 1 field for old-broker ParseReadyMarker compat, got %d (%q)", len(fields), line1)
	}
	gotAt, ok := harnessReadyMarkerTime(nonce)
	if !ok {
		t.Fatal("harnessReadyMarkerTime returned ok=false on two-line marker")
	}
	if gotAt.UnixMilli() != fixed.UnixMilli() {
		t.Fatalf("marker time = %d, want %d", gotAt.UnixMilli(), fixed.UnixMilli())
	}

	// Verify new readers also accept a legacy one-line marker (falling back to mtime).
	oneLinePath := filepath.Join(dir, "ready-oneline")
	if err := os.WriteFile(oneLinePath, []byte(state.FormatReadyMarker(nonce)), 0o644); err != nil {
		t.Fatal(err)
	}
	gotNonce, _, hasTime, ok := state.ParseReadyMarkerWithTime(state.FormatReadyMarker(nonce))
	if !ok || gotNonce != nonce || hasTime {
		t.Fatalf("ParseReadyMarkerWithTime(one-line) = (%q, _, %v, %v), want (%q, _, false, true)", gotNonce, hasTime, ok, nonce)
	}
	savedReady := harnessReadyFilePath
	harnessReadyFilePath = oneLinePath
	if _, ok := harnessReadyMarkerTime(nonce); !ok {
		t.Fatal("harnessReadyMarkerTime failed on legacy one-line marker")
	}
	harnessReadyFilePath = savedReady

	// recordPromptEvent ignores non-prompt/model-start events.
	recordPromptEvent(&hooks.Event{Name: hooks.EventSessionStart})
	if _, err := os.Stat(promptEventsFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected no prompt-events file for session-start, err=%v", err)
	}

	// prompt-submit increments seq to 1.
	recordPromptEvent(&hooks.Event{Name: hooks.EventPromptSubmit})
	raw, err := os.ReadFile(promptEventsFilePath)
	if err != nil {
		t.Fatalf("read prompt-events: %v", err)
	}
	var pe state.PromptEvents
	if err := json.Unmarshal(raw, &pe); err != nil {
		t.Fatalf("unmarshal prompt-events: %v", err)
	}
	if pe.Nonce != nonce || pe.Seq != 1 || pe.AtMS != fixed.UnixMilli() || pe.Event != hooks.EventPromptSubmit || pe.EventSeq[hooks.EventPromptSubmit] != 1 {
		t.Fatalf("unexpected prompt-events after prompt-submit: %+v", pe)
	}

	// model-start increments seq to 2 and tracks per-event counts.
	fixed = fixed.Add(250 * time.Millisecond)
	recordPromptEvent(&hooks.Event{Name: hooks.EventModelStart})
	raw, err = os.ReadFile(promptEventsFilePath)
	if err != nil {
		t.Fatalf("read prompt-events: %v", err)
	}
	if err := json.Unmarshal(raw, &pe); err != nil {
		t.Fatalf("unmarshal prompt-events: %v", err)
	}
	if pe.Seq != 2 || pe.AtMS != fixed.UnixMilli() || pe.EventSeq[hooks.EventModelStart] != 1 || pe.EventSeq[hooks.EventPromptSubmit] != 1 {
		t.Fatalf("unexpected prompt-events after model-start: %+v", pe)
	}

	// model-start with invocationNum >= 1 (post-tool continuation) must NOT advance seq.
	recordPromptEvent(&hooks.Event{
		Name: hooks.EventModelStart,
		Data: hooks.EventData{Raw: map[string]any{"invocationNum": float64(1)}},
	})
	raw, err = os.ReadFile(promptEventsFilePath)
	if err != nil {
		t.Fatalf("read prompt-events after continuation: %v", err)
	}
	if err := json.Unmarshal(raw, &pe); err != nil {
		t.Fatalf("unmarshal prompt-events: %v", err)
	}
	if pe.Seq != 2 {
		t.Fatalf("continuation model-start (invocationNum=1) must not advance seq; got %d, want 2", pe.Seq)
	}

	// SessionStart with source=compact must not write or reset readiness marker.
	_ = os.Remove(harnessReadyFilePath)
	markHarnessReady(&hooks.Event{
		Name: hooks.EventSessionStart,
		Data: hooks.EventData{Source: "compact"},
	})
	if _, err := os.Stat(harnessReadyFilePath); !os.IsNotExist(err) {
		t.Fatalf("SessionStart source=compact must not write ready marker, err=%v", err)
	}

	// New init run removes stale prompt-events file.
	if _, err := writeInitRunFile(api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: time.Second}); err != nil {
		t.Fatalf("second writeInitRunFile: %v", err)
	}
	if _, err := os.Stat(promptEventsFilePath); !os.IsNotExist(err) {
		t.Fatalf("expected stale prompt-events file to be removed on new init run, err=%v", err)
	}
}

func TestResolveDeliverVerifiedSpec(t *testing.T) {
	readyRaw := state.FormatReadySpecEnv(api.ReadySpec{
		Strategy: state.ReadyStrategyHook,
		Settle:   1500 * time.Millisecond,
		Timeout:  5 * time.Minute,
	})
	deliveryRaw := state.FormatDeliverySpecEnv(api.DeliverySpec{
		SubmitKeys:       []string{"Enter"},
		ExtraSubmits:     2,
		ExtraSubmitDelay: 300 * time.Millisecond,
		Verify:           state.DeliveryVerifyHook,
		VerifyEvents:     []string{state.DeliveryVerifyEventPromptSubmit},
		VerifyTimeout:    15 * time.Second,
		Retries:          2,
	})
	env := map[string]string{
		state.HarnessReadyEnv:    readyRaw,
		state.HarnessDeliveryEnv: deliveryRaw,
	}
	getenv := func(k string) string { return env[k] }

	spec, err := resolveDeliverVerifiedSpec(getenv, "", []string{"Escape", "C-c"})
	if err != nil {
		t.Fatalf("resolveDeliverVerifiedSpec: %v", err)
	}
	if spec.ReadyStrategy != state.ReadyStrategyHook || spec.ReadySettle != 1500*time.Millisecond || spec.ReadyTimeout != 5*time.Minute {
		t.Fatalf("unexpected ready fields: %+v", spec)
	}
	if spec.Verify != state.DeliveryVerifyHook || len(spec.VerifyEvents) != 1 || spec.VerifyEvents[0] != state.DeliveryVerifyEventPromptSubmit || spec.VerifyTimeout != 15*time.Second || spec.Retries != 2 {
		t.Fatalf("unexpected verify fields: %+v", spec)
	}
	if len(spec.InterruptKeys) != 2 || spec.InterruptKeys[0] != "Escape" || spec.InterruptKeys[1] != "C-c" {
		t.Fatalf("unexpected InterruptKeys: %v", spec.InterruptKeys)
	}

	// --spec-json overrides SCION_HARNESS_DELIVERY.
	overrideJSON := state.FormatDeliverySpecEnv(api.DeliverySpec{
		SubmitKeys:    []string{"C-m"},
		Verify:        state.DeliveryVerifyNone,
		VerifyTimeout: 5 * time.Second,
		Retries:       0,
	})
	specOverride, err := resolveDeliverVerifiedSpec(getenv, overrideJSON, nil)
	if err != nil {
		t.Fatalf("resolveDeliverVerifiedSpec(--spec-json): %v", err)
	}
	if specOverride.Verify != state.DeliveryVerifyNone || len(specOverride.SubmitKeys) != 1 || specOverride.SubmitKeys[0] != "C-m" {
		t.Fatalf("expected --spec-json override, got %+v", specOverride)
	}

	// Disabled env returns Disabled=true.
	envDisabled := map[string]string{state.HarnessDeliveryDisabledEnv: "1"}
	specDis, err := resolveDeliverVerifiedSpec(func(k string) string { return envDisabled[k] }, "", nil)
	if err != nil || !specDis.Disabled {
		t.Fatalf("expected Disabled=true, got %+v (err=%v)", specDis, err)
	}
}

type fakeDeliverCmdRunner struct {
	pasteCount int
	onPaste    func()
}

func (f *fakeDeliverCmdRunner) Run(_ context.Context, argv []string, stdin io.Reader) (string, error) {
	if stdin != nil {
		_, _ = io.ReadAll(stdin)
	}
	if len(argv) >= 2 && argv[0] == "tmux" {
		switch argv[1] {
		case "display-message":
			return "1700000000\n", nil
		case "paste-buffer":
			f.pasteCount++
			if f.onPaste != nil {
				f.onPaste()
			}
		}
	}
	return "", nil
}

func TestRunDeliver_DerivedDeadlineAllowsLongReadyTimeouts(t *testing.T) {
	setup := func(t *testing.T, readySpec api.ReadySpec, delSpec api.DeliverySpec) (dir, initPath, readyPath, timedOutPath, eventsPath, lockPath string) {
		t.Helper()
		dir = t.TempDir()
		initPath = filepath.Join(dir, "init-run")
		readyPath = filepath.Join(dir, "ready")
		timedOutPath = filepath.Join(dir, "timedout")
		eventsPath = filepath.Join(dir, "events")
		lockPath = filepath.Join(dir, "deliver.lock")

		origInit, origReady, origTO, origEv := initRunFilePath, harnessReadyFilePath, readyTimedOutFilePath, promptEventsFilePath
		origRunner, origNow, origSleep, origLock, origBusy := deliverRunnerFn, deliverNowFn, deliverSleepFn, deliverLockPath, deliverIsBusyFn
		origCaps, origDeadline, origSpecJSON, origInt, origNoWait := deliverCapabilitiesFlag, deliverDeadline, deliverSpecJSON, deliverInterrupt, deliverNoReadyWait
		t.Cleanup(func() {
			initRunFilePath, harnessReadyFilePath, readyTimedOutFilePath, promptEventsFilePath = origInit, origReady, origTO, origEv
			deliverRunnerFn, deliverNowFn, deliverSleepFn, deliverLockPath, deliverIsBusyFn = origRunner, origNow, origSleep, origLock, origBusy
			deliverCapabilitiesFlag, deliverDeadline, deliverSpecJSON, deliverInterrupt, deliverNoReadyWait = origCaps, origDeadline, origSpecJSON, origInt, origNoWait
			deliverCmd.SetIn(nil)
			deliverCmd.SetOut(nil)
		})

		initRunFilePath = initPath
		harnessReadyFilePath = readyPath
		readyTimedOutFilePath = timedOutPath
		promptEventsFilePath = eventsPath
		deliverLockPath = lockPath
		deliverCapabilitiesFlag = false
		deliverDeadline = 0 // no --deadline flag passed
		deliverSpecJSON = ""
		deliverInterrupt = false
		deliverNoReadyWait = false
		deliverIsBusyFn = func() bool { return false }

		t.Setenv(state.HarnessReadyEnv, state.FormatReadySpecEnv(readySpec))
		t.Setenv(state.HarnessDeliveryEnv, state.FormatDeliverySpecEnv(delSpec))
		t.Setenv(state.HarnessDeliveryDisabledEnv, "")
		return
	}

	t.Run("verify none with 5m ready timeout pastes after 5m", func(t *testing.T) {
		readySpec := api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: time.Second, Timeout: 5 * time.Minute}
		delSpec := api.DeliverySpec{SubmitKeys: []string{"Enter"}, Verify: state.DeliveryVerifyNone}
		_, initPath, _, _, _, _ := setup(t, readySpec, delSpec)

		if _, err := writeInitRunFile(readySpec); err != nil {
			t.Fatal(err)
		}

		// Confirm derived deadline exceeds the 5m ready timeout (would fail under old 120s fixed default).
		spec, err := resolveDeliverVerifiedSpec(os.Getenv, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		derived := computeDefaultDeliverDeadline(spec, initPath)
		if derived <= 5*time.Minute {
			t.Fatalf("derived deadline = %v, want > 5m", derived)
		}

		// Drive runDeliver with fake clock bounded by the REAL context deadline
		// attached by runDeliver, so reverting runDeliver to a fixed 120s
		// deadline trips the deadline check and fails this test.
		start := time.Unix(1700000000, 0)
		cur := start
		wallStart := time.Now()
		var gotCtxBudget time.Duration
		runner := &fakeDeliverCmdRunner{}
		deliverRunnerFn = func() tmuxdeliver.Runner { return runner }
		deliverNowFn = func() time.Time { return cur }
		deliverSleepFn = func(ctx context.Context, d time.Duration) bool {
			if ctx.Err() != nil {
				return false
			}
			dl, ok := ctx.Deadline()
			if !ok {
				t.Errorf("expected runDeliver to attach a context deadline")
				return false
			}
			budget := dl.Sub(wallStart)
			if gotCtxBudget == 0 {
				gotCtxBudget = budget
			}
			cur = cur.Add(d)
			return cur.Sub(start) <= budget
		}

		var out bytes.Buffer
		deliverCmd.SetContext(context.Background())
		deliverCmd.SetIn(strings.NewReader("hello long timeout"))
		deliverCmd.SetOut(&out)
		if err := runDeliver(deliverCmd, nil); err != nil {
			t.Fatalf("runDeliver: %v", err)
		}
		if gotCtxBudget <= 5*time.Minute {
			t.Fatalf("actual runDeliver context deadline budget = %v, want > 5m", gotCtxBudget)
		}

		var res tmuxdeliver.Result
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &res); err != nil {
			t.Fatalf("unmarshal stdout %q: %v", out.String(), err)
		}
		if res.Outcome != tmuxdeliver.OutcomeDelivered || res.Verify != state.DeliveryVerifyNone {
			t.Fatalf("expected delivered/verify:none after 5m timeout, got %+v", res)
		}
		if runner.pasteCount != 1 {
			t.Fatalf("expected exactly 1 paste after 5m timeout, got %d", runner.pasteCount)
		}
		if res.ReadyMS < (5 * time.Minute).Milliseconds() {
			t.Fatalf("expected ReadyMS >= 300000, got %d", res.ReadyMS)
		}
	})

	t.Run("verify hook with 3m ready timeout confirms when marker arrives at 2m30s", func(t *testing.T) {
		readySpec := api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: time.Second, Timeout: 3 * time.Minute}
		delSpec := api.DeliverySpec{
			SubmitKeys:    []string{"Enter"},
			Verify:        state.DeliveryVerifyHook,
			VerifyEvents:  []string{state.DeliveryVerifyEventPromptSubmit},
			VerifyTimeout: 10 * time.Second,
			Retries:       1,
		}
		_, initPath, readyPath, _, eventsPath, _ := setup(t, readySpec, delSpec)

		nonce, err := writeInitRunFile(readySpec)
		if err != nil {
			t.Fatal(err)
		}

		spec, err := resolveDeliverVerifiedSpec(os.Getenv, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		derived := computeDefaultDeliverDeadline(spec, initPath)
		if derived <= 3*time.Minute+20*time.Second {
			t.Fatalf("derived deadline = %v, want > 3m20s", derived)
		}

		start := time.Unix(1700000000, 0)
		cur := start
		wallStart := time.Now()
		var gotCtxBudget time.Duration
		markerWritten := false
		runner := &fakeDeliverCmdRunner{
			onPaste: func() {
				b, _ := json.Marshal(state.PromptEvents{
					Nonce:    nonce,
					Seq:      1,
					AtMS:     cur.UnixMilli(),
					Event:    state.DeliveryVerifyEventPromptSubmit,
					EventSeq: map[string]int64{state.DeliveryVerifyEventPromptSubmit: 1},
				})
				_ = os.WriteFile(eventsPath, b, 0o644)
			},
		}
		deliverRunnerFn = func() tmuxdeliver.Runner { return runner }
		deliverNowFn = func() time.Time { return cur }
		deliverSleepFn = func(ctx context.Context, d time.Duration) bool {
			if ctx.Err() != nil {
				return false
			}
			dl, ok := ctx.Deadline()
			if !ok {
				t.Errorf("expected runDeliver to attach a context deadline")
				return false
			}
			budget := dl.Sub(wallStart)
			if gotCtxBudget == 0 {
				gotCtxBudget = budget
			}
			cur = cur.Add(d)
			if !markerWritten && cur.Sub(start) >= 150*time.Second {
				markerWritten = true
				_ = os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, cur)), 0o644)
			}
			return cur.Sub(start) <= budget
		}

		var out bytes.Buffer
		deliverCmd.SetContext(context.Background())
		deliverCmd.SetIn(strings.NewReader("hello hook 3m"))
		deliverCmd.SetOut(&out)
		if err := runDeliver(deliverCmd, nil); err != nil {
			t.Fatalf("runDeliver: %v", err)
		}
		if gotCtxBudget <= 3*time.Minute+20*time.Second {
			t.Fatalf("actual runDeliver context deadline budget = %v, want > 3m20s", gotCtxBudget)
		}

		var res tmuxdeliver.Result
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &res); err != nil {
			t.Fatalf("unmarshal stdout %q: %v", out.String(), err)
		}
		if res.Outcome != tmuxdeliver.OutcomeDelivered || !res.Verified || res.Verify != "hook:prompt-submit" {
			t.Fatalf("expected verified hook:prompt-submit delivery, got %+v", res)
		}
		if runner.pasteCount != 1 {
			t.Fatalf("expected 1 paste, got %d", runner.pasteCount)
		}
	})

	t.Run("stdin exceeding 2 MiB is rejected", func(t *testing.T) {
		setup(t, api.ReadySpec{Strategy: state.ReadyStrategyDelay}, api.DeliverySpec{Verify: state.DeliveryVerifyNone})
		deliverCmd.SetContext(context.Background())
		deliverCmd.SetIn(bytes.NewReader(make([]byte, maxDeliverStdinBytes+1)))
		deliverCmd.SetOut(io.Discard)
		if err := runDeliver(deliverCmd, nil); err == nil || !strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("expected stdin size limit error, got %v", err)
		}
	})

	t.Run("computeDefaultDeliverDeadline ignores symlink init-run file", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real-init-run")
		content := state.FormatInitRunSpec("abcdef0123456789", api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   time.Second,
			Timeout:  8 * time.Minute,
		})
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "symlink-init-run")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		// Regular file yields > 8m; symlink must be ignored and yield default floor (120s).
		if got := computeDefaultDeliverDeadline(tmuxdeliver.VerifiedSpec{}, target); got <= 8*time.Minute {
			t.Fatalf("regular init-run file deadline = %v, want > 8m", got)
		}
		if got := computeDefaultDeliverDeadline(tmuxdeliver.VerifiedSpec{}, link); got != defaultDeliverDeadline {
			t.Fatalf("symlink init-run file deadline = %v, want %v", got, defaultDeliverDeadline)
		}
	})
}
