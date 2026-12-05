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

package hubsync

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util/logging/loglevel"
)

// captureWarnings redirects warnf output for the duration of the test.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	orig := warnOut
	warnOut = &buf
	t.Cleanup(func() { warnOut = orig })
	return &buf
}

// captureStderr returns what fn writes to os.Stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	fn()
	_ = w.Close()
	os.Stderr = orig
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	return buf.String()
}

// setLogLevel sets SCION_LOG_LEVEL for the test (clearing SCION_DEBUG,
// which the container may export) and makes the shared level state
// re-read it, restoring the state when the test ends.
func setLogLevel(t *testing.T, level string) {
	t.Helper()
	t.Setenv(loglevel.EnvLogLevel, level)
	t.Setenv(loglevel.EnvDebug, "")
	loglevel.Reset(false)
	t.Cleanup(func() { loglevel.Reset(false) })
}

// debugOff makes sure debug output is disabled for the test.
func debugOff(t *testing.T) {
	t.Helper()
	setLogLevel(t, "")
}

func TestDebugf_SilentByDefault(t *testing.T) {
	debugOff(t)
	warnings := captureWarnings(t)

	out := captureStderr(t, func() { debugf("sample debug message") })

	if out != "" {
		t.Errorf("expected no stderr output with debug off, got %q", out)
	}
	if warnings.Len() != 0 {
		t.Errorf("expected no warning, got %q", warnings.String())
	}
}

func TestDebugf_ShownWithDebugOn(t *testing.T) {
	setLogLevel(t, "info,hubsync=debug")

	out := captureStderr(t, func() { debugf("sample debug message") })

	if !strings.HasPrefix(out, "[hubsync] ") {
		t.Errorf("expected a [hubsync] debug line with debug on, got %q", out)
	}
}

func TestBestEffortFailure_PrintsWarningWithDebugOff(t *testing.T) {
	debugOff(t)
	warnings := captureWarnings(t)

	stderr := captureStderr(t, func() { warnf("best-effort failure: %s", "boom") })

	got := warnings.String()
	if !strings.Contains(got, "Warning: best-effort failure: boom") {
		t.Errorf("expected a warning, got %q", got)
	}
	if strings.Contains(stderr, "[hubsync]") {
		t.Errorf("expected no [hubsync] debug lines with debug off, got %q", stderr)
	}
}

func TestWarnf_DefaultsToCurrentStderr(t *testing.T) {
	orig := warnOut
	warnOut = nil
	t.Cleanup(func() { warnOut = orig })

	out := captureStderr(t, func() { warnf("probe %d", 1) })

	if out != "Warning: probe 1\n" {
		t.Errorf("warnf output = %q, want %q", out, "Warning: probe 1\n")
	}
}
