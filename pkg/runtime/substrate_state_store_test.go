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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/wsprotocol"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

// statefulSubstrateTestBackend is an in-memory ateapi ControlClient + HTTP
// actor control server shared across simulated broker restarts and HA replicas.
type statefulSubstrateTestBackend struct {
	ateapipb.ControlClient

	mu       sync.Mutex
	actors   map[string]*ateapipb.Actor
	policies map[string]*ateapipb.EgressPolicy
	uidSeq   int

	// Per-actor control server state keyed by "<atespace>/<actor>".
	healthzState        map[string]string
	bootstrapped        map[string]string // expected bearer control_token
	bootstrapFailStatus int
	bootstrapFailBody   string
	mintActorJWT        func(*ateapipb.MintActorJwtRequest) (*ateapipb.MintActorJwtResponse, error)
	execCalls           int
	execFailStderr      string
	execFailStatus      int
	logsCalls           int
	logsOutput          string
	logsFailStatus      int
	logsFailBody        string
	ptyCalls            int
	ptyFailStatus       int
	ptyFailBody         string

	srv *httptest.Server
}

func newStatefulSubstrateTestBackend(t *testing.T) *statefulSubstrateTestBackend {
	t.Helper()
	b := &statefulSubstrateTestBackend{
		actors:       make(map[string]*ateapipb.Actor),
		policies:     make(map[string]*ateapipb.EgressPolicy),
		healthzState: make(map[string]string),
		bootstrapped: make(map[string]string),
	}

	mux := http.NewServeMux()
	mux.HandleFunc(substrateHealthzPath, func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get(substrate.TargetActorHeader)
		b.mu.Lock()
		st := b.healthzState[target]
		if st == "" {
			st = healthzAwaitingBootstrap
		}
		b.mu.Unlock()
		_ = json.NewEncoder(w).Encode(healthzResponse{State: st})
	})
	mux.HandleFunc(substrateBootstrapPath, func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get(substrate.TargetActorHeader)
		var req bootstrapRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		if b.bootstrapFailStatus != 0 {
			st := b.bootstrapFailStatus
			msg := b.bootstrapFailBody
			b.mu.Unlock()
			http.Error(w, msg, st)
			return
		}
		if b.healthzState[target] == healthzRunning {
			b.mu.Unlock()
			http.Error(w, "already bootstrapped", http.StatusConflict)
			return
		}
		b.bootstrapped[target] = req.ControlToken
		b.healthzState[target] = healthzRunning
		b.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc(substrateExecPath, func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get(substrate.TargetActorHeader)
		auth := r.Header.Get("Authorization")
		var req execRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		b.mu.Lock()
		wantTok := b.bootstrapped[target]
		failStatus := b.execFailStatus
		failStderr := b.execFailStderr
		b.execCalls++
		b.mu.Unlock()

		if wantTok == "" || auth != "Bearer "+wantTok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if failStatus != 0 {
			http.Error(w, failStderr, failStatus)
			return
		}
		if failStderr != "" && (len(req.Argv) != 1 || req.Argv[0] != "true") {
			_ = json.NewEncoder(w).Encode(execResponse{
				Stderr:         failStderr,
				ExitCode:       1,
				StdinSupported: true,
			})
			return
		}
		stdout := "ok:" + strings.Join(req.Argv, " ")
		if len(req.Stdin) > 0 {
			stdout = "stdin:" + string(req.Stdin)
		}
		_ = json.NewEncoder(w).Encode(execResponse{
			Stdout:         stdout,
			ExitCode:       0,
			StdinSupported: true,
		})
	})
	mux.HandleFunc(substrateLogsPath, func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get(substrate.TargetActorHeader)
		auth := r.Header.Get("Authorization")
		b.mu.Lock()
		wantTok := b.bootstrapped[target]
		failStatus := b.logsFailStatus
		failBody := b.logsFailBody
		logsOut := b.logsOutput
		b.logsCalls++
		b.mu.Unlock()

		if wantTok == "" || auth != "Bearer "+wantTok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if failStatus != 0 {
			http.Error(w, failBody, failStatus)
			return
		}
		if logsOut == "" {
			logsOut = "actor-log:" + target + ":" + r.URL.RawQuery
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(logsResponse{Logs: logsOut})
	})
	ptyUpgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux.HandleFunc(substratePTYPath, func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get(substrate.TargetActorHeader)
		auth := r.Header.Get("Authorization")
		b.mu.Lock()
		wantTok := b.bootstrapped[target]
		failStatus := b.ptyFailStatus
		failBody := b.ptyFailBody
		b.ptyCalls++
		b.mu.Unlock()

		if wantTok == "" || auth != "Bearer "+wantTok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if failStatus != 0 {
			http.Error(w, failBody, failStatus)
			return
		}
		conn, err := ptyUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			env, err := wsprotocol.ParseEnvelope(raw)
			if err != nil {
				continue
			}
			if env.Type == wsprotocol.TypeData {
				var msg wsprotocol.PTYDataMessage
				_ = json.Unmarshal(raw, &msg)
				_ = conn.WriteJSON(wsprotocol.NewPTYDataMessage(append([]byte("pty:"), msg.Data...)))
			}
		}
	})

	b.srv = httptest.NewServer(mux)
	t.Cleanup(b.srv.Close)
	return b
}

func (b *statefulSubstrateTestBackend) MintActorJwt(_ context.Context, req *ateapipb.MintActorJwtRequest, _ ...grpc.CallOption) (*ateapipb.MintActorJwtResponse, error) {
	b.mu.Lock()
	fn := b.mintActorJWT
	b.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return nil, status.Error(codes.Unimplemented, "MintActorJwt not configured in test")
}

func (b *statefulSubstrateTestBackend) CreateAtespace(_ context.Context, _ *ateapipb.CreateAtespaceRequest, _ ...grpc.CallOption) (*ateapipb.Atespace, error) {
	return &ateapipb.Atespace{}, nil
}

func (b *statefulSubstrateTestBackend) GetActorTemplate(_ context.Context, _ *ateapipb.GetActorTemplateRequest, _ ...grpc.CallOption) (*ateapipb.ActorTemplate, error) {
	return &ateapipb.ActorTemplate{
		Status: &ateapipb.ActorTemplateStatus{
			GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{
				GoldenTag: &ateapipb.ObjectRef{Atespace: "ate-golden", Name: "golden"},
			},
		},
	}, nil
}

func (b *statefulSubstrateTestBackend) CreateActor(_ context.Context, req *ateapipb.CreateActorRequest, _ ...grpc.CallOption) (*ateapipb.Actor, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := req.GetActor().GetMetadata().GetAtespace() + "/" + req.GetActor().GetMetadata().GetName()
	if _, exists := b.actors[id]; exists {
		return nil, status.Error(codes.AlreadyExists, "actor exists")
	}
	b.uidSeq++
	actor := &ateapipb.Actor{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace: req.GetActor().GetMetadata().GetAtespace(),
			Name:     req.GetActor().GetMetadata().GetName(),
			Uid:      fmt.Sprintf("uid-%d", b.uidSeq),
		},
		Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
	}
	b.actors[id] = actor
	b.healthzState[id] = healthzAwaitingBootstrap
	return actor, nil
}

func (b *statefulSubstrateTestBackend) CreateActorEgressPolicy(_ context.Context, req *ateapipb.CreateActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapipb.EgressPolicy, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	if _, exists := b.policies[id]; exists {
		return nil, status.Error(codes.AlreadyExists, "policy exists")
	}
	ep := req.GetEgressPolicy()
	if ep.Metadata == nil {
		ep.Metadata = &ateapipb.ResourceMetadata{Uid: "ep-uid", Version: 1}
	}
	b.policies[id] = ep
	return ep, nil
}

func (b *statefulSubstrateTestBackend) GetActorEgressPolicy(_ context.Context, req *ateapipb.GetActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapipb.EgressPolicy, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	ep, ok := b.policies[id]
	if !ok {
		return nil, status.Error(codes.NotFound, "policy not found")
	}
	return ep, nil
}

func (b *statefulSubstrateTestBackend) UpdateActorEgressPolicy(_ context.Context, req *ateapipb.UpdateActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapipb.EgressPolicy, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	b.policies[id] = req.GetEgressPolicy()
	return req.GetEgressPolicy(), nil
}

func (b *statefulSubstrateTestBackend) DeleteActorEgressPolicy(_ context.Context, req *ateapipb.DeleteActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapipb.EgressPolicy, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	if _, ok := b.policies[id]; !ok {
		return nil, status.Error(codes.NotFound, "policy not found")
	}
	delete(b.policies, id)
	return &ateapipb.EgressPolicy{}, nil
}

func (b *statefulSubstrateTestBackend) ResumeActor(_ context.Context, req *ateapipb.ResumeActorRequest, _ ...grpc.CallOption) (*ateapipb.ResumeActorResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	actor, ok := b.actors[id]
	if !ok {
		return nil, status.Error(codes.NotFound, "actor not found")
	}
	actor.Status = &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING}
	return &ateapipb.ResumeActorResponse{Actor: actor, Resumed: true}, nil
}

func (b *statefulSubstrateTestBackend) SuspendActor(_ context.Context, req *ateapipb.SuspendActorRequest, _ ...grpc.CallOption) (*ateapipb.SuspendActorResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	actor, ok := b.actors[id]
	if !ok {
		return nil, status.Error(codes.NotFound, "actor not found")
	}
	actor.Status = &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}
	return &ateapipb.SuspendActorResponse{Actor: actor}, nil
}

func (b *statefulSubstrateTestBackend) GetActor(_ context.Context, req *ateapipb.GetActorRequest, _ ...grpc.CallOption) (*ateapipb.Actor, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	actor, ok := b.actors[id]
	if !ok {
		return nil, status.Error(codes.NotFound, "actor not found")
	}
	return actor, nil
}

func (b *statefulSubstrateTestBackend) DeleteActor(_ context.Context, req *ateapipb.DeleteActorRequest, _ ...grpc.CallOption) (*ateapipb.Actor, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	actor, ok := b.actors[id]
	if !ok {
		return nil, status.Error(codes.NotFound, "actor not found")
	}
	delete(b.actors, id)
	delete(b.bootstrapped, id)
	delete(b.healthzState, id)
	return actor, nil
}

func (b *statefulSubstrateTestBackend) ListActors(_ context.Context, req *ateapipb.ListActorsRequest, _ ...grpc.CallOption) (*ateapipb.ListActorsResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*ateapipb.Actor
	for _, a := range b.actors {
		if req.GetAtespace() != "" && a.GetMetadata().GetAtespace() != req.GetAtespace() {
			continue
		}
		out = append(out, a)
	}
	return &ateapipb.ListActorsResponse{Actors: out}, nil
}

