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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer/bundle"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// flatMoveClient wraps mockRuntimeBrokerClient with mutex-protected call logs,
// bundle export/import simulation against httptestMoveBundleStorage, and
// per-operation fault hooks so tests exercise the real HTTPAgentDispatcher
// (placementBackstop, expectedRuntimeTargetId, markCloudRunNative /
// clearCloudRunNative, and move cleanup paths) end-to-end.
type flatMoveClient struct {
	*mockRuntimeBrokerClient
	hubID string
	stor  *httptestMoveBundleStorage

	mu               sync.Mutex
	provisions       []flatMoveProvisionCall
	starts           []flatMoveStartCall
	stops            []flatMoveStopCall
	deletes          []flatMoveDeleteCall
	bundleExports    []flatMoveBundleExportCall
	bundleImports    []flatMoveBundleImportCall
	exportManifests  map[string]*bundle.Manifest
	provisionHook    func(ctx context.Context, brokerID string, req *RemoteCreateAgentRequest) error
	startHook        func(ctx context.Context, brokerID string, extras StartExtras) error
	bundleImportErr  error
	bundleImportFail string // when non-empty, GetMoveBundleImportStatus returns failed with this message
}

type flatMoveProvisionCall struct {
	brokerID string
	req      RemoteCreateAgentRequest
}

type flatMoveStartCall struct {
	brokerID    string
	agentID     string
	extras      StartExtras
	resolvedEnv map[string]string
}

type flatMoveStopCall struct {
	brokerID string
	agentID  string
	runID    string
}

type flatMoveDeleteCall struct {
	brokerID string
	agentID  string
	opts     DeleteAgentOptions
}

type flatMoveBundleExportCall struct {
	brokerID string
	req      api.MoveBundleExportRequest
}

type flatMoveBundleImportCall struct {
	brokerID string
	req      api.MoveBundleImportRequest
}

func newFlatMoveClient(hubID string, stor *httptestMoveBundleStorage) *flatMoveClient {
	return &flatMoveClient{
		mockRuntimeBrokerClient: &mockRuntimeBrokerClient{},
		hubID:                   hubID,
		stor:                    stor,
		exportManifests:         make(map[string]*bundle.Manifest),
	}
}

var _ moveBundleBrokerClient = (*flatMoveClient)(nil)

func (c *flatMoveClient) CreateAgentWithGather(ctx context.Context, brokerID, brokerEndpoint string, req *RemoteCreateAgentRequest) (*RemoteAgentResponse, *RemoteEnvRequirementsResponse, error) {
	c.mu.Lock()
	var reqCopy RemoteCreateAgentRequest
	if req != nil {
		reqCopy = *req
		if req.Config != nil {
			cfgCopy := *req.Config
			reqCopy.Config = &cfgCopy
		}
	}
	c.provisions = append(c.provisions, flatMoveProvisionCall{brokerID: brokerID, req: reqCopy})
	hook := c.provisionHook
	c.mu.Unlock()

	if hook != nil {
		if err := hook(ctx, brokerID, req); err != nil {
			return nil, nil, err
		}
	}
	return c.mockRuntimeBrokerClient.CreateAgentWithGather(ctx, brokerID, brokerEndpoint, req)
}

func (c *flatMoveClient) StartAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash string, resolvedEnv map[string]string, resolvedSecrets []ResolvedSecret, inlineConfig *api.ScionConfig, sharedDirs []api.SharedDir, sharedWorkspace, resume bool, extras StartExtras) (*RemoteAgentResponse, error) {
	envCopy := make(map[string]string, len(resolvedEnv))
	for k, v := range resolvedEnv {
		envCopy[k] = v
	}
	c.mu.Lock()
	c.starts = append(c.starts, flatMoveStartCall{
		brokerID:    brokerID,
		agentID:     agentID,
		extras:      extras,
		resolvedEnv: envCopy,
	})
	hook := c.startHook
	c.mu.Unlock()

	if hook != nil {
		if err := hook(ctx, brokerID, extras); err != nil {
			return nil, err
		}
	}
	return c.mockRuntimeBrokerClient.StartAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, task, projectPath, projectSlug, harnessConfig, harnessConfigID, harnessConfigHash, resolvedEnv, resolvedSecrets, inlineConfig, sharedDirs, sharedWorkspace, resume, extras)
}

func (c *flatMoveClient) StopAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID, runID string) error {
	c.mu.Lock()
	c.stops = append(c.stops, flatMoveStopCall{brokerID: brokerID, agentID: agentID, runID: runID})
	c.mu.Unlock()
	return c.mockRuntimeBrokerClient.StopAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, runID)
}

func (c *flatMoveClient) DeleteAgent(ctx context.Context, brokerID, brokerEndpoint, agentID, projectID string, opts DeleteAgentOptions) error {
	c.mu.Lock()
	c.deletes = append(c.deletes, flatMoveDeleteCall{brokerID: brokerID, agentID: agentID, opts: opts})
	c.mu.Unlock()
	return c.mockRuntimeBrokerClient.DeleteAgent(ctx, brokerID, brokerEndpoint, agentID, projectID, opts)
}

func (c *flatMoveClient) PrecheckMoveBundle(_ context.Context, _, _, _, _ string, req *api.MoveBundlePrecheckRequest) (*api.MoveBundlePrecheckResponse, error) {
	return &api.MoveBundlePrecheckResponse{
		Durable:   true,
		Workspace: api.MoveBundleRootEstimate{Bytes: 4096, Entries: 12},
		Home:      api.MoveBundleRootEstimate{Bytes: 2048, Entries: 6},
	}, nil
}

func (c *flatMoveClient) StartMoveBundleExport(ctx context.Context, brokerID, _, _, _ string, req *api.MoveBundleExportRequest) (*api.MoveBundleJobStatus, error) {
	c.mu.Lock()
	c.bundleExports = append(c.bundleExports, flatMoveBundleExportCall{brokerID: brokerID, req: *req})
	c.mu.Unlock()

	wsData := []byte("flat-move-workspace-part-0")
	homeData := []byte("flat-move-home-part-0")
	if c.stor != nil {
		for _, pair := range []struct {
			root string
			data []byte
		}{
			{storage.MoveBundleRootWorkspace, wsData},
			{storage.MoveBundleRootHome, homeData},
		} {
			partKey, err := storage.MoveBundlePartPath(c.hubID, req.ReincarnationID, pair.root, 0)
			if err != nil {
				return nil, err
			}
			signed, err := c.stor.GenerateSignedURL(ctx, partKey, storage.SignedURLOptions{
				Method:      http.MethodPut,
				Expires:     SignedURLExpiry,
				ContentType: "application/octet-stream",
			})
			if err != nil {
				return nil, err
			}
			httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, signed.URL, bytes.NewReader(pair.data))
			if err != nil {
				return nil, err
			}
			resp, err := http.DefaultClient.Do(httpReq)
			if err != nil {
				return nil, err
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return nil, fmt.Errorf("signed PUT returned %d", resp.StatusCode)
			}
		}
	}

	partSize := req.Limits.PartSize
	if partSize <= 0 {
		partSize = 1 << 20
	}
	m := &bundle.Manifest{
		Version:         bundle.ManifestVersion,
		ReincarnationID: req.ReincarnationID,
		Roots: map[string]bundle.RootManifest{
			bundle.RootWorkspace: {
				Parts:    []bundle.Part{{Index: 0, Size: int64(len(wsData)), Hash: bundlePartHash(wsData)}},
				PartSize: partSize,
				Entries:  12,
				Bytes:    4096,
			},
			bundle.RootHome: {
				Parts:    []bundle.Part{{Index: 0, Size: int64(len(homeData)), Hash: bundlePartHash(homeData)}},
				PartSize: partSize,
				Entries:  6,
				Bytes:    2048,
			},
		},
	}
	c.mu.Lock()
	c.exportManifests[req.ReincarnationID] = m
	c.mu.Unlock()

	return &api.MoveBundleJobStatus{
		ReincarnationID: req.ReincarnationID,
		Kind:            api.MoveBundleJobKindExport,
		State:           api.MoveBundleJobStateRunning,
	}, nil
}

func (c *flatMoveClient) GetMoveBundleExportStatus(_ context.Context, _, _, _, _, rid string) (*api.MoveBundleJobStatus, error) {
	c.mu.Lock()
	m := c.exportManifests[rid]
	c.mu.Unlock()
	return &api.MoveBundleJobStatus{
		ReincarnationID: rid,
		Kind:            api.MoveBundleJobKindExport,
		State:           api.MoveBundleJobStateSucceeded,
		Manifest:        m,
	}, nil
}

func (c *flatMoveClient) StartMoveBundleImport(_ context.Context, brokerID, _, _, _ string, req *api.MoveBundleImportRequest) (*api.MoveBundleJobStatus, error) {
	c.mu.Lock()
	c.bundleImports = append(c.bundleImports, flatMoveBundleImportCall{brokerID: brokerID, req: *req})
	err := c.bundleImportErr
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &api.MoveBundleJobStatus{
		ReincarnationID: req.ReincarnationID,
		Kind:            api.MoveBundleJobKindImport,
		State:           api.MoveBundleJobStateRunning,
	}, nil
}

