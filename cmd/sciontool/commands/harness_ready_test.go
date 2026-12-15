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
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
)

// useReadinessPaths points the readiness files at dir for one test.
func useReadinessPaths(t *testing.T, dir string) (initRun, ready string) {
	t.Helper()
	oldInit, oldReady := initRunFilePath, harnessReadyFilePath
	initRunFilePath = filepath.Join(dir, "scion-init-run")
	harnessReadyFilePath = filepath.Join(dir, "scion-harness-ready")
	t.Cleanup(func() { initRunFilePath, harnessReadyFilePath = oldInit, oldReady })
	return initRunFilePath, harnessReadyFilePath
}

func readInitRun(t *testing.T, path string) (nonce, mode string) {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	nonce, mode, ok := state.ParseInitRun(string(data))
	require.True(t, ok, "init-run content %q", data)
	return nonce, mode
}

func readMarker(t *testing.T, path string) (string, bool) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return state.ParseReadyMarker(string(data))
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.NotContains(t, e.Name(), ".tmp-", "leftover temp file")
	}
}

func sessionStart(source string) *hooks.Event {
	return &hooks.Event{Name: hooks.EventSessionStart, Data: hooks.EventData{Source: source}}
}

// hookSpec is the default hook ready spec, for tests where only the nonce
// matters: the hook writes the marker whatever the spec says.
var hookSpec = state.DefaultReadySpec(state.ReadyStrategyHook)

func TestWriteInitRunFile_ModeContentAndPermissions(t *testing.T) {
	dir := t.TempDir()
	initRun, _ := useReadinessPaths(t, dir)

	for _, tc := range []struct {
		spec     api.ReadySpec
		wantMode string
	}{
		{state.DefaultReadySpec(state.ReadyStrategyHook), state.ReadyModeHook},
		{state.DefaultReadySpec(state.ReadyStrategyDelay), state.ReadyModeSettle},
		{api.ReadySpec{Strategy: state.ReadyStrategyHook, Settle: 2 * time.Second, Timeout: 30 * time.Second}, state.ReadyModeHook},
		{api.ReadySpec{Strategy: state.ReadyStrategyDelay, Settle: 3 * time.Second}, state.ReadyModeSettle},
	} {
		name := fmt.Sprintf("%+v", tc.spec)
		nonce, err := writeInitRunFile(tc.spec)
		require.NoError(t, err, name)
		gotNonce, gotMode := readInitRun(t, initRun)
		assert.Equal(t, nonce, gotNonce, name)
		assert.Equal(t, tc.wantMode, gotMode, name)

		data, _ := os.ReadFile(initRun)
		assert.Equal(t, state.FormatInitRunSpec(nonce, tc.spec), string(data), name)
		assert.Equal(t, 2, strings.Count(string(data), "\n"), "two lines")
		assert.LessOrEqual(t, len(data), readinessFileMaxBytes, name)
		run, ok := state.ParseInitRunSpec(string(data))
		require.True(t, ok, name)
		assert.True(t, run.HasSpec, name)
		assert.Equal(t, tc.spec, run.Spec, name)

		fi, err := os.Stat(initRun)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), fi.Mode().Perm(), name)
	}
	assertNoTempFiles(t, dir)
}

func TestWriteInitRunFile_NewNonceAndStaleMarkerRemoved(t *testing.T) {
	dir := t.TempDir()
	initRun, ready := useReadinessPaths(t, dir)

	first, err := writeInitRunFile(hookSpec)
	require.NoError(t, err)
	markHarnessReady(sessionStart("startup"))
	got, ok := readMarker(t, ready)
	require.True(t, ok)
	require.Equal(t, first, got)

	second, err := writeInitRunFile(hookSpec)
	require.NoError(t, err)
	assert.NotEqual(t, first, second, "each run gets a fresh nonce")
	_, err = os.Lstat(ready)
	assert.True(t, os.IsNotExist(err), "a new run removes the previous run's marker")
	gotNonce, _ := readInitRun(t, initRun)
	assert.Equal(t, second, gotNonce)
}