func persistentRunConfig(projectID, slug, agentID, runID, secretVal string) RunConfig {
	cfg := testSubstrateRunConfig()
	cfg.Project = "demo-proj"
	cfg.ProjectID = projectID
	cfg.Name = "demo-proj--" + slug
	cfg.Template = "claude-tpl"
	cfg.Annotations = map[string]string{projectkeys.LabelProjectPath: "/home/scion/.scion/projects/demo-proj/.scion"}
	cfg.Labels = map[string]string{
		"scion.name":               slug,
		"scion.agent":              "true",
		"scion.harness_config":     "claude",
		api.LabelAgentID:           agentID,
		api.LabelRunID:             runID,
		projectkeys.LabelProject:   "demo-proj",
		projectkeys.LabelProjectID: projectID,
	}
	if secretVal != "" {
		cfg.ResolvedSecrets = []api.ResolvedSecret{
			{Name: "API_KEY", Type: "environment", Value: secretVal},
		}
	}
	return cfg
}

func TestSubstrateStatePersistence_SurvivesBrokerRestart(t *testing.T) {
	t.Cleanup(WipeSubstrateAgentStateForTest())

	const (
		stateNS   = "scion-broker-ns"
		projectID = "550e8400-e29b-41d4-a716-446655440000"
		agentID   = "11111111-1111-4111-8111-111111111111"
		secret1   = "super-secret-initial-token-value-12345"
		secret2   = "super-secret-rotated-token-value-67890"
	)

	ctx := context.Background()
	backend := newStatefulSubstrateTestBackend(t)
	k8sClient := k8sfake.NewClientset()

	rt1 := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
		BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		StateNamespace: stateNS,
	})

	// 1. Pre-restart Run persists record, control token, and exec secrets into a K8s Secret.
	id, err := rt1.Run(ctx, persistentRunConfig(projectID, "worker-1", agentID, "run-1", secret1))
	if err != nil {
		t.Fatalf("rt1.Run() error = %v", err)
	}

	secName := substrateActorSecretName(id)
	sec, err := k8sClient.CoreV1().Secrets(stateNS).Get(ctx, secName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("persisted Secret %s/%s not created: %v", stateNS, secName, err)
	}
	if sec.Type != substrateStateSecretType {
		t.Errorf("Secret.Type = %q, want %q", sec.Type, substrateStateSecretType)
	}
	if sec.Labels[substrateStateLabelKind] != substrateStateKindActor {
		t.Errorf("Secret label %s = %q, want %q", substrateStateLabelKind, sec.Labels[substrateStateLabelKind], substrateStateKindActor)
	}

	// 2. Simulate full broker process restart: wipe ALL process-wide memory and
	// construct a brand new SubstrateRuntime pointing at the same K8s cluster.
	WipeSubstrateAgentStateForTest()
	rt2 := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
		BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		StateNamespace: stateNS,
	})
	if count, err := rt2.syncAllStateFromStore(ctx); err != nil || count != 1 {
		t.Fatalf("rt2 startup syncAllStateFromStore() = (%d, %v), want (1, nil)", count, err)
	}

	// 3. List resolves real slug, labels, project, template, and RunID.
	listed, err := rt2.List(ctx, map[string]string{"scion.name": "worker-1", projectkeys.LabelProjectID: projectID})
	if err != nil {
		t.Fatalf("rt2.List() error = %v", err)
	}
	if len(listed) != 1 || listed[0].Name != "worker-1" || listed[0].RunID != "run-1" || listed[0].ID != agentID || listed[0].Template != "claude-tpl" {
		t.Fatalf("rt2.List() = %+v, want single worker-1 run-1 entry", listed)
	}

	// 4. RecordlessActors reports ZERO record-less actors (no 409 agent_identity_unknown).
	_, recordless, err := rt2.RecordlessActors(ctx, projectID)
	if err != nil {
		t.Fatalf("rt2.RecordlessActors() error = %v", err)
	}
	if len(recordless) != 0 {
		t.Fatalf("rt2.RecordlessActors() = %+v, want empty after persisted state reload", recordless)
	}

	// 5. Exec succeeds using the reloaded control token.
	out, err := rt2.Exec(ctx, id, []string{"echo", "hello"})
	if err != nil {
		t.Fatalf("rt2.Exec() after restart error = %v", err)
	}
	if out != "ok:echo hello" {
		t.Errorf("rt2.Exec() = %q, want %q", out, "ok:echo hello")
	}

	// 6. Exec error redaction still scrubs pre-restart secrets after restart.
	backend.mu.Lock()
	backend.execFailStderr = "leaked " + secret1
	backend.mu.Unlock()
	_, execErr := rt2.Exec(ctx, id, []string{"fail"})
	if execErr == nil {
		t.Fatal("rt2.Exec(fail) = nil, want error")
	}
	if strings.Contains(execErr.Error(), secret1) {
		t.Fatalf("rt2.Exec error leaked pre-restart secret %q: %v", secret1, execErr)
	}
	backend.mu.Lock()
	backend.execFailStderr = ""
	backend.mu.Unlock()

	// 7. Suspend enforces RunID and checkpoints cleanly after restart.
	if err := rt2.Suspend(ctx, RunRef{ID: id, RunID: "wrong-run"}); !errors.Is(err, ErrRunMismatch) {
		t.Fatalf("rt2.Suspend(wrong-run) = %v, want ErrRunMismatch", err)
	}
	if err := rt2.Suspend(ctx, RunRef{ID: id, RunID: "run-1"}); err != nil {
		t.Fatalf("rt2.Suspend(run-1) error = %v", err)
	}

	// 8. Simulate a SECOND restart while the actor is SUSPENDED!
	WipeSubstrateAgentStateForTest()
	rt3 := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
		BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		StateNamespace: stateNS,
	})

	// 9. In-place Run(Resume:true) restores the pre-restart suspended actor under run-2
	// and persists merged secrets + updated RunID.
	resumeCfg := persistentRunConfig(projectID, "worker-1", agentID, "run-2", secret2)
	resumeCfg.Resume = true
	resumedID, err := rt3.Run(ctx, resumeCfg)
	if err != nil {
		t.Fatalf("rt3.Run(Resume:true) after restart error = %v", err)
	}
	if resumedID != id {
		t.Errorf("resumedID = %q, want %q", resumedID, id)
	}

	// 10. Simulate a THIRD restart after resume and verify both secret1 and secret2
	// are redacted AND RunID is now run-2.
	WipeSubstrateAgentStateForTest()
	rt4 := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
		BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		StateNamespace: stateNS,
	})
	backend.mu.Lock()
	backend.execFailStderr = "both " + secret1 + " and " + secret2
	backend.mu.Unlock()
	_, execErr = rt4.Exec(ctx, id, []string{"fail"})
	if execErr == nil {
		t.Fatal("rt4.Exec(fail) = nil, want error")
	}
	if strings.Contains(execErr.Error(), secret1) || strings.Contains(execErr.Error(), secret2) {
		t.Fatalf("rt4.Exec error leaked secrets across restart+resume: %v", execErr)
	}
	backend.mu.Lock()
	backend.execFailStderr = ""
	backend.mu.Unlock()

	if err := rt4.Suspend(ctx, RunRef{ID: id, RunID: "run-1"}); !errors.Is(err, ErrRunMismatch) {
		t.Fatalf("rt4.Suspend(stale run-1) = %v, want ErrRunMismatch", err)
	}
	if err := rt4.Resume(ctx, RunRef{ID: id, RunID: "run-2"}); err != nil {
		t.Fatalf("rt4.Resume(run-2) error = %v", err)
	}

	// 11. Delete removes both the actor and the persisted Kubernetes Secret.
	if err := rt4.Delete(ctx, RunRef{ID: id}); err != nil {
		t.Fatalf("rt4.Delete() error = %v", err)
	}
	if _, err := k8sClient.CoreV1().Secrets(stateNS).Get(ctx, secName, metav1.GetOptions{}); !k8serrors.IsNotFound(err) {
		t.Fatalf("Secret %s/%s after Delete: err = %v, want NotFound", stateNS, secName, err)
	}
}

func TestSubstrateStatePersistence_MultiReplicaHA(t *testing.T) {
	const (
		stateNS   = "scion-ha-ns"
		projectID = "660e8400-e29b-41d4-a716-446655440000"
		agentID   = "22222222-2222-4222-8222-222222222222"
	)

	ctx := context.Background()
	backend := newStatefulSubstrateTestBackend(t)
	sharedK8s := k8sfake.NewClientset()

	// Two replicas with completely isolated in-memory caches sharing ONLY the
	// Kubernetes Secret store and ateapi backend.
	replicaA := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), sharedK8s, config.V1SubstrateConfig{
		BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		StateNamespace: stateNS,
	})
	replicaA.stateCache = newIsolatedSubstrateStateCache()

	replicaB := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), sharedK8s, config.V1SubstrateConfig{
		BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		StateNamespace: stateNS,
	})
	replicaB.stateCache = newIsolatedSubstrateStateCache()

	// Replica A launches the actor.
	id, err := replicaA.Run(ctx, persistentRunConfig(projectID, "ha-agent", agentID, "run-a", "replica-a-secret-12345"))
	if err != nil {
		t.Fatalf("replicaA.Run() error = %v", err)
	}

	// Replica B (zero prior local cache) immediately serves List, RecordlessActors,
	// Exec, and ExecWithStdin.
	listed, err := replicaB.List(ctx, map[string]string{"scion.name": "ha-agent", projectkeys.LabelProjectID: projectID})
	if err != nil || len(listed) != 1 || listed[0].RunID != "run-a" {
		t.Fatalf("replicaB.List() = (%+v, %v), want single run-a entry", listed, err)
	}
	if _, recordless, err := replicaB.RecordlessActors(ctx, projectID); err != nil || len(recordless) != 0 {
		t.Fatalf("replicaB.RecordlessActors() = (%+v, %v), want empty", recordless, err)
	}
	if out, err := replicaB.Exec(ctx, id, []string{"uname"}); err != nil || out != "ok:uname" {
		t.Fatalf("replicaB.Exec() = (%q, %v), want (ok:uname, nil)", out, err)
	}
	if out, err := replicaB.ExecWithStdin(ctx, id, []string{"cat"}, strings.NewReader("payload")); err != nil || out != "stdin:payload" {
		t.Fatalf("replicaB.ExecWithStdin() = (%q, %v), want (stdin:payload, nil)", out, err)
	}

	// Replica B suspends the actor; Replica A resumes it in place with
	// awaiting-bootstrap (rotating the control_token!).
	if err := replicaB.Suspend(ctx, RunRef{ID: id, RunID: "run-a"}); err != nil {
		t.Fatalf("replicaB.Suspend() error = %v", err)
	}
	backend.mu.Lock()
	backend.healthzState[id] = healthzAwaitingBootstrap
	backend.mu.Unlock()

	resumeCfg := persistentRunConfig(projectID, "ha-agent", agentID, "run-b", "replica-b-secret-67890")
	resumeCfg.Resume = true
	if _, err := replicaA.Run(ctx, resumeCfg); err != nil {
		t.Fatalf("replicaA.Run(re-bootstrap resume) error = %v", err)
	}

	// Replica B still holds the STALE control_token from run-a in its isolated cache.
	// Exec on Replica B must catch HTTP 401, refresh from K8s Secret, retry once
	// with the new control_token, and succeed!
	if out, err := replicaB.Exec(ctx, id, []string{"after-rotation"}); err != nil || out != "ok:after-rotation" {
		t.Fatalf("replicaB.Exec() after token rotation = (%q, %v), want (ok:after-rotation, nil)", out, err)
	}

	// Replica B enforces updated RunID ("run-b") even before List runs again.
	if err := replicaB.Suspend(ctx, RunRef{ID: id, RunID: "run-a"}); !errors.Is(err, ErrRunMismatch) {
		t.Fatalf("replicaB.Suspend(stale run-a) = %v, want ErrRunMismatch", err)
	}

	// Replica A deletes the actor; Replica B's next List evicts the deleted entry
	// from its isolated cache.
	if err := replicaA.Delete(ctx, RunRef{ID: id}); err != nil {
		t.Fatalf("replicaA.Delete() error = %v", err)
	}
	if listed, err := replicaB.List(ctx, nil); err != nil || len(listed) != 0 {
		t.Fatalf("replicaB.List() after replicaA.Delete = (%+v, %v), want empty", listed, err)
	}
	if _, ok := replicaB.controlTokenFor(id); ok {
		t.Errorf("replicaB still cached control token for %s after store eviction", id)
	}
}