func (c *flatMoveClient) GetMoveBundleImportStatus(_ context.Context, _, _, _, _, rid string) (*api.MoveBundleJobStatus, error) {
	c.mu.Lock()
	failMsg := c.bundleImportFail
	c.mu.Unlock()
	if failMsg != "" {
		return &api.MoveBundleJobStatus{
			ReincarnationID: rid,
			Kind:            api.MoveBundleJobKindImport,
			State:           api.MoveBundleJobStateFailed,
			Error:           failMsg,
		}, nil
	}
	return &api.MoveBundleJobStatus{
		ReincarnationID: rid,
		Kind:            api.MoveBundleJobKindImport,
		State:           api.MoveBundleJobStateSucceeded,
	}, nil
}

func (c *flatMoveClient) snapshotProvisions() []flatMoveProvisionCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]flatMoveProvisionCall(nil), c.provisions...)
}

func (c *flatMoveClient) snapshotStarts() []flatMoveStartCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]flatMoveStartCall(nil), c.starts...)
}

func (c *flatMoveClient) snapshotStops() []flatMoveStopCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]flatMoveStopCall(nil), c.stops...)
}

func (c *flatMoveClient) snapshotDeletes() []flatMoveDeleteCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]flatMoveDeleteCall(nil), c.deletes...)
}

func (c *flatMoveClient) snapshotBundleImports() []flatMoveBundleImportCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]flatMoveBundleImportCall(nil), c.bundleImports...)
}

func (c *flatMoveClient) resetCalls() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.provisions = nil
	c.starts = nil
	c.stops = nil
	c.deletes = nil
	c.bundleExports = nil
	c.bundleImports = nil
	c.provisionHook = nil
	c.startHook = nil
	c.bundleImportErr = nil
	c.bundleImportFail = ""
}

// flatMoveEnv builds a Hub server + SQLite store + real HTTPAgentDispatcher
// wired to a flatMoveClient for Phase 2 flat-broker move tests.
type flatMoveEnv struct {
	srv     *Server
	s       store.Store
	project *store.Project
	client  *flatMoveClient
	stor    *httptestMoveBundleStorage
}

func newFlatMoveEnv(t *testing.T, exps map[string]bool, withBundleStorage bool) *flatMoveEnv {
	t.Helper()
	ctx := context.Background()
	srv, s := testServer(t)

	var stor *httptestMoveBundleStorage
	if withBundleStorage {
		stor = newHTTPTestMoveBundleStorage(t)
		srv.SetStorage(stor)
	}

	client := newFlatMoveClient(srv.HubID(), stor)
	disp := NewHTTPAgentDispatcherWithClient(s, client, false, slog.Default())
	srv.SetDispatcher(disp)

	if exps != nil {
		setExperimentOverrides(t, srv, exps)
	}

	project := &store.Project{
		ID:        tid("fm-project-" + t.Name()),
		Name:      "Flat Move Project",
		Slug:      "fm-project-" + tidSlugSafe(t.Name()),
		GitRemote: "https://example.com/flat-move.git",
	}
	require.NoError(t, s.CreateProject(ctx, project))

	return &flatMoveEnv{
		srv:     srv,
		s:       s,
		project: project,
		client:  client,
		stor:    stor,
	}
}

func (e *flatMoveEnv) addFlatBroker(t *testing.T, name, targetType string, linked bool, ws *api.BrokerWorkspaceStorage, caps *store.BrokerCapabilities) *store.RuntimeBroker {
	t.Helper()
	ctx := context.Background()
	if caps == nil {
		caps = &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true, AgentMoveRecreate: true, AgentMoveBundle: true}
	}
	b := &store.RuntimeBroker{
		ID:               tid("fm-flat-" + name + "-" + t.Name()),
		Name:             name,
		Slug:             name + "-" + tidSlugSafe(t.Name()),
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://" + name + ".invalid",
		Capabilities:     caps,
		WorkspaceStorage: ws,
		RuntimeTarget: &api.RuntimeTargetDescriptor{
			ID:          tid("fm-target-" + name + "-" + t.Name()),
			Type:        targetType,
			DisplayName: "Flat " + name,
		},
	}
	require.NoError(t, e.s.CreateRuntimeBroker(ctx, b))
	if linked {
		require.NoError(t, e.s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  e.project.ID,
			BrokerID:   b.ID,
			BrokerName: b.Name,
			Status:     store.BrokerStatusOnline,
		}))
	}
	got, err := e.s.GetRuntimeBroker(ctx, b.ID)
	require.NoError(t, err)
	return got
}

func (e *flatMoveEnv) addLegacyBroker(t *testing.T, name string, linked bool, ws *api.BrokerWorkspaceStorage, caps *store.BrokerCapabilities) *store.RuntimeBroker {
	t.Helper()
	ctx := context.Background()
	if caps == nil {
		caps = &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true, AgentMoveRecreate: true, AgentMoveBundle: true}
	}
	b := &store.RuntimeBroker{
		ID:               tid("fm-legacy-" + name + "-" + t.Name()),
		Name:             name,
		Slug:             name + "-" + tidSlugSafe(t.Name()),
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://" + name + ".invalid",
		Profiles:         moveFixtureProfiles(),
		DefaultProfile:   "k8s",
		Capabilities:     caps,
		WorkspaceStorage: ws,
	}
	require.NoError(t, e.s.CreateRuntimeBroker(ctx, b))
	if linked {
		require.NoError(t, e.s.AddProjectProvider(ctx, &store.ProjectProvider{
			ProjectID:  e.project.ID,
			BrokerID:   b.ID,
			BrokerName: b.Name,
			Status:     store.BrokerStatusOnline,
		}))
	}
	got, err := e.s.GetRuntimeBroker(ctx, b.ID)
	require.NoError(t, err)
	return got
}

func (e *flatMoveEnv) addAgent(t *testing.T, slug string, broker *store.RuntimeBroker, runtimeName string, pinned bool, mutate func(*store.Agent)) *store.Agent {
	t.Helper()
	ctx := context.Background()
	a := &store.Agent{
		ID:              tid("fm-agent-" + slug + "-" + t.Name()),
		Slug:            slug,
		Name:            slug,
		ProjectID:       e.project.ID,
		RuntimeBrokerID: broker.ID,
		Runtime:         runtimeName,
		Phase:           string(state.PhaseRunning),
		AppliedConfig: &store.AgentAppliedConfig{
			CreateInputs: &store.AgentCreateInputs{},
		},
	}
	reincarnationEligible(a)
	if pinned && broker.IsFlat() {
		a.PinnedRuntimeBrokerID = broker.ID
		a.PinnedRuntimeTargetID = broker.RuntimeTarget.ID
		a.PinnedRuntimeTargetType = broker.RuntimeTarget.Type
	}
	if mutate != nil {
		mutate(a)
	}
	require.NoError(t, e.s.CreateAgent(ctx, a))
	require.NoError(t, e.s.SetAgentWorkspacePlacement(ctx, a.ID, api.WorkspacePlacementExport))
	_, err := e.s.SetAgentRunID(ctx, a.ID, "run-src-"+slug, nil)
	require.NoError(t, err)
	got, err := e.s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	return got
}

func (e *flatMoveEnv) waitForCompleted(t *testing.T, agentID, reincarnationID string, prevGen int) (*store.Agent, *store.AgentReincarnation) {
	t.Helper()
	ctx := context.Background()
	var after *store.Agent
	require.Eventually(t, func() bool {
		cur, err := e.s.GetAgent(ctx, agentID)
		if err != nil {
			return false
		}
		after = cur
		return cur.Generation > prevGen && cur.ReincarnationState == store.ReincarnationStateNone
	}, 10*time.Second, 20*time.Millisecond, "move completes")

	var recRow *store.AgentReincarnation
	require.Eventually(t, func() bool {
		r, err := e.s.GetAgentReincarnation(ctx, reincarnationID)
		if err != nil {
			return false
		}
		recRow = r
		return r.State == store.AgentReincarnationStateCompleted && r.SourceCleanup != ""
	}, 10*time.Second, 20*time.Millisecond, "source cleanup settles")

	return after, recRow
}

func (e *flatMoveEnv) waitForFailed(t *testing.T, agentID, reincarnationID string) (*store.Agent, *store.AgentReincarnation) {
	t.Helper()
	ctx := context.Background()
	var recRow *store.AgentReincarnation
	require.Eventually(t, func() bool {
		r, err := e.s.GetAgentReincarnation(ctx, reincarnationID)
		if err != nil {
			return false
		}
		recRow = r
		return r.State == store.AgentReincarnationStateFailed
	}, 10*time.Second, 20*time.Millisecond, "reincarnation record reaches failed")

	var after *store.Agent
	require.Eventually(t, func() bool {
		cur, err := e.s.GetAgent(ctx, agentID)
		if err != nil {
			return false
		}
		after = cur
		return cur.ReincarnationState == store.ReincarnationStateFailed
	}, 10*time.Second, 20*time.Millisecond, "agent reaches failed reincarnation state")

	return after, recRow
}

// assertStartableOnSource verifies that an agent restored to src after a failed
// move or stale sweep can be started in place on src without tripping
// 409 runtime_target_pin_stale.
func (e *flatMoveEnv) assertStartableOnSource(t *testing.T, agentID string, src *store.RuntimeBroker) {
	t.Helper()
	e.client.resetCalls()
	rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+agentID+"/start", map[string]interface{}{})
	require.Truef(t, rec.Code == http.StatusOK || rec.Code == http.StatusAccepted,
		"agent must be startable on source broker %s without runtime_target_pin_stale; got %d %s",
		src.ID, rec.Code, rec.Body.String())
	starts := e.client.snapshotStarts()
	require.NotEmpty(t, starts, "start must be dispatched to source broker")
	last := starts[len(starts)-1]
	assert.Equal(t, src.ID, last.brokerID)
	if src.IsFlat() {
		assert.Equal(t, src.RuntimeTarget.ID, last.extras.ExpectedRuntimeTargetID)
	} else {
		assert.Empty(t, last.extras.ExpectedRuntimeTargetID)
	}
}

