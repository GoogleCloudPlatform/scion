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
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// suspendingControlClient adds SuspendActor and stateful ResumeActor to the
// package's fake ateapi client: SuspendActor records the request and marks the
// actor SUSPENDED (keeping it and its egress policy), and ResumeActor marks it
// RUNNING again.
type suspendingControlClient struct {
	*fakeSubstrateControlClient
	suspendCalls []*ateapipb.SuspendActorRequest
	resumeCalls  []*ateapipb.ResumeActorRequest
	suspendErr   error
}

func (c *suspendingControlClient) SuspendActor(_ context.Context, in *ateapipb.SuspendActorRequest, _ ...grpc.CallOption) (*ateapipb.SuspendActorResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.suspendCalls = append(c.suspendCalls, in)
	if c.suspendErr != nil {
		return nil, c.suspendErr
	}
	actor := c.actors[in.GetActor().GetAtespace()+"/"+in.GetActor().GetName()]
	if actor == nil {
		actor = &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: in.GetActor().GetAtespace(), Name: in.GetActor().GetName()}}
	}
	actor.Status = &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}
	return &ateapipb.SuspendActorResponse{Actor: actor}, nil
}

func (c *suspendingControlClient) ResumeActor(_ context.Context, in *ateapipb.ResumeActorRequest, _ ...grpc.CallOption) (*ateapipb.ResumeActorResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resumeCalls = append(c.resumeCalls, in)
	actor := c.actors[in.GetActor().GetAtespace()+"/"+in.GetActor().GetName()]
	if actor != nil {
		actor.Status = &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING}
	}
	return &ateapipb.ResumeActorResponse{Actor: actor, Resumed: true}, nil
}

type statefulSubstrateActorServer struct {
	mu            sync.Mutex
	healthzStates map[string]string
	srv           *httptest.Server
}

func newStatefulSubstrateActorServer(t *testing.T) *statefulSubstrateActorServer {
	t.Helper()
	s := &statefulSubstrateActorServer{healthzStates: make(map[string]string)}
	mux := http.NewServeMux()
	mux.HandleFunc("/scion/v1/healthz", func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get(substrate.TargetActorHeader)
		s.mu.Lock()
		st := s.healthzStates[target]
		if st == "" {
			st = "awaiting-bootstrap"
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"state": st})
	})
	mux.HandleFunc("/scion/v1/bootstrap", func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get(substrate.TargetActorHeader)
		s.mu.Lock()
		s.healthzStates[target] = "running"
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/scion/v1/exec", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"exit_code": 0, "stdin_supported": true})
	})
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func newSuspendingSubstrateBroker(t *testing.T) (*Server, *suspendingControlClient, *runtime.SubstrateRuntime) {
	t.Helper()
	t.Cleanup(runtime.WipeSubstrateAgentStateForTest())
	fc := &suspendingControlClient{fakeSubstrateControlClient: newFakeSubstrateControlClient(&substrateEgressRecorder{})}
	actorServer := newStatefulSubstrateActorServer(t)
	rt := runtime.NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(actorServer.srv.URL), nil, config.V1SubstrateConfig{
		BootstrapAuth: config.SubstrateBootstrapAuthFirstWins,
	})
	mgr := agent.NewManager(rt)
	t.Cleanup(mgr.Close)
	cfg := testServerConfig()
	cfg.BrokerID = "test-broker-id"
	cfg.BrokerName = "test-host"
	cfg.ForceRuntime = ""
	return New(cfg, mgr, rt, config.RuntimeBuildRecord{}), fc, rt
}

