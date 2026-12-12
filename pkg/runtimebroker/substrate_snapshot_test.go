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

package runtimebroker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type snapshotRevertRuntime struct {
	*runtime.MockRuntime
	tagSupported    bool
	revertSupported bool
	createTagErr    error
	revertErr       error

	mu       sync.Mutex
	tagCalls []struct {
		ref  runtime.RunRef
		opts runtime.CreateSnapshotTagOptions
	}
	revertCalls []runtime.RunRef
}

func (r *snapshotRevertRuntime) SnapshotTagSupported() bool { return r.tagSupported }
func (r *snapshotRevertRuntime) RevertSupported() bool      { return r.revertSupported }

func (r *snapshotRevertRuntime) CreateTag(_ context.Context, ref runtime.RunRef, opts runtime.CreateSnapshotTagOptions) (*runtime.SnapshotTagInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tagCalls = append(r.tagCalls, struct {
		ref  runtime.RunRef
		opts runtime.CreateSnapshotTagOptions
	}{ref: ref, opts: opts})
	if r.createTagErr != nil {
		return nil, r.createTagErr
	}
	return &runtime.SnapshotTagInfo{
		Atespace:  "scion-proj",
		Name:      opts.Name,
		Published: opts.Published,
		Template:  "tmpl-uid-1",
		State:     "DURABLE_SNAPSHOT_STATE_COMPLETED",
	}, nil
}

func (r *snapshotRevertRuntime) GetTag(context.Context, string, string) (*runtime.SnapshotTagInfo, error) {
	return nil, nil
}
func (r *snapshotRevertRuntime) ListTags(context.Context, string) ([]runtime.SnapshotTagInfo, error) {
	return nil, nil
}
func (r *snapshotRevertRuntime) DeleteTag(context.Context, string, string) error { return nil }

func (r *snapshotRevertRuntime) Revert(_ context.Context, ref runtime.RunRef) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revertCalls = append(r.revertCalls, ref)
	return r.revertErr
}

var (
	_ runtime.SnapshotTagger = (*snapshotRevertRuntime)(nil)
	_ runtime.Reverter       = (*snapshotRevertRuntime)(nil)
)

func doActionWithBody(srv *Server, method, action, runID, body string) *httptest.ResponseRecorder {
	path := "/api/v1/agents/dev/" + action
	if runID != "" {
		path += "?runId=" + runID
	}
	w := httptest.NewRecorder()
	srv.handleAgentAction(w, httptest.NewRequest(method, path, strings.NewReader(body)), "dev", stopLookupProjectID, action)
	return w
}

