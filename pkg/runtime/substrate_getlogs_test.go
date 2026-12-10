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

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	sciontoolsubstrate "github.com/GoogleCloudPlatform/scion/pkg/sciontool/substrate"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

func TestSubstrateMaxLogsLinesMatchesAPI(t *testing.T) {
	if sciontoolsubstrate.MaxLogsLines != api.MaxAgentLogTail {
		t.Fatalf("sciontoolsubstrate.MaxLogsLines = %d, want api.MaxAgentLogTail (%d)",
			sciontoolsubstrate.MaxLogsLines, api.MaxAgentLogTail)
	}
}

func TestSubstrateGetLogs_SuccessAndNoKubernetesCalls(t *testing.T) {
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	k8sClient := k8sfake.NewClientset()

	var gotMethod, gotPath, gotQuery, gotAuth, gotTarget string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotTarget = r.Header.Get(substrate.TargetActorHeader)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(logsResponse{
			Logs:      "2026-12-10T00:00:01Z [sciontool] [INFO] startup ok\n",
			Truncated: false,
		})
	}))
	defer ts.Close()

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sClient, config.V1SubstrateConfig{})
	id := "scion-550e8400-e29/test-agent"
	substrateAgentStateMu.Lock()
	substrateControlTokens[id] = "logs-secret-token"
	substrateAgentStateMu.Unlock()
	t.Cleanup(func() {
		substrateAgentStateMu.Lock()
		delete(substrateControlTokens, id)
		substrateAgentStateMu.Unlock()
	})

	t.Run("GetLogs omits lines query", func(t *testing.T) {
		logs, err := rt.GetLogs(context.Background(), id)
		if err != nil {
			t.Fatalf("GetLogs() error = %v", err)
		}
		if logs != "2026-12-10T00:00:01Z [sciontool] [INFO] startup ok\n" {
			t.Errorf("GetLogs() = %q", logs)
		}
		if gotMethod != http.MethodGet || gotPath != substrateLogsPath || gotQuery != "" {
			t.Errorf("request = %s %s?%s, want GET %s", gotMethod, gotPath, gotQuery, substrateLogsPath)
		}
		if gotAuth != "Bearer logs-secret-token" {
			t.Errorf("Authorization = %q, want Bearer logs-secret-token", gotAuth)
		}
		if gotTarget != id {
			t.Errorf("%s = %q, want %q", substrate.TargetActorHeader, gotTarget, id)
		}
	})

	t.Run("GetLogsTail passes lines query", func(t *testing.T) {
		logs, err := rt.GetLogsTail(context.Background(), id, 42)
		if err != nil {
			t.Fatalf("GetLogsTail() error = %v", err)
		}
		if logs == "" {
			t.Fatal("GetLogsTail() returned empty logs")
		}
		if gotQuery != "lines=42" {
			t.Errorf("query = %q, want lines=42", gotQuery)
		}
	})

	// Regression guard: Substrate GetLogs must NEVER touch the Kubernetes API
	// (worker pods are shared across tenants).
	if actions := k8sClient.Actions(); len(actions) != 0 {
		t.Errorf("GetLogs() made Kubernetes action(s) %v, want zero", actions)
	}
}

func TestSubstrateGetLogs_RejectsInvalidTailOrIDOrMissingToken(t *testing.T) {
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	k8sClient := k8sfake.NewClientset()
	var routerCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routerCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sClient, config.V1SubstrateConfig{})

	if _, err := rt.GetLogsTail(context.Background(), "scion-proj/agent", -1); err == nil {
		t.Error("expected error for negative tail")
	}
	if _, err := rt.GetLogsTail(context.Background(), "scion-proj/agent", api.MaxAgentLogTail+1); err == nil {
		t.Error("expected error for tail > MaxAgentLogTail")
	}
	if _, err := rt.GetLogs(context.Background(), "bad-id-no-slash"); err == nil {
		t.Error("expected error for invalid actor id")
	}
	if _, err := rt.GetLogs(context.Background(), "scion-proj/unknown-agent"); err == nil {
		t.Error("expected error when no control token is cached")
	}

	if calls := rec.list(); len(calls) != 0 {
		t.Errorf("expected zero ateapi calls on local validation failures, got %v", calls)
	}
	if routerCalls.Load() != 0 {
		t.Errorf("expected zero router calls on local validation failures, got %d", routerCalls.Load())
	}
	if actions := k8sClient.Actions(); len(actions) != 0 {
		t.Errorf("expected zero k8s actions, got %v", actions)
	}
}

