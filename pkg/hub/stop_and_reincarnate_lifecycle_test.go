//go:build !no_sqlite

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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer/bundle"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopLifecycleTestDispatcher wraps deleteGuardDispatcher with an optional hook
// that runs inside DispatchAgentStop so tests can inspect persisted and
// published state before broker teardown completes.
type stopLifecycleTestDispatcher struct {
	deleteGuardDispatcher
	onStop func(ctx context.Context, agent *store.Agent) error
}

func (d *stopLifecycleTestDispatcher) DispatchAgentStop(ctx context.Context, agent *store.Agent) error {
	d.stops++
	if d.onStop != nil {
		return d.onStop(ctx, agent)
	}
	return nil
}

// TestAgentStop_PublishesStoppingBeforeDispatch verifies ptone/scion#2880:
// stopping a running agent CASes the row to phase=stopping and publishes
// phase=stopping once before broker stop dispatch runs, then settles to
// phase=stopped once dispatch succeeds.
func TestAgentStop_PublishesStoppingBeforeDispatch(t *testing.T) {
	srv, s := testServer(t)
	pub := &trackingEventPublisher{}
	srv.SetEventPublisher(pub)

	agent := setupBrokerAgentInPhase(t, s, "stop-pub-running", state.PhaseRunning)

	var phaseDuringDispatch string
	var publishedDuringDispatch []string
	disp := &stopLifecycleTestDispatcher{
		onStop: func(ctx context.Context, a *store.Agent) error {
			got, err := s.GetAgent(ctx, a.ID)
			if err != nil {
				return err
			}
			phaseDuringDispatch = got.Phase
			for _, ev := range pub.publishedAgents() {
				if ev.ID == a.ID {
					publishedDuringDispatch = append(publishedDuringDispatch, ev.Phase)
				}
			}
			return nil
		},
	}
	srv.SetDispatcher(disp)

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 1, disp.stops)

	assert.Equal(t, string(state.PhaseStopping), phaseDuringDispatch,
		"row must be CASed to stopping before broker dispatch runs")
	assert.Equal(t, []string{string(state.PhaseStopping)}, publishedDuringDispatch,
		"phase=stopping must be published once before broker dispatch runs")

	got, err := s.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseStopped), got.Phase)

	var allPhases []string
	for _, ev := range pub.publishedAgents() {
		if ev.ID == agent.ID {
			allPhases = append(allPhases, ev.Phase)
		}
	}
	assert.Equal(t, []string{string(state.PhaseStopping), string(state.PhaseStopped)}, allPhases)
}

// TestAgentStop_FailedDispatchRollsBackPriorPhase verifies ptone/scion#2880:
// a failed broker stop dispatch rolls back phase=stopping to the prior phase
// and publishes the restored phase, while leaving already-settled rows or
// non-active phases untouched.
func TestAgentStop_FailedDispatchRollsBackPriorPhase(t *testing.T) {
	t.Run("rolls back running agent on dispatch error", func(t *testing.T) {
		srv, s := testServer(t)
		pub := &trackingEventPublisher{}
		srv.SetEventPublisher(pub)

		agent := setupBrokerAgentInPhase(t, s, "stop-rollback-running", state.PhaseRunning)
		var phaseDuringDispatch string
		disp := &stopLifecycleTestDispatcher{
			onStop: func(ctx context.Context, a *store.Agent) error {
				got, err := s.GetAgent(ctx, a.ID)
				require.NoError(t, err)
				phaseDuringDispatch = got.Phase
				return errors.New("broker timeout")
			},
		}
		srv.SetDispatcher(disp)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		assert.Equal(t, string(state.PhaseStopping), phaseDuringDispatch)

		got, err := s.GetAgent(context.Background(), agent.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseRunning), got.Phase, "failed stop dispatch must roll back to prior phase")

		var phases []string
		for _, ev := range pub.publishedAgents() {
			if ev.ID == agent.ID {
				phases = append(phases, ev.Phase)
			}
		}
		assert.Equal(t, []string{string(state.PhaseStopping), string(state.PhaseRunning)}, phases)
	})

	t.Run("does not overwrite phase already settled by broker report", func(t *testing.T) {
		srv, s := testServer(t)
		pub := &trackingEventPublisher{}
		srv.SetEventPublisher(pub)

		agent := setupBrokerAgentInPhase(t, s, "stop-rollback-settled", state.PhaseRunning)
		disp := &stopLifecycleTestDispatcher{
			onStop: func(ctx context.Context, a *store.Agent) error {
				// Simulate a broker report settling the row to stopped before
				// the stop RPC returns a transport error.
				require.NoError(t, s.UpdateAgentStatus(ctx, a.ID, store.AgentStatusUpdate{
					Phase: string(state.PhaseStopped),
				}))
				return errors.New("connection reset after stop")
			},
		}
		srv.SetDispatcher(disp)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
		require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())

		got, err := s.GetAgent(context.Background(), agent.ID)
		require.NoError(t, err)
		assert.Equal(t, string(state.PhaseStopped), got.Phase, "rollback must not overwrite a broker-settled phase")
	})

	t.Run("inactive phase does not emit stopping before dispatch", func(t *testing.T) {
		srv, s := testServer(t)
		pub := &trackingEventPublisher{}
		srv.SetEventPublisher(pub)

		agent := setupBrokerAgentInPhase(t, s, "stop-already-stopped", state.PhaseStopped)
		var publishedBefore []string
		disp := &stopLifecycleTestDispatcher{
			onStop: func(_ context.Context, a *store.Agent) error {
				for _, ev := range pub.publishedAgents() {
					if ev.ID == a.ID {
						publishedBefore = append(publishedBefore, ev.Phase)
					}
				}
				return nil
			},
		}
		srv.SetDispatcher(disp)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/stop", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Empty(t, publishedBefore, "inactive phase must not CAS to stopping or publish stopping")
	})
}

