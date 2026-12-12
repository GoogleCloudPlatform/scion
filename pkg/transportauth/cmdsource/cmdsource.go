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

// Package cmdsource provides the os/exec subprocess runner for
// transportauth.CommandSource (SCION_TRANSPORT_TOKEN_CMD / --token-cmd).
// It lives in a subpackage (like transportauth/adcsource) so pkg/transportauth
// itself never imports os/exec and sciontool's PID-1 import graph remains free
// of raw exec.Cmd calls.
package cmdsource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
)

const (
	// defaultCommandWaitDelay bounds how long exec.Cmd waits for orphaned
	// grandchild processes to close inherited stdio pipes after termination.
	defaultCommandWaitDelay = 2 * time.Second

	// maxCommandStdoutBytes bounds a credential helper's stdout response.
	maxCommandStdoutBytes = 64 << 10

	// maxCommandStderrBytes bounds captured stderr for diagnostics.
	maxCommandStderrBytes = 4 << 10
)

func init() {
	if transportauth.DefaultCommandRunner == nil {
		transportauth.DefaultCommandRunner = Run
	}
}

// New creates a transportauth.CommandSource wired with this package's
// subprocess runner.
func New(raw string, opts ...transportauth.CommandSourceOption) (*transportauth.CommandSource, error) {
	return transportauth.NewCommandSource(raw, opts...)
}

// Run executes a parsed credential helper argv directly (never through a shell)
// with a bounded timeout, WaitDelay, and capped stdout/stderr buffers.
func Run(argv []string, timeout time.Duration) (string, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return "", errors.New("transport token command is empty")
	}
	if timeout <= 0 {
		timeout = transportauth.DefaultCommandTimeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// Executed directly with parsed argv — never through a shell.
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = defaultCommandWaitDelay
	stdout := &limitedBuffer{limit: maxCommandStdoutBytes}
	stderr := &limitedBuffer{limit: maxCommandStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("transport token command %q timed out after %s", argv[0], timeout)
		}
		detail := formatCommandStderr(stderr.String())
		if detail != "" {
			return "", fmt.Errorf("transport token command %q failed: %w (%s)", argv[0], err, detail)
		}
		return "", fmt.Errorf("transport token command %q failed: %w", argv[0], err)
	}
	if stdout.truncated {
		return "", fmt.Errorf("transport token command %q output exceeded %d bytes", argv[0], maxCommandStdoutBytes)
	}
	return stdout.String(), nil
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	rem := b.limit - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else {
		b.truncated = true
	}
	// Report full write so the child process does not fail with EPIPE before we inspect exit status.
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }

func formatCommandStderr(s string) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	runes := []rune(s)
	if len(runes) > 200 {
		return string(runes[:200]) + "..."
	}
	return s
}
