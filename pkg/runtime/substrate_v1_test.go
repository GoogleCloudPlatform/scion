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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/substrateenv"
	"github.com/GoogleCloudPlatform/scion/pkg/transportauth"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

// wireCall is one RPC the generated v1 stub sent: its full gRPC method and
// a copy of its request message.
type wireCall struct {
	method string
	req    proto.Message
}

// wireRecorder backs a real generated ateapipb.ControlClient with a unary
// interceptor that records every call (full method path and request) and
// answers from canned replies, without any network. It proves what the
// re-vendored stubs actually put on the wire.
type wireRecorder struct {
	mu           sync.Mutex
	calls        []wireCall
	replies      map[string]func(req proto.Message) (proto.Message, error)
	egressPolicy *ateapipb.EgressPolicy
}

const controlService = "/substrate.ateapi.v1.Control/"

func newWireRecorder() *wireRecorder {
	running := func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
		}, nil
	}
	var w *wireRecorder
	w = &wireRecorder{replies: map[string]func(proto.Message) (proto.Message, error){
		"GetActor": running,
		"GetActorTemplate": func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "no template")
		},
		"CreateActorTemplate": func(req proto.Message) (proto.Message, error) {
			tmpl := proto.Clone(req.(*ateapipb.CreateActorTemplateRequest).GetActorTemplate()).(*ateapipb.ActorTemplate)
			tmpl.Status = &ateapipb.ActorTemplateStatus{GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{
				GoldenTag: &ateapipb.ObjectRef{Atespace: "ate-golden", Name: "golden"},
			}}
			return tmpl, nil
		},
		"CreateActor": func(req proto.Message) (proto.Message, error) {
			a := proto.Clone(req.(*ateapipb.CreateActorRequest).GetActor()).(*ateapipb.Actor)
			a.Metadata.Uid = fakeActorUID
			return a, nil
		},
		"CreateActorEgressPolicy": func(req proto.Message) (proto.Message, error) {
			ep := proto.Clone(req.(*ateapipb.CreateActorEgressPolicyRequest).GetEgressPolicy()).(*ateapipb.EgressPolicy)
			if ep.Metadata == nil {
				ep.Metadata = &ateapipb.ResourceMetadata{}
			}
			ep.Metadata.Uid = "egress-uid-default"
			ep.Metadata.Version = 1
			w.mu.Lock()
			w.egressPolicy = ep
			w.mu.Unlock()
			return proto.Clone(ep).(*ateapipb.EgressPolicy), nil
		},
		"GetActorEgressPolicy": func(proto.Message) (proto.Message, error) {
			w.mu.Lock()
			ep := w.egressPolicy
			w.mu.Unlock()
			if ep == nil {
				return &ateapipb.EgressPolicy{}, nil
			}
			return proto.Clone(ep).(*ateapipb.EgressPolicy), nil
		},
		"UpdateActorEgressPolicy": func(req proto.Message) (proto.Message, error) {
			ep := proto.Clone(req.(*ateapipb.UpdateActorEgressPolicyRequest).GetEgressPolicy()).(*ateapipb.EgressPolicy)
			w.mu.Lock()
			w.egressPolicy = ep
			w.mu.Unlock()
			return proto.Clone(ep).(*ateapipb.EgressPolicy), nil
		},
		"ResumeActor": func(proto.Message) (proto.Message, error) {
			return &ateapipb.ResumeActorResponse{
				Actor:   &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING}},
				Resumed: true,
			}, nil
		},
		"SuspendActor": func(proto.Message) (proto.Message, error) {
			return &ateapipb.SuspendActorResponse{
				Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}},
			}, nil
		},
		"MintActorJwt": func(req proto.Message) (proto.Message, error) {
			r := req.(*ateapipb.MintActorJwtRequest)
			sharedActorJWTAuthOnce.Do(func() {
				sharedActorJWTAuthInst, sharedActorJWTAuthErr = newTestActorJWTAuthority("https://idp.ate-system.svc", "test-kid-1")
			})
			if sharedActorJWTAuthErr != nil {
				return nil, status.Errorf(codes.Internal, "init test JWT authority: %v", sharedActorJWTAuthErr)
			}
			tok, err := sharedActorJWTAuthInst.mint(
				r.GetActor().GetAtespace(),
				r.GetActor().GetName(),
				fakeActorUID,
				r.GetAudiences(),
				r.GetExpirationSeconds(),
			)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "mint test actor JWT: %v", err)
			}
			return &ateapipb.MintActorJwtResponse{ActorJwt: tok}, nil
		},
	}}
	return w
}

func (w *wireRecorder) client(t *testing.T) ateapipb.ControlClient {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///ateapi.invalid",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			w.mu.Lock()
			w.calls = append(w.calls, wireCall{method: method, req: proto.Clone(req.(proto.Message))})
			answer := w.replies[strings.TrimPrefix(method, controlService)]
			w.mu.Unlock()
			if answer == nil {
				return nil // empty reply
			}
			resp, err := answer(req.(proto.Message))
			if err != nil {
				return err
			}
			proto.Merge(reply.(proto.Message), resp)
			return nil
		}),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return ateapipb.NewControlClient(conn)
}

// methods returns the RPC names called, in order.
func (w *wireRecorder) methods() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, len(w.calls))
	for i, c := range w.calls {
		out[i] = strings.TrimPrefix(c.method, controlService)
	}
	return out
}

// reset clears the recorded call log while preserving replies.
func (w *wireRecorder) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = nil
}

// last returns the request of the most recent call to rpc.
func (w *wireRecorder) last(t *testing.T, rpc string) proto.Message {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for i := len(w.calls) - 1; i >= 0; i-- {
		if w.calls[i].method == controlService+rpc {
			return w.calls[i].req
		}
	}
	t.Fatalf("no %s call recorded; calls: %v", rpc, w.calls)
	return nil
}

func newWireRuntime(t *testing.T, w *wireRecorder, sc config.V1SubstrateConfig) (*SubstrateRuntime, *fakeActorServer) {
	t.Helper()
	resetSubstrateAgentStateForTest(t)
	fa := newFakeActorServer(&callRecorder{})
	server := httptest.NewServer(fa.handler())
	t.Cleanup(server.Close)
	rt := NewSubstrateRuntimeForTest(w.client(t), substrate.NewRouterClient(server.URL), nil, sc)
	if substrate.EffectiveBootstrapAuth(sc) == config.SubstrateBootstrapAuthActorJWT {
		rt.SetActorJWKSProviderForTest(testSharedActorJWTAuthority(t).provider)
	}
	return rt, fa
}

