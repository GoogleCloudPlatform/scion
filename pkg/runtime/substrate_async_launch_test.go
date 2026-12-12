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
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

func recordSubstrateAgentStateForTest(rt *SubstrateRuntime, id, actorUID, controlToken string, cfg RunConfig) {
	rt.stateCache.recordLocalState(rt.buildActorState(id, actorUID, controlToken, cfg, false), rt.storeKey())
}

func recordActorEgressUID(actorUID, epUID string) {
	if actorUID == "" || epUID == "" {
		return
	}
	(*substrateAgentStateCache)(nil).withLock(func(v *substrateStateView) {
		v.actorEgressUIDs[actorUID] = epUID
	})
}

func recordedEgressPolicyUID(actorUID string) string {
	if actorUID == "" {
		return ""
	}
	var uid string
	(*substrateAgentStateCache)(nil).withLock(func(v *substrateStateView) {
		uid = v.actorEgressUIDs[actorUID]
	})
	return uid
}

func TestSubstrateRun_AsyncHooks_ColdBuildOrderAndHandles(t *testing.T) {
	rec := &callRecorder{}
	rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
	defer closeServer()
	rt.sleepCtx = func(context.Context, time.Duration) error { return nil }

	// Cold build: GetActorTemplate returns NotFound first, CreateActorTemplate
	// returns unready, and the first poll returns ready.
	var getCalls int
	fc.getActorTemplate = func(req *ateapipb.GetActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		getCalls++
		if getCalls == 1 {
			return nil, status.Error(codes.NotFound, "not found")
		}
		return &ateapipb.ActorTemplate{
			Metadata: &ateapipb.ResourceMetadata{
				Atespace: req.GetActorTemplate().GetAtespace(),
				Name:     req.GetActorTemplate().GetName(),
				Uid:      "tmpl-uid-1",
			},
			Status: &ateapipb.ActorTemplateStatus{
				GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{
					GoldenTag: &ateapipb.ObjectRef{Atespace: "ate-golden", Name: "golden-1"},
				},
			},
		}, nil
	}
	fc.createActorTemplate = func(req *ateapipb.CreateActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		tmpl := req.GetActorTemplate()
		tmpl.Metadata.Uid = "tmpl-uid-1"
		tmpl.Status = &ateapipb.ActorTemplateStatus{}
		return tmpl, nil
	}

	var checkpoints []string
	var createdHandles, observedHandles []api.ResourceHandle
	var progressSteps []string

	cfg := testSubstrateRunConfig()
	cfg.Checkpoint = func(_ context.Context, step string) error {
		checkpoints = append(checkpoints, step)
		rec.record("checkpoint:" + step)
		return nil
	}
	cfg.OnResourceCreated = func(h api.ResourceHandle) {
		createdHandles = append(createdHandles, h)
		rec.record("created:" + h.Kind)
	}
	cfg.ObserveResourceCreated = func(h api.ResourceHandle) {
		observedHandles = append(observedHandles, h)
	}
	cfg.Progress = func(step, _ string) {
		progressSteps = append(progressSteps, step)
	}

	id, err := rt.Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}

	wantAtespace := substrateAtespaceName(cfg.ProjectID)
	gotAtespace, gotActorName, err := splitSubstrateID(id)
	if err != nil {
		t.Fatalf("splitSubstrateID(%q) error = %v", id, err)
	}
	if gotAtespace != wantAtespace {
		t.Fatalf("returned atespace = %q, want %q", gotAtespace, wantAtespace)
	}
	wantHandle := api.ResourceHandle{
		Kind:      api.ResourceKindSubstrateActor,
		Namespace: wantAtespace,
		Name:      gotActorName,
		UID:       fakeActorUID,
	}
	if !slices.Equal(checkpoints, []string{CheckpointStepActorTemplate, CheckpointStepActorCreate}) {
		t.Errorf("checkpoints = %v, want [%s %s]", checkpoints, CheckpointStepActorTemplate, CheckpointStepActorCreate)
	}
	if !slices.Equal(createdHandles, []api.ResourceHandle{wantHandle}) {
		t.Errorf("OnResourceCreated = %+v, want [%+v]", createdHandles, wantHandle)
	}
	if !slices.Equal(observedHandles, []api.ResourceHandle{wantHandle}) {
		t.Errorf("ObserveResourceCreated = %+v, want [%+v]", observedHandles, wantHandle)
	}
	for _, step := range []string{api.LaunchStepActorTemplate, api.LaunchStepContainerStart, api.LaunchStepStartupGate} {
		if !slices.Contains(progressSteps, step) {
			t.Errorf("progressSteps = %v, missing %q", progressSteps, step)
		}
	}
	var templateProgressCount int
	for _, s := range progressSteps {
		if s == api.LaunchStepActorTemplate {
			templateProgressCount++
		}
	}
	if templateProgressCount != 1 {
		t.Errorf("actor_template progress count = %d, want exactly 1 (steps=%v)", templateProgressCount, progressSteps)
	}

	// Verify exact causal ordering: checkpoint:actor_template before
	// CreateActorTemplate, and checkpoint:actor_create before CreateActor,
	// followed by created:substrate_actor before CreateActorEgressPolicy.
	calls := rec.list()
	idx := func(name string) int { return slices.Index(calls, name) }
	if idx("checkpoint:actor_template") >= idx("CreateActorTemplate") {
		t.Errorf("checkpoint:actor_template must precede CreateActorTemplate: %v", calls)
	}
	if idx("checkpoint:actor_create") >= idx("CreateActor") {
		t.Errorf("checkpoint:actor_create must precede CreateActor: %v", calls)
	}
	if idx("CreateActor") >= idx("created:substrate_actor") || idx("created:substrate_actor") >= idx("CreateActorEgressPolicy") {
		t.Errorf("created:substrate_actor must fall between CreateActor and CreateActorEgressPolicy: %v", calls)
	}

	// ListedObjectHandle must reproduce the exact handle recorded at launch.
	fc.listActors = func(*ateapipb.ListActorsRequest) (*ateapipb.ListActorsResponse, error) {
		return &ateapipb.ListActorsResponse{
			Actors: []*ateapipb.Actor{{
				Metadata: &ateapipb.ResourceMetadata{Atespace: wantAtespace, Name: gotActorName, Uid: fakeActorUID},
				Status:   &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
			}},
		}, nil
	}
	listed, err := rt.List(context.Background(), nil)
	if err != nil || len(listed) != 1 {
		t.Fatalf("List() = (%+v, %v), want 1 entry", listed, err)
	}
	if listed[0].ContainerID != id {
		t.Fatalf("listed ContainerID = %q, want %q", listed[0].ContainerID, id)
	}
	if got := rt.ListedObjectHandle(listed[0]); got != wantHandle {
		t.Errorf("ListedObjectHandle() = %+v, want %+v", got, wantHandle)
	}
}

