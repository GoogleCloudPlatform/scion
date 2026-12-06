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

//go:build !no_sqlite

package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// entryPointMigrationHooks configures one-shot workspace migration commits on
// a *hubstorefakes.HookStore (avoiding a new store.Store embed).
type entryPointMigrationHooks struct {
	hook                *hubstorefakes.HookStore
	mu                  sync.Mutex
	onBeforeGetAgent    func(ctx context.Context, id string)
	onGetAgent          func(ctx context.Context, id string)
	onGetAgentBySlug    func(ctx context.Context, projectID, slug string)
	onUpdateAgentStatus func(ctx context.Context, id string, status store.AgentStatusUpdate)
}

func newEntryPointMigrationHooks(raw store.Store, fault *storeFaultSwitch) *entryPointMigrationHooks {
	h := &entryPointMigrationHooks{
		hook: &hubstorefakes.HookStore{Store: raw, Fault: fault},
	}
	h.hook.OnGetAgent = func(ctx context.Context, id string) (*store.Agent, error) {
		h.mu.Lock()
		before := h.onBeforeGetAgent
		h.onBeforeGetAgent = nil
		h.mu.Unlock()
		if before != nil {
			before(ctx, id)
		}
		a, err := raw.GetAgent(ctx, id)
		if err == nil {
			h.mu.Lock()
			fn := h.onGetAgent
			h.onGetAgent = nil
			h.mu.Unlock()
			if fn != nil {
				fn(ctx, id)
			}
		}
		return a, err
	}
	h.hook.OnGetAgentBySlug = func(ctx context.Context, projectID, slug string) (*store.Agent, error) {
		a, err := raw.GetAgentBySlug(ctx, projectID, slug)
		if err == nil {
			h.mu.Lock()
			fn := h.onGetAgentBySlug
			h.onGetAgentBySlug = nil
			h.mu.Unlock()
			if fn != nil {
				fn(ctx, projectID, slug)
			}
		}
		return a, err
	}
	h.hook.OnUpdateAgentStatus = func(ctx context.Context, id string, status store.AgentStatusUpdate) error {
		err := raw.UpdateAgentStatus(ctx, id, status)
		if err == nil {
			h.mu.Lock()
			fn := h.onUpdateAgentStatus
			h.mu.Unlock()
			if fn != nil {
				fn(ctx, id, status)
			}
		}
		return err
	}
	return h
}

type entryPointCaptureDispatcher struct {
	*reincarnateTestDispatcher
	capMu         sync.Mutex
	starts        []*store.AgentAppliedConfig
	restarts      []*store.AgentAppliedConfig
	creates       []*store.AgentAppliedConfig
	finalizes     []*store.AgentAppliedConfig
	onStart       func(ctx context.Context, agent *store.Agent)
	onStop        func(ctx context.Context, agent *store.Agent)
	onReprovision func(ctx context.Context, agent *store.Agent)
}

func (d *entryPointCaptureDispatcher) DispatchAgentRestart(ctx context.Context, agent *store.Agent) error {
	d.capMu.Lock()
	var cfg *store.AgentAppliedConfig
	if agent != nil {
		cfg = cloneAppliedConfig(agent.AppliedConfig)
	}
	d.restarts = append(d.restarts, cfg)
	d.capMu.Unlock()
	return nil
}

func (d *entryPointCaptureDispatcher) DispatchAgentStart(ctx context.Context, agent *store.Agent, task string, resume bool) error {
	d.capMu.Lock()
	var cfg *store.AgentAppliedConfig
	if agent != nil {
		cfg = cloneAppliedConfig(agent.AppliedConfig)
	}
	d.starts = append(d.starts, cfg)
	fn := d.onStart
	d.capMu.Unlock()
	if err := d.reincarnateTestDispatcher.DispatchAgentStart(ctx, agent, task, resume); err != nil {
		return err
	}
	if fn != nil {
		fn(ctx, agent)
	}
	return nil
}

func (d *entryPointCaptureDispatcher) DispatchAgentCreate(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error) {
	d.capMu.Lock()
	var cfg *store.AgentAppliedConfig
	if agent != nil {
		cfg = cloneAppliedConfig(agent.AppliedConfig)
	}
	d.creates = append(d.creates, cfg)
	d.capMu.Unlock()
	return &CreateDispatchResult{}, nil
}

