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
	"strings"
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

func TestTrajectoryExportCLI_OverwriteTruncatesAndCollisionsAreUnique(t *testing.T) {
	payloads := map[string][]byte{
		"a/b":   []byte("short-1"),
		"a_b-2": []byte("short-2"),
		"a:b":   []byte("short-3"),
		"abc":   []byte("lower-abc"),
		"ABC":   []byte("upper-ABC"),
	}
	svc := &stubTrajectoryService{
		listRunSessionsFn: func(_ context.Context, agentID, runID string, _ *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error) {
			return &telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:          agentID,
				RunID:            runID,
				ConversionStatus: telemetrycontract.TrajectoryConversionStatusConverted,
				ParserVersion:    "claude-1",
				InventorySeq:     1,
				Sessions: []telemetrycontract.TrajectorySessionSummary{
					{SessionID: "a/b", StepCount: 1, HasATIF: true},
					{SessionID: "a_b-2", StepCount: 1, HasATIF: true},
					{SessionID: "a:b", StepCount: 1, HasATIF: true},
					{SessionID: "abc", StepCount: 1, HasATIF: true},
					{SessionID: "ABC", StepCount: 1, HasATIF: true},
				},
			}, nil
		},
		getDownloadFn: func(_ context.Context, agentID, runID, sessionID string, _ *hubclient.TrajectoryDownloadOptions) (*telemetrycontract.TrajectorySessionATIFDownloadResponse, error) {
			return &telemetrycontract.TrajectorySessionATIFDownloadResponse{
				AgentID:           agentID,
				RunID:             runID,
				SessionID:         sessionID,
				ParserVersion:     "claude-1",
				InventorySeq:      1,
				ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV18,
				FileFormat:        telemetrycontract.ATIFFileFormatJSON,
				ContentEncoding:   "identity",
				URL:               sessionID,
				Method:            "GET",
				ContentType:       "application/json",
			}, nil
		},
		downloadURLFn: func(_ context.Context, rawURL string) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(payloads[rawURL])), nil
		},
	}
	withStubTrajectoryClient(t, svc)

	// 1. Overwrite an existing longer file: must not leave trailing bytes.
	target := filepath.Join(t.TempDir(), "existing.atif.json")
	require.NoError(t, os.WriteFile(target, []byte("LONGER-PREEXISTING-CONTENT-1234567890"), 0o600))
	var out bytes.Buffer
	cmdSingle := newTrajectoryExportCmd()
	cmdSingle.SetOut(&out)
	cmdSingle.SetArgs([]string{"agent-1", "--run", "run-1", "--session", "a/b", "--out", target})
	require.NoError(t, cmdSingle.Execute())
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, []byte("short-1"), got)

	// 2. Whole-run export with colliding sanitized IDs (including "-2" suffix
	// collision AND case-only variants "abc"/"ABC") must produce 5 distinct
	// files even under case-insensitive comparison (Windows/macOS).
	outDir := filepath.Join(t.TempDir(), "colliding")
	out.Reset()
	cmdAll := newTrajectoryExportCmd()
	cmdAll.SetOut(&out)
	cmdAll.SetArgs([]string{"agent-1", "--run", "run-1", "--out", outDir, "--format", "json"})
	require.NoError(t, cmdAll.Execute())

	var summary trajectoryExportSummary
	require.NoError(t, json.Unmarshal(out.Bytes(), &summary))
	require.Len(t, summary.Exported, 5)

	seenFoldedPaths := map[string]bool{}
	for _, f := range summary.Exported {
		folded := strings.ToLower(f.Path)
		assert.False(t, seenFoldedPaths[folded], "case-insensitive duplicate export path %s", f.Path)
		seenFoldedPaths[folded] = true
		data, err := os.ReadFile(f.Path)
		require.NoError(t, err)
		assert.Equal(t, payloads[f.SessionID], data)
	}
}

func TestTrajectoryExportCLI_ReleaseMismatchMidPaginationFails(t *testing.T) {
	calls := 0
	svc := &stubTrajectoryService{
		listRunSessionsFn: func(_ context.Context, agentID, runID string, _ *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error) {
			calls++
			if calls == 1 {
				return &telemetrycontract.TrajectoryRunSessionsResponse{
					AgentID:          agentID,
					RunID:            runID,
					ConversionStatus: telemetrycontract.TrajectoryConversionStatusConverted,
					ParserVersion:    "claude-1",
					InventorySeq:     1,
					Sessions:         []telemetrycontract.TrajectorySessionSummary{{SessionID: "s1", HasATIF: true}},
					NextCursor:       "page-2",
				}, nil
			}
			return &telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:          agentID,
				RunID:            runID,
				ConversionStatus: telemetrycontract.TrajectoryConversionStatusConverted,
				ParserVersion:    "claude-1",
				InventorySeq:     2,
				Sessions:         []telemetrycontract.TrajectorySessionSummary{{SessionID: "s2", HasATIF: true}},
			}, nil
		},
	}
	withStubTrajectoryClient(t, svc)

	cmd := newTrajectoryExportCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"agent-1", "--run", "run-1", "--out", t.TempDir()})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "release changed mid-pagination")
}