func TestSubstrateRun_AsyncHooks_WarmTemplateSkipsTemplateCheckpoint(t *testing.T) {
	rec := &callRecorder{}
	rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
	defer closeServer()

	fc.getActorTemplate = func(req *ateapipb.GetActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		return &ateapipb.ActorTemplate{
			Metadata: &ateapipb.ResourceMetadata{
				Atespace: req.GetActorTemplate().GetAtespace(),
				Name:     req.GetActorTemplate().GetName(),
				Uid:      "tmpl-warm",
			},
			Status: &ateapipb.ActorTemplateStatus{
				GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{
					GoldenTag: &ateapipb.ObjectRef{Atespace: "ate-golden", Name: "golden-warm"},
				},
			},
		}, nil
	}

	var checkpoints []string
	cfg := testSubstrateRunConfig()
	cfg.Checkpoint = func(_ context.Context, step string) error {
		checkpoints = append(checkpoints, step)
		return nil
	}

	if _, err := rt.Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !slices.Equal(checkpoints, []string{CheckpointStepActorCreate}) {
		t.Errorf("warm template checkpoints = %v, want [%s]", checkpoints, CheckpointStepActorCreate)
	}
}

func TestSubstrateRun_AsyncHooks_AbortAtCheckpointsCreatesNothing(t *testing.T) {
	sentinel := errors.New("checkpoint aborted")

	t.Run("abort before CreateActorTemplate", func(t *testing.T) {
		rec := &callRecorder{}
		rt, _, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		cfg := testSubstrateRunConfig()
		cfg.Checkpoint = func(_ context.Context, step string) error {
			if step == CheckpointStepActorTemplate {
				return sentinel
			}
			return nil
		}
		_, err := rt.Run(context.Background(), cfg)
		if !errors.Is(err, sentinel) {
			t.Fatalf("Run() error = %v, want wrapped %v", err, sentinel)
		}
		for _, forbidden := range []string{"CreateActorTemplate", "CreateActor"} {
			if slices.Contains(rec.list(), forbidden) {
				t.Errorf("call trace %v must not contain %s after checkpoint abort", rec.list(), forbidden)
			}
		}
	})

	t.Run("abort before CreateActor", func(t *testing.T) {
		rec := &callRecorder{}
		rt, _, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		cfg := testSubstrateRunConfig()
		cfg.Checkpoint = func(_ context.Context, step string) error {
			if step == CheckpointStepActorCreate {
				return sentinel
			}
			return nil
		}
		_, err := rt.Run(context.Background(), cfg)
		if !errors.Is(err, sentinel) {
			t.Fatalf("Run() error = %v, want wrapped %v", err, sentinel)
		}
		if slices.Contains(rec.list(), "CreateActor") {
			t.Errorf("call trace %v must not contain CreateActor after checkpoint abort", rec.list())
		}
	})
}