// assertMoveVerdictFailedCheck asserts that verdict failed at checkName (allowing
// earlier checks to be either passed or waived, e.g. under --force or bundle
// mode) and that every subsequent check is not_evaluated.
func assertMoveVerdictFailedCheck(t *testing.T, v MoveVerdict, checkName string) {
	t.Helper()
	found := false
	for _, c := range v.Checks {
		switch {
		case c.Name == checkName:
			assert.Equal(t, MoveCheckFailed, c.Result, "check %s must be failed", c.Name)
			found = true
		case !found:
			assert.Truef(t, c.Result == MoveCheckPassed || c.Result == MoveCheckWaived,
				"check %s before %s must be passed or waived, got %s", c.Name, checkName, c.Result)
		default:
			assert.Equal(t, MoveCheckNotEvaluated, c.Result, "check %s after %s must be not_evaluated", c.Name, checkName)
		}
	}
	assert.True(t, found, "check %s not found in verdict", checkName)
}

// ============================================================================
// Area 1: Legacy -> Flat moves (export E2E, live rollback, soft-delete, sweep)
// ============================================================================

func TestFlatMove_LegacyToFlat_ExportEndToEnd(t *testing.T) {
	e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
	src := e.addLegacyBroker(t, "legacy-src", true, moveFixtureStorage(), nil)
	dst := e.addFlatBroker(t, "flat-k8s-dst", "kubernetes", true, moveFixtureStorage(), nil)

	a := e.addAgent(t, "legacy-to-flat", src, "kubernetes", false, func(ag *store.Agent) {
		ag.AppliedConfig.Profile = "k8s"
		ag.AppliedConfig.CreateInputs.Profile = "k8s"
	})

	// 1. Dry-run: inherited profile dropped with plan warning; verdict shows empty profile & target runtimeType.
	dryRec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		TargetBroker: dst.ID,
	})
	require.Equal(t, http.StatusOK, dryRec.Code, dryRec.Body.String())
	var dryResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(dryRec.Body.Bytes(), &dryResp))
	require.NotNil(t, dryResp.MoveVerdict)
	assert.True(t, dryResp.MoveVerdict.Eligible)
	assert.Equal(t, MoveTransferModeExport, dryResp.MoveVerdict.TransferMode)
	assert.Empty(t, dryResp.MoveVerdict.Profile)
	assert.Equal(t, "kubernetes", dryResp.MoveVerdict.RuntimeType)
	assert.Equal(t, MoveCheckPassed, dryResp.MoveVerdict.Checks[0].Result)
	require.NotEmpty(t, dryResp.Plan.Warnings)
	assert.Contains(t, dryResp.Plan.Warnings[0], `previous Runtime Broker Profile "k8s" was dropped`)

	// 2. Live move: atomically pins agent to dst, clears Profile & CreateInputs.Profile, sends expectedRuntimeTargetId.
	liveRec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
		Handoff:      "migrating legacy to flat",
		TargetBroker: dst.ID,
	})
	require.Equal(t, http.StatusAccepted, liveRec.Code, liveRec.Body.String())
	var liveResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(liveRec.Body.Bytes(), &liveResp))
	require.NotEmpty(t, liveResp.ReincarnationID)

	after, recRow := e.waitForCompleted(t, a.ID, liveResp.ReincarnationID, a.Generation)

	assert.Equal(t, dst.ID, after.RuntimeBrokerID)
	assert.Equal(t, dst.ID, after.PinnedRuntimeBrokerID)
	assert.Equal(t, dst.RuntimeTarget.ID, after.PinnedRuntimeTargetID)
	assert.Equal(t, "kubernetes", after.PinnedRuntimeTargetType)
	assert.True(t, after.PinValid())
	require.NotNil(t, after.AppliedConfig)
	assert.Empty(t, after.AppliedConfig.Profile)
	require.NotNil(t, after.AppliedConfig.CreateInputs)
	assert.Empty(t, after.AppliedConfig.CreateInputs.Profile)

	// Reincarnation record captures unpinned legacy source.
	assert.Equal(t, src.ID, recRow.SourceBrokerID)
	assert.Equal(t, dst.ID, recRow.TargetBrokerID)
	assert.Empty(t, recRow.SourcePinnedRuntimeTargetID)
	assert.Empty(t, recRow.SourcePinnedRuntimeTargetType)
	assert.Equal(t, store.SourceCleanupDone, recRow.SourceCleanup)

	provisions := e.client.snapshotProvisions()
	require.Len(t, provisions, 1)
	assert.Equal(t, dst.ID, provisions[0].brokerID)
	assert.True(t, provisions[0].req.ProvisionOnly)
	assert.Equal(t, dst.RuntimeTarget.ID, provisions[0].req.ExpectedRuntimeTargetID)
	if provisions[0].req.Config != nil {
		assert.Empty(t, provisions[0].req.Config.Profile)
	}

	starts := e.client.snapshotStarts()
	require.Len(t, starts, 1)
	assert.Equal(t, dst.ID, starts[0].brokerID)
	assert.Equal(t, dst.RuntimeTarget.ID, starts[0].extras.ExpectedRuntimeTargetID)

	deletes := e.client.snapshotDeletes()
	require.Len(t, deletes, 1)
	assert.Equal(t, src.ID, deletes[0].brokerID)
	assert.True(t, deletes[0].opts.LocalOnly)
	assert.Equal(t, "run-src-legacy-to-flat", deletes[0].opts.RunID)
}

func TestFlatMove_LegacyToFlat_LiveRollbackRestoresUnpinned(t *testing.T) {
	cases := []struct {
		name      string
		failStage string
	}{
		{name: "provision_failure", failStage: "provision"},
		{name: "definitive_start_failure", failStage: "start"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
			src := e.addLegacyBroker(t, "legacy-src", true, moveFixtureStorage(), nil)
			dst := e.addFlatBroker(t, "flat-k8s-dst", "kubernetes", true, moveFixtureStorage(), nil)

			a := e.addAgent(t, "l2f-rb-"+tc.failStage, src, "kubernetes", false, func(ag *store.Agent) {
				ag.AppliedConfig.Profile = "k8s"
				ag.AppliedConfig.CreateInputs.Profile = "k8s"
			})

			switch tc.failStage {
			case "provision":
				e.client.provisionHook = func(_ context.Context, _ string, _ *RemoteCreateAgentRequest) error {
					return errors.New("simulated dst provision failure")
				}
			case "start":
				e.client.startHook = func(_ context.Context, _ string, _ StartExtras) error {
					return fmt.Errorf("definitive start refusal: %w", errStartRequestNotSent)
				}
			}

			rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
				Handoff:      "rollback test",
				TargetBroker: dst.ID,
			})
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			var resp ReincarnateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

			after, _ := e.waitForFailed(t, a.ID, resp.ReincarnationID)

			assert.Equal(t, src.ID, after.RuntimeBrokerID)
			assert.False(t, after.IsPinned(), "legacy -> flat rollback must clear all pinned_* columns")
			assert.Empty(t, after.PinnedRuntimeBrokerID)
			assert.Empty(t, after.PinnedRuntimeTargetID)
			assert.Empty(t, after.PinnedRuntimeTargetType)
			require.NotNil(t, after.AppliedConfig)
			assert.Equal(t, "k8s", after.AppliedConfig.Profile)

			e.assertStartableOnSource(t, a.ID, src)
		})
	}
}

func TestFlatMove_LegacyToFlat_SoftDeletedRollbackRestoresUnpinned(t *testing.T) {
	ctx := context.Background()
	e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
	src := e.addLegacyBroker(t, "legacy-src", true, moveFixtureStorage(), nil)
	dst := e.addFlatBroker(t, "flat-k8s-dst", "kubernetes", true, moveFixtureStorage(), nil)

	a := e.addAgent(t, "l2f-softdel", src, "kubernetes", false, func(ag *store.Agent) {
		ag.AppliedConfig.Profile = "k8s"
		ag.AppliedConfig.CreateInputs.Profile = "k8s"
	})

	// Soft-delete the agent after provisioning has atomically pinned it to dst,
	// then fail provision so rollback takes the FailSoftDeletedAgentReincarnation path.
	e.client.provisionHook = func(_ context.Context, _ string, _ *RemoteCreateAgentRequest) error {
		cur, err := e.s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		require.True(t, cur.IsPinned(), "agent must be atomically pinned to dst before provision RPC")
		require.Equal(t, dst.ID, cur.PinnedRuntimeBrokerID)

		deletedAt := time.Now()
		n, delErr := e.s.FinalizeAgentDeletion(ctx, a.ID, store.DeletionPredicate{}, store.DeletionFinalizeSoft,
			store.DeletionFields{DeletedAt: &deletedAt}, nil)
		require.NoError(t, delErr)
		require.Equal(t, 1, n)
		return errors.New("simulated dst provision failure after soft-delete")
	}

	rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
		Handoff:      "soft-delete rollback",
		TargetBroker: dst.ID,
	})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var resp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	after, _ := e.waitForFailed(t, a.ID, resp.ReincarnationID)

	assert.False(t, after.DeletedAt.IsZero(), "agent must remain soft-deleted")
	assert.Equal(t, src.ID, after.RuntimeBrokerID)
	assert.False(t, after.IsPinned(), "soft-deleted legacy -> flat rollback must clear pinned_* columns")
	assert.Empty(t, after.PinnedRuntimeBrokerID)
	assert.Empty(t, after.PinnedRuntimeTargetID)
	assert.Empty(t, after.PinnedRuntimeTargetType)
	require.NotNil(t, after.AppliedConfig)
	assert.Equal(t, "k8s", after.AppliedConfig.Profile)
}

