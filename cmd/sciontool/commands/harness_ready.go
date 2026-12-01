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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

// Harness readiness files. `sciontool init` writes the init-run file at the
// start of each run; `sciontool hook` writes the ready marker on the first
// qualifying event and updates the prompt-events counter on prompt-submit and
// model-start events. Variables only so tests can point them at a temp directory.
var (
	initRunFilePath       = state.HarnessInitRunFile
	harnessReadyFilePath  = state.HarnessReadyFile
	promptEventsFilePath  = state.HarnessPromptEventsFile
	readyTimedOutFilePath = state.HarnessReadyTimedOutFile
	readyNowFn            = time.Now
)

// readinessFileMode is the mode of both files. init may run as root, and the
// harness (and so the hook) runs as the agent user, which must be able to
// read the init-run file.
const readinessFileMode os.FileMode = 0o644

// readinessFileMaxBytes bounds reads of either file; the init-run file holds
// two short lines and the marker one. It equals the runtime probe's cap.
const readinessFileMaxBytes = 256

// promptEventsFileMaxBytes bounds reads of HarnessPromptEventsFile.
const promptEventsFileMaxBytes = 1024

// writeInitRunFile starts a new readiness run: it removes any init-run file,
// ready marker, and prompt-events file left by an earlier run, then atomically
// writes a new init-run file with a fresh nonce and the harness's ready spec
// (line 1 the mode, line 2 the spec; see state.FormatInitRunSpec). It returns
// the nonce. Removing the stale marker first means a marker from the previous
// run can never satisfy the runtime's readiness check.
//
// A failure to remove a stale file (other than it not existing) is logged at
// Warn and is not fatal: a stale marker carries the previous run's nonce, so
// it cannot satisfy the runtime's check for this run anyway.
//
// The init-run file is 0644, so the agent user can read the nonce and write
// its own ready marker. That only affects message delivery timing for that
// agent's own harness.
func writeInitRunFile(spec api.ReadySpec) (string, error) {
	for _, p := range []string{harnessReadyFilePath, initRunFilePath, promptEventsFilePath, readyTimedOutFilePath} {
		if err := removeNoFollow(p); err != nil {
			log.Warn("Harness readiness: removing stale %s: %v", p, err)
		}
	}

	nonce, err := randomHex(16)
	if err != nil {
		return "", err
	}
	content := state.FormatInitRunSpec(nonce, spec)
	if err := writeFileAtomicNoFollow(initRunFilePath, []byte(content), readinessFileMode); err != nil {
		return "", err
	}
	return nonce, nil
}

