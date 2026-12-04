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
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
)

func TestDetectDegenerateOutput_PositiveCases(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		pane        string
		wantContain string
	}{
		{
			name:        "antigravity end_of_image unspaced loop with TUI chrome",
			pane:        "────────────────────────────\n\x1b[32mThinking...\x1b[0m\n" + strings.Repeat("<end_of_image>", 20) + "\n────────────────────────────\n",
			wantContain: "<end_of_image>",
		},
		{
			name:        "antigravity end_of_image spaced loop",
			pane:        "Reading files...\n" + strings.Repeat("<end_of_image> ", 16),
			wantContain: "<end_of_image>",
		},
		{
			name:        "sentinel pipe token loop",
			pane:        strings.Repeat("<|endoftext|>", 15),
			wantContain: "<|endoftext|>",
		},
		{
			name:        "general single-word consecutive loop",
			pane:        "Assistant output:\n" + strings.Repeat("continue ", 30),
			wantContain: "continue",
		},
		{
			name:        "general multi-word phrase cycle loop",
			pane:        strings.Repeat("let me check that ", 28),
			wantContain: "let me check that",
		},
		{
			name:        "unspaced repeated substring loop",
			pane:        strings.Repeat("foobaz", 30),
			wantContain: "foobaz",
		},
		{
			name: "dominant single token low entropy",
			pane: func() string {
				var b strings.Builder
				for i := 0; i < 45; i++ {
					b.WriteString("broken ")
					if i%10 == 0 {
						b.WriteString("now ")
					}
				}
				return b.String()
			}(),
			wantContain: "broken",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason, fp, ok := detectDegenerateOutput(tc.pane)
			if !ok {
				t.Fatalf("detectDegenerateOutput() = false, want true")
			}
			if fp == "" {
				t.Fatalf("expected non-empty fingerprint")
			}
			if !strings.HasPrefix(reason, "degenerate output: ") {
				t.Fatalf("reason = %q, want prefix %q", reason, "degenerate output: ")
			}
			if !strings.Contains(reason, tc.wantContain) {
				t.Fatalf("reason = %q, want substring %q", reason, tc.wantContain)
			}
		})
	}
}

func TestDetectDegenerateOutput_NoFalsePositives(t *testing.T) {
	t.Parallel()

	var logLines strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&logLines, "2026-12-04T00:00:%02dZ INFO worker=%d req=abc-%03d status=200 latency=%dms path=/api/v1/agents/%d\n",
			i%60, i%4, i, 10+i, i)
	}

	var testRunLines strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&testRunLines, "=== RUN   TestHandlerCase_%02d\n--- PASS: TestHandlerCase_%02d (0.%02ds)\n", i, i, i%99)
	}
	testRunLines.WriteString("PASS\nok  \tgithub.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks\t1.234s\n")

	var progressLines strings.Builder
	spinners := []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧"}
	for i := 0; i < 40; i++ {
		pct := (i + 1) * 2
		bars := strings.Repeat("=", i/2) + ">" + strings.Repeat(" ", 20-i/2)
		fmt.Fprintf(&progressLines, "%s Receiving objects: %3d%% [%s] (%d/40)\n", spinners[i%len(spinners)], pct, bars, i+1)
	}

	var tableLines strings.Builder
	tableLines.WriteString("| Agent | Phase | Activity | Harness | Updated |\n")
	tableLines.WriteString("|---|---|---|---|---|\n")
	for i := 0; i < 35; i++ {
		fmt.Fprintf(&tableLines, "| agent-%02d | running | working | antigravity | %ds ago |\n", i, i*3)
	}

	codeCitingToken := `
// Regression test for ptone/scion#8368:
// Antigravity can emit repeated <end_of_image> tokens when a turn collapses.
func TestExample() {
	sample := "<end_of_image> <end_of_image> <end_of_image>"
	if !strings.Contains(sample, "<end_of_image>") {
		t.Fatal("missing token")
	}
}
`

	cases := []struct {
		name string
		pane string
	}{
		{name: "empty pane", pane: ""},
		{name: "decorative box chrome only", pane: strings.Repeat("────────────────────────────\n", 40)},
		{name: "structured application logs", pane: logLines.String()},
		{name: "go test run output", pane: testRunLines.String()},
		{name: "progress bars and spinners", pane: progressLines.String()},
		{name: "markdown table", pane: tableLines.String()},
		{name: "code and comments mentioning end_of_image", pane: codeCitingToken},
		{name: "128-char zero hex digest", pane: "expected digest: " + strings.Repeat("0", 128) + "\nactual digest:   abcdef123456\n"},
		{name: "104-char base64 zero-buffer block", pane: "payload: " + strings.Repeat("A", 104) + "=="},
		{name: "single-character repeated test fixture", pane: "fixture: " + strings.Repeat("a", 128) + "\n"},
		{
			name: "user-pasted unspaced repeat embedded in normal output",
			pane: logLines.String() + "\nfixture: " + strings.Repeat("foobaz", 30) + "\n",
		},
		{name: "bare HTML wbr tags spaced", pane: strings.Repeat("<wbr> ", 15)},
		{name: "bare HTML wbr tags unspaced", pane: strings.Repeat("<wbr>", 15)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if reason, _, ok := detectDegenerateOutput(tc.pane); ok {
				t.Fatalf("detectDegenerateOutput() false positive: reason=%q", reason)
			}
		})
	}
}

