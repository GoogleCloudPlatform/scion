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

package convjob

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// fakeClaudeExecutor speaks the v1 §2 stdio protocol without importing any
// converter implementation package. It reads the spooled native files from
// disk, verifies they are readable, and emits deterministic usage_record,
// atif_step, session_meta, parsed_offsets, and state lines.
type fakeClaudeExecutor struct {
	calls          atomic.Int64
	panicOnRunID   string
	failOnRunID    string
	emitInvalidRow bool
}

func (f *fakeClaudeExecutor) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	f.calls.Add(1)

	var in converterRequest
	if err := json.Unmarshal(req.Input, &in); err != nil {
		return nil, fmt.Errorf("decode request: %w", err)
	}
	if f.panicOnRunID != "" && in.Run.RunID == f.panicOnRunID {
		panic("simulated converter panic")
	}
	if f.failOnRunID != "" && in.Run.RunID == f.failOnRunID {
		return &trajectory.NormalizeExecResult{
			ExitCode: 1,
			Stderr:   []byte("simulated parse failure"),
		}, nil
	}

	var lines [][]byte
	offsets := make(map[string]int64, len(in.Artifacts))

	for idx, art := range in.Artifacts {
		rawBytes, err := os.ReadFile(art.Path)
		if err != nil {
			return &trajectory.NormalizeExecResult{
				ExitCode: 1,
				Stderr:   []byte("read spool: " + err.Error()),
			}, nil
		}
		offsets[art.Key] = int64(len(rawBytes))

		sessionID := fmt.Sprintf("sess-%s-%d", in.Run.RunID, idx+1)
		stepID := 0
		sc := bufio.NewScanner(bytes.NewReader(rawBytes))
		for sc.Scan() {
			text := strings.TrimSpace(sc.Text())
			if text == "" {
				continue
			}
			var rec struct {
				Kind      string `json:"kind"`
				ReqID     string `json:"req_id"`
				MsgID     string `json:"msg_id"`
				TS        string `json:"ts"`
				Input     int64  `json:"input"`
				Output    int64  `json:"output"`
				CacheRead int64  `json:"cache_read"`
				Text      string `json:"text"`
			}
			if err := json.Unmarshal([]byte(text), &rec); err != nil {
				continue
			}
			stepID++
			if rec.Kind == "user" {
				stepObj := map[string]any{
					"type":       "atif_step",
					"session_id": sessionID,
					"step": map[string]any{
						"step_id": stepID,
						"source":  "user",
						"message": rec.Text,
						"extra": map[string]any{
							"scion": map[string]any{
								"scion_input_channel": "initial_task",
							},
						},
					},
				}
				b, _ := json.Marshal(stepObj)
				lines = append(lines, b)
			} else {
				// Emit a usage_record (including an untrusted hub_id dimension
				// to verify dimension stripping).
				u := map[string]any{
					"type":                  "usage_record",
					"hub_id":                "evil-untrusted-hub",
					"session_id":            sessionID,
					"native_request_id_raw": rec.ReqID,
					"dedupe_key":            fmt.Sprintf("%s:%s:%s", in.Harness, rec.MsgID, rec.ReqID),
					"event_ts":              rec.TS,
					"model":                 "claude-sonnet-4-6",
					"model_source":          "event",
					"service_tier":          "standard",
					"status":                "ok",
					"calls":                 1,
					"input":                 rec.Input,
					"output":                rec.Output,
					"cache_read":            rec.CacheRead,
					"cache_write":           0,
					"input_derivation":      "reported",
					"token_status":          "reported",
				}
				ub, _ := json.Marshal(u)
				lines = append(lines, ub)

				stepObj := map[string]any{
					"type":       "atif_step",
					"session_id": sessionID,
					"step": map[string]any{
						"step_id":    stepID,
						"source":     "agent",
						"model_name": "claude-sonnet-4-6",
						"message":    rec.Text,
						"metrics": map[string]any{
							"prompt_tokens":     rec.Input + rec.CacheRead,
							"completion_tokens": rec.Output,
							"cached_tokens":     rec.CacheRead,
						},
					},
				}
				sb, _ := json.Marshal(stepObj)
				lines = append(lines, sb)
			}
		}

		if f.emitInvalidRow {
			lines = append(lines, []byte(`{"type":"usage_record","session_id":"`+sessionID+`","dedupe_key":"claude:bad","event_ts":"not-a-ts","status":"ok","calls":1,"token_status":"reported"}`))
		}

		meta := map[string]any{
			"type":                 "session_meta",
			"session_id":           sessionID,
			"native_relative_path": art.Key,
			"agent": map[string]any{
				"name":       "claude",
				"version":    in.HarnessVersion,
				"model_name": "claude-sonnet-4-6",
			},
			"is_subagent":       false,
			"parent_session_id": nil,
		}
		mb, _ := json.Marshal(meta)
		lines = append(lines, mb)
	}

	po, _ := json.Marshal(map[string]any{"type": "parsed_offsets", "offsets": offsets})
	lines = append(lines, po)
	st, _ := json.Marshal(map[string]any{"type": "state", "state": map[string]any{}})
	lines = append(lines, st)

	if req.OnStdoutLine != nil {
		for _, l := range lines {
			if err := req.OnStdoutLine(l); err != nil {
				return nil, err
			}
		}
		return &trajectory.NormalizeExecResult{ExitCode: 0}, nil
	}

	return &trajectory.NormalizeExecResult{
		StdoutLines: lines,
		ExitCode:    0,
	}, nil
}

// recordingStorage wraps storage.Storage to record Upload order, count
// Downloads, and inject auth errors.
type recordingStorage struct {
	storage.Storage
	mu          sync.Mutex
	uploadOrder []string
	downloads   []string
	failAuth    bool
}

