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

//go:build unix

package trajectory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/procreap"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/suppgroups"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

const (
	// maxChildStderrBytes bounds stderr captured from dropped-privilege
	// vacuum-sqlite and export children so an agent-UID process cannot grow
	// root memory by flooding stderr.
	maxChildStderrBytes = 64 << 10
)

// vacuumTimeout bounds a single dropped-privilege SQLite VACUUM INTO step
// (further bounded by the parent round context's deadline).
var vacuumTimeout = 60 * time.Second

// vacuumWaitDelay bounds how long cmd.Wait waits for stderr pipe EOF after
// the vacuum-sqlite child exits or is killed, so a grandchild holding fd 2
// open cannot hang root's Wait while state.lock is held.
var vacuumWaitDelay = 5 * time.Second

// privexecGeteuid is os.Geteuid, replaceable in tests to exercise root
// fail-closed owner checks without requiring euid 0.
var privexecGeteuid = os.Geteuid

// childStderrBuffer implements io.Writer, retaining at most limit bytes while
// discarding excess input without returning an error so child stderr writes
// never block or fail with EPIPE.
type childStderrBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (c *childStderrBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if rem := c.limit - c.buf.Len(); rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = c.buf.Write(p)
	}
	return origLen, nil
}

func (c *childStderrBuffer) String() string {
	return c.buf.String()
}

// newSnapshotProducer returns a SnapshotProducer that never parses agent-writable
// SQLite databases as root in-process. When sciontool runs as root (euid == 0),
// it re-execs "/proc/self/exe internal vacuum-sqlite" dropped to ownerUID:ownerGID
// with a clean rootexec environment (no secrets), a per-step timeout bounded by
// the round deadline, capped stderr capture, and --max-bytes so the child
// enforces RLIMIT_FSIZE at the OS level. If euid == 0 and ownerUID/ownerGID do
// not both pass suppgroups.ShouldDropPrivileges, it fails closed with
// shipper.ErrRootSQLiteRefused. When already running as a non-root user, it
// returns nil so the shipper uses VacuumSQLiteSnapshot in-process.
func newSnapshotProducer(homeDir string, ownerUID, ownerGID int) shipper.SnapshotProducer {
	if privexecGeteuid() != 0 {
		return nil
	}
	return func(ctx context.Context, srcPath, dstPath string) error {
		if !suppgroups.ShouldDropPrivileges(ownerUID, ownerGID) {
			return shipper.ErrRootSQLiteRefused
		}
		selfExe := rootexec.SelfExe()
		args := []string{"internal", "vacuum-sqlite", "--src", srcPath, "--dst", dstPath}
		if maxBytes := shipper.SnapshotMaxBytesFromContext(ctx); maxBytes > 0 {
			args = append(args, "--max-bytes", strconv.FormatInt(maxBytes, 10))
		}
		if allowedTables := shipper.SnapshotAllowedTablesFromContext(ctx); len(allowedTables) > 0 {
			args = append(args, "--allow-tables", strings.Join(allowedTables, ","))
		}
		if schemaProfile := shipper.SnapshotSchemaProfileFromContext(ctx); schemaProfile != "" {
			args = append(args, "--schema-profile", schemaProfile)
		}
		vacCtx, cancel := context.WithTimeout(ctx, vacuumTimeout)
		defer cancel()
		cmd := exec.CommandContext(vacCtx, selfExe, args...)
		cmd.Dir = homeDir
		cmd.Env = rootexec.Env("HOME=" + homeDir)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Setpgid:    true,
			Credential: suppgroups.Credential(uint32(ownerUID), uint32(ownerGID)),
		}
		stderr := &childStderrBuffer{limit: maxChildStderrBytes}
		cmd.Stderr = stderr
		cmd.WaitDelay = vacuumWaitDelay
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		if err := procreap.RunManaged(cmd); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("dropped-privilege vacuum-sqlite cancelled: %w", ctx.Err())
			}
			if errors.Is(vacCtx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("dropped-privilege vacuum-sqlite timed out after %s: %w", vacuumTimeout, context.DeadlineExceeded)
			}
			if isSIGXFSZ(err) || strings.Contains(stderr.String(), shipper.ErrSnapshotCapExceeded.Error()) {
				return shipper.ErrSnapshotCapExceeded
			}
			if strings.Contains(stderr.String(), shipper.ErrSnapshotNoAllowlistedTables.Error()) {
				return shipper.ErrSnapshotNoAllowlistedTables
			}
			if strings.Contains(stderr.String(), shipper.ErrSnapshotSchemaMismatch.Error()) {
				msg := strings.TrimSpace(stderr.String())
				return fmt.Errorf("%w: %s", shipper.ErrSnapshotSchemaMismatch, msg)
			}
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				return fmt.Errorf("dropped-privilege vacuum-sqlite failed: %w: %s", err, msg)
			}
			return fmt.Errorf("dropped-privilege vacuum-sqlite failed: %w", err)
		}
		return nil
	}
}

