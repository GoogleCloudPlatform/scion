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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

type diagFakeRunner struct {
	hasSession     bool
	createdAt      string
	createdAtErr   error
	captureOut     string
	captureErr     error
	onCaptureCalls int
	sendKeysCalls  int
}

func (f *diagFakeRunner) Run(_ context.Context, argv []string, _ io.Reader) (string, error) {
	if len(argv) >= 2 && argv[0] == "tmux" {
		switch argv[1] {
		case "has-session":
			if !f.hasSession {
				return "", fmt.Errorf("can't find session: scion")
			}
			return "", nil
		case "display-message":
			if f.createdAtErr != nil {
				return "", f.createdAtErr
			}
			return f.createdAt, nil
		case "capture-pane":
			f.onCaptureCalls++
			if f.captureErr != nil {
				return "", f.captureErr
			}
			return f.captureOut, nil
		case "send-keys":
			f.sendKeysCalls++
			return "", nil
		}
	}
	return "", nil
}

func TestFormatReadyDetail(t *testing.T) {
	t.Run("empty_and_all_blank", func(t *testing.T) {
		if got := FormatReadyDetail(""); got != "" {
			t.Fatalf("empty input = %q, want empty", got)
		}
		if got := FormatReadyDetail("   \n\n  \r\n"); got != "" {
			t.Fatalf("all-blank input = %q, want empty", got)
		}
	})

	t.Run("last_6_lines_internal_blank_and_trailing_blank_trimmed", func(t *testing.T) {
		pane := strings.Join([]string{
			"line0",
			"line1",
			"line2  ",
			"",
			"line4   ",
			"   ",
			"line6",
			"line7  ",
			"",
			"   ",
		}, "\n")
		// After trimming trailing blank lines: line0..line7 (8 lines).
		// Last 6 lines: line2, "", line4, "", line6, line7.
		want := "line2 ⏎ ∅ ⏎ line4 ⏎ ∅ ⏎ line6 ⏎ line7"
		if got := FormatReadyDetail(pane); got != want {
			t.Fatalf("FormatReadyDetail = %q, want %q", got, want)
		}
	})

	t.Run("drops_control_bidi_and_invalid_utf8", func(t *testing.T) {
		// Include ESC, NUL, DEL, C1 CSI (U+009B), bidi RLO (U+202E), LRI (U+2066),
		// LRM (U+200E), line separator (U+2028), and invalid UTF-8 byte 0xff.
		pane := "ok\x1b[31m\x00\x7f\u009bred\u202e\u2066\u200e\u2028\xffend"
		want := "ok[31mredend"
		if got := FormatReadyDetail(pane); got != want {
			t.Fatalf("FormatReadyDetail = %q, want %q", got, want)
		}
	})

	t.Run("caps_at_240_bytes_on_rune_boundary", func(t *testing.T) {
		// Box-drawing character '─' is 3 bytes in UTF-8.
		// 81 * 3 = 243 bytes; cap at 240 must yield 80 runes = 240 bytes.
		pane := strings.Repeat("─", 81)
		got := FormatReadyDetail(pane)
		if len(got) != 240 {
			t.Fatalf("len = %d, want 240", len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("result is not valid UTF-8: %q", got)
		}
		if got != strings.Repeat("─", 80) {
			t.Fatalf("unexpected content: %q", got)
		}

		// Offset by 1 ASCII byte: 1 + 80*3 = 241 bytes; cap must yield 1 + 79*3 = 238 bytes.
		pane2 := "a" + strings.Repeat("─", 80)
		got2 := FormatReadyDetail(pane2)
		if len(got2) != 238 {
			t.Fatalf("offset len = %d, want 238", len(got2))
		}
		if !utf8.ValidString(got2) {
			t.Fatalf("offset result is not valid UTF-8: %q", got2)
		}
		if got2 != "a"+strings.Repeat("─", 79) {
			t.Fatalf("offset unexpected content: %q", got2)
		}
	})
}

func TestDeliverVerified_ReadyDiagGenericCodes(t *testing.T) {
	baseTime := time.Unix(1_700_000_000, 0)

	newOpts := func(t *testing.T, runner Runner, hardStop time.Time) (VerifiedOptions, string, string) {
		t.Helper()
		dir := t.TempDir()
		cur := baseTime
		opts := VerifiedOptions{
			Runner:            runner,
			ReadyDeadline:     hardStop,
			InitRunPath:       filepath.Join(dir, "init-run"),
			ReadyMarkerPath:   filepath.Join(dir, "ready"),
			ReadyTimedOutPath: filepath.Join(dir, "ready-timedout"),
			PromptEventsPath:  filepath.Join(dir, "events"),
			LockPath:          filepath.Join(dir, "deliver.lock"),
			ReadyPollInterval: 100 * time.Millisecond,
			Now:               func() time.Time { return cur },
			Sleep: func(ctx context.Context, d time.Duration) bool {
				if ctx.Err() != nil {
					return false
				}
				cur = cur.Add(d)
				return true
			},
		}
		return opts, opts.InitRunPath, opts.ReadyMarkerPath
	}

	t.Run("no_session", func(t *testing.T) {
		runner := &diagFakeRunner{hasSession: false}
		opts, _, _ := newOpts(t, runner, baseTime.Add(500*time.Millisecond))
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyDelay,
			ReadySettle:   time.Second,
			ReadyTimeout:  5 * time.Second,
			Verify:        state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != ReadyReasonNoSession || res.ReadyDiag.Detail != "" {
			t.Fatalf("got diag=%+v, want reason=%s detail=''", res.ReadyDiag, ReadyReasonNoSession)
		}
	})

	t.Run("session_unknown_start", func(t *testing.T) {
		runner := &diagFakeRunner{hasSession: true, createdAtErr: errors.New("tmux error")}
		opts, _, _ := newOpts(t, runner, baseTime.Add(500*time.Millisecond))
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyDelay,
			ReadySettle:   time.Second,
			ReadyTimeout:  5 * time.Second,
			Verify:        state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != ReadyReasonSessionUnknownStart || res.ReadyDiag.Detail != "" {
			t.Fatalf("got diag=%+v, want reason=%s detail=''", res.ReadyDiag, ReadyReasonSessionUnknownStart)
		}
	})

	t.Run("ready_marker_missing", func(t *testing.T) {
		runner := &diagFakeRunner{hasSession: true, createdAt: fmt.Sprintf("%d\n", baseTime.Unix()-100)}
		opts, initPath, _ := newOpts(t, runner, baseTime.Add(500*time.Millisecond))
		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec("nonce1", api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   time.Second,
			Timeout:  5 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   time.Second,
			ReadyTimeout:  5 * time.Second,
			Verify:        state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != ReadyReasonMarkerMissing || res.ReadyDiag.Detail != "" {
			t.Fatalf("got diag=%+v, want reason=%s detail=''", res.ReadyDiag, ReadyReasonMarkerMissing)
		}
	})

	t.Run("settling_delay_under_hard_stop", func(t *testing.T) {
		// Session created at baseTime - 1s, settle = 8s, hardStop = baseTime + 2s.
		runner := &diagFakeRunner{hasSession: true, createdAt: fmt.Sprintf("%d\n", baseTime.Unix()-1)}
		opts, _, _ := newOpts(t, runner, baseTime.Add(2*time.Second))
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyDelay,
			ReadySettle:   8 * time.Second,
			ReadyTimeout:  30 * time.Second,
			Verify:        state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != ReadyReasonSettling || res.ReadyDiag.Detail != "" {
			t.Fatalf("got diag=%+v, want reason=%s detail=''", res.ReadyDiag, ReadyReasonSettling)
		}
	})

	t.Run("settling_hook_under_hard_stop", func(t *testing.T) {
		runner := &diagFakeRunner{hasSession: true, createdAt: fmt.Sprintf("%d\n", baseTime.Unix()-100)}
		opts, initPath, readyPath := newOpts(t, runner, baseTime.Add(500*time.Millisecond))
		const nonce = "0123456789abcdef0123456789abcdef"
		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   5 * time.Second,
			Timeout:  30 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, baseTime)), 0o644); err != nil {
			t.Fatal(err)
		}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyHook,
			ReadySettle:   5 * time.Second,
			ReadyTimeout:  30 * time.Second,
			Verify:        state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != ReadyReasonSettling || res.ReadyDiag.Detail != "" {
			t.Fatalf("got diag=%+v, want reason=%s detail=''", res.ReadyDiag, ReadyReasonSettling)
		}
	})

	t.Run("pane_capture_failed", func(t *testing.T) {
		runner := &diagFakeRunner{
			hasSession: true,
			createdAt:  fmt.Sprintf("%d\n", baseTime.Unix()-100),
			captureErr: errors.New("pane dead"),
		}
		opts, _, _ := newOpts(t, runner, baseTime.Add(300*time.Millisecond))
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      time.Second,
			ReadyTimeout:     5 * time.Second,
			ReadyPanePattern: `^>$`,
			Verify:           state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != ReadyReasonPaneCaptureFailed || res.ReadyDiag.Detail != "" {
			t.Fatalf("got diag=%+v, want reason=%s detail=''", res.ReadyDiag, ReadyReasonPaneCaptureFailed)
		}
	})

	t.Run("pane_unmatched_populates_detail", func(t *testing.T) {
		runner := &diagFakeRunner{
			hasSession: true,
			createdAt:  fmt.Sprintf("%d\n", baseTime.Unix()-100),
			captureOut: "──────────\n>\n\n──────────\n? for shortcuts\n\n",
		}
		opts, _, _ := newOpts(t, runner, baseTime.Add(300*time.Millisecond))
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      time.Second,
			ReadyTimeout:     5 * time.Second,
			ReadyPanePattern: `(?m)^─{10,}\r?\n>[^\n]*\r?\n─{10,}`,
			Verify:           state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != ReadyReasonPaneUnmatched {
			t.Fatalf("reason = %q, want %s", res.ReadyDiag.Reason, ReadyReasonPaneUnmatched)
		}
		wantDetail := "────────── ⏎ > ⏎ ∅ ⏎ ────────── ⏎ ? for shortcuts"
		if res.ReadyDiag.Detail != wantDetail {
			t.Fatalf("detail = %q, want %q", res.ReadyDiag.Detail, wantDetail)
		}
	})

	t.Run("pane_pattern_invalid", func(t *testing.T) {
		runner := &diagFakeRunner{hasSession: true, createdAt: fmt.Sprintf("%d\n", baseTime.Unix()-100)}
		opts, _, _ := newOpts(t, runner, baseTime.Add(300*time.Millisecond))
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      time.Second,
			ReadyTimeout:     5 * time.Second,
			ReadyPanePattern: `[unclosed`,
			Verify:           state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != ReadyReasonPanePatternInvalid || res.ReadyDiag.Detail != "" {
			t.Fatalf("got diag=%+v, want reason=%s detail=''", res.ReadyDiag, ReadyReasonPanePatternInvalid)
		}
	})

	t.Run("ctx_cancelled_gives_no_diag", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		runner := &diagFakeRunner{hasSession: false}
		opts, _, _ := newOpts(t, runner, baseTime.Add(5*time.Second))
		res := DeliverVerified(ctx, VerifiedSpec{
			ReadyStrategy: state.ReadyStrategyDelay,
			ReadySettle:   time.Second,
			ReadyTimeout:  5 * time.Second,
			Verify:        state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout {
			t.Fatalf("outcome = %q, want %s", res.Outcome, OutcomeNotReadyTimeout)
		}
		if res.ReadyDiag != nil {
			t.Fatalf("expected nil ReadyDiag on ctx.Err(), got %+v", res.ReadyDiag)
		}
		if !errors.Is(res.Err, context.Canceled) {
			t.Fatalf("expected context.Canceled error, got %v", res.Err)
		}
	})
}