func TestFlatMove_LegacyToFlat_StaleSweepRestoresUnpinned(t *testing.T) {
	cases := []struct {
		name           string
		afterAssignPin bool
		recState       string
		agentState     string
	}{
		{
			name:           "before_target_assignment",
			afterAssignPin: false,
			recState:       store.AgentReincarnationStateStopping,
			agentState:     store.ReincarnationStateStopping,
		},
		{
			name:           "after_target_assignment",
			afterAssignPin: true,
			recState:       store.AgentReincarnationStateProvisioning,
			agentState:     store.ReincarnationStateProvisioning,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
			src := e.addLegacyBroker(t, "legacy-src", true, moveFixtureStorage(), nil)
			dst := e.addFlatBroker(t, "flat-k8s-dst", "kubernetes", true, moveFixtureStorage(), nil)

			a := e.addAgent(t, "l2f-sweep-"+tc.name, src, "kubernetes", false, func(ag *store.Agent) {
				ag.AppliedConfig.Profile = "k8s"
				ag.AppliedConfig.CreateInputs.Profile = "k8s"
			})
			prevCfg := *a.AppliedConfig
			freshCfg := prevCfg
			freshCfg.Profile = ""

			a.ReincarnationState = tc.agentState
			if tc.afterAssignPin {
				a.AppliedConfig = &freshCfg
			}
			require.NoError(t, e.s.UpdateAgent(ctx, a))

			if tc.afterAssignPin {
				pinned, err := e.s.SetAgentPinnedRuntimeTarget(ctx, a.ID, store.PinnedPlacement{RuntimeBrokerID: src.ID}, store.PinnedPlacement{
					RuntimeBrokerID:   dst.ID,
					RuntimeTargetID:   dst.RuntimeTarget.ID,
					RuntimeTargetType: dst.RuntimeTarget.Type,
				})
				require.NoError(t, err)
				require.True(t, pinned.IsPinned())
			}

			recRow := &store.AgentReincarnation{
				AgentID:               a.ID,
				FromGeneration:        1,
				ToGeneration:          2,
				State:                 tc.recState,
				PreviousAppliedConfig: &prevCfg,
				SourceBrokerID:        src.ID,
				TargetBrokerID:        dst.ID,
				// Empty source pin metadata records an unpinned legacy source.
			}
			require.NoError(t, e.s.CreateAgentReincarnation(ctx, recRow))

			swept, err := e.srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
			require.NoError(t, err)
			require.Equal(t, 1, swept)

			got, err := e.s.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			assert.Equal(t, store.ReincarnationStateFailed, got.ReincarnationState)
			assert.Equal(t, src.ID, got.RuntimeBrokerID)
			assert.False(t, got.IsPinned(), "stale sweep must leave legacy source unpinned")
			assert.Empty(t, got.PinnedRuntimeBrokerID)
			assert.Empty(t, got.PinnedRuntimeTargetID)
			assert.Empty(t, got.PinnedRuntimeTargetType)
			require.NotNil(t, got.AppliedConfig)
			assert.Equal(t, "k8s", got.AppliedConfig.Profile)

			e.assertStartableOnSource(t, a.ID, src)
		})
	}
}

// ============================================================================
// Area 2: Flat -> Flat and Legacy -> Flat in bundle and recreate (--force) modes
// ============================================================================

func TestFlatMove_TransferModeLadder_ClonePerAgentOnDockerAndCloudRun(t *testing.T) {
	for _, dstType := range []string{"docker", "cloudrun"} {
		for _, srcKind := range []string{"flat", "legacy"} {
			t.Run(srcKind+"_to_flat_"+dstType, func(t *testing.T) {
				e := newFlatMoveEnv(t, map[string]bool{
					experiments.FlatRuntimeBrokers: true,
					experiments.FlatCloudRunTarget: true,
					experiments.AgentMoveBundle:    false,
				}, true)

				var src *store.RuntimeBroker
				if srcKind == "flat" {
					src = e.addFlatBroker(t, "src-k8s", "kubernetes", true, moveFixtureStorage(), nil)
				} else {
					src = e.addLegacyBroker(t, "src-legacy", true, moveFixtureStorage(), nil)
				}
				dst := e.addFlatBroker(t, "dst-"+dstType, dstType, true, moveFixtureStorage(), nil)

				a := e.addAgent(t, "ladder-"+srcKind+"-"+dstType, src, "kubernetes", srcKind == "flat", func(ag *store.Agent) {
					if srcKind == "legacy" {
						ag.AppliedConfig.Profile = "k8s"
						ag.AppliedConfig.CreateInputs.Profile = "k8s"
					}
				})

				// 1. Export-only (bundle off, force off): fails Check 5 (target_profile) because clone-per-agent is only on NFS on Kubernetes.
				rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
					DryRun:       true,
					TargetBroker: dst.ID,
				})
				require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
				code, _, verdict := decodeMoveRefusal(t, rec)
				assert.Equal(t, ErrCodeConflict, code)
				assertVerdictFailedAt(t, verdict, moveCheckTargetProfile)

				// 2. Bundle experiment enabled (force off): falls through export -> bundle.
				setExperimentOverrides(t, e.srv, map[string]bool{
					experiments.FlatRuntimeBrokers: true,
					experiments.FlatCloudRunTarget: true,
					experiments.AgentMoveBundle:    true,
				})
				rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
					DryRun:       true,
					TargetBroker: dst.ID,
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var bundleResp ReincarnateAgentResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &bundleResp))
				require.NotNil(t, bundleResp.MoveVerdict)
				assert.True(t, bundleResp.MoveVerdict.Eligible)
				assert.Equal(t, MoveTransferModeBundle, bundleResp.MoveVerdict.TransferMode)
				assert.Empty(t, bundleResp.MoveVerdict.Profile)
				assert.Equal(t, dstType, bundleResp.MoveVerdict.RuntimeType)

				// 3. Bundle experiment off + ForceMove: falls through to recreate.
				setExperimentOverrides(t, e.srv, map[string]bool{
					experiments.FlatRuntimeBrokers: true,
					experiments.FlatCloudRunTarget: true,
					experiments.AgentMoveBundle:    false,
				})
				rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
					DryRun:       true,
					ForceMove:    true,
					TargetBroker: dst.ID,
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var recreateResp ReincarnateAgentResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &recreateResp))
				require.NotNil(t, recreateResp.MoveVerdict)
				assert.True(t, recreateResp.MoveVerdict.Eligible)
				assert.Equal(t, MoveTransferModeRecreate, recreateResp.MoveVerdict.TransferMode)
				assert.Empty(t, recreateResp.MoveVerdict.Profile)
				assert.Equal(t, dstType, recreateResp.MoveVerdict.RuntimeType)
			})
		}
	}
}

func TestFlatMove_BundleMode_FlatToFlatAndLegacyToFlatEndToEnd(t *testing.T) {
	for _, srcKind := range []string{"flat", "legacy"} {
		t.Run(srcKind+"_to_flat_docker", func(t *testing.T) {
			e := newFlatMoveEnv(t, map[string]bool{
				experiments.FlatRuntimeBrokers: true,
				experiments.AgentMoveBundle:    true,
			}, true)

			var src *store.RuntimeBroker
			if srcKind == "flat" {
				src = e.addFlatBroker(t, "src-flat-k8s", "kubernetes", true, &api.BrokerWorkspaceStorage{Backend: api.WorkspaceStorageBackendLocal}, nil)
			} else {
				src = e.addLegacyBroker(t, "src-legacy", true, &api.BrokerWorkspaceStorage{Backend: api.WorkspaceStorageBackendLocal}, nil)
			}
			dst := e.addFlatBroker(t, "dst-flat-docker", "docker", true, &api.BrokerWorkspaceStorage{Backend: api.WorkspaceStorageBackendLocal}, nil)

			a := e.addAgent(t, "bundle-"+srcKind, src, "kubernetes", srcKind == "flat", func(ag *store.Agent) {
				if srcKind == "legacy" {
					ag.AppliedConfig.Profile = "k8s"
					ag.AppliedConfig.CreateInputs.Profile = "k8s"
				}
			})

			rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
				Handoff:      "bundle move",
				TargetBroker: dst.ID,
			})
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			var resp ReincarnateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

			after, recRow := e.waitForCompleted(t, a.ID, resp.ReincarnationID, a.Generation)

			assert.Equal(t, store.TransferModeBundle, recRow.TransferMode)
			assert.Equal(t, dst.ID, after.RuntimeBrokerID)
			assert.Equal(t, dst.ID, after.PinnedRuntimeBrokerID)
			assert.Equal(t, dst.RuntimeTarget.ID, after.PinnedRuntimeTargetID)
			assert.Equal(t, "docker", after.PinnedRuntimeTargetType)
			assert.True(t, after.PinValid())
			require.NotNil(t, after.AppliedConfig)
			assert.Empty(t, after.AppliedConfig.Profile)

			// Provision on dst used bundle workspace source + dst expectedRuntimeTargetId.
			provisions := e.client.snapshotProvisions()
			require.Len(t, provisions, 1)
			assert.Equal(t, dst.ID, provisions[0].brokerID)
			assert.True(t, provisions[0].req.ProvisionOnly)
			assert.Equal(t, api.WorkspaceSourceMoveBundle, provisions[0].req.WorkspaceSource)
			assert.Equal(t, dst.RuntimeTarget.ID, provisions[0].req.ExpectedRuntimeTargetID)
			if provisions[0].req.Config != nil {
				assert.Empty(t, provisions[0].req.Config.Profile)
			}

			// Bundle import ran on dst after placementBackstop verified dst's pin.
			imports := e.client.snapshotBundleImports()
			require.Len(t, imports, 1)
			assert.Equal(t, dst.ID, imports[0].brokerID)
			assert.Equal(t, resp.ReincarnationID, imports[0].req.ReincarnationID)

			// Start on dst carried dst expectedRuntimeTargetId.
			starts := e.client.snapshotStarts()
			require.Len(t, starts, 1)
			assert.Equal(t, dst.ID, starts[0].brokerID)
			assert.Equal(t, dst.RuntimeTarget.ID, starts[0].extras.ExpectedRuntimeTargetID)

			// Source local-only delete ran on src.
			deletes := e.client.snapshotDeletes()
			require.Len(t, deletes, 1)
			assert.Equal(t, src.ID, deletes[0].brokerID)
			assert.True(t, deletes[0].opts.LocalOnly)
		})
	}
}

