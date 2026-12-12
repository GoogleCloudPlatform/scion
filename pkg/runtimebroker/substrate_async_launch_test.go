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
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	ateapipb "github.com/GoogleCloudPlatform/scion/third_party/ateapipb"
)

// asyncSubstrateFakeControlClient extends fakeSubstrateControlClient with
// controllable cold-template readiness and egress-policy deletion tracking for
// end-to-end broker async launch tests.
type asyncSubstrateFakeControlClient struct {
	*fakeSubstrateControlClient

	tmplMu          sync.Mutex
	tmplCreated     bool
	tmplReady       bool
	tmplCreateBlock chan struct{} // when non-nil, CreateActorTemplate signals and waits for release or ctx.Done
	tmplCreatedCh   chan struct{}
	deleteEgress    []*ateapipb.DeleteActorEgressPolicyRequest
	resumeBlock     chan struct{}
	resumeStartedCh chan struct{}
}

func (f *asyncSubstrateFakeControlClient) GetActorTemplate(ctx context.Context, in *ateapipb.GetActorTemplateRequest, opts ...grpc.CallOption) (*ateapipb.ActorTemplate, error) {
	f.tmplMu.Lock()
	created := f.tmplCreated
	ready := f.tmplReady
	f.tmplMu.Unlock()
	if !created {
		return nil, status.Error(codes.NotFound, "not found")
	}
	tmpl := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace: in.GetActorTemplate().GetAtespace(),
			Name:     in.GetActorTemplate().GetName(),
			Uid:      "tmpl-uid-1",
		},
		Status: &ateapipb.ActorTemplateStatus{},
	}
	if ready {
		tmpl.Status.GoldenSnapshotStatus = &ateapipb.GoldenSnapshotStatus{
			GoldenTag: &ateapipb.ObjectRef{Atespace: "ate-golden", Name: "golden-1"},
		}
	}
	return tmpl, nil
}