func TestSubstrateStatePersistence_FailureCleanupAndRollback(t *testing.T) {
	t.Cleanup(WipeSubstrateAgentStateForTest())
	const (
		stateNS   = "scion-fail-ns"
		projectID = "770e8400-e29b-41d4-a716-446655440000"
		agentID   = "33333333-3333-4333-8333-333333333333"
	)
	ctx := context.Background()

	t.Run("Save failure before postBootstrap deletes actor and never leaks secrets", func(t *testing.T) {
		backend := newStatefulSubstrateTestBackend(t)
		k8sClient := k8sfake.NewClientset()
		const secretVal = "secret-must-not-appear-in-save-err-99999"
		k8sClient.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, errors.New("forbidden creating secret " + secretVal)
		})
		rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
			BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
			StateNamespace: stateNS,
		})
		rt.stateCache = newIsolatedSubstrateStateCache()

		_, err := rt.Run(ctx, persistentRunConfig(projectID, "fail-save", agentID, "run-1", secretVal))
		if err == nil {
			t.Fatal("Run() = nil, want Save error")
		}
		if strings.Contains(err.Error(), secretVal) {
			t.Fatalf("Run() error leaked secret: %v", err)
		}
		backend.mu.Lock()
		nActors := len(backend.actors)
		nBootstrapped := len(backend.bootstrapped)
		backend.mu.Unlock()
		if nActors != 0 || nBootstrapped != 0 {
			t.Fatalf("after Save failure: actors=%d bootstrapped=%d, want 0/0", nActors, nBootstrapped)
		}
	})

	t.Run("postBootstrap failure removes pre-saved Secret", func(t *testing.T) {
		backend := newStatefulSubstrateTestBackend(t)
		k8sClient := k8sfake.NewClientset()
		// Force 409 hijack on /bootstrap by pre-marking target as running.
		atespace := substrateAtespaceName(projectID)
		id := atespace + "/demo-proj--hijack"
		rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
			BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
			StateNamespace: stateNS,
		})
		rt.stateCache = newIsolatedSubstrateStateCache()

		// Wrap server to return 409 on bootstrap while healthz reports awaiting-bootstrap.
		hijackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case substrateHealthzPath:
				_ = json.NewEncoder(w).Encode(healthzResponse{State: healthzAwaitingBootstrap})
			case substrateBootstrapPath:
				http.Error(w, "already bootstrapped", http.StatusConflict)
			}
		}))
		defer hijackSrv.Close()
		rt.router = substrate.NewRouterClient(hijackSrv.URL)

		_, err := rt.Run(ctx, persistentRunConfig(projectID, "hijack", agentID, "run-1", "tok-hijack-12345"))
		if err == nil {
			t.Fatal("Run() = nil, want hijack error")
		}
		if _, gerr := k8sClient.CoreV1().Secrets(stateNS).Get(ctx, substrateActorSecretName(id), metav1.GetOptions{}); !k8serrors.IsNotFound(gerr) {
			t.Fatalf("Secret after bootstrap failure: err = %v, want NotFound", gerr)
		}
	})

	t.Run("List and RecordlessActors fail closed when Secret store errors", func(t *testing.T) {
		backend := newStatefulSubstrateTestBackend(t)
		k8sClient := k8sfake.NewClientset()
		k8sClient.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, nil, errors.New("apiserver unavailable")
		})
		rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
			BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
			StateNamespace: stateNS,
		})
		rt.stateCache = newIsolatedSubstrateStateCache()

		if _, err := rt.List(ctx, nil); err == nil {
			t.Fatal("List() = nil, want fail-closed store error")
		}
		if _, _, err := rt.RecordlessActors(ctx, projectID); err == nil {
			t.Fatal("RecordlessActors() = nil, want fail-closed store error")
		}
	})

	t.Run("GetLogs makes zero Kubernetes calls when cached and never reads pods", func(t *testing.T) {
		backend := newStatefulSubstrateTestBackend(t)
		k8sClient := k8sfake.NewClientset()
		rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
			BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
			StateNamespace: stateNS,
		})
		rt.stateCache = newIsolatedSubstrateStateCache()

		id, err := rt.Run(ctx, persistentRunConfig(projectID, "logs-cached", agentID, "run-1", "tok-logs-cached-12345"))
		if err != nil {
			t.Fatalf("Run(): %v", err)
		}
		k8sClient.ClearActions()

		logs, err := rt.GetLogs(ctx, id)
		if err != nil {
			t.Fatalf("GetLogs() = %v, want nil", err)
		}
		if !strings.Contains(logs, "actor-log:"+id) {
			t.Errorf("GetLogs() = %q, want actor-log for %s", logs, id)
		}
		if actions := k8sClient.Actions(); len(actions) != 0 {
			t.Fatalf("cached GetLogs() issued Kubernetes actions %v, want 0", actions)
		}
	})
}