func TestFlatMove_BundleImportFailure_Rollback(t *testing.T) {
	for _, srcKind := range []string{"flat", "legacy"} {
		t.Run(srcKind+"_to_flat_bundle_import_fail", func(t *testing.T) {
			e := newFlatMoveEnv(t, map[string]bool{
				experiments.FlatRuntimeBrokers: true,
				experiments.AgentMoveBundle:    true,
			}, true)

			var src *store.RuntimeBroker
			if srcKind == "flat" {
				src = e.addFlatBroker(t, "src-flat-k8s", "kubernetes", true, &api.BrokerWorkspaceStorage{Backend: api.WorkspaceStorageBackendLocal}, nil)
			} else {
				src = e.addLegacyBroker(t, "src-legacy", true, &api.BrokerWorkspaceStorage{Backend: api.WorkspaceStorageBackendLocal}, nil)
			}
			dst := e.addFlatBroker(t, "dst-flat-docker", "docker", true, &api.BrokerWorkspaceStorage{Backend: api.WorkspaceStorageBackendLocal}, nil)

			a := e.addAgent(t, "bundle-fail-"+srcKind, src, "kubernetes", srcKind == "flat", func(ag *store.Agent) {
				if srcKind == "legacy" {
					ag.AppliedConfig.Profile = "k8s"
					ag.AppliedConfig.CreateInputs.Profile = "k8s"
				}
			})

			e.client.bundleImportFail = "simulated bundle import checksum failure"

			rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
				Handoff:      "bundle fail rollback",
				TargetBroker: dst.ID,
			})
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			var resp ReincarnateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

			after, _ := e.waitForFailed(t, a.ID, resp.ReincarnationID)

			// Target cleanup ran marker-guarded recreated delete on dst.
			deletes := e.client.snapshotDeletes()
			require.Len(t, deletes, 1)
			assert.Equal(t, dst.ID, deletes[0].brokerID)
			assert.Equal(t, resp.ReincarnationID, deletes[0].opts.MoveReincarnationID)

			assert.Equal(t, src.ID, after.RuntimeBrokerID)
			if srcKind == "flat" {
				assert.True(t, after.PinValid())
				assert.Equal(t, src.ID, after.PinnedRuntimeBrokerID)
				assert.Equal(t, src.RuntimeTarget.ID, after.PinnedRuntimeTargetID)
				assert.Equal(t, src.RuntimeTarget.Type, after.PinnedRuntimeTargetType)
			} else {
				assert.False(t, after.IsPinned(), "legacy -> flat bundle rollback must clear pinned_* columns")
				assert.Empty(t, after.PinnedRuntimeBrokerID)
				assert.Empty(t, after.PinnedRuntimeTargetID)
				assert.Empty(t, after.PinnedRuntimeTargetType)
				require.NotNil(t, after.AppliedConfig)
				assert.Equal(t, "k8s", after.AppliedConfig.Profile)
			}

			e.assertStartableOnSource(t, a.ID, src)
		})
	}
}

func TestFlatMove_RecreateMode_FlatToFlatAndLegacyToFlatEndToEnd(t *testing.T) {
	for _, srcKind := range []string{"flat", "legacy"} {
		t.Run(srcKind+"_to_flat_docker_recreate", func(t *testing.T) {
			e := newFlatMoveEnv(t, map[string]bool{
				experiments.FlatRuntimeBrokers: true,
				experiments.AgentMoveBundle:    false,
			}, false)

			var src *store.RuntimeBroker
			if srcKind == "flat" {
				src = e.addFlatBroker(t, "src-flat-k8s", "kubernetes", true, moveFixtureStorage(), nil)
			} else {
				src = e.addLegacyBroker(t, "src-legacy", true, moveFixtureStorage(), nil)
			}
			dst := e.addFlatBroker(t, "dst-flat-docker", "docker", true, moveFixtureStorage(), nil)

			a := e.addAgent(t, "recreate-"+srcKind, src, "kubernetes", srcKind == "flat", func(ag *store.Agent) {
				if srcKind == "legacy" {
					ag.AppliedConfig.Profile = "k8s"
					ag.AppliedConfig.CreateInputs.Profile = "k8s"
				}
			})

			rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
				Handoff:      "recreate move",
				ForceMove:    true,
				TargetBroker: dst.ID,
			})
			require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
			var resp ReincarnateAgentResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

			after, recRow := e.waitForCompleted(t, a.ID, resp.ReincarnationID, a.Generation)

			assert.Equal(t, store.TransferModeRecreate, recRow.TransferMode)
			assert.Equal(t, dst.ID, after.RuntimeBrokerID)
			assert.Equal(t, dst.ID, after.PinnedRuntimeBrokerID)
			assert.Equal(t, dst.RuntimeTarget.ID, after.PinnedRuntimeTargetID)
			assert.Equal(t, "docker", after.PinnedRuntimeTargetType)
			assert.True(t, after.PinValid())

			provisions := e.client.snapshotProvisions()
			require.Len(t, provisions, 1)
			assert.Equal(t, dst.ID, provisions[0].brokerID)
			assert.Equal(t, agent.MoveWorkspaceFreshAgentDir, provisions[0].req.ExpectExistingNFSWorkspace)
			assert.Equal(t, resp.ReincarnationID, provisions[0].req.MoveReincarnationID)
			assert.Equal(t, dst.RuntimeTarget.ID, provisions[0].req.ExpectedRuntimeTargetID)

			starts := e.client.snapshotStarts()
			require.Len(t, starts, 1)
			assert.Equal(t, dst.ID, starts[0].brokerID)
			assert.Equal(t, dst.RuntimeTarget.ID, starts[0].extras.ExpectedRuntimeTargetID)
		})
	}
}

// ============================================================================
// Area 3: Flat Cloud Run moves (experiment gate, identity authz, NativeCloudRun)
// ============================================================================