// reincarnateHookedDispatcher wraps reincarnateTestDispatcher with optional
// callbacks for reprovision, move provision, and start so tests can inject
// concurrent deletes at exact step boundaries.
type reincarnateHookedDispatcher struct {
	*reincarnateTestDispatcher
	onReprovision     func(ctx context.Context, agent *store.Agent) error
	onMoveProvision   func(ctx context.Context, agent *store.Agent) error
	onBundleProvision func(ctx context.Context, agent *store.Agent) error
	onStart           func(ctx context.Context, agent *store.Agent) error
	onDelete          func(ctx context.Context, agent *store.Agent) error
}

func (d *reincarnateHookedDispatcher) DispatchAgentReprovision(ctx context.Context, agent *store.Agent, opts ReprovisionOptions) error {
	if d.onReprovision != nil {
		if err := d.onReprovision(ctx, agent); err != nil {
			return err
		}
	}
	return d.reincarnateTestDispatcher.DispatchAgentReprovision(ctx, agent, opts)
}

func (d *reincarnateHookedDispatcher) DispatchAgentProvisionForMove(ctx context.Context, agent *store.Agent, expectNFSWorkspace, moveReincarnationID string) error {
	if d.onMoveProvision != nil {
		if err := d.onMoveProvision(ctx, agent); err != nil {
			return err
		}
	}
	return d.reincarnateTestDispatcher.DispatchAgentProvisionForMove(ctx, agent, expectNFSWorkspace, moveReincarnationID)
}

func (d *reincarnateHookedDispatcher) DispatchAgentProvisionForBundleMove(ctx context.Context, agent *store.Agent, moveReincarnationID string) error {
	if d.onBundleProvision != nil {
		if err := d.onBundleProvision(ctx, agent); err != nil {
			return err
		}
	}
	return d.reincarnateTestDispatcher.DispatchAgentProvisionForBundleMove(ctx, agent, moveReincarnationID)
}

func (d *reincarnateHookedDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	if d.onStart != nil {
		if err := d.onStart(ctx, agent); err != nil {
			return err
		}
	}
	return d.reincarnateTestDispatcher.DispatchAgentStart(ctx, agent, task, resume)
}

func (d *reincarnateHookedDispatcher) DispatchAgentDelete(ctx context.Context, agent *store.Agent, deleteFiles, removeBranch, softDelete bool, deletedAt time.Time) error {
	if d.onDelete != nil {
		if err := d.onDelete(ctx, agent); err != nil {
			return err
		}
	}
	return d.reincarnateTestDispatcher.DispatchAgentDelete(ctx, agent, deleteFiles, removeBranch, softDelete, deletedAt)
}

// watchReincarnationWorkerDone installs a completion signal on srv so tests
// can wait deterministically for the background reincarnation worker goroutine
// to exit without relying on fixed sleeps.
func watchReincarnationWorkerDone(t *testing.T, srv *Server) <-chan string {
	t.Helper()
	ch := make(chan string, 4)
	srv.onReincarnationWorkerDone = func(rid string) {
		ch <- rid
	}
	return ch
}

func waitReincarnationWorkerDone(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case rid := <-ch:
		return rid
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reincarnation worker to exit")
		return ""
	}
}

// TestReincarnateWorker_PublishesIntermediateStepStatuses verifies
// ptone/scion#2881: each reincarnation step (stopping, provisioning, starting,
// and completion) publishes a status event so watchers see live progress.
func TestReincarnateWorker_PublishesIntermediateStepStatuses(t *testing.T) {
	disp := newReincarnateTestDispatcher()
	srv, s, project, broker := setupReincarnateTestServer(t, disp)
	workerDone := watchReincarnationWorkerDone(t, srv)
	pub := &trackingEventPublisher{}
	srv.SetEventPublisher(pub)
	agent := newReincarnateTestAgent(t, s, project, broker, nil)

	rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

	rid := waitReincarnationWorkerDone(t, workerDone)
	settled := waitForReincarnationSettled(t, s, agent.ID)
	require.Equal(t, rid, settled.ID)
	require.Equal(t, store.AgentReincarnationStateCompleted, settled.State)

	var phases []string
	var messages []string
	for _, ev := range pub.publishedAgents() {
		if ev.ID == agent.ID {
			phases = append(phases, ev.Phase)
			messages = append(messages, ev.Message)
		}
	}

	assert.Equal(t, []string{
		string(state.PhaseStopping),
		string(state.PhaseProvisioning),
		string(state.PhaseStarting),
		string(state.PhaseStarting),
	}, phases, "each reincarnation step and completion must publish a status event")

	expectedMigrating := reincarnationMigratingMessage(2)
	assert.Equal(t, []string{
		expectedMigrating,
		expectedMigrating,
		expectedMigrating,
		"",
	}, messages, "intermediate steps carry the migrating message and completion clears it")
}