// TestSubstrateV1Wire_CallSites drives every runtime call site through the
// real re-vendored stubs and pins the v1 wire: the service path
// /substrate.ateapi.v1.Control/<RPC>, and each request shape the v1.0.0
// API requires.
func TestSubstrateV1Wire_CallSites(t *testing.T) {
	w := newWireRecorder()
	rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{WorkerSelector: map[string]string{"pool": "gvisor"}})
	ctx := context.Background()

	cfg := testSubstrateRunConfig()
	cfg.Resources = &api.ResourceSpec{Limits: api.ResourceList{CPU: "1500m", Memory: "2Gi"}}
	id, err := rt.Run(ctx, cfg)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	w.mu.Lock()
	for _, c := range w.calls {
		if c.method == controlService+"GetActor" {
			t.Errorf("Run() called GetActor despite ResumeActor already returning ACTOR_STATE_RUNNING")
		}
	}
	w.mu.Unlock()
	if err := rt.Suspend(ctx, RunRef{ID: id}); err != nil {
		t.Fatalf("Suspend() error = %v", err)
	}
	if _, err := rt.List(ctx, nil); err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if _, _, err := rt.RecordlessActors(ctx, cfg.ProjectID); err != nil {
		t.Fatalf("RecordlessActors() error = %v", err)
	}
	if err := rt.Delete(ctx, RunRef{ID: id}); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}

	w.mu.Lock()
	for _, c := range w.calls {
		if !strings.HasPrefix(c.method, controlService) {
			t.Errorf("RPC %q is not on the v1 service path %s*", c.method, controlService)
		}
	}
	w.mu.Unlock()

	atespace, actor, _ := splitSubstrateID(id)
	tests := []struct {
		rpc   string
		check func(t *testing.T, req proto.Message)
	}{
		{"CreateActorTemplate", func(t *testing.T, req proto.Message) {
			tmpl := req.(*ateapipb.CreateActorTemplateRequest).GetActorTemplate()
			lim := tmpl.GetResources().GetLimits()
			if lim.GetCpuMillicores() != 1500 || lim.GetMemoryBytes() != 2<<30 {
				t.Errorf("template resources.limits = %v, want cpu_millicores=1500 memory_bytes=2Gi", lim)
			}
			sc := tmpl.GetSnapshotConfig()
			if sc.GetPreferredFidelity() != ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY ||
				sc.GetGoldenSnapshotConfig().GetMode() != ateapipb.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_ENABLED {
				t.Errorf("template snapshot_config = %v, want MEMORY fidelity with golden snapshots enabled", sc)
			}
			if got := tmpl.GetWorkerSelector().GetMatchLabels()["pool"]; got != "gvisor" {
				t.Errorf("template worker_selector = %v, want the configured selector (the sandbox class comes from the WorkerPool)", tmpl.GetWorkerSelector())
			}
			probe := tmpl.GetContainers()[0].GetWakeupProbe()
			if probe.GetHttpGet().GetPath() != substrateHealthzPath || probe.GetHttpGet().GetPort() != 80 {
				t.Errorf("wakeup probe = %v, want GET %s :80", probe, substrateHealthzPath)
			}
		}},
		{"CreateActorEgressPolicy", func(t *testing.T, req proto.Message) {
			r := req.(*ateapipb.CreateActorEgressPolicyRequest)
			if r.GetEgressPolicy().GetMetadata().GetName() != "default" || len(r.GetEgressPolicy().GetRules()) == 0 {
				t.Errorf("egress policy = %v, want named default with v1 rules", r.GetEgressPolicy())
			}
			for _, rule := range r.GetEgressPolicy().GetRules() {
				if rule.GetHttp() == nil && rule.GetHttps() == nil && rule.GetTlsPassthrough() == nil {
					t.Errorf("rule %v sets no protocol", rule)
				}
			}
		}},
		{"MintActorJwt", func(t *testing.T, req proto.Message) {
			r := req.(*ateapipb.MintActorJwtRequest)
			if r.GetActor().GetAtespace() != atespace || r.GetActor().GetName() != actor ||
				len(r.GetAudiences()) != 1 || r.GetAudiences()[0] != substrateenv.BootstrapJWTAudienceDefault ||
				r.GetExpirationSeconds() != substrateBootstrapJWTExpirationSeconds {
				t.Errorf("MintActorJwt req = %v, want actor=%s/%s aud=[%q] exp=%d",
					r, atespace, actor, substrateenv.BootstrapJWTAudienceDefault, substrateBootstrapJWTExpirationSeconds)
			}
		}},
		{"SuspendActor", func(t *testing.T, req proto.Message) {
			r := req.(*ateapipb.SuspendActorRequest)
			if r.GetActor().GetAtespace() != atespace || r.GetActor().GetName() != actor ||
				r.GetOptions().GetMode() != ateapipb.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS {
				t.Errorf("SuspendActor = %v, want %s/%s with mode SYNCHRONOUS", r, atespace, actor)
			}
		}},
		{"ListActors", func(t *testing.T, req proto.Message) {
			r := req.(*ateapipb.ListActorsRequest)
			if r.GetAtespace() != atespace || r.GetOptions().GetPageSize() != 1000 {
				t.Errorf("last ListActors = %v, want atespace %s with ListOptions page_size 1000", r, atespace)
			}
		}},
		{"DeleteActorEgressPolicy", func(t *testing.T, req proto.Message) {
			if r := req.(*ateapipb.DeleteActorEgressPolicyRequest); r.GetName() != "default" {
				t.Errorf("DeleteActorEgressPolicy = %v, want name default", r)
			}
		}},
		{"DeleteActor", func(t *testing.T, req proto.Message) {
			if r := req.(*ateapipb.DeleteActorRequest); r.GetOptions().GetUid() != fakeActorUID {
				t.Errorf("DeleteActor = %v, want options.uid %s", r, fakeActorUID)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.rpc, func(t *testing.T) { tc.check(t, w.last(t, tc.rpc)) })
	}
}

func TestBuildActorTemplate_ResourceLimitValidation(t *testing.T) {
	image := "repo/image@sha256:" + strings.Repeat("a", 64)

	// Requests fall back when limits are unset.
	tmpl := mustBuildActorTemplate(t, "scion-x", "scion-req", image, config.V1SubstrateConfig{}, &api.ResourceSpec{
		Requests: api.ResourceList{CPU: "500m", Memory: "1Gi"},
	})
	lim := tmpl.GetResources().GetLimits()
	if lim.GetCpuMillicores() != 500 || lim.GetMemoryBytes() != 1<<30 {
		t.Errorf("limits from requests = %v, want 500m / 1Gi", lim)
	}

	// Nil resources use substrate defaults (2 CPU / 4Gi).
	tmpl = mustBuildActorTemplate(t, "scion-x", "scion-def", image, config.V1SubstrateConfig{}, nil)
	lim = tmpl.GetResources().GetLimits()
	if lim.GetCpuMillicores() != 2000 || lim.GetMemoryBytes() != 4<<30 {
		t.Errorf("default limits = %v, want 2000m / 4Gi", lim)
	}

	bad := []struct {
		name string
		spec *api.ResourceSpec
		want string
	}{
		{"invalid cpu", &api.ResourceSpec{Limits: api.ResourceList{CPU: "not-a-cpu", Memory: "1Gi"}}, "invalid CPU"},
		{"invalid memory", &api.ResourceSpec{Limits: api.ResourceList{CPU: "1", Memory: "bogus"}}, "invalid memory"},
		{"zero cpu", &api.ResourceSpec{Limits: api.ResourceList{CPU: "0", Memory: "1Gi"}}, "greater than zero"},
		{"negative memory", &api.ResourceSpec{Limits: api.ResourceList{CPU: "1", Memory: "-1Gi"}}, "greater than zero"},
		{"cpu over max", &api.ResourceSpec{Limits: api.ResourceList{CPU: "1000", Memory: "1Gi"}}, "999999 millicores"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			_, err := buildActorTemplate("scion-x", "scion-bad", image, config.V1SubstrateConfig{}, tc.spec, bootstrapTemplateAuth{Mode: config.SubstrateBootstrapAuthFirstWins})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("buildActorTemplate(%s) = %v, want error containing %q", tc.name, err, tc.want)
			}
		})
	}
}

// TestSubstrateSuspend_SynchronousKeepsActorAndPolicy: Suspend sends
// SuspendActor with synchronous durability, waits through SUSPENDING until
// SUSPENDED, never deletes the actor or its egress policy, and keeps
// in-memory state while Stop continues to delete.
func TestSubstrateSuspend_SynchronousKeepsActorAndPolicy(t *testing.T) {
	w := newWireRecorder()
	polls := 0
	w.replies["SuspendActor"] = func(proto.Message) (proto.Message, error) {
		return &ateapipb.SuspendActorResponse{Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDING}}}, nil
	}
	w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
		polls++
		state := ateapipb.ActorState_ACTOR_STATE_SUSPENDING
		if polls > 1 {
			state = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
		}
		return &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: state}}, nil
	}
	rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})

	if !rt.SuspendSupported() {
		t.Fatal("SuspendSupported() = false")
	}
	if s, ok := AsSuspender(rt); !ok || s == nil {
		t.Fatal("AsSuspender(SubstrateRuntime) = false")
	}
	if err := rt.Suspend(context.Background(), RunRef{ID: "scion-x/proj--agent"}); err != nil {
		t.Fatalf("Suspend() error = %v", err)
	}
	if got := w.last(t, "SuspendActor").(*ateapipb.SuspendActorRequest).GetOptions().GetMode(); got != ateapipb.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS {
		t.Errorf("SuspendOptions.mode = %v, want SYNCHRONOUS", got)
	}
	for _, m := range w.methods() {
		if m == "DeleteActor" || m == "DeleteActorEgressPolicy" {
			t.Errorf("Suspend() called %s; the actor and its egress policy must be kept", m)
		}
	}
	if polls != 2 {
		t.Errorf("GetActor polls = %d, want 2 (SUSPENDING, then SUSPENDED)", polls)
	}
}

// TestSubstrateSuspend_IdempotencyAndPreconditions pins live-GKE edge cases:
//   - an already-SUSPENDED actor completes in one SuspendActor RPC with no polling;
//   - a missing actor (NotFound) wraps ErrSuspendTargetGone;
//   - FailedPrecondition while an earlier suspend is SUSPENDING or already
//     SUSPENDED converges idempotently via GetActor;
//   - FailedPrecondition on a CRASHED actor surfaces an actionable error
//     naming ACTOR_STATE_CRASHED.
func TestSubstrateSuspend_IdempotencyAndPreconditions(t *testing.T) {
	t.Run("already suspended", func(t *testing.T) {
		w := newWireRecorder()
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		if err := rt.Suspend(context.Background(), RunRef{ID: "scion-x/proj--agent"}); err != nil {
			t.Fatalf("Suspend() error = %v", err)
		}
		if got := strings.Join(w.methods(), ","); got != "SuspendActor" {
			t.Errorf("RPCs = %s, want only SuspendActor", got)
		}
	})

	t.Run("not found returns ErrSuspendTargetGone", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["SuspendActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "gone")
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		if err := rt.Suspend(context.Background(), RunRef{ID: "scion-x/proj--agent"}); !errors.Is(err, ErrSuspendTargetGone) {
			t.Fatalf("Suspend() error = %v, want ErrSuspendTargetGone for a missing actor", err)
		}
	})

	t.Run("not found with RunID returns ErrSuspendTargetGone", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "gone")
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		if err := rt.Suspend(context.Background(), RunRef{ID: "scion-x/proj--agent", RunID: "run-1"}); !errors.Is(err, ErrSuspendTargetGone) {
			t.Fatalf("Suspend(RunID) error = %v, want ErrSuspendTargetGone for a missing actor", err)
		}
	})

	t.Run("failed precondition while suspending waits to completion", func(t *testing.T) {
		w := newWireRecorder()
		gets := 0
		w.replies["SuspendActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.FailedPrecondition, "actor is already suspending")
		}
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			gets++
			state := ateapipb.ActorState_ACTOR_STATE_SUSPENDING
			if gets >= 2 {
				state = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
			}
			return &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: state}}, nil
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		if err := rt.Suspend(context.Background(), RunRef{ID: "scion-x/proj--agent"}); err != nil {
			t.Fatalf("Suspend() error = %v, want nil once in-flight suspend finishes", err)
		}
		if gets < 2 {
			t.Errorf("GetActor calls = %d, want >= 2", gets)
		}
	})

	t.Run("failed precondition on crashed actor names state", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["SuspendActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.FailedPrecondition, "cannot suspend crashed actor")
		}
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_CRASHED}}, nil
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		err := rt.Suspend(context.Background(), RunRef{ID: "scion-x/proj--agent"})
		if err == nil || !strings.Contains(err.Error(), "ACTOR_STATE_CRASHED") {
			t.Fatalf("Suspend() = %v, want error naming ACTOR_STATE_CRASHED", err)
		}
	})
}