func (d *entryPointCaptureDispatcher) DispatchAgentCreateWithGather(ctx context.Context, agent *store.Agent) (*CreateDispatchResult, error) {
	return d.DispatchAgentCreate(ctx, agent)
}

func (d *entryPointCaptureDispatcher) DispatchFinalizeEnv(ctx context.Context, agent *store.Agent, env map[string]string) (*CreateDispatchResult, error) {
	d.capMu.Lock()
	var cfg *store.AgentAppliedConfig
	if agent != nil {
		cfg = cloneAppliedConfig(agent.AppliedConfig)
	}
	d.finalizes = append(d.finalizes, cfg)
	d.capMu.Unlock()
	return &CreateDispatchResult{}, nil
}

func (d *entryPointCaptureDispatcher) DispatchAgentStop(ctx context.Context, agent *store.Agent) error {
	if err := d.reincarnateTestDispatcher.DispatchAgentStop(ctx, agent); err != nil {
		return err
	}
	d.capMu.Lock()
	fn := d.onStop
	d.onStop = nil
	d.capMu.Unlock()
	if fn != nil {
		fn(ctx, agent)
	}
	return nil
}

func (d *entryPointCaptureDispatcher) DispatchAgentReprovision(ctx context.Context, agent *store.Agent, opts ReprovisionOptions) error {
	if err := d.reincarnateTestDispatcher.DispatchAgentReprovision(ctx, agent, opts); err != nil {
		return err
	}
	d.capMu.Lock()
	fn := d.onReprovision
	d.onReprovision = nil
	d.capMu.Unlock()
	if fn != nil {
		fn(ctx, agent)
	}
	return nil
}

func commitTestWorkspaceMigration(t *testing.T, s store.Store, projectID string) {
	t.Helper()
	ctx := context.Background()
	mig := &store.ProjectWorkspaceMigration{
		ProjectID:     projectID,
		FromMode:      string(store.SharingModeSharedPlain),
		ToMode:        string(store.SharingModeClonePerAgent),
		GitRemote:     "https://github.com/org/repo",
		DefaultBranch: "main",
		PreserveAs:    "orig-workspace",
		State:         store.WorkspaceMigrationStateCommitting,
		Step:          store.WorkspaceMigrationStateCommitting,
	}
	require.NoError(t, s.CreateProjectWorkspaceMigration(ctx, mig))
	depth := 1
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, _, err := s.CommitProjectWorkspaceMigration(ctx, store.WorkspaceMigrationCommitInput{
		MigrationID: mig.ID,
		ProjectID:   projectID,
		GitRemote:   "github.com/org/repo",
		Labels: map[string]string{
			store.LabelWorkspaceMode: store.WorkspaceModePerAgent,
			store.LabelCloneURL:      "https://github.com/org/repo.git",
			store.LabelSourceURL:     "github.com/org/repo",
			store.LabelDefaultBranch: "main",
		},
		AppendSharedDir: api.SharedDir{Name: "orig-workspace", ReadOnly: false},
		AgentGitClone: &api.GitCloneConfig{
			URL:    "https://github.com/org/repo.git",
			Branch: "main",
			Depth:  &depth,
		},
		FinalState:  store.WorkspaceMigrationStateCompleted,
		CompletedAt: &now,
	})
	require.NoError(t, err)
}

func assertDispatchedMigratedWorkspace(t *testing.T, label string, cfg *store.AgentAppliedConfig) {
	t.Helper()
	require.NotNil(t, cfg, "%s: dispatched AppliedConfig is nil", label)
	require.Empty(t, cfg.Workspace, "%s: dispatched Workspace must be cleared after migration", label)
	require.Empty(t, cfg.Branch, "%s: dispatched Branch must be cleared after migration", label)
	require.NotNil(t, cfg.GitClone, "%s: dispatched GitClone must be populated after migration", label)
	require.Equal(t, "https://github.com/org/repo.git", cfg.GitClone.URL, "%s: GitClone.URL", label)
	require.Equal(t, "main", cfg.GitClone.Branch, "%s: GitClone.Branch", label)
}

