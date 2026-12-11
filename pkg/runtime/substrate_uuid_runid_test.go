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
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// statefulWireControl backs a wireRecorder with an in-memory actor map
// assigning unique server-side UIDs per CreateActor call, so tests can
// exercise multi-actor lifecycles (delete + immediate recreate, suspend +
// resume, duplicate rejection, stale RunID deletes, and UID precondition
// races) against the real generated ateapipb.ControlClient stubs.
type statefulWireControl struct {
	w        *wireRecorder
	mu       sync.Mutex
	actors   map[string]*ateapipb.Actor        // key: "<atespace>/<name>"
	policies map[string]*ateapipb.EgressPolicy // key: "<atespace>/<name>"
	nextID   int
	// leaveDeletingOnDelete, when true, transitions actors to
	// ACTOR_STATE_DELETING on DeleteActor instead of removing them
	// immediately, matching real Substrate fire-and-forget delete behavior.
	leaveDeletingOnDelete bool
}

func newStatefulWireControl() *statefulWireControl {
	w := newWireRecorder()
	s := &statefulWireControl{
		w:        w,
		actors:   make(map[string]*ateapipb.Actor),
		policies: make(map[string]*ateapipb.EgressPolicy),
	}
	w.replies["CreateActorEgressPolicy"] = func(req proto.Message) (proto.Message, error) {
		in := req.(*ateapipb.CreateActorEgressPolicyRequest)
		ref := in.GetActor()
		key := ref.GetAtespace() + "/" + ref.GetName()
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, exists := s.policies[key]; exists {
			return nil, status.Error(codes.AlreadyExists, "egress policy already exists")
		}
		s.nextID++
		ep := proto.Clone(in.GetEgressPolicy()).(*ateapipb.EgressPolicy)
		if ep.Metadata == nil {
			ep.Metadata = &ateapipb.ResourceMetadata{}
		}
		ep.Metadata.Uid = fmt.Sprintf("egress-0000-4000-8000-%012d", s.nextID)
		ep.Metadata.Version = 1
		s.policies[key] = ep
		return proto.Clone(ep).(*ateapipb.EgressPolicy), nil
	}
	w.replies["GetActorEgressPolicy"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorEgressPolicyRequest).GetActor()
		key := ref.GetAtespace() + "/" + ref.GetName()
		s.mu.Lock()
		defer s.mu.Unlock()
		ep, ok := s.policies[key]
		if !ok {
			return nil, status.Error(codes.NotFound, "egress policy not found")
		}
		return proto.Clone(ep).(*ateapipb.EgressPolicy), nil
	}
	w.replies["DeleteActorEgressPolicy"] = func(req proto.Message) (proto.Message, error) {
		in := req.(*ateapipb.DeleteActorEgressPolicyRequest)
		ref := in.GetActor()
		key := ref.GetAtespace() + "/" + ref.GetName()
		s.mu.Lock()
		defer s.mu.Unlock()
		ep, ok := s.policies[key]
		if !ok {
			return nil, status.Error(codes.NotFound, "egress policy not found")
		}
		if wantUID := in.GetOptions().GetUid(); wantUID != "" && ep.GetMetadata().GetUid() != wantUID {
			return nil, status.Errorf(codes.FailedPrecondition, "policy uid mismatch: got %s, want %s", ep.GetMetadata().GetUid(), wantUID)
		}
		out := proto.Clone(ep).(*ateapipb.EgressPolicy)
		delete(s.policies, key)
		return out, nil
	}
	w.replies["CreateActor"] = func(req proto.Message) (proto.Message, error) {
		in := req.(*ateapipb.CreateActorRequest).GetActor()
		atespace := in.GetMetadata().GetAtespace()
		name := in.GetMetadata().GetName()
		key := atespace + "/" + name
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, exists := s.actors[key]; exists {
			return nil, status.Error(codes.AlreadyExists, "actor already exists")
		}
		s.nextID++
		uid := fmt.Sprintf("00000000-0000-4000-8000-%012d", s.nextID)
		actor := &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{
				Atespace: atespace,
				Name:     name,
				Uid:      uid,
				Version:  1,
			},
			ActorTemplate: proto.Clone(in.GetActorTemplate()).(*ateapipb.ObjectRef),
			Status:        &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
		}
		s.actors[key] = actor
		return proto.Clone(actor).(*ateapipb.Actor), nil
	}
	w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.GetActorRequest).GetActor()
		key := ref.GetAtespace() + "/" + ref.GetName()
		s.mu.Lock()
		defer s.mu.Unlock()
		a, ok := s.actors[key]
		if !ok {
			return nil, status.Error(codes.NotFound, "actor not found")
		}
		return proto.Clone(a).(*ateapipb.Actor), nil
	}
	w.replies["ResumeActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.ResumeActorRequest).GetActor()
		key := ref.GetAtespace() + "/" + ref.GetName()
		s.mu.Lock()
		defer s.mu.Unlock()
		a, ok := s.actors[key]
		if !ok {
			return nil, status.Error(codes.NotFound, "actor not found")
		}
		a.Status.State = ateapipb.ActorState_ACTOR_STATE_RUNNING
		a.Metadata.Version++
		return &ateapipb.ResumeActorResponse{
			Actor:   proto.Clone(a).(*ateapipb.Actor),
			Resumed: true,
		}, nil
	}
	w.replies["SuspendActor"] = func(req proto.Message) (proto.Message, error) {
		ref := req.(*ateapipb.SuspendActorRequest).GetActor()
		key := ref.GetAtespace() + "/" + ref.GetName()
		s.mu.Lock()
		defer s.mu.Unlock()
		a, ok := s.actors[key]
		if !ok {
			return nil, status.Error(codes.NotFound, "actor not found")
		}
		a.Status.State = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
		a.Metadata.Version++
		return &ateapipb.SuspendActorResponse{
			Actor: proto.Clone(a).(*ateapipb.Actor),
		}, nil
	}
	w.replies["DeleteActor"] = func(req proto.Message) (proto.Message, error) {
		r := req.(*ateapipb.DeleteActorRequest)
		ref := r.GetActor()
		key := ref.GetAtespace() + "/" + ref.GetName()
		s.mu.Lock()
		defer s.mu.Unlock()
		a, ok := s.actors[key]
		if !ok {
			return nil, status.Error(codes.NotFound, "actor not found")
		}
		if wantUID := r.GetOptions().GetUid(); wantUID != "" && a.GetMetadata().GetUid() != wantUID {
			return nil, status.Errorf(codes.FailedPrecondition, "uid mismatch: got %s, want %s", a.GetMetadata().GetUid(), wantUID)
		}
		out := proto.Clone(a).(*ateapipb.Actor)
		if s.leaveDeletingOnDelete {
			a.Status.State = ateapipb.ActorState_ACTOR_STATE_DELETING
		} else {
			delete(s.actors, key)
		}
		return out, nil
	}
	w.replies["ListActors"] = func(req proto.Message) (proto.Message, error) {
		filterAtespace := req.(*ateapipb.ListActorsRequest).GetAtespace()
		s.mu.Lock()
		defer s.mu.Unlock()
		var out []*ateapipb.Actor
		for _, a := range s.actors {
			if filterAtespace != "" && a.GetMetadata().GetAtespace() != filterAtespace {
				continue
			}
			out = append(out, proto.Clone(a).(*ateapipb.Actor))
		}
		return &ateapipb.ListActorsResponse{Actors: out}, nil
	}
	return s
}

