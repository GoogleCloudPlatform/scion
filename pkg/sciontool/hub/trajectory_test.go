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
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
)

func testShipperSegment(t *testing.T) shipper.Segment {
	t.Helper()
	seg, err := shipper.BuildSegment(shipper.SegmentMeta{
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/sess-1.jsonl",
		ArtifactKind:       shipper.ArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		SessionID:          "sess-1",
	}, []byte("{\"seq\":1}\n"))
	if err != nil {
		t.Fatalf("BuildSegment: %v", err)
	}
	return seg
}

func TestTrajectoryUploader_HubProxiedFlowAnd412ProceedsToCommit(t *testing.T) {
	seg := testShipperSegment(t)

	for _, putStatus := range []int{http.StatusOK, http.StatusPreconditionFailed} {
		name := "put_200"
		if putStatus == http.StatusPreconditionFailed {
			name = "put_412_proceeds_to_commit"
		}
		t.Run(name, func(t *testing.T) {
			var gotPutToken string
			var gotPutCustomHeader string
			var gotPutBody []byte
			var commitCalled bool

			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == telemetrycontract.TrajectorySegmentsPrepareAgentPath("agent-1"):
					if r.Header.Get("X-Scion-Agent-Token") != "tok-1" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentPrepareResponse{
						SegmentID:  "seg-123",
						State:      telemetrycontract.TrajectorySegmentStateUploadRequired,
						ObjectPath: "hub/obj.seg.gz",
						Upload: &telemetrycontract.TrajectorySegmentUploadInstruction{
							Method: http.MethodPut,
							URL:    srv.URL + telemetrycontract.TrajectorySegmentContentAgentPath("agent-1", "seg-123") + "?exp=9999999999&sig=abc",
							Headers: map[string]string{
								"Content-Type":  "application/gzip",
								"X-Custom-Sign": "verbatim-val",
							},
						},
					})

				case r.Method == http.MethodPut && r.URL.Path == telemetrycontract.TrajectorySegmentContentAgentPath("agent-1", "seg-123"):
					gotPutToken = r.Header.Get("X-Scion-Agent-Token")
					gotPutCustomHeader = r.Header.Get("X-Custom-Sign")
					gotPutBody, _ = io.ReadAll(r.Body)
					w.WriteHeader(putStatus)

				case r.Method == http.MethodPost && r.URL.Path == telemetrycontract.TrajectorySegmentsCommitAgentPath("agent-1"):
					commitCalled = true
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentCommitResponse{
						State:        telemetrycontract.TrajectorySegmentStateCommitted,
						SegmentID:    "seg-123",
						ManifestPath: "hub/obj.seg.gz.manifest.json",
					})

				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			client := NewClientWithConfig(srv.URL, "tok-1", "agent-1")
			up := NewTrajectoryUploader(client)
			res, err := up.Ship(context.Background(), seg)
			if err != nil {
				t.Fatalf("Ship: %v", err)
			}
			if res.Outcome != shipper.OutcomeCommitted || res.SegmentID != "seg-123" {
				t.Fatalf("unexpected ShipResult: %+v", res)
			}
			if gotPutToken != "tok-1" {
				t.Fatalf("Hub-proxied PUT missing agent token: got %q", gotPutToken)
			}
			if gotPutCustomHeader != "verbatim-val" {
				t.Fatalf("PUT did not send upload header verbatim: got %q", gotPutCustomHeader)
			}
			if len(gotPutBody) != len(seg.Compressed) {
				t.Fatalf("PUT body len=%d, want %d", len(gotPutBody), len(seg.Compressed))
			}
			if !commitCalled {
				t.Fatalf("expected commit to be called")
			}
		})
	}
}

