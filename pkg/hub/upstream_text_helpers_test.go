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

package hub

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// upstreamMarker is the text the upstream-text tests plant in an upstream
// response: the tests assert it reaches the server log (neutralised) and
// never the client.
const upstreamMarker = "UPSTREAM-MARKER-7504"

// upstreamMarkerBody is an upstream response body carrying upstreamMarker,
// terminal control sequences, a forged log line and far more than
// upstreamTextMaxBytes of padding.
var upstreamMarkerBody = upstreamMarker + "\x1b[2J\r\nlevel=INFO msg=forged\u202e" + strings.Repeat("A", 8000)

// assertUpstreamTextRendered asserts that s carries upstreamMarker rendered
// by upstreamText: no raw control, line-break or bidi runes from
// upstreamMarkerBody, and the padding cut to the cap.
func assertUpstreamTextRendered(t *testing.T, s string) {
	t.Helper()
	if !strings.Contains(s, upstreamMarker) {
		t.Errorf("text does not carry the upstream marker: %q", s)
	}
	for _, raw := range []string{"\x1b", "\r", "\n", "\u202e"} {
		if strings.Contains(s, raw) {
			t.Errorf("text carries raw %q: %q", raw, s)
		}
	}
	if n := strings.Count(s, "A"); n > upstreamTextMaxBytes {
		t.Errorf("text carries %d bytes of padding, want at most %d", n, upstreamTextMaxBytes)
	}
}

// TestUpstreamText_MarkerBody checks the shared marker body the handler
// tests use renders as assertUpstreamTextRendered expects.
func TestUpstreamText_MarkerBody(t *testing.T) {
	assertUpstreamTextRendered(t, upstreamText(upstreamMarkerBody))
}

// captureUpstreamLog routes the default slog logger to a JSON buffer for the
// rest of the test. Tests using it must not run in parallel.
func captureUpstreamLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// upstreamLogErrors returns the "error" attribute of every captured log
// record whose message is msg.
func upstreamLogErrors(t *testing.T, buf *bytes.Buffer, msg string) []string {
	t.Helper()
	var out []string
	for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
		var rec struct {
			Msg   string `json:"msg"`
			Error string `json:"error"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Msg == msg {
			out = append(out, rec.Error)
		}
	}
	return out
}

// assertLoggedOnceRendered asserts exactly one captured record with message
// msg, whose error attribute carries upstreamMarker rendered by
// upstreamText.
func assertLoggedOnceRendered(t *testing.T, buf *bytes.Buffer, msg string) {
	t.Helper()
	errs := upstreamLogErrors(t, buf, msg)
	if len(errs) != 1 {
		t.Fatalf("got %d %q log records, want 1; log:\n%s", len(errs), msg, buf.String())
	}
	assertUpstreamTextRendered(t, errs[0])
}