// TestReincarnateWorker_YieldsToActiveDeleteAtStepBoundary verifies
// ptone/scion#2881: when a delete claims the agent mid-reincarnation (via a
// live deletion lease, an outstanding delete broker dispatch, or a concurrent
// DELETE request), the worker aborts at the next step boundary without further
// writes or broker dispatches, and the delete completes without racing it.
func TestReincarnateWorker_YieldsToActiveDeleteAtStepBoundary(t *testing.T) {
	t.Run("delete claimed during stop step stops worker before provisioning", func(t *testing.T) {
		ctx := context.Background()
		baseDisp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, baseDisp)
		workerDone := watchReincarnationWorkerDone(t, srv)
		agent := newReincarnateTestAgent(t, s, project, broker, nil)

		stopEntered := make(chan struct{})
		baseDisp.stopHook = func() {
			seedAgentDeletion(t, s, agent.ID, seedLiveDeleting)
			close(stopEntered)
		}

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		select {
		case <-stopEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stop step")
		}
		waitReincarnationWorkerDone(t, workerDone)

		baseDisp.mu.Lock()
		stops, reprovs, starts := baseDisp.stopCalls, baseDisp.reprovisionCalls, baseDisp.startCalls
		baseDisp.mu.Unlock()
		assert.Equal(t, 1, stops, "stop step should have run once")
		assert.Equal(t, 0, reprovs, "worker must yield before reprovision")
		assert.Equal(t, 0, starts, "worker must yield before start")

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateDeleting, got.DeletionState, "delete claim must remain intact")
		assert.Equal(t, store.ReincarnationStateStopping, got.ReincarnationState, "worker must not write further reincarnation state")

		recs, err := s.ListAgentReincarnations(ctx, agent.ID)
		require.NoError(t, err)
		require.Len(t, recs, 1)
		assert.Equal(t, store.AgentReincarnationStateStopping, recs[0].State, "worker must not advance record after yielding")
	})

	t.Run("delete claimed during reprovision step stops worker before starting", func(t *testing.T) {
		ctx := context.Background()
		baseDisp := newReincarnateTestDispatcher()
		reprovEntered := make(chan struct{})
		var agentID string
		var st store.Store
		disp := &reincarnateHookedDispatcher{
			reincarnateTestDispatcher: baseDisp,
			onReprovision: func(_ context.Context, _ *store.Agent) error {
				seedAgentDeletion(t, st, agentID, seedLiveDeleting)
				close(reprovEntered)
				return nil
			},
		}
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		workerDone := watchReincarnationWorkerDone(t, srv)
		st = s
		agent := newReincarnateTestAgent(t, s, project, broker, nil)
		agentID = agent.ID

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		select {
		case <-reprovEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for reprovision step")
		}
		waitReincarnationWorkerDone(t, workerDone)

		baseDisp.mu.Lock()
		stops, reprovs, starts := baseDisp.stopCalls, baseDisp.reprovisionCalls, baseDisp.startCalls
		baseDisp.mu.Unlock()
		assert.Equal(t, 1, stops, "stop step should have run once")
		assert.Equal(t, 1, reprovs, "reprovision step should have run once")
		assert.Equal(t, 0, starts, "worker must yield before start")

		got, err := s.GetAgent(ctx, agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateDeleting, got.DeletionState)
		assert.Equal(t, store.ReincarnationStateProvisioning, got.ReincarnationState)

		recs, err := s.ListAgentReincarnations(ctx, agent.ID)
		require.NoError(t, err)
		require.Len(t, recs, 1)
		assert.Equal(t, store.AgentReincarnationStateProvisioning, recs[0].State)
	})

	t.Run("outstanding delete broker dispatch triggers yield via deleteBlocksStart", func(t *testing.T) {
		ctx := context.Background()
		baseDisp := newReincarnateTestDispatcher()
		srv, s, project, broker := setupReincarnateTestServer(t, baseDisp)
		workerDone := watchReincarnationWorkerDone(t, srv)
		agent := newReincarnateTestAgent(t, s, project, broker, nil)

		stopEntered := make(chan struct{})
		baseDisp.stopHook = func() {
			require.NoError(t, s.InsertBrokerDispatch(ctx, &store.BrokerDispatch{
				ID:        uuid.NewString(),
				BrokerID:  broker.ID,
				AgentID:   agent.ID,
				AgentSlug: agent.Slug,
				ProjectID: project.ID,
				Op:        brokerDispatchOpDelete,
			}))
			close(stopEntered)
		}

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		select {
		case <-stopEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stop step")
		}
		waitReincarnationWorkerDone(t, workerDone)

		baseDisp.mu.Lock()
		stops, reprovs, starts := baseDisp.stopCalls, baseDisp.reprovisionCalls, baseDisp.startCalls
		baseDisp.mu.Unlock()
		assert.Equal(t, 1, stops, "stop step should have run once")
		assert.Equal(t, 0, reprovs, "outstanding delete dispatch must stop worker before reprovision")
		assert.Equal(t, 0, starts, "outstanding delete dispatch must stop worker before start")
	})

	t.Run("concurrent DELETE completes without racing reincarnation worker", func(t *testing.T) {
		ctx := context.Background()
		baseDisp := newReincarnateTestDispatcher()
		deleteEntered := make(chan struct{})
		releaseDelete := make(chan struct{})
		var deleteOnce sync.Once
		disp := &reincarnateHookedDispatcher{
			reincarnateTestDispatcher: baseDisp,
			onDelete: func(_ context.Context, _ *store.Agent) error {
				deleteOnce.Do(func() {
					close(deleteEntered)
					<-releaseDelete
				})
				return nil
			},
		}
		srv, s, project, broker := setupReincarnateTestServer(t, disp)
		workerDone := watchReincarnationWorkerDone(t, srv)
		agent := newReincarnateTestAgent(t, s, project, broker, nil)

		stopEntered := make(chan struct{})
		releaseStop := make(chan struct{})
		var stopOnce sync.Once
		baseDisp.stopHook = func() {
			stopOnce.Do(func() {
				close(stopEntered)
				<-releaseStop
			})
		}

		rec := reincarnateAsDev(t, srv, agent.ID, ReincarnateAgentRequest{})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())

		select {
		case <-stopEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stop step")
		}

		// Issue a real DELETE while the reincarnation worker is paused in stop,
		// and pause the delete mid-broker-teardown so the worker wakes up while
		// the live deletion lease holds the row.
		deleteDone := make(chan int, 1)
		go func() {
			drec := doRequest(t, srv, http.MethodDelete, "/api/v1/agents/"+agent.ID, nil)
			deleteDone <- drec.Code
		}()

		select {
		case <-deleteEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for DELETE to claim the row and enter broker teardown")
		}
		close(releaseStop)
		waitReincarnationWorkerDone(t, workerDone)

		baseDisp.mu.Lock()
		reprovs, starts := baseDisp.reprovisionCalls, baseDisp.startCalls
		baseDisp.mu.Unlock()
		assert.Equal(t, 0, reprovs, "reincarnation worker must not reprovision after delete claim")
		assert.Equal(t, 0, starts, "reincarnation worker must not start after delete claim")

		// Discriminate yield from disabled yield logic: while the real DELETE
		// holds the row, a yielding worker exits cleanly leaving the record in
		// stopping with no error (rather than advancing to provisioning or
		// calling failReincarnation).
		recs, err := s.ListAgentReincarnations(ctx, agent.ID)
		require.NoError(t, err)
		require.Len(t, recs, 1)
		assert.Equal(t, store.AgentReincarnationStateStopping, recs[0].State,
			"yielding worker must leave the record in stopping rather than advancing or failing it")
		assert.Empty(t, recs[0].Error, "yielding worker must not record a failure error")

		close(releaseDelete)
		select {
		case code := <-deleteDone:
			assert.Contains(t, []int{http.StatusOK, http.StatusNoContent}, code, "DELETE must succeed cleanly")
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for DELETE to complete")
		}
	})
}

