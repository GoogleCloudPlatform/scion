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

package hubtestutil

import (
	"log"
	"log/slog"
	"os"
	"testing"
)

// stderrWriter forwards writes to the current os.Stderr so tests that
// temporarily swap os.Stderr (e.g., via os.Pipe) still observe default slog
// output instead of writing to a stale *os.File captured at TestMain time.
type stderrWriter struct{}

func (stderrWriter) Write(p []byte) (int, error) {
	return os.Stderr.Write(p)
}

// InstallDefaultSlog replaces Go's initial *slog.defaultHandler with a concrete
// *slog.TextHandler writing to os.Stderr.
//
// Go's slog.SetDefault(l) redirects stdlib log.Default() to l's handler only
// when l.Handler() is not the initial *defaultHandler. When a test saves
// orig := slog.Default() (holding *defaultHandler), installs a capture logger,
// and later restores slog.SetDefault(orig), stdlib log.Default() remains wired
// to the finished test's capture handler — and because *defaultHandler writes
// through log.Default(), all subsequent slog.Info/Warn/Error calls in the test
// binary are silently swallowed by that dead capture buffer.
//
// Installing a concrete *slog.TextHandler in RunTestMain ensures every test's
// saved default is non-*defaultHandler, so restoring slog.SetDefault(orig)
// also rebinds log.Default() back to stderr.
func InstallDefaultSlog() {
	slog.SetDefault(slog.New(slog.NewTextHandler(stderrWriter{}, nil)))
}

// CaptureSlog replaces the default slog logger with one that writes to a
// mutex-guarded buffer and returns the buffer. Restores the original logger
// (and stdlib log writer/flags) on cleanup.
//
// Call this BEFORE constructing a Server (or anything else that snapshots
// slog.Default() into a fixed subsystem logger, e.g. logging.Subsystem).
// Capturing after construction can leave the test's absence assertions
// vacuous: see pkg/hub's requireLogCaptureLive.
func CaptureSlog(t *testing.T) *SyncBuffer {
	t.Helper()
	var buf SyncBuffer
	handler := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	original := slog.Default()
	origWriter, origFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() {
		slog.SetDefault(original)
		log.SetOutput(origWriter)
		log.SetFlags(origFlags)
	})
	return &buf
}

// CaptureSlogDefault swaps slog's default logger for a text handler writing
// to a mutex-guarded buffer, and restores the previous default (and stdlib
// log writer/flags) on test cleanup.
func CaptureSlogDefault(t *testing.T) *SyncBuffer {
	t.Helper()
	var buf SyncBuffer
	prev := slog.Default()
	prevWriter, prevFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	})
	return &buf
}

// InstallSentinelLogCapture points the slog default logger at an in-memory
// mutex-guarded buffer, at Debug level so the debug-only logging of pkg/hub's
// brokerHTTPTransport is captured too, and restores the previous default
// logger (and stdlib log writer/flags) on test cleanup.
func InstallSentinelLogCapture(t *testing.T) *SyncBuffer {
	t.Helper()
	var buf SyncBuffer
	prev := slog.Default()
	prevWriter, prevFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	})
	return &buf
}

// RecordAttrs flattens a slog.Record's top-level attributes (including nested
// groups, dotted) into a map for easy lookup in assertions.
func RecordAttrs(r slog.Record) map[string]any {
	out := map[string]any{}
	var walk func(prefix string, a slog.Attr)
	walk = func(prefix string, a slog.Attr) {
		key := a.Key
		if prefix != "" {
			key = prefix + "." + a.Key
		}
		// Resolve LogValuer values (e.g. principal.CredentialDecoration.LogValue())
		// before inspecting Kind: a captured record from a bare handler like
		// pkg/hub's capturingHandler never resolves them itself (only the standard
		// Text/JSON handlers do that internally when formatting).
		a.Value = a.Value.Resolve()
		if a.Value.Kind() == slog.KindGroup {
			for _, ga := range a.Value.Group() {
				walk(key, ga)
			}
			return
		}
		out[key] = a.Value.Any()
	}
	r.Attrs(func(a slog.Attr) bool {
		walk("", a)
		return true
	})
	return out
}

// FindRecord returns the last record in records whose message is msg.
func FindRecord(records []slog.Record, msg string) (slog.Record, bool) {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Message == msg {
			return records[i], true
		}
	}
	return slog.Record{}, false
}

// RecordAttr reads a single attribute off a captured record.
func RecordAttr(r slog.Record, key string) (slog.Value, bool) {
	var found slog.Value
	var ok bool
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == key {
			found, ok = a.Value, true
			return false
		}
		return true
	})
	return found, ok
}