func TestTrajectoryUploader_ExternalSignedURLDoesNotLeakAgentToken(t *testing.T) {
	seg := testShipperSegment(t)

	var extGotToken string
	var extGotGenMatch string
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extGotToken = r.Header.Get("X-Scion-Agent-Token")
		extGotGenMatch = r.Header.Get("x-goog-if-generation-match")
		w.WriteHeader(http.StatusPreconditionFailed) // GCS 412 -> proceed to commit
	}))
	defer extSrv.Close()

	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case telemetrycontract.TrajectorySegmentsPrepareAgentPath("agent-1"):
			_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentPrepareResponse{
				SegmentID: "seg-gcs",
				State:     telemetrycontract.TrajectorySegmentStateUploadRequired,
				Upload: &telemetrycontract.TrajectorySegmentUploadInstruction{
					Method: http.MethodPut,
					URL:    extSrv.URL + "/bucket/obj.seg.gz?X-Goog-Signature=abc",
					Headers: map[string]string{
						"Content-Type":               "application/gzip",
						"x-goog-if-generation-match": "0",
					},
				},
			})
		case telemetrycontract.TrajectorySegmentsCommitAgentPath("agent-1"):
			_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentCommitResponse{
				State:     telemetrycontract.TrajectorySegmentStateCommitted,
				SegmentID: "seg-gcs",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer hubSrv.Close()

	client := NewClientWithConfig(hubSrv.URL, "secret-agent-token", "agent-1")
	res, err := NewTrajectoryUploader(client).Ship(context.Background(), seg)
	if err != nil {
		t.Fatalf("Ship: %v", err)
	}
	if res.Outcome != shipper.OutcomeCommitted {
		t.Fatalf("expected OutcomeCommitted, got %+v", res)
	}
	if extGotToken != "" {
		t.Fatalf("external signed PUT leaked X-Scion-Agent-Token: %q", extGotToken)
	}
	if extGotGenMatch != "0" {
		t.Fatalf("external signed PUT missing x-goog-if-generation-match header: got %q", extGotGenMatch)
	}
}

func TestTrajectoryUploader_IdempotentPrepareCommittedSkipsPutAndCommit(t *testing.T) {
	seg := testShipperSegment(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != telemetrycontract.TrajectorySegmentsPrepareAgentPath("agent-1") {
			t.Fatalf("unexpected second request %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentPrepareResponse{
			SegmentID: "seg-already",
			State:     telemetrycontract.TrajectorySegmentStateCommitted,
		})
	}))
	defer srv.Close()

	res, err := NewTrajectoryUploader(NewClientWithConfig(srv.URL, "tok", "agent-1")).Ship(context.Background(), seg)
	if err != nil {
		t.Fatalf("Ship: %v", err)
	}
	if res.Outcome != shipper.OutcomeCommitted || res.SegmentID != "seg-already" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestTrajectoryUploader_OutcomeMappingTable(t *testing.T) {
	seg := testShipperSegment(t)
	tests := []struct {
		name        string
		status      int
		code        string
		wantOutcome shipper.ShipOutcome
	}{
		{"404_experiment_off", http.StatusNotFound, "not_found", shipper.OutcomeCaptureUnavailable},
		{"409_conflict", http.StatusConflict, telemetrycontract.TrajectoryErrSegmentConflict, shipper.OutcomeConflict},
		{"409_object_conflict", http.StatusConflict, telemetrycontract.TrajectoryErrObjectConflict, shipper.OutcomeConflict},
		{"400_invalid", http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment, shipper.OutcomeRejected},
		{"413_too_large", http.StatusRequestEntityTooLarge, telemetrycontract.TrajectoryErrSegmentTooLarge, shipper.OutcomeRejected},
		{"413_run_cap", http.StatusRequestEntityTooLarge, telemetrycontract.TrajectoryErrRunCapExceeded, shipper.OutcomeRunCapExceeded},
		{"403_capture_disabled", http.StatusForbidden, telemetrycontract.TrajectoryErrCaptureDisabled, shipper.OutcomePolicyRefused},
		{"403_capture_metadata_only", http.StatusForbidden, telemetrycontract.TrajectoryErrCaptureMetadataOnly, shipper.OutcomePolicyRefused},
		{"403_wrong_agent", http.StatusForbidden, "forbidden", shipper.OutcomeRetryable},
		{"410_expired", http.StatusGone, telemetrycontract.TrajectoryErrSegmentExpired, shipper.OutcomeRetryable},
		{"422_verification_failed", http.StatusUnprocessableEntity, telemetrycontract.TrajectoryErrVerificationFailed, shipper.OutcomeRetryable},
		{"503_unavailable", http.StatusServiceUnavailable, "unavailable", shipper.OutcomeRetryable},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]string{
						"code":    tc.code,
						"message": "test error",
					},
				})
			}))
			defer srv.Close()

			res, _ := NewTrajectoryUploader(NewClientWithConfig(srv.URL, "tok", "agent-1")).Ship(context.Background(), seg)
			if res.Outcome != tc.wantOutcome {
				t.Fatalf("status=%d code=%s: got outcome %q, want %q", tc.status, tc.code, res.Outcome, tc.wantOutcome)
			}
		})
	}
}