func TestNewSubstrateActorName_FormatAndUniqueness(t *testing.T) {
	seen := make(map[string]bool, 100)
	for i := 0; i < 100; i++ {
		name := newSubstrateActorName()
		if seen[name] {
			t.Fatalf("duplicate actor name generated on iteration %d: %q", i, name)
		}
		seen[name] = true

		if !strings.HasPrefix(name, substrateActorNamePrefix) {
			t.Fatalf("newSubstrateActorName() = %q, want prefix %q", name, substrateActorNamePrefix)
		}
		if len(name) > 63 {
			t.Fatalf("newSubstrateActorName() = %q, length %d exceeds 63-char k8s-short-name limit", name, len(name))
		}
		if name[0] < 'a' || name[0] > 'z' {
			t.Fatalf("newSubstrateActorName() = %q, must start with a lowercase ASCII letter", name)
		}
		last := name[len(name)-1]
		if (last < 'a' || last > 'z') && (last < '0' || last > '9') {
			t.Fatalf("newSubstrateActorName() = %q, must end with lowercase alphanumeric", name)
		}
		for _, r := range name {
			if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
				t.Fatalf("newSubstrateActorName() = %q contains invalid k8s-short-name rune %q", name, r)
			}
		}
		u, err := uuid.Parse(strings.TrimPrefix(name, substrateActorNamePrefix))
		if err != nil {
			t.Fatalf("newSubstrateActorName() = %q, invalid UUID suffix: %v", name, err)
		}
		if u.Version() != 4 {
			t.Fatalf("newSubstrateActorName() = %q, UUID version = %d, want 4", name, u.Version())
		}
	}
}

