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

package firepayload

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
)

// ExecSummary is an exec run's non-secret outcome metadata without its command
// or captured output bytes: exit codes, durations, byte counts, capture mode
// and output status are non-secret.
type ExecSummary struct {
	Outcome      string     `json:"outcome"`
	ExitCode     *int       `json:"exitCode,omitempty"`
	DurationMS   *int64     `json:"durationMs,omitempty"`
	OutputBytes  *int64     `json:"outputBytes,omitempty"`
	CaptureMode  string     `json:"captureMode,omitempty"`
	OutputStatus string     `json:"outputStatus,omitempty"`
	StartedAt    time.Time  `json:"startedAt"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
}

// RedactedExecPayload is the payload an exec row shows a caller without
// live attach on its target.
type RedactedExecPayload struct {
	AgentID         string `json:"agentId,omitempty"`
	AgentName       string `json:"agentName,omitempty"`
	TimeoutSeconds  int    `json:"timeoutSeconds,omitempty"`
	CaptureOutput   string `json:"captureOutput,omitempty"`
	Wake            bool   `json:"wake,omitempty"`
	CommandRedacted bool   `json:"commandRedacted"`
	Argc            int    `json:"argc,omitempty"`
	CommandSHA256   string `json:"commandSha256,omitempty"`
}

// RedactExecPayload returns the redacted form of a stored exec payload.
// A payload that does not decode redacts to the bare marker: nothing of it
// is shown.
func RedactExecPayload(raw string) string {
	out := RedactedExecPayload{CommandRedacted: true}
	var p ScheduledExecPayload
	if err := json.Unmarshal([]byte(raw), &p); err == nil {
		out.AgentID, out.AgentName, out.TimeoutSeconds = p.AgentID, p.AgentName, p.TimeoutSeconds
		if p.CaptureOutput != "none" {
			out.CaptureOutput = p.CaptureOutput
		}
		out.Wake = p.Wake
		out.Argc = len(p.Command)
		out.CommandSHA256 = agentcontrol.ExecArgvDigest(p.Command)
	}
	b, _ := json.Marshal(out) // a fixed struct of strings and ints always encodes
	return string(b)
}

// ExecPayloadTarget returns the target agent ID of a stored exec payload,
// "" when it does not decode.
func ExecPayloadTarget(raw string) string {
	var p struct {
		AgentID string `json:"agentId"`
	}
	if json.Unmarshal([]byte(raw), &p) != nil {
		return ""
	}
	return p.AgentID
}

// PayloadHasExecContent reports whether raw carries exec payload fields
// ("command" or "timeoutSeconds", matched case-insensitively like
// encoding/json), even on a row whose claimed eventType is not "exec".
// Truncated/malformed JSON containing either key also matches so redaction
// fails closed.
func PayloadHasExecContent(raw string) bool {
	if raw == "" {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err == nil {
		for k := range obj {
			if strings.EqualFold(k, "command") || strings.EqualFold(k, "timeoutSeconds") {
				return true
			}
		}
		return false
	}
	lower := strings.ToLower(raw)
	return strings.Contains(lower, `"command"`) || strings.Contains(lower, `"timeoutseconds"`)
}