func TestTrajectoryUploader_PutErrorsAlwaysRetryable(t *testing.T) {
	statuses := []struct {
		name   string
		status int
		code   string
	}{
		{"400", http.StatusBadRequest, telemetrycontract.TrajectoryErrInvalidSegment},
		{"404", http.StatusNotFound, "not_found"},
		{"409", http.StatusConflict, telemetrycontract.TrajectoryErrSegmentConflict},
		{"413", http.StatusRequestEntityTooLarge, telemetrycontract.TrajectoryErrSegmentTooLarge},
		{"500", http.StatusInternalServerError, "internal"},
		{"503", http.StatusServiceUnavailable, "unavailable"},
	}

	for _, mode := range []string{"external_signed", "hub_proxied"} {
		for _, tc := range statuses {
			t.Run(mode+"_"+tc.name, func(t *testing.T) {
				var extSrv *httptest.Server
				if mode == "external_signed" {
					extSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte("storage error"))
					}))
					defer extSrv.Close()
				}

				var hubSrv *httptest.Server
				hubSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case telemetrycontract.TrajectorySegmentsPrepareAgentPath("agent-1"):
						uploadURL := hubSrv.URL + telemetrycontract.TrajectorySegmentContentAgentPath("agent-1", "seg-put") + "?exp=9999999999&sig=abc"
						if extSrv != nil {
							uploadURL = extSrv.URL + "/bucket/obj.seg.gz?X-Goog-Signature=abc"
						}
						_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentPrepareResponse{
							SegmentID: "seg-put",
							State:     telemetrycontract.TrajectorySegmentStateUploadRequired,
							Upload: &telemetrycontract.TrajectorySegmentUploadInstruction{
								Method: http.MethodPut,
								URL:    uploadURL,
								Headers: map[string]string{
									"Content-Type": "application/gzip",
								},
							},
						})
					case telemetrycontract.TrajectorySegmentContentAgentPath("agent-1", "seg-put"):
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tc.status)
						_ = json.NewEncoder(w).Encode(map[string]any{
							"error": map[string]string{"code": tc.code, "message": "put failed"},
						})
					default:
						t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer hubSrv.Close()

				home := t.TempDir()
				rel := ".claude/projects/-workspace/sess-puterr.jsonl"
				artPath := filepath.Join(home, filepath.FromSlash(rel))
				if err := os.MkdirAll(filepath.Dir(artPath), 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				if err := os.WriteFile(artPath, nil, 0o644); err != nil {
					t.Fatalf("write: %v", err)
				}

				up := NewTrajectoryUploader(NewClientWithConfig(hubSrv.URL, "tok", "agent-1"))
				s, err := shipper.New(shipper.Config{HomeDir: home, RunID: "run-1", Uploader: up})
				if err != nil {
					t.Fatalf("shipper.New: %v", err)
				}
				if _, err := s.Baseline(context.Background()); err != nil {
					t.Fatalf("Baseline: %v", err)
				}
				if err := os.WriteFile(artPath, []byte("{\"seq\":1}\n"), 0o644); err != nil {
					t.Fatalf("append: %v", err)
				}

				roundRes, err := s.RunRound(context.Background(), shipper.RoundOptions{Reason: shipper.ReasonPeriodic})
				if err != nil {
					t.Fatalf("RunRound: %v", err)
				}
				if roundRes.SegmentsShipped != 0 {
					t.Fatalf("expected 0 segments shipped, got %d", roundRes.SegmentsShipped)
				}
				if roundRes.GenerationBumps != 0 {
					t.Fatalf("PUT %s must not bump generation, got %d", tc.name, roundRes.GenerationBumps)
				}
				if roundRes.CaptureUnavailable || roundRes.PolicyRefused {
					t.Fatalf("PUT %s must not trigger backoff/policy refusal: %+v", tc.name, roundRes)
				}
				st, ok, err := shipper.LoadState(home)
				if err != nil || !ok {
					t.Fatalf("LoadState: ok=%v err=%v", ok, err)
				}
				entry := st.Artifacts[rel]
				if entry.Rejected {
					t.Fatalf("PUT %s must not park artifact as Rejected", tc.name)
				}
				if entry.Pending == nil {
					t.Fatalf("PUT %s must preserve pending segment for retry", tc.name)
				}
			})
		}
	}
}