// TestSubstrateResume_StatesAndHealthz covers Resume across actor states:
//   - SUSPENDED -> ResumeActor(RESUMING) -> polls GetActor until RUNNING;
//   - SUSPENDING -> waits for SUSPENDED before calling ResumeActor;
//   - already RUNNING -> idempotent without calling ResumeActor;
//   - NotFound and CRASHED -> return ErrNotSuspended;
//   - awaiting-bootstrap on healthz -> returns errSubstrateMemoryNotRestored.
func TestSubstrateResume_StatesAndHealthz(t *testing.T) {
	t.Run("waits for running and rejects non-resumable", func(t *testing.T) {
		w := newWireRecorder()
		gets := 0
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			gets++
			state := ateapipb.ActorState_ACTOR_STATE_SUSPENDED
			switch {
			case gets == 2:
				state = ateapipb.ActorState_ACTOR_STATE_RESUMING
			case gets > 2:
				state = ateapipb.ActorState_ACTOR_STATE_RUNNING
			}
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Uid: fakeActorUID}, Status: &ateapipb.ActorStatus{State: state}}, nil
		}
		w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.ResumeActorResponse{Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RESUMING}}}, nil
		}
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		fa.healthzState = healthzRunning

		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); err != nil {
			t.Fatalf("Resume() error = %v", err)
		}
		if gets < 3 {
			t.Errorf("GetActor calls = %d, want Resume to poll until RUNNING", gets)
		}

		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_CRASHED}}, nil
		}
		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); !errors.Is(err, ErrNotSuspended) {
			t.Fatalf("Resume() of a CRASHED actor = %v, want ErrNotSuspended", err)
		}

		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "missing")
		}
		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); !errors.Is(err, ErrNotSuspended) {
			t.Fatalf("Resume() of a missing actor = %v, want ErrNotSuspended", err)
		}
	})

	t.Run("already running is idempotent", func(t *testing.T) {
		w := newWireRecorder()
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		fa.healthzState = healthzRunning
		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); err != nil {
			t.Fatalf("Resume() error = %v", err)
		}
		if got := strings.Join(w.methods(), ","); got != "GetActor" {
			t.Errorf("RPCs = %s, want only GetActor when already RUNNING", got)
		}
	})

	t.Run("suspending waits for suspended before ResumeActor", func(t *testing.T) {
		w := newWireRecorder()
		gets := 0
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			gets++
			state := ateapipb.ActorState_ACTOR_STATE_SUSPENDING
			if gets >= 2 {
				state = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
			}
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Uid: fakeActorUID}, Status: &ateapipb.ActorStatus{State: state}}, nil
		}
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		fa.healthzState = healthzRunning
		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); err != nil {
			t.Fatalf("Resume() error = %v", err)
		}
		if got := strings.Join(w.methods(), ","); got != "GetActor,GetActor,ResumeActor" {
			t.Errorf("RPCs = %s, want GetActor,GetActor,ResumeActor", got)
		}
	})

	t.Run("memory not restored reports actionable error", func(t *testing.T) {
		w := newWireRecorder()
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		fa.healthzState = healthzAwaitingBootstrap
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}}, nil
		}
		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); !errors.Is(err, errSubstrateMemoryNotRestored) {
			t.Fatalf("Resume() = %v, want errSubstrateMemoryNotRestored", err)
		}
	})
}

// TestSubstrateRunResume_FullLifecycleAndCredentialRefresh exercises the real
// in-place suspend/resume cycle across two runs:
//  1. Run(run-1) bootstraps the actor and records controlToken + run-1;
//  2. Suspend checkpoints the actor (keeping controlToken and record);
//  3. List reports Phase="suspended" and RunID="run-1";
//  4. Run(Resume=true, run-2) with a fresh scion-token ensures the egress
//     policy (AlreadyExists tolerated), calls ResumeActor (no CreateActor or
//     re-bootstrap), refreshes ~/.scion/scion-token (mode 0600 via umask 077)
//     using the preserved controlToken, and updates List's RunID to "run-2".
func TestSubstrateRunResume_FullLifecycleAndCredentialRefresh(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".scion"), 0o700); err != nil {
		t.Fatal(err)
	}

	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	var createdActorName string
	w.replies["CreateActor"] = func(req proto.Message) (proto.Message, error) {
		a := proto.Clone(req.(*ateapipb.CreateActorRequest).GetActor()).(*ateapipb.Actor)
		a.Metadata.Uid = fakeActorUID
		createdActorName = a.Metadata.GetName()
		return a, nil
	}
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	w.replies["ListActors"] = func(proto.Message) (proto.Message, error) {
		return &ateapipb.ListActorsResponse{Actors: []*ateapipb.Actor{{
			Metadata: &ateapipb.ResourceMetadata{
				Atespace: substrateAtespaceName("550e8400-e29b-41d4-a716-446655440000"),
				Name:     createdActorName,
				Uid:      fakeActorUID,
			},
			Status: &ateapipb.ActorStatus{State: actorState},
		}}}, nil
	}
	w.replies["SuspendActor"] = func(proto.Message) (proto.Message, error) {
		actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
		return &ateapipb.SuspendActorResponse{Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: actorState}}}, nil
	}
	w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
		actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
		return &ateapipb.ResumeActorResponse{Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: actorState}}, Resumed: true}, nil
	}

	rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
	ctx := context.Background()

	// Step 1: initial Run(run-1).
	cfg1 := testSubstrateRunConfig()
	cfg1.HomeDir = home
	cfg1.Labels = map[string]string{"scion.name": "test-agent", "scion.agent_id": "agent-1", api.LabelRunID: "run-1"}
	id, err := rt.Run(ctx, cfg1)
	if err != nil {
		t.Fatalf("Run(run-1) error = %v", err)
	}
	if fa.lastBootstrap == nil || fa.lastBootstrap.ControlToken == "" {
		t.Fatal("Run(run-1) did not bootstrap with a control token")
	}
	bootToken := fa.lastBootstrap.ControlToken

	// Step 2: Suspend.
	if err := rt.Suspend(ctx, RunRef{ID: id, RunID: "run-1"}); err != nil {
		t.Fatalf("Suspend() error = %v", err)
	}
	listed, err := rt.List(ctx, nil)
	if err != nil || len(listed) != 1 {
		t.Fatalf("List() after Suspend = %v, %v", listed, err)
	}
	if listed[0].Phase != "suspended" || listed[0].RunID != "run-1" {
		t.Fatalf("List() after Suspend = Phase %q RunID %q, want suspended / run-1", listed[0].Phase, listed[0].RunID)
	}

	// Step 3: Run(Resume=true, run-2) with restored memory and a freshly minted Hub token.
	const freshToken = "fresh-hub-token-after-resume"
	if err := os.WriteFile(filepath.Join(home, ".scion", "scion-token"), []byte(freshToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fa.mu.Lock()
	fa.healthzState = healthzRunning
	fa.lastBootstrap = nil
	fa.execResp = execResponse{StdinSupported: true}
	var execCalls []execRequest
	var execAuths []string
	fa.onExec = func(req execRequest, authHeader string) {
		execCalls = append(execCalls, req)
		execAuths = append(execAuths, authHeader)
	}
	fa.mu.Unlock()
	w.replies["CreateActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
		return nil, status.Error(codes.AlreadyExists, "kept across suspend")
	}
	w.reset()

	cfg2 := testSubstrateRunConfig()
	cfg2.Resume = true
	cfg2.HomeDir = home
	cfg2.Labels = map[string]string{"scion.name": "test-agent", "scion.agent_id": "agent-1", api.LabelRunID: "run-2"}
	resumedID, err := rt.Run(ctx, cfg2)
	if err != nil {
		t.Fatalf("Run(resume, run-2) error = %v", err)
	}
	if resumedID != id {
		t.Errorf("Run(resume) id = %q, want %q", resumedID, id)
	}
	if got := strings.Join(w.methods(), ","); got != "GetActor,CreateActorEgressPolicy,GetActorEgressPolicy,ResumeActor" {
		t.Errorf("Run(resume) RPCs = %s, want GetActor,CreateActorEgressPolicy,GetActorEgressPolicy,ResumeActor", got)
	}
	if fa.lastBootstrap != nil {
		t.Error("Run(resume) re-bootstrapped an actor whose memory was restored")
	}

	// Verify credential refresh used the preserved bootstrap controlToken, umask 077, and USR2.
	if len(execCalls) != 3 {
		t.Fatalf("exec calls = %d, want 3 (probe, token write, USR2): %+v", len(execCalls), execCalls)
	}
	for i, auth := range execAuths {
		if auth != "Bearer "+bootToken {
			t.Errorf("exec[%d] Authorization = %q, want Bearer %s", i, auth, bootToken)
		}
	}
	writeScript := strings.Join(execCalls[1].Argv, " ")
	if string(execCalls[1].Stdin) != freshToken || !strings.Contains(writeScript, "umask 077") || !strings.Contains(writeScript, "scion-token") {
		t.Errorf("token write exec = %+v, want stdin %q with umask 077 writing scion-token", execCalls[1], freshToken)
	}
	if strings.Join(execCalls[2].Argv, " ") != "kill -USR2 1" {
		t.Errorf("reload signal exec = %+v, want [kill -USR2 1]", execCalls[2].Argv)
	}

	// Verify List() now reports Phase="running" and the new RunID="run-2".
	listed, err = rt.List(ctx, nil)
	if err != nil || len(listed) != 1 {
		t.Fatalf("List() after Resume = %v, %v", listed, err)
	}
	if listed[0].Phase != "running" || listed[0].RunID != "run-2" {
		t.Fatalf("List() after Resume = Phase %q RunID %q, want running / run-2", listed[0].Phase, listed[0].RunID)
	}
}

// TestSubstrateRunResume_MemoryNotRestoredReBootstraps: when the resumed
// actor's control server is awaiting bootstrap again (only volumes were
// restored within the same broker lifetime), Run re-bootstraps it in place
// with a fresh control token, updates in-memory state, and never calls
// CreateActor.
func TestSubstrateRunResume_MemoryNotRestoredReBootstraps(t *testing.T) {
	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
	ctx := context.Background()

	initCfg := testSubstrateRunConfig()
	initCfg.Labels = map[string]string{"scion.name": "test-agent", api.LabelRunID: "run-initial"}
	if _, err := rt.Run(ctx, initCfg); err != nil {
		t.Fatalf("Run(initial) error = %v", err)
	}
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	fa.mu.Lock()
	fa.healthzState = healthzAwaitingBootstrap
	fa.lastBootstrap = nil
	fa.mu.Unlock()
	w.reset()

	cfg := testSubstrateRunConfig()
	cfg.Resume = true
	cfg.Labels = map[string]string{"scion.name": "test-agent", api.LabelRunID: "run-reboot"}
	id, err := rt.Run(ctx, cfg)
	if err != nil {
		t.Fatalf("Run(resume) error = %v", err)
	}
	if fa.lastBootstrap == nil || fa.lastBootstrap.ControlToken == "" {
		t.Fatal("Run(resume) did not re-bootstrap an actor whose memory was not restored")
	}
	for _, m := range w.methods() {
		if m == "CreateActor" {
			t.Error("Run(resume) created a new actor")
		}
	}
	var gotAuth string
	fa.onExec = func(_ execRequest, authHeader string) { gotAuth = authHeader }
	if _, err := rt.Exec(context.Background(), id, []string{"true"}); err != nil {
		t.Fatalf("Exec() after re-bootstrap error = %v", err)
	}
	if gotAuth != "Bearer "+fa.lastBootstrap.ControlToken {
		t.Errorf("Exec() Authorization = %q, want re-bootstrapped Bearer %s", gotAuth, fa.lastBootstrap.ControlToken)
	}
}

// TestSubstrateRunResume_NoActorStartsFreshAndCrashedFails covers the two
// remaining Run(Resume=true) branches: NotFound starts fresh, while CRASHED
// fails with an actionable error instead of colliding on CreateActor.
func TestSubstrateRunResume_NoActorStartsFreshAndCrashedFails(t *testing.T) {
	t.Run("missing actor starts fresh", func(t *testing.T) {
		w := newWireRecorder()
		first := true
		w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
			if first {
				first = false
				return nil, status.Error(codes.NotFound, "no actor")
			}
			ref := req.(*ateapipb.GetActorRequest).GetActor()
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}, nil
		}
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		cfg := testSubstrateRunConfig()
		cfg.Resume = true
		if _, err := rt.Run(context.Background(), cfg); err != nil {
			t.Fatalf("Run(resume, no actor) error = %v", err)
		}
		if !strings.Contains(strings.Join(w.methods(), ","), "CreateActor,") || fa.lastBootstrap == nil {
			t.Errorf("Run(resume, no actor) RPCs = %v, want a fresh create and bootstrap", w.methods())
		}
	})

	t.Run("crashed actor returns actionable error", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
			ref := req.(*ateapipb.GetActorRequest).GetActor()
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_CRASHED},
			}, nil
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		cfg := testSubstrateRunConfig()
		cfg.Resume = true
		_, err := rt.Run(context.Background(), cfg)
		if err == nil || !strings.Contains(err.Error(), "ACTOR_STATE_CRASHED") || !strings.Contains(err.Error(), "cannot be resumed") {
			t.Fatalf("Run(resume, crashed) = %v, want actionable error naming ACTOR_STATE_CRASHED", err)
		}
	})
}

