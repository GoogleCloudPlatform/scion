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

package substrate

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
)

const (
	// MaxLogsBytes caps the raw log bytes read and returned by
	// GET /scion/v1/logs, matching maxOutputBytes for /scion/v1/exec.
	// Exported so pkg/runtime can derive its client-side HTTP response body
	// cap from this single authoritative limit.
	MaxLogsBytes int64 = 4 * 1024 * 1024

	// MaxLogsLines caps the optional ?lines=N query parameter on
	// GET /scion/v1/logs, matching pkg/api.MaxAgentLogTail.
	MaxLogsLines = 10000

	// agentLogFilename is the fixed log file inside the scion user's home
	// directory that GET /scion/v1/logs reads. Never derived from request
	// parameters or workload-mutable environment variables.
	agentLogFilename = "agent.log"

	// logFileRefusedMsg is the fixed, path-free response body when the target
	// log file fails symlink, hardlink, or regular-file safety checks.
	logFileRefusedMsg = "agent log file refused: must be a regular single-link file"
)

// errLogFileRefused marks a target log path that failed symlink, hardlink,
// containment, or non-regular-file checks and must be rejected fail-closed.
var errLogFileRefused = errors.New("substrate: log file refused")

func (s *Server) resolveLogPath() string {
	if s.logPath != "" {
		return s.logPath
	}
	return filepath.Join(agentHomeDir, agentLogFilename)
}

func (s *Server) effectiveMaxLogsBytes() int64 {
	if s.maxLogsBytes > 0 {
		return s.maxLogsBytes
	}
	return MaxLogsBytes
}

// parseLogsLines validates the optional ?lines=N query parameter on
// GET /scion/v1/logs. Absent, empty, or "0" means no line limit (return up to
// MaxLogsBytes). Multiple values, negative values, non-integers, or values
// exceeding MaxLogsLines are rejected.
func parseLogsLines(q url.Values) (int, error) {
	vals, exists := q["lines"]
	if !exists || len(vals) == 0 {
		return 0, nil
	}
	if len(vals) > 1 {
		return 0, fmt.Errorf("invalid lines parameter: duplicate parameter")
	}
	raw := vals[0]
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > MaxLogsLines {
		return 0, fmt.Errorf("invalid lines parameter: must be an integer between 0 and %d", MaxLogsLines)
	}
	return n, nil
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !s.authorizeControlToken(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, "invalid query string", http.StatusBadRequest)
		return
	}
	lines, err := parseLogsLines(q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")

	content, truncated, err := readLogFileTail(s.resolveLogPath(), s.effectiveMaxLogsBytes(), lines)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			writeJSON(w, http.StatusOK, LogsResponse{Logs: "", Truncated: false})
			return
		case errors.Is(err, errLogFileRefused):
			log.Warn("substrate-serve: refused to read agent log: %v", redactErr(err))
			http.Error(w, logFileRefusedMsg, http.StatusUnprocessableEntity)
			return
		case errors.Is(err, errors.ErrUnsupported):
			http.Error(w, "logs are not supported on this platform", http.StatusNotImplemented)
			return
		default:
			log.Error("substrate-serve: failed to read agent log: %v", redactErr(err))
			http.Error(w, "failed to read agent log", http.StatusInternalServerError)
			return
		}
	}

	writeJSON(w, http.StatusOK, LogsResponse{
		Logs:      content,
		Truncated: truncated,
	})
}

// trimTailAfterSeek strips the leading probe byte read at offset-1 and, if
// the seek landed mid-line, drops the partial first line so the returned tail
// begins on a complete line boundary. When no internal newline exists in the
// tail window (a single unbroken line longer than maxBytes), it preserves the
// tail bytes and trims only leading UTF-8 continuation bytes so multi-byte
// runes are not corrupted.
func trimTailAfterSeek(buf []byte) (tail []byte, startedOnLineBoundary bool) {
	if len(buf) <= 1 {
		return nil, false
	}
	prevByte := buf[0]
	tail = buf[1:]
	if prevByte == '\n' {
		return tail, true
	}
	if idx := bytes.IndexByte(tail, '\n'); idx >= 0 && idx < len(tail)-1 {
		return tail[idx+1:], true
	}
	return trimLeadingUTF8Continuation(tail), false
}

// applyLineTail slices data to its last lines lines (when lines > 0) and
// computes whether the byte cap truncated the requested output.
//
// When truncatedAtEnd is true (rare concurrent growth past maxBytes while
// reading from offset 0), the newest tail could not be reached and truncated is
// always true. When byteCappedFromStart is true (the file exceeded maxBytes so
// the read began mid-file), truncated is false if lines > 0 and data already
// contains at least lines complete lines starting on a clean line boundary;
// otherwise truncated is true.
func applyLineTail(data []byte, lines int, byteCappedFromStart, startedOnLineBoundary, truncatedAtEnd bool) (string, bool) {
	if lines <= 0 {
		return string(data), byteCappedFromStart || truncatedAtEnd
	}

	tailed, lineCount := tailLinesBytes(data, lines)
	if truncatedAtEnd {
		return string(tailed), true
	}
	if !byteCappedFromStart {
		return string(tailed), false
	}
	// If we dropped at least one full line from data (lineCount > lines), the
	// remaining `lines` lines are strictly after the dropped line and therefore
	// guaranteed complete. If lineCount == lines, they are complete iff data
	// itself started on a clean line boundary.
	if lineCount > lines || (lineCount == lines && startedOnLineBoundary) {
		return string(tailed), false
	}
	return string(tailed), true
}

// tailLinesBytes returns the last n lines of data (preserving line endings and
// trailing newline presence) along with the total number of lines present in
// data. When n <= 0 or data has at most n lines, data is returned unchanged.
func tailLinesBytes(data []byte, n int) ([]byte, int) {
	if len(data) == 0 {
		return data, 0
	}
	end := len(data)
	// Ignore a single trailing newline when counting lines so "a\nb\n" counts
	// as 2 lines rather than 3 (matching runtimebroker.tailLines).
	if data[end-1] == '\n' {
		end--
	}
	lines := 1
	cutPos := 0
	foundCut := false
	for i := end - 1; i >= 0; i-- {
		if data[i] == '\n' {
			if n > 0 && !foundCut && lines == n {
				cutPos = i + 1
				foundCut = true
			}
			lines++
		}
	}
	if n > 0 && foundCut {
		return data[cutPos:], lines
	}
	return data, lines
}

// trimLeadingUTF8Continuation skips at most utf8.UTFMax-1 leading UTF-8
// continuation bytes left behind by a mid-character byte cut.
func trimLeadingUTF8Continuation(b []byte) []byte {
	limit := min(len(b), utf8.UTFMax-1)
	i := 0
	for i < limit && !utf8.RuneStart(b[i]) {
		i++
	}
	return b[i:]
}

// trimTrailingIncompleteUTF8 removes an incomplete trailing UTF-8 rune left
// behind by a right-hand byte cut.
func trimTrailingIncompleteUTF8(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	start := len(b) - 1
	for start > 0 && len(b)-start < utf8.UTFMax && !utf8.RuneStart(b[start]) {
		start--
	}
	if !utf8.FullRune(b[start:]) {
		return b[:start]
	}
	return b
}