func TestResult_ReadyDiagJSON(t *testing.T) {
	// Without ReadyDiag, field is omitted.
	b, err := json.Marshal(Result{V: 1, Outcome: OutcomeDelivered, Stage: StageConfirm})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "ready_diag") {
		t.Fatalf("expected ready_diag omitted when nil, got %s", b)
	}

	// With ReadyDiag, round-trips cleanly.
	in := Result{
		V:       1,
		Outcome: OutcomeNotReadyTimeout,
		Stage:   StageReady,
		ReadyDiag: &ReadyDiag{
			Reason: ReadyReasonPaneUnmatched,
			Detail: "line1 ⏎ ∅",
		},
	}
	b, err = json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out Result
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.ReadyDiag == nil || *out.ReadyDiag != *in.ReadyDiag {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", out.ReadyDiag, in.ReadyDiag)
	}
}

func TestDeliverVerified_PaneDiagnosticsPrecedence(t *testing.T) {
	baseTime := time.Unix(1_700_000_000, 0)

	newOpts := func(t *testing.T, runner Runner, hardStop time.Time) (VerifiedOptions, string, string) {
		t.Helper()
		dir := t.TempDir()
		cur := baseTime
		opts := VerifiedOptions{
			Runner:            runner,
			ReadyDeadline:     hardStop,
			InitRunPath:       filepath.Join(dir, "init-run"),
			ReadyMarkerPath:   filepath.Join(dir, "ready"),
			ReadyTimedOutPath: filepath.Join(dir, "ready-timedout"),
			PromptEventsPath:  filepath.Join(dir, "events"),
			LockPath:          filepath.Join(dir, "deliver.lock"),
			ReadyPollInterval: 100 * time.Millisecond,
			Now:               func() time.Time { return cur },
			Sleep: func(ctx context.Context, d time.Duration) bool {
				if ctx.Err() != nil {
					return false
				}
				cur = cur.Add(d)
				return true
			},
		}
		return opts, opts.InitRunPath, opts.ReadyMarkerPath
	}

	t.Run("pane_pattern_match_wins_over_diagnostics", func(t *testing.T) {
		runner := &diagFakeRunner{
			hasSession: true,
			createdAt:  fmt.Sprintf("%d\n", baseTime.Unix()-100),
			captureOut: "──────────\n> \n──────────\n",
		}
		opts, _, _ := newOpts(t, runner, baseTime.Add(500*time.Millisecond))
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      time.Second,
			ReadyTimeout:     5 * time.Second,
			ReadyPanePattern: `(?m)^─{10,}\r?\n>[^\n]*\r?\n─{10,}`,
			ReadyPaneDiagnostics: []PaneDiagnostic{
				{Code: "catch_all", Pattern: `.*`},
			},
			Verify: state.DeliveryVerifyNone,
		}, "hi", opts)
		if res.Outcome != OutcomeDelivered {
			t.Fatalf("outcome = %q, want %s (pane_pattern match must win over diagnostics)", res.Outcome, OutcomeDelivered)
		}
		if res.ReadyDiag != nil {
			t.Fatalf("expected nil ReadyDiag on ready delivery, got %+v", res.ReadyDiag)
		}
	})

	t.Run("first_matching_diagnostic_wins_in_declared_order", func(t *testing.T) {
		runner := &diagFakeRunner{
			hasSession: true,
			createdAt:  fmt.Sprintf("%d\n", baseTime.Unix()-100),
			captureOut: "──────────\n>\n\n──────────\n? for shortcuts\n",
		}
		opts, _, _ := newOpts(t, runner, baseTime.Add(300*time.Millisecond))
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      time.Second,
			ReadyTimeout:     5 * time.Second,
			ReadyPanePattern: `(?m)^─{10,}\r?\n>[^\n]*\r?\n─{10,}`,
			ReadyPaneDiagnostics: []PaneDiagnostic{
				{Code: "first_code", Pattern: `(?m)^─{10,}\r?\n>(?P<clear>[ \t]*(?:\r?\n[ \t]*)+)\r?\n─{10,}`, Clear: true},
				{Code: "second_code", Pattern: `shortcuts`},
			},
			Verify: state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != "first_code" {
			t.Fatalf("reason = %q, want first_code", res.ReadyDiag.Reason)
		}
		wantDetail := "────────── ⏎ > ⏎ ∅ ⏎ ────────── ⏎ ? for shortcuts"
		if res.ReadyDiag.Detail != wantDetail {
			t.Fatalf("detail = %q, want %q", res.ReadyDiag.Detail, wantDetail)
		}
		// P4 must NOT execute Clear / send-keys.
		if runner.sendKeysCalls != 0 || res.ReadyDiag.Cleared {
			t.Fatalf("P4 must not send keys or set Cleared: sendKeysCalls=%d cleared=%v", runner.sendKeysCalls, res.ReadyDiag.Cleared)
		}
	})

	t.Run("second_diagnostic_matches_when_first_does_not_under_hook_strategy", func(t *testing.T) {
		runner := &diagFakeRunner{
			hasSession: true,
			createdAt:  fmt.Sprintf("%d\n", baseTime.Unix()-100),
			captureOut: "How was your session?\n0: Skip\n",
		}
		opts, initPath, readyPath := newOpts(t, runner, baseTime.Add(300*time.Millisecond))
		const nonce = "0123456789abcdef0123456789abcdef"
		if err := os.WriteFile(initPath, []byte(state.FormatInitRunSpec(nonce, api.ReadySpec{
			Strategy: state.ReadyStrategyHook,
			Settle:   time.Second,
			Timeout:  30 * time.Second,
		})), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(readyPath, []byte(state.FormatReadyMarkerAt(nonce, baseTime.Add(-10*time.Second))), 0o644); err != nil {
			t.Fatal(err)
		}
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyHook,
			ReadySettle:      time.Second,
			ReadyTimeout:     30 * time.Second,
			ReadyPanePattern: `(?m)^─{10,}\r?\n>[^\n]*\r?\n─{10,}`,
			ReadyPaneDiagnostics: []PaneDiagnostic{
				{Code: "composer_extra_lines", Pattern: `(?m)^─{10,}\r?\n>(?P<clear>[ \t]*(?:\r?\n[ \t]*)+)\r?\n─{10,}`},
				{Code: "feedback_survey_prompt", Pattern: `How was your session\?`},
			},
			Verify: state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != "feedback_survey_prompt" {
			t.Fatalf("reason = %q, want feedback_survey_prompt", res.ReadyDiag.Reason)
		}
		if res.ReadyDiag.Detail != "How was your session? ⏎ 0: Skip" {
			t.Fatalf("detail = %q", res.ReadyDiag.Detail)
		}
	})

	t.Run("unmatched_falls_back_to_pane_unmatched_with_detail", func(t *testing.T) {
		runner := &diagFakeRunner{
			hasSession: true,
			createdAt:  fmt.Sprintf("%d\n", baseTime.Unix()-100),
			captureOut: "──────────\n> draft text\n\n──────────\n",
		}
		opts, _, _ := newOpts(t, runner, baseTime.Add(300*time.Millisecond))
		res := DeliverVerified(context.Background(), VerifiedSpec{
			ReadyStrategy:    state.ReadyStrategyDelay,
			ReadySettle:      time.Second,
			ReadyTimeout:     5 * time.Second,
			ReadyPanePattern: `(?m)^─{10,}\r?\n>[^\n]*\r?\n─{10,}`,
			ReadyPaneDiagnostics: []PaneDiagnostic{
				{Code: "composer_extra_lines", Pattern: `(?m)^─{10,}\r?\n>(?P<clear>[ \t]*(?:\r?\n[ \t]*)+)\r?\n─{10,}`},
			},
			Verify: state.DeliveryVerifyHook,
		}, "hi", opts)
		if res.Outcome != OutcomeNotReadyTimeout || res.ReadyDiag == nil {
			t.Fatalf("got outcome=%q diag=%+v", res.Outcome, res.ReadyDiag)
		}
		if res.ReadyDiag.Reason != ReadyReasonPaneUnmatched {
			t.Fatalf("reason = %q, want %s", res.ReadyDiag.Reason, ReadyReasonPaneUnmatched)
		}
		wantDetail := "────────── ⏎ > draft text ⏎ ∅ ⏎ ──────────"
		if res.ReadyDiag.Detail != wantDetail {
			t.Fatalf("detail = %q, want %q", res.ReadyDiag.Detail, wantDetail)
		}
	})
}