func TestFlatMove_CloudRun_GateIdentityAndNativeCloudRunLifecycle(t *testing.T) {
	const crHostSA1 = "cr-host-1@cr-project.iam.gserviceaccount.com"
	const crHostSA2 = "cr-host-2@cr-project.iam.gserviceaccount.com"
	ctx := context.Background()

	e := newFlatMoveEnv(t, map[string]bool{
		experiments.FlatRuntimeBrokers: true,
		experiments.FlatCloudRunTarget: false,
	}, false)
	checker := store.NewFakeCallerPermissionChecker().DenyTarget(crHostSA1, "caller lacks actAs on Cloud Run host SA").AllowTarget(crHostSA2)
	enforceSAAssign(e.srv, checker)

	dockerBroker := e.addFlatBroker(t, "flat-docker", "docker", true, moveFixtureStorage(), nil)
	cr1 := e.addFlatBroker(t, "flat-cr-1", "cloudrun", true, moveFixtureStorage(), nil)
	cr2 := e.addFlatBroker(t, "flat-cr-2", "cloudrun", true, moveFixtureStorage(), nil)
	_, err := e.s.SetRuntimeBrokerGCPHost(ctx, cr1.ID, crHostSA1, "cr-project")
	require.NoError(t, err)
	_, err = e.s.SetRuntimeBrokerGCPHost(ctx, cr2.ID, crHostSA2, "cr-project")
	require.NoError(t, err)

	projSA := &store.GCPServiceAccount{
		ID:                 tid("fm-cr-proj-sa-" + t.Name()),
		Scope:              store.ScopeProject,
		ScopeID:            e.project.ID,
		Email:              "agent-sa@cr-project.iam.gserviceaccount.com",
		ProjectID:          "cr-project",
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: store.GCPVerificationVerified,
		CreatedAt:          time.Now(),
	}
	require.NoError(t, e.s.CreateGCPServiceAccount(ctx, projSA))

	assignAgent := e.addAgent(t, "cr-assign", dockerBroker, "docker", true, func(ag *store.Agent) {
		ag.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
			MetadataMode:        store.GCPMetadataModeAssign,
			ServiceAccountID:    projSA.ID,
			ServiceAccountEmail: projSA.Email,
			ProjectID:           projSA.ProjectID,
		}
	})

	// 1. hub.flat_cloudrun_target off -> 412 experiment_disabled at Check 0.
	rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+assignAgent.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		ForceMove:    true,
		TargetBroker: cr1.ID,
	})
	require.Equal(t, http.StatusPreconditionFailed, rec.Code, rec.Body.String())
	code, _, verdict := decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeExperimentDisabled, code)
	assertVerdictFailedAt(t, verdict, moveCheckRuntimeTarget)
	details := decodeFlatAPIError(t, rec).Details
	assert.Equal(t, experiments.FlatCloudRunTarget, details["experiment"])

	// Enable hub.flat_cloudrun_target.
	setExperimentOverrides(t, e.srv, map[string]bool{
		experiments.FlatRuntimeBrokers: true,
		experiments.FlatCloudRunTarget: true,
	})

	// 2. Check 7 Passthrough authz: a member who can dispatch to cr1 (via AutoProvide)
	// without passthrough permission is refused with 403 at Check 7.
	cr1.AutoProvide = true
	require.NoError(t, e.s.UpdateRuntimeBroker(ctx, cr1))
	member := flatMemberUser(t, e.s, e.project.ID, "fm-cr-member-"+tidSlugSafe(t.Name()))

	ptAgent := e.addAgent(t, "cr-pt", dockerBroker, "docker", true, func(ag *store.Agent) {
		ag.OwnerID = member.ID
		ag.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
			MetadataMode: store.GCPMetadataModePassthrough,
		}
	})
	rec = doRequestAsUser(t, e.srv, member, http.MethodPost, "/api/v1/agents/"+ptAgent.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		ForceMove:    true,
		TargetBroker: cr1.ID,
	})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	code, _, verdict = decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeForbidden, code)
	assertMoveVerdictFailedCheck(t, verdict, moveCheckAccess)

	// 3. Check 7 HostSARecord: a src-bound host SA record cannot move onto cr1 (409 conflict at Check 7).
	srcHostSA := &store.GCPServiceAccount{
		ID:                 tid("fm-src-hsa-" + t.Name()),
		Scope:              store.ScopeHub,
		ScopeID:            dockerBroker.ID,
		Email:              "docker-host@cr-project.iam.gserviceaccount.com",
		ProjectID:          "cr-project",
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: store.GCPVerificationVerified,
		CreatedBy:          hostSATranslationCreator,
		CreatedAt:          time.Now(),
	}
	require.NoError(t, e.s.CreateGCPServiceAccount(ctx, srcHostSA))
	hsaAgent := e.addAgent(t, "cr-hsa", dockerBroker, "docker", true, func(ag *store.Agent) {
		ag.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
			MetadataMode:        store.GCPMetadataModeAssign,
			ServiceAccountID:    srcHostSA.ID,
			ServiceAccountEmail: srcHostSA.Email,
			ProjectID:           srcHostSA.ProjectID,
		}
	})
	rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+hsaAgent.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		ForceMove:    true,
		TargetBroker: cr1.ID,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	code, _, verdict = decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeConflict, code)
	assertMoveVerdictFailedCheck(t, verdict, moveCheckAccess)

	// 4. Live move ONTO flat Cloud Run (docker -> cr1): NativeCloudRun is marked on start on cr1.
	e.client.resetCalls()
	rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+assignAgent.ID+"/reincarnate", ReincarnateAgentRequest{
		Handoff:      "move onto cloudrun",
		ForceMove:    true,
		TargetBroker: cr1.ID,
	})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var resp1 ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp1))

	afterCR1, _ := e.waitForCompleted(t, assignAgent.ID, resp1.ReincarnationID, assignAgent.Generation)
	assert.Equal(t, cr1.ID, afterCR1.PinnedRuntimeBrokerID)
	assert.Equal(t, cr1.RuntimeTarget.ID, afterCR1.PinnedRuntimeTargetID)
	assert.Equal(t, "cloudrun", afterCR1.PinnedRuntimeTargetType)
	require.NotNil(t, afterCR1.AppliedConfig)
	assert.True(t, afterCR1.AppliedConfig.NativeCloudRun, "moving onto flat Cloud Run must mark NativeCloudRun on start")
	starts := e.client.snapshotStarts()
	require.Len(t, starts, 1)
	assert.Equal(t, cr1.RuntimeTarget.ID, starts[0].extras.ExpectedRuntimeTargetID)
	assert.Equal(t, "1", starts[0].resolvedEnv[envNativeCloudRun])

	// 5. Live move Cloud Run -> Cloud Run (cr1 -> cr2): stop on cr1 clears NativeCloudRun, start on cr2 re-marks it.
	_, err = e.s.SetAgentRunID(ctx, assignAgent.ID, "run-cr1", nil)
	require.NoError(t, err)
	e.client.resetCalls()
	rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+assignAgent.ID+"/reincarnate", ReincarnateAgentRequest{
		Handoff:      "move cr1 to cr2",
		ForceMove:    true,
		TargetBroker: cr2.ID,
	})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var resp2 ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp2))

	afterCR2, _ := e.waitForCompleted(t, assignAgent.ID, resp2.ReincarnationID, afterCR1.Generation)
	assert.Equal(t, cr2.ID, afterCR2.PinnedRuntimeBrokerID)
	assert.Equal(t, cr2.RuntimeTarget.ID, afterCR2.PinnedRuntimeTargetID)
	require.NotNil(t, afterCR2.AppliedConfig)
	assert.True(t, afterCR2.AppliedConfig.NativeCloudRun, "moving cr1 -> cr2 must re-mark NativeCloudRun on cr2")
	starts = e.client.snapshotStarts()
	require.Len(t, starts, 1)
	assert.Equal(t, cr2.RuntimeTarget.ID, starts[0].extras.ExpectedRuntimeTargetID)
	assert.Equal(t, "1", starts[0].resolvedEnv[envNativeCloudRun])

	// 6. Live move OFF flat Cloud Run (cr2 -> docker): confirmed stop on cr2 clears NativeCloudRun and docker start does not re-mark it.
	_, err = e.s.SetAgentRunID(ctx, assignAgent.ID, "run-cr2", nil)
	require.NoError(t, err)
	e.client.resetCalls()
	rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+assignAgent.ID+"/reincarnate", ReincarnateAgentRequest{
		Handoff:      "move off cloudrun",
		ForceMove:    true,
		TargetBroker: dockerBroker.ID,
	})
	require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
	var resp3 ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp3))

	afterDocker, _ := e.waitForCompleted(t, assignAgent.ID, resp3.ReincarnationID, afterCR2.Generation)
	assert.Equal(t, dockerBroker.ID, afterDocker.PinnedRuntimeBrokerID)
	assert.Equal(t, dockerBroker.RuntimeTarget.ID, afterDocker.PinnedRuntimeTargetID)
	require.NotNil(t, afterDocker.AppliedConfig)
	assert.False(t, afterDocker.AppliedConfig.NativeCloudRun, "moving off flat Cloud Run must clear NativeCloudRun")
	starts = e.client.snapshotStarts()
	require.Len(t, starts, 1)
	assert.Equal(t, dockerBroker.RuntimeTarget.ID, starts[0].extras.ExpectedRuntimeTargetID)
	assert.Empty(t, starts[0].resolvedEnv[envNativeCloudRun])
}

// ============================================================================
// Area 4: Authorization, edge cases & flat -> flat failure recovery
// ============================================================================