func (f *asyncSubstrateFakeControlClient) CreateActorTemplate(ctx context.Context, in *ateapipb.CreateActorTemplateRequest, opts ...grpc.CallOption) (*ateapipb.ActorTemplate, error) {
	f.tmplMu.Lock()
	f.tmplCreated = true
	ready := f.tmplReady
	block := f.tmplCreateBlock
	createdCh := f.tmplCreatedCh
	f.tmplMu.Unlock()

	if createdCh != nil {
		select {
		case <-createdCh:
		default:
			close(createdCh)
		}
	}
	if block != nil {
		select {
		case <-block:
			f.tmplMu.Lock()
			ready = f.tmplReady
			f.tmplMu.Unlock()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	tmpl := in.GetActorTemplate()
	tmpl.Metadata.Uid = "tmpl-uid-1"
	tmpl.Status = &ateapipb.ActorTemplateStatus{}
	if ready {
		tmpl.Status.GoldenSnapshotStatus = &ateapipb.GoldenSnapshotStatus{
			GoldenTag: &ateapipb.ObjectRef{Atespace: "ate-golden", Name: "golden-1"},
		}
	}
	return tmpl, nil
}

func (f *asyncSubstrateFakeControlClient) ResumeActor(ctx context.Context, in *ateapipb.ResumeActorRequest, opts ...grpc.CallOption) (*ateapipb.ResumeActorResponse, error) {
	if f.resumeStartedCh != nil {
		select {
		case <-f.resumeStartedCh:
		default:
			close(f.resumeStartedCh)
		}
	}
	if f.resumeBlock != nil {
		select {
		case <-f.resumeBlock:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &ateapipb.ResumeActorResponse{
		Actor: &ateapipb.Actor{
			Status: &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
		},
	}, nil
}

func (f *asyncSubstrateFakeControlClient) DeleteActorEgressPolicy(ctx context.Context, in *ateapipb.DeleteActorEgressPolicyRequest, opts ...grpc.CallOption) (*ateapipb.EgressPolicy, error) {
	f.tmplMu.Lock()
	f.deleteEgress = append(f.deleteEgress, in)
	f.tmplMu.Unlock()
	return &ateapipb.EgressPolicy{}, nil
}

func (f *asyncSubstrateFakeControlClient) egressDeletes() []*ateapipb.DeleteActorEgressPolicyRequest {
	f.tmplMu.Lock()
	defer f.tmplMu.Unlock()
	return append([]*ateapipb.DeleteActorEgressPolicyRequest(nil), f.deleteEgress...)
}

// substrateAsyncBrokerManager drives a real *runtime.SubstrateRuntime through
// agent.AgentManager so POST /api/v1/agents exercises runLaunch, launchSender,
// SubstrateRuntime.Run, and AgentManager.CleanupLaunch end-to-end without
// requiring a local harness or workspace checkout.
type substrateAsyncBrokerManager struct {
	*asyncManager
	am agent.Manager
	rt *runtime.SubstrateRuntime
}

func (m *substrateAsyncBrokerManager) managerRuntime() runtime.Runtime { return m.rt }

func (m *substrateAsyncBrokerManager) Start(ctx context.Context, opts api.StartOptions) (*api.AgentInfo, error) {
	cfg := runtime.RunConfig{
		Name:                   opts.Name,
		ProjectID:              "550e8400-e29b-41d4-a716-446655440000",
		Image:                  "us-docker.pkg.dev/proj/repo/scion-agent@sha256:" + strings.Repeat("a", 64),
		UnixUsername:           "scion",
		NoAuth:                 true,
		Labels:                 map[string]string{"scion.name": opts.Name, "scion.agent": "true"},
		Checkpoint:             opts.Checkpoint,
		OnResourceCreated:      opts.OnResourceCreated,
		ObserveResourceCreated: opts.ObserveResourceCreated,
		Progress:               opts.Progress,
	}
	id, err := m.rt.Run(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &api.AgentInfo{
		ID:          opts.Name,
		Name:        opts.Name,
		ContainerID: id,
		Phase:       "running",
		Runtime:     m.rt.Name(),
	}, nil
}

func (m *substrateAsyncBrokerManager) CleanupLaunch(ctx context.Context, handles []agent.ResourceHandle) error {
	return m.am.CleanupLaunch(ctx, handles)
}

func TestSubstrateAsyncCreate_ColdTemplateBuildReturnsLaunchPendingAndCompletes(t *testing.T) {
	t.Cleanup(runtime.WipeSubstrateAgentStateForTest())
	t.Cleanup(runtime.ResetSubstrateTemplateUsageForTest())

	actorSrv := newFakeSubstrateActorServer()
	t.Cleanup(actorSrv.Close)

	fc := &asyncSubstrateFakeControlClient{
		fakeSubstrateControlClient: newFakeSubstrateControlClient(&substrateEgressRecorder{}),
		tmplCreateBlock:            make(chan struct{}),
		tmplCreatedCh:              make(chan struct{}),
	}
	rt := runtime.NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(actorSrv.URL), nil, config.V1SubstrateConfig{
		SnapshotStorage: "gs://bucket/prefix/",
		BootstrapAuth:   config.SubstrateBootstrapAuthFirstWins,
	})
	am := agent.NewManager(rt)
	t.Cleanup(am.Close)

	mgr := &substrateAsyncBrokerManager{asyncManager: newAsyncManager(), am: am, rt: rt}
	srv, rtb := newAsyncTestServer(t, mgr)
	srv.launchTimingOverride = &launchTimings{
		reportMinBackoff:    5 * time.Millisecond,
		reportMaxBackoff:    10 * time.Millisecond,
		keepaliveMinBackoff: 5 * time.Millisecond,
		keepaliveMaxBackoff: 10 * time.Millisecond,
		progressInterval:    5 * time.Millisecond,
	}

	// POST /api/v1/agents must return 201 {launchPending: true} immediately
	// while the cold ActorTemplate build is still blocked.
	w := postCreate(t, srv, asyncCreateBody("cold-agent", "L-sub-cold"))
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	resp := decodeCreateResponse(t, w)
	if !resp.LaunchPending || resp.LaunchID != "L-sub-cold" {
		t.Fatalf("expected LaunchPending=true, LaunchID=L-sub-cold; got %+v", resp)
	}

	// Wait until the background launch reaches the cold CreateActorTemplate call.
	select {
	case <-fc.tmplCreatedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("background async launch did not reach CreateActorTemplate")
	}

	// Unblock template build and mark golden snapshot ready.
	fc.tmplMu.Lock()
	fc.tmplReady = true
	fc.tmplMu.Unlock()
	close(fc.tmplCreateBlock)

	if !waitUntil(t, 5*time.Second, func() bool {
		for _, r := range rtb.getLaunchReports() {
			if r.Report.State == hubclient.AgentLaunchReportStateSucceeded {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("expected succeeded launch report; got %+v", rtb.getLaunchReports())
	}

	// Verify both substrate pre-create checkpoints were sent in order.
	steps := checkpointSteps(rtb)
	if len(steps) != 2 || steps[0] != runtime.CheckpointStepActorTemplate || steps[1] != runtime.CheckpointStepActorCreate {
		t.Fatalf("checkpoint steps = %q, want [%s %s]", steps, runtime.CheckpointStepActorTemplate, runtime.CheckpointStepActorCreate)
	}
}

func TestSubstrateAsyncCreate_AbortAfterCreateActorCleansUpEgressAndActor(t *testing.T) {
	t.Cleanup(runtime.WipeSubstrateAgentStateForTest())
	t.Cleanup(runtime.ResetSubstrateTemplateUsageForTest())

	actorSrv := newFakeSubstrateActorServer()
	t.Cleanup(actorSrv.Close)

	fc := &asyncSubstrateFakeControlClient{
		fakeSubstrateControlClient: newFakeSubstrateControlClient(&substrateEgressRecorder{}),
		tmplReady:                  true,
		resumeBlock:                make(chan struct{}),
		resumeStartedCh:            make(chan struct{}),
	}
	rt := runtime.NewSubstrateRuntimeForTest(fc, substrate.NewRouterClient(actorSrv.URL), nil, config.V1SubstrateConfig{
		SnapshotStorage: "gs://bucket/prefix/",
		BootstrapAuth:   config.SubstrateBootstrapAuthFirstWins,
	})
	am := agent.NewManager(rt)
	t.Cleanup(am.Close)

	mgr := &substrateAsyncBrokerManager{asyncManager: newAsyncManager(), am: am, rt: rt}
	srv, rtb := newAsyncTestServer(t, mgr)
	srv.launchTimingOverride = &launchTimings{
		reportMinBackoff:    5 * time.Millisecond,
		reportMaxBackoff:    10 * time.Millisecond,
		keepaliveMinBackoff: 5 * time.Millisecond,
		keepaliveMaxBackoff: 10 * time.Millisecond,
		keepaliveInterval:   20 * time.Millisecond,
		progressInterval:    5 * time.Millisecond,
	}

	// Once ResumeActor is in flight (actor has been created and its handle
	// reported via OnResourceCreated), have the Hub answer keepalive with
	// 409 stale_launch (stopped) so runLaunch cancels ctx and invokes
	// CleanupLaunch -> SubstrateRuntime.DeleteResource.
	var abortAfterResume sync.Once
	abortNow := make(chan struct{})
	rtb.launchReportFunc = func(req *hubclient.AgentLaunchReport) (*hubclient.AgentLaunchReportResult, error) {
		if req.State == hubclient.AgentLaunchReportStateProgress {
			select {
			case <-abortNow:
				return stale409(hubclient.AgentLaunchReportReasonStopped), nil
			default:
			}
		}
		return appliedAnswer, nil
	}

	w := postCreate(t, srv, asyncCreateBody("abort-agent", "L-sub-abort"))
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	select {
	case <-fc.resumeStartedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("background launch did not reach ResumeActor")
	}

	abortAfterResume.Do(func() { close(abortNow) })

	// CleanupLaunch must remove both the egress policy and the actor with its
	// UID precondition, leaving zero orphaned actors.
	if !waitUntil(t, 5*time.Second, func() bool {
		fc.mu.Lock()
		remaining := len(fc.actors)
		delCount := len(fc.deleteActorCalls)
		fc.mu.Unlock()
		return remaining == 0 && delCount == 1
	}) {
		fc.mu.Lock()
		t.Fatalf("expected actor cleaned up; remaining=%d deleteActorCalls=%d", len(fc.actors), len(fc.deleteActorCalls))
	}

	fc.mu.Lock()
	delReq := fc.deleteActorCalls[0]
	fc.mu.Unlock()
	actorName := delReq.GetActor().GetName()
	if !strings.HasPrefix(actorName, "scion-") {
		t.Errorf("DeleteActor actor name = %q, want scion-<uuid> prefix", actorName)
	}
	wantUID := "uid-" + actorName
	if delReq.GetOptions().GetUid() != wantUID {
		t.Errorf("DeleteActor UID precondition = %q, want %q", delReq.GetOptions().GetUid(), wantUID)
	}
	if len(fc.egressDeletes()) == 0 {
		t.Error("expected DeleteActorEgressPolicy to be called during CleanupLaunch")
	}
}
