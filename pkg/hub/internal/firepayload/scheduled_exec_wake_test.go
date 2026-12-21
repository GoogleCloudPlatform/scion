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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduledExecPayload_WakeValidationAndRoundTrip(t *testing.T) {
	p := ScheduledExecPayload{
		AgentID: "agent-1",
		Command: []string{"echo", "ok"},
		Wake:    true,
	}
	require.NoError(t, p.Validate())
	raw, err := p.Encode()
	require.NoError(t, err)
	assert.Contains(t, raw, `"wake":true`)
	assert.True(t, ScheduledExecPayloadWakes(raw))

	decoded, err := DecodeScheduledExecPayload(raw)
	require.NoError(t, err)
	assert.True(t, decoded.Wake)

	pFalse := ScheduledExecPayload{
		AgentID: "agent-1",
		Command: []string{"echo", "ok"},
		Wake:    false,
	}
	require.NoError(t, pFalse.Validate())
	rawFalse, err := pFalse.Encode()
	require.NoError(t, err)
	assert.NotContains(t, rawFalse, `"wake"`)
	assert.False(t, ScheduledExecPayloadWakes(rawFalse))
	assert.False(t, ScheduledExecPayloadWakes(""))
	assert.False(t, ScheduledExecPayloadWakes("not json"))
}

func TestRedactExecPayload_PreservesWakeWithoutCommand(t *testing.T) {
	raw, err := (&ScheduledExecPayload{
		AgentID:        "agent-1",
		AgentName:      "worker-1",
		Command:        []string{"sh", "-c", "echo SECRET_VALUE"},
		TimeoutSeconds: 30,
		CaptureOutput:  "tail",
		Wake:           true,
	}).Encode()
	require.NoError(t, err)

	redacted := RedactExecPayload(raw)
	assert.NotContains(t, redacted, "SECRET_VALUE")
	var out RedactedExecPayload
	require.NoError(t, json.Unmarshal([]byte(redacted), &out))
	assert.True(t, out.CommandRedacted)
	assert.True(t, out.Wake)
	assert.Equal(t, "agent-1", out.AgentID)
	assert.Equal(t, 30, out.TimeoutSeconds)
	assert.Equal(t, "tail", out.CaptureOutput)
	assert.Equal(t, 3, out.Argc)
	assert.NotEmpty(t, out.CommandSHA256)

	rawNoWake, err := (&ScheduledExecPayload{
		AgentID: "agent-1",
		Command: []string{"true"},
	}).Encode()
	require.NoError(t, err)
	redactedNoWake := RedactExecPayload(rawNoWake)
	assert.NotContains(t, redactedNoWake, `"wake"`)
}