func (r *recordingStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	if r.failAuth {
		return nil, storage.ErrAccessDenied
	}
	obj, err := r.Storage.Upload(ctx, objectPath, reader, opts)
	if err == nil {
		r.mu.Lock()
		r.uploadOrder = append(r.uploadOrder, objectPath)
		r.mu.Unlock()
	}
	return obj, err
}

func (r *recordingStorage) Download(ctx context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	if r.failAuth {
		return nil, nil, storage.ErrAccessDenied
	}
	r.mu.Lock()
	r.downloads = append(r.downloads, objectPath)
	r.mu.Unlock()
	return r.Storage.Download(ctx, objectPath)
}

func (r *recordingStorage) List(ctx context.Context, opts storage.ListOptions) (*storage.ListResult, error) {
	if r.failAuth {
		return nil, storage.ErrAccessDenied
	}
	return r.Storage.List(ctx, opts)
}

func (r *recordingStorage) resetOrder() {
	r.mu.Lock()
	r.uploadOrder = nil
	r.mu.Unlock()
}

func (r *recordingStorage) resetDownloads() {
	r.mu.Lock()
	r.downloads = nil
	r.mu.Unlock()
}

func (r *recordingStorage) downloadedPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.downloads...)
}

func (r *recordingStorage) order() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.uploadOrder...)
}

type testSegmentSpec struct {
	hubID       string
	projectID   string
	agentID     string
	runID       string
	harness     string
	relPath     string
	generation  int
	byteStart   int64
	raw         []byte
	committedAt time.Time
	v2          bool
	corruptSHA  bool
	omitManif   bool
}

func writeRawSegment(t *testing.T, store storage.Storage, sp testSegmentSpec) string {
	t.Helper()
	ctx := context.Background()

	objPath := telemetrycontract.TrajectoryRawObjectPath(
		sp.hubID, sp.projectID, sp.agentID, sp.runID, sp.harness, sp.relPath, sp.generation, sp.byteStart,
	)

	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	if _, err := gz.Write(sp.raw); err != nil {
		t.Fatalf("gzip raw: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	gzBytes := gzBuf.Bytes()

	rawSum := sha256.Sum256(sp.raw)
	rawSHA := hex.EncodeToString(rawSum[:])
	if sp.corruptSHA {
		rawSHA = strings.Repeat("0", 64)
	}
	compSum := sha256.Sum256(gzBytes)
	compSHA := hex.EncodeToString(compSum[:])

	zero := int64(0)
	if _, err := store.Upload(ctx, objPath, bytes.NewReader(gzBytes), storage.UploadOptions{
		ContentType:       "application/gzip",
		IfGenerationMatch: &zero,
	}); err != nil {
		t.Fatalf("upload segment %s: %v", objPath, err)
	}
	chtimesLocalObject(t, store, objPath, sp.committedAt)
	if sp.omitManif {
		return objPath
	}

	m := map[string]any{
		"schema_version":       "1",
		"hub_id":               sp.hubID,
		"project_id":           sp.projectID,
		"agent_id":             sp.agentID,
		"run_id":               sp.runID,
		"harness":              sp.harness,
		"harness_config":       "claude-default",
		"template":             "developer",
		"native_relative_path": sp.relPath,
		"artifact_kind":        telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		"generation":           sp.generation,
		"byte_start":           sp.byteStart,
		"byte_end":             sp.byteStart + int64(len(sp.raw)),
		"raw_sha256":           rawSHA,
		"compressed_size":      int64(len(gzBytes)),
		"compressed_sha256":    compSHA,
		"content_encoding":     telemetrycontract.TrajectoryContentEncodingGzip,
		"object_path":          objPath,
		"committed_at":         sp.committedAt.UTC().Format(time.RFC3339Nano),
		"manifest_digest":      "",
	}
	if sp.v2 {
		m["schema_version"] = "2"
		m["origin_hub_id"] = sp.hubID
		m["billing_user_id"] = "user-42"
		m["launch_id"] = "launch-" + sp.runID
		m["agent_slug"] = "dev-" + sp.agentID
		m["parent_agent_id"] = "coord-1"
		m["harness_config_digest"] = "sha256:hcdigest"
		m["template_digest"] = "sha256:tpldigest"
		m["labels_at_launch"] = map[string]string{"area": "tokenomics", "env": "test"}
		m["harness_version"] = "2.1.296"
	}

	mBytes, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	manPath := telemetrycontract.TrajectoryRawManifestPath(objPath)
	if _, err := store.Upload(ctx, manPath, bytes.NewReader(mBytes), storage.UploadOptions{
		ContentType:       "application/json",
		IfGenerationMatch: &zero,
	}); err != nil {
		t.Fatalf("upload manifest %s: %v", manPath, err)
	}
	chtimesLocalObject(t, store, manPath, sp.committedAt)
	return objPath
}

// chtimesLocalObject aligns a LocalStorage object's mtime with the synthetic
// committedAt timestamp so LocalStorage.List's Created/Updated timestamps match
// the test's fake clock instead of wall-clock time. Without this, listing-only
// --settle pre-filtering compares real wall-clock mtimes against fake Now.
func chtimesLocalObject(t *testing.T, store storage.Storage, objPath string, ts time.Time) {
	t.Helper()
	if ts.IsZero() {
		return
	}
	loc, ok := store.(*storage.LocalStorage)
	if !ok {
		return
	}
	utc := ts.UTC()
	if err := os.Chtimes(loc.ObjectFSPath(objPath), utc, utc); err != nil {
		t.Fatalf("chtimes %s: %v", objPath, err)
	}
}

func readAllObject(t *testing.T, store storage.Storage, path string) []byte {
	t.Helper()
	rc, _, err := store.Download(context.Background(), path)
	if err != nil {
		t.Fatalf("Download(%s): %v", path, err)
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll(%s): %v", path, err)
	}
	return b
}

func gunzipBytes(t *testing.T, gzData []byte) []byte {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(gzData))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = r.Close() }()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("gunzip read: %v", err)
	}
	return out
}