func TestK8sSubstrateStateStore_EdgeCases(t *testing.T) {
	ctx := context.Background()
	const ns = "scion-edge-ns"
	const id = "scion-abcdef0123456789abcdef0123456789/proj--agent"

	t.Run("UID mismatch protects newer incarnation from stale Delete", func(t *testing.T) {
		k8sClient := k8sfake.NewClientset()
		store := newK8sSubstrateStateStore(k8sClient, ns)

		st1 := &substrateActorState{
			ActorID:      id,
			ActorUID:     "uid-old",
			ControlToken: "tok-old",
			Record:       &substrateAgentRecord{Labels: map[string]string{"scion.name": "agent"}},
		}
		if _, err := store.Save(ctx, st1); err != nil {
			t.Fatalf("Save(st1): %v", err)
		}
		st2 := &substrateActorState{
			ActorID:      id,
			ActorUID:     "uid-new",
			ControlToken: "tok-new",
			Record:       &substrateAgentRecord{Labels: map[string]string{"scion.name": "agent"}},
		}
		if _, err := store.Save(ctx, st2); err != nil {
			t.Fatalf("Save(st2): %v", err)
		}

		// Stale delete targeting uid-old must NOT delete uid-new's Secret.
		if deleted, _, err := store.Delete(ctx, id, substrateDeleteOptions{ActorUID: "uid-old"}); err != nil || deleted {
			t.Fatalf("Delete(uid-old) = (deleted=%v, err=%v), want (false, nil)", deleted, err)
		}
		loaded, err := store.LoadByID(ctx, id)
		if err != nil || loaded == nil || loaded.ActorUID != "uid-new" || loaded.ControlToken != "tok-new" {
			t.Fatalf("after stale Delete(uid-old): LoadByID = (%+v, %v), want uid-new intact", loaded, err)
		}

		// Matching delete targeting uid-new removes it cleanly.
		if deleted, delUID, err := store.Delete(ctx, id, substrateDeleteOptions{ActorUID: "uid-new"}); err != nil || !deleted || delUID != "uid-new" {
			t.Fatalf("Delete(uid-new) = (deleted=%v, uid=%q, err=%v), want (true, uid-new, nil)", deleted, delUID, err)
		}
		if loaded, err := store.LoadByID(ctx, id); err != nil || loaded != nil {
			t.Fatalf("after Delete(uid-new): LoadByID = (%+v, %v), want (nil, nil)", loaded, err)
		}
	})

	t.Run("Save retries on 409 Conflict", func(t *testing.T) {
		k8sClient := k8sfake.NewClientset()
		store := newK8sSubstrateStateStore(k8sClient, ns)
		st := &substrateActorState{ActorID: id, ActorUID: "uid-1", ControlToken: "tok-1"}
		if _, err := store.Save(ctx, st); err != nil {
			t.Fatalf("initial Save: %v", err)
		}

		var conflicts atomic.Int32
		k8sClient.PrependReactor("update", "secrets", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			if conflicts.Add(1) <= 2 {
				return true, nil, k8serrors.NewConflict(schema.GroupResource{Resource: "secrets"}, substrateActorSecretName(id), errors.New("rv conflict"))
			}
			return false, nil, nil
		})
		st.ControlToken = "tok-2"
		if _, err := store.Save(ctx, st); err != nil {
			t.Fatalf("Save with transient conflicts failed: %v", err)
		}
		if conflicts.Load() < 3 {
			t.Errorf("expected >= 3 update attempts, got %d", conflicts.Load())
		}
		loaded, err := store.LoadByID(ctx, id)
		if err != nil || loaded == nil || loaded.ControlToken != "tok-2" {
			t.Fatalf("LoadByID after conflict retry = (%+v, %v), want tok-2", loaded, err)
		}
	})

	t.Run("refuses to overwrite or delete non-state Secret", func(t *testing.T) {
		k8sClient := k8sfake.NewClientset()
		store := newK8sSubstrateStateStore(k8sClient, ns)
		secName := substrateActorSecretName(id)
		_, err := k8sClient.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secName, Namespace: ns, UID: types.UID("foreign-uid")},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{"unrelated": []byte("keep-me")},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Save(ctx, &substrateActorState{ActorID: id, ActorUID: "uid-1", ControlToken: "tok"}); err == nil {
			t.Fatal("Save over foreign Secret = nil, want refusal")
		}
		if _, _, err := store.Delete(ctx, id, substrateDeleteOptions{}); err == nil {
			t.Fatal("Delete of foreign Secret = nil, want refusal")
		}
		if _, err := store.LoadByID(ctx, id); err == nil {
			t.Fatal("LoadByID of foreign Secret = nil, want decode error")
		}
	})

	t.Run("LoadAll skips a single corrupt Secret while loading valid siblings", func(t *testing.T) {
		k8sClient := k8sfake.NewClientset()
		store := newK8sSubstrateStateStore(k8sClient, ns)
		if _, err := store.Save(ctx, &substrateActorState{ActorID: id, ActorUID: "uid-good", ControlToken: "tok-good"}); err != nil {
			t.Fatal(err)
		}
		_, err := k8sClient.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "scion-substrate-actor-corrupt",
				Namespace: ns,
				Labels:    map[string]string{substrateStateLabelKind: substrateStateKindActor},
			},
			Type: substrateStateSecretType,
			Data: map[string][]byte{
				substrateStateKeyVersion: []byte("999"),
				substrateStateKeyActorID: []byte("scion-abcdef0123456789abcdef0123456789/proj--bad"),
			},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}

		states, err := store.LoadAll(ctx)
		if err != nil {
			t.Fatalf("LoadAll() error = %v", err)
		}
		if len(states) != 1 || states[0].ActorUID != "uid-good" {
			t.Fatalf("LoadAll() = %+v, want only uid-good", states)
		}
	})

	t.Run("encodePersistedExecSecrets filters short values and caps oversized blobs keeping small current secrets", func(t *testing.T) {
		origMax := maxPersistedExecSecretsBytes
		maxPersistedExecSecretsBytes = 256
		t.Cleanup(func() { maxPersistedExecSecretsBytes = origMax })

		secrets := map[string]string{
			"cfg_env:TINY":             "1", // below envValueRedactionFloor -> filtered
			"secret_env:API_KEY":       "sk-live-important-token-12345",
			"prior:secret_env:API_KEY": strings.Repeat("p", 120),
			"secret_file:HUGE_CERT":    strings.Repeat("x", 400),
		}
		raw, dropped, err := encodePersistedExecSecrets(secrets, maxPersistedExecSecretsBytes)
		if err != nil {
			t.Fatalf("encodePersistedExecSecrets() error = %v", err)
		}
		if dropped == 0 {
			t.Fatalf("dropped = 0, want > 0 for oversized secret_file")
		}
		if len(raw) > maxPersistedExecSecretsBytes {
			t.Fatalf("encoded length = %d, exceeds max %d", len(raw), maxPersistedExecSecretsBytes)
		}
		var decoded map[string]string
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if decoded["secret_env:API_KEY"] != "sk-live-important-token-12345" {
			t.Errorf("important current API_KEY was not preserved: %+v", decoded)
		}
		if _, hasTiny := decoded["cfg_env:TINY"]; hasTiny {
			t.Errorf("short value below redaction floor should not be persisted")
		}
		if _, hasHuge := decoded["secret_file:HUGE_CERT"]; hasHuge {
			t.Errorf("oversized blob should have been dropped to stay under budget")
		}
	})

	t.Run("listStates paginates and guards against repeated continue token and page cap", func(t *testing.T) {
		id1 := "scion-11111111111111111111111111111111/proj--a"
		id2 := "scion-11111111111111111111111111111111/proj--b"
		d1, l1, _, _, _ := encodeSubstrateActorState(&substrateActorState{ActorID: id1, ActorUID: "u1", ControlToken: "t1"})
		d2, l2, _, _, _ := encodeSubstrateActorState(&substrateActorState{ActorID: id2, ActorUID: "u2", ControlToken: "t2"})

		// Inject two-page continuation response directly.
		pageClient := k8sfake.NewClientset()
		call := 0
		pageClient.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			call++
			if call == 1 {
				return true, &corev1.SecretList{
					ListMeta: metav1.ListMeta{Continue: "page-2"},
					Items: []corev1.Secret{{
						ObjectMeta: metav1.ObjectMeta{Name: substrateActorSecretName(id1), Namespace: ns, Labels: l1},
						Type:       substrateStateSecretType,
						Data:       d1,
					}},
				}, nil
			}
			return true, &corev1.SecretList{
				Items: []corev1.Secret{{
					ObjectMeta: metav1.ObjectMeta{Name: substrateActorSecretName(id2), Namespace: ns, Labels: l2},
					Type:       substrateStateSecretType,
					Data:       d2,
				}},
			}, nil
		})
		store := newK8sSubstrateStateStore(pageClient, ns)
		states, err := store.LoadAll(ctx)
		if err != nil {
			t.Fatalf("LoadAll() paginated error = %v", err)
		}
		if len(states) != 2 {
			t.Fatalf("LoadAll() len = %d, want 2 across 2 pages", len(states))
		}

		// Repeated continue token must error.
		repeatClient := k8sfake.NewClientset()
		repeatClient.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			return true, &corev1.SecretList{ListMeta: metav1.ListMeta{Continue: "stuck"}}, nil
		})
		if _, err := newK8sSubstrateStateStore(repeatClient, ns).LoadAll(ctx); err == nil || !strings.Contains(err.Error(), "repeated continue token") {
			t.Fatalf("repeated continue token err = %v, want repeated-continue-token error", err)
		}

		// Page cap must error.
		origCap := maxSubstrateStateListPages
		maxSubstrateStateListPages = 3
		t.Cleanup(func() { maxSubstrateStateListPages = origCap })
		n := 0
		capClient := k8sfake.NewClientset()
		capClient.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, k8sruntime.Object, error) {
			n++
			return true, &corev1.SecretList{ListMeta: metav1.ListMeta{Continue: fmt.Sprintf("p-%d", n)}}, nil
		})
		if _, err := newK8sSubstrateStateStore(capClient, ns).LoadAll(ctx); err == nil || !strings.Contains(err.Error(), "exceeded") {
			t.Fatalf("page cap err = %v, want page-cap error", err)
		}
	})
}

func TestSubstrateStatePersistence_ConcurrentRunListExecDelete(t *testing.T) {
	ctx := context.Background()
	const (
		stateNS   = "scion-race-ns"
		projectID = "880e8400-e29b-41d4-a716-446655440000"
	)
	backend := newStatefulSubstrateTestBackend(t)
	sharedK8s := k8sfake.NewClientset()

	rtA := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), sharedK8s, config.V1SubstrateConfig{StateNamespace: stateNS, BootstrapAuth: config.SubstrateBootstrapAuthFirstWins})
	rtA.stateCache = newIsolatedSubstrateStateCache()
	rtB := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), sharedK8s, config.V1SubstrateConfig{StateNamespace: stateNS, BootstrapAuth: config.SubstrateBootstrapAuthFirstWins})
	rtB.stateCache = newIsolatedSubstrateStateCache()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			slug := fmt.Sprintf("race-agent-%d", i)
			agentID := fmt.Sprintf("44444444-4444-4444-8444-44444444440%d", i)
			id, err := rtA.Run(ctx, persistentRunConfig(projectID, slug, agentID, "run-1", fmt.Sprintf("race-secret-value-%04d", i)))
			if err != nil {
				t.Errorf("Run(%s): %v", slug, err)
				return
			}
			if _, err := rtB.List(ctx, map[string]string{projectkeys.LabelProjectID: projectID}); err != nil {
				t.Errorf("List(%s): %v", slug, err)
			}
			if _, err := rtB.Exec(ctx, id, []string{"ping"}); err != nil {
				t.Errorf("Exec(%s): %v", slug, err)
			}
			if _, _, err := rtB.RecordlessActors(ctx, projectID); err != nil {
				t.Errorf("RecordlessActors(%s): %v", slug, err)
			}
			if err := rtA.Delete(ctx, RunRef{ID: id}); err != nil {
				t.Errorf("Delete(%s): %v", slug, err)
			}
		}()
	}
	wg.Wait()

	remaining, err := sharedK8s.CoreV1().Secrets(stateNS).List(ctx, metav1.ListOptions{LabelSelector: substrateStateLabelKind + "=" + substrateStateKindActor})
	if err != nil {
		t.Fatalf("List remaining secrets: %v", err)
	}
	if len(remaining.Items) != 0 {
		t.Errorf("remaining Secrets after concurrent Run/Delete = %d, want 0", len(remaining.Items))
	}
}

// raceDeleteControlClient wraps statefulSubstrateTestBackend so the first
// GetActor / DeleteActor call for an ID returns NotFound (simulating a stale
// Delete racing against a concurrent recreate under the same actor name)
// before installing a live actor.
type raceDeleteControlClient struct {
	*statefulSubstrateTestBackend
	onNotFoundDelete func()
	fireOnGet        bool
	fired            atomic.Bool
}

func (c *raceDeleteControlClient) fireOnce() {
	if c.fired.CompareAndSwap(false, true) && c.onNotFoundDelete != nil {
		c.onNotFoundDelete()
	}
}

func (c *raceDeleteControlClient) GetActor(ctx context.Context, req *ateapipb.GetActorRequest, opts ...grpc.CallOption) (*ateapipb.Actor, error) {
	if !c.fired.Load() {
		if c.fireOnGet {
			c.fireOnce()
		}
		return nil, status.Error(codes.NotFound, "not found before race")
	}
	return c.statefulSubstrateTestBackend.GetActor(ctx, req, opts...)
}

func (c *raceDeleteControlClient) DeleteActor(ctx context.Context, req *ateapipb.DeleteActorRequest, opts ...grpc.CallOption) (*ateapipb.Actor, error) {
	if !c.fired.Load() {
		c.fireOnce()
		return nil, status.Error(codes.NotFound, "not found before race")
	}
	return c.statefulSubstrateTestBackend.DeleteActor(ctx, req, opts...)
}