// TestSubstrateRouterPoolDroppedOnSuspendAndResume verifies that pooled
// non-80 CONNECT transports on RouterClient are dropped on both Suspend and
// Resume so connections to a previous worker never linger across MicroVM
// suspend/resume cycles.
func TestSubstrateRouterPoolDroppedOnSuspendAndResume(t *testing.T) {
	var connectDials int
	var mu sync.Mutex
	actorBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == substrateHealthzPath {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"state":"running"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(actorBackend.Close)

	// Use a RouterClient whose non-80 CONNECT attempt fails with a connection
	// refusal (populating c.pools[key] on connectTransport), and verify that
	// Suspend and Resume drop and recreate the transport entry.
	connectProbe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		connectDials++
		mu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(connectProbe.Close)

	router := substrate.NewRouterClientWithOptions(substrate.RouterOptions{
		Endpoint:        actorBackend.URL,
		ConnectEndpoint: strings.TrimPrefix(connectProbe.URL, "http://"),
	})
	w := newWireRecorder()
	w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
		}, nil
	}
	resetSubstrateAgentStateForTest(t)
	rt := NewSubstrateRuntimeForTest(w.client(t), router, nil, config.V1SubstrateConfig{})

	ctx := context.Background()
	_, _ = router.Do(ctx, "scion-x", "proj--agent", 8080, http.MethodGet, "/probe", nil, nil)
	if err := rt.Suspend(ctx, RunRef{ID: "scion-x/proj--agent"}); err != nil {
		t.Fatalf("Suspend() error = %v", err)
	}
	_, _ = router.Do(ctx, "scion-x", "proj--agent", 8080, http.MethodGet, "/probe", nil, nil)
	if err := rt.Resume(ctx, RunRef{ID: "scion-x/proj--agent"}); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	_, _ = router.Do(ctx, "scion-x", "proj--agent", 8080, http.MethodGet, "/probe", nil, nil)

	mu.Lock()
	gotDials := connectDials
	mu.Unlock()
	if gotDials < 3 {
		t.Fatalf("CONNECT dials = %d, want >= 3 (fresh transport dial after Suspend and Resume)", gotDials)
	}
}

// TestSubstrateRunResume_BrokerRestartFailsClosedWithoutPollutingRecords (F1, F8a)
// proves that a memory-restored actor (healthz == running) whose control token
// was lost on a broker restart fails closed BEFORE populating
// substrateAgentRecords, even when no hub token file is present, and that a
// credential-refresh failure neither commits substrateAgentRecords nor leaks
// the hub JWT in error text.
func TestSubstrateRunResume_BrokerRestartFailsClosedWithoutPollutingRecords(t *testing.T) {
	t.Run("missing control token after broker restart fails closed without polluting records", func(t *testing.T) {
		w := newWireRecorder()
		atespace := substrateAtespaceName("550e8400-e29b-41d4-a716-446655440000")
		w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
			ref := req.(*ateapipb.GetActorRequest).GetActor()
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
			}, nil
		}
		w.replies["ListActors"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.ListActorsResponse{Actors: []*ateapipb.Actor{{
				Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: "test-agent", Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}}}, nil
		}
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		fa.healthzState = healthzRunning // memory snapshot restored, but broker restarted (no controlToken in memory)

		cfg := testSubstrateRunConfig()
		cfg.Resume = true
		cfg.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "11111111-1111-4111-8111-111111111111", api.LabelRunID: "run-post-restart"}

		for attempt := 1; attempt <= 2; attempt++ {
			if _, err := rt.Run(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "no control token cached") {
				t.Fatalf("attempt %d: Run(resume after restart) = %v, want actionable missing-control-token error", attempt, err)
			}
			_, recordless, err := rt.RecordlessActors(context.Background(), cfg.ProjectID)
			if err != nil {
				t.Fatalf("RecordlessActors: %v", err)
			}
			if len(recordless) != 1 || recordless[0].UID != fakeActorUID {
				t.Fatalf("attempt %d: RecordlessActors = %+v, want [%s] (substrateAgentRecords must stay unpopulated)", attempt, recordless, fakeActorUID)
			}
		}
	})

	t.Run("failed credential refresh leaves previous record intact and redacts hub token", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(home, ".scion"), 0o700); err != nil {
			t.Fatal(err)
		}
		w := newWireRecorder()
		actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
		w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
			ref := req.(*ateapipb.GetActorRequest).GetActor()
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: actorState},
			}, nil
		}
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg1 := testSubstrateRunConfig()
		cfg1.HomeDir = home
		cfg1.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-1"}
		if _, err := rt.Run(ctx, cfg1); err != nil {
			t.Fatalf("Run(run-1): %v", err)
		}
		actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED

		const leakedHubJWT = "eyJhbGciOiJFZERTQSJ9.super-secret-hub-jwt-f8a"
		if err := os.WriteFile(filepath.Join(home, ".scion", "scion-token"), []byte(leakedHubJWT+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fa.mu.Lock()
		fa.healthzState = healthzRunning
		fa.onExec = func(_ execRequest, _ string) {
			fa.mu.Lock()
			fa.execStatus = http.StatusInternalServerError
			fa.execResp = execResponse{Stderr: "boom leaking " + leakedHubJWT}
			fa.mu.Unlock()
		}
		fa.mu.Unlock()
		w.replies["CreateActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.AlreadyExists, "kept")
		}

		cfg2 := testSubstrateRunConfig()
		cfg2.Resume = true
		cfg2.HomeDir = home
		cfg2.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-2"}
		_, err := rt.Run(ctx, cfg2)
		if err == nil {
			t.Fatal("Run(resume with broken exec) = nil, want error")
		}
		if strings.Contains(err.Error(), leakedHubJWT) {
			t.Fatalf("error leaked hub token %q: %v", leakedHubJWT, err)
		}
		// Verify hubToken is also directly present in substrateSecretCandidates (F8a).
		if got := redactEnvValues("echo "+leakedHubJWT, substrateSecretCandidates(cfg2)); strings.Contains(got, leakedHubJWT) {
			t.Fatalf("substrateSecretCandidates did not redact hub token: %q", got)
		}
		// substrateAgentRecords[fakeActorUID] must still carry run-1, NOT run-2 (F1).
		substrateAgentStateMu.Lock()
		recRun := ""
		if rec := substrateAgentRecords[fakeActorUID]; rec != nil {
			recRun = rec.Labels[api.LabelRunID]
		}
		substrateAgentStateMu.Unlock()
		if recRun != "run-1" {
			t.Fatalf("recorded RunID after failed refresh = %q, want %q", recRun, "run-1")
		}
	})
}