// TestConvertJob_SectionD_EndToEnd covers every contract-v3 §D assertion:
// paths, deterministic bytes on reconvert, no writes on third run, concurrent
// double-run, corrupted segment fault isolation, --settle, later-appended
// snapshot producing higher seq without touching old release, and v1 manifest
// producing attribution_incomplete=true.
func TestConvertJob_SectionD_EndToEnd(t *testing.T) {
	const hubID = "hub-e2e"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "",
		LocalPath: rootDir,
	})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	recStore := &recordingStorage{Storage: loc}

	// Base timestamps: committed on 2026-11-26, job runs on 2026-11-28 (2 days
	// later) to prove dt= uses newest manifest committed_at, NOT wall clock.
	tCommit := time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC)
	tUnsettled := time.Date(2026, 11, 28, 11, 30, 0, 0, time.UTC)
	tNow := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	const relPath = ".claude/projects/-workspace/sess-main.jsonl"
	seg1Raw := []byte(
		`{"kind":"user","text":"hello world"}` + "\n" +
			`{"kind":"assistant","req_id":"req_1","msg_id":"msg_1","ts":"2026-11-26T14:55:00Z","input":100,"output":40,"cache_read":200,"text":"hi there"}` + "\n",
	)
	seg2Raw := []byte(
		// Duplicate dedupe_key with higher output to verify per-channel max merge.
		`{"kind":"assistant","req_id":"req_1","msg_id":"msg_1","ts":"2026-11-26T14:55:00Z","input":100,"output":55,"cache_read":200,"text":"hi there updated"}` + "\n",
	)

	// Run 1: v2 manifest, 2 contiguous segments, settled.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-1", agentID: "agent-1", runID: "run-v2",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: seg1Raw, committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-1", agentID: "agent-1", runID: "run-v2",
		harness: "claude", relPath: relPath, generation: 0, byteStart: int64(len(seg1Raw)),
		raw: seg2Raw, committedAt: tCommit.Add(5 * time.Minute), v2: true,
	})
	// Uncommitted segment (no .manifest.json) must be ignored by discovery.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-1", agentID: "agent-1", runID: "run-v2",
		harness: "claude", relPath: ".claude/projects/-workspace/uncommitted.jsonl", generation: 0, byteStart: 0,
		raw: []byte(`{"kind":"user","text":"uncommitted"}` + "\n"), committedAt: tCommit.Add(6 * time.Minute), omitManif: true,
	})

	// Run 2: v1 manifest (P5-era), 1 segment, settled.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-1", agentID: "agent-2", runID: "run-v1",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: seg1Raw, committedAt: tCommit, v2: false,
	})

	// Run 3: corrupted raw_sha256 -> must fail ONLY this run (parse_failed).
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-1", agentID: "agent-3", runID: "run-corrupt",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: seg1Raw, committedAt: tCommit, v2: true, corruptSHA: true,
	})

	// Run 4: unsettled (committed 30m ago, settle=2h) -> must be skipped_unsettled.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-1", agentID: "agent-4", runID: "run-unsettled",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: seg1Raw, committedAt: tUnsettled, v2: true,
	})

	exec := &fakeClaudeExecutor{}
	baseOpts := Options{
		Storage:          recStore,
		HubID:            hubID,
		BaseURI:          "file://" + rootDir,
		Settle:           2 * time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tNow },
		Executor:         exec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake/converter"}, nil },
		ConverterVersion: "test-v1",
	}

	// --- Pass 1: initial conversion ---
	recStore.resetOrder()
	sum1, err := Run(context.Background(), baseOpts)
	if err != nil {
		t.Fatalf("Run 1 error: %v", err)
	}
	if sum1.DiscoveredRuns != 4 {
		t.Fatalf("DiscoveredRuns = %d, want 4", sum1.DiscoveredRuns)
	}
	if sum1.ConvertedRuns != 2 || sum1.ParseFailedRuns != 1 || sum1.SkippedRuns != 1 {
		t.Fatalf("Run 1 counts: converted=%d parse_failed=%d skipped=%d, want 2/1/1",
			sum1.ConvertedRuns, sum1.ParseFailedRuns, sum1.SkippedRuns)
	}
	if sum1.ExitCode() != ExitCodeParseFailed {
		t.Fatalf("ExitCode = %d, want %d", sum1.ExitCode(), ExitCodeParseFailed)
	}

	// Verify strict write order for run-v2: usage_records -> run_inventory -> atif -> marker.
	order := recStore.order()
	var v2Writes []string
	for _, p := range order {
		if strings.Contains(p, "run-v2") {
			v2Writes = append(v2Writes, p)
		}
	}
	if len(v2Writes) != 4 {
		t.Fatalf("run-v2 write count = %d, want 4: %v", len(v2Writes), v2Writes)
	}
	if !strings.Contains(v2Writes[0], "/analytics/v1/usage_records/dt=2026-11-26/") ||
		!strings.Contains(v2Writes[1], "/analytics/v1/run_inventories/dt=2026-11-26/") ||
		!strings.Contains(v2Writes[2], ".pclaude-1.s2.atif.json.gz") ||
		!strings.HasSuffix(v2Writes[3], "/sessions.pclaude-1.s2.json") {
		t.Fatalf("unexpected write order for run-v2:\n%v", v2Writes)
	}

	// Verify run-v2 usage_records contents (contract-v3 §E: first-seen kept on
	// duplicate dedupe_key, duplicate counted in stats; rid1 hash, stamped v2
	// dims, deterministic capture_ts).
	usageRaw := gunzipBytes(t, readAllObject(t, loc, v2Writes[0]))
	usageLines := bytes.Split(bytes.TrimSpace(usageRaw), []byte("\n"))
	if len(usageLines) != 1 {
		t.Fatalf("expected 1 deduplicated usage_record row, got %d", len(usageLines))
	}
	var uRow map[string]any
	if err := json.Unmarshal(usageLines[0], &uRow); err != nil {
		t.Fatalf("unmarshal usage_record: %v", err)
	}
	if uRow["hub_id"] != hubID {
		t.Errorf("hub_id = %v, want %q (untrusted hub_id must be stripped)", uRow["hub_id"], hubID)
	}
	if uRow["output"] != float64(40) {
		t.Errorf("output = %v, want 40 (first-seen kept on duplicate dedupe_key per §E)", uRow["output"])
	}
	if uRow["context_input_total"] != float64(300) {
		t.Errorf("context_input_total = %v, want 300", uRow["context_input_total"])
	}
	if uRow["native_request_id"] != telemetrycontract.NativeRequestIDHashForHarness("claude", "req_1") {
		t.Errorf("native_request_id = %v", uRow["native_request_id"])
	}
	if uRow["capture_ts"] != tCommit.Add(5*time.Minute).UTC().Format(time.RFC3339Nano) {
		t.Errorf("capture_ts = %v, want deterministic newest committed_at", uRow["capture_ts"])
	}
	if uRow["launch_id"] != "launch-run-v2" || uRow["agent_slug"] != "dev-agent-1" || uRow["release_seq"] != float64(2) {
		t.Errorf("unexpected v2 stamped dims: launch_id=%v agent_slug=%v release_seq=%v",
			uRow["launch_id"], uRow["agent_slug"], uRow["release_seq"])
	}

	// Verify run_inventory has final=true and matching chunk sha256.
	var inv telemetrycontract.RunInventory
	if err := json.Unmarshal(readAllObject(t, loc, v2Writes[1]), &inv); err != nil {
		t.Fatalf("unmarshal run_inventory: %v", err)
	}
	if !inv.Final || inv.InventorySeq != 2 || len(inv.Chunks) != 1 || inv.Chunks[0].ExpectedRowCount != 1 {
		t.Fatalf("unexpected run_inventory: %+v", inv)
	}

	// Verify ATIF passes v1_8 JSON Schema validation and has stamped agent.extra.scion.
	atifJSON := gunzipBytes(t, readAllObject(t, loc, v2Writes[2]))
	if err := v1_8.ValidateTrajectoryJSON(atifJSON); err != nil {
		t.Fatalf("ATIF schema validation failed: %v", err)
	}
	var atifDoc map[string]any
	if err := json.Unmarshal(atifJSON, &atifDoc); err != nil {
		t.Fatalf("unmarshal ATIF: %v", err)
	}
	agentObj := atifDoc["agent"].(map[string]any)
	scionMeta := agentObj["extra"].(map[string]any)["scion"].(map[string]any)
	if scionMeta["parser_version"] != "claude-1" || scionMeta["launch_id"] != "launch-run-v2" {
		t.Errorf("unexpected ATIF agent.extra.scion: %+v", scionMeta)
	}

	// Verify v1-manifest run produced attribution_incomplete=true.
	v1MarkerPath := l1.CompletionMarkerObjectPath(hubID, "proj-1", "agent-2", "run-v1", "claude-1", 1)
	var v1Marker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, v1MarkerPath), &v1Marker); err != nil {
		t.Fatalf("unmarshal v1 marker: %v", err)
	}
	if !v1Marker.AttributionIncomplete {
		t.Fatal("v1 manifest run: expected attribution_incomplete=true")
	}

	// Snapshot exact bytes of all run-v2 outputs after Pass 1.
	pass1Bytes := make(map[string][]byte, len(v2Writes))
	for _, p := range v2Writes {
		pass1Bytes[p] = readAllObject(t, loc, p)
	}

	// --- Pass 2: --reconvert on run-v2 (days later!) must be byte-identical and write 0 objects ---
	recStore.resetOrder()
	reconvOpts := baseOpts
	reconvOpts.RunID = "run-v2"
	reconvOpts.Reconvert = true
	reconvOpts.Now = func() time.Time { return tNow.Add(48 * time.Hour) }
	sum2, err := Run(context.Background(), reconvOpts)
	if err != nil {
		t.Fatalf("Run 2 (--reconvert) error: %v", err)
	}
	if sum2.ConvertedRuns != 1 || sum2.ExitCode() != ExitCodeOK {
		t.Fatalf("Run 2 summary = %+v", sum2)
	}
	if sum2.Runs[0].ObjectsWritten != 0 || sum2.Runs[0].ObjectsVerified != 4 {
		t.Fatalf("Run 2 written/verified = %d/%d, want 0/4", sum2.Runs[0].ObjectsWritten, sum2.Runs[0].ObjectsVerified)
	}
	if len(recStore.order()) != 0 {
		t.Fatalf("Run 2 wrote objects unexpectedly: %v", recStore.order())
	}
	for p, want := range pass1Bytes {
		got := readAllObject(t, loc, p)
		if !bytes.Equal(got, want) {
			t.Fatalf("object %s bytes changed on reconvert", p)
		}
	}

	// --- Pass 3: normal re-run on run-v2 writes nothing and skips converter ---
	callsBefore := exec.calls.Load()
	normalOpts := baseOpts
	normalOpts.RunID = "run-v2"
	sum3, err := Run(context.Background(), normalOpts)
	if err != nil {
		t.Fatalf("Run 3 error: %v", err)
	}
	if sum3.SkippedRuns != 1 || sum3.SkipCounts[RunStatusSkippedAlreadyDone] != 1 || len(sum3.Runs) != 0 {
		t.Fatalf("Run 3 summary = %+v, want skipped_already_converted counter without per-run entry", sum3)
	}
	if exec.calls.Load() != callsBefore {
		t.Fatal("Run 3 invoked converter despite completion marker existing")
	}

	// --- Pass 4: concurrent double-run (AC6′) on run-unsettled after advancing clock ---
	concOpts := baseOpts
	concOpts.RunID = "run-unsettled"
	concOpts.Now = func() time.Time { return tUnsettled.Add(3 * time.Hour) }

	var wg sync.WaitGroup
	errs := make([]error, 2)
	sums := make([]*Summary, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			sums[idx], errs[idx] = Run(context.Background(), concOpts)
		}(i)
	}
	wg.Wait()
	for i := 0; i < 2; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent run %d error: %v", i, errs[i])
		}
		if sums[i].ExitCode() != ExitCodeOK {
			t.Fatalf("concurrent run %d exit code = %d, runs=%+v", i, sums[i].ExitCode(), sums[i].Runs)
		}
		if len(sums[i].Runs) != 1 {
			t.Fatalf("concurrent run %d runs len = %d, want 1", i, len(sums[i].Runs))
		}
	}
	// Every object (chunk, inventory, ATIF, marker = 4) must be written
	// exactly once across the two concurrent invocations, with each run either
	// writing or hash-verifying all 4 (or skipping if the marker won the race).
	const expectedObjects = 4
	totalWritten := sums[0].Runs[0].ObjectsWritten + sums[1].Runs[0].ObjectsWritten
	if totalWritten != expectedObjects {
		t.Fatalf("concurrent total ObjectsWritten = %d, want %d (run0=%+v, run1=%+v)",
			totalWritten, expectedObjects, sums[0].Runs[0], sums[1].Runs[0])
	}
	for i := 0; i < 2; i++ {
		r := sums[i].Runs[0]
		if r.Status == RunStatusConverted && r.ObjectsWritten+r.ObjectsVerified != expectedObjects {
			t.Fatalf("concurrent run %d written(%d)+verified(%d) != %d", i, r.ObjectsWritten, r.ObjectsVerified, expectedObjects)
		}
	}
	// Verify the concurrent run's outputs are byte-identical on a fresh --reconvert.
	concReconv := concOpts
	concReconv.Reconvert = true
	sumConcCheck, err := Run(context.Background(), concReconv)
	if err != nil || sumConcCheck.ExitCode() != ExitCodeOK ||
		sumConcCheck.Runs[0].ObjectsWritten != 0 || sumConcCheck.Runs[0].ObjectsVerified != expectedObjects {
		t.Fatalf("concurrent output byte-identity check failed: err=%v sum=%+v", err, sumConcCheck)
	}

	// --- Pass 5: later-appended snapshot produces higher seq (s3) without touching s2 ---
	seg3Raw := []byte(`{"kind":"assistant","req_id":"req_2","msg_id":"msg_2","ts":"2026-11-27T01:00:00Z","input":80,"output":20,"cache_read":10,"text":"later turn"}` + "\n")
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-1", agentID: "agent-1", runID: "run-v2",
		harness: "claude", relPath: relPath, generation: 0, byteStart: int64(len(seg1Raw) + len(seg2Raw)),
		raw: seg3Raw, committedAt: time.Date(2026, 11, 27, 1, 5, 0, 0, time.UTC), v2: true,
	})
	appendOpts := baseOpts
	appendOpts.RunID = "run-v2"
	appendOpts.Now = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	sum5, err := Run(context.Background(), appendOpts)
	if err != nil {
		t.Fatalf("Run 5 (appended snapshot) error: %v", err)
	}
	if sum5.ConvertedRuns != 1 || sum5.Runs[0].InventorySeq != 3 || sum5.Runs[0].DT != "2026-11-27" {
		t.Fatalf("Run 5 summary = %+v, want seq=3 dt=2026-11-27", sum5)
	}
	// Old s2 objects must still exist and remain byte-identical.
	for p, want := range pass1Bytes {
		got := readAllObject(t, loc, p)
		if !bytes.Equal(got, want) {
			t.Fatalf("old release object %s was modified after new snapshot conversion", p)
		}
	}
}