func TestWriteInitRunFile_SymlinkedDirectoryRefused(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "realDir")
	require.NoError(t, os.Mkdir(realDir, 0o755))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(realDir, link))
	useReadinessPaths(t, link)

	_, err := writeInitRunFile(hookSpec)
	require.Error(t, err)
	entries, _ := os.ReadDir(realDir)
	assert.Empty(t, entries, "nothing written through the symlinked directory")
}

func TestWriteInitRunFile_SymlinkAtLeafReplacedNotFollowed(t *testing.T) {
	dir := t.TempDir()
	initRun, _ := useReadinessPaths(t, dir)
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))
	require.NoError(t, os.Symlink(victim, initRun))

	_, err := writeInitRunFile(hookSpec)
	require.NoError(t, err)
	data, _ := os.ReadFile(victim)
	assert.Equal(t, "keep", string(data))
	fi, err := os.Lstat(initRun)
	require.NoError(t, err)
	assert.True(t, fi.Mode().IsRegular())
}

func TestMarkHarnessReady_QualifyingEvents(t *testing.T) {
	qualifying := []*hooks.Event{
		sessionStart("startup"), sessionStart("resume"), sessionStart(""),
		{Name: hooks.EventPromptSubmit}, {Name: hooks.EventAgentStart},
		{Name: hooks.EventModelStart}, {Name: hooks.EventModelEnd},
		{Name: hooks.EventToolStart}, {Name: hooks.EventToolEnd},
		{Name: hooks.EventAgentEnd}, {Name: hooks.EventNotification},
		{Name: hooks.EventResponseComplete},
	}
	for _, ev := range qualifying {
		dir := t.TempDir()
		_, ready := useReadinessPaths(t, dir)
		nonce, err := writeInitRunFile(hookSpec)
		require.NoError(t, err)
		markHarnessReady(ev)
		got, ok := readMarker(t, ready)
		assert.True(t, ok, "%s/%s should write the marker", ev.Name, ev.Data.Source)
		assert.Equal(t, nonce, got)
		fi, err := os.Stat(ready)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), fi.Mode().Perm())
		assertNoTempFiles(t, dir)
	}
}

func TestMarkHarnessReady_NonQualifyingEvents(t *testing.T) {
	nonQualifying := []*hooks.Event{
		nil,
		sessionStart("clear"), sessionStart("compact"),
		{Name: hooks.EventPreStart}, {Name: hooks.EventPostStart},
		{Name: hooks.EventPreStop}, {Name: hooks.EventSessionEnd},
		{Name: "unknown-event"},
	}
	dir := t.TempDir()
	_, ready := useReadinessPaths(t, dir)
	_, err := writeInitRunFile(hookSpec)
	require.NoError(t, err)
	for _, ev := range nonQualifying {
		markHarnessReady(ev)
		_, err := os.Lstat(ready)
		assert.True(t, os.IsNotExist(err), "%v must not write the marker", ev)
	}
}

func TestMarkHarnessReady_ReplacesStaleMarkerKeepsCurrent(t *testing.T) {
	dir := t.TempDir()
	_, ready := useReadinessPaths(t, dir)
	nonce, err := writeInitRunFile(hookSpec)
	require.NoError(t, err)

	// A marker from another run (e.g. written by a hook that raced the
	// init-run rewrite) is replaced.
	require.NoError(t, os.WriteFile(ready, []byte(state.FormatReadyMarker("00ff")), 0o644))
	markHarnessReady(&hooks.Event{Name: hooks.EventToolStart})
	got, ok := readMarker(t, ready)
	require.True(t, ok)
	assert.Equal(t, nonce, got)

	// A marker that already holds the current nonce is left alone.
	before, err := os.Stat(ready)
	require.NoError(t, err)
	markHarnessReady(&hooks.Event{Name: hooks.EventToolEnd})
	after, err := os.Stat(ready)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after), "current marker is not rewritten")
}