// TestSubstrateRun_DeleteAndImmediateRecreateUsesDistinctUUIDActorNames proves
// that creating, deleting, and immediately recreating an agent with the same
// slug mints distinct UUID-based Substrate actor names even while the previous
// actor lingers in ACTOR_STATE_DELETING (avoiding atenet-egress's 10s
// per-actor EgressPolicy cache reuse, agent-substrate/substrate#3267/#4022),
// and that List/Exec/Delete map cleanly to the recreated actor.
func TestSubstrateRun_DeleteAndImmediateRecreateUsesDistinctUUIDActorNames(t *testing.T) {
	sc := newStatefulWireControl()
	sc.leaveDeletingOnDelete = true
	rt, fa := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
	ctx := context.Background()

	cfg1 := testSubstrateRunConfig()
	cfg1.Name = "myproj--worker-1"
	cfg1.Labels = map[string]string{
		"scion.name":     "worker-1",
		"scion.agent":    "true",
		api.LabelAgentID: "11111111-1111-4111-8111-111111111111",
		api.LabelRunID:   "run-1",
	}
	id1, err := rt.Run(ctx, cfg1)
	if err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	atespace1, actor1, err := splitSubstrateID(id1)
	if err != nil {
		t.Fatalf("splitSubstrateID(%q): %v", id1, err)
	}
	if actor1 == cfg1.Name || strings.Contains(actor1, "worker-1") {
		t.Fatalf("first actor name = %q, must be UUID-based rather than reusing slug/cfg.Name", actor1)
	}

	if err := rt.Delete(ctx, RunRef{ID: id1, RunID: "run-1"}); err != nil {
		t.Fatalf("Delete(id1, run-1) error = %v", err)
	}

	// Recreate immediately with the exact same slug while actor1 is still
	// listed in ACTOR_STATE_DELETING.
	fa.mu.Lock()
	fa.healthzState = healthzAwaitingBootstrap
	fa.mu.Unlock()

	cfg2 := testSubstrateRunConfig()
	cfg2.Name = "myproj--worker-1"
	cfg2.Labels = map[string]string{
		"scion.name":     "worker-1",
		"scion.agent":    "true",
		api.LabelAgentID: "22222222-2222-4222-8222-222222222222",
		api.LabelRunID:   "run-2",
	}
	id2, err := rt.Run(ctx, cfg2)
	if err != nil {
		t.Fatalf("immediate recreate Run() error = %v", err)
	}
	atespace2, actor2, err := splitSubstrateID(id2)
	if err != nil {
		t.Fatalf("splitSubstrateID(%q): %v", id2, err)
	}
	if atespace1 != atespace2 {
		t.Fatalf("atespace changed across recreate: %q vs %q", atespace1, atespace2)
	}
	if actor2 == actor1 || id2 == id1 {
		t.Fatalf("recreated actor reused previous name: %q == %q", id2, id1)
	}

	// List scoped by slug must resolve cleanly to the new actor (id2) while
	// the lingering DELETING actor1 is record-less and never matches the slug.
	listed, err := rt.List(ctx, map[string]string{"scion.name": "worker-1"})
	if err != nil {
		t.Fatalf("List(worker-1) error = %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("List(worker-1) len = %d, want 1: %+v", len(listed), listed)
	}
	if listed[0].ContainerID != id2 || listed[0].Name != "worker-1" || listed[0].RunID != "run-2" {
		t.Errorf("List(worker-1)[0] = %+v, want ContainerID=%q Name=worker-1 RunID=run-2", listed[0], id2)
	}

	// Exec works on id2 and fails on deleted id1.
	if _, err := rt.Exec(ctx, id2, []string{"true"}); err != nil {
		t.Errorf("Exec(id2) error = %v", err)
	}
	if _, err := rt.Exec(ctx, id1, []string{"true"}); err == nil {
		t.Error("Exec(id1) succeeded after Delete, want no-control-token error")
	}

	// RecordlessActors excludes actor1 because it is in ACTOR_STATE_DELETING.
	_, recordless, err := rt.RecordlessActors(ctx, cfg2.ProjectID)
	if err != nil {
		t.Fatalf("RecordlessActors() error = %v", err)
	}
	if len(recordless) != 0 {
		t.Errorf("RecordlessActors() = %+v, want empty (DELETING actor1 excluded, actor2 recorded)", recordless)
	}
}

// TestSubstrateRun_FreshRunRejectsLiveDuplicateAndEvictsStaleRecord verifies
// that a fresh Run(Resume=false) refuses to create a second actor while a
// live recorded actor for the same (projectID, slug) still exists, while
// evicting a stale record whose actor disappeared externally or is DELETING.
func TestSubstrateRun_FreshRunRejectsLiveDuplicateAndEvictsStaleRecord(t *testing.T) {
	sc := newStatefulWireControl()
	rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
	ctx := context.Background()

	cfg := testSubstrateRunConfig()
	cfg.Name = "myproj--dup-agent"
	cfg.Labels = map[string]string{"scion.name": "dup-agent", api.LabelRunID: "run-1"}

	id1, err := rt.Run(ctx, cfg)
	if err != nil {
		t.Fatalf("first Run() error = %v", err)
	}
	sc.w.reset()

	// Second fresh Run while id1 is still RUNNING must fail with
	// container-name-in-use and never call CreateActor.
	_, err = rt.Run(ctx, cfg)
	if err == nil {
		t.Fatal("second fresh Run() while actor is live = nil, want container-name-in-use error")
	}
	lower := strings.ToLower(err.Error())
	if !strings.Contains(lower, "container name") || !strings.Contains(lower, "already in use") {
		t.Errorf("second fresh Run() error = %q, want container-name-in-use match", err.Error())
	}
	for _, m := range sc.w.methods() {
		if m == "CreateActor" || m == "CreateActorEgressPolicy" {
			t.Errorf("second fresh Run() called %s despite live duplicate actor", m)
		}
	}

	// Simulate out-of-band external deletion of id1 on the cluster.
	sc.mu.Lock()
	delete(sc.actors, id1)
	sc.mu.Unlock()

	cfg.Labels = map[string]string{"scion.name": "dup-agent", api.LabelRunID: "run-2"}
	id2, err := rt.Run(ctx, cfg)
	if err != nil {
		t.Fatalf("Run() after out-of-band external deletion error = %v", err)
	}
	if id2 == id1 {
		t.Fatalf("recreated actor after external deletion reused %q", id1)
	}
}

// TestSubstrateRunResume_PostRestartRecordlessUUIDActorFailsClosed proves that
// after a broker restart wipes in-memory state, Run(Resume=true) fails closed
// when the project's atespace contains a record-less UUID-named actor rather
// than silently abandoning it and creating a fresh actor, while a post-restart
// recorded actor in the same atespace can still resume in place.
func TestSubstrateRunResume_PostRestartRecordlessUUIDActorFailsClosed(t *testing.T) {
	sc := newStatefulWireControl()
	rt, fa := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
	ctx := context.Background()

	// Start and suspend agent A before a simulated broker restart.
	cfgA := testSubstrateRunConfig()
	cfgA.Name = "myproj--agent-a"
	cfgA.Labels = map[string]string{
		"scion.name":     "agent-a",
		api.LabelAgentID: "11111111-1111-4111-8111-111111111111",
		api.LabelRunID:   "run-a1",
	}
	idA, err := rt.Run(ctx, cfgA)
	if err != nil {
		t.Fatalf("Run(agent-a): %v", err)
	}
	if err := rt.Suspend(ctx, RunRef{ID: idA, RunID: "run-a1"}); err != nil {
		t.Fatalf("Suspend(agent-a): %v", err)
	}

	// Simulate broker restart.
	wipeSubstrateAgentStateForRestart(t)
	sc.w.reset()

	// Resuming agent A must fail closed without creating or resuming any actor.
	resumeA := cfgA
	resumeA.Resume = true
	resumeA.Labels = map[string]string{
		"scion.name":     "agent-a",
		api.LabelAgentID: "11111111-1111-4111-8111-111111111111",
		api.LabelRunID:   "run-a2",
	}
	_, err = rt.Run(ctx, resumeA)
	if err == nil || !strings.Contains(err.Error(), "broker restart") {
		t.Fatalf("Run(resume agent-a after restart) = %v, want fail-closed broker-restart error", err)
	}
	for _, m := range sc.w.methods() {
		if m == "CreateActor" || m == "CreateActorEgressPolicy" || m == "ResumeActor" {
			t.Errorf("Run(resume agent-a after restart) called %s, want zero mutations", m)
		}
	}

	// Meanwhile, a NEW post-restart agent B in the same atespace can still
	// start, suspend, and resume in place because it has an in-memory record.
	cfgB := testSubstrateRunConfig()
	cfgB.Name = "myproj--agent-b"
	cfgB.Labels = map[string]string{
		"scion.name":     "agent-b",
		api.LabelAgentID: "22222222-2222-4222-8222-222222222222",
		api.LabelRunID:   "run-b1",
	}
	idB, err := rt.Run(ctx, cfgB)
	if err != nil {
		t.Fatalf("Run(agent-b): %v", err)
	}
	if err := rt.Suspend(ctx, RunRef{ID: idB, RunID: "run-b1"}); err != nil {
		t.Fatalf("Suspend(agent-b): %v", err)
	}
	fa.mu.Lock()
	fa.healthzState = healthzRunning
	fa.mu.Unlock()
	sc.w.reset()

	resumeB := cfgB
	resumeB.Resume = true
	resumeB.Labels = map[string]string{
		"scion.name":     "agent-b",
		api.LabelAgentID: "22222222-2222-4222-8222-222222222222",
		api.LabelRunID:   "run-b2",
	}
	gotIDB, err := rt.Run(ctx, resumeB)
	if err != nil {
		t.Fatalf("Run(resume agent-b): %v", err)
	}
	if gotIDB != idB {
		t.Errorf("resumed agent-b id = %q, want same actor %q", gotIDB, idB)
	}
	for _, m := range sc.w.methods() {
		if m == "CreateActor" {
			t.Error("Run(resume agent-b) called CreateActor instead of resuming in place")
		}
	}
}

// TestSubstrateDeleteAndStop_EnforcesRunID verifies Delete and Stop enforce
// ref.RunID consistently with Suspend and Resume (ptone/scion#2550):
//   - stale ref.RunID returns wrapped ErrRunMismatch with zero egress/actor
//     deletions and leaves in-memory state + exec intact (including after
//     in-place Suspend -> Resume across runs);
//   - matching ref.RunID deletes egress policy and actor with UID precondition
//     and cleans up in-memory state;
//   - NotFound with ref.RunID returns nil idempotently without DeleteActor;
//   - transient GetActor error with ref.RunID fails closed without deleting;
//   - legacy actor with no recorded run ID proceeds normally;
//   - DeleteActor FailedPrecondition confirmed to be a UID replacement wraps
//     ErrRunMismatch without wiping the replacement actor's state, whereas a
//     same-UID FailedPrecondition returns the raw error.
func TestSubstrateDeleteAndStop_EnforcesRunID(t *testing.T) {
	t.Run("stale RunID on Delete and Stop returns ErrRunMismatch without mutating actor or state", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg := testSubstrateRunConfig()
		cfg.Labels = map[string]string{"scion.name": "worker-1", api.LabelRunID: "run-current"}
		id, err := rt.Run(ctx, cfg)
		if err != nil {
			t.Fatalf("Run(run-current): %v", err)
		}
		sc.w.reset()

		// Stale Delete must fail with ErrRunMismatch.
		if err := rt.Delete(ctx, RunRef{ID: id, RunID: "run-stale"}); !errors.Is(err, ErrRunMismatch) {
			t.Fatalf("Delete(run-stale) = %v, want ErrRunMismatch", err)
		}
		if got := strings.Join(sc.w.methods(), ","); got != "GetActorEgressPolicy,GetActor" {
			t.Fatalf("Delete(run-stale) RPCs = %s, want only read-only GetActorEgressPolicy,GetActor", got)
		}

		sc.w.reset()
		// Stale Stop must also fail with ErrRunMismatch.
		if err := rt.Stop(ctx, RunRef{ID: id, RunID: "run-stale"}); !errors.Is(err, ErrRunMismatch) {
			t.Fatalf("Stop(run-stale) = %v, want ErrRunMismatch", err)
		}
		if got := strings.Join(sc.w.methods(), ","); got != "GetActorEgressPolicy,GetActor" {
			t.Fatalf("Stop(run-stale) RPCs = %s, want only read-only GetActorEgressPolicy,GetActor", got)
		}

		// Actor and in-memory control token/record must remain intact.
		if _, err := rt.Exec(ctx, id, []string{"true"}); err != nil {
			t.Fatalf("Exec(id) after stale Delete/Stop failed: %v", err)
		}

		// Matching RunID deletes cleanly.
		sc.w.reset()
		if err := rt.Delete(ctx, RunRef{ID: id, RunID: "run-current"}); err != nil {
			t.Fatalf("Delete(run-current) error = %v", err)
		}
		if got := strings.Join(sc.w.methods(), ","); got != "GetActorEgressPolicy,GetActor,DeleteActorEgressPolicy,DeleteActor" {
			t.Fatalf("Delete(run-current) RPCs = %s, want GetActorEgressPolicy,GetActor,DeleteActorEgressPolicy,DeleteActor", got)
		}
		if _, err := rt.Exec(ctx, id, []string{"true"}); err == nil {
			t.Fatal("Exec(id) succeeded after matching Delete, want no-control-token error")
		}
	})

	t.Run("stale Delete after in-place suspend and resume across runs returns ErrRunMismatch", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, fa := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg1 := testSubstrateRunConfig()
		cfg1.Labels = map[string]string{
			"scion.name":     "worker-1",
			api.LabelAgentID: "11111111-1111-4111-8111-111111111111",
			api.LabelRunID:   "run-1",
		}
		id, err := rt.Run(ctx, cfg1)
		if err != nil {
			t.Fatalf("Run(run-1): %v", err)
		}
		if err := rt.Suspend(ctx, RunRef{ID: id, RunID: "run-1"}); err != nil {
			t.Fatalf("Suspend(run-1): %v", err)
		}

		fa.mu.Lock()
		fa.healthzState = healthzRunning
		fa.mu.Unlock()
		cfg2 := testSubstrateRunConfig()
		cfg2.Resume = true
		cfg2.Labels = map[string]string{
			"scion.name":     "worker-1",
			api.LabelAgentID: "11111111-1111-4111-8111-111111111111",
			api.LabelRunID:   "run-2",
		}
		resumedID, err := rt.Run(ctx, cfg2)
		if err != nil {
			t.Fatalf("Run(resume, run-2): %v", err)
		}
		if resumedID != id {
			t.Fatalf("resumed id = %q, want %q", resumedID, id)
		}
		sc.w.reset()

		// Delayed delete for run-1 targeting the same actor ID must NOT kill run-2.
		if err := rt.Delete(ctx, RunRef{ID: id, RunID: "run-1"}); !errors.Is(err, ErrRunMismatch) {
			t.Fatalf("Delete(run-1 after resume as run-2) = %v, want ErrRunMismatch", err)
		}
		if got := strings.Join(sc.w.methods(), ","); got != "GetActorEgressPolicy,GetActor" {
			t.Fatalf("RPCs on stale Delete = %s, want only read-only GetActorEgressPolicy,GetActor", got)
		}
		if _, err := rt.Exec(ctx, id, []string{"true"}); err != nil {
			t.Fatalf("Exec(id) after stale Delete failed: %v", err)
		}

		// Delete for run-2 succeeds.
		if err := rt.Delete(ctx, RunRef{ID: id, RunID: "run-2"}); err != nil {
			t.Fatalf("Delete(run-2) error = %v", err)
		}
	})

	t.Run("NotFound with ref.RunID returns nil idempotently without DeleteActor", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		if err := rt.Delete(context.Background(), RunRef{ID: "scion-x/scion-gone", RunID: "run-1"}); err != nil {
			t.Fatalf("Delete(NotFound, RunID) = %v, want nil", err)
		}
		if got := strings.Join(sc.w.methods(), ","); got != "GetActorEgressPolicy,GetActor" {
			t.Fatalf("RPCs on NotFound Delete(RunID) = %s, want only read-only GetActorEgressPolicy,GetActor", got)
		}
	})

	t.Run("NotFound with ref.RunID preserves state owned by another run sharing the actor name", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		const (
			atespace  = "scion-x"
			actorName = "proj--shared"
			id        = atespace + "/" + actorName
			otherUID  = "00000000-0000-4000-8000-000000000077"
		)
		substrateAgentStateMu.Lock()
		substrateAgentRecords[otherUID] = &substrateAgentRecord{
			Atespace:  atespace,
			ActorName: actorName,
			Labels:    map[string]string{"scion.name": "shared", api.LabelRunID: "run-2"},
		}
		substrateControlTokens[id] = "token-run-2"
		substrateExecSecrets[id] = map[string]string{"K": "secret-run-2"}
		substrateAgentStateMu.Unlock()

		if err := rt.Delete(context.Background(), RunRef{ID: id, RunID: "run-1"}); err != nil {
			t.Fatalf("Delete(NotFound, stale run-1) = %v, want nil", err)
		}
		substrateAgentStateMu.Lock()
		_, hasRec := substrateAgentRecords[otherUID]
		gotTok := substrateControlTokens[id]
		gotSec := substrateExecSecrets[id]["K"]
		substrateAgentStateMu.Unlock()
		if !hasRec || gotTok != "token-run-2" || gotSec != "secret-run-2" {
			t.Fatalf("stale NotFound Delete disturbed run-2 state: hasRec=%v tok=%q sec=%q", hasRec, gotTok, gotSec)
		}
	})

	t.Run("transient GetActor error with ref.RunID fails closed without deleting", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg := testSubstrateRunConfig()
		cfg.Labels = map[string]string{"scion.name": "worker-1", api.LabelRunID: "run-1"}
		id, err := rt.Run(ctx, cfg)
		if err != nil {
			t.Fatalf("Run(): %v", err)
		}
		sc.w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.Unavailable, "transient ateapi outage")
		}
		sc.w.reset()

		err = rt.Delete(ctx, RunRef{ID: id, RunID: "run-1"})
		if err == nil || !strings.Contains(err.Error(), "transient ateapi outage") {
			t.Fatalf("Delete(RunID) with GetActor failure = %v, want wrapped Unavailable error", err)
		}
		if got := strings.Join(sc.w.methods(), ","); got != "GetActorEgressPolicy,GetActor" {
			t.Fatalf("RPCs on GetActor failure = %s, want only read-only GetActorEgressPolicy,GetActor (no blind delete)", got)
		}
	})

	t.Run("transient GetActorEgressPolicy error with ref.RunID fails closed without deleting", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg := testSubstrateRunConfig()
		cfg.Labels = map[string]string{"scion.name": "worker-1", api.LabelRunID: "run-1"}
		id, err := rt.Run(ctx, cfg)
		if err != nil {
			t.Fatalf("Run(): %v", err)
		}
		sc.w.replies["GetActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.Unavailable, "egress policy read outage")
		}
		sc.w.reset()

		err = rt.Delete(ctx, RunRef{ID: id, RunID: "run-1"})
		if err == nil || !strings.Contains(err.Error(), "egress policy read outage") {
			t.Fatalf("Delete(RunID) with GetActorEgressPolicy failure = %v, want wrapped Unavailable error", err)
		}
		if got := strings.Join(sc.w.methods(), ","); got != "GetActorEgressPolicy" {
			t.Fatalf("RPCs on GetActorEgressPolicy failure = %s, want only GetActorEgressPolicy", got)
		}
	})

	t.Run("legacy actor without recorded run ID proceeds when ref.RunID is set", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg := testSubstrateRunConfig()
		cfg.Labels = map[string]string{"scion.name": "legacy-agent"} // no api.LabelRunID
		id, err := rt.Run(ctx, cfg)
		if err != nil {
			t.Fatalf("Run(legacy): %v", err)
		}
		sc.w.reset()

		if err := rt.Delete(ctx, RunRef{ID: id, RunID: "run-any"}); err != nil {
			t.Fatalf("Delete(legacy, RunID) = %v, want nil", err)
		}
		if got := strings.Join(sc.w.methods(), ","); got != "GetActorEgressPolicy,GetActor,DeleteActorEgressPolicy,DeleteActor" {
			t.Fatalf("RPCs on legacy Delete = %s, want GetActorEgressPolicy,GetActor,DeleteActorEgressPolicy,DeleteActor", got)
		}
	})

	t.Run("DeleteActorEgressPolicy FailedPrecondition after UID replacement returns ErrRunMismatch and leaves replacement policy intact", func(t *testing.T) {
		w := newWireRecorder()
		atespace := substrateAtespaceName(testSubstrateRunConfig().ProjectID)
		const legacyName = "myproj--raced-policy"
		id := atespace + "/" + legacyName
		const (
			oldUID       = "00000000-0000-4000-8000-000000000011"
			newUID       = "00000000-0000-4000-8000-000000000012"
			oldPolicyUID = "egress-old-uid"
			newPolicyUID = "egress-new-uid"
		)

		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		substrateAgentStateMu.Lock()
		substrateAgentRecords[oldUID] = &substrateAgentRecord{
			Atespace:  atespace,
			ActorName: legacyName,
			Labels:    map[string]string{"scion.name": "raced-policy", api.LabelRunID: "run-1"},
		}
		substrateAgentRecords[newUID] = &substrateAgentRecord{
			Atespace:  atespace,
			ActorName: legacyName,
			Labels:    map[string]string{"scion.name": "raced-policy", api.LabelRunID: "run-2"},
		}
		substrateControlTokens[id] = "token-run-2"
		substrateAgentStateMu.Unlock()

		currentPolicyUID := oldPolicyUID
		policyDeleted := false
		w.replies["GetActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.EgressPolicy{
				Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: substrateEgressPolicyName, Uid: currentPolicyUID},
			}, nil
		}
		gets := 0
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			gets++
			uid := oldUID
			if gets == 1 {
				// Simulate actor+policy replacement happening right after GetActor.
				currentPolicyUID = newPolicyUID
			} else {
				uid = newUID
			}
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: legacyName, Uid: uid},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}, nil
		}
		w.replies["DeleteActorEgressPolicy"] = func(req proto.Message) (proto.Message, error) {
			gotUID := req.(*ateapipb.DeleteActorEgressPolicyRequest).GetOptions().GetUid()
			if gotUID != oldPolicyUID {
				t.Errorf("DeleteActorEgressPolicy Options.Uid = %q, want %q", gotUID, oldPolicyUID)
			}
			if gotUID != currentPolicyUID {
				return nil, status.Error(codes.FailedPrecondition, "policy uid mismatch")
			}
			policyDeleted = true
			return &ateapipb.EgressPolicy{}, nil
		}
		deleteActorCalled := false
		w.replies["DeleteActor"] = func(proto.Message) (proto.Message, error) {
			deleteActorCalled = true
			return &ateapipb.Actor{}, nil
		}

		err := rt.Delete(context.Background(), RunRef{ID: id, RunID: "run-1"})
		if !errors.Is(err, ErrRunMismatch) {
			t.Fatalf("Delete() on policy UID replacement race = %v, want ErrRunMismatch", err)
		}
		if policyDeleted || deleteActorCalled {
			t.Fatalf("replacement actor mutated: policyDeleted=%v deleteActorCalled=%v", policyDeleted, deleteActorCalled)
		}
		substrateAgentStateMu.Lock()
		_, hasNewRec := substrateAgentRecords[newUID]
		gotTok := substrateControlTokens[id]
		substrateAgentStateMu.Unlock()
		if !hasNewRec || gotTok != "token-run-2" {
			t.Fatalf("replacement actor state disturbed: hasNewRec=%v tok=%q", hasNewRec, gotTok)
		}
	})

	t.Run("DeleteActor FailedPrecondition after UID replacement returns ErrRunMismatch and preserves new state", func(t *testing.T) {
		w := newWireRecorder()
		atespace := substrateAtespaceName(testSubstrateRunConfig().ProjectID)
		const legacyName = "myproj--raced"
		id := atespace + "/" + legacyName
		const (
			oldUID = "00000000-0000-4000-8000-000000000001"
			newUID = "00000000-0000-4000-8000-000000000002"
		)

		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		substrateAgentStateMu.Lock()
		substrateAgentRecords[oldUID] = &substrateAgentRecord{
			Atespace:  atespace,
			ActorName: legacyName,
			Labels:    map[string]string{"scion.name": "raced", api.LabelRunID: "run-1"},
		}
		substrateAgentRecords[newUID] = &substrateAgentRecord{
			Atespace:  atespace,
			ActorName: legacyName,
			Labels:    map[string]string{"scion.name": "raced", api.LabelRunID: "run-2"},
		}
		substrateControlTokens[id] = "token-run-2"
		substrateAgentStateMu.Unlock()

		w.replies["GetActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.NotFound, "no policy on old actor")
		}
		egressDeleteCalled := false
		w.replies["DeleteActorEgressPolicy"] = func(proto.Message) (proto.Message, error) {
			egressDeleteCalled = true
			return &ateapipb.EgressPolicy{}, nil
		}
		gets := 0
		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			gets++
			uid := oldUID
			if gets > 1 {
				uid = newUID
			}
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: legacyName, Uid: uid},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}, nil
		}
		w.replies["DeleteActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.FailedPrecondition, "uid precondition failed")
		}

		err := rt.Delete(context.Background(), RunRef{ID: id, RunID: "run-1"})
		if !errors.Is(err, ErrRunMismatch) {
			t.Fatalf("Delete() on UID replacement race = %v, want ErrRunMismatch", err)
		}
		if egressDeleteCalled {
			t.Fatal("DeleteActorEgressPolicy was called despite GetActorEgressPolicy returning NotFound")
		}

		substrateAgentStateMu.Lock()
		_, hasNewRec := substrateAgentRecords[newUID]
		gotTok := substrateControlTokens[id]
		substrateAgentStateMu.Unlock()
		if !hasNewRec || gotTok != "token-run-2" {
			t.Fatalf("replacement actor state disturbed: hasNewRec=%v tok=%q", hasNewRec, gotTok)
		}
	})

	t.Run("DeleteActor FailedPrecondition with unchanged UID returns raw error not ErrRunMismatch", func(t *testing.T) {
		w := newWireRecorder()
		atespace := substrateAtespaceName(testSubstrateRunConfig().ProjectID)
		const actorName = "scion-00000000-0000-4000-8000-000000000099"
		id := atespace + "/" + actorName

		rt, _ := newWireRuntime(t, w, config.V1SubstrateConfig{})
		substrateAgentStateMu.Lock()
		substrateAgentRecords[fakeActorUID] = &substrateAgentRecord{
			Atespace:  atespace,
			ActorName: actorName,
			Labels:    map[string]string{"scion.name": "stuck", api.LabelRunID: "run-1"},
		}
		substrateAgentStateMu.Unlock()

		w.replies["GetActor"] = func(proto.Message) (proto.Message, error) {
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}, nil
		}
		w.replies["DeleteActor"] = func(proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.FailedPrecondition, "some other precondition")
		}

		err := rt.Delete(context.Background(), RunRef{ID: id, RunID: "run-1"})
		if err == nil {
			t.Fatal("Delete() = nil, want error")
		}
		if errors.Is(err, ErrRunMismatch) {
			t.Fatalf("Delete() = %v, must NOT classify unchanged-UID FailedPrecondition as ErrRunMismatch", err)
		}
	})
}