// harnessReadyMarkerTime reports whether the ready marker carries nonce and,
// if so, its mtime. Used by init's readiness watcher; same file checks as the
// runtime probe (no symlinks, bounded read). The mtime comes from an lstat
// after the read: the marker is only ever replaced by an atomic rename, so a
// replacement between the two can only make the time later.
func harnessReadyMarkerTime(nonce string) (time.Time, bool) {
	data, err := dirfd.ReadFileNoFollow(harnessReadyFilePath, readinessFileMaxBytes)
	if err != nil {
		return time.Time{}, false
	}
	got, at, hasTime, ok := state.ParseReadyMarkerWithTime(string(data))
	if !ok || got != nonce {
		return time.Time{}, false
	}
	if hasTime {
		return at, true
	}
	fi, err := os.Lstat(harnessReadyFilePath)
	if err != nil || !fi.Mode().IsRegular() {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}

// markHarnessReadyFn is markHarnessReady; a variable so tests can observe
// when the marker is written relative to the local status write.
var markHarnessReadyFn = markHarnessReady

// recordPromptEventFn is recordPromptEvent; a variable so tests can observe
// prompt-event recording.
var recordPromptEventFn = recordPromptEvent

// markHarnessReady writes the ready marker for the current init run when ev
// is a qualifying readiness event. It never fails the hook and never waits:
// there is no network, retry or sleep, and every error is logged at debug
// level and dropped. A missing or garbled init-run file means there is no
// run to mark.
//
// The init-run file is read even when a marker exists: comparing the
// marker's nonce with the current run's is the only way to tell a current
// marker from a stale one (for example one written by a hook of the previous
// run that raced init's cleanup), and a stale marker left in place would
// hold delivery until the deadline.
func markHarnessReady(ev *hooks.Event) {
	if !hooks.IsReadinessEvent(ev) {
		return
	}
	// Claude auto-compaction fires a mid-turn SessionStart with source=compact
	// (P0 Claude probe). Ignore it so it is never treated as a fresh boot.
	if ev != nil && ev.Name == hooks.EventSessionStart && isCompactSessionStart(ev) {
		return
	}
	data, err := dirfd.ReadFileNoFollow(initRunFilePath, readinessFileMaxBytes)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Debug("harness ready marker: reading init-run file: %v", err)
		}
		return
	}
	run, ok := state.ParseInitRunSpec(string(data))
	if !ok {
		log.Debug("harness ready marker: init-run file is not well formed")
		return
	}
	if existing, err := dirfd.ReadFileNoFollow(harnessReadyFilePath, readinessFileMaxBytes); err == nil {
		if got, ok := state.ParseReadyMarker(string(existing)); ok && got == run.Nonce {
			return
		}
	}
	if err := writeFileAtomicNoFollow(harnessReadyFilePath, []byte(state.FormatReadyMarkerAt(run.Nonce, readyNowFn())), readinessFileMode); err != nil {
		log.Debug("harness ready marker: write: %v", err)
	}
}

// recordPromptEvent updates HarnessPromptEventsFile ({nonce, seq, at_ms, ...})
// on normalised prompt-submit and model-start events so in-container delivery
// verification can confirm that the harness accepted a pasted prompt, and
// tracks the most recent turn/model/tool hook event in LastHook so busy
// detection can treat an unmatched *-start hook as busy (design §3.3). It
// never fails or delays the hook.
//
// For model-start (e.g. Antigravity PreInvocation), continuation invocations
// within an in-flight turn carry invocationNum >= 1 and must not advance seq
// (P0 Antigravity probe), though they still update LastHook to "model-start".
func recordPromptEvent(ev *hooks.Event) {
	if ev == nil {
		return
	}
	isConfirm := ev.Name == hooks.EventPromptSubmit ||
		(ev.Name == hooks.EventModelStart && !isContinuationModelStart(ev))
	isLifecycle := isBusyLifecycleHook(ev.Name)
	if !isConfirm && !isLifecycle {
		return
	}
	data, err := dirfd.ReadFileNoFollow(initRunFilePath, readinessFileMaxBytes)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Debug("prompt events: reading init-run file: %v", err)
		}
		return
	}
	run, ok := state.ParseInitRunSpec(string(data))
	if !ok {
		log.Debug("prompt events: init-run file is not well formed")
		return
	}

	// Serialise concurrent hook read-modify-writes of promptEventsFilePath with
	// a bounded advisory flock so a lifecycle hook (tool-start/end, model-end)
	// cannot drop a concurrent confirm hook's seq++ increment.
	if unlock := lockPromptEventsFile(promptEventsFilePath + ".lock"); unlock != nil {
		defer unlock()
	}

	var cur state.PromptEvents
	if existing, err := dirfd.ReadFileNoFollow(promptEventsFilePath, promptEventsFileMaxBytes); err == nil {
		var parsed state.PromptEvents
		if jerr := json.Unmarshal(existing, &parsed); jerr == nil && parsed.Nonce == run.Nonce {
			cur = parsed
		}
	}
	cur.Nonce = run.Nonce
	cur.AtMS = readyNowFn().UnixMilli()
	if isConfirm {
		cur.Seq++
		cur.Event = ev.Name
		if cur.EventSeq == nil {
			cur.EventSeq = make(map[string]int64, 2)
		}
		cur.EventSeq[ev.Name]++
	}
	if isLifecycle {
		cur.LastHook = ev.Name
	}

	raw, err := json.Marshal(cur)
	if err != nil {
		log.Debug("prompt events: marshal: %v", err)
		return
	}
	raw = append(raw, '\n')
	if err := writeFileAtomicNoFollow(promptEventsFilePath, raw, readinessFileMode); err != nil {
		log.Debug("prompt events: write: %v", err)
	}
}

