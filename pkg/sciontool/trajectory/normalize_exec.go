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

package trajectory

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultNormalizeTimeout is the default wall-clock timeout per normalizer
	// invocation (contract D4).
	DefaultNormalizeTimeout = 60 * time.Second

	// DefaultNormalizeCPUSeconds is the default RLIMIT_CPU ceiling (contract D4).
	DefaultNormalizeCPUSeconds = 30

	// DefaultNormalizeMaxAddressSpaceMiB is the default RLIMIT_AS ceiling in
	// MiB (contract D4).
	DefaultNormalizeMaxAddressSpaceMiB = 1024

	// DefaultNormalizeMaxRSSMiB is the soft RSS budget in MiB (contract D4).
	DefaultNormalizeMaxRSSMiB = 256

	// MaxNormalizeStdoutLineBytes caps any single JSONL line emitted by a
	// normalizer (contract §2: 1 MiB).
	MaxNormalizeStdoutLineBytes = 1 << 20

	// MaxNormalizeStdoutTotalBytes is the default cap on total stdout bytes
	// emitted by a normalizer in one round (64 MiB). Callers may override this
	// per request via NormalizeExecRequest.MaxStdoutTotalBytes (for example,
	// >= 8 GiB in streaming converter jobs).
	MaxNormalizeStdoutTotalBytes int64 = 64 << 20

	// MaxNormalizeStderrBytes caps captured stderr bytes for diagnostics
	// (contract §2: 64 KiB).
	MaxNormalizeStderrBytes = 64 << 10

	// NormalizeExecPath is the fixed PATH in the clean normalizer environment
	// (contract D5).
	NormalizeExecPath = "/opt/scion/venv/bin:/usr/bin:/bin"
)

// NormalizeLimits holds the resource limits for one normalizer invocation.
//
// Note for Go converter payloads: the Go runtime reserves large virtual
// address arenas at startup, so the default 1024 MiB RLIMIT_AS is marginal for
// Go binaries. Go converter jobs should set MaxAddressSpaceMiB to a larger
// ceiling (for example 4096 MiB) paired with GOMEMLIMIT via ExtraEnv (for
// example "768MiB") and rely on PeakRSSBytes for soft-budget accounting.
type NormalizeLimits struct {
	CPUSeconds         int
	MaxAddressSpaceMiB int
	MaxRSSMiB          int
	// MaxFileSizeMiB sets RLIMIT_FSIZE in MiB. Zero (the default) enforces
	// RLIMIT_FSIZE=0 so converter subprocesses cannot write files. Process-per-run
	// worker children that spool temp files or write local storage set a positive
	// cap (for example 4096 MiB).
	MaxFileSizeMiB int
}

// NormalizeExecRequest describes one sandboxed normalizer execution.
type NormalizeExecRequest struct {
	// Command is the resolved argv to execute (Command[0] must be absolute).
	Command []string
	// Input is the single JSON request object written to stdin before closing it.
	Input []byte
	// Limits holds the resource limits; zero fields fall back to contract D4 defaults.
	Limits NormalizeLimits
	// Timeout is the wall-clock timeout; <= 0 falls back to DefaultNormalizeTimeout.
	Timeout time.Duration
	// WorkDir, when non-empty, sets the subprocess working directory (cmd.Dir),
	// HOME, and TMPDIR to this absolute directory path instead of the default
	// ("/" and SandboxExecutorConfig.HomeDir). Used for snapshot-bearing runs
	// where the converter has a non-zero RLIMIT_FSIZE and a private per-run
	// scratch directory that is removed after the run.
	WorkDir string
	// ExtraEnv supplies optional non-secret runtime tuning environment
	// variables appended to the from-scratch clean environment. Only keys in
	// allowedNormalizeExtraEnv (GOMEMLIMIT, GOGC) are accepted; any other key
	// is rejected.
	ExtraEnv map[string]string
	// MaxStdoutTotalBytes overrides the default total stdout byte cap
	// (MaxNormalizeStdoutTotalBytes = 64 MiB) for this request. Zero uses the
	// default; negative values are rejected. The per-line 1 MiB cap
	// (MaxNormalizeStdoutLineBytes) is always enforced.
	MaxStdoutTotalBytes int64
	// OnStdoutLine, when non-nil, receives each stdout line (without trailing
	// \n or \r\n) as it arrives, and NormalizeExecResult.StdoutLines is not
	// buffered. The byte slice passed to OnStdoutLine is only valid for the
	// duration of the call; callers must copy it if retaining it. Returning a
	// non-nil error cancels the run (killing the process group) and is
	// surfaced as Execute's returned error.
	//
	// The handler runs synchronously on the stdout reader and applies
	// backpressure; it must be fast because Timeout bounds the child process,
	// not the handler, and Execute returns only after the handler completes.
	// Panics inside OnStdoutLine are recovered, converted into a handler
	// error that cancels the run (killing the process group), and surfaced
	// from Execute so a handler panic never crashes the parent process.
	OnStdoutLine func([]byte) error
}