func TestTrajectoryListCLI_StripsANSIAndControlChars(t *testing.T) {
	svc := &stubTrajectoryService{
		listRunSessionsFn: func(_ context.Context, agentID, runID string, _ *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error) {
			return &telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:          agentID,
				RunID:            runID,
				ConversionStatus: telemetrycontract.TrajectoryConversionStatusParseFailed,
				FailureReason:    "\x1b[31mbad\x07\nreason\x1b[0m",
				Sessions: []telemetrycontract.TrajectorySessionSummary{
					{SessionID: "s\x1b[2J1", NativeRelativePath: ".claude/a\x00\x1b[1mb.jsonl", NormalizeStatus: "ok\r\n", StepCount: 1},
				},
			}, nil
		},
	}
	withStubTrajectoryClient(t, svc)

	var out bytes.Buffer
	cmd := newTrajectoryListCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"agent-1", "--run", "run-1"})
	require.NoError(t, cmd.Execute())
	assert.NotContains(t, out.String(), "\x1b")
	assert.NotContains(t, out.String(), "\x07")
	assert.Contains(t, out.String(), "badreason")
}

func TestTrajectoryCLI_ModeAndPlatformGates(t *testing.T) {
	assert.False(t, agentAllowed["trajectory"], "trajectory must remain human-only in agent mode")
	assert.False(t, agentAllowed["trajectory.list"], "trajectory.list must remain human-only in agent mode")
	assert.False(t, agentAllowed["trajectory.export"], "trajectory.export must remain human-only in agent mode")

	assert.True(t, windowsAllowed["trajectory"], "trajectory must be allowed on Windows")
	assert.True(t, windowsAllowed["trajectory.list"], "trajectory.list must be allowed on Windows")
	assert.True(t, windowsAllowed["trajectory.export"], "trajectory.export must be allowed on Windows")
}

func TestDefaultATIFSessionFilename_IgnoresUntrustedFileFormat(t *testing.T) {
	got := defaultATIFSessionFilename("sess-1", "json/../../victim/pwned", "", false)
	assert.Equal(t, "sess-1.atif.json", got)
	assert.NotContains(t, got, "/")
	assert.Equal(t, "sess-1.atif.json.gz", defaultATIFSessionFilename("sess-1", "../x", telemetrycontract.TrajectoryContentEncodingGzip, false))
	assert.Equal(t, "sess-1.atif.json", defaultATIFSessionFilename("sess-1", "", "", false))
	assert.Equal(t, "sess-1.atif.jsonl.gz", defaultATIFSessionFilename("sess-1", telemetrycontract.ATIFFileFormatJSONL, telemetrycontract.TrajectoryContentEncodingGzip, false))
	assert.Equal(t, "sess-1.atif.jsonl", defaultATIFSessionFilename("sess-1", telemetrycontract.ATIFFileFormatJSONL, telemetrycontract.TrajectoryContentEncodingGzip, true))
	assert.Equal(t, "sess-1.atif.jsonl", defaultATIFSessionFilename("sess-1", telemetrycontract.ATIFFileFormatJSONL, "identity", false))
}