func TestFlatMove_UnlinkedFlatTarget_AuthzPrecedenceAndDefensiveLinkRefusal(t *testing.T) {
	ctx := context.Background()
	e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
	src := e.addFlatBroker(t, "flat-src", "kubernetes", true, moveFixtureStorage(), nil)
	unlinkedDst := e.addFlatBroker(t, "flat-unlinked-dst", "kubernetes", false, moveFixtureStorage(), nil)

	member := flatMemberUser(t, e.s, e.project.ID, "fm-authz-member-"+tidSlugSafe(t.Name()))
	a := e.addAgent(t, "unlinked-target-agent", src, "kubernetes", true, func(ag *store.Agent) {
		ag.OwnerID = member.ID
	})

	// 1. Admin (has dispatch access) -> 422 runtime_broker_not_linked with {runtimeBrokerId, projectId, verdict}, never links.
	rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		TargetBroker: unlinkedDst.ID,
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	code, msg, verdict := decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeRuntimeBrokerNotLinked, code)
	assert.Contains(t, msg, "Project Settings → Brokers")
	assert.Contains(t, msg, "ask a project owner / broker admin to link it before moving agents onto it.")
	assertVerdictFailedAt(t, verdict, moveCheckAccess)
	details := decodeFlatAPIError(t, rec).Details
	assert.Equal(t, unlinkedDst.ID, details["runtimeBrokerId"])
	assert.Equal(t, e.project.ID, details["projectId"])
	_, provErr := e.s.GetProjectProvider(ctx, e.project.ID, unlinkedDst.ID)
	assert.ErrorIs(t, provErr, store.ErrNotFound, "must not create a ProjectProvider row")

	// 2. A hub-viewer who can see unlinkedDst (holds broker.read via hub-viewer)
	// and owns the agent, but lacks broker.dispatch -> 403 forbidden (strict precedence before 422).
	viewerID := tid("fm-authz-viewer-" + t.Name())
	seedRoleUser(t, e.s, viewerID, store.SystemRoleHubViewer, false)
	viewer, err := e.s.GetUser(ctx, viewerID)
	require.NoError(t, err)
	createTestUserWithProjectRole(t, e.s, viewer.ID, viewer.Email, e.project.ID, store.ProjectRoleMember)
	a.OwnerID = viewer.ID
	require.NoError(t, e.s.UpdateAgent(ctx, a))

	rec = doRequestAsUser(t, e.srv, viewer, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		TargetBroker: unlinkedDst.ID,
	})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	code, _, verdict = decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeForbidden, code)
	assertMoveVerdictFailedCheck(t, verdict, moveCheckAccess)

	// 3. Broker policy (admin_managed_only) refuses a user-owned unlinked flat broker
	// before dispatch/link -> 403 broker_policy_admin_managed_only.
	userOwnedUnlinked := &store.RuntimeBroker{
		ID:               tid("fm-user-unlinked-" + t.Name()),
		Name:             "flat-user-unlinked",
		Slug:             "flat-user-unlinked-" + tidSlugSafe(t.Name()),
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://flat-user-unlinked.invalid",
		CreatedBy:        member.ID,
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true, AgentMoveRecreate: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget: &api.RuntimeTargetDescriptor{
			ID:          tid("fm-user-unlinked-target-" + t.Name()),
			Type:        "kubernetes",
			DisplayName: "User Unlinked Flat K8s",
		},
	}
	require.NoError(t, e.s.CreateRuntimeBroker(ctx, userOwnedUnlinked))

	expDoc, err := json.Marshal(map[string]any{
		"overrides": map[string]bool{
			experiments.FlatRuntimeBrokers:  true,
			experiments.AdminManagedBrokers: true,
		},
	})
	require.NoError(t, err)
	_, err = e.s.UpsertHubSetting(ctx, "experiments", json.RawMessage(expDoc), "test", -1, "managed")
	require.NoError(t, err)
	_, err = e.s.UpsertHubSetting(ctx, "broker_policy", json.RawMessage(`{"admin_managed_only":true}`), "test", -1, "managed")
	require.NoError(t, err)
	ops := NewOperationalSettings(e.s, emptyKoanf(), emptyKoanf())
	_, err = ops.Refresh(ctx)
	require.NoError(t, err)
	ApplySnapshot(e.srv, ops.Snapshot())
	e.srv.SetOperationalSettings(ops)

	rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		TargetBroker: userOwnedUnlinked.ID,
	})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	code, _, verdict = decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeBrokerPolicyAdminManagedOnly, code)
	assertVerdictFailedAt(t, verdict, moveCheckAccess)

	// 4. Defensive worker guard: linkMoveTargetProvider refuses unlinked flat target and never creates a ProjectProvider row.
	linkErr := e.srv.linkMoveTargetProvider(ctx, &reincarnationMove{
		SourceBrokerID: src.ID,
		TargetBrokerID: unlinkedDst.ID,
		TargetPlacement: store.PinnedPlacement{
			RuntimeBrokerID:   unlinkedDst.ID,
			RuntimeTargetID:   unlinkedDst.RuntimeTarget.ID,
			RuntimeTargetType: unlinkedDst.RuntimeTarget.Type,
		},
		ProjectID: e.project.ID,
		SelfMove:  false,
	})
	require.Error(t, linkErr)
	assert.Contains(t, linkErr.Error(), ErrCodeRuntimeBrokerNotLinked)
	_, provErr = e.s.GetProjectProvider(ctx, e.project.ID, unlinkedDst.ID)
	assert.ErrorIs(t, provErr, store.ErrNotFound, "linkMoveTargetProvider must never link a flat broker")
}

func TestFlatMove_Refusals_FlatToLegacy_ExperimentOff_NonCanonicalType_StaleAndUnpinned(t *testing.T) {
	ctx := context.Background()
	e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
	flatSrc := e.addFlatBroker(t, "flat-src", "kubernetes", true, moveFixtureStorage(), nil)
	flatDst := e.addFlatBroker(t, "flat-dst", "kubernetes", true, moveFixtureStorage(), nil)
	legacyBroker := e.addLegacyBroker(t, "legacy-broker", true, moveFixtureStorage(), nil)
	nonCanonDst := e.addFlatBroker(t, "flat-noncanon", "CloudRun", true, moveFixtureStorage(), nil)

	pinnedAgent := e.addAgent(t, "pinned-agent", flatSrc, "kubernetes", true, nil)
	legacyAgent := e.addAgent(t, "legacy-agent", legacyBroker, "kubernetes", false, func(ag *store.Agent) {
		ag.AppliedConfig.Profile = "k8s"
		ag.AppliedConfig.CreateInputs.Profile = "k8s"
	})

	// 1. Flat -> legacy refused with 409 runtime_target_move_unsupported, non-waivable by --force.
	for _, force := range []bool{false, true} {
		rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+pinnedAgent.ID+"/reincarnate", ReincarnateAgentRequest{
			DryRun:       true,
			ForceMove:    force,
			TargetBroker: legacyBroker.ID,
		})
		require.Equal(t, http.StatusConflict, rec.Code, "force=%v body=%s", force, rec.Body.String())
		code, _, verdict := decodeMoveRefusal(t, rec)
		assert.Equal(t, ErrCodeRuntimeTargetMoveUnsupported, code)
		assertVerdictFailedAt(t, verdict, moveCheckRuntimeTarget)
	}

	// 2. Non-canonical dst.RuntimeTarget.Type -> 422 runtime_target_type_unsupported at Check 0.
	rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+pinnedAgent.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		ForceMove:    true,
		TargetBroker: nonCanonDst.ID,
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	code, _, verdict := decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeRuntimeTargetTypeUnsupported, code)
	assertVerdictFailedAt(t, verdict, moveCheckRuntimeTarget)
	assert.Equal(t, "CloudRun", decodeFlatAPIError(t, rec).Details["runtimeTargetType"])

	// 3. Stale-pinned agent (pin names flatSrc while RuntimeBrokerID moved to legacyBroker) -> 409 runtime_target_pin_stale.
	staleAgent := e.addAgent(t, "stale-pinned", flatSrc, "kubernetes", true, nil)
	staleAgent.RuntimeBrokerID = legacyBroker.ID
	require.NoError(t, e.s.UpdateAgent(ctx, staleAgent))
	rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+staleAgent.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		TargetBroker: flatDst.ID,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	code, _, verdict = decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeRuntimeTargetPinStale, code)
	assertVerdictFailedAt(t, verdict, moveCheckRuntimeTarget)

	// 4. Unpinned agent on a flat source -> 409 runtime_target_pin_stale (dry-run and live, no side effects).
	unpinnedOnFlat := e.addAgent(t, "unpinned-on-flat", flatSrc, "kubernetes", false, nil)
	for _, dryRun := range []bool{true, false} {
		rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+unpinnedOnFlat.ID+"/reincarnate", ReincarnateAgentRequest{
			DryRun:       dryRun,
			TargetBroker: flatDst.ID,
		})
		require.Equal(t, http.StatusConflict, rec.Code, "dryRun=%v body=%s", dryRun, rec.Body.String())
		code, _, verdict = decodeMoveRefusal(t, rec)
		assert.Equal(t, ErrCodeRuntimeTargetPinStale, code)
		assertVerdictFailedAt(t, verdict, moveCheckRuntimeTarget)
	}
	assert.Empty(t, e.client.snapshotProvisions(), "no side effects on stale/unpinned refusal")

	// 5. hub.flat_runtime_brokers off -> 412 experiment_disabled for BOTH flat -> flat and legacy -> flat.
	setExperimentOverrides(t, e.srv, map[string]bool{experiments.FlatRuntimeBrokers: false})
	for _, tc := range []struct {
		name  string
		agent *store.Agent
	}{
		{name: "flat_to_flat", agent: pinnedAgent},
		{name: "legacy_to_flat", agent: legacyAgent},
	} {
		rec = doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+tc.agent.ID+"/reincarnate", ReincarnateAgentRequest{
			DryRun:       true,
			TargetBroker: flatDst.ID,
		})
		require.Equal(t, http.StatusPreconditionFailed, rec.Code, "%s body=%s", tc.name, rec.Body.String())
		code, _, verdict = decodeMoveRefusal(t, rec)
		assert.Equal(t, ErrCodeExperimentDisabled, code)
		assertVerdictFailedAt(t, verdict, moveCheckRuntimeTarget)
		details := decodeFlatAPIError(t, rec).Details
		assert.Equal(t, experiments.FlatRuntimeBrokers, details["experiment"])
	}
}

