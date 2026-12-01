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

package hubtestutil_test

import (
	"bytes"
	"io"
	"log"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
)

func TestInstallDefaultSlog_RestorePreservesStderrAndStdlibLog(t *testing.T) {
	origSlog := slog.Default()
	origWriter, origFlags := log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origWriter)
		log.SetFlags(origFlags)
	})

	hubtestutil.InstallDefaultSlog()

	// Simulate the common test pattern: save slog.Default(), install a capture
	// handler, then restore only via slog.SetDefault(saved) without touching
	// stdlib log.SetOutput/log.SetFlags.
	var capture bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&capture, nil)))
	slog.Info("inside-capture")
	slog.SetDefault(saved)

	if !strings.Contains(capture.String(), "inside-capture") {
		t.Fatalf("expected capture buffer to receive in-scope log, got %q", capture.String())
	}

	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	slog.Info("after-restore-slog")
	log.Print("after-restore-stdlib-log")

	_ = w.Close()
	os.Stderr = origStderr
	stderrBytes, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatalf("io.ReadAll: %v", err)
	}
	stderrText := string(stderrBytes)

	if strings.Contains(capture.String(), "after-restore-slog") {
		t.Errorf("slog.Info after restore leaked into finished capture buffer: %q", capture.String())
	}
	if strings.Contains(capture.String(), "after-restore-stdlib-log") {
		t.Errorf("log.Print after restore leaked into finished capture buffer: %q", capture.String())
	}
	if !strings.Contains(stderrText, "INFO") || !strings.Contains(stderrText, "after-restore-slog") {
		t.Errorf("expected slog.Info line on stderr after restore, got %q", stderrText)
	}
	if !strings.Contains(stderrText, "after-restore-stdlib-log") {
		t.Errorf("expected stdlib log.Print line on stderr after restore, got %q", stderrText)
	}
}

func TestCaptureSlogHelpers_RestoreStdlibLogWriter(t *testing.T) {
	origSlog := slog.Default()
	origWriter, origFlags := log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.SetOutput(origWriter)
		log.SetFlags(origFlags)
	})

	helpers := []struct {
		name string
		fn   func(*testing.T) *bytes.Buffer
	}{
		{"CaptureSlog", hubtestutil.CaptureSlog},
		{"CaptureSlogDefault", hubtestutil.CaptureSlogDefault},
		{"InstallSentinelLogCapture", hubtestutil.InstallSentinelLogCapture},
	}

	for _, tc := range helpers {
		t.Run(tc.name, func(t *testing.T) {
			var outer bytes.Buffer
			log.SetOutput(&outer)
			log.SetFlags(log.LstdFlags)

			var inner *bytes.Buffer
			t.Run("capture", func(t *testing.T) {
				inner = tc.fn(t)
				slog.Info("inner-line")
			})

			if !strings.Contains(inner.String(), "inner-line") {
				t.Fatalf("expected inner buffer to capture log, got %q", inner.String())
			}

			log.Print("outer-after-cleanup")
			if strings.Contains(inner.String(), "outer-after-cleanup") {
				t.Errorf("stdlib log leaked into finished %s buffer: %q", tc.name, inner.String())
			}
			if !strings.Contains(outer.String(), "outer-after-cleanup") {
				t.Errorf("expected stdlib log to reach restored writer, got %q", outer.String())
			}
			if log.Flags() != log.LstdFlags {
				t.Errorf("expected log.Flags()=%d after cleanup, got %d", log.LstdFlags, log.Flags())
			}
		})
	}
}
