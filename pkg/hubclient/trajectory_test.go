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

package hubclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTrajectoryService(t *testing.T) {
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agents/ag-1/trajectory/runs":
			assert.Equal(t, "10", r.URL.Query().Get("limit"))
			assert.Equal(t, "cur-1", r.URL.Query().Get("cursor"))
			_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectoryRunsListResponse{
				AgentID:   "ag-1",
				ProjectID: "proj-1",
				Runs: []telemetrycontract.TrajectoryRunSummary{
					{RunID: "run-1", Harness: "claude", ConversionStatus: telemetrycontract.TrajectoryConversionStatusConverted, ParserVersion: "claude-1", InventorySeq: 2},
				},
			})
		case "/api/v1/agents/ag-1/trajectory/runs/run-1/sessions":
			assert.Equal(t, "25", r.URL.Query().Get("limit"))
			_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:          "ag-1",
				ProjectID:        "proj-1",
				RunID:            "run-1",
				ConversionStatus: telemetrycontract.TrajectoryConversionStatusConverted,
				ParserVersion:    "claude-1",
				InventorySeq:     2,
				Sessions: []telemetrycontract.TrajectorySessionSummary{
					{SessionID: "sess-1", StepCount: 5, HasATIF: true},
				},
			})
		case "/api/v1/agents/ag-1/trajectory/runs/run-1/sessions/sess-1/download":
			assert.Equal(t, "claude-1", r.URL.Query().Get("parser_version"))
			assert.Equal(t, "2", r.URL.Query().Get("inventory_seq"))
			_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySessionATIFDownloadResponse{
				AgentID:           "ag-1",
				RunID:             "run-1",
				SessionID:         "sess-1",
				ParserVersion:     "claude-1",
				InventorySeq:      2,
				ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
				FileFormat:        telemetrycontract.ATIFFileFormatJSON,
				ContentEncoding:   telemetrycontract.TrajectoryContentEncodingGzip,
				URL:               ts.URL + "/signed-atif",
				Method:            http.MethodGet,
				ContentType:       "application/gzip",
			})
		case "/signed-atif":
			assert.Empty(t, r.Header.Get("Authorization"), "signed URL download must not send Hub Authorization header")
			_, _ = w.Write([]byte("fake-gzip-bytes"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	c, err := New(ts.URL, WithBearerToken("secret-token"))
	require.NoError(t, err)

	ctx := context.Background()
	runsResp, err := c.Trajectories().ListRuns(ctx, "ag-1", &TrajectoryListOptions{Limit: 10, Cursor: "cur-1"})
	require.NoError(t, err)
	require.Len(t, runsResp.Runs, 1)
	assert.Equal(t, "run-1", runsResp.Runs[0].RunID)

	sessResp, err := c.Trajectories().ListRunSessions(ctx, "ag-1", "run-1", &TrajectoryListOptions{Limit: 25})
	require.NoError(t, err)
	require.Len(t, sessResp.Sessions, 1)
	assert.Equal(t, "sess-1", sessResp.Sessions[0].SessionID)

	seq := 2
	dlResp, err := c.Trajectories().GetSessionATIFDownload(ctx, "ag-1", "run-1", "sess-1", &TrajectoryDownloadOptions{
		ParserVersion: "claude-1",
		InventorySeq:  &seq,
	})
	require.NoError(t, err)
	assert.Equal(t, ts.URL+"/signed-atif", dlResp.URL)

	rc, err := c.Trajectories().DownloadSignedURL(ctx, dlResp.URL)
	require.NoError(t, err)
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	assert.Equal(t, "fake-gzip-bytes", string(got))
}

func TestDownloadSignedURL_ErrorBodyIsSanitizedAndCapped(t *testing.T) {
	body := "\x1b[31mboom\x1b[0m\r\n" + strings.Repeat("A", 3000)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()
	c, err := New(ts.URL)
	require.NoError(t, err)
	_, err = c.Trajectories().DownloadSignedURL(context.Background(), ts.URL+"/x")
	require.Error(t, err)
	msg := err.Error()
	for _, r := range msg {
		assert.False(t, unicode.IsControl(r), "control char %q in error", r)
	}
	assert.Contains(t, msg, "403")
	assert.Less(t, len(msg), 700)
}