func TestMarkHarnessReady_MissingOrGarbledInitRun(t *testing.T) {
	for name, content := range map[string]*string{
		"missing":                    nil,
		"garbled":                    strPtr("not a marker\n"),
		"bad mode":                   strPtr("nonce=abcd mode=other\n"),
		"bad line 1, valid line 2":   strPtr("nonce=abcd mode=other\nstrategy=hook settle_ms=1500 deadline_ms=90000\n"),
		"empty line 1, valid line 2": strPtr("\nstrategy=hook settle_ms=1500 deadline_ms=90000\n"),
		"too large":                  strPtr("nonce=" + strings.Repeat("a", 400) + " mode=hook\n"),
	} {
		dir := t.TempDir()
		initRun, ready := useReadinessPaths(t, dir)
		if content != nil {
			require.NoError(t, os.WriteFile(initRun, []byte(*content), 0o644))
		}
		markHarnessReady(sessionStart("startup"))
		_, err := os.Lstat(ready)
		assert.True(t, os.IsNotExist(err), "%s: no marker expected", name)
	}
}

// A two-line init-run file (line 2 the ready spec) is a current run: the
// marker gets line 1's nonce, whatever line 2 holds.
func TestMarkHarnessReady_TwoLineInitRun(t *testing.T) {
	for name, line2 := range map[string]string{
		"spec":    "strategy=hook settle_ms=1500 deadline_ms=90000",
		"garbled": "not key value pairs",
		"future":  "strategy=hook settle_ms=1500 deadline_ms=90000 events=a,b",
	} {
		dir := t.TempDir()
		initRun, ready := useReadinessPaths(t, dir)
		require.NoError(t, os.WriteFile(initRun, []byte("nonce=abcd mode=hook\n"+line2+"\n"), 0o644))
		markHarnessReady(sessionStart("startup"))
		got, ok := readMarker(t, ready)
		require.True(t, ok, "%s: marker expected", name)
		assert.Equal(t, "abcd", got, name)
	}
}

func TestMarkHarnessReady_SymlinkedInitRunRefused(t *testing.T) {
	dir := t.TempDir()
	initRun, ready := useReadinessPaths(t, dir)
	target := filepath.Join(t.TempDir(), "elsewhere")
	require.NoError(t, os.WriteFile(target, []byte(state.FormatInitRun("abcd", state.ReadyModeHook)), 0o644))
	require.NoError(t, os.Symlink(target, initRun))

	markHarnessReady(sessionStart("startup"))
	_, err := os.Lstat(ready)
	assert.True(t, os.IsNotExist(err), "a symlinked init-run file is not trusted")
}

func TestMarkHarnessReady_SymlinkedMarkerNotFollowed(t *testing.T) {
	dir := t.TempDir()
	_, ready := useReadinessPaths(t, dir)
	nonce, err := writeInitRunFile(hookSpec)
	require.NoError(t, err)
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o600))
	require.NoError(t, os.Symlink(victim, ready))

	markHarnessReady(sessionStart("startup"))
	data, _ := os.ReadFile(victim)
	assert.Equal(t, "keep", string(data), "the symlink target is never written")
	fi, err := os.Lstat(ready)
	require.NoError(t, err)
	assert.True(t, fi.Mode().IsRegular())
	got, ok := readMarker(t, ready)
	require.True(t, ok)
	assert.Equal(t, nonce, got)
}

func TestMarkHarnessReady_SymlinkedDirectoryRefused(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "realDir")
	require.NoError(t, os.Mkdir(realDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(realDir, "scion-init-run"), []byte(state.FormatInitRun("abcd", state.ReadyModeHook)), 0o644))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(realDir, link))
	useReadinessPaths(t, link)

	markHarnessReady(sessionStart("startup"))
	_, err := os.Lstat(filepath.Join(realDir, "scion-harness-ready"))
	assert.True(t, os.IsNotExist(err))
}

// TestProcessHookData_WritesReadyMarker checks the marker is written from
// the normalized event after dialect mapping (claude SessionStart).
func TestProcessHookData_WritesReadyMarker(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	scrubScionEnv(t)
	setTestLogPath(t, filepath.Join(tmpDir, "agent.log"))
	oldDialect := hookDialect
	hookDialect = "claude"
	t.Cleanup(func() { hookDialect = oldDialect })

	_, ready := useReadinessPaths(t, t.TempDir())
	nonce, err := writeInitRunFile(hookSpec)
	require.NoError(t, err)

	clearData, _ := json.Marshal(map[string]interface{}{"hook_event_name": "SessionStart", "source": "clear"})
	require.NoError(t, processHookData(clearData))
	_, err = os.Lstat(ready)
	assert.True(t, os.IsNotExist(err), "SessionStart(clear) does not count")

	start, _ := json.Marshal(map[string]interface{}{"hook_event_name": "SessionStart", "source": "startup"})
	require.NoError(t, processHookData(start))
	got, ok := readMarker(t, ready)
	require.True(t, ok)
	assert.Equal(t, nonce, got)
}