// TestSubstrateRunResume_MismatchedAgentIDFailsClosed (F2) verifies defense in
// depth inside runResume: if substrateAgentRecords[actorUID] belongs to one
// api.LabelAgentID, a resume carrying a different (or empty) api.LabelAgentID
// fails closed before touching egress policies or calling ResumeActor.
func TestSubstrateRunResume_MismatchedAgentIDFailsClosed(t *testing.T) {
	const (
		uuidA = "11111111-1111-4111-8111-111111111111"
		uuidB = "22222222-2222-4222-8222-222222222222"
	)
	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
	ctx := context.Background()

	cfg1 := testSubstrateRunConfig()
	cfg1.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: uuidA, api.LabelRunID: "run-1"}
	if _, err := rt.Run(ctx, cfg1); err != nil {
		t.Fatalf("Run(uuidA): %v", err)
	}
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	w.reset()

	for _, badID := range []string{uuidB, ""} {
		cfg2 := testSubstrateRunConfig()
		cfg2.Resume = true
		cfg2.Labels = map[string]string{"scion.name": "test-agent", api.LabelRunID: "run-2"}
		if badID != "" {
			cfg2.Labels[api.LabelAgentID] = badID
		}
		if _, err := rt.Run(ctx, cfg2); err == nil || !strings.Contains(err.Error(), "agent_id") {
			t.Fatalf("Run(resume, agent_id=%q) = %v, want agent_id mismatch error", badID, err)
		}
		if got := strings.Join(w.methods(), ","); got != "GetActor" {
			t.Fatalf("RPCs on mismatched agent_id = %s, want only GetActor (no ResumeActor)", got)
		}
		w.reset()
	}
}

// TestSubstrateSuspend_WaitSuspendedNotFoundAndRunIDMismatch (F3, F7a) verifies
// that waitSuspended returns ErrSuspendTargetGone on NotFound (consistent with
// Suspend), and Suspend enforces ref.RunID against substrateAgentRecords[uid].
func TestSubstrateSuspend_WaitSuspendedNotFoundAndRunIDMismatch(t *testing.T) {
	t.Run("NotFound during waitSuspended returns ErrSuspendTargetGone", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["SuspendActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.SuspendActorResponse{Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDING}}}, nil
		}
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "deleted concurrently")
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		if err := rt.Suspend(context.Background(), RunRef{ID: "scion-x/proj--agent"}); !errors.Is(err, ErrSuspendTargetGone) {
			t.Fatalf("Suspend() when actor disappears mid-suspend = %v, want ErrSuspendTargetGone", err)
		}
	})

	t.Run("ref.RunID mismatch returns ErrRunMismatch without SuspendActor", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
			ref := req.(*ateapipb.GetActorRequest).GetActor()
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}, nil
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg := testSubstrateRunConfig()
		cfg.Labels = map[string]string{"scion.name": "test-agent", api.LabelRunID: "run-current"}
		id, err := rt.Run(ctx, cfg)
		if err != nil {
			t.Fatalf("Run(run-current): %v", err)
		}
		w.reset()

		err = rt.Suspend(ctx, RunRef{ID: id, RunID: "run-stale"})
		if !errors.Is(err, ErrRunMismatch) {
			t.Fatalf("Suspend(run-stale) = %v, want ErrRunMismatch", err)
		}
		for _, m := range w.methods() {
			if m == "SuspendActor" {
				t.Fatal("Suspend(run-stale) called SuspendActor despite run mismatch")
			}
		}
	})
}