// TestSubstrateRun_ConcurrentFreshRunsSerializeAndRejectDuplicate verifies
// that two concurrent Run(Resume=false) calls for the same agent cannot race
// past rejectLiveDuplicateActor and mint two live UUID actors.
func TestSubstrateRun_ConcurrentFreshRunsSerializeAndRejectDuplicate(t *testing.T) {
	sc := newStatefulWireControl()
	rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})

	createEntered := make(chan struct{}, 1)
	releaseCreate := make(chan struct{})
	origCreate := sc.w.replies["CreateActor"]
	sc.w.replies["CreateActor"] = func(req proto.Message) (proto.Message, error) {
		select {
		case createEntered <- struct{}{}:
		default:
		}
		<-releaseCreate
		return origCreate(req)
	}

	cfg1 := testSubstrateRunConfig()
	cfg1.Name = "myproj--race-worker"
	cfg1.Labels = map[string]string{"scion.name": "race-worker", api.LabelRunID: "run-1"}

	cfg2 := testSubstrateRunConfig()
	cfg2.Name = "myproj--race-worker"
	cfg2.Labels = map[string]string{"scion.name": "race-worker", api.LabelRunID: "run-2"}

	var wg sync.WaitGroup
	var id1 string
	var err1, err2 error
	wg.Add(1)
	go func() {
		defer wg.Done()
		id1, err1 = rt.Run(context.Background(), cfg1)
	}()

	<-createEntered
	_, err2 = rt.Run(context.Background(), cfg2)
	close(releaseCreate)
	wg.Wait()

	if err1 != nil || id1 == "" {
		t.Fatalf("first Run() = (%q, %v), want success", id1, err1)
	}
	if err2 == nil || !strings.Contains(strings.ToLower(err2.Error()), "already in use") {
		t.Fatalf("concurrent second Run() error = %v, want 'already in use'", err2)
	}

	sc.mu.Lock()
	actorCount := len(sc.actors)
	sc.mu.Unlock()
	if actorCount != 1 {
		t.Fatalf("live actors in fake ateapi = %d, want exactly 1", actorCount)
	}
}