func strPtr(s string) *string { return &s }

// repoPath returns a path relative to the repository root.
func repoPath(t *testing.T, rel string) string {
	t.Helper()
	_, file, _, _ := goruntime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", filepath.FromSlash(rel))
}

// firstJSONLLine returns the first line of a JSONL fixture.
func firstJSONLLine(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	line, _, _ := strings.Cut(string(data), "\n")
	require.NotEmpty(t, line)
	return []byte(line)
}

// TestProcessHookData_DialectSessionStartReadiness feeds each harness's
// session-start payload through processHookData with the shipped dialect
// (built-in, or the harness's dialect.yaml staged where sciontool finds it)
// and checks whether the ready marker is written.
//
// Payload sources: claude and gemini use their documented SessionStart
// shape; grok-build is the exact synthetic payload its provision.py wires
// ({"hookEventName": "SessionStart", "source": "new"}); copilot is the
// documented sessionStart input delivered through the positional event path;
// opencode is the first record of the real 2.5.0 capture
// (session.created); muse-code has no capture, so it is a minimal payload
// with the event name only; pi is the first record of the bridge-generated
// fixture (harnesses/pi/scion-bridge.test.mjs pins it to the bridge's real
// output).
//
// The copilot, opencode and muse-code cases check the dialect mapping only,
// not delivery gating: those harnesses use ready strategy delay (the
// strategies are hook and delay, pkg/agent/state/state.go), so the runtime
// ignores their marker.
func TestProcessHookData_DialectSessionStartReadiness(t *testing.T) {
	type tc struct {
		name      string
		dialect   string
		yaml      string // repo-relative dialect.yaml to stage; "" = built-in
		payload   func(t *testing.T) []byte
		wantReady bool
	}
	raw := func(s string) func(*testing.T) []byte { return func(*testing.T) []byte { return []byte(s) } }
	cases := []tc{
		{"claude startup", "claude", "", raw(`{"hook_event_name":"SessionStart","source":"startup","session_id":"s1"}`), true},
		{"claude resume", "claude", "", raw(`{"hook_event_name":"SessionStart","source":"resume","session_id":"s1"}`), true},
		{"claude clear", "claude", "", raw(`{"hook_event_name":"SessionStart","source":"clear","session_id":"s1"}`), false},
		{"claude compact", "claude", "", raw(`{"hook_event_name":"SessionStart","source":"compact","session_id":"s1"}`), false},
		{"gemini startup", "gemini", "", raw(`{"hook_event_name":"SessionStart","source":"startup","session_id":"s1"}`), true},
		{"gemini clear", "gemini", "", raw(`{"hook_event_name":"SessionStart","source":"clear","session_id":"s1"}`), false},
		{"grok-build source new", "grok-build", "harnesses/grok-build/dialect.yaml", raw(`{"hookEventName": "SessionStart", "source": "new"}`), true},
		{"copilot source new", "copilot", "harnesses/copilot/dialect.yaml", func(*testing.T) []byte {
			return positionalEventData("sessionStart", []byte(`{"timestamp":1700000000000,"cwd":"/workspace","source":"new","initialPrompt":""}`))
		}, true},
		{"copilot source startup", "copilot", "harnesses/copilot/dialect.yaml", func(*testing.T) []byte {
			return positionalEventData("sessionStart", []byte(`{"sessionId":"s1","source":"startup"}`))
		}, true},
		{"opencode session.created capture", "opencode", "harnesses/opencode/dialect.yaml", func(t *testing.T) []byte {
			return firstJSONLLine(t, repoPath(t, "pkg/sciontool/hooks/dialects/testdata/opencode/hook-payloads-2.5.0.jsonl"))
		}, true},
		{"muse-code SessionStart", "muse-code", "harnesses/muse-code/dialect.yaml", raw(`{"hook_event_name":"SessionStart"}`), true},
		{"pi session_start bridge payload", "pi", "harnesses/pi/dialect.yaml", func(t *testing.T) []byte {
			return firstJSONLLine(t, repoPath(t, "pkg/sciontool/hooks/dialects/testdata/pi/bridge-payloads.jsonl"))
		}, true},
		{"pi session_start reload", "pi", "harnesses/pi/dialect.yaml", raw(`{"hook_event_name":"session_start","reason":"reload"}`), false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			scrubScionEnv(t)
			setTestLogPath(t, filepath.Join(home, "agent.log"))
			oldDialect, oldStdout := hookDialect, hookStdout
			hookDialect, hookStdout = c.dialect, io.Discard
			t.Cleanup(func() { hookDialect, hookStdout = oldDialect, oldStdout })
			if c.yaml != "" {
				spec, err := os.ReadFile(repoPath(t, c.yaml))
				require.NoError(t, err)
				require.NoError(t, os.MkdirAll(filepath.Join(home, ".scion", "harness"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(home, ".scion", "harness", "dialect.yaml"), spec, 0o644))
			}

			_, ready := useReadinessPaths(t, t.TempDir())
			nonce, err := writeInitRunFile(hookSpec)
			require.NoError(t, err)

			require.NoError(t, processHookData(c.payload(t)))
			got, ok := readMarker(t, ready)
			if !c.wantReady {
				assert.False(t, ok, "no marker expected")
				return
			}
			require.True(t, ok, "marker expected")
			assert.Equal(t, nonce, got)
		})
	}
}

