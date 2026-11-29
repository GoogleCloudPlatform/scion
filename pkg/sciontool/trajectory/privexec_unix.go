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
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/procreap"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/rootexec"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/suppgroups"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

// newSnapshotProducer returns a SnapshotProducer that never parses agent-writable
// SQLite databases as root in-process. When sciontool runs as root (euid == 0),
// it re-execs "/proc/self/exe internal vacuum-sqlite" dropped to ownerUID:ownerGID
// with a clean rootexec environment (no secrets). If euid == 0 and no non-root
// ownerUID is configured, it fails closed with shipper.ErrRootSQLiteRefused.
// When already running as a non-root user, it returns nil so the shipper uses
// VacuumSQLiteSnapshot in-process.
func newSnapshotProducer(homeDir string, ownerUID, ownerGID int) shipper.SnapshotProducer {
	if os.Geteuid() != 0 {
		return nil
	}
	return func(ctx context.Context, srcPath, dstPath string) error {
		if ownerUID <= 0 {
			return shipper.ErrRootSQLiteRefused
		}
		selfExe := rootexec.SelfExe()
		cmd := exec.CommandContext(ctx, selfExe, "internal", "vacuum-sqlite", "--src", srcPath, "--dst", dstPath)
		cmd.Dir = homeDir
		cmd.Env = rootexec.Env("HOME=" + homeDir)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Credential: suppgroups.Credential(uint32(ownerUID), uint32(ownerGID)),
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := procreap.RunManaged(cmd); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("dropped-privilege vacuum-sqlite cancelled: %w", ctx.Err())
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

// newExportRunner returns an ExportRunner that executes an export rule's argv
// template directly (no shell) with {out} substituted, a clean environment
// (no secrets), a 60s timeout, and a live output-cap monitor. When running as
// root (euid == 0), it drops privileges to ownerUID:ownerGID (failing closed
// with shipper.ErrRootExportRefused if ownerUID <= 0).
func newExportRunner(homeDir string, ownerUID, ownerGID int) shipper.ExportRunner {
	return func(ctx context.Context, argv []string, dstPath string, maxBytes int64) error {
		if os.Geteuid() == 0 && ownerUID <= 0 {
			return shipper.ErrRootExportRefused
		}
		expanded, err := shipper.ExpandExportCommand(argv, dstPath)
		if err != nil {
			return err
		}

		runCtx, cancel := context.WithTimeout(ctx, shipper.DefaultExportTimeout)
		defer cancel()

		cmd := exec.CommandContext(runCtx, expanded[0], expanded[1:]...)
		cmd.Dir = homeDir
		cmd.Env = rootexec.Env("HOME=" + homeDir)
		sysProcAttr := &syscall.SysProcAttr{Setpgid: true}
		if os.Geteuid() == 0 {
			sysProcAttr.Credential = suppgroups.Credential(uint32(ownerUID), uint32(ownerGID))
		}
		cmd.SysProcAttr = sysProcAttr
		cmd.WaitDelay = 5 * time.Second
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}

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

		runErr := procreap.RunManaged(cmd)
		close(done)

		select {
		case <-capExceeded:
			return shipper.ErrExportOutputCapExceeded
		default:
		}

		if runErr != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("export command cancelled: %w", ctx.Err())
			}
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("export command timed out after %s: %w", shipper.DefaultExportTimeout, context.DeadlineExceeded)
			}
			return fmt.Errorf("export command failed: %w", runErr)
		}

		if maxBytes > 0 {
			if fi, serr := os.Lstat(dstPath); serr == nil && fi.Size() > maxBytes {
				return shipper.ErrExportOutputCapExceeded
			}
		}
		return nil
	}
}