func newEntryPointMigrationHarness(t *testing.T) (*Server, *entryPointMigrationHooks, store.Store, *store.Project, *store.RuntimeBroker, *entryPointCaptureDispatcher) {
	t.Helper()
	baseDisp := newReincarnateTestDispatcher()
	capDisp := &entryPointCaptureDispatcher{reincarnateTestDispatcher: baseDisp}
	var wrap *entryPointMigrationHooks
	var rawStore store.Store
	var fault *storeFaultSwitch
	srv, s, proj, broker := setupReincarnateTestServerWith(t, capDisp, func(srv *Server) {
		_, fault = installStoreFault(t, srv, func(inner store.Store, f *storeFaultSwitch) *hubstorefakes.HookStore {
			rawStore = inner
			wrap = newEntryPointMigrationHooks(inner, f)
			return wrap.hook
		})
	})
	require.NotNil(t, wrap)
	fault.Arm()
	srv.SetEmbeddedBrokerID(broker.ID)
	_ = s
	return srv, wrap, rawStore, proj, broker, capDisp
}

func newPreMigrationAgent(t *testing.T, s store.Store, proj *store.Project, broker *store.RuntimeBroker, phase state.Phase, mutate func(*store.Agent)) *store.Agent {
	t.Helper()
	return newReincarnateTestAgent(t, s, proj, broker, func(a *store.Agent) {
		a.Slug = "pre-mig-agent"
		a.Name = "pre-mig-agent"
		a.Phase = string(phase)
		a.AppliedConfig = &store.AgentAppliedConfig{
			Image:     "scion-agent:test",
			Workspace: "/old/shared/workspace",
			Branch:    "old-branch",
		}
		if mutate != nil {
			mutate(a)
		}
	})
}

// TestWorkspaceMigration_EntryPoint_HTTPStartAndResume verifies that both
// HTTP start and HTTP resume refresh a stale pre-migration agent snapshot
// loaded before a workspace migration commits.
func TestWorkspaceMigration_EntryPoint_HTTPStartAndResume(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phase  state.Phase
		resume bool
	}{
		{"start", state.PhaseStopped, false},
		{"resume", state.PhaseSuspended, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
			agent := newPreMigrationAgent(t, rawStore, proj, broker, tc.phase, nil)

			// Commit the migration inside beginStartDispatch right after it
			// writes PhaseStarting (after the handler has loaded its stale
			// pre-migration snapshot) and before refreshAgentWorkspaceForDispatch.
			var committed bool
			wrap.onUpdateAgentStatus = func(_ context.Context, id string, status store.AgentStatusUpdate) {
				if !committed && id == agent.ID && status.Phase == string(state.PhaseStarting) {
					committed = true
					commitTestWorkspaceMigration(t, rawStore, proj.ID)
				}
			}

			body := map[string]any{}
			if tc.resume {
				body["resume"] = true
			}
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", body)
			require.Equalf(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
			require.True(t, committed, "migration must have committed during beginStartDispatch")
			require.Len(t, capDisp.starts, 1)
			assertDispatchedMigratedWorkspace(t, "http-"+tc.name, capDisp.starts[0])
		})
	}
}