func TestConvertJob_FaultIsolation_PanicHashConflictAndAuthAbort(t *testing.T) {
	const hubID = "hub-fault"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	tNow := tCommit.Add(4 * time.Hour)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	raw := []byte(`{"kind":"user","text":"hi"}` + "\n" + `{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n")

	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-panic",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a2", runID: "run-ok",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: tCommit, v2: true,
	})

	// Panic on run-panic must not abort run-ok.
	exec := &fakeClaudeExecutor{panicOnRunID: "run-panic"}
	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tNow },
		Executor:         exec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run with panic error: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 1 || sum.ExitCode() != ExitCodeParseFailed {
		t.Fatalf("panic isolation failed: %+v", sum)
	}

	// Tamper with run-ok's inventory object and run --reconvert: must fail with
	// hash conflict and NEVER overwrite the existing object.
	invPath := l1.RunInventoryObjectPath(hubID, "2026-11-26", "p1", "a2", "run-ok", "claude-1", 1)
	tampered := []byte(`{"tampered":true}`)
	if _, err := loc.Upload(context.Background(), invPath, bytes.NewReader(tampered), storage.UploadOptions{}); err != nil {
		t.Fatalf("tamper upload: %v", err)
	}
	sumConflict, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		RunID:            "run-ok",
		Reconvert:        true,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tNow },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run conflict returned fatal err: %v", err)
	}
	if sumConflict.ParseFailedRuns != 1 || !strings.Contains(sumConflict.Runs[0].Error, "conflicting sha256") {
		t.Fatalf("expected hash conflict parse_failed, got %+v", sumConflict)
	}
	if !bytes.Equal(readAllObject(t, loc, invPath), tampered) {
		t.Fatal("existing object was overwritten on hash conflict")
	}

	// Storage auth error must abort the batch fatally.
	authStore := &recordingStorage{Storage: loc, failAuth: true}
	_, err = Run(context.Background(), Options{
		Storage:          authStore,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tNow },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if !errors.Is(err, storage.ErrAccessDenied) {
		t.Fatalf("expected ErrAccessDenied fatal abort, got %v", err)
	}
}

func TestParseStorageURL(t *testing.T) {
	t.Run("gs valid", func(t *testing.T) {
		got, err := ParseStorageURL("gs://my-bucket/hub-123/")
		if err != nil {
			t.Fatalf("ParseStorageURL: %v", err)
		}
		if got.Provider != storage.ProviderGCS || got.Bucket != "my-bucket" || got.HubID != "hub-123" || got.BaseURI != "gs://my-bucket" {
			t.Fatalf("unexpected target: %+v", got)
		}
	})
	t.Run("file valid", func(t *testing.T) {
		got, err := ParseStorageURL("file:///var/lib/scion/storage/hub-123/")
		if err != nil {
			t.Fatalf("ParseStorageURL: %v", err)
		}
		if got.Provider != storage.ProviderLocal || got.LocalDir != "/var/lib/scion/storage" || got.HubID != "hub-123" || got.BaseURI != "local://" {
			t.Fatalf("unexpected target: %+v", got)
		}
	})
	for _, bad := range []string{"", "http://example.com/hub", "gs://bucket", "gs:///hub", "gs://bucket/a/b", "file:///"} {
		if _, err := ParseStorageURL(bad); err == nil {
			t.Errorf("ParseStorageURL(%q) = nil, want error", bad)
		}
	}
}

// TestAC8_NoHubOrBrokerImportOfConvjob enforces contract-v3 §C AC8
// transitively via `go list -f '{{range .Deps}}...'`:
//   - pkg/hub and pkg/runtimebroker must never transitively depend on
//     pkg/trajectory/convjob or pkg/trajectory/convert (pkg/trajectory/l1 is
//     the shared path/marker package per contract-v3 §C and may be imported by
//     pkg/hub for the read side).
//   - pkg/trajectory/l1 must never transitively depend on
//     pkg/trajectory/convjob or pkg/trajectory/convert (so l1 cannot become a
//     back door into converter or convert-job code).
//   - pkg/trajectory/convjob and pkg/trajectory/l1 must never transitively
//     depend on pkg/hub or pkg/hubclient (no Hub client or token anywhere).
func TestAC8_NoHubOrBrokerImportOfConvjob(t *testing.T) {
	repoRoot := filepath.Join("..", "..", "..")

	checkTransitive := func(targetPkgs []string, forbiddenPrefixes []string) {
		args := append([]string{"list", "-f", "{{range .Deps}}{{.}}\n{{end}}"}, targetPkgs...)
		cmd := exec.Command("go", args...)
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %v failed: %v\n%s", args, err, out)
		}
		for _, dep := range strings.Split(string(out), "\n") {
			dep = strings.TrimSpace(dep)
			if dep == "" {
				continue
			}
			for _, prefix := range forbiddenPrefixes {
				if dep == prefix || strings.HasPrefix(dep, prefix+"/") {
					t.Errorf("%v transitively imports forbidden package %q", targetPkgs, dep)
				}
			}
		}
	}

	checkDirect := func(targetPkgs []string, forbiddenPrefixes []string) {
		args := append([]string{"list", "-f", "{{range .Imports}}{{.}}\n{{end}}"}, targetPkgs...)
		cmd := exec.Command("go", args...)
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %v failed: %v\n%s", args, err, out)
		}
		for _, imp := range strings.Split(string(out), "\n") {
			imp = strings.TrimSpace(imp)
			if imp == "" {
				continue
			}
			for _, prefix := range forbiddenPrefixes {
				if imp == prefix || strings.HasPrefix(imp, prefix+"/") {
					t.Errorf("%v directly imports forbidden package %q", targetPkgs, imp)
				}
			}
		}
	}

	checkTransitive(
		[]string{"./pkg/hub/...", "./pkg/runtimebroker/..."},
		[]string{
			"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob",
			"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert",
		},
	)

	// Guard against pkg/trajectory/l1 becoming a back door into converter or
	// convert-job packages now that pkg/hub imports l1 for shared read-side
	// path and marker helpers.
	checkTransitive(
		[]string{"./pkg/trajectory/l1"},
		[]string{
			"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob",
			"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert",
		},
	)

	checkTransitive(
		[]string{"./pkg/trajectory/convjob", "./pkg/trajectory/l1"},
		[]string{
			"github.com/GoogleCloudPlatform/scion/pkg/hub",
			"github.com/GoogleCloudPlatform/scion/pkg/hubclient",
		},
	)

	// Ensure l1 and converters never transitively import pkg/sciontool/hub or
	// pkg/apiclient, and convjob never directly imports them (its only
	// transitive path is pkg/sciontool/trajectory's L0 shipper runner, which
	// convjob never calls).
	checkTransitive(
		[]string{"./pkg/trajectory/l1", "./pkg/trajectory/convert/..."},
		[]string{
			"github.com/GoogleCloudPlatform/scion/pkg/hub",
			"github.com/GoogleCloudPlatform/scion/pkg/hubclient",
			"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub",
			"github.com/GoogleCloudPlatform/scion/pkg/apiclient",
		},
	)
	checkDirect(
		[]string{"./pkg/trajectory/convjob"},
		[]string{
			"github.com/GoogleCloudPlatform/scion/pkg/hub",
			"github.com/GoogleCloudPlatform/scion/pkg/hubclient",
			"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub",
			"github.com/GoogleCloudPlatform/scion/pkg/apiclient",
		},
	)
}

// TestConvertJob_DecompressionBombBounded verifies R2: a segment whose gzip
// payload expands beyond byte_end - byte_start is aborted immediately at
// wantLen+1 bytes, marks only that run parse_failed, and lets subsequent runs
// in the same batch convert cleanly.
func TestConvertJob_DecompressionBombBounded(t *testing.T) {
	const hubID = "hub-bomb"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"

	// Upload a 2 MiB zero payload gzipped (compresses to ~2 KiB), but declare
	// byte_end = 10 in the manifest.
	bombPayload := make([]byte, 2<<20)
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, _ = gz.Write(bombPayload)
	_ = gz.Close()
	bombGZ := gzBuf.Bytes()

	bombObjPath := telemetrycontract.TrajectoryRawObjectPath(hubID, "p1", "a1", "run-a-bomb", "claude", relPath, 0, 0)
	zero := int64(0)
	if _, err := loc.Upload(context.Background(), bombObjPath, bytes.NewReader(bombGZ), storage.UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("upload bomb segment: %v", err)
	}
	chtimesLocalObject(t, loc, bombObjPath, tCommit)
	fakeSHA := sha256.Sum256([]byte("0123456789"))
	bombMan, _ := json.Marshal(map[string]any{
		"schema_version":       "2",
		"hub_id":               hubID,
		"project_id":           "p1",
		"agent_id":             "a1",
		"run_id":               "run-a-bomb",
		"harness":              "claude",
		"native_relative_path": relPath,
		"artifact_kind":        telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		"generation":           0,
		"byte_start":           0,
		"byte_end":             10,
		"raw_sha256":           hex.EncodeToString(fakeSHA[:]),
		"compressed_size":      int64(len(bombGZ)),
		"content_encoding":     telemetrycontract.TrajectoryContentEncodingGzip,
		"object_path":          bombObjPath,
		"committed_at":         tCommit.Format(time.RFC3339Nano),
	})
	bombManPath := telemetrycontract.TrajectoryRawManifestPath(bombObjPath)
	if _, err := loc.Upload(context.Background(), bombManPath, bytes.NewReader(bombMan), storage.UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("upload bomb manifest: %v", err)
	}
	chtimesLocalObject(t, loc, bombManPath, tCommit)

	// Healthy sibling run that sorts after run-a-bomb.
	goodRaw := []byte(`{"kind":"user","text":"hello"}` + "\n" + `{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n")
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a2", runID: "run-b-good",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: goodRaw, committedAt: tCommit, v2: true,
	})

	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 1 || sum.ExitCode() != ExitCodeParseFailed {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if sum.Runs[0].RunID != "run-a-bomb" || !strings.Contains(sum.Runs[0].Error, "decompressed size exceeds declared length") {
		t.Fatalf("expected bomb parse_failed, got %+v", sum.Runs[0])
	}
	if sum.Runs[1].RunID != "run-b-good" || sum.Runs[1].Status != RunStatusConverted {
		t.Fatalf("expected sibling run-b-good converted, got %+v", sum.Runs[1])
	}
}

// TestConvertJob_ParserVersionSkipsOtherHarnesses verifies R4: passing
// --parser-version without --harness converts matching harnesses and skips
// non-matching harnesses cleanly (exit 0), including under --dry-run.
func TestConvertJob_ParserVersionSkipsOtherHarnesses(t *testing.T) {
	const hubID = "hub-mixed"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	raw := []byte(`{"kind":"user","text":"hi"}` + "\n" + `{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n")

	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-claude",
		harness: "claude", relPath: ".claude/projects/-workspace/s1.jsonl",
		generation: 0, byteStart: 0, raw: raw, committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a2", runID: "run-gemini",
		harness: "gemini", relPath: ".gemini/sessions/s1.jsonl",
		generation: 0, byteStart: 0, raw: raw, committedAt: tCommit, v2: true,
	})

	// Dry-run with --parser-version claude-1 and Executor: nil (also verifies O5 lazy executor).
	drySum, err := Run(context.Background(), Options{
		Storage:       loc,
		HubID:         hubID,
		ParserVersion: "claude-1",
		DryRun:        true,
		Settle:        time.Hour,
		SettleSet:     true,
		Now:           func() time.Time { return tCommit.Add(4 * time.Hour) },
	})
	if err != nil {
		t.Fatalf("DryRun mixed-harness error: %v", err)
	}
	if drySum.ExitCode() != ExitCodeOK || drySum.SkippedRuns != 1 {
		t.Fatalf("unexpected dry-run summary: %+v", drySum)
	}

	// Live conversion with --parser-version claude-1 (no --harness).
	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		ParserVersion:    "claude-1",
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run mixed-harness error: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.SkippedRuns != 1 || sum.ExitCode() != ExitCodeOK {
		t.Fatalf("unexpected mixed-harness summary: %+v", sum)
	}
}

// TestConvertJob_ListingBasedDiscoverySkipsConvertedDownloads verifies R5:
// already-converted runs are skipped via listing-derived inventory_seq +
// completion marker Exists without downloading any of their manifests.
func TestConvertJob_ListingBasedDiscoverySkipsConvertedDownloads(t *testing.T) {
	const hubID = "hub-r5"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	recStore := &recordingStorage{Storage: loc}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	raw := []byte(`{"kind":"user","text":"hi"}` + "\n" + `{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-11-26T09:59:00Z","input":10,"output":5,"cache_read":0,"text":"ok"}` + "\n")

	for i := 1; i <= 3; i++ {
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "p1", agentID: fmt.Sprintf("a%d", i), runID: fmt.Sprintf("run-old-%d", i),
			harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
			raw: raw, committedAt: tCommit, v2: true,
		})
	}

	opts := Options{
		Storage:          recStore,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	}
	if sum, err := Run(context.Background(), opts); err != nil || sum.ConvertedRuns != 3 {
		t.Fatalf("initial run failed: err=%v sum=%+v", err, sum)
	}

	// Add 1 new run and reset download counter.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a4", runID: "run-new-4",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: tCommit, v2: true,
	})
	recStore.resetDownloads()

	sum2, err := Run(context.Background(), opts)
	if err != nil || sum2.ConvertedRuns != 1 || sum2.SkippedRuns != 3 {
		t.Fatalf("second run failed: err=%v sum=%+v", err, sum2)
	}
	for _, p := range recStore.downloadedPaths() {
		if !strings.Contains(p, "run-new-4") {
			t.Errorf("downloaded object for already-converted run: %s", p)
		}
	}
}