func TestSubstrateRun_AsyncHooks_CancelDuringColdTemplatePoll(t *testing.T) {
	rec := &callRecorder{}
	rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
	defer closeServer()

	fc.createActorTemplate = func(req *ateapipb.CreateActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
		tmpl := req.GetActorTemplate()
		tmpl.Status = &ateapipb.ActorTemplateStatus{} // building, not ready yet
		return tmpl, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	rt.sleepCtx = func(c context.Context, _ time.Duration) error {
		cancel()
		return c.Err()
	}

	_, err := rt.Run(ctx, testSubstrateRunConfig())
	if err == nil {
		t.Fatal("Run() = nil, want cancellation error")
	}
	calls := rec.list()
	if slices.Contains(calls, "CreateActor") {
		t.Errorf("CreateActor must not be called after template-wait cancellation: %v", calls)
	}
	if slices.Contains(calls, "DeleteActorTemplate") {
		t.Errorf("shared in-progress ActorTemplate must not be deleted on caller cancellation: %v", calls)
	}
}

func TestSubstrateRun_AsyncHooks_FailureAfterCreateOwnership(t *testing.T) {
	for _, tc := range []struct {
		name              string
		setOnCreated      bool
		setObserveCreated bool
		wantInlineDelete  bool
	}{
		{"async OnResourceCreated skips inline delete", true, false, false},
		{"async both hooks skips inline delete", true, true, false},
		{"sync ObserveResourceCreated alone still cleans inline", false, true, true},
		{"sync no hooks cleans inline", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &callRecorder{}
			rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
			defer closeServer()

			fc.resumeActor = func(*ateapipb.ResumeActorRequest) (*ateapipb.ResumeActorResponse, error) {
				return nil, status.Error(codes.Unavailable, "worker pool busy")
			}

			cfg := testSubstrateRunConfig()
			if tc.setOnCreated {
				cfg.OnResourceCreated = func(api.ResourceHandle) {}
			}
			if tc.setObserveCreated {
				cfg.ObserveResourceCreated = func(api.ResourceHandle) {}
			}

			if _, err := rt.Run(context.Background(), cfg); err == nil {
				t.Fatal("Run() = nil, want ResumeActor error")
			}
			gotDelete := slices.Contains(rec.list(), "DeleteActor")
			if gotDelete != tc.wantInlineDelete {
				t.Errorf("DeleteActor called inline = %v, want %v (calls=%v)", gotDelete, tc.wantInlineDelete, rec.list())
			}
		})
	}
}

func TestSubstrateRun_AsyncHooks_BootstrapHijackStillDeletesImmediately(t *testing.T) {
	rec := &callRecorder{}
	rt, fc, fa, closeServer := newTestSubstrateHarness(t, rec)
	defer closeServer()

	fa.bootstrapStatus = http.StatusConflict
	var deletedUID string
	fc.deleteActor = func(req *ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
		deletedUID = req.GetOptions().GetUid()
		return &ateapipb.Actor{}, nil
	}

	cfg := testSubstrateRunConfig()
	cfg.OnResourceCreated = func(api.ResourceHandle) {}

	if _, err := rt.Run(context.Background(), cfg); err == nil {
		t.Fatal("Run() = nil, want bootstrap hijack error")
	}
	if !slices.Contains(rec.list(), "DeleteActor") {
		t.Fatalf("bootstrap hijack must delete compromised actor immediately even on async launch: %v", rec.list())
	}
	if deletedUID != fakeActorUID {
		t.Errorf("hijack DeleteActor UID = %q, want %q", deletedUID, fakeActorUID)
	}
}