// TestSubstrateGetLogs_NonRunningActorDoesNotHitRouter verifies that calling
// GetLogs on a SUSPENDED (or otherwise non-RUNNING) actor never sends a request
// through atenet-router, preventing accidental auto-resume of suspended actors.
func TestSubstrateGetLogs_NonRunningActorDoesNotHitRouter(t *testing.T) {
	states := []ateapipb.ActorState{
		ateapipb.ActorState_ACTOR_STATE_SUSPENDED,
		ateapipb.ActorState_ACTOR_STATE_SUSPENDING,
		ateapipb.ActorState_ACTOR_STATE_CRASHED,
		ateapipb.ActorState_ACTOR_STATE_DELETING,
		ateapipb.ActorState_ACTOR_STATE_RESUMING,
	}

	for _, st := range states {
		t.Run(st.String(), func(t *testing.T) {
			rec := &callRecorder{}
			fc := newFakeControlClient(rec)
			fc.getActor = func(req *ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
				return &ateapipb.Actor{
					Metadata: &ateapipb.ResourceMetadata{
						Atespace: req.GetActor().GetAtespace(),
						Name:     req.GetActor().GetName(),
						Uid:      fakeActorUID,
					},
					Status: &ateapipb.ActorStatus{State: st},
				}, nil
			}
			k8sClient := k8sfake.NewClientset()
			var routerCalls atomic.Int32
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				routerCalls.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			defer ts.Close()

			rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sClient, config.V1SubstrateConfig{})
			id := "scion-proj/suspended-agent"
			substrateAgentStateMu.Lock()
			substrateControlTokens[id] = "tok-susp"
			substrateAgentStateMu.Unlock()
			t.Cleanup(func() {
				substrateAgentStateMu.Lock()
				delete(substrateControlTokens, id)
				substrateAgentStateMu.Unlock()
			})

			_, err := rt.GetLogs(context.Background(), id)
			if err == nil {
				t.Fatalf("GetLogs() error = nil for state %s, want error", st)
			}
			if errors.Is(err, ErrLogsNotSupported) {
				t.Errorf("GetLogs() for state %s should not wrap ErrLogsNotSupported: %v", st, err)
			}
			if routerCalls.Load() != 0 {
				t.Errorf("router received %d call(s) for %s actor; must never auto-resume via router", routerCalls.Load(), st)
			}
			if actions := k8sClient.Actions(); len(actions) != 0 {
				t.Errorf("expected zero k8s actions, got %v", actions)
			}
		})
	}
}

func TestSubstrateGetLogs_GetActorErrorStopsBeforeRouter(t *testing.T) {
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
		return nil, status.Error(codes.NotFound, "actor gone")
	}
	var routerCalls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		routerCalls.Add(1)
	}))
	defer ts.Close()

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sfake.NewClientset(), config.V1SubstrateConfig{})
	id := "scion-proj/gone-agent"
	substrateAgentStateMu.Lock()
	substrateControlTokens[id] = "tok-gone"
	substrateAgentStateMu.Unlock()
	t.Cleanup(func() {
		substrateAgentStateMu.Lock()
		delete(substrateControlTokens, id)
		substrateAgentStateMu.Unlock()
	})

	if _, err := rt.GetLogs(context.Background(), id); err == nil {
		t.Fatal("expected error when GetActor returns NotFound")
	}
	if routerCalls.Load() != 0 {
		t.Errorf("router received %d call(s), want 0", routerCalls.Load())
	}
}