// POST /api/v1/agents/{id}/suspend on a Substrate broker checkpoints the
// project's actor with SuspendActor (synchronous durability), keeps it, and
// answers 200 {"suspendMode":"native"}; a suspend for another project's
// same-slug agent touches nothing.
func TestSubstrateBroker_SuspendIsNative(t *testing.T) {
	const (
		projAID = "aaaaaaaaaaaa"
		projBID = "bbbbbbbbbbbb"
		actorA  = "proja--dev"
	)
	atespaceA := runtime.SubstrateAtespaceNameForTest(projAID)

	t.Run("own project", func(t *testing.T) {
		srv, fc, _ := newSuspendingSubstrateBroker(t)
		idA := runSubstrateAgentForProject(t, srv.manager, "dev", "proja", projAID, testProjectScionDir(t, "proja"))
		_, gotActorA, _ := strings.Cut(idA, "/")

		w := httptest.NewRecorder()
		srv.handleAgentAction(w, httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/suspend", nil), "dev", projAID, api.AgentActionSuspend)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s, want 200", w.Code, w.Body.String())
		}
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body) != 1 || body["suspendMode"] != "native" {
			t.Fatalf("body=%s (err %v), want {\"suspendMode\":\"native\"}", w.Body.String(), err)
		}

		fc.mu.Lock()
		defer fc.mu.Unlock()
		if len(fc.suspendCalls) != 1 {
			t.Fatalf("SuspendActor calls = %d, want 1", len(fc.suspendCalls))
		}
		req := fc.suspendCalls[0]
		if req.GetActor().GetAtespace() != atespaceA || req.GetActor().GetName() != gotActorA {
			t.Errorf("SuspendActor actor = %s/%s, want %s/%s", req.GetActor().GetAtespace(), req.GetActor().GetName(), atespaceA, gotActorA)
		}
		if req.GetOptions().GetMode() != ateapipb.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS {
			t.Errorf("SuspendActor mode = %v, want SYNCHRONOUS", req.GetOptions().GetMode())
		}
		if len(fc.deleteActorCalls) != 0 {
			t.Errorf("DeleteActor calls = %v, want none: a suspend keeps the actor", fc.deleteActorCalls)
		}
		if a := fc.actors[idA]; a == nil || a.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
			t.Errorf("actor after suspend = %v, want kept and SUSPENDED", a)
		}
	})

	t.Run("other project", func(t *testing.T) {
		srv, fc, _ := newSuspendingSubstrateBroker(t)
		runSubstrateAgentForProject(t, srv.manager, "dev", "proja", projAID, testProjectScionDir(t, "proja"))

		w := httptest.NewRecorder()
		srv.handleAgentAction(w, httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/suspend", nil), "dev", projBID, api.AgentActionSuspend)
		if w.Code == http.StatusOK {
			t.Fatalf("status=200 body=%s, want the stop path's answer for an agent absent from the project", w.Body.String())
		}
		fc.mu.Lock()
		defer fc.mu.Unlock()
		if len(fc.suspendCalls) != 0 || len(fc.deleteActorCalls) != 0 {
			t.Errorf("SuspendActor=%d DeleteActor=%d calls, want none", len(fc.suspendCalls), len(fc.deleteActorCalls))
		}
	})

	t.Run("run-scoped suspend then resume then run-scoped suspend", func(t *testing.T) {
		srv, fc, rt := newSuspendingSubstrateBroker(t)
		projPath := testProjectScionDir(t, "proja")
		baseCfg := runtime.RunConfig{
			Name:         actorA,
			Project:      "proja",
			ProjectID:    projAID,
			Image:        "us-docker.pkg.dev/proj/repo/scion-agent@sha256:" + strings.Repeat("a", 64),
			UnixUsername: "scion",
			NoAuth:       true,
			Annotations:  map[string]string{projectkeys.LabelProjectPath: projPath},
			Labels: map[string]string{
				"scion.name":               "dev",
				"scion.agent":              "true",
				projectkeys.LabelProject:   "proja",
				projectkeys.LabelProjectID: projAID,
				api.LabelRunID:             "run-1",
			},
		}
		if _, err := rt.Run(context.Background(), baseCfg); err != nil {
			t.Fatalf("Run(run-1): %v", err)
		}

		w1 := httptest.NewRecorder()
		srv.handleAgentAction(w1, httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/suspend?runId=run-1", nil), "dev", projAID, api.AgentActionSuspend)
		assertNativeSuspend(t, w1)

		// Resume in place under run-2 and suspend scoped to run-2.
		resumeCfg := baseCfg
		resumeCfg.Resume = true
		resumeCfg.Labels = map[string]string{
			"scion.name":               "dev",
			"scion.agent":              "true",
			projectkeys.LabelProject:   "proja",
			projectkeys.LabelProjectID: projAID,
			api.LabelRunID:             "run-2",
		}
		if _, err := rt.Run(context.Background(), resumeCfg); err != nil {
			t.Fatalf("Run(resume, run-2): %v", err)
		}

		// Stale suspend for run-1 must now 404 run_mismatch without suspending run-2.
		wStale := httptest.NewRecorder()
		srv.handleAgentAction(wStale, httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/suspend?runId=run-1", nil), "dev", projAID, api.AgentActionSuspend)
		if wStale.Code != http.StatusNotFound {
			t.Fatalf("stale suspend status=%d body=%s, want 404", wStale.Code, wStale.Body.String())
		}

		// Suspend for run-2 checkpoints cleanly.
		w2 := httptest.NewRecorder()
		srv.handleAgentAction(w2, httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/suspend?runId=run-2", nil), "dev", projAID, api.AgentActionSuspend)
		assertNativeSuspend(t, w2)

		fc.mu.Lock()
		defer fc.mu.Unlock()
		if len(fc.suspendCalls) != 2 {
			t.Fatalf("SuspendActor calls = %d, want 2", len(fc.suspendCalls))
		}
		if len(fc.deleteActorCalls) != 0 {
			t.Errorf("DeleteActor calls = %d, want 0", len(fc.deleteActorCalls))
		}
	})

	t.Run("actor deleted concurrently during SuspendActor answers stop envelope", func(t *testing.T) {
		srv, fc, _ := newSuspendingSubstrateBroker(t)
		runSubstrateAgentForProject(t, srv.manager, "dev", "proja", projAID, testProjectScionDir(t, "proja"))
		fc.mu.Lock()
		fc.suspendErr = status.Error(codes.NotFound, "actor already gone")
		fc.mu.Unlock()

		w := httptest.NewRecorder()
		srv.handleAgentAction(w, httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/suspend", nil), "dev", projAID, api.AgentActionSuspend)
		if w.Code != http.StatusAccepted {
			t.Fatalf("status=%d body=%s, want 202 stop envelope when target actor disappeared", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), `"suspendMode"`) {
			t.Fatalf("body=%s, must not report suspendMode when target actor disappeared", w.Body.String())
		}
	})

	t.Run("run-scoped delete and stop reject stale runId and recreate mints new UUID actor", func(t *testing.T) {
		srv, fc, rt := newSuspendingSubstrateBroker(t)
		projPath := testProjectScionDir(t, "proja")
		cfg1 := runtime.RunConfig{
			Name:         actorA,
			Project:      "proja",
			ProjectID:    projAID,
			Image:        "us-docker.pkg.dev/proj/repo/scion-agent@sha256:" + strings.Repeat("a", 64),
			UnixUsername: "scion",
			NoAuth:       true,
			Annotations:  map[string]string{projectkeys.LabelProjectPath: projPath},
			Labels: map[string]string{
				"scion.name":               "dev",
				"scion.agent":              "true",
				projectkeys.LabelProject:   "proja",
				projectkeys.LabelProjectID: projAID,
				api.LabelRunID:             "run-1",
			},
		}
		id1, err := rt.Run(context.Background(), cfg1)
		if err != nil {
			t.Fatalf("Run(run-1): %v", err)
		}

		// Stale delete and stop with run-old must return 404 run_mismatch without deleting id1.
		wDelStale := httptest.NewRecorder()
		srv.deleteAgent(wDelStale, httptest.NewRequest(http.MethodDelete, "/api/v1/agents/dev?runId=run-old", nil), "dev", projAID)
		if wDelStale.Code != http.StatusNotFound || decodeBrokerAPIError(t, wDelStale) != api.BrokerErrorCodeRunMismatch {
			t.Fatalf("stale delete status=%d body=%s, want 404 %s", wDelStale.Code, wDelStale.Body.String(), api.BrokerErrorCodeRunMismatch)
		}
		wStopStale := httptest.NewRecorder()
		srv.stopAgent(wStopStale, httptest.NewRequest(http.MethodPost, "/api/v1/agents/dev/stop?runId=run-old", nil), "dev", projAID)
		if wStopStale.Code != http.StatusNotFound || decodeBrokerAPIError(t, wStopStale) != api.BrokerErrorCodeRunMismatch {
			t.Fatalf("stale stop status=%d body=%s, want 404 %s", wStopStale.Code, wStopStale.Body.String(), api.BrokerErrorCodeRunMismatch)
		}
		fc.mu.Lock()
		if _, ok := fc.actors[id1]; !ok || len(fc.deleteActorCalls) != 0 {
			fc.mu.Unlock()
			t.Fatalf("stale delete/stop touched actor %q (deleteCalls=%d)", id1, len(fc.deleteActorCalls))
		}
		fc.mu.Unlock()

		// Direct runtime-level ErrRunMismatch after in-place suspend + resume
		// rotating run-1 -> run-2: finishResolvedStop must translate runtime
		// ErrRunMismatch to 404 run_mismatch without mutating the resumed actor.
		if err := rt.Suspend(context.Background(), runtime.RunRef{ID: id1, RunID: "run-1"}); err != nil {
			t.Fatalf("Suspend(run-1): %v", err)
		}
		cfgResumed := cfg1
		cfgResumed.Resume = true
		cfgResumed.Labels = map[string]string{
			"scion.name":               "dev",
			"scion.agent":              "true",
			projectkeys.LabelProject:   "proja",
			projectkeys.LabelProjectID: projAID,
			api.LabelRunID:             "run-2",
		}
		resumedID, err := rt.Run(context.Background(), cfgResumed)
		if err != nil {
			t.Fatalf("Run(Resume=true, run-2): %v", err)
		}
		if resumedID != id1 {
			t.Fatalf("in-place resume returned %q, want same UUID actor %q", resumedID, id1)
		}

		// Simulate the broker having resolved id1 while it still carried run-1,
		// right before in-place resume rotated the actor to run-2.
		wStopRace := httptest.NewRecorder()
		span := trace.SpanFromContext(context.Background())
		if ok := srv.finishResolvedStop(context.Background(), wStopRace, span, "dev", projAID,
			stopResolution{target: id1, mgr: srv.manager, runID: "run-1"},
			runtime.RunRef{ID: id1, RunID: "run-1"},
			stopOp,
		); ok {
			t.Fatal("finishResolvedStop() returned true on runtime ErrRunMismatch, want false")
		}
		if wStopRace.Code != http.StatusNotFound || decodeBrokerAPIError(t, wStopRace) != api.BrokerErrorCodeRunMismatch {
			t.Fatalf("raced stop status=%d body=%s, want 404 %s", wStopRace.Code, wStopRace.Body.String(), api.BrokerErrorCodeRunMismatch)
		}
		if _, err := srv.manager.DeleteTarget(context.Background(), "dev", "dev", runtime.RunRef{ID: id1, RunID: "run-1"}, false, "", false); !errors.Is(err, runtime.ErrRunMismatch) {
			t.Fatalf("DeleteTarget(stale run-1 after in-place resume) = %v, want ErrRunMismatch", err)
		}
		fc.mu.Lock()
		if _, ok := fc.actors[id1]; !ok || len(fc.deleteActorCalls) != 0 {
			fc.mu.Unlock()
			t.Fatalf("raced stale stop/delete touched resumed actor %q (deleteCalls=%d)", id1, len(fc.deleteActorCalls))
		}
		fc.mu.Unlock()

		// Matching runId (run-2) delete removes id1.
		wDel := httptest.NewRecorder()
		srv.deleteAgent(wDel, httptest.NewRequest(http.MethodDelete, "/api/v1/agents/dev?runId=run-2", nil), "dev", projAID)
		if wDel.Code != http.StatusNoContent {
			t.Fatalf("matching delete status=%d body=%s, want 204", wDel.Code, wDel.Body.String())
		}

		// Immediate recreate of the same slug mints a distinct UUID actor name.
		cfg2 := cfg1
		cfg2.Labels = map[string]string{
			"scion.name":               "dev",
			"scion.agent":              "true",
			projectkeys.LabelProject:   "proja",
			projectkeys.LabelProjectID: projAID,
			api.LabelRunID:             "run-3",
		}
		id2, err := rt.Run(context.Background(), cfg2)
		if err != nil {
			t.Fatalf("Run(run-3): %v", err)
		}
		if id2 == id1 {
			t.Fatalf("recreated actor reused container ID %q", id1)
		}
		if got, err := srv.LookupContainerID(context.Background(), "dev", projAID); err != nil || got != id2 {
			t.Fatalf("LookupContainerID after recreate = (%q, %v), want (%q, nil)", got, err, id2)
		}
	})
}
