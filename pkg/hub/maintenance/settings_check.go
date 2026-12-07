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

package maintenance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/rebuildpreflight"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
)

const (
	defaultSettingsCheckProbeTimeout = 10 * time.Second
	defaultSettingsCheckRunTimeout   = 30 * time.Second
	defaultSettingsCheckWaitDelay    = 5 * time.Second
)

// runCandidateSettingsCheck invokes the candidate scion binary's own
// database-free settings check (`scion server preflight --settings-only
// --format json`) before install and writes its findings to logger.
//
// Most findings, timeouts, or errors from the candidate binary are logged as
// warnings and never fail the update (ptone/scion#7653). As an exception
// (D5, ptone/scion#11167), a `block` finding whose code starts with "broker."
// fails the update before the binary swap so nothing changes on disk. When the
// candidate is an older binary that does not support `--settings-only`, it
// falls back to the running binary's SettingsCheck (when configured).
func (e *BinaryUpdateExecutor) runCandidateSettingsCheck(ctx context.Context, logger io.Writer, bin string) error {
	probeTimeout := e.settingsCheckProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = defaultSettingsCheckProbeTimeout
	}
	waitDelay := e.settingsCheckWaitDelay
	if waitDelay <= 0 {
		waitDelay = defaultSettingsCheckWaitDelay
	}

	probeCtx, cancelProbe := context.WithTimeout(ctx, probeTimeout)
	var probeOut, probeErr bytes.Buffer
	probeExecErr := execPreflightCmd(probeCtx, bin, []string{"server", "preflight", "--help"}, os.Environ(), os.TempDir(), waitDelay, &probeOut, &probeErr)
	cancelProbe()
	if err := ctx.Err(); err != nil {
		return err
	}

	if probeExecErr != nil || !strings.Contains(probeOut.String(), "--settings-only") {
		if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			_, _ = fmt.Fprintln(logger)
			_, _ = fmt.Fprintf(logger, "Note: probing target binary for settings check timed out after %s.\n", probeTimeout)
			if e.settings != nil {
				preflight.WriteSettingsCheck(logger, e.settings())
			}
			return nil
		}
		if e.settings != nil {
			_, _ = fmt.Fprintln(logger)
			_, _ = fmt.Fprintln(logger, "Note: target binary does not support 'server preflight --settings-only'; falling back to the running binary's settings check.")
			preflight.WriteSettingsCheck(logger, e.settings())
		}
		return nil
	}

	runTimeout := e.settingsCheckTimeout
	if runTimeout <= 0 {
		runTimeout = defaultSettingsCheckRunTimeout
	}
	args := []string{"server", "preflight", "--settings-only", "--format", "json"}
	if e.configPath != "" {
		args = append(args, "-c", e.configPath)
	}

	runCtx, cancelRun := context.WithTimeout(ctx, runTimeout)
	stdoutCap := rebuildpreflight.NewCappedWriter(rebuildpreflight.MaxStdoutBytes)
	stderrCap := rebuildpreflight.NewCapture()
	runErr := execPreflightCmd(runCtx, bin, args, os.Environ(), os.TempDir(), waitDelay, stdoutCap, stderrCap)
	cancelRun()
	if err := ctx.Err(); err != nil {
		return err
	}

	_, _ = fmt.Fprintln(logger)
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		_, _ = fmt.Fprintln(logger, "==> Settings check (required settings that are unset; warnings only)")
		_, _ = fmt.Fprintf(logger, "WARNING: target binary's settings check timed out after %s; continuing update.\n\n", runTimeout)
		return nil
	}

	var rep preflight.Report
	if !stdoutCap.Oversize() && len(stdoutCap.Bytes()) > 0 && json.Unmarshal(stdoutCap.Bytes(), &rep) == nil && rep.Version == preflight.ReportVersion {
		preflight.WriteSettingsCheck(logger, rep.Findings)
		var brokerBlocks []string
		for _, f := range rep.Findings {
			if f.Severity == preflight.SeverityBlock && strings.HasPrefix(f.Code, "broker.") {
				brokerBlocks = append(brokerBlocks, f.Code)
			}
		}
		if len(brokerBlocks) > 0 {
			return fmt.Errorf("update blocked by broker layout check (%s); resolve the findings above before retrying", strings.Join(brokerBlocks, ", "))
		}
		return nil
	}

	_, _ = fmt.Fprintln(logger, "==> Settings check (required settings that are unset; warnings only)")
	switch {
	case runErr != nil:
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			_, _ = fmt.Fprintf(logger, "WARNING: target binary's settings check exited with status %d without a readable report; continuing update.\n\n", exitErr.ExitCode())
		} else {
			_, _ = fmt.Fprintf(logger, "WARNING: target binary's settings check could not run (%v); continuing update.\n\n", runErr)
		}
	case stdoutCap.Oversize():
		_, _ = fmt.Fprintln(logger, "WARNING: target binary's settings check output exceeded size limit; continuing update.")
		_, _ = fmt.Fprintln(logger)
	default:
		_, _ = fmt.Fprintln(logger, "WARNING: target binary's settings check returned an unreadable report; continuing update.")
		_, _ = fmt.Fprintln(logger)
	}
	return nil
}