func TestResolveVerifiedSpec_CopiesPaneDiagnostics(t *testing.T) {
	rawReady := state.FormatReadySpecEnv(api.ReadySpec{
		Strategy:    state.ReadyStrategyDelay,
		Settle:      8 * time.Second,
		PanePattern: `(?m)^─{10,}\r?\n>[^\n]*\r?\n─{10,}`,
		PaneDiagnostics: []api.PaneDiagnostic{
			{Code: "composer_extra_lines", Pattern: `(?P<clear>\n+)`, Clear: true},
			{Code: "other_diag", Pattern: `blocked`, Clear: false},
		},
	})
	spec, err := ResolveVerifiedSpec(ResolveSpecOptions{
		Getenv: func(k string) string {
			if k == state.HarnessReadyEnv {
				return rawReady
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("ResolveVerifiedSpec: %v", err)
	}
	if len(spec.ReadyPaneDiagnostics) != 2 {
		t.Fatalf("len(ReadyPaneDiagnostics) = %d, want 2", len(spec.ReadyPaneDiagnostics))
	}
	if spec.ReadyPaneDiagnostics[0] != (PaneDiagnostic{Code: "composer_extra_lines", Pattern: `(?P<clear>\n+)`, Clear: true}) {
		t.Fatalf("diag[0] = %+v", spec.ReadyPaneDiagnostics[0])
	}
	if spec.ReadyPaneDiagnostics[1] != (PaneDiagnostic{Code: "other_diag", Pattern: `blocked`, Clear: false}) {
		t.Fatalf("diag[1] = %+v", spec.ReadyPaneDiagnostics[1])
	}
}