func TestSubstrateGetLogs_OlderControlServer404MapsToErrLogsNotSupported(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		body           string
		wantNotSupport bool
	}{
		{"old go ServeMux 404", http.StatusNotFound, "404 page not found\n", true},
		{"explicit 501", http.StatusNotImplemented, "not implemented\n", true},
		{"router 404 body is not treated as unsupported", http.StatusNotFound, "unknown actor\n", false},
		{"422 refusal is not treated as unsupported", http.StatusUnprocessableEntity, "agent log file refused\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &callRecorder{}
			fc := newFakeControlClient(rec)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()

			rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sfake.NewClientset(), config.V1SubstrateConfig{})
			id := "scion-deadbeef0000/legacy-actor"
			substrateAgentStateMu.Lock()
			substrateControlTokens[id] = "tok-legacy"
			substrateExecSecrets[id] = map[string]string{"KEY": "super-secret-value-12345"}
			substrateAgentStateMu.Unlock()
			t.Cleanup(func() {
				substrateAgentStateMu.Lock()
				delete(substrateControlTokens, id)
				delete(substrateExecSecrets, id)
				substrateAgentStateMu.Unlock()
			})

			_, err := rt.GetLogs(context.Background(), id)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if got := errors.Is(err, ErrLogsNotSupported); got != tc.wantNotSupport {
				t.Errorf("errors.Is(err, ErrLogsNotSupported) = %v, want %v (err = %v)", got, tc.wantNotSupport, err)
			}
			if tc.wantNotSupport && strings.Contains(err.Error(), "scion-deadbeef0000") {
				t.Errorf("ErrLogsNotSupported wrap leaked tenant id: %v", err)
			}
		})
	}
}

func TestSubstrateGetLogs_RedactsAndTruncatesErrorBody(t *testing.T) {
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	const secret = "sk-substrate-logs-secret-987654321"
	// Place secret straddling maxEmbeddedErrorBytes to prove redaction runs before truncation.
	pad := strings.Repeat("a", maxEmbeddedErrorBytes-len(secret)/2)
	errBody := pad + secret + strings.Repeat("b", 1024)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(errBody))
	}))
	defer ts.Close()

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sfake.NewClientset(), config.V1SubstrateConfig{})
	id := "scion-proj/err-agent"
	substrateAgentStateMu.Lock()
	substrateControlTokens[id] = "tok-err"
	substrateExecSecrets[id] = map[string]string{"API_KEY": secret}
	substrateAgentStateMu.Unlock()
	t.Cleanup(func() {
		substrateAgentStateMu.Lock()
		delete(substrateControlTokens, id)
		delete(substrateExecSecrets, id)
		substrateAgentStateMu.Unlock()
	})

	_, err := rt.GetLogs(context.Background(), id)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	msg := err.Error()
	if strings.Contains(msg, secret) || strings.Contains(msg, secret[:12]) {
		t.Errorf("error leaked secret: %q", msg)
	}
	if !strings.Contains(msg, "truncated") {
		t.Errorf("expected truncation marker in error: %q", msg)
	}
}

func TestSubstrateGetLogs_RejectsOversizedResponseBody(t *testing.T) {
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		chunk := strings.Repeat("x", 64*1024)
		written := int64(0)
		for written <= maxLogsResponseBodyBytes+64*1024 {
			n, err := w.Write([]byte(chunk))
			if err != nil {
				return
			}
			written += int64(n)
		}
	}))
	defer ts.Close()

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sfake.NewClientset(), config.V1SubstrateConfig{})
	id := "scion-proj/huge-resp-agent"
	substrateAgentStateMu.Lock()
	substrateControlTokens[id] = "tok-huge"
	substrateAgentStateMu.Unlock()
	t.Cleanup(func() {
		substrateAgentStateMu.Lock()
		delete(substrateControlTokens, id)
		substrateAgentStateMu.Unlock()
	})

	_, err := rt.GetLogs(context.Background(), id)
	if err == nil {
		t.Fatal("expected error for oversized logs response body")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("error = %v, want size-limit error", err)
	}
}

func TestSubstrateGetLogs_TailZeroOmitsLinesParam(t *testing.T) {
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	var gotQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(sciontoolsubstrate.LogsResponse{Logs: "full-log\n"})
	}))
	defer ts.Close()

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sfake.NewClientset(), config.V1SubstrateConfig{})
	id := "scion-proj/tail-zero-agent"
	substrateAgentStateMu.Lock()
	substrateControlTokens[id] = "tok-tail-zero"
	substrateAgentStateMu.Unlock()
	t.Cleanup(func() {
		substrateAgentStateMu.Lock()
		delete(substrateControlTokens, id)
		substrateAgentStateMu.Unlock()
	})

	logs, err := rt.GetLogsTail(context.Background(), id, 0)
	if err != nil {
		t.Fatalf("GetLogsTail(0) error = %v", err)
	}
	if logs != "full-log\n" {
		t.Errorf("logs = %q, want %q", logs, "full-log\n")
	}
	if gotQuery != "" {
		t.Errorf("query = %q, want empty for tail=0", gotQuery)
	}
}