// TestWriteInitRunFile_RemovalFailureLoggedAtWarn checks a stale file that
// cannot be removed (other than not existing) is logged at Warn and does not
// panic or hang; the write itself then fails and init carries on.
func TestWriteInitRunFile_RemovalFailureLoggedAtWarn(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can remove entries from a read-only directory")
	}
	dir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "agent.log")
	setTestLogPath(t, logPath)
	_, ready := useReadinessPaths(t, dir)
	require.NoError(t, os.WriteFile(ready, []byte(state.FormatReadyMarker("00ff")), 0o644))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	_, err := writeInitRunFile(hookSpec)
	require.Error(t, err, "the write cannot succeed in a read-only directory")
	data, _ := os.ReadFile(logPath)
	assert.Contains(t, string(data), "[WARN]")
	assert.Contains(t, string(data), "removing stale "+ready)
	// A missing init-run file is not reported.
	assert.NotContains(t, string(data), "removing stale "+initRunFilePath)
}

// The hook writes the event's local activity before the ready marker, so a
// reader that sees the marker (init's readiness watcher) finds the activity
// already final and its single compare-and-swap from initializing cannot
// overwrite it (ptone/scion#4482).
func TestProcessHookData_LocalActivityWrittenBeforeReadyMarker(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	scrubScionEnv(t)
	t.Setenv(envInitialTask, "1")
	setTestLogPath(t, filepath.Join(tmpDir, "agent.log"))
	origDialect := hookDialect
	hookDialect = "claude"
	t.Cleanup(func() { hookDialect = origDialect })

	initRun, ready := useReadinessPaths(t, t.TempDir())
	nonce := "0123456789abcdef"
	require.NoError(t, os.WriteFile(initRun, []byte(state.FormatInitRun(nonce, state.ReadyModeHook)), 0o644))

	// Init's post-start leaves the local activity initializing.
	statusPath := filepath.Join(tmpDir, "agent-info.json")
	require.NoError(t, os.WriteFile(statusPath, []byte(`{"phase":"running","activity":"initializing"}`), 0o644))

	var atMarker []string
	orig := markHarnessReadyFn
	markHarnessReadyFn = func(ev *hooks.Event) {
		var info struct {
			Activity string `json:"activity"`
		}
		if data, err := os.ReadFile(statusPath); err == nil {
			_ = json.Unmarshal(data, &info)
		}
		atMarker = append(atMarker, info.Activity)
		orig(ev)
	}
	t.Cleanup(func() { markHarnessReadyFn = orig })

	payload, _ := json.Marshal(map[string]interface{}{"hook_event_name": "SessionStart", "source": "startup"})
	require.NoError(t, processHookData(payload))

	require.Equal(t, []string{"working"}, atMarker, "local activity must be written before the marker")
	data, err := os.ReadFile(ready)
	require.NoError(t, err, "the ready marker is still written")
	got, ok := state.ParseReadyMarker(string(data))
	require.True(t, ok)
	assert.Equal(t, nonce, got)
}