// memBundleYieldStorage is a minimal in-memory GCS-provider storage.Storage
// fake for bundle-move yield tests in this shard.
type memBundleYieldStorage struct {
	mu                sync.Mutex
	objects           map[string][]byte
	deletePrefixCalls []string
}

func newMemBundleYieldStorage() *memBundleYieldStorage {
	return &memBundleYieldStorage{objects: make(map[string][]byte)}
}

func (s *memBundleYieldStorage) Bucket() string             { return "yield-test-bucket" }
func (s *memBundleYieldStorage) Provider() storage.Provider { return storage.ProviderGCS }
func (s *memBundleYieldStorage) Close() error               { return nil }

func (s *memBundleYieldStorage) GenerateSignedURL(_ context.Context, objectPath string, opts storage.SignedURLOptions) (*storage.SignedURL, error) {
	return &storage.SignedURL{
		URL:     "https://storage.invalid/" + objectPath,
		Method:  opts.Method,
		Expires: time.Now().Add(opts.Expires),
	}, nil
}

func (s *memBundleYieldStorage) Upload(_ context.Context, objectPath string, reader io.Reader, _ storage.UploadOptions) (*storage.Object, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.objects[objectPath] = data
	s.mu.Unlock()
	return &storage.Object{Name: objectPath, Size: int64(len(data))}, nil
}

func (s *memBundleYieldStorage) Download(_ context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	s.mu.Lock()
	data, ok := s.objects[objectPath]
	s.mu.Unlock()
	if !ok {
		return nil, nil, storage.ErrNotFound
	}
	cp := append([]byte(nil), data...)
	return io.NopCloser(bytes.NewReader(cp)), &storage.Object{Name: objectPath, Size: int64(len(cp))}, nil
}

func (s *memBundleYieldStorage) Delete(_ context.Context, objectPath string) error {
	s.mu.Lock()
	delete(s.objects, objectPath)
	s.mu.Unlock()
	return nil
}

func (s *memBundleYieldStorage) DeletePrefix(_ context.Context, prefix string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			delete(s.objects, k)
		}
	}
	s.deletePrefixCalls = append(s.deletePrefixCalls, prefix)
	return nil
}

func (s *memBundleYieldStorage) List(_ context.Context, opts storage.ListOptions) (*storage.ListResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var objs []storage.Object
	for k, v := range s.objects {
		if strings.HasPrefix(k, opts.Prefix) {
			objs = append(objs, storage.Object{Name: k, Size: int64(len(v))})
		}
	}
	return &storage.ListResult{Objects: objs}, nil
}

func (s *memBundleYieldStorage) Exists(_ context.Context, objectPath string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objects[objectPath]
	return ok, nil
}

func (s *memBundleYieldStorage) GetObject(_ context.Context, objectPath string) (*storage.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[objectPath]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return &storage.Object{Name: objectPath, Size: int64(len(data))}, nil
}

func (s *memBundleYieldStorage) Copy(_ context.Context, srcPath, dstPath string) (*storage.Object, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[srcPath]
	if !ok {
		return nil, storage.ErrNotFound
	}
	cp := append([]byte(nil), data...)
	s.objects[dstPath] = cp
	return &storage.Object{Name: dstPath, Size: int64(len(cp))}, nil
}

func (s *memBundleYieldStorage) snapshot() (objectCount int, deletePrefixes []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects), append([]string(nil), s.deletePrefixCalls...)
}

func enableMoveBundleExperimentForTest(t *testing.T, srv *Server) {
	t.Helper()
	cur := srv.experimentRegistry()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.AgentMoveBundle {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)
	srv.setExperimentRegistry(reg)
	require.True(t, srv.experimentEnabled(experiments.AgentMoveBundle))
}