func TestSubstrateRunResume_AsyncHooks(t *testing.T) {
	t.Run("happy path checkpoints launching and never calls OnResourceCreated", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, fa, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		fa.healthzState = healthzRunning
		cfg := testSubstrateRunConfig()
		atespace := substrateAtespaceName(cfg.ProjectID)
		recordSubstrateAgentStateForTest(rt, atespace+"/"+cfg.Name, "suspended-uid-1", "tok-resume", cfg)

		fc.getActor = func(req *ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{
					Atespace: req.GetActor().GetAtespace(),
					Name:     req.GetActor().GetName(),
					Uid:      "suspended-uid-1",
				},
				Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
			}, nil
		}
		fc.resumeActor = func(*ateapipb.ResumeActorRequest) (*ateapipb.ResumeActorResponse, error) {
			return &ateapipb.ResumeActorResponse{
				Actor: &ateapipb.Actor{
					Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
				},
			}, nil
		}

		var checkpoints []string
		var createdCount int
		var progress []string
		cfg.Resume = true
		cfg.Checkpoint = func(_ context.Context, step string) error {
			checkpoints = append(checkpoints, step)
			rec.record("checkpoint:" + step)
			return nil
		}
		cfg.OnResourceCreated = func(api.ResourceHandle) {
			createdCount++
		}
		cfg.Progress = func(step, _ string) {
			progress = append(progress, step)
		}

		if _, err := rt.Run(context.Background(), cfg); err != nil {
			t.Fatalf("Run(Resume=true) error = %v", err)
		}
		if !slices.Equal(checkpoints, []string{CheckpointStepLaunching}) {
			t.Errorf("resume checkpoints = %v, want [%s]", checkpoints, CheckpointStepLaunching)
		}
		if createdCount != 0 {
			t.Errorf("resume OnResourceCreated count = %d, want 0", createdCount)
		}
		calls := rec.list()
		if slices.Index(calls, "checkpoint:launching") >= slices.Index(calls, "ResumeActor") {
			t.Errorf("checkpoint:launching must precede ResumeActor: %v", calls)
		}
		if !slices.Contains(progress, api.LaunchStepContainerStart) || !slices.Contains(progress, api.LaunchStepStartupGate) {
			t.Errorf("resume progress = %v, want container_start and startup_gate", progress)
		}
	})

	t.Run("abort at checkpoint leaves suspended actor untouched", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		cfg := testSubstrateRunConfig()
		atespace := substrateAtespaceName(cfg.ProjectID)
		recordSubstrateAgentStateForTest(rt, atespace+"/"+cfg.Name, "suspended-uid-1", "tok-resume", cfg)

		fc.getActor = func(req *ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{
					Atespace: req.GetActor().GetAtespace(),
					Name:     req.GetActor().GetName(),
					Uid:      "suspended-uid-1",
				},
				Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED},
			}, nil
		}

		sentinel := errors.New("resume aborted")
		cfg.Resume = true
		cfg.Checkpoint = func(_ context.Context, _ string) error { return sentinel }

		_, err := rt.Run(context.Background(), cfg)
		if !errors.Is(err, sentinel) {
			t.Fatalf("Run(Resume=true) error = %v, want %v", err, sentinel)
		}
		for _, forbidden := range []string{"UpdateActorEgressPolicy", "CreateActorEgressPolicy", "ResumeActor", "DeleteActor"} {
			if slices.Contains(rec.list(), forbidden) {
				t.Errorf("aborted resume must not call %s: %v", forbidden, rec.list())
			}
		}
	})

	t.Run("waitRunning failure after ResumeActor waits out RESUMING and Aborted lease before suspending", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		cfg := testSubstrateRunConfig()
		atespace := substrateAtespaceName(cfg.ProjectID)
		recordSubstrateAgentStateForTest(rt, atespace+"/"+cfg.Name, "suspended-uid-2", "tok-resume", cfg)

		actorState := ateapipb.ActorState_ACTOR_STATE_SUSPENDED
		var getCallsAfterResume int
		fc.getActor = func(req *ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			if actorState == ateapipb.ActorState_ACTOR_STATE_RESUMING {
				getCallsAfterResume++
				// First GetActor inside waitRunning + first poll inside
				// resuspendAfterFailedResume observe RESUMING; subsequent poll
				// observes RUNNING (matching Substrate v1 settling).
				if getCallsAfterResume >= 3 {
					actorState = ateapipb.ActorState_ACTOR_STATE_RUNNING
				}
			}
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{
					Atespace: req.GetActor().GetAtespace(),
					Name:     req.GetActor().GetName(),
					Uid:      "suspended-uid-2",
				},
				Status: &ateapipb.ActorStatus{State: actorState},
			}, nil
		}
		fc.resumeActor = func(*ateapipb.ResumeActorRequest) (*ateapipb.ResumeActorResponse, error) {
			actorState = ateapipb.ActorState_ACTOR_STATE_RESUMING
			return &ateapipb.ResumeActorResponse{
				Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: actorState}},
			}, nil
		}
		var suspendCalls int
		fc.suspendActor = func(*ateapipb.SuspendActorRequest) (*ateapipb.SuspendActorResponse, error) {
			suspendCalls++
			// Enforce real Substrate v1 precondition: SuspendActor rejects
			// RESUMING with FailedPrecondition and returns Aborted on transient
			// ResumeActor lease contention.
			if actorState != ateapipb.ActorState_ACTOR_STATE_RUNNING {
				t.Errorf("SuspendActor called while state=%s, want ACTOR_STATE_RUNNING", actorState)
				return nil, status.Error(codes.FailedPrecondition, "actor is resuming")
			}
			if suspendCalls == 1 {
				return nil, status.Error(codes.Aborted, "another operation holds actor lease")
			}
			actorState = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
			return &ateapipb.SuspendActorResponse{}, nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		rt.sleepCtx = func(c context.Context, _ time.Duration) error {
			cancel()
			return c.Err()
		}

		cfg.Resume = true
		if _, err := rt.Run(ctx, cfg); err == nil {
			t.Fatal("Run(Resume=true) = nil, want cancellation error during waitRunning")
		}
		if suspendCalls != 2 || actorState != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
			t.Errorf("after waitRunning cancel: suspendCalls=%d state=%s, want 2 (1 Aborted retry + 1 success) and SUSPENDED", suspendCalls, actorState)
		}
	})

	t.Run("resuspendAfterFailedResume skips replacement actor with different UID", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, fa, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		fa.healthzState = "init-failed"
		cfg := testSubstrateRunConfig()
		atespace := substrateAtespaceName(cfg.ProjectID)
		recordSubstrateAgentStateForTest(rt, atespace+"/"+cfg.Name, "suspended-uid-old", "tok-resume", cfg)

		var getCalls int
		fc.getActor = func(req *ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			getCalls++
			uid := "suspended-uid-old"
			st := ateapipb.ActorState_ACTOR_STATE_SUSPENDED
			if getCalls > 1 {
				// Simulate a replacement actor taking over the same name
				// before best-effort re-suspend runs.
				uid = "replacement-uid-new"
				st = ateapipb.ActorState_ACTOR_STATE_RUNNING
			}
			return &ateapipb.Actor{
				Metadata: &ateapipb.ResourceMetadata{
					Atespace: req.GetActor().GetAtespace(),
					Name:     req.GetActor().GetName(),
					Uid:      uid,
				},
				Status: &ateapipb.ActorStatus{State: st},
			}, nil
		}
		fc.resumeActor = func(*ateapipb.ResumeActorRequest) (*ateapipb.ResumeActorResponse, error) {
			return &ateapipb.ResumeActorResponse{
				Actor: &ateapipb.Actor{Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING}},
			}, nil
		}
		var suspendCalls int
		fc.suspendActor = func(*ateapipb.SuspendActorRequest) (*ateapipb.SuspendActorResponse, error) {
			suspendCalls++
			return &ateapipb.SuspendActorResponse{}, nil
		}

		cfg.Resume = true
		if _, err := rt.Run(context.Background(), cfg); err == nil {
			t.Fatal("Run(Resume=true) = nil, want unhealthy healthz error")
		}
		if suspendCalls != 0 {
			t.Errorf("suspendCalls = %d, want 0 when actor was replaced by a different UID", suspendCalls)
		}
	})
}