// TestSubstrateDeleteVsConcurrentInPlaceResume_Serialized exercises a stale
// Delete(run-1) racing against an in-place Run(Resume=true, run-2) on the same
// UUID actor under -race. Because per-actor locking serializes both operations,
// run-2 must always survive alive (either runResume completes first and stale
// Delete returns ErrRunMismatch, or Delete completes first and Run(Resume=true)
// sees NotFound and starts fresh for run-2).
func TestSubstrateDeleteVsConcurrentInPlaceResume_Serialized(t *testing.T) {
	sc := newStatefulWireControl()
	rt, fa := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
	ctx := context.Background()

	cfg1 := testSubstrateRunConfig()
	cfg1.Name = "myproj--raced-resume"
	cfg1.Labels = map[string]string{
		"scion.name":     "raced-resume",
		api.LabelAgentID: "22222222-2222-4222-8222-222222222222",
		api.LabelRunID:   "run-1",
	}
	id1, err := rt.Run(ctx, cfg1)
	if err != nil {
		t.Fatalf("Run(run-1): %v", err)
	}
	if err := rt.Suspend(ctx, RunRef{ID: id1, RunID: "run-1"}); err != nil {
		t.Fatalf("Suspend(run-1): %v", err)
	}

	fa.mu.Lock()
	fa.healthzState = healthzRunning
	fa.mu.Unlock()

	resumeEntered := make(chan struct{}, 1)
	releaseResume := make(chan struct{})
	origResume := sc.w.replies["ResumeActor"]
	sc.w.replies["ResumeActor"] = func(req proto.Message) (proto.Message, error) {
		select {
		case resumeEntered <- struct{}{}:
		default:
		}
		<-releaseResume
		return origResume(req)
	}

	cfg2 := testSubstrateRunConfig()
	cfg2.Name = "myproj--raced-resume"
	cfg2.Resume = true
	cfg2.Labels = map[string]string{
		"scion.name":     "raced-resume",
		api.LabelAgentID: "22222222-2222-4222-8222-222222222222",
		api.LabelRunID:   "run-2",
	}

	var wg sync.WaitGroup
	var id2 string
	var resumeErr, delErr error

	wg.Add(1)
	go func() {
		defer wg.Done()
		id2, resumeErr = rt.Run(ctx, cfg2)
	}()

	// Wait until runResume holds the actor lock inside ResumeActor, then launch
	// stale Delete(run-1) concurrently and release ResumeActor.
	<-resumeEntered
	wg.Add(1)
	go func() {
		defer wg.Done()
		delErr = rt.Delete(ctx, RunRef{ID: id1, RunID: "run-1"})
	}()
	close(releaseResume)
	wg.Wait()

	if resumeErr != nil || id2 != id1 {
		t.Fatalf("Run(Resume=true, run-2) = (%q, %v), want (%q, nil)", id2, resumeErr, id1)
	}
	if !errors.Is(delErr, ErrRunMismatch) {
		t.Fatalf("concurrent stale Delete(run-1) = %v, want ErrRunMismatch", delErr)
	}
	// run-2 actor must remain alive and executable.
	if _, err := rt.Exec(ctx, id2, []string{"true"}); err != nil {
		t.Fatalf("Exec(run-2) after concurrent stale Delete failed: %v", err)
	}
}