// NormalizeExecResult captures the outcome of a sandboxed normalizer execution.
type NormalizeExecResult struct {
	// StdoutLines holds each JSONL line emitted to stdout (without trailing \n or \r\n).
	StdoutLines [][]byte
	// Stderr holds captured stderr, truncated to MaxNormalizeStderrBytes.
	Stderr []byte
	// StderrTruncated is true if stderr exceeded MaxNormalizeStderrBytes.
	StderrTruncated bool
	// ExitCode is the process exit code (0 on success, -1 if signaled or not exited).
	ExitCode int
	// Signal is the terminating signal description when the process was killed by a signal.
	Signal string
	// PeakRSSBytes is the child process peak RSS in bytes from rusage.Maxrss.
	PeakRSSBytes int64
	// TimedOut is true if the invocation hit its wall-clock timeout and was killed.
	TimedOut bool
	// StdoutExceeded is true if stdout exceeded the per-line or total byte cap.
	StdoutExceeded bool
}

// NormalizeExecutor runs a trajectory normalizer command inside the sandbox.
type NormalizeExecutor interface {
	Execute(ctx context.Context, req NormalizeExecRequest) (*NormalizeExecResult, error)
}

// SandboxExecutorConfig configures a SandboxExecutor.
type SandboxExecutorConfig struct {
	// HomeDir is passed as HOME in the clean environment (contract D5).
	HomeDir string
	// WorkloadUID and WorkloadGID are the non-root UID/GID to drop to via
	// SysProcAttr.Credential. Both must be > 0 unless AllowCurrentNonRoot is
	// true and the current process is already non-root.
	WorkloadUID int
	WorkloadGID int
	// AllowCurrentNonRoot permits running the child without setting
	// SysProcAttr.Credential when the parent process is already non-root
	// (geteuid() > 0, e.g. inside a non-root, read-only-rootfs converter job
	// container without CAP_SETUID/CAP_SETGID).
	//
	// When this mode is active on Linux, NewSandboxExecutor sets
	// prctl(PR_SET_DUMPABLE, 0) on the parent process (process-wide) so the
	// same-UID child cannot read /proc/$PPID/{environ,fd,mem}. Note that
	// non-root mode provides resource limits only, with no filesystem, signal,
	// or identity separation: the child shares the parent's UID, and
	// RLIMIT_FSIZE=0 does not prevent unlinking, renaming, or O_TRUNC on
	// writable job-owned files. Process-group cleanup also only reaches
	// descendants that stay in the child's process group; a descendant that
	// calls setsid() or setpgid() leaves the group and is not killed (P7.5
	// untrusted exporters must add seccomp/cgroup containment).
	//
	// Fails closed when geteuid() == 0: a root process can never skip the
	// credential drop, even if AllowCurrentNonRoot is true.
	AllowCurrentNonRoot bool
	// SelfExe overrides rootexec.SelfExe() ("/proc/self/exe") when set. Must be
	// an absolute path; intended for tests pointing at a built sciontool binary.
	SelfExe string
}

// allowedNormalizeExtraEnv is the strict allowlist of non-secret runtime
// tuning variables that callers may pass via NormalizeExecRequest.ExtraEnv.
var allowedNormalizeExtraEnv = map[string]bool{
	"GOMEMLIMIT": true,
	"GOGC":       true,
}

// BuildNormalizeEnv builds the from-scratch environment for a normalizer
// subprocess per contract D5. Nothing from os.Environ() and no SCION_*
// variables pass through.
func BuildNormalizeEnv(homeDir string) []string {
	return []string{
		"HOME=" + homeDir,
		"LANG=C.UTF-8",
		"PATH=" + NormalizeExecPath,
		"PYTHONNOUSERSITE=1",
		"PYTHONDONTWRITEBYTECODE=1",
		"PYTHONSAFEPATH=1",
		"TZ=UTC",
	}
}