// TestConvertJob_ManifestIdentityCrossCheckAndPathEscape verifies O1:
// mismatched manifest project_id (including ../ traversal on file://) or
// object_path fails the run without writing outside the storage root.
func TestConvertJob_ManifestIdentityCrossCheckAndPathEscape(t *testing.T) {
	const hubID = "hub-o1"
	parentDir := t.TempDir()
	rootDir := filepath.Join(parentDir, "storage")
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	raw := []byte(`{"kind":"user","text":"hi"}` + "\n")

	objPath := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-forged",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: tCommit, v2: true, omitManif: true,
	})
	rawSum := sha256.Sum256(raw)
	forgedMan, _ := json.Marshal(map[string]any{
		"schema_version":       "2",
		"hub_id":               hubID,
		"project_id":           "../../../../escaped",
		"agent_id":             "a1",
		"run_id":               "run-forged",
		"harness":              "claude",
		"native_relative_path": relPath,
		"generation":           0,
		"byte_start":           0,
		"byte_end":             int64(len(raw)),
		"raw_sha256":           hex.EncodeToString(rawSum[:]),
		"object_path":          objPath,
		"committed_at":         tCommit.Format(time.RFC3339Nano),
	})
	zero := int64(0)
	forgedManPath := telemetrycontract.TrajectoryRawManifestPath(objPath)
	if _, err := loc.Upload(context.Background(), forgedManPath, bytes.NewReader(forgedMan), storage.UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("upload forged manifest: %v", err)
	}
	chtimesLocalObject(t, loc, forgedManPath, tCommit)

	sum, err := Run(context.Background(), Options{
		StorageURL:       "file://" + filepath.Join(rootDir, hubID),
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if sum.ParseFailedRuns != 1 || !strings.Contains(sum.Runs[0].Error, "does not match listed path project") {
		t.Fatalf("expected identity mismatch parse_failed, got %+v", sum)
	}
	if _, err := os.Stat(filepath.Join(parentDir, "escaped")); !os.IsNotExist(err) {
		t.Fatalf("forged manifest escaped storage root")
	}
}

// TestConvertJob_ContiguityShortSegmentAndEmptyRawSHA verifies O2 and O7.
func TestConvertJob_ContiguityShortSegmentAndEmptyRawSHA(t *testing.T) {
	const hubID = "hub-o2"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	relPath := ".claude/projects/-workspace/s1.jsonl"
	raw := []byte(`{"kind":"user","text":"hello"}` + "\n")
	zero := int64(0)

	// 1. Contiguity gap: segment 1 is [0, len), segment 2 starts at len+10.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-gap",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-gap",
		harness: "claude", relPath: relPath, generation: 0, byteStart: int64(len(raw)) + 10,
		raw: raw, committedAt: tCommit.Add(time.Minute), v2: true,
	})

	// 2. Short segment: manifest declares byte_end = len+5, actual raw is len.
	shortObj := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a2", runID: "run-short",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: tCommit, v2: true, omitManif: true,
	})
	rawSum := sha256.Sum256(raw)
	shortMan, _ := json.Marshal(map[string]any{
		"schema_version":       "2",
		"hub_id":               hubID,
		"project_id":           "p1",
		"agent_id":             "a2",
		"run_id":               "run-short",
		"harness":              "claude",
		"native_relative_path": relPath,
		"generation":           0,
		"byte_start":           0,
		"byte_end":             int64(len(raw)) + 5,
		"raw_sha256":           hex.EncodeToString(rawSum[:]),
		"object_path":          shortObj,
		"committed_at":         tCommit.Format(time.RFC3339Nano),
	})
	shortManPath := telemetrycontract.TrajectoryRawManifestPath(shortObj)
	if _, err := loc.Upload(context.Background(), shortManPath, bytes.NewReader(shortMan), storage.UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("upload short manifest: %v", err)
	}
	chtimesLocalObject(t, loc, shortManPath, tCommit)

	// 3. Empty raw_sha256 (O7).
	emptySHAObj := writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a3", runID: "run-emptysha",
		harness: "claude", relPath: relPath, generation: 0, byteStart: 0,
		raw: raw, committedAt: tCommit, v2: true, omitManif: true,
	})
	emptySHAMan, _ := json.Marshal(map[string]any{
		"schema_version":       "2",
		"hub_id":               hubID,
		"project_id":           "p1",
		"agent_id":             "a3",
		"run_id":               "run-emptysha",
		"harness":              "claude",
		"native_relative_path": relPath,
		"generation":           0,
		"byte_start":           0,
		"byte_end":             int64(len(raw)),
		"raw_sha256":           "",
		"object_path":          emptySHAObj,
		"committed_at":         tCommit.Format(time.RFC3339Nano),
	})
	emptySHAManPath := telemetrycontract.TrajectoryRawManifestPath(emptySHAObj)
	if _, err := loc.Upload(context.Background(), emptySHAManPath, bytes.NewReader(emptySHAMan), storage.UploadOptions{IfGenerationMatch: &zero}); err != nil {
		t.Fatalf("upload empty-sha manifest: %v", err)
	}
	chtimesLocalObject(t, loc, emptySHAManPath, tCommit)

	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         &fakeClaudeExecutor{},
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if sum.ParseFailedRuns != 3 || sum.ExitCode() != ExitCodeParseFailed {
		t.Fatalf("expected 3 parse_failed runs, got %+v", sum)
	}
	wantSubstr := map[string]string{
		"run-gap":      "contiguity error",
		"run-short":    "raw length mismatch",
		"run-emptysha": "missing required raw_sha256",
	}
	for _, r := range sum.Runs {
		if !strings.Contains(r.Error, wantSubstr[r.RunID]) {
			t.Errorf("run %s error = %q, want substring %q", r.RunID, r.Error, wantSubstr[r.RunID])
		}
	}
}