// TestSubstrateRunResume_TransportAndHubTokensWrittenInOrder (F5, F8c) proves
// that on a memory-restored resume with SCION_TRANSPORT_TOKEN, transport-token
// (mode 0600 via umask 077) is written BEFORE scion-token, and a non-zero exit
// from kill -USR2 1 (EPERM across UID 1000 -> UID 0) succeeds cleanly.
func TestSubstrateRunResume_TransportAndHubTokensWrittenInOrder(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".scion"), 0o700); err != nil {
		t.Fatal(err)
	}
	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
	ctx := context.Background()

	cfg1 := testSubstrateRunConfig()
	cfg1.HomeDir = home
	cfg1.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-1"}
	if _, err := rt.Run(ctx, cfg1); err != nil {
		t.Fatalf("Run(run-1): %v", err)
	}
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED

	const (
		freshTransportTok = "oidc-transport-jwt-v2"
		freshHubTok       = "hub-agent-jwt-v2"
	)
	if err := os.WriteFile(filepath.Join(home, ".scion", "scion-token"), []byte(freshHubTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var execCalls []execRequest
	fa.mu.Lock()
	fa.healthzState = healthzRunning
	fa.onExec = func(req execRequest, _ string) {
		execCalls = append(execCalls, req)
		fa.mu.Lock()
		if len(req.Argv) == 3 && req.Argv[0] == "kill" {
			fa.execResp = execResponse{ExitCode: 1, Stderr: "kill: (1) - Operation not permitted"}
		} else {
			fa.execResp = execResponse{ExitCode: 0, StdinSupported: true}
		}
		fa.mu.Unlock()
	}
	fa.mu.Unlock()
	w.replies["CreateActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
		return nil, status.Error(codes.AlreadyExists, "kept")
	}

	cfg2 := testSubstrateRunConfig()
	cfg2.Resume = true
	cfg2.HomeDir = home
	cfg2.Env = append(cfg2.Env, transportauth.EnvTransportToken+"="+freshTransportTok)
	cfg2.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-2"}
	if _, err := rt.Run(ctx, cfg2); err != nil {
		t.Fatalf("Run(resume with transport+hub tokens): %v", err)
	}

	// Expected exec sequence:
	// [0] stdin probe, [1] transport-token write, [2] stdin probe, [3] scion-token write, [4] kill -USR2 1.
	if len(execCalls) != 5 {
		t.Fatalf("exec calls = %d, want 5: %+v", len(execCalls), execCalls)
	}
	transportScript := strings.Join(execCalls[1].Argv, " ")
	if string(execCalls[1].Stdin) != freshTransportTok || !strings.Contains(transportScript, "umask 077") || !strings.Contains(transportScript, "transport-token.tmp") {
		t.Fatalf("exec[1] = %+v, want transport-token write with umask 077 and stdin %q", execCalls[1], freshTransportTok)
	}
	hubScript := strings.Join(execCalls[3].Argv, " ")
	if string(execCalls[3].Stdin) != freshHubTok || !strings.Contains(hubScript, "umask 077") || !strings.Contains(hubScript, "scion-token.tmp") {
		t.Fatalf("exec[3] = %+v, want scion-token write with umask 077 and stdin %q", execCalls[3], freshHubTok)
	}
	if strings.Join(execCalls[4].Argv, " ") != "kill -USR2 1" {
		t.Fatalf("exec[4] = %+v, want [kill -USR2 1]", execCalls[4].Argv)
	}
}

// TestSubstrateResume_InitFailedRejected (F6) proves that both Resume and
// Run(Resume=true) reject healthz == "init-failed" (or any unknown state) with
// an actionable error instead of treating the actor as healthy.
func TestSubstrateResume_InitFailedRejected(t *testing.T) {
	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
	ctx := context.Background()

	initCfg := testSubstrateRunConfig()
	id, err := rt.Run(ctx, initCfg)
	if err != nil {
		t.Fatalf("Run(initial): %v", err)
	}
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	fa.mu.Lock()
	fa.healthzState = "init-failed"
	fa.mu.Unlock()

	if err := rt.Resume(ctx, RunRef{ID: id}); err == nil || !strings.Contains(err.Error(), "init-failed") {
		t.Fatalf("Resume(init-failed) = %v, want error naming init-failed", err)
	}

	cfg := testSubstrateRunConfig()
	cfg.Resume = true
	if _, err := rt.Run(ctx, cfg); err == nil || !strings.Contains(err.Error(), "init-failed") {
		t.Fatalf("Run(resume, init-failed) = %v, want error naming init-failed", err)
	}
}

// TestSubstrateResume_ResumingWaitRunningAndRunningPool (F7b, F7c) verifies:
//   - Resume on ACTOR_STATE_RESUMING waits directly via waitRunning without calling ResumeActor;
//   - Resume on already-RUNNING neither calls ResumeActor nor drops the active router CONNECT pool;
//   - waitRunning fast-fails on DELETING/SUSPENDED and respects context cancellation.
func TestSubstrateResume_ResumingWaitRunningAndRunningPool(t *testing.T) {
	t.Run("ACTOR_STATE_RESUMING waits without calling ResumeActor", func(t *testing.T) {
		w := newWireRecorder()
		gets := 0
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			gets++
			state := ateapipb.ActorState_ACTOR_STATE_RESUMING
			if gets >= 3 {
				state = ateapipb.ActorState_ACTOR_STATE_RUNNING
			}
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Uid: fakeActorUID}, Status: &ateapipb.ActorStatus{State: state}}, nil
		}
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		fa.healthzState = healthzRunning

		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); err != nil {
			t.Fatalf("Resume(RESUMING) error = %v", err)
		}
		for _, m := range w.methods() {
			if m == "ResumeActor" {
				t.Fatal("Resume(RESUMING) called ResumeActor instead of waiting directly")
			}
		}
		if gets != 3 {
			t.Fatalf("GetActor calls = %d, want 3", gets)
		}
	})

	t.Run("already RUNNING preserves router CONNECT pool", func(t *testing.T) {
		var mu sync.Mutex
		var connectDials int
		actorBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == substrateHealthzPath {
				_, _ = w.Write([]byte(`{"state":"running"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(actorBackend.Close)

		connectProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			connectDials++
			mu.Unlock()
			hj, ok := w.(http.Hijacker)
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			conn, brw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = brw.WriteString("HTTP/1.1 200 OK\r\n\r\n")
			_ = brw.Flush()
			for {
				req, err := http.ReadRequest(brw.Reader)
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				_, _ = brw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
				_ = brw.Flush()
			}
		}))
		t.Cleanup(connectProxy.Close)

		router := substrate.NewRouterClientWithOptions(substrate.RouterOptions{
			Endpoint:        actorBackend.URL,
			ConnectEndpoint: strings.TrimPrefix(connectProxy.URL, "http://"),
		})
		w := newWireRecorder()
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}, nil
		}
		resetSubstrateAgentStateForTest(t)
		rt := NewSubstrateRuntimeForTest(w.client(t), router, nil, config.V1SubstrateConfig{})

		doProbe := func() {
			resp, err := router.Do(context.Background(), "scion-x", "proj--agent", 8080, http.MethodGet, "/probe", nil, nil)
			if err != nil {
				t.Fatalf("router.Do(8080): %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		doProbe()
		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); err != nil {
			t.Fatalf("Resume(RUNNING) error = %v", err)
		}
		doProbe()

		mu.Lock()
		gotDials := connectDials
		mu.Unlock()
		if gotDials != 1 {
			t.Fatalf("CONNECT dials = %d, want 1 (already-RUNNING actor must keep pooled tunnel)", gotDials)
		}
		for _, m := range w.methods() {
			if m == "ResumeActor" {
				t.Fatal("Resume(RUNNING) called ResumeActor")
			}
		}
	})

	for _, badState := range []ateapipb.ActorState{
		ateapipb.ActorState_ACTOR_STATE_DELETING,
		ateapipb.ActorState_ACTOR_STATE_SUSPENDED,
		ateapipb.ActorState_ACTOR_STATE_SUSPENDING,
	} {
		t.Run("waitRunning fast-fails on "+badState.String(), func(t *testing.T) {
			w := newWireRecorder()
			gets := 0
			w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
				gets++
				return &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: badState}}, nil
			}
			// Zero now/sleepCtx fields prove nil-safe nowNow() and sleepWithCtx().
			rt := &SubstrateRuntime{client: w.client(t)}
			err := rt.waitRunning(context.Background(), "scion-x", "proj--agent")
			if err == nil || !strings.Contains(err.Error(), badState.String()) {
				t.Fatalf("waitRunning(%s) = %v, want fast-fail naming %s", badState, err, badState)
			}
			if gets != 1 {
				t.Fatalf("GetActor polls = %d, want 1 (fast-fail)", gets)
			}
		})
	}

	t.Run("waitRunning aborts on context cancellation", func(t *testing.T) {
		w := newWireRecorder()
		ctx, cancel := context.WithCancel(context.Background())
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RESUMING}}, nil
		}
		rt := &SubstrateRuntime{
			client: w.client(t),
			sleepCtx: func(ctx context.Context, _ time.Duration) error {
				cancel()
				return ctx.Err()
			},
		}
		err := rt.waitRunning(ctx, "scion-x", "proj--agent")
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("waitRunning(cancelled) = %v, want context.Canceled", err)
		}
	})
}

// TestSubstrateRunResume_RebootstrapHijackDeletesActor (F8b) verifies that a
// 409 Conflict from POST /scion/v1/bootstrap during rebootstrapResumedActor is
// treated as a bootstrap hijack compromise indicator, deleting the actor and
// its egress policy just like Run does.
func TestSubstrateRunResume_RebootstrapHijackDeletesActor(t *testing.T) {
	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
	ctx := context.Background()

	if _, err := rt.Run(ctx, testSubstrateRunConfig()); err != nil {
		t.Fatalf("Run(initial): %v", err)
	}
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	fa.mu.Lock()
	fa.healthzState = healthzAwaitingBootstrap
	fa.bootstrapStatus = http.StatusConflict
	fa.mu.Unlock()
	w.reset()

	cfg := testSubstrateRunConfig()
	cfg.Resume = true
	_, err := rt.Run(ctx, cfg)
	if err == nil || !strings.Contains(err.Error(), "deleted as a precaution") {
		t.Fatalf("Run(resume, hijacked) = %v, want hijack precaution error", err)
	}
	methods := strings.Join(w.methods(), ",")
	if !strings.Contains(methods, "DeleteActorEgressPolicy") || !strings.Contains(methods, "DeleteActor") {
		t.Fatalf("RPCs on re-bootstrap hijack = %s, want DeleteActorEgressPolicy and DeleteActor", methods)
	}
	if strings.Contains(methods, "SuspendActor") {
		t.Fatalf("RPCs on re-bootstrap hijack = %s, must NOT call SuspendActor after deleting hijacked actor", methods)
	}
}

// TestSubstrateRunResume_PostRestartAndFailedResumeSafety verifies pre-flight
// ownership/control-token checks and post-wakeup failure cleanup on
// Run(Resume=true):
//   - post-restart Run(Resume=true) when healthz == running fails closed BEFORE
//     CreateActorEgressPolicy or ResumeActor (zero compute woken);
//   - post-restart Run(Resume=true) when a record-less actor from Agent A exists
//     and Agent B reuses the same slug with healthz == awaiting-bootstrap fails
//     closed BEFORE CreateActorEgressPolicy or ResumeActor (zero cross-UUID
//     workspace adoption);
//   - same-broker-lifetime Run(Resume=true) that fails after waking a SUSPENDED
//     actor (credential refresh failure or unhealthy healthz) issues a
//     best-effort SuspendActor so no running microVM is stranded on a worker.
func TestSubstrateRunResume_PostRestartAndFailedResumeSafety(t *testing.T) {
	t.Run("post-restart healthz running issues zero EgressPolicy or ResumeActor RPCs", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
			ref := req.(*ateapipb.GetActorRequest).GetActor()
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
			}, nil
		}
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		fa.healthzState = healthzRunning

		cfg := testSubstrateRunConfig()
		cfg.Resume = true
		cfg.Labels = map[string]string{
			"scion.name":     "test-agent",
			api.LabelAgentID: "11111111-1111-4111-8111-111111111111",
			api.LabelRunID:   "run-after-restart",
		}
		_, err := rt.Run(context.Background(), cfg)
		if err == nil {
			t.Fatal("Run(resume after restart) = nil, want fail-closed error")
		}
		if got := strings.Join(w.methods(), ","); got != "GetActor" {
			t.Fatalf("RPCs after broker restart = %s, want ONLY GetActor (zero CreateActorEgressPolicy / ResumeActor)", got)
		}
	})

	t.Run("post-restart awaiting-bootstrap across reused slug issues zero ResumeActor and never adopts workspace", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
			ref := req.(*ateapipb.GetActorRequest).GetActor()
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
			}, nil
		}
		rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
		fa.healthzState = healthzAwaitingBootstrap

		cfgB := testSubstrateRunConfig()
		cfgB.Resume = true
		cfgB.Labels = map[string]string{
			"scion.name":     "test-agent",
			api.LabelAgentID: "22222222-2222-4222-8222-222222222222",
			api.LabelRunID:   "run-agent-b",
		}
		_, err := rt.Run(context.Background(), cfgB)
		if err == nil {
			t.Fatal("Run(resume of record-less actor by Agent B) = nil, want fail-closed error")
		}
		if got := strings.Join(w.methods(), ","); got != "GetActor" {
			t.Fatalf("RPCs on post-restart awaiting-bootstrap = %s, want ONLY GetActor", got)
		}
		if fa.lastBootstrap != nil {
			t.Fatal("record-less actor was bootstrapped and adopted by Agent B")
		}
	})

	t.Run("failed resume after waking suspended actor triggers best-effort SuspendActor", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			healthz     string
			failRefresh bool
		}{
			{"credential refresh failure", healthzRunning, true},
			{"unhealthy init-failed healthz", "init-failed", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := t.TempDir()
				if err := os.MkdirAll(filepath.Join(home, ".scion"), 0o700); err != nil {
					t.Fatal(err)
				}
				w := newWireRecorder()
				actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
				w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
					ref := req.(*ateapipb.GetActorRequest).GetActor()
					return &ateapipb.Actor{
						Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
						Status:   &ateapipb.ActorStatus{State: actorState},
					}, nil
				}
				w.replies["SuspendActor"] = func(proto.Message) (proto.Message, error) {
					actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
					return &ateapipb.SuspendActorResponse{Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: actorState}}}, nil
				}
				w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
					actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
					return &ateapipb.ResumeActorResponse{Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: actorState}}, Resumed: true}, nil
				}
				rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
				ctx := context.Background()

				cfg1 := testSubstrateRunConfig()
				cfg1.HomeDir = home
				cfg1.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-1"}
				id, err := rt.Run(ctx, cfg1)
				if err != nil {
					t.Fatalf("Run(run-1): %v", err)
				}
				if err := rt.Suspend(ctx, RunRef{ID: id, RunID: "run-1"}); err != nil {
					t.Fatalf("Suspend(run-1): %v", err)
				}

				if tc.failRefresh {
					if err := os.WriteFile(filepath.Join(home, ".scion", "scion-token"), []byte("fresh-tok\n"), 0o600); err != nil {
						t.Fatal(err)
					}
					fa.mu.Lock()
					fa.onExec = func(execRequest, string) {
						fa.mu.Lock()
						fa.execStatus = http.StatusInternalServerError
						fa.execResp = execResponse{Stderr: "refresh failed"}
						fa.mu.Unlock()
					}
					fa.mu.Unlock()
				}
				fa.mu.Lock()
				fa.healthzState = tc.healthz
				fa.mu.Unlock()
				w.reset()

				cfg2 := testSubstrateRunConfig()
				cfg2.Resume = true
				cfg2.HomeDir = home
				cfg2.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-2"}
				if _, err := rt.Run(ctx, cfg2); err == nil {
					t.Fatal("Run(resume) = nil, want error")
				}
				methods := strings.Join(w.methods(), ",")
				if !strings.Contains(methods, "SuspendActor") || actorState != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
					t.Fatalf("after failed resume: RPCs=%s actorState=%s, want best-effort SuspendActor leaving actor SUSPENDED", methods, actorState)
				}
			})
		}
	})
}

// TestSubstrateRunResume_ReconcilesEgressPolicyOnAlreadyExists verifies that
// when CreateActorEgressPolicy returns AlreadyExists on resume,
// SubstrateRuntime reads the existing policy via GetActorEgressPolicy and calls
// UpdateActorEgressPolicy (carrying Metadata.Uid and Metadata.Version) whenever
// the desired egress rules changed while suspended.
func TestSubstrateRunResume_ReconcilesEgressPolicyOnAlreadyExists(t *testing.T) {
	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	var storedPolicy *ateapipb.EgressPolicy
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	w.replies["CreateActorEgressPolicy"] = func(req proto.Message) (proto.Message, error) {
		if storedPolicy != nil {
			return nil, status.Error(codes.AlreadyExists, "policy exists")
		}
		ep := proto.Clone(req.(*ateapipb.CreateActorEgressPolicyRequest).GetEgressPolicy()).(*ateapipb.EgressPolicy)
		ep.Metadata.Uid = "egress-uid-1"
		ep.Metadata.Version = 7
		storedPolicy = ep
		return proto.Clone(ep).(*ateapipb.EgressPolicy), nil
	}
	w.replies["GetActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
		return proto.Clone(storedPolicy).(*ateapipb.EgressPolicy), nil
	}
	var updatedReq *ateapipb.UpdateActorEgressPolicyRequest
	w.replies["UpdateActorEgressPolicy"] = func(req proto.Message) (proto.Message, error) {
		updatedReq = proto.Clone(req.(*ateapipb.UpdateActorEgressPolicyRequest)).(*ateapipb.UpdateActorEgressPolicyRequest)
		storedPolicy = proto.Clone(updatedReq.GetEgressPolicy()).(*ateapipb.EgressPolicy)
		return proto.Clone(storedPolicy).(*ateapipb.EgressPolicy), nil
	}
	rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{
		EgressAllow: []string{"*.github.com", "registry.npmjs.org"},
	})
	ctx := context.Background()

	cfg1 := testSubstrateRunConfig()
	cfg1.GitClone = &api.GitCloneConfig{URL: "https://github.com/org/repo.git"}
	cfg1.Env = append(cfg1.Env, "SCION_OTEL_ENDPOINT=https://registry.npmjs.org:4318")
	cfg1.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-1"}
	if _, err := rt.Run(ctx, cfg1); err != nil {
		t.Fatalf("Run(run-1): %v", err)
	}
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	fa.mu.Lock()
	fa.healthzState = healthzRunning
	fa.mu.Unlock()
	w.reset()

	rt.cfg.EgressAllow = []string{"*.github.com"}
	cfg2 := testSubstrateRunConfig()
	cfg2.Resume = true
	cfg2.GitClone = &api.GitCloneConfig{URL: "https://github.com/org/repo.git"}
	cfg2.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-2"}
	if _, err := rt.Run(ctx, cfg2); err != nil {
		t.Fatalf("Run(resume, tightened egress): %v", err)
	}
	if updatedReq == nil {
		t.Fatalf("UpdateActorEgressPolicy was not called when egress rules changed; RPCs = %v", w.methods())
	}
	if updatedReq.GetEgressPolicy().GetMetadata().GetUid() != "egress-uid-1" ||
		updatedReq.GetEgressPolicy().GetMetadata().GetVersion() != 7 {
		t.Fatalf("UpdateActorEgressPolicy metadata = %+v, want uid=egress-uid-1 version=7", updatedReq.GetEgressPolicy().GetMetadata())
	}
}

// TestSubstrateRunResume_MergesPriorAndNewExecSecrets verifies that an in-place
// memory-restored resume keeps initial-boot secrets alongside rotated resume
// secrets in substrateExecSecrets so Exec error redaction hides both.
func TestSubstrateRunResume_MergesPriorAndNewExecSecrets(t *testing.T) {
	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	rt, fa := newWireRuntime(t, w, config.V1SubstrateConfig{})
	ctx := context.Background()

	const (
		bootSecret   = "ghs_initialBootSecretValueV1"
		resumeSecret = "ghs_rotatedResumeSecretValueV2"
	)
	cfg1 := testSubstrateRunConfig()
	cfg1.ResolvedSecrets = []api.ResolvedSecret{{Name: "GITHUB_TOKEN", Type: "environment", Value: bootSecret}}
	cfg1.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-1"}
	id, err := rt.Run(ctx, cfg1)
	if err != nil {
		t.Fatalf("Run(run-1): %v", err)
	}
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	fa.mu.Lock()
	fa.healthzState = healthzRunning
	fa.mu.Unlock()

	cfg2 := testSubstrateRunConfig()
	cfg2.Resume = true
	cfg2.ResolvedSecrets = []api.ResolvedSecret{{Name: "GITHUB_TOKEN", Type: "environment", Value: resumeSecret}}
	cfg2.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-1", api.LabelRunID: "run-2"}
	if _, err := rt.Run(ctx, cfg2); err != nil {
		t.Fatalf("Run(resume, run-2): %v", err)
	}

	fa.mu.Lock()
	fa.execStatus = http.StatusInternalServerError
	fa.execResp = execResponse{Stderr: "boom old=" + bootSecret + " new=" + resumeSecret}
	fa.mu.Unlock()

	_, err = rt.Exec(ctx, id, []string{"env"})
	if err == nil {
		t.Fatal("Exec() = nil, want error")
	}
	if strings.Contains(err.Error(), bootSecret) || strings.Contains(err.Error(), resumeSecret) {
		t.Fatalf("Exec() error leaked secret(s): %v", err)
	}
}

// TestSubstrateResume_EnforcesRunIDAndWrapsNotFound verifies that
// Suspender.Resume checks ref.RunID consistently with Suspend and wraps
// codes.NotFound from ResumeActor / waitRunning in ErrNotSuspended.
func TestSubstrateResume_EnforcesRunIDAndWrapsNotFound(t *testing.T) {
	t.Run("ref.RunID mismatch returns ErrRunMismatch without ResumeActor", func(t *testing.T) {
		w := newWireRecorder()
		actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
		w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
			ref := req.(*ateapipb.GetActorRequest).GetActor()
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: actorState},
			}, nil
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg := testSubstrateRunConfig()
		cfg.Labels = map[string]string{"scion.name": "test-agent", api.LabelRunID: "run-current"}
		id, err := rt.Run(ctx, cfg)
		if err != nil {
			t.Fatalf("Run(run-current): %v", err)
		}
		actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
		w.reset()

		err = rt.Resume(ctx, RunRef{ID: id, RunID: "run-stale"})
		if !errors.Is(err, ErrRunMismatch) {
			t.Fatalf("Resume(run-stale) = %v, want ErrRunMismatch", err)
		}
		if got := strings.Join(w.methods(), ","); got != "GetActor" {
			t.Fatalf("RPCs on stale Resume = %s, want only GetActor", got)
		}
	})

	t.Run("NotFound during ResumeActor wraps ErrNotSuspended", func(t *testing.T) {
		w := newWireRecorder()
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}}, nil
		}
		w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "gone during ResumeActor")
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); !errors.Is(err, ErrNotSuspended) {
			t.Fatalf("Resume() when ResumeActor returns NotFound = %v, want ErrNotSuspended", err)
		}
	})

	t.Run("NotFound during waitRunning wraps ErrNotSuspended", func(t *testing.T) {
		w := newWireRecorder()
		gets := 0
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			gets++
			if gets == 1 {
				return &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}}, nil
			}
			return nil, status.Error(codes.NotFound, "gone during waitRunning")
		}
		w.replies["ResumeActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.ResumeActorResponse{Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RESUMING}}}, nil
		}
		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		if err := rt.Resume(context.Background(), RunRef{ID: "scion-x/proj--agent"}); !errors.Is(err, ErrNotSuspended) {
			t.Fatalf("Resume() when waitRunning returns NotFound = %v, want ErrNotSuspended", err)
		}
	})
}

// TestSubstrateRunAndResume_DualTrustAndEgressCredentialInjection exercises
// the full Run -> Suspend -> Resume wire path with dual trust bundles
// (egress-mitm.ate.dev + system-roots.ate.dev), REQUESTS_CA_BUNDLE/DENO_CERT,
// mixed https + tls_passthrough egress rules, ate-secret:// header injection,
// placeholder_env secret suppression in POST /scion/v1/bootstrap, and
// UpdateActorEgressPolicy reconciliation when replace_headers rotates across
// suspend/resume.
func TestSubstrateRunAndResume_DualTrustAndEgressCredentialInjection(t *testing.T) {
	w := newWireRecorder()
	actorState := ateapipb.ActorState_ACTOR_STATE_RUNNING
	var storedPolicy *ateapipb.EgressPolicy
	var createdTemplate *ateapipb.ActorTemplate
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		return &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ref.GetAtespace(), Name: ref.GetName(), Uid: fakeActorUID},
			Status:   &ateapipb.ActorStatus{State: actorState},
		}, nil
	}
	w.replies["CreateActorTemplate"] = func(req proto.Message) (proto.Message, error) {
		createdTemplate = proto.Clone(req.(*ateapipb.CreateActorTemplateRequest).GetActorTemplate()).(*ateapipb.ActorTemplate)
		out := proto.Clone(createdTemplate).(*ateapipb.ActorTemplate)
		out.Status = &ateapipb.ActorTemplateStatus{
			GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{
				GoldenTag: &ateapipb.ObjectRef{Atespace: "ate-golden", Name: "golden-1"},
			},
		}
		return out, nil
	}
	w.replies["CreateActorEgressPolicy"] = func(req proto.Message) (proto.Message, error) {
		if storedPolicy != nil {
			return nil, status.Error(codes.AlreadyExists, "exists")
		}
		ep := proto.Clone(req.(*ateapipb.CreateActorEgressPolicyRequest).GetEgressPolicy()).(*ateapipb.EgressPolicy)
		ep.Metadata.Uid = "egress-uid-cred"
		ep.Metadata.Version = 1
		storedPolicy = ep
		return proto.Clone(ep).(*ateapipb.EgressPolicy), nil
	}
	w.replies["GetActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
		return proto.Clone(storedPolicy).(*ateapipb.EgressPolicy), nil
	}
	var updatedPolicy *ateapipb.EgressPolicy
	w.replies["UpdateActorEgressPolicy"] = func(req proto.Message) (proto.Message, error) {
		ep := proto.Clone(req.(*ateapipb.UpdateActorEgressPolicyRequest).GetEgressPolicy()).(*ateapipb.EgressPolicy)
		updatedPolicy = ep
		storedPolicy = ep
		return proto.Clone(ep).(*ateapipb.EgressPolicy), nil
	}

	sc := config.V1SubstrateConfig{
		EgressTrustBundles:    []string{substrate.EgressMITMTrustBundle, substrate.SystemRootsTrustBundle},
		EgressDefaultProtocol: substrate.EgressProtocolTLSPassthrough,
		EgressAllow:           []string{"example.com"},
		EgressRules: []config.V1SubstrateEgressRule{
			{
				Hostnames: []string{"api.anthropic.com"},
				Protocol:  substrate.EgressProtocolHTTPS,
				ReplaceHeaders: []config.V1SubstrateCredentialHeader{
					{
						Header:         "x-api-key",
						CredentialURI:  "ate-secret://k8s.io/default/creds/anthropic/v1",
						PlaceholderEnv: "ANTHROPIC_API_KEY",
					},
				},
			},
		},
	}
	rt, fa := newWireRuntime(t, w, sc)
	ctx := context.Background()

	const rawKey = "sk-ant-real-key-must-never-reach-bootstrap"
	cfg := testSubstrateRunConfig()
	cfg.Env = append(cfg.Env, "ANTHROPIC_API_KEY="+rawKey)
	cfg.ResolvedSecrets = []api.ResolvedSecret{
		{Name: "ANTHROPIC_API_KEY", Type: "environment", Target: "ANTHROPIC_API_KEY", Value: rawKey},
	}
	cfg.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-cred", api.LabelRunID: "run-1"}
	if _, err := rt.Run(ctx, cfg); err != nil {
		t.Fatalf("Run(): %v", err)
	}

	// 1. Verify ActorTemplate carries both trust bundles and REQUESTS_CA_BUNDLE/DENO_CERT.
	if createdTemplate == nil {
		t.Fatal("CreateActorTemplate was not called")
	}
	gotBundles := createdTemplate.GetVolumes()[1].GetSystemInfo().GetDataSources()[0].GetTrustBundle().GetNames()
	if !slices.Equal(gotBundles, []string{"egress-mitm.ate.dev", "system-roots.ate.dev"}) {
		t.Errorf("template TrustBundle.Names = %v, want dual bundle", gotBundles)
	}
	var sawRequests, sawDeno bool
	for _, ev := range createdTemplate.GetContainers()[0].GetEnv() {
		if ev.GetName() == "REQUESTS_CA_BUNDLE" && ev.GetValue() == "/run/ate/trust-bundle.pem" {
			sawRequests = true
		}
		if ev.GetName() == "DENO_CERT" && ev.GetValue() == "/run/ate/trust-bundle.pem" {
			sawDeno = true
		}
	}
	if !sawRequests || !sawDeno {
		t.Errorf("template Env missing REQUESTS_CA_BUNDLE (%v) or DENO_CERT (%v)", sawRequests, sawDeno)
	}

	// 2. Verify bootstrap env carries placeholder, never raw secret.
	fa.mu.Lock()
	boot := fa.lastBootstrap
	fa.mu.Unlock()
	if boot == nil {
		t.Fatal("POST /scion/v1/bootstrap was not received")
	}
	if got := boot.Env["ANTHROPIC_API_KEY"]; got != substrate.DefaultEgressPlaceholderValue {
		t.Errorf("bootstrap Env[ANTHROPIC_API_KEY] = %q, want %q", got, substrate.DefaultEgressPlaceholderValue)
	}
	for k, v := range boot.Env {
		if strings.Contains(v, rawKey) {
			t.Errorf("raw secret leaked into bootstrap Env[%q]", k)
		}
	}

	// 3. Verify EgressPolicy has https+replace_headers for api.anthropic.com and tls_passthrough for example.com.
	if storedPolicy == nil {
		t.Fatal("CreateActorEgressPolicy was not called")
	}
	var sawInject, sawPassthrough bool
	for _, r := range storedPolicy.GetRules() {
		if h := r.GetHttps(); h != nil && slices.Equal(h.GetHostnames(), []string{"api.anthropic.com"}) {
			rh := h.GetEffects().GetReplaceHeaders()
			if len(rh) == 1 && rh[0].GetHeader() == "x-api-key" && rh[0].GetCredentialUri() == "ate-secret://k8s.io/default/creds/anthropic/v1" {
				sawInject = true
			}
		}
		if tp := r.GetTlsPassthrough(); tp != nil && slices.Contains(tp.GetHostnames(), "example.com") {
			sawPassthrough = true
		}
	}
	if !sawInject || !sawPassthrough {
		t.Fatalf("EgressPolicy missing expected rules (inject=%v passthrough=%v): %v", sawInject, sawPassthrough, storedPolicy.GetRules())
	}

	// 4. Rotate credential_uri and verify runResume reconciles EgressPolicy via UpdateActorEgressPolicy.
	actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	fa.mu.Lock()
	fa.healthzState = healthzRunning
	fa.mu.Unlock()
	rt.cfg.EgressRules[0].ReplaceHeaders[0].CredentialURI = "ate-secret://k8s.io/default/creds/anthropic/v2"
	cfg2 := testSubstrateRunConfig()
	cfg2.Resume = true
	cfg2.Labels = map[string]string{"scion.name": "test-agent", api.LabelAgentID: "agent-cred", api.LabelRunID: "run-2"}
	if _, err := rt.Run(ctx, cfg2); err != nil {
		t.Fatalf("Run(resume): %v", err)
	}
	if updatedPolicy == nil {
		t.Fatal("UpdateActorEgressPolicy was not called when replace_headers credential_uri rotated")
	}
	var sawV2 bool
	for _, r := range updatedPolicy.GetRules() {
		if h := r.GetHttps(); h != nil && slices.Equal(h.GetHostnames(), []string{"api.anthropic.com"}) {
			rh := h.GetEffects().GetReplaceHeaders()
			if len(rh) == 1 && rh[0].GetCredentialUri() == "ate-secret://k8s.io/default/creds/anthropic/v2" {
				sawV2 = true
			}
		}
	}
	if !sawV2 {
		t.Fatalf("updated EgressPolicy does not contain rotated v2 credential_uri: %v", updatedPolicy.GetRules())
	}
}