func TestTrajectoryUploader_ProxiedPutUsesUploadTimeoutNotDefaultClientTimeout(t *testing.T) {
	seg := testShipperSegment(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == telemetrycontract.TrajectorySegmentContentAgentPath("agent-1", "seg-slow") {
			// Exceed the client's 50ms base Timeout to prove proxied PUTs use
			// trajectoryUploadHTTPTimeout (2m) instead of client.Timeout.
			time.Sleep(150 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client := NewClientWithConfig(srv.URL, "tok-1", "agent-1")
	client.client.Timeout = 50 * time.Millisecond

	inst := telemetrycontract.TrajectorySegmentUploadInstruction{
		Method: http.MethodPut,
		URL:    srv.URL + telemetrycontract.TrajectorySegmentContentAgentPath("agent-1", "seg-slow") + "?exp=9999999999&sig=abc",
		Headers: map[string]string{
			"Content-Type": "application/gzip",
		},
	}
	status, err := client.UploadTrajectorySegment(context.Background(), inst, seg.Compressed)
	if err != nil {
		t.Fatalf("UploadTrajectorySegment failed against slow proxied PUT (likely used short client.Timeout instead of trajectoryUploadHTTPTimeout): %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status=%d, want 200", status)
	}
}

func TestTrajectoryUploader_ProxiedPathOriginMismatchRefusesTokenOffOrigin(t *testing.T) {
	seg := testShipperSegment(t)

	var gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Scion-Agent-Token")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	// Client configured with https://hub.example.com, while upload URL has a
	// Hub-proxied path on http://127.0.0.1 (different scheme & host, e.g. TLS proxy
	// without trusted_proxies). Must detect mismatch and NOT send the agent token.
	client := NewClientWithConfig("https://hub.example.com", "secret-agent-token", "agent-1")
	uploadURL := srv.URL + telemetrycontract.TrajectorySegmentContentAgentPath("agent-1", "seg-mismatch") + "?exp=9999999999&sig=abc"

	if !client.looksHubProxiedPathWithOriginMismatch(uploadURL) {
		t.Fatalf("expected looksHubProxiedPathWithOriginMismatch to return true for %s", uploadURL)
	}
	if client.isHubProxiedUploadURL(uploadURL) {
		t.Fatalf("expected isHubProxiedUploadURL to return false on origin mismatch")
	}

	lastOriginMismatchLogUnix.Store(0)
	_, err := client.UploadTrajectorySegment(context.Background(), telemetrycontract.TrajectorySegmentUploadInstruction{
		Method: http.MethodPut,
		URL:    uploadURL,
		Headers: map[string]string{
			"Content-Type": "application/gzip",
		},
	}, seg.Compressed)
	if err == nil {
		t.Fatalf("expected 401 error when token is withheld off-origin")
	}
	if gotToken != "" {
		t.Fatalf("leaked X-Scion-Agent-Token off-origin: %q", gotToken)
	}
	if lastOriginMismatchLogUnix.Load() == 0 {
		t.Fatalf("expected rate-limited mismatch warning timestamp to be recorded")
	}
}

func TestUploadTrajectorySegmentScrubsSignedURLQueryFromTransportError(t *testing.T) {
	// Start and immediately close a test server so the PUT fails with a
	// connection-refused *url.Error carrying the full signed URL.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := srv.URL
	srv.Close()

	client := NewClientWithConfig("https://hub.example.com", "secret-agent-token", "agent-1")
	signedURL := closedURL + "/bucket/agent/seg.jsonl.gz?X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Signature=TOP_SECRET_SIG_VALUE"

	_, err := client.UploadTrajectorySegment(context.Background(), telemetrycontract.TrajectorySegmentUploadInstruction{
		Method: http.MethodPut,
		URL:    signedURL,
	}, []byte("payload"))
	if err == nil {
		t.Fatal("expected transport error against closed server")
	}
	msg := err.Error()
	if strings.Contains(msg, "TOP_SECRET_SIG_VALUE") || strings.Contains(msg, "X-Goog-Signature") {
		t.Fatalf("signed URL query leaked into transport error: %s", msg)
	}
	if !strings.Contains(msg, closedURL+"/bucket/agent/seg.jsonl.gz") {
		t.Fatalf("expected redacted base URL in transport error, got: %s", msg)
	}
}

func TestTrajectoryUploader_CommitObjectConflictBumpsGenerationWhile422Retries(t *testing.T) {
	for _, tc := range []struct {
		name           string
		commitStatus   int
		commitCode     string
		wantGenBumps   int
		wantPendingNil bool
	}{
		{
			name:           "409_segment_object_conflict_terminal_bumps_generation",
			commitStatus:   http.StatusConflict,
			commitCode:     telemetrycontract.TrajectoryErrObjectConflict,
			wantGenBumps:   1,
			wantPendingNil: true,
		},
		{
			name:           "422_segment_verification_failed_retryable_preserves_pending",
			commitStatus:   http.StatusUnprocessableEntity,
			commitCode:     telemetrycontract.TrajectoryErrVerificationFailed,
			wantGenBumps:   0,
			wantPendingNil: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case telemetrycontract.TrajectorySegmentsPrepareAgentPath("agent-1"):
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentPrepareResponse{
						SegmentID:  "seg-conflict",
						State:      telemetrycontract.TrajectorySegmentStateUploadRequired,
						ObjectPath: "hub/obj.seg.gz",
						Upload: &telemetrycontract.TrajectorySegmentUploadInstruction{
							Method: http.MethodPut,
							URL:    srv.URL + telemetrycontract.TrajectorySegmentContentAgentPath("agent-1", "seg-conflict") + "?exp=9999999999&sig=abc",
							Headers: map[string]string{
								"Content-Type": "application/gzip",
							},
						},
					})
				case telemetrycontract.TrajectorySegmentContentAgentPath("agent-1", "seg-conflict"):
					w.WriteHeader(http.StatusPreconditionFailed) // existing object -> proceed to commit
				case telemetrycontract.TrajectorySegmentsCommitAgentPath("agent-1"):
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.commitStatus)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]string{
							"code":    tc.commitCode,
							"message": "commit verification result",
						},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			home := t.TempDir()
			rel := ".claude/projects/-workspace/sess-conflict.jsonl"
			artPath := filepath.Join(home, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(artPath), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(artPath, nil, 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}

			up := NewTrajectoryUploader(NewClientWithConfig(srv.URL, "tok", "agent-1"))
			s, err := shipper.New(shipper.Config{HomeDir: home, RunID: "run-1", Uploader: up})
			if err != nil {
				t.Fatalf("shipper.New: %v", err)
			}
			if _, err := s.Baseline(context.Background()); err != nil {
				t.Fatalf("Baseline: %v", err)
			}
			if err := os.WriteFile(artPath, []byte("{\"seq\":1}\n"), 0o644); err != nil {
				t.Fatalf("append: %v", err)
			}

			roundRes, err := s.RunRound(context.Background(), shipper.RoundOptions{Reason: shipper.ReasonPeriodic})
			if err != nil {
				t.Fatalf("RunRound: %v", err)
			}
			if roundRes.GenerationBumps != tc.wantGenBumps {
				t.Fatalf("GenerationBumps=%d, want %d", roundRes.GenerationBumps, tc.wantGenBumps)
			}
			st, ok, err := shipper.LoadState(home)
			if err != nil || !ok {
				t.Fatalf("LoadState: ok=%v err=%v", ok, err)
			}
			entry := st.Artifacts[rel]
			if tc.wantPendingNil && entry.Pending != nil {
				t.Fatalf("expected Pending to be cleared on conflict, got %+v", entry.Pending)
			}
			if !tc.wantPendingNil && entry.Pending == nil {
				t.Fatalf("expected Pending to be preserved on retryable 422")
			}
			if entry.LastError == "" {
				t.Fatalf("expected LastError to be recorded")
			}
		})
	}
}