func TestSubstrateStatePersistence_StaleNotFoundDeleteProtectsNewerIncarnation(t *testing.T) {
	t.Cleanup(WipeSubstrateAgentStateForTest())
	ctx := context.Background()
	const (
		stateNS   = "scion-stale-del-ns"
		projectID = "990e8400-e29b-41d4-a716-446655440000"
		agentID   = "55555555-5555-4555-8555-555555555555"
	)

	t.Run("stale Delete with NotFound preserves concurrently recreated actor (with or without RunID)", func(t *testing.T) {
		for _, staleRunID := range []string{"run-old", ""} {
			name := "runID=" + staleRunID
			if staleRunID == "" {
				name = "empty-runID"
			}
			t.Run(name, func(t *testing.T) {
				backend := newStatefulSubstrateTestBackend(t)
				k8sClient := k8sfake.NewClientset()
				const sharedActorName = "demo-proj--raced"
				rtCreator := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
					BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
					StateNamespace: stateNS,
				})
				rtCreator.stateCache = newIsolatedSubstrateStateCache()
				// Pin the replacement actor name to exercise same-ID replacement
				// protection (e.g. legacy actors or deterministic collisions).
				rtCreator.newActorName = func() string { return sharedActorName }

				var createdID string
				racedClient := &raceDeleteControlClient{
					statefulSubstrateTestBackend: backend,
					// When staleRunID != "", Delete returns early on GetActor
					// NotFound without calling DeleteActor; fire the concurrent
					// recreate when GetActor returns NotFound in that path.
					fireOnGet: staleRunID != "",
					onNotFoundDelete: func() {
						var err error
						createdID, err = rtCreator.Run(ctx, persistentRunConfig(projectID, "raced", agentID, "run-new", "new-incarnation-secret-12345"))
						if err != nil {
							t.Errorf("concurrent Run() failed: %v", err)
						}
					},
				}
				rtDeleter := NewSubstrateRuntimeForTest(racedClient, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
					BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
					StateNamespace: stateNS,
				})
				rtDeleter.stateCache = newIsolatedSubstrateStateCache()

				id := substrateAtespaceName(projectID) + "/" + sharedActorName
				if err := rtDeleter.Delete(ctx, RunRef{ID: id, RunID: staleRunID}); err != nil {
					t.Fatalf("stale Delete() error = %v", err)
				}
				if createdID != id {
					t.Fatalf("concurrent Run created %q, want %q", createdID, id)
				}

				// The new incarnation's persisted Secret must remain intact and Exec must work.
				store := newK8sSubstrateStateStore(k8sClient, stateNS)
				loaded, err := store.LoadByID(ctx, id)
				if err != nil || loaded == nil || loaded.ControlToken == "" {
					t.Fatalf("new incarnation Secret wiped by stale Delete: (%+v, %v)", loaded, err)
				}
				if out, err := rtDeleter.Exec(ctx, id, []string{"still-alive"}); err != nil || out != "ok:still-alive" {
					t.Fatalf("Exec on new incarnation after stale Delete = (%q, %v), want (ok:still-alive, nil)", out, err)
				}
			})
		}
	})

	t.Run("Delete cleans up orphaned Secret when actor is truly NotFound", func(t *testing.T) {
		backend := newStatefulSubstrateTestBackend(t)
		k8sClient := k8sfake.NewClientset()
		rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
			BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
			StateNamespace: stateNS,
		})
		rt.stateCache = newIsolatedSubstrateStateCache()

		id := substrateAtespaceName(projectID) + "/demo-proj--orphan"
		store := newK8sSubstrateStateStore(k8sClient, stateNS)
		if _, err := store.Save(ctx, &substrateActorState{
			ActorID:      id,
			ActorUID:     "uid-gone",
			ControlToken: "tok-gone",
			Record:       &substrateAgentRecord{Labels: map[string]string{api.LabelRunID: "run-gone"}},
		}); err != nil {
			t.Fatal(err)
		}
		if err := rt.Delete(ctx, RunRef{ID: id, RunID: "run-gone"}); err != nil {
			t.Fatalf("Delete(orphan) error = %v", err)
		}
		if loaded, err := store.LoadByID(ctx, id); err != nil || loaded != nil {
			t.Fatalf("orphan Secret after Delete = (%+v, %v), want (nil, nil)", loaded, err)
		}
	})
}

func TestSubstrateStatePersistence_RebootstrapRollbackSafety(t *testing.T) {
	t.Cleanup(WipeSubstrateAgentStateForTest())
	ctx := context.Background()
	const (
		stateNS   = "scion-rb-ns"
		projectID = "aa0e8400-e29b-41d4-a716-446655440000"
		agentID   = "66666666-6666-4666-8666-666666666666"
	)

	t.Run("ambiguous postBootstrap error after actor accepted token preserves T2", func(t *testing.T) {
		backend := newStatefulSubstrateTestBackend(t)
		k8sClient := k8sfake.NewClientset()
		rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
			BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
			StateNamespace: stateNS,
		})
		rt.stateCache = newIsolatedSubstrateStateCache()

		id, err := rt.Run(ctx, persistentRunConfig(projectID, "ambig", agentID, "run-1", "secret-v1-123456"))
		if err != nil {
			t.Fatalf("initial Run(): %v", err)
		}
		if err := rt.Suspend(ctx, RunRef{ID: id, RunID: "run-1"}); err != nil {
			t.Fatalf("Suspend(): %v", err)
		}
		origTok, _ := rt.controlTokenFor(id)

		// Actor reboots awaiting-bootstrap, accepts T2 on /bootstrap, transitions
		// to running, but the router returns 502 before relaying 200 to the broker.
		var acceptedTok atomic.Value
		var state atomic.Value
		state.Store(healthzAwaitingBootstrap)
		ambigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case substrateHealthzPath:
				_ = json.NewEncoder(w).Encode(healthzResponse{State: state.Load().(string)})
			case substrateBootstrapPath:
				var req bootstrapRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				acceptedTok.Store(req.ControlToken)
				state.Store(healthzRunning)
				http.Error(w, "bad gateway after upstream accepted", http.StatusBadGateway)
			case substrateExecPath:
				want, _ := acceptedTok.Load().(string)
				if want == "" || r.Header.Get("Authorization") != "Bearer "+want {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				_ = json.NewEncoder(w).Encode(execResponse{Stdout: "ok:t2-preserved", ExitCode: 0, StdinSupported: true})
			}
		}))
		defer ambigSrv.Close()
		rt.router = substrate.NewRouterClient(ambigSrv.URL)

		resumeCfg := persistentRunConfig(projectID, "ambig", agentID, "run-2", "secret-v2-654321")
		resumeCfg.Resume = true
		if _, err := rt.Run(ctx, resumeCfg); err == nil {
			t.Fatal("Run(resume) = nil, want 502 error")
		}

		// Persisted Secret and local cache must retain T2 (not rolled back to dead T1).
		t2, _ := acceptedTok.Load().(string)
		if t2 == "" || t2 == origTok {
			t.Fatalf("expected fresh T2 distinct from T1")
		}
		loaded, err := newK8sSubstrateStateStore(k8sClient, stateNS).LoadByID(ctx, id)
		if err != nil || loaded == nil || loaded.ControlToken != t2 {
			t.Fatalf("persisted token = %+v (err=%v), want T2 %q preserved", loaded, err, t2)
		}
		if out, err := rt.Exec(ctx, id, []string{"check"}); err != nil || out != "ok:t2-preserved" {
			t.Fatalf("Exec after ambiguous bootstrap error = (%q, %v), want (ok:t2-preserved, nil)", out, err)
		}
	})

	t.Run("definite pre-commit 422 rolls back to priorState without clobbering concurrent peer write", func(t *testing.T) {
		backend := newStatefulSubstrateTestBackend(t)
		k8sClient := k8sfake.NewClientset()
		rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
			BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
			StateNamespace: stateNS,
		})
		rt.stateCache = newIsolatedSubstrateStateCache()

		id, err := rt.Run(ctx, persistentRunConfig(projectID, "precommit", agentID, "run-1", "secret-v1-123456"))
		if err != nil {
			t.Fatalf("initial Run(): %v", err)
		}
		if err := rt.Suspend(ctx, RunRef{ID: id, RunID: "run-1"}); err != nil {
			t.Fatalf("Suspend(): %v", err)
		}
		origTok, _ := rt.controlTokenFor(id)

		// Case A: clean 422 rejection -> rolls back to origTok.
		rejectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case substrateHealthzPath:
				_ = json.NewEncoder(w).Encode(healthzResponse{State: healthzAwaitingBootstrap})
			case substrateBootstrapPath:
				http.Error(w, `{"code":"path_rejected","path":"/bad"}`, http.StatusUnprocessableEntity)
			}
		}))
		defer rejectSrv.Close()
		rt.router = substrate.NewRouterClient(rejectSrv.URL)

		resumeCfg := persistentRunConfig(projectID, "precommit", agentID, "run-2", "secret-v2-654321")
		resumeCfg.Resume = true
		if _, err := rt.Run(ctx, resumeCfg); err == nil {
			t.Fatal("Run(resume) = nil, want 422 error")
		}
		store := newK8sSubstrateStateStore(k8sClient, stateNS)
		loaded, err := store.LoadByID(ctx, id)
		if err != nil || loaded == nil || loaded.ControlToken != origTok {
			t.Fatalf("after 422 rollback: persisted = %+v (err=%v), want origTok %q", loaded, err, origTok)
		}

		// Case B: peer overwrites Secret with uid-peer while 422 is in flight ->
		// Rollback must NOT clobber uid-peer's Secret.
		peerOverwriteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case substrateHealthzPath:
				_ = json.NewEncoder(w).Encode(healthzResponse{State: healthzAwaitingBootstrap})
			case substrateBootstrapPath:
				_, _ = store.Save(ctx, &substrateActorState{
					ActorID:      id,
					ActorUID:     "uid-peer",
					ControlToken: "tok-peer",
					Record:       &substrateAgentRecord{Labels: map[string]string{api.LabelRunID: "run-peer"}},
				})
				http.Error(w, "invalid request body", http.StatusBadRequest)
			}
		}))
		defer peerOverwriteSrv.Close()
		rt.router = substrate.NewRouterClient(peerOverwriteSrv.URL)

		if _, err := rt.Run(ctx, resumeCfg); err == nil {
			t.Fatal("Run(resume) = nil, want 400 error")
		}
		loaded, err = store.LoadByID(ctx, id)
		if err != nil || loaded == nil || loaded.ActorUID != "uid-peer" || loaded.ControlToken != "tok-peer" {
			t.Fatalf("Rollback clobbered peer write: loaded = (%+v, %v), want uid-peer/tok-peer", loaded, err)
		}

		// Case C: peer deletes Secret while 400 is in flight -> Rollback must NOT resurrect it.
		if _, err := store.Save(ctx, &substrateActorState{
			ActorID:      id,
			ActorUID:     backend.actors[id].GetMetadata().GetUid(),
			ControlToken: origTok,
			Record:       &substrateAgentRecord{Labels: map[string]string{api.LabelAgentID: agentID, api.LabelRunID: "run-1"}},
		}); err != nil {
			t.Fatal(err)
		}
		peerDeleteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case substrateHealthzPath:
				_ = json.NewEncoder(w).Encode(healthzResponse{State: healthzAwaitingBootstrap})
			case substrateBootstrapPath:
				_ = k8sClient.CoreV1().Secrets(stateNS).Delete(ctx, substrateActorSecretName(id), metav1.DeleteOptions{})
				http.Error(w, "invalid request body", http.StatusBadRequest)
			}
		}))
		defer peerDeleteSrv.Close()
		rt.router = substrate.NewRouterClient(peerDeleteSrv.URL)

		if _, err := rt.Run(ctx, resumeCfg); err == nil {
			t.Fatal("Run(resume) = nil, want 400 error")
		}
		if loaded, err := store.LoadByID(ctx, id); err != nil || loaded != nil {
			t.Fatalf("Rollback resurrected deleted Secret: loaded = (%+v, %v), want (nil, nil)", loaded, err)
		}
	})
}