func setupBundleMoveYieldFixture(t *testing.T) (*moveFixture, *memBundleYieldStorage, *int) {
	t.Helper()
	f := setupMoveFixture(t, true, func(dst *store.RuntimeBroker) {
		dst.Capabilities = &store.BrokerCapabilities{
			Reprovision:     true,
			AgentMove:       true,
			AgentMoveBundle: true,
		}
		dst.WorkspaceStorage = &api.BrokerWorkspaceStorage{Backend: api.WorkspaceStorageBackendLocal}
		dst.RuntimeTarget = &api.RuntimeTargetDescriptor{ID: tid("rt-stop-dst-docker"), Type: "docker", DisplayName: "docker"}
	})
	ctx := context.Background()

	src, err := f.s.GetRuntimeBroker(ctx, f.src.ID)
	require.NoError(t, err)
	src.Capabilities = &store.BrokerCapabilities{
		Reprovision:     true,
		AgentMove:       true,
		AgentMoveBundle: true,
	}
	src.WorkspaceStorage = &api.BrokerWorkspaceStorage{Backend: api.WorkspaceStorageBackendLocal}
	require.NoError(t, f.s.UpdateRuntimeBroker(ctx, src))
	srcDockerRT := &api.RuntimeTargetDescriptor{ID: tid("rt-stop-src-docker"), Type: "docker", DisplayName: "docker"}
	replaceBrokerRuntimeTarget(t, f.s, src.ID, srcDockerRT)
	src.RuntimeTarget = srcDockerRT
	f.src = src

	require.NoError(t, f.s.SetAgentWorkspacePlacement(ctx, f.agent.ID, api.WorkspacePlacementLocal))
	_, err = f.s.SetAgentRunID(ctx, f.agent.ID, "run-src", nil)
	require.NoError(t, err)
	a, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	a, err = f.s.SetAgentPinnedRuntimeTarget(ctx, a.ID, a.PinnedPlacement(), store.PinnedPlacement{
		RuntimeBrokerID:   src.ID,
		RuntimeTargetID:   srcDockerRT.ID,
		RuntimeTargetType: srcDockerRT.Type,
	})
	require.NoError(t, err)
	a.Runtime = "docker"
	if a.AppliedConfig != nil {
		a.AppliedConfig.Profile = "docker"
	}
	require.NoError(t, f.s.UpdateAgent(ctx, a))
	f.agent = a

	stor := newMemBundleYieldStorage()
	f.srv.SetStorage(stor)
	enableMoveBundleExperimentForTest(t, f.srv)
	f.srv.moveBundlePollInterval = 10 * time.Millisecond
	f.srv.moveBundleTouchInterval = 30 * time.Millisecond

	hashBytes := func(b []byte) string {
		sum := sha256.Sum256(b)
		return "sha256:" + hex.EncodeToString(sum[:])
	}

	importCalls := new(int)
	var mu sync.Mutex
	f.disp.mu.Lock()
	f.disp.runStore = f.s
	f.disp.startPlacement = api.WorkspacePlacementLocal
	f.disp.recreateFiles = map[string]bool{}
	f.disp.moveBundlePrecheckFn = func(_ context.Context, _ *store.Agent, _ api.MoveBundleLimits, _ []string) (*api.MoveBundlePrecheckResponse, error) {
		return &api.MoveBundlePrecheckResponse{
			Durable:   true,
			Workspace: api.MoveBundleRootEstimate{Bytes: 1024, Entries: 4},
			Home:      api.MoveBundleRootEstimate{Bytes: 512, Entries: 2},
		}, nil
	}
	f.disp.moveBundleExportFn = func(ctx context.Context, _ *store.Agent, rid string, limits api.MoveBundleLimits, _ []string) (*api.MoveBundleJobStatus, error) {
		wsData := []byte("ws-part-0")
		homeData := []byte("home-part-0")
		for _, pair := range []struct {
			root string
			data []byte
		}{
			{storage.MoveBundleRootWorkspace, wsData},
			{storage.MoveBundleRootHome, homeData},
		} {
			partKey, err := storage.MoveBundlePartPath(f.srv.HubID(), rid, pair.root, 0)
			if err != nil {
				return nil, err
			}
			if _, err := stor.Upload(ctx, partKey, bytes.NewReader(pair.data), storage.UploadOptions{}); err != nil {
				return nil, err
			}
		}
		m := &bundle.Manifest{
			Version:         bundle.ManifestVersion,
			ReincarnationID: rid,
			Roots: map[string]bundle.RootManifest{
				bundle.RootWorkspace: {
					Parts:    []bundle.Part{{Index: 0, Size: int64(len(wsData)), Hash: hashBytes(wsData)}},
					PartSize: limits.PartSize,
					Entries:  4,
					Bytes:    1024,
				},
				bundle.RootHome: {
					Parts:    []bundle.Part{{Index: 0, Size: int64(len(homeData)), Hash: hashBytes(homeData)}},
					PartSize: limits.PartSize,
					Entries:  2,
					Bytes:    512,
				},
			},
		}
		return &api.MoveBundleJobStatus{
			ReincarnationID: rid,
			Kind:            api.MoveBundleJobKindExport,
			State:           api.MoveBundleJobStateSucceeded,
			Manifest:        m,
		}, nil
	}
	f.disp.moveBundleImportFn = func(_ context.Context, _ *store.Agent, rid string, _ bundle.Manifest, _ string, _ api.MoveBundleLimits) (*api.MoveBundleJobStatus, error) {
		mu.Lock()
		*importCalls++
		mu.Unlock()
		return &api.MoveBundleJobStatus{
			ReincarnationID: rid,
			Kind:            api.MoveBundleJobKindImport,
			State:           api.MoveBundleJobStateSucceeded,
		}, nil
	}
	f.disp.mu.Unlock()

	return f, stor, importCalls
}