func TestTrajectoryUploader_WithHarnessVersion(t *testing.T) {
	seg := testShipperSegment(t)

	cases := []struct {
		name        string
		version     string
		wantSent    string
		wantPresent bool
	}{
		{name: "valid version sent", version: "2.1.280", wantSent: "2.1.280", wantPresent: true},
		{name: "empty omitted", version: "", wantSent: "", wantPresent: false},
		{name: "invalid omitted rather than rejected", version: "2.1.0 (bad space)", wantSent: "", wantPresent: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody []byte
			var gotReq telemetrycontract.TrajectorySegmentPrepareRequest

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != telemetrycontract.TrajectorySegmentsPrepareAgentPath("agent-1") {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				gotBody, _ = io.ReadAll(r.Body)
				_ = json.Unmarshal(gotBody, &gotReq)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(telemetrycontract.TrajectorySegmentPrepareResponse{
					SegmentID:  "seg-1",
					State:      telemetrycontract.TrajectorySegmentStateCommitted,
					ObjectPath: "hub/obj.seg.gz",
				})
			}))
			defer srv.Close()

			up := NewTrajectoryUploader(NewClientWithConfig(srv.URL, "tok-1", "agent-1")).
				WithHarnessVersion(func() string { return tc.version })

			res, err := up.Ship(context.Background(), seg)
			if err != nil {
				t.Fatalf("Ship: %v", err)
			}
			if res.Outcome != shipper.OutcomeCommitted {
				t.Fatalf("Outcome = %q, want committed", res.Outcome)
			}
			if gotReq.HarnessVersion != tc.wantSent {
				t.Fatalf("HarnessVersion = %q, want %q", gotReq.HarnessVersion, tc.wantSent)
			}
			hasKey := strings.Contains(string(gotBody), `"harness_version"`)
			if hasKey != tc.wantPresent {
				t.Fatalf("JSON key harness_version present=%v, want %v (body=%s)", hasKey, tc.wantPresent, string(gotBody))
			}
		})
	}
}

func TestRedactTrajectoryUploadURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "legitimate_url",
			in:   "https://storage.example.com/bucket/obj.seg.gz",
			want: "https://storage.example.com/bucket/obj.seg.gz",
		},
		{
			name: "query_tokens_stripped",
			in:   "https://storage.example.com/bucket/obj.seg.gz?X-Goog-Signature=FAKE_SIG_99&token=FAKE_TOK",
			want: "https://storage.example.com/bucket/obj.seg.gz",
		},
		{
			name: "bare_trailing_query_stripped",
			in:   "https://storage.example.com/bucket/obj.seg.gz?",
			want: "https://storage.example.com/bucket/obj.seg.gz",
		},
		{
			name: "fragment_stripped",
			in:   "https://storage.example.com/bucket/obj.seg.gz#access_token=FAKE_FRAG",
			want: "https://storage.example.com/bucket/obj.seg.gz",
		},
		{
			name: "ipv6_host_and_port",
			in:   "https://[::1]:8443/bucket/obj.seg.gz?sig=FAKE_SIG",
			want: "https://[::1]:8443/bucket/obj.seg.gz",
		},
		{
			name: "userinfo_stripped",
			in:   "https://alice:FAKE_PASS_99@storage.example.com/upload?sig=FAKE",
			want: "https://storage.example.com/upload",
		},
		{
			name: "bare_token_userinfo_stripped",
			in:   "https://FAKE_TOKEN_99@storage.example.com/upload",
			want: "https://storage.example.com/upload",
		},
		{
			name: "malformed_port_with_query_and_userinfo",
			in:   "https://alice:FAKE_PASS_99@storage.example.com:badport/upload?X-Goog-Signature=FAKE_SIG",
			want: "<invalid-url>",
		},
		{
			name: "at_and_slash_in_password",
			in:   "https://alice:FAKE@ss/PASS_99@storage.example.com/upload",
			want: "<invalid-url>",
		},
		{
			name: "slash_in_password_with_query",
			in:   "https://u:p/w@storage.example.com/upload?sig=FAKE",
			want: "<invalid-url>",
		},
		{
			name: "question_mark_in_password",
			in:   "https://alice:FAKE?PASS_99@storage.example.com/upload",
			want: "<invalid-url>",
		},
		{
			name: "port_path_before_at",
			in:   "https://u:8461/FAKE_SEG@storage.example.com/upload?sig=FAKE",
			want: "<invalid-url>",
		},
		{
			name: "token_path_before_at",
			in:   "https://FAKE_TOK/seg@storage.example.com/upload?sig=FAKE",
			want: "<invalid-url>",
		},
		{
			name: "unparseable_url",
			in:   "://invalid url",
			want: "<invalid-url>",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactTrajectoryUploadURL(tc.in); got != tc.want {
				t.Errorf("redactTrajectoryUploadURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