func TestSubstrateStatePersistence_StagedSecretsSurviveConcurrentStoreSync(t *testing.T) {
	ctx := context.Background()
	const (
		stateNS   = "scion-staged-ns"
		projectID = "bb0e8400-e29b-41d4-a716-446655440000"
		agentID   = "77777777-7777-4777-8777-777777777777"
	)
	backend := newStatefulSubstrateTestBackend(t)
	k8sClient := k8sfake.NewClientset()
	rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
		BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		StateNamespace: stateNS,
	})
	rt.stateCache = newIsolatedSubstrateStateCache()

	const (
		initialSecret = "initial-secret-11111111"
		stagedSecret  = "staged-fresh-secret-22222222"
	)
	id, err := rt.Run(ctx, persistentRunConfig(projectID, "staged", agentID, "run-1", initialSecret))
	if err != nil {
		t.Fatalf("Run(): %v", err)
	}

	unstage := rt.stageExecSecrets(id, map[string]string{"hub_token:fresh": stagedSecret})

	// Concurrent List() and refreshStateByID() reload the pre-update Secret
	// from K8s; neither may wipe the staged overlay.
	if _, err := rt.List(ctx, nil); err != nil {
		t.Fatalf("List(): %v", err)
	}
	if err := rt.refreshStateByID(ctx, id); err != nil {
		t.Fatalf("refreshStateByID(): %v", err)
	}

	secs, ok := rt.execSecretsFor(id)
	if !ok {
		t.Fatal("execSecretsFor() returned false while staged overlay active")
	}
	redacted := redactEnvValues("leak "+initialSecret+" and "+stagedSecret, secs)
	if strings.Contains(redacted, initialSecret) || strings.Contains(redacted, stagedSecret) {
		t.Fatalf("staged secret lost across concurrent store sync: %q", redacted)
	}

	unstage()
	secsAfter, _ := rt.execSecretsFor(id)
	if strings.Contains(redactEnvValues(stagedSecret, secsAfter), "[value of") {
		t.Errorf("staged secret remained after unstage()")
	}
	if !strings.Contains(redactEnvValues(initialSecret, secsAfter), "[value of") {
		t.Errorf("unstage() clobbered base execSecrets")
	}
}

func TestSubstrateStateCache_CoherenceEdgeCases(t *testing.T) {
	const (
		storeKey = "k8s:test-ns"
		id       = "scion-11111111111111111111111111111111/proj--coh"
	)

	t.Run("deleteLocalState UID mismatch does not strip entryGen or block live incarnation", func(t *testing.T) {
		cache := newIsolatedSubstrateStateCache()
		readGen := cache.beginStoreRead()
		defer cache.endStoreRead()

		cache.recordLocalState(&substrateActorState{
			ActorID:      id,
			ActorUID:     "uid-2",
			ControlToken: "tok-2",
			Record:       &substrateAgentRecord{Labels: map[string]string{"scion.name": "coh"}},
		}, storeKey)

		// Stale delete targeting uid-1 must leave uid-2 intact AND preserve its entryGen.
		cache.deleteLocalState(id, "uid-1")

		// Older store read carrying uid-1 must still be ignored because uid-2's entryGen > readGen.
		cache.applyLoadedStates(storeKey, "", readGen, []*substrateActorState{{
			ActorID:      id,
			ActorUID:     "uid-1",
			ControlToken: "tok-1",
			Record:       &substrateAgentRecord{Labels: map[string]string{"scion.name": "coh"}},
		}})

		snap := cache.snapshotState(id, "")
		if snap == nil || snap.ActorUID != "uid-2" || snap.ControlToken != "tok-2" {
			t.Fatalf("cache after UID-mismatched delete + stale read = %+v, want uid-2/tok-2", snap)
		}
	})

	t.Run("out-of-order concurrent store reads never regress token or resurrect deleted entry", func(t *testing.T) {
		cache := newIsolatedSubstrateStateCache()
		// Slow Reader 1 starts first (readGen=1) and observes old state T1.
		g1 := cache.beginStoreRead()
		// Fast Reader 2 starts second (readGen=2), observes newer state T2, and applies first.
		g2 := cache.beginStoreRead()
		cache.applyLoadedStateByID(storeKey, id, g2, &substrateActorState{
			ActorID:      id,
			ActorUID:     "uid-1",
			ControlToken: "tok-2",
			Record:       &substrateAgentRecord{Labels: map[string]string{"scion.name": "coh"}},
		})
		cache.endStoreRead()

		// Slow Reader 1 now applies stale T1 -> must be ignored.
		cache.applyLoadedStates(storeKey, "", g1, []*substrateActorState{{
			ActorID:      id,
			ActorUID:     "uid-1",
			ControlToken: "tok-1",
			Record:       &substrateAgentRecord{Labels: map[string]string{"scion.name": "coh"}},
		}})
		cache.endStoreRead()

		if snap := cache.snapshotState(id, ""); snap == nil || snap.ControlToken != "tok-2" {
			t.Fatalf("slow reader regressed token: %+v, want tok-2", snap)
		}

		// Now test deletion: Slow Reader 3 (g3) reads [id], Fast Reader 4 (g4) reads [] and evicts id.
		g3 := cache.beginStoreRead()
		g4 := cache.beginStoreRead()
		cache.applyLoadedStates(storeKey, "", g4, nil)
		cache.endStoreRead()
		cache.applyLoadedStates(storeKey, "", g3, []*substrateActorState{{
			ActorID:      id,
			ActorUID:     "uid-1",
			ControlToken: "tok-2",
			Record:       &substrateAgentRecord{Labels: map[string]string{"scion.name": "coh"}},
		}})
		cache.endStoreRead()

		if snap := cache.snapshotState(id, ""); snap != nil {
			t.Fatalf("slow reader resurrected deleted entry: %+v, want nil", snap)
		}
	})

	t.Run("upsertIntoStateView clears stale actorIDToUID and agentRecords when Record is nil", func(t *testing.T) {
		cache := newIsolatedSubstrateStateCache()
		cache.recordLocalState(&substrateActorState{
			ActorID:      id,
			ActorUID:     "uid-1",
			ControlToken: "tok-1",
			Record:       &substrateAgentRecord{Labels: map[string]string{"scion.name": "coh"}},
		}, storeKey)
		cache.recordLocalState(&substrateActorState{
			ActorID:      id,
			ActorUID:     "uid-1",
			ControlToken: "tok-1",
			Record:       nil,
		}, storeKey)

		cache.withLock(func(v *substrateStateView) {
			if got := v.actorIDToUID[id]; got != "" {
				t.Errorf("actorIDToUID[%q] = %q, want empty when Record is nil", id, got)
			}
			if got := v.agentRecords["uid-1"]; got != nil {
				t.Errorf("agentRecords[uid-1] = %+v, want nil when Record is nil", got)
			}
		})
	})
}

func TestSubstrateStatePersistence_CrossReplicaTruncationRedactionAndCanceledCtx(t *testing.T) {
	t.Cleanup(WipeSubstrateAgentStateForTest())
	ctx := context.Background()
	const (
		stateNS   = "scion-trunc-ns"
		projectID = "cc0e8400-e29b-41d4-a716-446655440000"
		agentID   = "88888888-8888-4888-8888-888888888888"
		secret1   = "initial-secret-alpha-11111111"
		secret2   = "rotated-secret-omega-99999999"
	)
	backend := newStatefulSubstrateTestBackend(t)
	sharedK8s := k8sfake.NewClientset()

	replicaA := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), sharedK8s, config.V1SubstrateConfig{StateNamespace: stateNS, BootstrapAuth: config.SubstrateBootstrapAuthFirstWins})
	replicaA.stateCache = newIsolatedSubstrateStateCache()
	replicaB := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), sharedK8s, config.V1SubstrateConfig{StateNamespace: stateNS, BootstrapAuth: config.SubstrateBootstrapAuthFirstWins})
	replicaB.stateCache = newIsolatedSubstrateStateCache()

	id, err := replicaA.Run(ctx, persistentRunConfig(projectID, "trunc", agentID, "run-1", secret1))
	if err != nil {
		t.Fatalf("replicaA.Run(): %v", err)
	}
	// Warm Replica B's local cache with token + secret1.
	if _, err := replicaB.Exec(ctx, id, []string{"warm"}); err != nil {
		t.Fatalf("replicaB warm Exec(): %v", err)
	}

	// Replica A performs a memory-restored resume (same control_token!), rotating to secret2.
	if err := replicaA.Suspend(ctx, RunRef{ID: id, RunID: "run-1"}); err != nil {
		t.Fatalf("Suspend(): %v", err)
	}
	resumeCfg := persistentRunConfig(projectID, "trunc", agentID, "run-2", secret2)
	resumeCfg.Resume = true
	if _, err := replicaA.Run(ctx, resumeCfg); err != nil {
		t.Fatalf("replicaA.Run(resume): %v", err)
	}

	// Place secret2 right across the 4096-byte truncation boundary in stderr!
	prefix := strings.Repeat("A", maxEmbeddedErrorBytes-10)
	backend.mu.Lock()
	backend.execFailStderr = prefix + secret2 + strings.Repeat("Z", 100)
	backend.mu.Unlock()

	// Replica B's local cache only has secret1; doExec's pre-truncation redactor
	// must fetch secret2 from K8s BEFORE truncateForError slices stderr.
	_, err = replicaB.Exec(ctx, id, []string{"fail-straddle"})
	if err == nil {
		t.Fatal("replicaB.Exec() = nil, want exit error")
	}
	if strings.Contains(err.Error(), secret2[:12]) || strings.Contains(err.Error(), secret2) {
		t.Fatalf("truncated prefix of rotated secret2 leaked across replicas: %v", err)
	}

	// Even with an already-canceled ctx, execSecretsForErrorRedaction must still
	// load secret2 from K8s using a detached timeout.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	redacted := replicaB.newExecCallRedactor(canceledCtx, id).redactErr(errors.New("err " + secret2))
	if strings.Contains(redacted.Error(), secret2) {
		t.Fatalf("canceled ctx skipped store redaction: %v", redacted)
	}
}