// TestSubstrateRunResume_EdgeCases covers resume and list edge cases:
//   - cfg.Name invalid as k8s-short-name (>63 chars or uppercase) skips legacy
//     GetActor lookup instead of failing with InvalidArgument;
//   - ACTOR_STATE_DELETING recorded or legacy actors are evicted/skipped so
//     Run(Resume=true) starts fresh with a new UUID actor;
//   - a stale UID record sharing an actorName with a live record is evicted
//     rather than triggering a false "multiple live actors found" error;
//   - List keeps labels["scion.name"] aligned with rec.agentName() even when
//     rec.Labels contains an explicit empty "scion.name": "".
func TestSubstrateRunResume_EdgeCases(t *testing.T) {
	t.Run("invalid k8s-short-name cfg.Name skips legacy GetActor", func(t *testing.T) {
		sc := newStatefulWireControl()
		origGet := sc.w.replies["GetActor"]
		sc.w.replies["GetActor"] = func(req proto.Message) (proto.Message, error) {
			name := req.(*ateapipb.GetActorRequest).GetActor().GetName()
			if !isValidK8sShortName(name) {
				return nil, status.Errorf(codes.InvalidArgument, "invalid k8s-short-name %q", name)
			}
			return origGet(req)
		}
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})

		cfg := testSubstrateRunConfig()
		cfg.Name = "MyUpperProject--" + strings.Repeat("a", 60) // >63 chars & uppercase
		cfg.Resume = true
		cfg.Labels = map[string]string{"scion.name": "long-slug", api.LabelRunID: "run-1"}

		id, err := rt.Run(context.Background(), cfg)
		if err != nil {
			t.Fatalf("Run(Resume=true, non-k8s-short-name) error = %v", err)
		}
		_, actorName, _ := splitSubstrateID(id)
		if !isValidK8sShortName(actorName) {
			t.Fatalf("minted actor name %q is not a valid k8s-short-name", actorName)
		}
	})

	t.Run("ACTOR_STATE_DELETING recorded and legacy actors are skipped for fresh UUID start", func(t *testing.T) {
		sc := newStatefulWireControl()
		sc.leaveDeletingOnDelete = true
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		ctx := context.Background()

		// Recorded actor left in ACTOR_STATE_DELETING out-of-band.
		cfg1 := testSubstrateRunConfig()
		cfg1.Name = "myproj--deleting-worker"
		cfg1.Labels = map[string]string{"scion.name": "deleting-worker", api.LabelRunID: "run-1"}
		id1, err := rt.Run(ctx, cfg1)
		if err != nil {
			t.Fatalf("Run(1): %v", err)
		}
		sc.mu.Lock()
		sc.actors[id1].Status.State = ateapipb.ActorState_ACTOR_STATE_DELETING
		// Also plant a legacy pre-UUID actor in ACTOR_STATE_DELETING.
		atespace := substrateAtespaceName(cfg1.ProjectID)
		sc.actors[atespace+"/"+cfg1.Name] = &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: cfg1.Name, Uid: "uid-legacy-deleting"},
			Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_DELETING},
		}
		sc.mu.Unlock()

		cfg2 := testSubstrateRunConfig()
		cfg2.Name = cfg1.Name
		cfg2.Resume = true
		cfg2.Labels = map[string]string{"scion.name": "deleting-worker", api.LabelRunID: "run-2"}
		id2, err := rt.Run(ctx, cfg2)
		if err != nil {
			t.Fatalf("Run(Resume=true while previous actors DELETING): %v", err)
		}
		if id2 == id1 {
			t.Fatalf("expected fresh UUID actor, got same id %q", id2)
		}
	})

	t.Run("stale duplicate-name UID record is evicted instead of reporting multiple live actors", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, fa := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg1 := testSubstrateRunConfig()
		cfg1.Name = "myproj--dup-uid"
		cfg1.Labels = map[string]string{
			"scion.name":     "dup-uid",
			api.LabelAgentID: "33333333-3333-4333-8333-333333333333",
			api.LabelRunID:   "run-1",
		}
		id1, err := rt.Run(ctx, cfg1)
		if err != nil {
			t.Fatalf("Run(1): %v", err)
		}
		if err := rt.Suspend(ctx, RunRef{ID: id1, RunID: "run-1"}); err != nil {
			t.Fatalf("Suspend(): %v", err)
		}
		atespace, actorName, _ := splitSubstrateID(id1)
		// Inject a stale record for an older UID that shared the same actorName.
		substrateAgentStateMu.Lock()
		substrateAgentRecords["00000000-0000-4000-8000-stale0000001"] = &substrateAgentRecord{
			Atespace:      atespace,
			ActorName:     actorName,
			ContainerName: cfg1.Name,
			ProjectID:     cfg1.ProjectID,
			Labels:        map[string]string{"scion.name": "dup-uid", api.LabelRunID: "run-0"},
		}
		substrateAgentStateMu.Unlock()

		fa.mu.Lock()
		fa.healthzState = healthzRunning
		fa.mu.Unlock()

		cfg2 := testSubstrateRunConfig()
		cfg2.Name = cfg1.Name
		cfg2.Resume = true
		cfg2.Labels = map[string]string{
			"scion.name":     "dup-uid",
			api.LabelAgentID: "33333333-3333-4333-8333-333333333333",
			api.LabelRunID:   "run-2",
		}
		resumedID, err := rt.Run(ctx, cfg2)
		if err != nil {
			t.Fatalf("Run(Resume=true with stale UID record): %v", err)
		}
		if resumedID != id1 {
			t.Fatalf("resumedID = %q, want %q", resumedID, id1)
		}
		substrateAgentStateMu.Lock()
		_, staleStillPresent := substrateAgentRecords["00000000-0000-4000-8000-stale0000001"]
		substrateAgentStateMu.Unlock()
		if staleStillPresent {
			t.Error("stale UID record was not evicted during tryRunResume")
		}
	})

	t.Run("List keeps scion.name aligned with agentName even with explicit empty scion.name label", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		cfg := testSubstrateRunConfig()
		cfg.Name = "myproj--fallback-name"
		cfg.Labels = map[string]string{"scion.name": "", api.LabelRunID: "run-1"}
		id, err := rt.Run(context.Background(), cfg)
		if err != nil {
			t.Fatalf("Run(): %v", err)
		}
		listed, err := rt.List(context.Background(), map[string]string{"scion.name": cfg.Name})
		if err != nil {
			t.Fatalf("List(): %v", err)
		}
		if len(listed) != 1 || listed[0].ContainerID != id || listed[0].Name != cfg.Name {
			t.Fatalf("List() = %+v, want single match with Name=%q ContainerID=%q", listed, cfg.Name, id)
		}
	})
}