// TestWorkspaceMigration_EntryPoint_HTTPRestartBothLegs verifies both legs of
// HTTP restart: (a) migration commits after initial GetAgent before the
// pre-stop beginStartDispatch leg, and (b) migration commits during
// DispatchAgentStop between the stop leg and the start leg
// (startAgentCore with Dispatch != nil).
func TestWorkspaceMigration_EntryPoint_HTTPRestartBothLegs(t *testing.T) {
	t.Run("pre-stop-leg", func(t *testing.T) {
		srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
		agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseRunning, nil)

		// For a running agent, handleAgentLifecycle performs its own GetAgent
		// after the route/authz GetAgent (call #2), and beginStartDispatch
		// skips PhaseStarting because the agent is already running. Commit the
		// migration immediately after the handler's GetAgent (#2) so the
		// handler holds a stale pre-migration snapshot entering
		// beginStartDispatch.
		var getCount int
		var committed bool
		var armGet func()
		armGet = func() {
			wrap.mu.Lock()
			wrap.onGetAgent = func(_ context.Context, id string) {
				if id == agent.ID {
					getCount++
					if getCount == 2 && !committed {
						committed = true
						commitTestWorkspaceMigration(t, rawStore, proj.ID)
						return
					}
				}
				if !committed {
					armGet()
				}
			}
			wrap.mu.Unlock()
		}
		armGet()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/restart", nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		require.True(t, committed, "migration must have committed after handler GetAgent and before beginStartDispatch")
		require.Len(t, capDisp.starts, 1)
		assertDispatchedMigratedWorkspace(t, "restart-pre-stop", capDisp.starts[0])
	})

	t.Run("start-leg-after-stop", func(t *testing.T) {
		srv, _, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
		agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseRunning, nil)

		capDisp.onStop = func(_ context.Context, _ *store.Agent) {
			commitTestWorkspaceMigration(t, rawStore, proj.ID)
		}

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/restart", nil)
		require.Equalf(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
		require.Equal(t, 1, capDisp.stopCalls)
		require.Len(t, capDisp.starts, 1)
		assertDispatchedMigratedWorkspace(t, "restart-after-stop", capDisp.starts[0])
	})
}

// TestWorkspaceMigration_EntryPoint_DMWake verifies wakeAgentForDM refreshes
// a stale pre-migration agent snapshot across a committed migration.
func TestWorkspaceMigration_EntryPoint_DMWake(t *testing.T) {
	srv, _, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
	agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseSuspended, nil)
	capDisp.onStart = func(_ context.Context, a *store.Agent) {
		// wakeAgentForDM re-asserts PhaseStarting in AfterStart, then waits
		// for an async status report transitioning the agent to PhaseRunning
		// with a ready activity.
		go func() {
			time.Sleep(25 * time.Millisecond)
			_ = rawStore.UpdateAgentStatus(context.Background(), a.ID, store.AgentStatusUpdate{
				Phase:    string(state.PhaseRunning),
				Activity: string(state.ActivityWaitingForInput),
			})
		}()
	}

	staleSnap, err := rawStore.GetAgent(context.Background(), agent.ID)
	require.NoError(t, err)
	commitTestWorkspaceMigration(t, rawStore, proj.ID)

	res, dmErr := srv.wakeAgentForDM(context.Background(), staleSnap)
	require.Nil(t, dmErr, "wakeAgentForDM failed: %+v", dmErr)
	require.NotNil(t, res)
	require.Len(t, capDisp.starts, 1)
	assertDispatchedMigratedWorkspace(t, "dm-wake", capDisp.starts[0])
}