// BuildNormalizeEnvWithExtra builds the from-scratch environment plus
// validated extra runtime tuning variables from allowedNormalizeExtraEnv
// (GOMEMLIMIT, GOGC only). Any unlisted key, empty value, or value containing
// NUL/newline characters is rejected.
func BuildNormalizeEnvWithExtra(homeDir string, extra map[string]string) ([]string, error) {
	env := BuildNormalizeEnv(homeDir)
	if len(extra) == 0 {
		return env, nil
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		if !allowedNormalizeExtraEnv[k] {
			return nil, fmt.Errorf("trajectory normalize executor: ExtraEnv key %q is not in allowlist (only GOMEMLIMIT, GOGC permitted)", k)
		}
		v := extra[k]
		if v == "" || strings.ContainsAny(v, "\x00\r\n") {
			return nil, fmt.Errorf("trajectory normalize executor: ExtraEnv[%q] has invalid value", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+extra[k])
	}
	return env, nil
}

// cappedLineWriter splits stdout into lines while enforcing both a per-line
// byte cap and a total byte cap. When onLine is non-nil, lines are delivered
// in streaming fashion without buffering into lines; otherwise lines are
// accumulated in memory. When either cap is exceeded or onLine returns an
// error, onCancel is invoked once (typically to cancel the process context)
// and further bytes are drained without error so the child does not stall
// before SIGKILL lands.
type cappedLineWriter struct {
	mu         sync.Mutex
	maxLine    int
	maxTotal   int64
	total      int64
	buf        []byte
	lines      [][]byte
	onLine     func([]byte) error
	exceeded   bool
	handlerErr error
	cancelled  bool
	closed     bool
	onCancel   func()
}

func newCappedLineWriter(maxLine int, maxTotal int64, onLine func([]byte) error, onCancel func()) *cappedLineWriter {
	return &cappedLineWriter{
		maxLine:  maxLine,
		maxTotal: maxTotal,
		onLine:   onLine,
		onCancel: onCancel,
	}
}

func (w *cappedLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || w.exceeded || w.handlerErr != nil {
		return len(p), nil
	}

	if w.total+int64(len(p)) > w.maxTotal {
		w.exceeded = true
		w.buf = nil
		w.triggerCancelLocked()
		return len(p), nil
	}
	w.total += int64(len(p))

	rem := p
	for len(rem) > 0 {
		idx := bytes.IndexByte(rem, '\n')
		if idx < 0 {
			if len(w.buf)+len(rem) > w.maxLine {
				w.exceeded = true
				w.buf = nil
				w.triggerCancelLocked()
				return len(p), nil
			}
			w.buf = append(w.buf, rem...)
			break
		}
		chunk := rem[:idx]
		if len(w.buf)+len(chunk) > w.maxLine {
			w.exceeded = true
			w.buf = nil
			w.triggerCancelLocked()
			return len(p), nil
		}
		if w.onLine != nil {
			var line []byte
			if len(w.buf) == 0 {
				line = chunk
			} else {
				w.buf = append(w.buf, chunk...)
				line = w.buf
			}
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			err := w.callOnLine(line)
			w.buf = w.buf[:0]
			if err != nil {
				w.handlerErr = err
				w.buf = nil
				w.triggerCancelLocked()
				return len(p), nil
			}
		} else {
			line := make([]byte, len(w.buf)+len(chunk))
			copy(line, w.buf)
			copy(line[len(w.buf):], chunk)
			w.buf = w.buf[:0]
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			w.lines = append(w.lines, line)
		}
		rem = rem[idx+1:]
	}
	return len(p), nil
}

func (w *cappedLineWriter) callOnLine(line []byte) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("trajectory normalize executor: OnStdoutLine panicked: %v", r)
		}
	}()
	return w.onLine(line)
}

func (w *cappedLineWriter) triggerCancelLocked() {
	if w.cancelled {
		return
	}
	w.cancelled = true
	if w.onCancel != nil {
		w.onCancel()
	}
}

func (w *cappedLineWriter) finalize() ([][]byte, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.closed && !w.exceeded && w.handlerErr == nil && len(w.buf) > 0 {
		line := w.buf
		if line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if w.onLine != nil {
			if err := w.callOnLine(line); err != nil {
				w.handlerErr = err
				w.triggerCancelLocked()
			}
		} else {
			w.lines = append(w.lines, append([]byte(nil), line...))
		}
		w.buf = nil
	}
	w.closed = true
	return w.lines, w.exceeded, w.handlerErr
}

// cappedBuffer captures up to maxBytes and discards any excess without error.
type cappedBuffer struct {
	mu        sync.Mutex
	maxBytes  int
	buf       bytes.Buffer
	truncated bool
	closed    bool
}

func newCappedBuffer(maxBytes int) *cappedBuffer {
	return &cappedBuffer{maxBytes: maxBytes}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed {
		return len(p), nil
	}

	if b.buf.Len() < b.maxBytes {
		avail := b.maxBytes - b.buf.Len()
		if len(p) <= avail {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:avail])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *cappedBuffer) result() ([]byte, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.buf.Len() == 0 {
		return nil, b.truncated
	}
	return append([]byte(nil), b.buf.Bytes()...), b.truncated
}