// resolveExportExecutable resolves ExportCommand[0] without consulting the
// parent process's ambient PATH:
//   - Absolute paths are used directly.
//   - Relative paths containing '/' (e.g. "./foo") are refused.
//   - Bare command names are resolved strictly against rootexec.SearchPath
//     (the same PATH passed in the child's rootexec.Env).
func resolveExportExecutable(cmd0 string) (string, error) {
	if cmd0 == "" {
		return "", errors.New("shipper: export_command[0] is empty")
	}
	if filepath.IsAbs(cmd0) {
		return cmd0, nil
	}
	if strings.ContainsRune(cmd0, '/') {
		return "", fmt.Errorf("shipper: export_command[0] %q must be an absolute path or bare command name", cmd0)
	}
	for _, dir := range rootexec.SearchPath {
		cand := filepath.Join(dir, cmd0)
		fi, err := os.Stat(cand)
		if err == nil && !fi.IsDir() && fi.Mode().Perm()&0o111 != 0 {
			return cand, nil
		}
	}
	return "", fmt.Errorf("shipper: export_command[0] %q not found in %s", cmd0, strings.Join(rootexec.SearchPath, ":"))
}

func isSIGXFSZ(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ProcessState == nil {
		return false
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGXFSZ
}

// newExportRunner returns an ExportRunner that executes an export rule's argv
// template directly (no shell) with {out} substituted, a clean environment
// (no secrets), a 60s timeout, RLIMIT_FSIZE + live output-cap monitoring, and
// process-group teardown (both on cancel and after normal exit). When running
// as root (euid == 0), it drops privileges to ownerUID:ownerGID (failing closed
// with shipper.ErrRootExportRefused if !suppgroups.ShouldDropPrivileges(ownerUID, ownerGID)).
func newExportRunner(homeDir string, ownerUID, ownerGID int) shipper.ExportRunner {
	return func(ctx context.Context, argv []string, dstPath string, maxBytes int64) error {
		if privexecGeteuid() == 0 && !suppgroups.ShouldDropPrivileges(ownerUID, ownerGID) {
			return shipper.ErrRootExportRefused
		}
		expanded, err := shipper.ExpandExportCommand(argv, dstPath)
		if err != nil {
			return err
		}
		exePath, err := resolveExportExecutable(expanded[0])
		if err != nil {
			return err
		}
		selfExe := rootexec.SelfExe()

		// Re-exec self via "internal exec-export" so the dropped-privilege child
		// lowers its own RLIMIT_FSIZE before calling syscall.Exec on exePath.
		// Setting RLIMIT_FSIZE in-child works in root containers without
		// CAP_SYS_RESOURCE and eliminates any Start->prlimit race window.
		args := []string{"internal", "exec-export"}
		if maxBytes > 0 {
			args = append(args, "--max-bytes", strconv.FormatInt(maxBytes, 10))
		}
		args = append(args, "--", exePath)
		args = append(args, expanded[1:]...)

		runCtx, cancel := context.WithTimeout(ctx, shipper.DefaultExportTimeout)
		defer cancel()

		cmd := exec.CommandContext(runCtx, selfExe, args...)
		cmd.Dir = homeDir
		cmd.Env = rootexec.Env("HOME=" + homeDir)
		sysProcAttr := &syscall.SysProcAttr{Setpgid: true}
		if privexecGeteuid() == 0 {
			sysProcAttr.Credential = suppgroups.Credential(uint32(ownerUID), uint32(ownerGID))
		}
		cmd.SysProcAttr = sysProcAttr
		cmd.WaitDelay = 5 * time.Second
		// Use an explicit pipe (*os.File) for stderr instead of an io.Writer so
		// cmd.Wait() returns immediately when the leader exits even if a
		// background grandchild inherited stderr; the immediate process-group
		// SIGKILL right after Wait() closes the write end and unblocks stderrDone.
		stderr := &childStderrBuffer{limit: maxChildStderrBytes}
		stderrR, stderrW, pipeErr := os.Pipe()
		var stderrDone chan struct{}
		if pipeErr == nil {
			cmd.Stderr = stderrW
			stderrDone = make(chan struct{})
			go func() {
				defer close(stderrDone)
				_, _ = io.Copy(stderr, stderrR)
				_ = stderrR.Close()
			}()
		}
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}

		var tok *procreap.Token
		startErr := procreap.Gated(func() error {
			if serr := cmd.Start(); serr != nil {
				return serr
			}
			tok = procreap.RegisterManagedPID(cmd.Process.Pid)
			return nil
		})
		if stderrW != nil {
			_ = stderrW.Close()
		}
		if startErr != nil {
			if stderrDone != nil {
				<-stderrDone
			}
			return fmt.Errorf("start export command: %w", startErr)
		}
		pid := cmd.Process.Pid
		defer procreap.UnregisterManagedPID(cmd.Process.Pid, tok)

		capExceeded := make(chan struct{}, 1)
		done := make(chan struct{})
		if maxBytes > 0 {
			go func() {
				ticker := time.NewTicker(100 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-done:
						return
					case <-runCtx.Done():
						return
					case <-ticker.C:
						if fi, serr := os.Lstat(dstPath); serr == nil && fi.Size() > maxBytes {
							select {
							case capExceeded <- struct{}{}:
							default:
							}
							cancel()
							return
						}
					}
				}
			}()
		}

		runErr := cmd.Wait()
		close(done)
		// Kill the entire process group even after a normal exit so any
		// background grandchildren left behind by the exporter cannot survive.
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		if stderrDone != nil {
			// Bound stderr draining so a grandchild that escaped the process
			// group (e.g. via setsid) and kept fd 2 open cannot block the
			// runner or hold state.lock past the export/round deadline.
			drainTimeout := 2 * time.Second
			if dl, ok := runCtx.Deadline(); ok {
				if rem := time.Until(dl); rem < drainTimeout {
					drainTimeout = max(rem, 0)
				}
			}
			if drainTimeout <= 0 {
				_ = stderrR.Close()
				<-stderrDone
			} else {
				timer := time.NewTimer(drainTimeout)
				select {
				case <-stderrDone:
					timer.Stop()
				case <-timer.C:
					_ = stderrR.Close()
					<-stderrDone
				}
			}
		}

		select {
		case <-capExceeded:
			return shipper.ErrSnapshotCapExceeded
		default:
		}

		if runErr != nil {
			if isSIGXFSZ(runErr) {
				return shipper.ErrSnapshotCapExceeded
			}
			if ctx.Err() != nil {
				return fmt.Errorf("export command cancelled: %w", ctx.Err())
			}
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("export command timed out after %s: %w", shipper.DefaultExportTimeout, context.DeadlineExceeded)
			}
			if msg := strings.TrimSpace(stderr.String()); msg != "" {
				return fmt.Errorf("export command failed: %w: %s", runErr, msg)
			}
			return fmt.Errorf("export command failed: %w", runErr)
		}

		if maxBytes > 0 {
			if fi, serr := os.Lstat(dstPath); serr == nil && fi.Size() > maxBytes {
				return shipper.ErrSnapshotCapExceeded
			}
		}
		return nil
	}
}