// On a promptless start (SCION_INITIAL_TASK unset), SessionStart still writes
// the ready marker while leaving local activity initializing so init's
// readiness watcher transitions initializing -> idle once settled.
func TestProcessHookData_PromptlessSessionStartKeepsInitializingAndWritesMarker(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)
	scrubScionEnv(t)
	setTestLogPath(t, filepath.Join(tmpDir, "agent.log"))
	origDialect := hookDialect
	hookDialect = "claude"
	t.Cleanup(func() { hookDialect = origDialect })

	initRun, ready := useReadinessPaths(t, t.TempDir())
	nonce := "fedcba9876543210"
	require.NoError(t, os.WriteFile(initRun, []byte(state.FormatInitRun(nonce, state.ReadyModeHook)), 0o644))

	statusPath := filepath.Join(tmpDir, "agent-info.json")
	require.NoError(t, os.WriteFile(statusPath, []byte(`{"phase":"running","activity":"initializing"}`), 0o644))

	payload, _ := json.Marshal(map[string]interface{}{"hook_event_name": "SessionStart", "source": "startup"})
	require.NoError(t, processHookData(payload))

	var info struct {
		Activity string `json:"activity"`
	}
	raw, err := os.ReadFile(statusPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &info))
	assert.Equal(t, "initializing", info.Activity)

	data, err := os.ReadFile(ready)
	require.NoError(t, err, "the ready marker must still be written")
	got, ok := state.ParseReadyMarker(string(data))
	require.True(t, ok)
	assert.Equal(t, nonce, got)
}

// TestRecordPromptEvent_ContinuationModelStartAndBusyLifecycle verifies:
//   - PreInvocation (model-start) with invocationNum == 0 advances seq and sets LastHook=model-start.
//   - Post-tool continuation PreInvocation (invocationNum >= 1) does NOT advance seq
//     (so it cannot falsely confirm a queued/dropped paste), while still updating LastHook=model-start.
//   - model-end / tool-start / tool-end / agent-end update LastHook without advancing seq.
func TestRecordPromptEvent_ContinuationModelStartAndBusyLifecycle(t *testing.T) {
	dir := t.TempDir()
	useReadinessPaths(t, dir)
	origEvents := promptEventsFilePath
	eventsPath := filepath.Join(dir, "prompt-events")
	promptEventsFilePath = eventsPath
	t.Cleanup(func() { promptEventsFilePath = origEvents })

	nonce, err := writeInitRunFile(state.DefaultReadySpec(state.ReadyStrategyDelay))
	require.NoError(t, err)

	readPE := func(t *testing.T) state.PromptEvents {
		t.Helper()
		b, err := os.ReadFile(eventsPath)
		require.NoError(t, err)
		var pe state.PromptEvents
		require.NoError(t, json.Unmarshal(b, &pe))
		return pe
	}

	// Turn 1 start: invocationNum == 0 confirms and marks busy.
	recordPromptEvent(&hooks.Event{
		Name: hooks.EventModelStart,
		Data: hooks.EventData{Raw: map[string]interface{}{"invocationNum": float64(0)}},
	})
	pe := readPE(t)
	assert.Equal(t, nonce, pe.Nonce)
	assert.Equal(t, int64(1), pe.Seq)
	assert.Equal(t, int64(1), pe.EventSeq[hooks.EventModelStart])
	assert.Equal(t, hooks.EventModelStart, pe.LastHook)

	// Tool start and end update LastHook without advancing seq.
	recordPromptEvent(&hooks.Event{Name: hooks.EventToolStart})
	pe = readPE(t)
	assert.Equal(t, int64(1), pe.Seq)
	assert.Equal(t, hooks.EventToolStart, pe.LastHook)

	recordPromptEvent(&hooks.Event{Name: hooks.EventToolEnd})
	pe = readPE(t)
	assert.Equal(t, int64(1), pe.Seq)
	assert.Equal(t, hooks.EventToolEnd, pe.LastHook)

	// PostInvocation (model-end) clears busy without advancing seq.
	recordPromptEvent(&hooks.Event{Name: hooks.EventModelEnd})
	pe = readPE(t)
	assert.Equal(t, int64(1), pe.Seq)
	assert.Equal(t, hooks.EventModelEnd, pe.LastHook)

	// Continuation PreInvocation (invocationNum == 1 and == 2) MUST NOT advance seq,
	// but MUST update LastHook to model-start.
	for _, inv := range []interface{}{float64(1), int(2), json.Number("3")} {
		recordPromptEvent(&hooks.Event{
			Name: hooks.EventModelStart,
			Data: hooks.EventData{Raw: map[string]interface{}{"invocationNum": inv}},
		})
		pe = readPE(t)
		assert.Equal(t, int64(1), pe.Seq, "continuation invocationNum=%v must not advance seq", inv)
		assert.Equal(t, int64(1), pe.EventSeq[hooks.EventModelStart])
		assert.Equal(t, hooks.EventModelStart, pe.LastHook)
	}

	// Stop (agent-end) clears busy without advancing seq.
	recordPromptEvent(&hooks.Event{Name: hooks.EventAgentEnd})
	pe = readPE(t)
	assert.Equal(t, int64(1), pe.Seq)
	assert.Equal(t, hooks.EventAgentEnd, pe.LastHook)

	// Next user prompt (invocationNum == 0) advances seq to 2.
	recordPromptEvent(&hooks.Event{
		Name: hooks.EventModelStart,
		Data: hooks.EventData{Raw: map[string]interface{}{"invocationNum": float64(0)}},
	})
	pe = readPE(t)
	assert.Equal(t, int64(2), pe.Seq)
	assert.Equal(t, int64(2), pe.EventSeq[hooks.EventModelStart])
	assert.Equal(t, hooks.EventModelStart, pe.LastHook)

	// session-start is not a busy lifecycle hook and must not overwrite LastHook.
	recordPromptEvent(&hooks.Event{Name: hooks.EventSessionStart})
	pe = readPE(t)
	assert.Equal(t, int64(2), pe.Seq)
	assert.Equal(t, hooks.EventModelStart, pe.LastHook)
}