func TestFlatMove_SelfMove_LinkedVsUnlinkedFlatBroker(t *testing.T) {
	ctx := context.Background()
	e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
	src := e.addFlatBroker(t, "flat-self-src", "kubernetes", true, moveFixtureStorage(), nil)
	linkedDst := e.addFlatBroker(t, "flat-self-linked", "kubernetes", true, moveFixtureStorage(), nil)
	unlinkedDst := e.addFlatBroker(t, "flat-self-unlinked", "kubernetes", false, moveFixtureStorage(), nil)
	unlinkedDst.AutoProvide = true
	require.NoError(t, e.s.UpdateRuntimeBroker(ctx, unlinkedDst))

	a := e.addAgent(t, "self-move-agent", src, "kubernetes", true, nil)
	selfID := agentIdentityFor(a.ID, e.project.ID, ScopeAgentCreate)

	// 1. Self-move onto an unlinked flat broker -> 409 conflict at Check 7, never links.
	req := reincarnateRequest(t, a.ID, selfID, ReincarnateAgentRequest{
		Handoff:      "self move unlinked",
		TargetBroker: unlinkedDst.ID,
	})
	rec := httptest.NewRecorder()
	e.srv.handleReincarnateAgent(rec, req, a.ID)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	code, _, verdict := decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeConflict, code)
	assertVerdictFailedAt(t, verdict, moveCheckAccess)
	_, provErr := e.s.GetProjectProvider(ctx, e.project.ID, unlinkedDst.ID)
	assert.ErrorIs(t, provErr, store.ErrNotFound, "self-move must never link unlinked flat broker")

	// 2. Self-move onto a linked flat broker -> dry-run 200 OK and live move succeeds & re-pins to linkedDst.
	dryReq := reincarnateRequest(t, a.ID, selfID, ReincarnateAgentRequest{
		DryRun:       true,
		TargetBroker: linkedDst.ID,
	})
	dryRec := httptest.NewRecorder()
	e.srv.handleReincarnateAgent(dryRec, dryReq, a.ID)
	require.Equal(t, http.StatusOK, dryRec.Code, dryRec.Body.String())
	var dryResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(dryRec.Body.Bytes(), &dryResp))
	require.NotNil(t, dryResp.MoveVerdict)
	assert.True(t, dryResp.MoveVerdict.Eligible)
	assert.Empty(t, dryResp.MoveVerdict.Profile)
	assert.Equal(t, "kubernetes", dryResp.MoveVerdict.RuntimeType)

	liveReq := reincarnateRequest(t, a.ID, selfID, ReincarnateAgentRequest{
		Handoff:      "self move linked",
		TargetBroker: linkedDst.ID,
	})
	liveRec := httptest.NewRecorder()
	e.srv.handleReincarnateAgent(liveRec, liveReq, a.ID)
	require.Equal(t, http.StatusAccepted, liveRec.Code, liveRec.Body.String())
	var liveResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(liveRec.Body.Bytes(), &liveResp))

	after, _ := e.waitForCompleted(t, a.ID, liveResp.ReincarnationID, a.Generation)
	assert.Equal(t, linkedDst.ID, after.RuntimeBrokerID)
	assert.Equal(t, linkedDst.ID, after.PinnedRuntimeBrokerID)
	assert.Equal(t, linkedDst.RuntimeTarget.ID, after.PinnedRuntimeTargetID)
	assert.True(t, after.PinValid())
}

func TestFlatMove_FlatToFlat_RollbackSoftDeleteAndStaleSweep(t *testing.T) {
	t.Run("live_rollback_provision_and_start_failure", func(t *testing.T) {
		for _, failStage := range []string{"provision", "start"} {
			t.Run(failStage, func(t *testing.T) {
				e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
				src := e.addFlatBroker(t, "f2f-src", "kubernetes", true, moveFixtureStorage(), nil)
				dst := e.addFlatBroker(t, "f2f-dst", "kubernetes", true, moveFixtureStorage(), nil)
				a := e.addAgent(t, "f2f-rb-"+failStage, src, "kubernetes", true, nil)

				if failStage == "provision" {
					e.client.provisionHook = func(_ context.Context, _ string, _ *RemoteCreateAgentRequest) error {
						return errors.New("simulated dst provision failure")
					}
				} else {
					e.client.startHook = func(_ context.Context, _ string, _ StartExtras) error {
						return fmt.Errorf("definitive start refusal: %w", errStartRequestNotSent)
					}
				}

				rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
					Handoff:      "flat rollback",
					TargetBroker: dst.ID,
				})
				require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
				var resp ReincarnateAgentResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

				after, _ := e.waitForFailed(t, a.ID, resp.ReincarnationID)
				assert.Equal(t, src.ID, after.RuntimeBrokerID)
				assert.Equal(t, src.ID, after.PinnedRuntimeBrokerID)
				assert.Equal(t, src.RuntimeTarget.ID, after.PinnedRuntimeTargetID)
				assert.Equal(t, src.RuntimeTarget.Type, after.PinnedRuntimeTargetType)
				assert.True(t, after.PinValid())

				e.assertStartableOnSource(t, a.ID, src)
			})
		}
	})

	t.Run("soft_deleted_rollback_restores_src_pin", func(t *testing.T) {
		ctx := context.Background()
		e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
		src := e.addFlatBroker(t, "f2f-sd-src", "kubernetes", true, moveFixtureStorage(), nil)
		dst := e.addFlatBroker(t, "f2f-sd-dst", "kubernetes", true, moveFixtureStorage(), nil)
		a := e.addAgent(t, "f2f-softdel", src, "kubernetes", true, nil)

		e.client.provisionHook = func(_ context.Context, _ string, _ *RemoteCreateAgentRequest) error {
			cur, err := e.s.GetAgent(ctx, a.ID)
			require.NoError(t, err)
			require.Equal(t, dst.ID, cur.PinnedRuntimeBrokerID)
			require.Equal(t, dst.RuntimeTarget.ID, cur.PinnedRuntimeTargetID)

			deletedAt := time.Now()
			n, delErr := e.s.FinalizeAgentDeletion(ctx, a.ID, store.DeletionPredicate{}, store.DeletionFinalizeSoft,
				store.DeletionFields{DeletedAt: &deletedAt}, nil)
			require.NoError(t, delErr)
			require.Equal(t, 1, n)
			return errors.New("simulated provision failure after soft-delete")
		}

		rec := doRequest(t, e.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
			Handoff:      "flat soft-delete rollback",
			TargetBroker: dst.ID,
		})
		require.Equal(t, http.StatusAccepted, rec.Code, rec.Body.String())
		var resp ReincarnateAgentResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

		after, _ := e.waitForFailed(t, a.ID, resp.ReincarnationID)
		assert.False(t, after.DeletedAt.IsZero())
		assert.Equal(t, src.ID, after.RuntimeBrokerID)
		assert.Equal(t, src.ID, after.PinnedRuntimeBrokerID)
		assert.Equal(t, src.RuntimeTarget.ID, after.PinnedRuntimeTargetID)
		assert.Equal(t, src.RuntimeTarget.Type, after.PinnedRuntimeTargetType)
		assert.True(t, after.PinValid())
	})

	t.Run("stale_sweep_restores_src_pin", func(t *testing.T) {
		for _, afterAssign := range []bool{false, true} {
			name := "before_target_assignment"
			recState := store.AgentReincarnationStateStopping
			agentState := store.ReincarnationStateStopping
			if afterAssign {
				name = "after_target_assignment"
				recState = store.AgentReincarnationStateProvisioning
				agentState = store.ReincarnationStateProvisioning
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				e := newFlatMoveEnv(t, map[string]bool{experiments.FlatRuntimeBrokers: true}, false)
				src := e.addFlatBroker(t, "f2f-sw-src", "kubernetes", true, moveFixtureStorage(), nil)
				dst := e.addFlatBroker(t, "f2f-sw-dst", "kubernetes", true, moveFixtureStorage(), nil)
				a := e.addAgent(t, "f2f-sweep-"+name, src, "kubernetes", true, nil)
				prevCfg := *a.AppliedConfig

				a.ReincarnationState = agentState
				require.NoError(t, e.s.UpdateAgent(ctx, a))

				if afterAssign {
					rePinned, err := e.s.SetAgentPinnedRuntimeTarget(ctx, a.ID, a.Placement(), store.PinnedPlacement{
						RuntimeBrokerID:   dst.ID,
						RuntimeTargetID:   dst.RuntimeTarget.ID,
						RuntimeTargetType: dst.RuntimeTarget.Type,
					})
					require.NoError(t, err)
					require.Equal(t, dst.ID, rePinned.PinnedRuntimeBrokerID)
				}

				recRow := &store.AgentReincarnation{
					AgentID:                       a.ID,
					FromGeneration:                1,
					ToGeneration:                  2,
					State:                         recState,
					PreviousAppliedConfig:         &prevCfg,
					SourceBrokerID:                src.ID,
					TargetBrokerID:                dst.ID,
					SourcePinnedRuntimeTargetID:   src.RuntimeTarget.ID,
					SourcePinnedRuntimeTargetType: src.RuntimeTarget.Type,
				}
				require.NoError(t, e.s.CreateAgentReincarnation(ctx, recRow))

				swept, err := e.srv.sweepStaleReincarnationsOlderThan(ctx, time.Now().Add(time.Hour))
				require.NoError(t, err)
				require.Equal(t, 1, swept)

				got, err := e.s.GetAgent(ctx, a.ID)
				require.NoError(t, err)
				assert.Equal(t, store.ReincarnationStateFailed, got.ReincarnationState)
				assert.Equal(t, src.ID, got.RuntimeBrokerID)
				assert.Equal(t, src.ID, got.PinnedRuntimeBrokerID)
				assert.Equal(t, src.RuntimeTarget.ID, got.PinnedRuntimeTargetID)
				assert.Equal(t, src.RuntimeTarget.Type, got.PinnedRuntimeTargetType)
				assert.True(t, got.PinValid())

				e.assertStartableOnSource(t, a.ID, src)
			})
		}
	})
}
