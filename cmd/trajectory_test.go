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

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubTrajectoryHubClient struct {
	hubclient.Client
	traj hubclient.TrajectoryService
}

func (s *stubTrajectoryHubClient) Trajectories() hubclient.TrajectoryService { return s.traj }

type stubTrajectoryService struct {
	listRunsFn        func(ctx context.Context, agentID string, opts *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunsListResponse, error)
	listRunSessionsFn func(ctx context.Context, agentID, runID string, opts *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error)
	getDownloadFn     func(ctx context.Context, agentID, runID, sessionID string, opts *hubclient.TrajectoryDownloadOptions) (*telemetrycontract.TrajectorySessionATIFDownloadResponse, error)
	downloadURLFn     func(ctx context.Context, rawURL string) (io.ReadCloser, error)
}

func (s *stubTrajectoryService) ListRuns(ctx context.Context, agentID string, opts *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunsListResponse, error) {
	return s.listRunsFn(ctx, agentID, opts)
}

func (s *stubTrajectoryService) ListRunSessions(ctx context.Context, agentID, runID string, opts *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error) {
	return s.listRunSessionsFn(ctx, agentID, runID, opts)
}

func (s *stubTrajectoryService) GetSessionATIFDownload(ctx context.Context, agentID, runID, sessionID string, opts *hubclient.TrajectoryDownloadOptions) (*telemetrycontract.TrajectorySessionATIFDownloadResponse, error) {
	return s.getDownloadFn(ctx, agentID, runID, sessionID, opts)
}

func (s *stubTrajectoryService) DownloadSignedURL(ctx context.Context, rawURL string) (io.ReadCloser, error) {
	return s.downloadURLFn(ctx, rawURL)
}

func withStubTrajectoryClient(t *testing.T, svc hubclient.TrajectoryService) {
	t.Helper()
	origLoad := trajectoryLoadHubClient
	origResolve := trajectoryResolveAgentID
	trajectoryLoadHubClient = func() (hubclient.Client, bool, error) {
		return &stubTrajectoryHubClient{traj: svc}, false, nil
	}
	trajectoryResolveAgentID = func(_ context.Context, _ hubclient.Client, _ bool, ref string) (string, error) {
		return ref, nil
	}
	t.Cleanup(func() {
		trajectoryLoadHubClient = origLoad
		trajectoryResolveAgentID = origResolve
	})
}

func TestTrajectoryListCLI_RunsAndSessions(t *testing.T) {
	svc := &stubTrajectoryService{
		listRunsFn: func(_ context.Context, agentID string, _ *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunsListResponse, error) {
			return &telemetrycontract.TrajectoryRunsListResponse{
				AgentID:   agentID,
				ProjectID: "proj-1",
				Runs: []telemetrycontract.TrajectoryRunSummary{
					{RunID: "run-1", Harness: "claude", ConversionStatus: telemetrycontract.TrajectoryConversionStatusConverted, ParserVersion: "claude-1", InventorySeq: 3, SegmentCount: 3, RawBytes: 2048},
					{RunID: "run-2", Harness: "antigravity", ConversionStatus: telemetrycontract.TrajectoryConversionStatusNoConverter, SegmentCount: 1, RawBytes: 512},
				},
			}, nil
		},
		listRunSessionsFn: func(_ context.Context, agentID, runID string, _ *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error) {
			return &telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:           agentID,
				ProjectID:         "proj-1",
				RunID:             runID,
				ConversionStatus:  telemetrycontract.TrajectoryConversionStatusConverted,
				ParserVersion:     "claude-1",
				InventorySeq:      3,
				ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
				FileFormat:        telemetrycontract.ATIFFileFormatJSON,
				Sessions: []telemetrycontract.TrajectorySessionSummary{
					{SessionID: "sess-1", NativeRelativePath: ".claude/projects/-w/a.jsonl", StepCount: 7, NormalizeStatus: "ok", HasATIF: true},
				},
			}, nil
		},
	}
	withStubTrajectoryClient(t, svc)

	// Text runs list.
	var out bytes.Buffer
	cmd := newTrajectoryListCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"agent-1"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "run-1")
	assert.Contains(t, out.String(), "converted")
	assert.Contains(t, out.String(), "no_converter")

	// JSON sessions list.
	out.Reset()
	cmd2 := newTrajectoryListCmd()
	cmd2.SetOut(&out)
	cmd2.SetArgs([]string{"agent-1", "--run", "run-1", "--format", "json"})
	require.NoError(t, cmd2.Execute())
	var decoded telemetrycontract.TrajectoryRunSessionsResponse
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, "run-1", decoded.RunID)
	require.Len(t, decoded.Sessions, 1)
	assert.Equal(t, "sess-1", decoded.Sessions[0].SessionID)
}