func TestSubstrateDeleteResource(t *testing.T) {
	t.Run("deletes egress policy before actor with UID preconditions and clears state", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		const atespace, actorName, actorUID, epUID = "scion-proj1", "my-agent", "uid-1", "ep-uid-1"
		id := atespace + "/" + actorName
		recordSubstrateAgentStateForTest(rt, id, actorUID, "tok-1", testSubstrateRunConfig())
		rt.recordActorEgressUID(actorUID, epUID)

		var gotEPUID, gotActorUID string
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: actorUID}}, nil
		}
		fc.deleteActorEgressPolicy = func(req *ateapipb.DeleteActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
			gotEPUID = req.GetOptions().GetUid()
			return &ateapipb.EgressPolicy{}, nil
		}
		fc.deleteActor = func(req *ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
			gotActorUID = req.GetOptions().GetUid()
			return &ateapipb.Actor{}, nil
		}

		err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind:      api.ResourceKindSubstrateActor,
			Namespace: atespace,
			Name:      actorName,
			UID:       actorUID,
		})
		if err != nil {
			t.Fatalf("DeleteResource() error = %v", err)
		}
		calls := rec.list()
		if slices.Index(calls, "DeleteActorEgressPolicy") < 0 || slices.Index(calls, "DeleteActor") < 0 ||
			slices.Index(calls, "DeleteActorEgressPolicy") >= slices.Index(calls, "DeleteActor") {
			t.Fatalf("DeleteActorEgressPolicy must run before DeleteActor: %v", calls)
		}
		if gotEPUID != epUID {
			t.Errorf("egress delete UID = %q, want %q", gotEPUID, epUID)
		}
		if gotActorUID != actorUID {
			t.Errorf("actor delete UID = %q, want %q", gotActorUID, actorUID)
		}

		substrateAgentStateMu.Lock()
		_, hasTok := substrateControlTokens[id]
		_, hasRec := substrateAgentRecords[actorUID]
		_, hasEP := substrateActorEgressUIDs[actorUID]
		substrateAgentStateMu.Unlock()
		if hasTok || hasRec || hasEP {
			t.Errorf("in-memory state leaked after DeleteResource: tok=%v rec=%v ep=%v", hasTok, hasRec, hasEP)
		}
	})

	t.Run("UID mismatch skips deletion and preserves newer actor token", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		const atespace, actorName = "scion-proj1", "my-agent"
		id := atespace + "/" + actorName
		recordSubstrateAgentStateForTest(rt, id, "uid-old", "tok-old", testSubstrateRunConfig())
		recordSubstrateAgentStateForTest(rt, id, "uid-new", "tok-new", testSubstrateRunConfig())

		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: "uid-new"}}, nil
		}

		err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind:      api.ResourceKindSubstrateActor,
			Namespace: atespace,
			Name:      actorName,
			UID:       "uid-old",
		})
		if err != nil {
			t.Fatalf("DeleteResource(stale UID) error = %v, want nil", err)
		}
		if slices.Contains(rec.list(), "DeleteActorEgressPolicy") || slices.Contains(rec.list(), "DeleteActor") {
			t.Fatalf("must not delete recreated actor or its egress policy: %v", rec.list())
		}

		substrateAgentStateMu.Lock()
		tok := substrateControlTokens[id]
		_, hasOldRec := substrateAgentRecords["uid-old"]
		_, hasNewRec := substrateAgentRecords["uid-new"]
		substrateAgentStateMu.Unlock()
		if tok != "tok-new" || hasOldRec || !hasNewRec {
			t.Errorf("state after stale DeleteResource: tok=%q hasOld=%v hasNew=%v", tok, hasOldRec, hasNewRec)
		}
	})

	t.Run("NotFound, Aborted, and FailedPrecondition UID conflicts return nil safely", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			wire func(fc *fakeControlClient)
		}{
			{
				name: "GetActor NotFound",
				wire: func(fc *fakeControlClient) {
					fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
						return nil, status.Error(codes.NotFound, "gone")
					}
				},
			},
			{
				name: "DeleteActor Aborted on UID replacement",
				wire: func(fc *fakeControlClient) {
					var getCalls int
					recordActorEgressUID("uid-old", "ep-old")
					fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
						getCalls++
						uid := "uid-old"
						if getCalls > 1 {
							uid = "uid-new"
						}
						return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p", Name: "a", Uid: uid}}, nil
					}
					fc.deleteActor = func(*ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
						return nil, status.Error(codes.Aborted, "actor uid conflict")
					}
				},
			},
			{
				name: "DeleteActor FailedPrecondition on UID replacement",
				wire: func(fc *fakeControlClient) {
					var getCalls int
					recordActorEgressUID("uid-old", "ep-old")
					fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
						getCalls++
						uid := "uid-old"
						if getCalls > 1 {
							uid = "uid-new"
						}
						return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p", Name: "a", Uid: uid}}, nil
					}
					fc.deleteActor = func(*ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
						return nil, status.Error(codes.FailedPrecondition, "uid changed")
					}
				},
			},
			{
				name: "DeleteActorEgressPolicy Aborted on replaced actor",
				wire: func(fc *fakeControlClient) {
					var getCalls int
					recordActorEgressUID("uid-old", "ep-old")
					fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
						getCalls++
						uid := "uid-old"
						if getCalls > 1 {
							uid = "uid-new"
						}
						return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p", Name: "a", Uid: uid}}, nil
					}
					fc.deleteActorEgressPolicy = func(*ateapipb.DeleteActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
						return nil, status.Error(codes.Aborted, "egress policy uid conflict")
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := &callRecorder{}
				rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
				defer closeServer()
				tc.wire(fc)

				recordSubstrateAgentStateForTest(rt, "scion-p/a", "uid-new", "tok-new", testSubstrateRunConfig())
				err := rt.DeleteResource(context.Background(), api.ResourceHandle{
					Kind: api.ResourceKindSubstrateActor, Namespace: "scion-p", Name: "a", UID: "uid-old",
				})
				if err != nil {
					t.Fatalf("DeleteResource() = %v, want nil", err)
				}
				substrateAgentStateMu.Lock()
				tok := substrateControlTokens["scion-p/a"]
				substrateAgentStateMu.Unlock()
				if tok != "tok-new" {
					t.Errorf("newer actor control token = %q, want tok-new", tok)
				}
			})
		}
	})

	t.Run("DeleteActor Aborted with same UID retries transient lease contention and succeeds", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		recordActorEgressUID("uid-live", "ep-live")
		recordSubstrateAgentStateForTest(rt, "scion-p/a", "uid-live", "tok-live", testSubstrateRunConfig())
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p", Name: "a", Uid: "uid-live"}}, nil
		}
		var deleteCalls int
		fc.deleteActor = func(*ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
			deleteCalls++
			if deleteCalls < 3 {
				return nil, status.Error(codes.Aborted, "another operation holds actor lease")
			}
			return &ateapipb.Actor{}, nil
		}
		if err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind: api.ResourceKindSubstrateActor, Namespace: "scion-p", Name: "a", UID: "uid-live",
		}); err != nil {
			t.Fatalf("DeleteResource(transient Aborted) error = %v, want nil after retry", err)
		}
		if deleteCalls != 3 {
			t.Errorf("deleteCalls = %d, want 3 (2 Aborted retries + 1 success)", deleteCalls)
		}
	})

	t.Run("DeleteActor persistent Aborted with same UID returns error after retry cap", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		recordActorEgressUID("uid-live", "ep-live")
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p", Name: "a", Uid: "uid-live"}}, nil
		}
		var deleteCalls int
		fc.deleteActor = func(*ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
			deleteCalls++
			return nil, status.Error(codes.Aborted, "another operation holds actor lease")
		}
		err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind: api.ResourceKindSubstrateActor, Namespace: "scion-p", Name: "a", UID: "uid-live",
		})
		if err == nil {
			t.Fatal("DeleteResource(persistent Aborted with same UID) = nil, want error for boot recovery")
		}
		if deleteCalls != maxActorDeleteLeaseRetries+1 {
			t.Errorf("deleteCalls = %d, want %d", deleteCalls, maxActorDeleteLeaseRetries+1)
		}
	})

	t.Run("DeleteActorEgressPolicy Aborted on stale cache recovers via GetActorEgressPolicy in-call", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		recordActorEgressUID("uid-live", "ep-stale")
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p", Name: "a", Uid: "uid-live"}}, nil
		}
		fc.getActorEgressPolicy = func(*ateapipb.GetActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
			return &ateapipb.EgressPolicy{Metadata: &ateapipb.ResourceMetadata{Name: substrateEgressPolicyName, Uid: "ep-fresh"}}, nil
		}
		var seenEPUIDs []string
		fc.deleteActorEgressPolicy = func(req *ateapipb.DeleteActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
			uid := req.GetOptions().GetUid()
			seenEPUIDs = append(seenEPUIDs, uid)
			if uid == "ep-stale" {
				return nil, status.Error(codes.Aborted, "policy uid mismatch")
			}
			return &ateapipb.EgressPolicy{}, nil
		}
		if err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind: api.ResourceKindSubstrateActor, Namespace: "scion-p", Name: "a", UID: "uid-live",
		}); err != nil {
			t.Fatalf("DeleteResource(stale cached egress UID) = %v, want nil after cold-cache retry", err)
		}
		if !slices.Equal(seenEPUIDs, []string{"ep-stale", "ep-fresh"}) {
			t.Errorf("DeleteActorEgressPolicy UIDs = %v, want [ep-stale ep-fresh]", seenEPUIDs)
		}
	})

	t.Run("DeleteActorEgressPolicy persistent Aborted after cold-cache lookup returns error", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		recordActorEgressUID("uid-live", "ep-stale")
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: "scion-p", Name: "a", Uid: "uid-live"}}, nil
		}
		fc.getActorEgressPolicy = func(*ateapipb.GetActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
			return &ateapipb.EgressPolicy{Metadata: &ateapipb.ResourceMetadata{Name: substrateEgressPolicyName, Uid: "ep-fresh"}}, nil
		}
		fc.deleteActorEgressPolicy = func(*ateapipb.DeleteActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
			return nil, status.Error(codes.Aborted, "policy uid mismatch")
		}
		if err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind: api.ResourceKindSubstrateActor, Namespace: "scion-p", Name: "a", UID: "uid-live",
		}); err == nil {
			t.Fatal("DeleteResource(persistent egress Aborted) = nil, want error for retry")
		}
		if got := recordedEgressPolicyUID("uid-live"); got != "" {
			t.Errorf("stale cached policy UID = %q, want cleared", got)
		}
	})

	t.Run("actor disappearing during egress cleanup clears local control token", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		const atespace, actorName, actorUID = "scion-p", "a", "uid-gone"
		recordSubstrateAgentStateForTest(rt, atespace+"/"+actorName, actorUID, "tok-gone", testSubstrateRunConfig())
		var getCalls int
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			getCalls++
			if getCalls == 1 {
				return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: actorUID}}, nil
			}
			return nil, status.Error(codes.NotFound, "deleted concurrently")
		}
		fc.getActorEgressPolicy = func(*ateapipb.GetActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
			return &ateapipb.EgressPolicy{Metadata: &ateapipb.ResourceMetadata{Name: substrateEgressPolicyName, Uid: "ep-1"}}, nil
		}
		if err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind: api.ResourceKindSubstrateActor, Namespace: atespace, Name: actorName, UID: actorUID,
		}); err != nil {
			t.Fatalf("DeleteResource(NotFound during egress re-verify) = %v, want nil", err)
		}
		substrateAgentStateMu.Lock()
		_, hasTok := substrateControlTokens[atespace+"/"+actorName]
		_, hasRec := substrateAgentRecords[actorUID]
		substrateAgentStateMu.Unlock()
		if hasTok || hasRec {
			t.Errorf("expected local token and record cleared on NotFound: hasTok=%v hasRec=%v", hasTok, hasRec)
		}
	})

	t.Run("cleanupFailedActor retries transient same-UID Aborted until DeleteActor succeeds", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		const atespace, actorName, actorUID = "scion-p", "a", "uid-sync"
		recordSubstrateAgentStateForTest(rt, atespace+"/"+actorName, actorUID, "tok-sync", testSubstrateRunConfig())
		recordActorEgressUID(actorUID, "ep-sync")
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: actorUID}}, nil
		}
		var deleteCalls int
		fc.deleteActor = func(*ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
			deleteCalls++
			if deleteCalls < 3 {
				return nil, status.Error(codes.Aborted, "lease held by ResumeActor")
			}
			return &ateapipb.Actor{}, nil
		}

		rt.cleanupFailedActor(atespace, actorName, actorUID)
		if deleteCalls != 3 {
			t.Errorf("cleanupFailedActor deleteCalls = %d, want 3", deleteCalls)
		}
		substrateAgentStateMu.Lock()
		_, hasTok := substrateControlTokens[atespace+"/"+actorName]
		_, hasRec := substrateAgentRecords[actorUID]
		substrateAgentStateMu.Unlock()
		if hasTok || hasRec {
			t.Errorf("expected local state cleared after cleanupFailedActor retry: hasTok=%v hasRec=%v", hasTok, hasRec)
		}
	})

	t.Run("boot recovery fetches policy UID and re-verifies actor UID", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		// Intentionally do NOT seed substrateActorEgressUIDs (cold cache after restart).
		const atespace, actorName, actorUID, epUID = "scion-proj1", "my-agent", "uid-boot", "ep-uid-boot"
		var gotEPUID, gotActorUID string
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: actorUID}}, nil
		}
		fc.getActorEgressPolicy = func(*ateapipb.GetActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
			return &ateapipb.EgressPolicy{Metadata: &ateapipb.ResourceMetadata{Name: substrateEgressPolicyName, Uid: epUID}}, nil
		}
		fc.deleteActorEgressPolicy = func(req *ateapipb.DeleteActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
			gotEPUID = req.GetOptions().GetUid()
			return &ateapipb.EgressPolicy{}, nil
		}
		fc.deleteActor = func(req *ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
			gotActorUID = req.GetOptions().GetUid()
			return &ateapipb.Actor{}, nil
		}

		err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind: api.ResourceKindSubstrateActor, Namespace: atespace, Name: actorName, UID: actorUID,
		})
		if err != nil {
			t.Fatalf("DeleteResource(boot recovery) error = %v", err)
		}
		if gotEPUID != epUID || gotActorUID != actorUID {
			t.Errorf("delete preconditions = (ep=%q, actor=%q), want (%q, %q)", gotEPUID, gotActorUID, epUID, actorUID)
		}
		calls := rec.list()
		if slices.Index(calls, "GetActorEgressPolicy") < 0 ||
			slices.Index(calls, "GetActorEgressPolicy") >= slices.Index(calls, "DeleteActorEgressPolicy") {
			t.Errorf("expected GetActorEgressPolicy before DeleteActorEgressPolicy: %v", calls)
		}
	})

	t.Run("boot recovery aborts egress delete if actor replaced before re-verify", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		const atespace, actorName = "scion-proj1", "my-agent"
		recordSubstrateAgentStateForTest(rt, atespace+"/"+actorName, "uid-new", "tok-new", testSubstrateRunConfig())

		var getActorCalls int
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			getActorCalls++
			if getActorCalls == 1 {
				return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: "uid-old"}}, nil
			}
			// Replacement actor created before GetActor re-verification.
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: actorName, Uid: "uid-new"}}, nil
		}
		fc.getActorEgressPolicy = func(*ateapipb.GetActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
			return &ateapipb.EgressPolicy{Metadata: &ateapipb.ResourceMetadata{Name: substrateEgressPolicyName, Uid: "ep-uid-new"}}, nil
		}

		err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind: api.ResourceKindSubstrateActor, Namespace: atespace, Name: actorName, UID: "uid-old",
		})
		if err != nil {
			t.Fatalf("DeleteResource(raced replacement) = %v, want nil", err)
		}
		if slices.Contains(rec.list(), "DeleteActorEgressPolicy") || slices.Contains(rec.list(), "DeleteActor") {
			t.Fatalf("must not delete replacement actor or policy when UID changed before re-verify: %v", rec.list())
		}
		substrateAgentStateMu.Lock()
		tok := substrateControlTokens[atespace+"/"+actorName]
		substrateAgentStateMu.Unlock()
		if tok != "tok-new" {
			t.Errorf("replacement control token = %q, want tok-new", tok)
		}
	})

	t.Run("invalid handles, nil client, and transient errors fail explicitly", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()

		if err := (&SubstrateRuntime{}).DeleteResource(context.Background(), api.ResourceHandle{
			Kind: api.ResourceKindSubstrateActor, Namespace: "scion-p", Name: "a", UID: "u1",
		}); err == nil {
			t.Error("DeleteResource on nil-client runtime = nil, want error")
		}

		for _, h := range []api.ResourceHandle{
			{Kind: api.ResourceKindPod, Namespace: "scion-p", Name: "a", UID: "u1"},
			{Kind: api.ResourceKindSubstrateActor, Namespace: "scion-p", Name: "a", UID: ""},
			{Kind: api.ResourceKindSubstrateActor, Namespace: "", Name: "a", UID: "u1"},
			{Kind: api.ResourceKindSubstrateActor, Namespace: "scion-p", Name: "", UID: "u1"},
		} {
			if err := rt.DeleteResource(context.Background(), h); err == nil {
				t.Errorf("DeleteResource(%+v) = nil, want validation error", h)
			}
		}

		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return nil, status.Error(codes.Unavailable, "api down")
		}
		if err := rt.DeleteResource(context.Background(), api.ResourceHandle{
			Kind: api.ResourceKindSubstrateActor, Namespace: "scion-p", Name: "a", UID: "u1",
		}); err == nil {
			t.Fatal("DeleteResource(transient error) = nil, want error")
		}
	})
}