// TestReincarnateMove_YieldToDeletePreservesSourceCleanup verifies that:
//   - Once a cross-broker move is target-authoritative (record in "starting" or
//     "completed") or the agent row is already hard-deleted, yielding to a
//     delete cleans up the source broker's local state (and bundle staging) and
//     does not start the target after the claim.
//   - While the record is still in "provisioning" (source-authoritative),
//     yielding to a live or soft delete does NOT delete the source broker's
//     local copy: it rolls the move back to SourceBrokerID so a subsequent
//     failed delete or soft finish (followed by the stale sweep) never leaves
//     the agent assigned to a source broker whose state was deleted (R2).
func TestReincarnateMove_YieldToDeletePreservesSourceCleanup(t *testing.T) {
	t.Run("plain move: delete claimed between completed CAS and completion write runs source cleanup", func(t *testing.T) {
		ctx := context.Background()
		f := setupMoveFixture(t, true, nil)
		_, err := f.s.SetAgentRunID(ctx, f.agent.ID, "run-src", nil)
		require.NoError(t, err)
		f.disp.runStore = f.s
		f.disp.startPlacement = api.WorkspacePlacementLocal
		workerDone := watchReincarnationWorkerDone(t, f.srv)

		var claimOnce sync.Once
		installStoreFault(t, f.srv, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnTryAdvanceAgentReincarnation: func(ctx context.Context, r *store.AgentReincarnation, expectState string, olderThan time.Time) (bool, error) {
					ok, err := inner.TryAdvanceAgentReincarnation(ctx, r, expectState, olderThan)
					if ok && err == nil && r.State == store.AgentReincarnationStateCompleted {
						claimOnce.Do(func() {
							seedAgentDeletion(t, inner, f.agent.ID, seedLiveDeleting)
						})
					}
					return ok, err
				},
			}
		})

		rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "moving", TargetBroker: f.dst.ID})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		rid := waitReincarnationWorkerDone(t, workerDone)

		_, deletes, starts := f.disp.moveSnapshot()
		assert.Equal(t, []string{f.dst.ID}, starts, "start ran before completion CAS")
		assert.Equal(t, []string{f.src.ID + "|run-src"}, deletes,
			"source broker local-only delete must still run when completion write yields to delete")

		gotRec, err := f.s.GetAgentReincarnation(ctx, rid)
		require.NoError(t, err)
		assert.Equal(t, store.AgentReincarnationStateCompleted, gotRec.State)
		assert.Equal(t, store.SourceCleanupDone, gotRec.SourceCleanup,
			"source cleanup outcome must be recorded even when completion agent write yields")

		gotAgent, err := f.s.GetAgent(ctx, f.agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateDeleting, gotAgent.DeletionState, "delete claim must remain intact")
		assert.Equal(t, 1, gotAgent.Generation, "completion agent-row write must be skipped when yielding to delete")
	})

	t.Run("plain move: delete claimed during start dispatch failure runs source cleanup", func(t *testing.T) {
		ctx := context.Background()
		f := setupMoveFixture(t, true, nil)
		_, err := f.s.SetAgentRunID(ctx, f.agent.ID, "run-src", nil)
		require.NoError(t, err)
		f.disp.runStore = f.s
		f.disp.startPlacement = api.WorkspacePlacementLocal
		workerDone := watchReincarnationWorkerDone(t, f.srv)

		hooked := &reincarnateHookedDispatcher{
			reincarnateTestDispatcher: f.disp,
			onStart: func(_ context.Context, _ *store.Agent) error {
				seedAgentDeletion(t, f.s, f.agent.ID, seedLiveDeleting)
				return errors.New("broker start interrupted")
			},
		}
		f.srv.SetDispatcher(hooked)

		rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "moving", TargetBroker: f.dst.ID})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		rid := waitReincarnationWorkerDone(t, workerDone)

		_, deletes, starts := f.disp.moveSnapshot()
		assert.Empty(t, starts, "target start did not succeed")
		assert.Equal(t, []string{f.src.ID + "|run-src"}, deletes,
			"source broker local-only delete must run when yielding on start dispatch error")

		gotRec, err := f.s.GetAgentReincarnation(ctx, rid)
		require.NoError(t, err)
		assert.Equal(t, store.SourceCleanupDone, gotRec.SourceCleanup)
	})

	t.Run("bundle move: delete claimed between completed CAS and completion write cleans up source and staging", func(t *testing.T) {
		ctx := context.Background()
		f, stor, _ := setupBundleMoveYieldFixture(t)
		workerDone := watchReincarnationWorkerDone(t, f.srv)

		var claimOnce sync.Once
		installStoreFault(t, f.srv, func(inner store.Store, _ *storeFaultSwitch) *hubstorefakes.HookStore {
			return &hubstorefakes.HookStore{
				Store: inner,
				OnTryAdvanceAgentReincarnation: func(ctx context.Context, r *store.AgentReincarnation, expectState string, olderThan time.Time) (bool, error) {
					ok, err := inner.TryAdvanceAgentReincarnation(ctx, r, expectState, olderThan)
					if ok && err == nil && r.State == store.AgentReincarnationStateCompleted {
						claimOnce.Do(func() {
							seedAgentDeletion(t, inner, f.agent.ID, seedLiveDeleting)
						})
					}
					return ok, err
				},
			}
		})

		rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "bundle moving", TargetBroker: f.dst.ID})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		rid := waitReincarnationWorkerDone(t, workerDone)

		_, deletes, starts := f.disp.moveSnapshot()
		assert.Equal(t, []string{f.dst.ID}, starts, "start ran before completion CAS")
		assert.Equal(t, []string{f.src.ID + "|run-src"}, deletes,
			"source broker local-only delete must still run on bundle move completion yield")

		objCount, delPrefixes := stor.snapshot()
		assert.NotEmpty(t, delPrefixes, "bundle staging cleanup must run on completion yield")
		assert.Zero(t, objCount, "staged bundle objects must be removed")

		gotRec, err := f.s.GetAgentReincarnation(ctx, rid)
		require.NoError(t, err)
		assert.Equal(t, store.AgentReincarnationStateCompleted, gotRec.State)
		assert.Equal(t, store.SourceCleanupDone, gotRec.SourceCleanup)

		gotAgent, err := f.s.GetAgent(ctx, f.agent.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DeletionStateDeleting, gotAgent.DeletionState)
		assert.Equal(t, 1, gotAgent.Generation, "completion agent-row write must be skipped on yield")
	})

	t.Run("bundle move: hard-deleted row during target provision cleans up source and staging and skips import and start", func(t *testing.T) {
		ctx := context.Background()
		f, stor, importCalls := setupBundleMoveYieldFixture(t)
		workerDone := watchReincarnationWorkerDone(t, f.srv)

		hooked := &reincarnateHookedDispatcher{
			reincarnateTestDispatcher: f.disp,
			onBundleProvision: func(_ context.Context, _ *store.Agent) error {
				n, err := f.s.FinalizeAgentDeletion(ctx, f.agent.ID, store.DeletionPredicate{}, store.DeletionFinalizeHard, store.DeletionFields{}, nil)
				require.NoError(t, err)
				require.Equal(t, 1, n)
				return nil
			},
		}
		f.srv.SetDispatcher(hooked)

		rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "bundle moving", TargetBroker: f.dst.ID})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		rid := waitReincarnationWorkerDone(t, workerDone)

		_, deletes, starts := f.disp.moveSnapshot()
		assert.Zero(t, *importCalls, "bundle import must not start after hard delete during provisioning")
		assert.Empty(t, starts, "target must not be started after hard delete during provisioning")
		assert.Equal(t, []string{f.src.ID + "|run-src"}, deletes,
			"source broker local-only delete must run when row is already hard-deleted")

		objCount, delPrefixes := stor.snapshot()
		assert.NotEmpty(t, delPrefixes, "bundle staging cleanup must run when row is already hard-deleted")
		assert.Zero(t, objCount, "staged bundle objects must be removed")

		_, err := f.s.GetAgentReincarnation(ctx, rid)
		assert.ErrorIs(t, err, store.ErrNotFound, "hard delete cascade-removes the reincarnation record")
	})

	// Provisioning-state (source-authoritative) yield regressions (R2):
	// Deleting the source copy while the record is still in "provisioning"
	// causes permanent workspace/home loss when the delete fails or
	// soft-finishes and rollback/sweep restores the agent to SourceBrokerID.
	finishDeleteAndSweep := func(t *testing.T, ctx context.Context, f *moveFixture, outcome string) {
		t.Helper()
		switch outcome {
		case "delete_fails":
			seedAgentDeletion(t, f.s, f.agent.ID, deleteSeed{
				name:    "failed delete",
				state:   store.DeletionStateFailed,
				leaseIn: -time.Minute,
				code:    store.DeletionCodeRuntimeError,
			})
		case "soft_delete":
			deletedAt := time.Now()
			n, err := f.s.FinalizeAgentDeletion(ctx, f.agent.ID, store.DeletionPredicate{}, store.DeletionFinalizeSoft,
				store.DeletionFields{DeletedAt: &deletedAt}, nil)
			require.NoError(t, err)
			require.Equal(t, 1, n)
		default:
			t.Fatalf("unexpected outcome %q", outcome)
		}
		_, err := f.srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
		require.NoError(t, err)
	}

	for _, outcome := range []string{"delete_fails", "soft_delete"} {
		t.Run("export move: delete claimed during target provision preserves source on "+outcome, func(t *testing.T) {
			ctx := context.Background()
			f := setupMoveFixture(t, true, nil)
			_, err := f.s.SetAgentRunID(ctx, f.agent.ID, "run-src", nil)
			require.NoError(t, err)
			f.disp.runStore = f.s
			f.disp.startPlacement = api.WorkspacePlacementExport
			workerDone := watchReincarnationWorkerDone(t, f.srv)

			hooked := &reincarnateHookedDispatcher{
				reincarnateTestDispatcher: f.disp,
				onMoveProvision: func(_ context.Context, _ *store.Agent) error {
					seedAgentDeletion(t, f.s, f.agent.ID, seedLiveDeleting)
					return nil
				},
			}
			f.srv.SetDispatcher(hooked)

			rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "moving", TargetBroker: f.dst.ID})
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			rid := waitReincarnationWorkerDone(t, workerDone)

			finishDeleteAndSweep(t, ctx, f, outcome)

			_, deletes, starts := f.disp.moveSnapshot()
			assert.Empty(t, starts, "target must not be started after delete claims the row during provisioning")
			assert.NotContains(t, deletes, f.src.ID+"|run-src",
				"source broker local state must NOT be deleted on a provisioning-state yield")

			gotRec, err := f.s.GetAgentReincarnation(ctx, rid)
			require.NoError(t, err)
			assert.Equal(t, store.AgentReincarnationStateFailed, gotRec.State)
			assert.NotEqual(t, store.SourceCleanupDone, gotRec.SourceCleanup)

			gotAgent, err := f.s.GetAgent(ctx, f.agent.ID)
			require.NoError(t, err)
			assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID, "agent must be restored to source broker")
			if outcome == "soft_delete" {
				assert.False(t, gotAgent.DeletedAt.IsZero(), "soft-deleted timestamp must remain set")
			}
		})

		t.Run("bundle move: delete claimed during target provision preserves source on "+outcome, func(t *testing.T) {
			ctx := context.Background()
			f, stor, importCalls := setupBundleMoveYieldFixture(t)
			workerDone := watchReincarnationWorkerDone(t, f.srv)

			hooked := &reincarnateHookedDispatcher{
				reincarnateTestDispatcher: f.disp,
				onBundleProvision: func(_ context.Context, _ *store.Agent) error {
					seedAgentDeletion(t, f.s, f.agent.ID, seedLiveDeleting)
					return nil
				},
			}
			f.srv.SetDispatcher(hooked)

			rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "bundle moving", TargetBroker: f.dst.ID})
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			rid := waitReincarnationWorkerDone(t, workerDone)

			finishDeleteAndSweep(t, ctx, f, outcome)

			_, deletes, starts := f.disp.moveSnapshot()
			assert.Zero(t, *importCalls, "bundle import must not start after delete claims the row during provisioning")
			assert.Empty(t, starts, "target must not be started after delete claims the row during provisioning")
			assert.NotContains(t, deletes, f.src.ID+"|run-src",
				"source broker local state must NOT be deleted on a provisioning-state yield")

			objCount, _ := stor.snapshot()
			assert.Zero(t, objCount, "staged bundle objects must be cleaned up on rollback")

			gotRec, err := f.s.GetAgentReincarnation(ctx, rid)
			require.NoError(t, err)
			assert.Equal(t, store.AgentReincarnationStateFailed, gotRec.State)
			assert.NotEqual(t, store.SourceCleanupDone, gotRec.SourceCleanup)

			gotAgent, err := f.s.GetAgent(ctx, f.agent.ID)
			require.NoError(t, err)
			assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID, "agent must be restored to source broker")
			if outcome == "soft_delete" {
				assert.False(t, gotAgent.DeletedAt.IsZero(), "soft-deleted timestamp must remain set")
			}
		})

		t.Run("bundle move: delete claimed during bundle import preserves source on "+outcome, func(t *testing.T) {
			ctx := context.Background()
			f, stor, importCalls := setupBundleMoveYieldFixture(t)
			workerDone := watchReincarnationWorkerDone(t, f.srv)

			f.disp.mu.Lock()
			f.disp.moveBundleImportFn = func(_ context.Context, _ *store.Agent, rid string, _ bundle.Manifest, _ string, _ api.MoveBundleLimits) (*api.MoveBundleJobStatus, error) {
				*importCalls++
				return &api.MoveBundleJobStatus{
					ReincarnationID: rid,
					Kind:            api.MoveBundleJobKindImport,
					State:           api.MoveBundleJobStateRunning,
				}, nil
			}
			var pollOnce sync.Once
			f.disp.moveBundleImportStatusFn = func(_ context.Context, _ *store.Agent, rid string) (*api.MoveBundleJobStatus, error) {
				pollOnce.Do(func() {
					seedAgentDeletion(t, f.s, f.agent.ID, seedLiveDeleting)
				})
				return &api.MoveBundleJobStatus{
					ReincarnationID: rid,
					Kind:            api.MoveBundleJobKindImport,
					State:           api.MoveBundleJobStateRunning,
				}, nil
			}
			f.disp.mu.Unlock()

			rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "bundle moving", TargetBroker: f.dst.ID})
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			rid := waitReincarnationWorkerDone(t, workerDone)

			finishDeleteAndSweep(t, ctx, f, outcome)

			_, deletes, starts := f.disp.moveSnapshot()
			assert.Equal(t, 1, *importCalls, "bundle import was started before delete claim")
			assert.Empty(t, starts, "target must not be started after delete claims the row during bundle import")
			assert.NotContains(t, deletes, f.src.ID+"|run-src",
				"source broker local state must NOT be deleted on a bundle-import yield")

			objCount, _ := stor.snapshot()
			assert.Zero(t, objCount, "staged bundle objects must be cleaned up on rollback")

			gotRec, err := f.s.GetAgentReincarnation(ctx, rid)
			require.NoError(t, err)
			assert.Equal(t, store.AgentReincarnationStateFailed, gotRec.State)
			assert.NotEqual(t, store.SourceCleanupDone, gotRec.SourceCleanup)

			gotAgent, err := f.s.GetAgent(ctx, f.agent.ID)
			require.NoError(t, err)
			assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID, "agent must be restored to source broker")
			if outcome == "soft_delete" {
				assert.False(t, gotAgent.DeletedAt.IsZero(), "soft-deleted timestamp must remain set")
			}
		})

		t.Run("bundle move: delete claimed at starting pre-check preserves source on "+outcome, func(t *testing.T) {
			ctx := context.Background()
			f, stor, importCalls := setupBundleMoveYieldFixture(t)
			workerDone := watchReincarnationWorkerDone(t, f.srv)

			f.disp.mu.Lock()
			f.disp.moveBundleImportFn = func(_ context.Context, _ *store.Agent, rid string, _ bundle.Manifest, _ string, _ api.MoveBundleLimits) (*api.MoveBundleJobStatus, error) {
				*importCalls++
				// Claim delete right as import succeeds so the worker hits the
				// starting pre-check (reincarnationYieldsToDelete(..., Starting)).
				seedAgentDeletion(t, f.s, f.agent.ID, seedLiveDeleting)
				return &api.MoveBundleJobStatus{
					ReincarnationID: rid,
					Kind:            api.MoveBundleJobKindImport,
					State:           api.MoveBundleJobStateSucceeded,
				}, nil
			}
			f.disp.mu.Unlock()

			rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "bundle moving", TargetBroker: f.dst.ID})
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			rid := waitReincarnationWorkerDone(t, workerDone)

			finishDeleteAndSweep(t, ctx, f, outcome)

			_, deletes, starts := f.disp.moveSnapshot()
			assert.Equal(t, 1, *importCalls, "bundle import completed before starting pre-check")
			assert.Empty(t, starts, "target must not be started after delete claims the row before starting CAS")
			assert.NotContains(t, deletes, f.src.ID+"|run-src",
				"source broker local state must NOT be deleted on a starting pre-check yield")

			objCount, _ := stor.snapshot()
			assert.Zero(t, objCount, "staged bundle objects must be cleaned up on rollback")

			gotRec, err := f.s.GetAgentReincarnation(ctx, rid)
			require.NoError(t, err)
			assert.Equal(t, store.AgentReincarnationStateFailed, gotRec.State)
			assert.NotEqual(t, store.SourceCleanupDone, gotRec.SourceCleanup)

			gotAgent, err := f.s.GetAgent(ctx, f.agent.ID)
			require.NoError(t, err)
			assert.Equal(t, f.src.ID, gotAgent.RuntimeBrokerID, "agent must be restored to source broker")
			if outcome == "soft_delete" {
				assert.False(t, gotAgent.DeletedAt.IsZero(), "soft-deleted timestamp must remain set")
			}
		})
	}
}