func TestDetectSpecialTokenLoop_ExcludesBareHTMLTags(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		in   string
		want bool
	}{
		{"bare HTML wbr", strings.Repeat("<wbr>", 20), false},
		{"bare HTML div", strings.Repeat("<div>", 20), false},
		{"too short underscore tag", strings.Repeat("<a_>", 20), false},
		{"underscores only", strings.Repeat("<___>", 20), false},
		{"antigravity end_of_image", strings.Repeat("<end_of_image>", 15), true},
		{"piped sentinel endoftext", strings.Repeat("<|endoftext|>", 15), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, got := detectSpecialTokenLoop(tc.in)
			if got != tc.want {
				t.Fatalf("detectSpecialTokenLoop(%q) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestRunDegenerateOutputWatchdog_ConsecutiveTicksAndDedup(t *testing.T) {
	t.Parallel()

	ticks := make(chan time.Time, 10)
	var (
		mu       sync.Mutex
		activity = state.ActivityThinking
		liveWork = false
		pane     = strings.Repeat("<end_of_image>", 20)
		localAct state.Activity
		localMsg string
		hubCalls int
		hubAct   state.Activity
		hubMsg   string
	)
	reportedCh := make(chan struct{}, 4)
	paneReadCh := make(chan struct{}, 16)

	cfg := harnessWatchdogConfig{
		NewTicker: func(time.Duration) (<-chan time.Time, func()) {
			return ticks, func() {}
		},
		LocalActivity: func() state.Activity {
			mu.Lock()
			defer mu.Unlock()
			return activity
		},
		LiveWork: func() bool {
			mu.Lock()
			defer mu.Unlock()
			return liveWork
		},
		PaneSnapshot: func(context.Context) string {
			mu.Lock()
			p := pane
			mu.Unlock()
			select {
			case paneReadCh <- struct{}{}:
			default:
			}
			return p
		},
		SetHarnessFailure: func(act state.Activity, reason string, allow func(state.Activity) bool) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			if !allow(activity) {
				return false, nil
			}
			activity = act
			localAct = act
			localMsg = reason
			return true, nil
		},
		ReportFailure: func(_ context.Context, act state.Activity, reason string) error {
			mu.Lock()
			hubCalls++
			hubAct = act
			hubMsg = reason
			mu.Unlock()
			reportedCh <- struct{}{}
			return nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDegenerateOutputWatchdog(ctx, cfg)
	}()

	waitPaneRead := func() {
		t.Helper()
		select {
		case <-paneReadCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for watchdog pane snapshot")
		}
	}

	// Tick 1: first match should not fire yet (needs 2 consecutive ticks).
	ticks <- time.Now()
	waitPaneRead()
	select {
	case <-reportedCh:
		t.Fatalf("fired on first matching tick; want confirmation on 2nd tick")
	case <-time.After(30 * time.Millisecond):
	}

	// Tick 2: second consecutive match fires degenerate_output.
	ticks <- time.Now()
	waitPaneRead()
	select {
	case <-reportedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for degenerate_output report")
	}

	mu.Lock()
	if localAct != state.ActivityDegenerateOutput || hubAct != state.ActivityDegenerateOutput {
		t.Fatalf("activities = (%q, %q), want %q", localAct, hubAct, state.ActivityDegenerateOutput)
	}
	if !strings.Contains(localMsg, "<end_of_image>") || hubMsg != localMsg {
		t.Fatalf("messages = (%q, %q), want matching <end_of_image> reason", localMsg, hubMsg)
	}
	if hubCalls != 1 {
		t.Fatalf("hubCalls = %d, want 1", hubCalls)
	}

	// Simulate recovery to working while the same stale pane tail is still visible:
	// stale-tail dedup must prevent re-firing on the same fingerprint, even across
	// a transient empty capture.
	activity = state.ActivityWorking
	mu.Unlock()

	ticks <- time.Now()
	waitPaneRead()
	ticks <- time.Now()
	waitPaneRead()
	select {
	case <-reportedCh:
		t.Fatalf("re-fired on identical stale pane fingerprint")
	case <-time.After(40 * time.Millisecond):
	}

	mu.Lock()
	pane = ""
	mu.Unlock()
	ticks <- time.Now()
	waitPaneRead()
	mu.Lock()
	pane = strings.Repeat("<end_of_image>", 20)
	mu.Unlock()
	ticks <- time.Now()
	waitPaneRead()
	ticks <- time.Now()
	waitPaneRead()
	select {
	case <-reportedCh:
		t.Fatalf("transient empty capture must not reset stale-tail dedup")
	case <-time.After(40 * time.Millisecond):
	}

	// Once normal non-empty output replaces the pane tail, stale-tail dedup
	// resets so a subsequent collapse into the exact same saturated tail
	// fingerprint fires again after 2 ticks.
	mu.Lock()
	pane = "Normal progress: compiled package successfully.\n"
	mu.Unlock()
	ticks <- time.Now()
	waitPaneRead()

	mu.Lock()
	pane = strings.Repeat("<end_of_image>", 20)
	mu.Unlock()
	ticks <- time.Now()
	waitPaneRead()
	ticks <- time.Now()
	waitPaneRead()
	select {
	case <-reportedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for re-fire after normal output followed by identical collapse")
	}

	// New distinct degenerate burst on the pane should also fire again after 2 ticks.
	mu.Lock()
	activity = state.ActivityThinking
	pane = "New turn:\n" + strings.Repeat("<end_of_image>", 25)
	mu.Unlock()

	ticks <- time.Now()
	waitPaneRead()
	ticks <- time.Now()
	waitPaneRead()
	select {
	case <-reportedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for third degenerate_output report on new burst")
	}

	cancel()
	<-done
}

func TestRunDegenerateOutputWatchdog_GatedByActivityAndLiveWork(t *testing.T) {
	t.Parallel()

	ticks := make(chan time.Time, 10)
	var (
		mu       sync.Mutex
		activity = state.ActivityExecuting
		liveWork = false
		fired    int
	)

	cfg := harnessWatchdogConfig{
		NewTicker: func(time.Duration) (<-chan time.Time, func()) {
			return ticks, func() {}
		},
		LocalActivity: func() state.Activity {
			mu.Lock()
			defer mu.Unlock()
			return activity
		},
		LiveWork: func() bool {
			mu.Lock()
			defer mu.Unlock()
			return liveWork
		},
		PaneSnapshot: func(context.Context) string {
			return strings.Repeat("<end_of_image>", 20)
		},
		SetHarnessFailure: func(state.Activity, string, func(state.Activity) bool) (bool, error) {
			mu.Lock()
			fired++
			mu.Unlock()
			return true, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDegenerateOutputWatchdog(ctx, cfg)
	}()

	// Executing must never fire.
	ticks <- time.Now()
	ticks <- time.Now()
	time.Sleep(30 * time.Millisecond)

	// Thinking with live subprocess work must never fire.
	mu.Lock()
	activity = state.ActivityThinking
	liveWork = true
	mu.Unlock()
	ticks <- time.Now()
	ticks <- time.Now()
	time.Sleep(30 * time.Millisecond)

	// Idle must never fire.
	mu.Lock()
	activity = state.ActivityIdle
	liveWork = false
	mu.Unlock()
	ticks <- time.Now()
	ticks <- time.Now()
	time.Sleep(30 * time.Millisecond)

	cancel()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if fired != 0 {
		t.Fatalf("fired = %d, want 0 while gated by activity/liveWork", fired)
	}
}

func TestLastRunes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		in       string
		maxRunes int
		want     string
	}{
		{name: "empty", in: "", maxRunes: 5, want: ""},
		{name: "shorter ascii", in: "hello", maxRunes: 10, want: "hello"},
		{name: "exact ascii", in: "hello", maxRunes: 5, want: "hello"},
		{name: "longer ascii", in: "hello world", maxRunes: 5, want: "world"},
		{name: "shorter multibyte", in: "αβγ", maxRunes: 3, want: "αβγ"},
		{name: "longer multibyte", in: "aαβγδ", maxRunes: 3, want: "βγδ"},
		{name: "zero max", in: "hello", maxRunes: 0, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := lastRunes(tc.in, tc.maxRunes); got != tc.want {
				t.Fatalf("lastRunes(%q, %d) = %q, want %q", tc.in, tc.maxRunes, got, tc.want)
			}
		})
	}
}