func TestSubstrateGetLogs_MalformedJSONAndUnauthorized(t *testing.T) {
	t.Run("malformed 200 JSON fails cleanly", func(t *testing.T) {
		rec := &callRecorder{}
		fc := newFakeControlClient(rec)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{not-json"))
		}))
		defer ts.Close()

		rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sfake.NewClientset(), config.V1SubstrateConfig{})
		id := "scion-proj/badjson-agent"
		substrateAgentStateMu.Lock()
		substrateControlTokens[id] = "tok-badjson"
		substrateAgentStateMu.Unlock()
		t.Cleanup(func() {
			substrateAgentStateMu.Lock()
			delete(substrateControlTokens, id)
			substrateAgentStateMu.Unlock()
		})

		_, err := rt.GetLogs(context.Background(), id)
		if err == nil {
			t.Fatal("expected error for malformed JSON, got nil")
		}
		if !strings.Contains(err.Error(), "decode") {
			t.Errorf("error = %v, want decode error", err)
		}
	})

	t.Run("401 unauthorized redacts echoed controlToken", func(t *testing.T) {
		rec := &callRecorder{}
		fc := newFakeControlClient(rec)
		const controlTok = "tok-super-secret-control-bearer-value-123456"
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized token=" + controlTok))
		}))
		defer ts.Close()

		rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sfake.NewClientset(), config.V1SubstrateConfig{})
		id := "scion-proj/unauth-agent"
		substrateAgentStateMu.Lock()
		substrateControlTokens[id] = controlTok
		substrateAgentStateMu.Unlock()
		t.Cleanup(func() {
			substrateAgentStateMu.Lock()
			delete(substrateControlTokens, id)
			substrateAgentStateMu.Unlock()
		})

		_, err := rt.GetLogs(context.Background(), id)
		if err == nil {
			t.Fatal("expected error for 401, got nil")
		}
		if errors.Is(err, ErrLogsNotSupported) {
			t.Errorf("401 must not map to ErrLogsNotSupported: %v", err)
		}
		if strings.Contains(err.Error(), controlTok) {
			t.Errorf("error leaked controlToken: %v", err)
		}
		if !strings.Contains(err.Error(), "401") {
			t.Errorf("error = %v, want HTTP 401 mention", err)
		}
	})
}

func TestSubstrateGetLogs_WorstCaseJSONExpansionAccepted(t *testing.T) {
	rec := &callRecorder{}
	fc := newFakeControlClient(rec)
	// Worst-case JSON expansion in Go's encoding/json is 6x per byte (\u0000).
	// Verify a full MaxLogsBytes payload of NUL bytes fits inside maxLogsResponseBodyBytes.
	payload := strings.Repeat("\x00", int(sciontoolsubstrate.MaxLogsBytes))
	encoded, err := json.Marshal(sciontoolsubstrate.LogsResponse{Logs: payload, Truncated: true})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if int64(len(encoded)) > maxLogsResponseBodyBytes {
		t.Fatalf("encoded worst-case payload (%d bytes) exceeds maxLogsResponseBodyBytes (%d)", len(encoded), maxLogsResponseBodyBytes)
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(encoded)
	}))
	defer ts.Close()

	rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(ts.URL), k8sfake.NewClientset(), config.V1SubstrateConfig{})
	id := "scion-proj/expand-agent"
	substrateAgentStateMu.Lock()
	substrateControlTokens[id] = "tok-expand-123456"
	substrateAgentStateMu.Unlock()
	t.Cleanup(func() {
		substrateAgentStateMu.Lock()
		delete(substrateControlTokens, id)
		substrateAgentStateMu.Unlock()
	})

	logs, err := rt.GetLogs(context.Background(), id)
	if err != nil {
		t.Fatalf("GetLogs() error = %v", err)
	}
	if len(logs) != len(payload) {
		t.Errorf("len(logs) = %d, want %d", len(logs), len(payload))
	}
}