func isBusyLifecycleHook(name string) bool {
	switch name {
	case hooks.EventModelStart, hooks.EventModelEnd,
		hooks.EventToolStart, hooks.EventToolEnd,
		hooks.EventAgentStart, hooks.EventAgentEnd,
		hooks.EventAgentError, hooks.EventResponseComplete,
		hooks.EventSessionEnd:
		return true
	default:
		return false
	}
}

// lockPromptEventsFile acquires an exclusive advisory flock on lockPath with a
// short bounded wait (500ms) so concurrent hook processes serialize their
// read-modify-write of HarnessPromptEventsFile without ever hanging a hook.
func lockPromptEventsFile(lockPath string) func() {
	if lockPath == "" {
		return nil
	}
	f, err := os.OpenFile(lockPath, os.O_RDWR|syscall.O_NOFOLLOW, readinessFileMode)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Debug("prompt events: open lock %s: %v", lockPath, err)
			return nil
		}
		f, err = os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_RDWR|syscall.O_NOFOLLOW, readinessFileMode)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				f, err = os.OpenFile(lockPath, os.O_RDWR|syscall.O_NOFOLLOW, readinessFileMode)
			}
			if err != nil {
				log.Debug("prompt events: create lock %s: %v", lockPath, err)
				return nil
			}
		}
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}
		}
		if (!errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN)) || !time.Now().Before(deadline) {
			_ = f.Close()
			log.Debug("prompt events: flock %s: %v", lockPath, err)
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func isCompactSessionStart(ev *hooks.Event) bool {
	if ev == nil {
		return false
	}
	if ev.Data.Source == "compact" {
		return true
	}
	if raw, ok := ev.Data.Raw["source"].(string); ok && raw == "compact" {
		return true
	}
	return false
}

func isContinuationModelStart(ev *hooks.Event) bool {
	if ev == nil || ev.Data.Raw == nil {
		return false
	}
	v, ok := ev.Data.Raw["invocationNum"]
	if !ok || v == nil {
		return false
	}
	switch n := v.(type) {
	case float64:
		return n >= 1
	case int:
		return n >= 1
	case int64:
		return n >= 1
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i >= 1
		}
	}
	return false
}

// writeFileAtomicNoFollow writes data to path by creating a temp file with a
// random name next to it (O_CREAT|O_EXCL|O_NOFOLLOW), setting mode
// explicitly (so the umask does not apply), and renaming it over path. Every
// directory component is opened without following symlinks. The rename
// replaces a symlink at path itself and never writes through it. The temp
// file is removed if any step fails.
func writeFileAtomicNoFollow(path string, data []byte, mode os.FileMode) (err error) {
	dirFd, leaf, err := dirfd.OpenParentNoFollow(path)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(dirFd) }()

	suffix, err := randomHex(8)
	if err != nil {
		return err
	}
	tmp := "." + leaf + ".tmp-" + suffix
	f, err := dirfd.CreateExclAt(dirFd, tmp, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	defer func() {
		if err != nil {
			_ = dirfd.UnlinkAt(dirFd, tmp)
		}
	}()
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err = dirfd.RenameAt(dirFd, tmp, leaf); err != nil {
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	return nil
}

// removeNoFollow removes path's directory entry, never following a symlink
// in any component; a symlink at the leaf is removed, not its target. A
// missing entry is not an error.
func removeNoFollow(path string) error {
	dirFd, leaf, err := dirfd.OpenParentNoFollow(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = syscall.Close(dirFd) }()
	if err := dirfd.UnlinkAt(dirFd, leaf); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("random nonce: %w", err)
	}
	return hex.EncodeToString(b), nil
}