// TestRecordPromptEvent_ConcurrentFlockPreservesAllSeq verifies that concurrent
// confirm and lifecycle hook invocations serialize via flock and never drop a
// confirm seq++ increment.
func TestRecordPromptEvent_ConcurrentFlockPreservesAllSeq(t *testing.T) {
	dir := t.TempDir()
	useReadinessPaths(t, dir)
	origEvents := promptEventsFilePath
	eventsPath := filepath.Join(dir, "prompt-events")
	promptEventsFilePath = eventsPath
	t.Cleanup(func() { promptEventsFilePath = origEvents })

	_, err := writeInitRunFile(state.DefaultReadySpec(state.ReadyStrategyDelay))
	require.NoError(t, err)

	const confirmWorkers = 12
	const lifecycleWorkers = 12
	var wg sync.WaitGroup
	wg.Add(confirmWorkers + lifecycleWorkers)
	for range confirmWorkers {
		go func() {
			defer wg.Done()
			recordPromptEvent(&hooks.Event{
				Name: hooks.EventModelStart,
				Data: hooks.EventData{Raw: map[string]interface{}{"invocationNum": float64(0)}},
			})
		}()
	}
	for i := range lifecycleWorkers {
		evName := hooks.EventToolStart
		if i%2 == 1 {
			evName = hooks.EventToolEnd
		}
		go func(name string) {
			defer wg.Done()
			recordPromptEvent(&hooks.Event{Name: name})
		}(evName)
	}
	wg.Wait()

	b, err := os.ReadFile(eventsPath)
	require.NoError(t, err)
	var pe state.PromptEvents
	require.NoError(t, json.Unmarshal(b, &pe))
	assert.Equal(t, int64(confirmWorkers), pe.Seq, "concurrent lifecycle writes must never drop a confirm seq++")
	assert.Equal(t, int64(confirmWorkers), pe.EventSeq[hooks.EventModelStart])
}