func TestEncodePersistedExecSecrets_DeduplicatesAndHonorsTotalBudget(t *testing.T) {
	dupVal := strings.Repeat("s", 100)
	secrets := map[string]string{
		"cfg_env:DUP_A":       dupVal,
		"harness_env:DUP_B":   dupVal,
		"prior:cfg_env:DUP_C": dupVal,
		"secret_env:UNIQUE":   "unique-secret-value-12345",
	}
	raw, dropped, err := encodePersistedExecSecrets(secrets, 512)
	if err != nil {
		t.Fatalf("encodePersistedExecSecrets(): %v", err)
	}
	if dropped != 0 {
		t.Fatalf("dropped = %d, want 0 (duplicates deduplicated, not dropped)", dropped)
	}
	var decoded map[string]string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 2 {
		t.Fatalf("deduplicated len = %d, want 2: %+v", len(decoded), decoded)
	}
	if decoded["cfg_env:DUP_A"] != dupVal {
		t.Errorf("expected canonical non-prior key cfg_env:DUP_A to win dedup, got %+v", decoded)
	}

	// Verify total Secret budget clamps exec_secrets.json when record.json is large.
	origTotal := maxPersistedSecretTotalBytes
	maxPersistedSecretTotalBytes = 400
	t.Cleanup(func() { maxPersistedSecretTotalBytes = origTotal })
	data, _, droppedTotal, _, err := encodeSubstrateActorState(&substrateActorState{
		ActorID:      "scion-11111111111111111111111111111111/proj--bigrec",
		ActorUID:     "uid-bigrec",
		ControlToken: "tok-bigrec",
		Record: &substrateAgentRecord{
			Labels: map[string]string{"big": strings.Repeat("r", 300)},
		},
		ExecSecrets: map[string]string{
			"secret_env:TOO_BIG_FOR_REMAINING": strings.Repeat("k", 200),
		},
	})
	if err != nil {
		t.Fatalf("encodeSubstrateActorState(): %v", err)
	}
	if droppedTotal == 0 {
		t.Fatalf("expected oversized exec secret to be dropped under total Secret budget")
	}
	if _, ok := data[substrateStateKeyExecSecrets]; ok {
		t.Fatalf("expected exec_secrets.json omitted when remaining total budget is exhausted")
	}
}

func TestNewSubstrateRuntime_StateValidationVsStartupFailure(t *testing.T) {
	resetSubstrateRuntimeRegistryForTest(t)

	// Invalid state_namespace is a deterministic config error -> ErrSubstrateProfileInvalid.
	_, err := NewSubstrateRuntime(&config.V1SubstrateConfig{
		APIEndpoint:    "api.ate-system.svc:443",
		RouterEndpoint: "https://atenet-router.ate-system.svc",
		StateNamespace: "BAD_NS",
	})
	if !errors.Is(err, ErrSubstrateProfileInvalid) {
		t.Fatalf("invalid state_namespace err = %v, want ErrSubstrateProfileInvalid", err)
	}

	// Startup Secrets RBAC / API failure in builder is untagged (degraded /readyz=503).
	origBuilder := substrateRuntimeBuilder
	substrateRuntimeBuilder = func(sc config.V1SubstrateConfig) (*SubstrateRuntime, error) {
		return nil, fmt.Errorf("substrate: load persisted actor state from namespace %q: forbidden", sc.StateNamespace)
	}
	t.Cleanup(func() { substrateRuntimeBuilder = origBuilder })

	_, err = NewSubstrateRuntime(&config.V1SubstrateConfig{
		APIEndpoint:    "api.ate-system.svc:443",
		RouterEndpoint: "https://atenet-router.ate-system.svc",
		StateNamespace: "scion-valid-ns",
	})
	if err == nil {
		t.Fatal("expected builder startup error, got nil")
	}
	if errors.Is(err, ErrSubstrateProfileInvalid) {
		t.Fatalf("startup Secrets RBAC error must NOT wrap ErrSubstrateProfileInvalid: %v", err)
	}
}

func TestSubstrateStatePersistence_CrossReplicaUUIDResumeAndRunIDDelete(t *testing.T) {
	t.Cleanup(WipeSubstrateAgentStateForTest())
	ctx := context.Background()
	const (
		stateNS   = "scion-uuid-ha-ns"
		projectID = "bb0e8400-e29b-41d4-a716-446655440000"
		agentID   = "77777777-7777-4777-8777-777777777777"
	)

	backend := newStatefulSubstrateTestBackend(t)
	sharedK8s := k8sfake.NewClientset()

	rtA := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), sharedK8s, config.V1SubstrateConfig{
		BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		StateNamespace: stateNS,
	})
	rtA.stateCache = newIsolatedSubstrateStateCache()

	rtB := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), sharedK8s, config.V1SubstrateConfig{
		BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
		StateNamespace: stateNS,
	})
	rtB.stateCache = newIsolatedSubstrateStateCache()

	// Replica A creates a UUID-named actor for run-1.
	cfg1 := persistentRunConfig(projectID, "uuid-ha", agentID, "run-1", "uuid-ha-secret-11111")
	id1, err := rtA.Run(ctx, cfg1)
	if err != nil {
		t.Fatalf("rtA.Run(run-1): %v", err)
	}
	_, actorName, err := splitSubstrateID(id1)
	if err != nil || !strings.HasPrefix(actorName, substrateActorNamePrefix) {
		t.Fatalf("expected UUID-prefixed actor name, got %q (err=%v)", id1, err)
	}

	// Replica B (cold isolated cache) refuses a duplicate fresh Run for the same slug.
	if _, err := rtB.Run(ctx, persistentRunConfig(projectID, "uuid-ha", agentID, "run-dup", "dup-secret-11111")); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("rtB.Run(fresh duplicate across replica) = %v, want already in use", err)
	}

	// Replica B suspends and resumes the UUID-named actor in place across replicas.
	if err := rtB.Suspend(ctx, RunRef{ID: id1, RunID: "run-1"}); err != nil {
		t.Fatalf("rtB.Suspend(run-1): %v", err)
	}
	cfg2 := persistentRunConfig(projectID, "uuid-ha", agentID, "run-2", "uuid-ha-secret-22222")
	cfg2.Resume = true
	resumedID, err := rtB.Run(ctx, cfg2)
	if err != nil {
		t.Fatalf("rtB.Run(Resume=true, run-2): %v", err)
	}
	if resumedID != id1 {
		t.Fatalf("resumedID = %q, want %q", resumedID, id1)
	}

	// Replica A still has stale run-1 in its local cache; Delete(run-1) must
	// refresh from the shared Secret store and return ErrRunMismatch without
	// deleting the actor or its persisted Secret.
	if err := rtA.Delete(ctx, RunRef{ID: id1, RunID: "run-1"}); !errors.Is(err, ErrRunMismatch) {
		t.Fatalf("rtA.Delete(stale run-1 after cross-replica resume to run-2) = %v, want ErrRunMismatch", err)
	}
	store := newK8sSubstrateStateStore(sharedK8s, stateNS)
	loaded, err := store.LoadByID(ctx, id1)
	if err != nil || loaded == nil || loaded.Record == nil || loaded.Record.Labels[api.LabelRunID] != "run-2" {
		t.Fatalf("persisted Secret after stale cross-replica Delete = (%+v, %v), want run-2 intact", loaded, err)
	}

	// Replica A deleting with the current run-2 succeeds and removes the Secret.
	if err := rtA.Delete(ctx, RunRef{ID: id1, RunID: "run-2"}); err != nil {
		t.Fatalf("rtA.Delete(run-2): %v", err)
	}
	if loaded, err := store.LoadByID(ctx, id1); err != nil || loaded != nil {
		t.Fatalf("persisted Secret after run-2 Delete = (%+v, %v), want (nil, nil)", loaded, err)
	}
}