func TestTrajectoryExportCLI_SingleAndWholeRun(t *testing.T) {
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, err := gzw.Write([]byte(`{"schema_version":"ATIF-v1.8","session_id":"sess-1","steps":[]}`))
	require.NoError(t, err)
	require.NoError(t, gzw.Close())
	gzBytes := gzBuf.Bytes()

	svc := &stubTrajectoryService{
		listRunSessionsFn: func(_ context.Context, agentID, runID string, _ *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error) {
			return &telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:          agentID,
				RunID:            runID,
				ConversionStatus: telemetrycontract.TrajectoryConversionStatusConverted,
				ParserVersion:    "claude-1",
				InventorySeq:     2,
				Sessions: []telemetrycontract.TrajectorySessionSummary{
					{SessionID: "sess-1", StepCount: 4, HasATIF: true},
					{SessionID: "sess-empty", StepCount: 0, HasATIF: false},
				},
			}, nil
		},
		getDownloadFn: func(_ context.Context, agentID, runID, sessionID string, _ *hubclient.TrajectoryDownloadOptions) (*telemetrycontract.TrajectorySessionATIFDownloadResponse, error) {
			return &telemetrycontract.TrajectorySessionATIFDownloadResponse{
				AgentID:           agentID,
				RunID:             runID,
				SessionID:         sessionID,
				ParserVersion:     "claude-1",
				InventorySeq:      2,
				ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
				FileFormat:        telemetrycontract.ATIFFileFormatJSON,
				ContentEncoding:   telemetrycontract.TrajectoryContentEncodingGzip,
				URL:               "https://example.invalid/signed/" + sessionID,
				Method:            "GET",
				ContentType:       "application/gzip",
			}, nil
		},
		downloadURLFn: func(_ context.Context, _ string) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(gzBytes)), nil
		},
	}
	withStubTrajectoryClient(t, svc)

	// 1. Single session to stdout with --gunzip.
	var out bytes.Buffer
	cmdStdout := newTrajectoryExportCmd()
	cmdStdout.SetOut(&out)
	cmdStdout.SetArgs([]string{"agent-1", "--run", "run-1", "--session", "sess-1", "--out", "-", "--gunzip"})
	require.NoError(t, cmdStdout.Execute())
	assert.Equal(t, `{"schema_version":"ATIF-v1.8","session_id":"sess-1","steps":[]}`, out.String())

	// 2. Whole-run export to temp directory with --format json.
	outDir := filepath.Join(t.TempDir(), "exported")
	out.Reset()
	cmdDir := newTrajectoryExportCmd()
	cmdDir.SetOut(&out)
	cmdDir.SetArgs([]string{"agent-1", "--run", "run-1", "--out", outDir, "--format", "json"})
	require.NoError(t, cmdDir.Execute())

	var summary trajectoryExportSummary
	require.NoError(t, json.Unmarshal(out.Bytes(), &summary))
	require.Len(t, summary.Exported, 1)
	assert.Equal(t, "sess-1", summary.Exported[0].SessionID)
	assert.Equal(t, []string{"sess-empty"}, summary.SkippedNoATIF)

	diskBytes, err := os.ReadFile(summary.Exported[0].Path)
	require.NoError(t, err)
	assert.Equal(t, gzBytes, diskBytes)
}

func TestTrajectoryCLI_ModeAndPlatformGates(t *testing.T) {
	assert.False(t, agentAllowed["trajectory"], "trajectory must remain human-only in agent mode")
	assert.False(t, agentAllowed["trajectory.list"], "trajectory.list must remain human-only in agent mode")
	assert.False(t, agentAllowed["trajectory.export"], "trajectory.export must remain human-only in agent mode")

	assert.True(t, windowsAllowed["trajectory"], "trajectory must be allowed on Windows")
	assert.True(t, windowsAllowed["trajectory.list"], "trajectory.list must be allowed on Windows")
	assert.True(t, windowsAllowed["trajectory.export"], "trajectory.export must be allowed on Windows")
}