func TestTrajectoryCLI_ATIFV20JSONLListAndExport(t *testing.T) {
	ndjson := "{\"type\":\"meta\",\"meta\":{\"schema_version\":\"ATIF-v2.0\",\"document_type\":\"trajectories\"}}\n" +
		"{\"type\":\"trajectory\",\"session_id\":\"sess-v2\",\"trajectory_id\":\"traj-1\",\"trajectory\":{\"agent\":{\"name\":\"claude-code\"}}}\n" +
		"{\"type\":\"step\",\"session_id\":\"sess-v2\",\"trajectory_id\":\"traj-1\",\"step\":{\"step_id\":1,\"source\":\"user\",\"content\":[{\"type\":\"text\",\"text\":\"hi\"}]}}\n"

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, err := gzw.Write([]byte(ndjson))
	require.NoError(t, err)
	require.NoError(t, gzw.Close())
	gzBytes := gzBuf.Bytes()

	svc := &stubTrajectoryService{
		listRunSessionsFn: func(_ context.Context, agentID, runID string, _ *hubclient.TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error) {
			return &telemetrycontract.TrajectoryRunSessionsResponse{
				AgentID:           agentID,
				ProjectID:         "proj-1",
				RunID:             runID,
				ConversionStatus:  telemetrycontract.TrajectoryConversionStatusConverted,
				ParserVersion:     "claude-2",
				InventorySeq:      1,
				ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
				FileFormat:        telemetrycontract.ATIFFileFormatJSONL,
				Sessions: []telemetrycontract.TrajectorySessionSummary{
					{
						SessionID:          "sess-v2",
						NativeRelativePath: ".claude/projects/-w/v2.jsonl",
						StepCount:          1,
						NormalizeStatus:    "ok",
						HasATIF:            true,
						ATIFSchemaVersion:  telemetrycontract.ATIFSchemaVersionV20,
						FileFormat:         telemetrycontract.ATIFFileFormatJSONL,
					},
				},
			}, nil
		},
		getDownloadFn: func(_ context.Context, agentID, runID, sessionID string, _ *hubclient.TrajectoryDownloadOptions) (*telemetrycontract.TrajectorySessionATIFDownloadResponse, error) {
			return &telemetrycontract.TrajectorySessionATIFDownloadResponse{
				AgentID:           agentID,
				RunID:             runID,
				SessionID:         sessionID,
				ParserVersion:     "claude-2",
				InventorySeq:      1,
				ATIFSchemaVersion: telemetrycontract.ATIFSchemaVersionV20,
				FileFormat:        telemetrycontract.ATIFFileFormatJSONL,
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

	// 1. trajectory list --run prints ATIF-v2.0 (jsonl) in text mode.
	var listOut bytes.Buffer
	listCmd := newTrajectoryListCmd()
	listCmd.SetOut(&listOut)
	listCmd.SetArgs([]string{"agent-1", "--run", "run-v2"})
	require.NoError(t, listCmd.Execute())
	assert.Contains(t, listOut.String(), "Schema: ATIF-v2.0 (jsonl)")

	// 2. trajectory export whole run writes <session>.atif.jsonl.gz by default.
	outDirGz := filepath.Join(t.TempDir(), "v2-gz")
	var expGzOut bytes.Buffer
	expGzCmd := newTrajectoryExportCmd()
	expGzCmd.SetOut(&expGzOut)
	expGzCmd.SetArgs([]string{"agent-1", "--run", "run-v2", "--out", outDirGz, "--format", "json"})
	require.NoError(t, expGzCmd.Execute())

	var sumGz trajectoryExportSummary
	require.NoError(t, json.Unmarshal(expGzOut.Bytes(), &sumGz))
	require.Len(t, sumGz.Exported, 1)
	assert.True(t, strings.HasSuffix(sumGz.Exported[0].Path, "sess-v2.atif.jsonl.gz"), "got path %q", sumGz.Exported[0].Path)
	assert.Equal(t, telemetrycontract.ATIFSchemaVersionV20, sumGz.Exported[0].ATIFSchemaVersion)
	assert.Equal(t, telemetrycontract.ATIFFileFormatJSONL, sumGz.Exported[0].FileFormat)
	assert.Equal(t, telemetrycontract.TrajectoryContentEncodingGzip, sumGz.Exported[0].ContentEncoding)
	diskGz, err := os.ReadFile(sumGz.Exported[0].Path)
	require.NoError(t, err)
	assert.Equal(t, gzBytes, diskGz)

	// 3. trajectory export --gunzip writes <session>.atif.jsonl with decompressed NDJSON.
	outDirPlain := filepath.Join(t.TempDir(), "v2-plain")
	var expPlainOut bytes.Buffer
	expPlainCmd := newTrajectoryExportCmd()
	expPlainCmd.SetOut(&expPlainOut)
	expPlainCmd.SetArgs([]string{"agent-1", "--run", "run-v2", "--out", outDirPlain, "--gunzip", "--format", "json"})
	require.NoError(t, expPlainCmd.Execute())

	var sumPlain trajectoryExportSummary
	require.NoError(t, json.Unmarshal(expPlainOut.Bytes(), &sumPlain))
	require.Len(t, sumPlain.Exported, 1)
	assert.True(t, strings.HasSuffix(sumPlain.Exported[0].Path, "sess-v2.atif.jsonl"), "got path %q", sumPlain.Exported[0].Path)
	assert.Equal(t, "identity", sumPlain.Exported[0].ContentEncoding)
	diskPlain, err := os.ReadFile(sumPlain.Exported[0].Path)
	require.NoError(t, err)
	assert.Equal(t, ndjson, string(diskPlain))
}