// TestWorkspaceMigration_EntryPoint_CommandRunWake verifies command-run wake
// (executeCommandRun -> startAgentCore) refreshes a stale pre-migration agent
// snapshot across a migration committed right after TransitionCommandRunToWaking.
func TestWorkspaceMigration_EntryPoint_CommandRunWake(t *testing.T) {
	var (
		mu       sync.Mutex
		captured []*store.AgentAppliedConfig
		fx       *cmdRunExecFixture
	)
	newRunID := api.NewUUID()
	disp := &cmdRunP2Dispatcher{
		onStart: func(ctx context.Context, agent *store.Agent, task string, resume bool) error {
			mu.Lock()
			if agent != nil {
				captured = append(captured, cloneAppliedConfig(agent.AppliedConfig))
			}
			mu.Unlock()
			if _, err := fx.store.SetAgentRunID(ctx, agent.ID, newRunID, nil); err != nil {
				return err
			}
			agent.RunID = newRunID
			go func() {
				time.Sleep(20 * time.Millisecond)
				fx.startControlAgentAs(t, fx.public.URL, newRunID, true, execControlOptions(t), fx.capture.wrap)
			}()
			return nil
		},
	}
	fx = newCmdRunP2Fixture(t, disp, nil)
	rawStore := fx.store

	// Give the suspended exec agent a pre-migration AppliedConfig.
	ag, err := rawStore.GetAgent(context.Background(), fx.agent.ID)
	require.NoError(t, err)
	ag.AppliedConfig = &store.AgentAppliedConfig{
		Image:     "scion-agent:test",
		Workspace: "/old/shared/workspace",
		Branch:    "old-branch",
	}
	require.NoError(t, rawStore.UpdateAgent(context.Background(), ag))

	reqRow := fx.createPendingRequest(t, "wake-mig", "echo ok")
	origHook := commandRunExecHook
	t.Cleanup(func() { commandRunExecHook = origHook })
	var migOnce sync.Once
	commandRunExecHook = func(stage, _ string) {
		if stage == commandRunStageWaking {
			migOnce.Do(func() {
				commitTestWorkspaceMigration(t, rawStore, ag.ProjectID)
			})
		}
	}

	rec := fx.postApprove(t, fx.owner, reqRow, "wake-mig-idem")
	require.Equalf(t, http.StatusAccepted, rec.Code, "body=%s", rec.Body.String())

	var appResp struct {
		Run struct {
			RunID string `json:"runId"`
		} `json:"run"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &appResp))
	fin := fx.waitRunFinished(t, appResp.Run.RunID)
	require.Equal(t, store.CommandRunStatusSucceeded, fin.Status)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, captured, 1)
	assertDispatchedMigratedWorkspace(t, "command-run-wake", captured[0])
}

// TestWorkspaceMigration_EntryPoint_CreateExistingBranches verifies all three
// startAgentCore branches inside handleExistingAgent (POST /api/v1/agents on
// an existing agent): resume (branch 1), forced error recovery (branch 2),
// and stopped restart (branch 3).
func TestWorkspaceMigration_EntryPoint_CreateExistingBranches(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phase  state.Phase
		resume bool
		force  bool
		task   string
	}{
		{"resume-suspended", state.PhaseSuspended, true, false, "continue"},
		{"forced-error-recovery", state.PhaseError, true, true, "recover"},
		{"created-start", state.PhaseCreated, false, false, "fresh task"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
			agent := newPreMigrationAgent(t, rawStore, proj, broker, tc.phase, nil)

			wrap.onGetAgentBySlug = func(_ context.Context, projectID, slug string) {
				if projectID == proj.ID && slug == agent.Slug {
					commitTestWorkspaceMigration(t, rawStore, proj.ID)
				}
			}

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
				Name:        agent.Slug,
				ProjectID:   proj.ID,
				Task:        tc.task,
				Resume:      tc.resume,
				ForceResume: tc.force,
			})
			require.Equalf(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
			require.Len(t, capDisp.starts, 1)
			assertDispatchedMigratedWorkspace(t, "create-existing-"+tc.name, capDisp.starts[0])
		})
	}
}

// TestWorkspaceMigration_EntryPoint_HTTPCreateAndHeadlessCreate verifies that
// both HTTP create (POST /api/v1/agents) and headless create
// (createAgentHeadless) refresh workspace fields inside createUnderClaim when
// a migration commits after CreateAgent inserts the new row.
func TestWorkspaceMigration_EntryPoint_HTTPCreateAndHeadlessCreate(t *testing.T) {
	t.Run("http-create", func(t *testing.T) {
		srv, wrap, rawStore, proj, _, capDisp := newEntryPointMigrationHarness(t)
		ensureStandingRoot(t, rawStore, proj.ID, DevUserID)

		wrap.onBeforeGetAgent = func(ctx context.Context, id string) {
			if _, err := rawStore.GetAgent(ctx, id); err == nil {
				commitTestWorkspaceMigration(t, rawStore, proj.ID)
			}
		}

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
			Name:      "new-http-agent",
			ProjectID: proj.ID,
			Task:      "hello",
		})
		require.Equalf(t, http.StatusCreated, rec.Code, "body=%s", rec.Body.String())
		require.Len(t, capDisp.creates, 1)
		assertDispatchedMigratedWorkspace(t, "http-create", capDisp.creates[0])
	})

	t.Run("headless-create", func(t *testing.T) {
		srv, wrap, rawStore, proj, _, capDisp := newEntryPointMigrationHarness(t)
		ensureStandingRoot(t, rawStore, proj.ID, DevUserID)

		wrap.onBeforeGetAgent = func(ctx context.Context, id string) {
			if _, err := rawStore.GetAgent(ctx, id); err == nil {
				commitTestWorkspaceMigration(t, rawStore, proj.ID)
			}
		}

		ident := NewAuthenticatedUser(DevUserID, "dev@test.local", "Dev", "admin", "dev")
		ctx := contextWithIdentity(context.Background(), ident)
		rr := headlessResolvedRole{preCapRole: AgentRoleNone}
		created, err := srv.createAgentHeadless(ctx, HeadlessCreate{
			ProjectID: proj.ID,
			Authority: FireAuthority{
				PrincipalKind:  store.DelegationPrincipalUser,
				PrincipalID:    DevUserID,
				CredentialKind: string(store.SourceCredentialDevLocal),
			},
			EdgeCeiling: store.EffectCeiling{Kind: store.EffectCeilingPrincipal},
			EdgeProvenance: store.AuthorityProvenance{
				ProvenanceVersion:           1,
				SourcePrincipalKind:         store.DelegationPrincipalUser,
				SourcePrincipalID:           DevUserID,
				SourceCredentialKind:        store.SourceCredentialScheduler,
				SourceEventID:               tid("evt-headless"),
				SourceAuthorizationRevision: 1,
			},
			Identity:     ident,
			NoAuth:       true,
			resolvedRole: &rr,
			Name:         "new-headless-agent",
			Task:         "hello",
		})
		require.NoError(t, err)
		require.NotNil(t, created)
		require.Len(t, capDisp.creates, 1)
		assertDispatchedMigratedWorkspace(t, "headless-create", capDisp.creates[0])
	})
}

// TestWorkspaceMigration_EntryPoint_EnvSubmitFinalize verifies POST
// /api/v1/projects/{projectId}/agents/{agentId}/env refreshes a stale
// pre-migration snapshot inside createUnderClaim before DispatchFinalizeEnv.
func TestWorkspaceMigration_EntryPoint_EnvSubmitFinalize(t *testing.T) {
	srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
	agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseProvisioning, func(a *store.Agent) {
		a.RunIntent = store.RunIntentStopped
	})

	// Commit the migration only after submitAgentEnv's own GetAgent has loaded
	// the stale pre-migration row and createUnderClaim's withStartClaim has
	// flipped RunIntent to running, immediately before
	// refreshAgentWorkspaceForDispatch reads the agent.
	var committed bool
	var armBeforeGet func()
	armBeforeGet = func() {
		wrap.mu.Lock()
		wrap.onBeforeGetAgent = func(ctx context.Context, id string) {
			if !committed && id == agent.ID {
				if cur, err := rawStore.GetAgent(ctx, id); err == nil && cur.RunIntent == store.RunIntentRunning {
					committed = true
					commitTestWorkspaceMigration(t, rawStore, proj.ID)
					return
				}
			}
			if !committed {
				armBeforeGet()
			}
		}
		wrap.mu.Unlock()
	}
	armBeforeGet()

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/agents/"+agent.ID+"/env", map[string]any{
		"env": map[string]string{"FOO": "bar"},
	})
	require.Equalf(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.True(t, committed, "migration must have committed after createUnderClaim acquired start claim")
	require.Len(t, capDisp.finalizes, 1)
	assertDispatchedMigratedWorkspace(t, "env-submit-finalize", capDisp.finalizes[0])
}

// TestWorkspaceMigration_EntryPoint_WorkspaceSyncToFinalize verifies POST
// /api/v1/agents/{id}/workspace/sync-to/finalize refreshes a stale
// pre-migration snapshot inside createUnderClaim before DispatchAgentCreate.
func TestWorkspaceMigration_EntryPoint_WorkspaceSyncToFinalize(t *testing.T) {
	srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
	srv.SetStorage(newMockStorage("test-bucket"))
	agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseProvisioning, func(a *store.Agent) {
		a.RunIntent = store.RunIntentStopped
	})

	// Commit the migration after the handler's initial GetAgent + UpdateAgent
	// completes, immediately before createUnderClaim's refreshAgentWorkspaceForDispatch
	// reads the agent again.
	wrap.onGetAgent = func(_ context.Context, id string) {
		if id == agent.ID {
			wrap.mu.Lock()
			wrap.onBeforeGetAgent = func(_ context.Context, nextID string) {
				if nextID == agent.ID {
					commitTestWorkspaceMigration(t, rawStore, proj.ID)
				}
			}
			wrap.mu.Unlock()
		}
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/workspace/sync-to/finalize",
		map[string]any{"manifest": map[string]any{"version": "1.0", "files": []any{}}})
	require.Equalf(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Len(t, capDisp.creates, 1)
	assertDispatchedMigratedWorkspace(t, "workspace-sync-to-finalize", capDisp.creates[0])
}

// TestWorkspaceMigration_EntryPoint_ReconcileDispatches verifies both
// reconcile dispatch executors (execDispatchStart and execDispatchFinalizeEnv)
// refresh a stale pre-migration snapshot across a committed migration.
func TestWorkspaceMigration_EntryPoint_ReconcileDispatches(t *testing.T) {
	t.Run("execDispatchStart", func(t *testing.T) {
		srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
		agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseStarting, nil)

		wrap.onGetAgent = func(_ context.Context, id string) {
			if id == agent.ID {
				commitTestWorkspaceMigration(t, rawStore, proj.ID)
			}
		}

		_, err := srv.execDispatchStart(context.Background(), store.BrokerDispatch{
			ID:      tid("disp-start"),
			AgentID: agent.ID,
			Op:      "start",
		})
		require.NoError(t, err)
		require.Len(t, capDisp.starts, 1)
		assertDispatchedMigratedWorkspace(t, "reconcile-execDispatchStart", capDisp.starts[0])
	})

	t.Run("execDispatchFinalizeEnv", func(t *testing.T) {
		srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
		agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseProvisioning, nil)

		wrap.onGetAgent = func(_ context.Context, id string) {
			if id == agent.ID {
				commitTestWorkspaceMigration(t, rawStore, proj.ID)
			}
		}

		_, err := srv.execDispatchFinalizeEnv(context.Background(), store.BrokerDispatch{
			ID:      tid("disp-fin"),
			AgentID: agent.ID,
			Op:      "finalize_env",
		})
		require.NoError(t, err)
		require.Len(t, capDisp.finalizes, 1)
		assertDispatchedMigratedWorkspace(t, "reconcile-execDispatchFinalizeEnv", capDisp.finalizes[0])
	})

	t.Run("execDispatchRestart_refresh", func(t *testing.T) {
		srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
		agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseRunning, nil)

		wrap.onGetAgent = func(_ context.Context, id string) {
			if id == agent.ID {
				commitTestWorkspaceMigration(t, rawStore, proj.ID)
			}
		}

		_, err := srv.execDispatchRestart(context.Background(), store.BrokerDispatch{
			ID:      tid("disp-restart"),
			AgentID: agent.ID,
			Op:      "restart",
		})
		require.NoError(t, err)
		require.Len(t, capDisp.restarts, 1)
		assertDispatchedMigratedWorkspace(t, "reconcile-execDispatchRestart", capDisp.restarts[0])
	})

	t.Run("execDispatchRestart_activeClaimRejected", func(t *testing.T) {
		srv, _, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
		agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseRunning, nil)

		mig := &store.ProjectWorkspaceMigration{
			ProjectID:     proj.ID,
			FromMode:      string(store.SharingModeSharedPlain),
			ToMode:        string(store.SharingModeClonePerAgent),
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    "orig-workspace",
			State:         store.WorkspaceMigrationStateMoving,
			Step:          store.WorkspaceMigrationStateMoving,
		}
		require.NoError(t, rawStore.CreateProjectWorkspaceMigration(context.Background(), mig))

		_, err := srv.execDispatchRestart(context.Background(), store.BrokerDispatch{
			ID:      tid("disp-restart-claimed"),
			AgentID: agent.ID,
			Op:      "restart",
		})
		require.ErrorIs(t, err, store.ErrWorkspaceMigrationInProgress)
		require.Empty(t, capDisp.restarts)
	})

	t.Run("execDispatchCreate_refresh", func(t *testing.T) {
		srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
		agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseProvisioning, nil)

		wrap.onGetAgent = func(_ context.Context, id string) {
			if id == agent.ID {
				commitTestWorkspaceMigration(t, rawStore, proj.ID)
			}
		}

		_, err := srv.execDispatchCreate(context.Background(), store.BrokerDispatch{
			ID:      tid("disp-create"),
			AgentID: agent.ID,
			Op:      "create",
		})
		require.NoError(t, err)
		require.Len(t, capDisp.creates, 1)
		assertDispatchedMigratedWorkspace(t, "reconcile-execDispatchCreate", capDisp.creates[0])
	})

	t.Run("execDispatchCreate_activeClaimRejected", func(t *testing.T) {
		srv, _, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
		agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseProvisioning, nil)

		mig := &store.ProjectWorkspaceMigration{
			ProjectID:     proj.ID,
			FromMode:      string(store.SharingModeSharedPlain),
			ToMode:        string(store.SharingModeClonePerAgent),
			GitRemote:     "https://github.com/org/repo",
			DefaultBranch: "main",
			PreserveAs:    "orig-workspace",
			State:         store.WorkspaceMigrationStateMoving,
			Step:          store.WorkspaceMigrationStateMoving,
		}
		require.NoError(t, rawStore.CreateProjectWorkspaceMigration(context.Background(), mig))

		_, err := srv.execDispatchCreate(context.Background(), store.BrokerDispatch{
			ID:      tid("disp-create-claimed"),
			AgentID: agent.ID,
			Op:      "create",
		})
		require.ErrorIs(t, err, store.ErrWorkspaceMigrationInProgress)
		require.Empty(t, capDisp.creates)
	})
}

// TestWorkspaceMigration_EntryPoint_ReincarnateWorkerStartLeg verifies that
// runReincarnationWorker refreshes workspace fields before DispatchAgentStart
// when a workspace migration commits after reprovision.
func TestWorkspaceMigration_EntryPoint_ReincarnateWorkerStartLeg(t *testing.T) {
	srv, wrap, rawStore, proj, broker, capDisp := newEntryPointMigrationHarness(t)
	agent := newPreMigrationAgent(t, rawStore, proj, broker, state.PhaseRunning, nil)

	// After DispatchAgentReprovision finishes and updateReincarnationStep
	// writes PhaseStarting (inside a transaction) with the pre-migration
	// AppliedConfig, commit the workspace migration immediately before
	// refreshAgentWorkspaceForDispatch reads the agent ahead of
	// DispatchAgentStart. Re-arm until PhaseStarting is persisted so any
	// intermediate GetAgent (such as delete fencing) does not commit early.
	var committed bool
	var armBeforeGet func()
	armBeforeGet = func() {
		wrap.mu.Lock()
		wrap.onBeforeGetAgent = func(ctx context.Context, id string) {
			if !committed && id == agent.ID {
				if cur, err := rawStore.GetAgent(ctx, id); err == nil && cur.Phase == string(state.PhaseStarting) {
					committed = true
					commitTestWorkspaceMigration(t, rawStore, proj.ID)
					return
				}
			}
			if !committed {
				armBeforeGet()
			}
		}
		wrap.mu.Unlock()
	}
	capDisp.onReprovision = func(_ context.Context, _ *store.Agent) {
		armBeforeGet()
	}

	rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/reincarnate", map[string]any{
		"handoff": "continue after migration",
	})
	require.Equalf(t, http.StatusAccepted, rec.Code, "body=%s", rec.Body.String())

	// Wait for the background reincarnation worker to dispatch the start leg.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		capDisp.capMu.Lock()
		n := len(capDisp.starts)
		capDisp.capMu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	capDisp.capMu.Lock()
	defer capDisp.capMu.Unlock()
	require.Len(t, capDisp.starts, 1, "reincarnation worker must dispatch start")
	assertDispatchedMigratedWorkspace(t, "reincarnate-worker-start", capDisp.starts[0])
}