func TestSubstrateStatePersistence_ActorJWTRebootstrapUnauthorizedRollsBack(t *testing.T) {
	t.Cleanup(WipeSubstrateAgentStateForTest())
	ctx := context.Background()
	const (
		stateNS   = "scion-jwt-rollback-ns"
		projectID = "cc0e8400-e29b-41d4-a716-446655440000"
		agentID   = "88888888-8888-4888-8888-888888888888"
		issuer    = "https://idp.ate-system.svc"
	)

	auth, err := newTestActorJWTAuthority(issuer, "kid-active")
	if err != nil {
		t.Fatalf("newTestActorJWTAuthority: %v", err)
	}

	backend := newStatefulSubstrateTestBackend(t)
	var lastMintedJWT string
	backend.mintActorJWT = func(req *ateapipb.MintActorJwtRequest) (*ateapipb.MintActorJwtResponse, error) {
		ref := req.GetActor()
		key := ref.GetAtespace() + "/" + ref.GetName()
		backend.mu.Lock()
		var uid string
		if a := backend.actors[key]; a != nil {
			uid = a.GetMetadata().GetUid()
		}
		backend.mu.Unlock()
		tok, merr := auth.mint(ref.GetAtespace(), ref.GetName(), uid, req.GetAudiences(), req.GetExpirationSeconds())
		if merr != nil {
			return nil, merr
		}
		backend.mu.Lock()
		lastMintedJWT = tok
		backend.mu.Unlock()
		return &ateapipb.MintActorJwtResponse{ActorJwt: tok}, nil
	}

	k8sClient := k8sfake.NewClientset()
	rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), k8sClient, config.V1SubstrateConfig{
		APIEndpoint:    "api.ate-system.svc:443",
		RouterEndpoint: "https://atenet-router.ate-system.svc",
		StateNamespace: stateNS,
		// Empty BootstrapAuth defaults to actor_jwt.
	})
	rt.stateCache = newIsolatedSubstrateStateCache()
	rt.SetActorJWKSProviderForTest(auth.provider)

	// 1. Fresh Run under default actor_jwt persists the actor state Secret.
	id, err := rt.Run(ctx, persistentRunConfig(projectID, "jwt-rb", agentID, "run-1", "jwt-rb-secret-11111"))
	if err != nil {
		t.Fatalf("Run(actor_jwt): %v", err)
	}
	store := newK8sSubstrateStateStore(k8sClient, stateNS)
	initialState, err := store.LoadByID(ctx, id)
	if err != nil || initialState == nil || initialState.ControlToken == "" {
		t.Fatalf("initial persisted state = (%+v, %v), want non-nil with control token", initialState, err)
	}

	// 2. Suspend, then simulate volume-only resume where control server rejects
	// POST /scion/v1/bootstrap with 401 (e.g. rotated signing key retired from
	// the original template) and echoes the JWT in the response body.
	if err := rt.Suspend(ctx, RunRef{ID: id, RunID: "run-1"}); err != nil {
		t.Fatalf("Suspend(): %v", err)
	}
	backend.mu.Lock()
	backend.healthzState[id] = healthzAwaitingBootstrap
	backend.bootstrapFailStatus = http.StatusUnauthorized
	backend.bootstrapFailBody = "invalid signature for bearer"
	backend.mu.Unlock()

	resumeCfg := persistentRunConfig(projectID, "jwt-rb", agentID, "run-2", "jwt-rb-secret-22222")
	resumeCfg.Resume = true
	_, err = rt.Run(ctx, resumeCfg)
	if err == nil {
		t.Fatal("Run(Resume=true) under 401 rejection = nil, want error")
	}
	if !strings.Contains(err.Error(), "rejected (401)") || !strings.Contains(err.Error(), "signing keys rotated") {
		t.Fatalf("Run(Resume=true) 401 error = %v, want actionable key-rotation 401 diagnostic", err)
	}
	backend.mu.Lock()
	minted := lastMintedJWT
	backend.mu.Unlock()
	if minted != "" && strings.Contains(err.Error(), minted) {
		t.Fatalf("401 error leaked minted actor JWT: %v", err)
	}

	// 3. The persisted Secret and local cache must have rolled back cleanly to
	// initialState (run-1 and original control token), NOT left overwritten with
	// the rejected run-2 state.
	afterState, err := store.LoadByID(ctx, id)
	if err != nil || afterState == nil {
		t.Fatalf("persisted state after 401 rollback = (%+v, %v), want rolled-back state", afterState, err)
	}
	if afterState.ControlToken != initialState.ControlToken {
		t.Errorf("persisted ControlToken after 401 rollback = %q, want original %q", afterState.ControlToken, initialState.ControlToken)
	}
	if afterState.Record == nil || afterState.Record.Labels[api.LabelRunID] != "run-1" {
		t.Errorf("persisted Record run_id after 401 rollback = %+v, want run-1", afterState.Record)
	}
	if gotTok, ok := rt.controlTokenFor(id); !ok || gotTok != initialState.ControlToken {
		t.Errorf("cached control token after 401 rollback = (%q, %v), want (%q, true)", gotTok, ok, initialState.ControlToken)
	}
}

func TestSubstrateStatePersistence_LogsAndPTYRestartHAAndRotation(t *testing.T) {
	t.Cleanup(WipeSubstrateAgentStateForTest())
	ctx := context.Background()
	const (
		stateNS   = "scion-logs-pty-ha-ns"
		projectID = "dd0e8400-e29b-41d4-a716-446655440000"
		agentID   = "99999999-9999-4999-8999-999999999999"
		secret1   = "logs-pty-secret-initial-11111"
		secret2   = "logs-pty-secret-rotated-22222"
		secret3   = "logs-pty-secret-rotated-33333"
	)

	backend := newStatefulSubstrateTestBackend(t)
	sharedK8s := k8sfake.NewClientset()

	newReplica := func() *SubstrateRuntime {
		rt := NewSubstrateRuntimeForTest(backend, substrate.NewRouterClient(backend.srv.URL), sharedK8s, config.V1SubstrateConfig{
			BootstrapAuth:  config.SubstrateBootstrapAuthFirstWins,
			StateNamespace: stateNS,
		})
		rt.stateCache = newIsolatedSubstrateStateCache()
		return rt
	}

	rtA := newReplica()
	id, err := rtA.Run(ctx, persistentRunConfig(projectID, "logs-pty-agent", agentID, "run-1", secret1))
	if err != nil {
		t.Fatalf("rtA.Run(): %v", err)
	}

	// Replica B starts cold (simulating broker restart or peer HA replica) with
	// zero in-memory cache: GetLogsTail and DialPTY both recover via persisted
	// Secret state and never touch pods/log.
	rtB := newReplica()
	sharedK8s.ClearActions()

	logs, err := rtB.GetLogsTail(ctx, id, 10)
	if err != nil {
		t.Fatalf("cold rtB.GetLogsTail(): %v", err)
	}
	if !strings.Contains(logs, "lines=10") {
		t.Errorf("cold rtB.GetLogsTail() = %q, want lines=10", logs)
	}
	for _, act := range sharedK8s.Actions() {
		if act.GetResource().Resource != "secrets" {
			t.Errorf("cold GetLogsTail() touched unexpected k8s resource %q", act.GetResource().Resource)
		}
	}

	// Cold replica C exercises DialPTY directly from persisted state without
	// prior GetLogs/Exec cache warming.
	rtC := newReplica()
	streamC, err := rtC.DialPTY(ctx, id, 100, 30)
	if err != nil {
		t.Fatalf("cold rtC.DialPTY(): %v", err)
	}
	if _, err := streamC.Write([]byte("hello")); err != nil {
		t.Fatalf("streamC.Write(): %v", err)
	}
	buf := make([]byte, 32)
	n, err := streamC.Read(buf)
	if err != nil || string(buf[:n]) != "pty:hello" {
		t.Fatalf("streamC.Read() = (%q, %v), want (pty:hello, nil)", string(buf[:n]), err)
	}
	_ = streamC.Close()

	// Helper to rotate the actor's control token via Replica A volume-only resume.
	rotateOnReplicaA := func(runID, secretVal string) string {
		t.Helper()
		if err := rtA.Suspend(ctx, RunRef{ID: id}); err != nil {
			t.Fatalf("rtA.Suspend(%s): %v", runID, err)
		}
		backend.mu.Lock()
		backend.healthzState[id] = healthzAwaitingBootstrap
		backend.mu.Unlock()
		resumeCfg := persistentRunConfig(projectID, "logs-pty-agent", agentID, runID, secretVal)
		// Also pass an unpinned tag to verify buildActorState preserves the
		// persisted digest-pinned image across volume-only re-bootstrap.
		resumeCfg.Image = "gcr.io/example/scion-agent:latest"
		resumeCfg.Resume = true
		if _, err := rtA.Run(ctx, resumeCfg); err != nil {
			t.Fatalf("rtA.Run(Resume=%s): %v", runID, err)
		}
		backend.mu.Lock()
		tok := backend.bootstrapped[id]
		backend.mu.Unlock()
		return tok
	}

	// Rotate once on Replica A: Replica B holds stale token-1 in memory, so
	// GetLogsTail hits 401, reloads token-2 from Secret, and succeeds on retry.
	tok2 := rotateOnReplicaA("run-2", secret2)
	store := newK8sSubstrateStateStore(sharedK8s, stateNS)
	loaded2, err := store.LoadByID(ctx, id)
	if err != nil || loaded2 == nil || loaded2.Record == nil || !substrate.IsValidDigestPinnedImage(loaded2.Record.Image) {
		t.Fatalf("persisted Record.Image after tagged re-bootstrap = %+v, want preserved digest-pinned image", loaded2)
	}

	backend.mu.Lock()
	logsBefore := backend.logsCalls
	backend.mu.Unlock()
	logs2, err := rtB.GetLogsTail(ctx, id, 5)
	if err != nil {
		t.Fatalf("rtB.GetLogsTail() after cross-replica token rotation: %v", err)
	}
	if !strings.Contains(logs2, "lines=5") {
		t.Errorf("rtB.GetLogsTail() after rotation = %q, want lines=5", logs2)
	}
	backend.mu.Lock()
	logsDelta := backend.logsCalls - logsBefore
	backend.mu.Unlock()
	if logsDelta != 2 {
		t.Errorf("GetLogsTail() made %d router calls across 401 rotation, want 2 (stale 401 + refreshed retry)", logsDelta)
	}

	// Rotate again on Replica A: Replica C still holds stale token-1, so
	// DialPTY hits 401, reloads token-3 from Secret, and succeeds on retry.
	tok3 := rotateOnReplicaA("run-3", secret3)
	if tok3 == "" || tok3 == tok2 {
		t.Fatalf("expected distinct rotated control token, got %q (prev %q)", tok3, tok2)
	}
	backend.mu.Lock()
	ptyBefore := backend.ptyCalls
	backend.mu.Unlock()
	streamRot, err := rtC.DialPTY(ctx, id, 120, 40)
	if err != nil {
		t.Fatalf("rtC.DialPTY() after cross-replica token rotation: %v", err)
	}
	if _, err := streamRot.Write([]byte("ping")); err != nil {
		t.Fatalf("streamRot.Write(): %v", err)
	}
	n, err = streamRot.Read(buf)
	if err != nil || string(buf[:n]) != "pty:ping" {
		t.Fatalf("streamRot.Read() = (%q, %v), want (pty:ping, nil)", string(buf[:n]), err)
	}
	_ = streamRot.Close()
	backend.mu.Lock()
	ptyDelta := backend.ptyCalls - ptyBefore
	backend.mu.Unlock()
	if ptyDelta != 2 {
		t.Errorf("DialPTY() made %d router calls across 401 rotation, want 2 (stale 401 + refreshed retry)", ptyDelta)
	}

	// Error redaction across HA: Replica B (which has NOT cached secret3 or tok3
	// yet until load/retry) fails on 500 from both /logs and /pty when error
	// bodies echo both secret3 and tok3 — neither may leak.
	backend.mu.Lock()
	backend.logsFailStatus = http.StatusInternalServerError
	backend.logsFailBody = "logs boom secret=" + secret3 + " bearer=" + tok3
	backend.ptyFailStatus = http.StatusInternalServerError
	backend.ptyFailBody = "pty boom secret=" + secret3 + " bearer=" + tok3
	backend.mu.Unlock()

	_, logsErr := rtB.GetLogs(ctx, id)
	if logsErr == nil {
		t.Fatal("GetLogs() under 500 = nil, want error")
	}
	if strings.Contains(logsErr.Error(), secret3) || strings.Contains(logsErr.Error(), tok3) {
		t.Errorf("GetLogs() 500 error leaked rotated secret or control token: %v", logsErr)
	}

	_, ptyErr := rtB.DialPTY(ctx, id, 80, 24)
	if ptyErr == nil {
		t.Fatal("DialPTY() under 500 = nil, want error")
	}
	if strings.Contains(ptyErr.Error(), secret3) || strings.Contains(ptyErr.Error(), tok3) {
		t.Errorf("DialPTY() 500 error leaked rotated secret or control token: %v", ptyErr)
	}
}