// TestSubstrateActorLock_RespectsContextCancellationAndCleansUp verifies that
// waiting on lockSubstrateActor returns promptly on ctx cancellation/timeout
// (rather than pinning goroutines behind a long-running Resume/Suspend poll)
// and deletes the lock entry once all waiters and the holder exit.
func TestSubstrateActorLock_RespectsContextCancellationAndCleansUp(t *testing.T) {
	sc := newStatefulWireControl()
	rt, fa := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
	ctx := context.Background()

	cfg1 := testSubstrateRunConfig()
	cfg1.Name = "myproj--lock-cancel"
	cfg1.Labels = map[string]string{
		"scion.name":     "lock-cancel",
		api.LabelAgentID: "44444444-4444-4444-8444-444444444444",
		api.LabelRunID:   "run-1",
	}
	id1, err := rt.Run(ctx, cfg1)
	if err != nil {
		t.Fatalf("Run(run-1): %v", err)
	}
	if err := rt.Suspend(ctx, RunRef{ID: id1, RunID: "run-1"}); err != nil {
		t.Fatalf("Suspend(run-1): %v", err)
	}

	fa.mu.Lock()
	fa.healthzState = healthzRunning
	fa.mu.Unlock()

	resumeEntered := make(chan struct{}, 1)
	releaseResume := make(chan struct{})
	origResume := sc.w.replies["ResumeActor"]
	sc.w.replies["ResumeActor"] = func(req proto.Message) (proto.Message, error) {
		select {
		case resumeEntered <- struct{}{}:
		default:
		}
		<-releaseResume
		return origResume(req)
	}

	cfg2 := testSubstrateRunConfig()
	cfg2.Name = cfg1.Name
	cfg2.Resume = true
	cfg2.Labels = map[string]string{
		"scion.name":     "lock-cancel",
		api.LabelAgentID: "44444444-4444-4444-8444-444444444444",
		api.LabelRunID:   "run-2",
	}

	var wg sync.WaitGroup
	var resumeErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, resumeErr = rt.Run(ctx, cfg2)
	}()

	<-resumeEntered

	// Delete, Suspend, and Resume with bounded/cancelled contexts must fail
	// promptly while runResume holds the actor lock.
	delCtx, delCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer delCancel()
	if err := rt.Delete(delCtx, RunRef{ID: id1, RunID: "run-1"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Delete(timed-out ctx) = %v, want context.DeadlineExceeded", err)
	}

	suspCtx, suspCancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer suspCancel()
	if err := rt.Suspend(suspCtx, RunRef{ID: id1, RunID: "run-1"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Suspend(timed-out ctx) = %v, want context.DeadlineExceeded", err)
	}

	resCtx, resCancel := context.WithCancel(ctx)
	resCancel()
	if err := rt.Resume(resCtx, RunRef{ID: id1, RunID: "run-1"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Resume(cancelled ctx) = %v, want context.Canceled", err)
	}

	close(releaseResume)
	wg.Wait()
	if resumeErr != nil {
		t.Fatalf("Run(Resume=true, run-2) error = %v", resumeErr)
	}

	substrateActorLocksMu.Lock()
	_, leaked := substrateActorLocks[id1]
	substrateActorLocksMu.Unlock()
	if leaked {
		t.Fatalf("substrateActorLocks[%q] leaked after holder and cancelled waiters exited", id1)
	}
}

func TestSubstrateRun_RejectLiveDuplicateActor_StaleUIDEviction(t *testing.T) {
	t.Run("stale UID record is evicted and fresh Run proceeds", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		ctx := context.Background()

		// Create an unrelated live actor under a specific actor name/UID.
		otherCfg := testSubstrateRunConfig()
		otherCfg.Name = "myproj--other-agent"
		otherCfg.Labels = map[string]string{"scion.name": "other-agent", api.LabelRunID: "run-other"}
		otherID, err := rt.Run(ctx, otherCfg)
		if err != nil {
			t.Fatalf("Run(other): %v", err)
		}
		atespace, otherActorName, _ := splitSubstrateID(otherID)

		// Inject a stale record claiming target-agent used otherActorName with an old UID.
		const staleUID = "00000000-0000-4000-8000-stale9990001"
		substrateAgentStateMu.Lock()
		substrateAgentRecords[staleUID] = &substrateAgentRecord{
			Atespace:      atespace,
			ActorName:     otherActorName,
			ContainerName: "myproj--target-agent",
			ProjectID:     otherCfg.ProjectID,
			Labels:        map[string]string{"scion.name": "target-agent", api.LabelRunID: "run-stale"},
		}
		substrateAgentStateMu.Unlock()

		// Fresh Run for target-agent must evict the stale UID record and succeed on the first attempt.
		targetCfg := testSubstrateRunConfig()
		targetCfg.Name = "myproj--target-agent"
		targetCfg.Labels = map[string]string{"scion.name": "target-agent", api.LabelRunID: "run-1"}
		targetID, err := rt.Run(ctx, targetCfg)
		if err != nil {
			t.Fatalf("Run(target) after stale UID record = %v, want nil", err)
		}
		if targetID == otherID {
			t.Fatalf("Run(target) reused other actor ID %q", otherID)
		}
		substrateAgentStateMu.Lock()
		_, staleStillPresent := substrateAgentRecords[staleUID]
		otherToken := substrateControlTokens[otherID]
		substrateAgentStateMu.Unlock()
		if staleStillPresent {
			t.Error("stale UID record was not evicted by rejectLiveDuplicateActor")
		}
		if otherToken == "" {
			t.Error("live replacement actor's control token was evicted along with stale UID record")
		}
	})

	t.Run("stale UID evicted while live record for replacement UID still rejects duplicate", func(t *testing.T) {
		sc := newStatefulWireControl()
		rt, _ := newWireRuntime(t, sc.w, config.V1SubstrateConfig{})
		ctx := context.Background()

		cfg1 := testSubstrateRunConfig()
		cfg1.Name = "myproj--live-agent"
		cfg1.Labels = map[string]string{"scion.name": "live-agent", api.LabelRunID: "run-1"}
		id1, err := rt.Run(ctx, cfg1)
		if err != nil {
			t.Fatalf("Run(1): %v", err)
		}
		atespace, actorName, _ := splitSubstrateID(id1)

		// Inject an older stale UID record pointing at the same actorName.
		// Sorted strictly before statefulWireControl's live UID ("...-000000000001")
		// so rejectLiveDuplicateActor visits the stale record first, evicts it,
		// and continues to reject on the live record.
		const staleUID = "00000000-0000-4000-8000-000000000000"
		substrateAgentStateMu.Lock()
		substrateAgentRecords[staleUID] = &substrateAgentRecord{
			Atespace:      atespace,
			ActorName:     actorName,
			ContainerName: cfg1.Name,
			ProjectID:     cfg1.ProjectID,
			Labels:        map[string]string{"scion.name": "live-agent", api.LabelRunID: "run-0"},
		}
		substrateAgentStateMu.Unlock()

		cfg2 := testSubstrateRunConfig()
		cfg2.Name = cfg1.Name
		cfg2.Labels = map[string]string{"scion.name": "live-agent", api.LabelRunID: "run-2"}
		_, err = rt.Run(ctx, cfg2)
		if err == nil || !strings.Contains(err.Error(), "already in use") {
			t.Fatalf("Run(duplicate while live record exists) = %v, want already in use", err)
		}
		substrateAgentStateMu.Lock()
		_, staleStillPresent := substrateAgentRecords[staleUID]
		substrateAgentStateMu.Unlock()
		if staleStillPresent {
			t.Error("stale UID record was not evicted while checking duplicate")
		}
	})
}