func TestBroker_SnapshotTagAgent(t *testing.T) {
	t.Run("happy_path", func(t *testing.T) {
		stops := &stopRecorder{}
		rt := &snapshotRevertRuntime{
			MockRuntime:  devEntryRuntime("substrate", "scion-proj/dev", "run-1", stopLookupProjectID, stops),
			tagSupported: true,
		}
		srv := newBrokerWithDefault(t, rt)

		w := doActionWithBody(srv, http.MethodPost, api.AgentActionSnapshotTag, "run-1", `{"name":"warm-main","published":true}`)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s, want 200", w.Code, w.Body.String())
		}
		var resp SnapshotTagResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if resp.Atespace != "scion-proj" || resp.Name != "warm-main" || !resp.Published {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if len(rt.tagCalls) != 1 || rt.tagCalls[0].ref.ID != "scion-proj/dev" || rt.tagCalls[0].ref.RunID != "run-1" {
			t.Fatalf("unexpected CreateTag calls: %+v", rt.tagCalls)
		}
	})

	t.Run("method_and_validation_guards", func(t *testing.T) {
		stops := &stopRecorder{}
		rt := &snapshotRevertRuntime{
			MockRuntime:  devEntryRuntime("substrate", "scion-proj/dev", "run-1", stopLookupProjectID, stops),
			tagSupported: true,
		}
		srv := newBrokerWithDefault(t, rt)

		if w := doActionWithBody(srv, http.MethodGet, api.AgentActionSnapshotTag, "", ""); w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET status=%d, want 405", w.Code)
		}
		if w := doActionWithBody(srv, http.MethodPost, api.AgentActionSnapshotTag, "", ""); w.Code != http.StatusBadRequest {
			t.Fatalf("empty body status=%d, want 400", w.Code)
		}
		if w := doActionWithBody(srv, http.MethodPost, api.AgentActionSnapshotTag, "", `{"name":"Bad/Name"}`); w.Code != http.StatusBadRequest {
			t.Fatalf("invalid tag name status=%d, want 400", w.Code)
		}
	})

	t.Run("unsupported_runtime_returns_501", func(t *testing.T) {
		stops := &stopRecorder{}
		rt := &snapshotRevertRuntime{
			MockRuntime:  devEntryRuntime("docker", "c-dev", "run-1", stopLookupProjectID, stops),
			tagSupported: false,
		}
		srv := newBrokerWithDefault(t, rt)

		w := doActionWithBody(srv, http.MethodPost, api.AgentActionSnapshotTag, "run-1", `{"name":"warm-main"}`)
		if w.Code != http.StatusNotImplemented {
			t.Fatalf("status=%d body=%s, want 501", w.Code, w.Body.String())
		}
	})

	t.Run("error_mapping", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			err         error
			wantCode    int
			wantMsg     string
			forbidTexts []string
		}{
			{
				name:        "already_exists",
				err:         fmt.Errorf("substrate: tag scion-proj/warm-main: %w (worker-pod-9a1b gs://internal-snap-bucket/tags/warm-main)", runtime.ErrTagAlreadyExists),
				wantCode:    http.StatusConflict,
				wantMsg:     `snapshot tag "warm-main" already exists`,
				forbidTexts: []string{"scion-proj", "worker-pod-9a1b", "gs://internal-snap-bucket"},
			},
			{name: "target_gone", err: fmt.Errorf("gone: %w", runtime.ErrSnapshotTargetGone), wantCode: http.StatusNotFound},
			{name: "run_mismatch", err: fmt.Errorf("mismatch: %w", runtime.ErrRunMismatch), wantCode: http.StatusNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stops := &stopRecorder{}
				rt := &snapshotRevertRuntime{
					MockRuntime:  devEntryRuntime("substrate", "scion-proj/dev", "run-1", stopLookupProjectID, stops),
					tagSupported: true,
					createTagErr: tc.err,
				}
				srv := newBrokerWithDefault(t, rt)
				w := doActionWithBody(srv, http.MethodPost, api.AgentActionSnapshotTag, "run-1", `{"name":"warm-main"}`)
				if w.Code != tc.wantCode {
					t.Fatalf("status=%d body=%s, want %d", w.Code, w.Body.String(), tc.wantCode)
				}
				body := w.Body.String()
				if tc.wantMsg != "" {
					var errResp struct {
						Error struct {
							Message string `json:"message"`
						} `json:"error"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
						t.Fatalf("decode error response %s: %v", body, err)
					}
					if errResp.Error.Message != tc.wantMsg {
						t.Fatalf("error.message=%q, want %q (body=%s)", errResp.Error.Message, tc.wantMsg, body)
					}
				}
				for _, forbidden := range tc.forbidTexts {
					if strings.Contains(body, forbidden) {
						t.Fatalf("HTTP %d response leaked internal detail %q: %s", w.Code, forbidden, body)
					}
				}
			})
		}
	})

	t.Run("missing_agent_returns_404", func(t *testing.T) {
		rt := &snapshotRevertRuntime{
			MockRuntime: &runtime.MockRuntime{
				NameFunc: func() string { return "substrate" },
				ListFunc: func(context.Context, map[string]string) ([]api.AgentInfo, error) { return nil, nil },
			},
			tagSupported: true,
		}
		srv := newBrokerWithDefault(t, rt)
		w := doActionWithBody(srv, http.MethodPost, api.AgentActionSnapshotTag, "", `{"name":"warm-main"}`)
		if w.Code != http.StatusNotFound {
			t.Fatalf("missing agent status=%d body=%s, want 404", w.Code, w.Body.String())
		}
	})
}

func TestBroker_RevertAgent(t *testing.T) {
	t.Run("happy_path", func(t *testing.T) {
		stops := &stopRecorder{}
		rt := &snapshotRevertRuntime{
			MockRuntime:     devEntryRuntime("substrate", "scion-proj/dev", "run-1", stopLookupProjectID, stops),
			revertSupported: true,
		}
		srv := newBrokerWithDefault(t, rt)

		w := doActionWithBody(srv, http.MethodPost, api.AgentActionRevert, "run-1", "")
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s, want 200", w.Code, w.Body.String())
		}
		var resp RevertAgentResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if !resp.Reverted {
			t.Fatalf("expected reverted=true, got %+v", resp)
		}
		if len(rt.revertCalls) != 1 || rt.revertCalls[0].ID != "scion-proj/dev" || rt.revertCalls[0].RunID != "run-1" {
			t.Fatalf("unexpected Revert calls: %+v", rt.revertCalls)
		}
	})

	t.Run("unsupported_runtime_returns_501", func(t *testing.T) {
		stops := &stopRecorder{}
		rt := &snapshotRevertRuntime{
			MockRuntime:     devEntryRuntime("docker", "c-dev", "run-1", stopLookupProjectID, stops),
			revertSupported: false,
		}
		srv := newBrokerWithDefault(t, rt)

		w := doActionWithBody(srv, http.MethodPost, api.AgentActionRevert, "run-1", "")
		if w.Code != http.StatusNotImplemented {
			t.Fatalf("status=%d body=%s, want 501", w.Code, w.Body.String())
		}
	})

	t.Run("error_mapping", func(t *testing.T) {
		rawGRPCPrecond := status.Error(codes.FailedPrecondition, "worker-pod-7f8a: no local snapshot at gs://internal-substrate-bucket/snaps/abc")
		for _, tc := range []struct {
			name        string
			err         error
			wantCode    int
			wantMsg     string
			forbidTexts []string
		}{
			{
				name:        "precondition",
				err:         fmt.Errorf("substrate: revert actor scion-proj/dev: %w (%v)", runtime.ErrRevertPrecondition, rawGRPCPrecond),
				wantCode:    http.StatusConflict,
				wantMsg:     runtime.ErrRevertPrecondition.Error(),
				forbidTexts: []string{"scion-proj/dev", "worker-pod-7f8a", "gs://internal-substrate-bucket", "FailedPrecondition"},
			},
			{name: "target_gone", err: fmt.Errorf("gone: %w", runtime.ErrSnapshotTargetGone), wantCode: http.StatusNotFound},
			{name: "run_mismatch", err: fmt.Errorf("mismatch: %w", runtime.ErrRunMismatch), wantCode: http.StatusNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				stops := &stopRecorder{}
				rt := &snapshotRevertRuntime{
					MockRuntime:     devEntryRuntime("substrate", "scion-proj/dev", "run-1", stopLookupProjectID, stops),
					revertSupported: true,
					revertErr:       tc.err,
				}
				srv := newBrokerWithDefault(t, rt)
				w := doActionWithBody(srv, http.MethodPost, api.AgentActionRevert, "run-1", "")
				if w.Code != tc.wantCode {
					t.Fatalf("status=%d body=%s, want %d", w.Code, w.Body.String(), tc.wantCode)
				}
				body := w.Body.String()
				if tc.wantMsg != "" {
					var errResp struct {
						Error struct {
							Message string `json:"message"`
						} `json:"error"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &errResp); err != nil {
						t.Fatalf("decode error response %s: %v", body, err)
					}
					if errResp.Error.Message != tc.wantMsg {
						t.Fatalf("error.message=%q, want %q (body=%s)", errResp.Error.Message, tc.wantMsg, body)
					}
				}
				for _, forbidden := range tc.forbidTexts {
					if strings.Contains(body, forbidden) {
						t.Fatalf("HTTP %d response leaked internal detail %q: %s", w.Code, forbidden, body)
					}
				}
			})
		}
	})
}