func TestSubstrateGetLogs_PreservesContextSentinelsThroughRedaction(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"canceled", context.Canceled, context.Canceled},
		{"deadline exceeded", context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &callRecorder{}
			fc := newFakeControlClient(rec)
			const secret = "sk-context-sentinel-secret-99999"
			fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
				return nil, errors.Join(tc.err, errors.New("leaked="+secret))
			}

			rt := NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient("http://127.0.0.1:1"), k8sfake.NewClientset(), config.V1SubstrateConfig{})
			id := "scion-proj/ctx-agent"
			substrateAgentStateMu.Lock()
			substrateControlTokens[id] = "tok-ctx-123456"
			substrateExecSecrets[id] = map[string]string{"SECRET": secret}
			substrateAgentStateMu.Unlock()
			t.Cleanup(func() {
				substrateAgentStateMu.Lock()
				delete(substrateControlTokens, id)
				delete(substrateExecSecrets, id)
				substrateAgentStateMu.Unlock()
			})

			_, err := rt.GetLogs(context.Background(), id)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("errors.Is(err, %v) = false (err = %v)", tc.want, err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaked secret: %v", err)
			}
		})
	}
}

// TestSubstrateGetLogs_WithUUIDActorNameFromRun verifies that Run -> List ->
// GetLogs / GetLogsTail works seamlessly with #7109's UUID-based actor names
// ("<atespace>/scion-<uuid>") and does not regress when a fresh actor replaces
// a deleted actor with the same slug.
func TestSubstrateGetLogs_WithUUIDActorNameFromRun(t *testing.T) {
	rec := &callRecorder{}
	rt, fc, fa, closeServer := newTestSubstrateHarness(t, rec)
	defer closeServer()

	// Replace fakeActorServer's handler with a router that handles bootstrap +
	// healthz via fa and also serves /scion/v1/logs verifying the UUID actor
	// header and bearer token minted by Run.
	var gotLogsTarget, gotLogsAuth, gotLogsQuery string
	mux := http.NewServeMux()
	mux.Handle(substrateHealthzPath, fa.handler())
	mux.Handle(substrateBootstrapPath, fa.handler())
	mux.HandleFunc(substrateLogsPath, func(w http.ResponseWriter, r *http.Request) {
		gotLogsTarget = r.Header.Get(substrate.TargetActorHeader)
		gotLogsAuth = r.Header.Get("Authorization")
		gotLogsQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(logsResponse{Logs: "uuid-actor-log-line\n"})
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()
	rt.router = substrate.NewRouterClient(ts.URL)

	cfg := testSubstrateRunConfig()
	cfg.Labels["scion.name"] = "my-agent"
	id, err := rt.Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	atespace, actorName, err := splitSubstrateID(id)
	if err != nil {
		t.Fatalf("splitSubstrateID(%q): %v", id, err)
	}
	if !strings.HasPrefix(actorName, substrateActorNamePrefix) || actorName == cfg.Name {
		t.Fatalf("Run() actorName = %q, want UUID-based scion-* name distinct from %q", actorName, cfg.Name)
	}

	// Simulate broker lookup: List maps the UUID actor back to scion.name and
	// returns ContainerID == "<atespace>/<uuid>".
	fc.listActors = func(*ateapipb.ListActorsRequest) (*ateapipb.ListActorsResponse, error) {
		return &ateapipb.ListActorsResponse{
			Actors: []*ateapipb.Actor{{
				Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}},
		}, nil
	}
	agents, err := rt.List(context.Background(), map[string]string{"scion.name": "my-agent", "scion.project_id": cfg.ProjectID})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(agents) != 1 || agents[0].ContainerID != id || agents[0].Name != "my-agent" {
		t.Fatalf("List() = %+v, want single agent named %q with ContainerID %q", agents, "my-agent", id)
	}

	logs, err := rt.GetLogsTail(context.Background(), agents[0].ContainerID, 5)
	if err != nil {
		t.Fatalf("GetLogsTail() error = %v", err)
	}
	if logs != "uuid-actor-log-line\n" {
		t.Errorf("GetLogsTail() = %q, want %q", logs, "uuid-actor-log-line\n")
	}
	if gotLogsTarget != id {
		t.Errorf("%s = %q, want %q", substrate.TargetActorHeader, gotLogsTarget, id)
	}
	if gotLogsQuery != "lines=5" {
		t.Errorf("query = %q, want lines=5", gotLogsQuery)
	}
	if fa.lastBootstrap == nil || gotLogsAuth != "Bearer "+fa.lastBootstrap.ControlToken {
		t.Errorf("Authorization header did not match Run's bootstrapped control token")
	}
}