func TestSubstrateResourceAbsent(t *testing.T) {
	h := api.ResourceHandle{
		Kind:      api.ResourceKindSubstrateActor,
		Namespace: "scion-p",
		Name:      "a",
		UID:       "uid-1",
	}

	t.Run("matching UID is present", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: h.Namespace, Name: h.Name, Uid: "uid-1"}}, nil
		}
		absent, err := rt.ResourceAbsent(context.Background(), h)
		if err != nil || absent {
			t.Fatalf("ResourceAbsent() = (%v, %v), want (false, nil)", absent, err)
		}
	})

	t.Run("different UID is absent", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return &ateapipb.Actor{Metadata: &ateapipb.ResourceMetadata{Atespace: h.Namespace, Name: h.Name, Uid: "uid-2"}}, nil
		}
		absent, err := rt.ResourceAbsent(context.Background(), h)
		if err != nil || !absent {
			t.Fatalf("ResourceAbsent() = (%v, %v), want (true, nil)", absent, err)
		}
	})

	t.Run("NotFound is absent", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return nil, status.Error(codes.NotFound, "not found")
		}
		absent, err := rt.ResourceAbsent(context.Background(), h)
		if err != nil || !absent {
			t.Fatalf("ResourceAbsent() = (%v, %v), want (true, nil)", absent, err)
		}
	})

	t.Run("transient, nil-client, and invalid errors propagate", func(t *testing.T) {
		rec := &callRecorder{}
		rt, fc, _, closeServer := newTestSubstrateHarness(t, rec)
		defer closeServer()
		if _, err := (&SubstrateRuntime{}).ResourceAbsent(context.Background(), h); err == nil {
			t.Fatal("expected error for nil-client runtime")
		}
		if _, err := rt.ResourceAbsent(context.Background(), api.ResourceHandle{Kind: api.ResourceKindPod, Namespace: "ns", Name: "p", UID: "u"}); err == nil {
			t.Fatal("expected error for wrong kind")
		}
		if _, err := rt.ResourceAbsent(context.Background(), api.ResourceHandle{Kind: api.ResourceKindSubstrateActor, Namespace: "ns", Name: "p"}); err == nil {
			t.Fatal("expected error for missing UID")
		}
		fc.getActor = func(*ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
			return nil, status.Error(codes.DeadlineExceeded, "timeout")
		}
		if _, err := rt.ResourceAbsent(context.Background(), h); err == nil {
			t.Fatal("expected transient error to propagate")
		}
	})
}

// Keep unused sync import guard unnecessary if sync is used; verify concurrent
// template use refcounting safely under -race.
func TestAcquireSubstrateTemplateUse_ConcurrentSafety(t *testing.T) {
	resetSubstrateAgentStateForTest(t)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	const endpoint = "api.cluster-a:443"
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rel := acquireSubstrateTemplateUse(endpoint, "scion-proj", "scion-aaaa1111bbbb", now.Add(time.Duration(i)*time.Second))
			rel(now.Add(time.Duration(i+1) * time.Second))
			rel(now.Add(time.Duration(i+2) * time.Second)) // idempotent second release
		}(i)
	}
	wg.Wait()
	if isSubstrateTemplateInFlight(substrateTemplateUsageKey(endpoint, "scion-proj", "scion-aaaa1111bbbb")) {
		t.Fatal("template still marked in-flight after all releases completed")
	}
}
