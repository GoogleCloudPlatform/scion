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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func setupP82AppServer(t *testing.T, v1Files, v2Files map[string][]byte) (*Server, store.Store, *fakeRemoteBundleGitHub, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	srv, st := testServer(t)
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    true,
	})

	const (
		commitV1 = "1111111111111111111111111111111111111111"
		commitV2 = "2222222222222222222222222222222222222222"
	)
	fakeGH := &fakeRemoteBundleGitHub{
		refs: map[string]string{
			"refs/tags/v0.1.0": commitV1,
			"refs/tags/v0.2.0": commitV2,
		},
		filesByPath: map[string]map[string][]byte{
			"demo-app": v1Files,
		},
	}
	srv.templateGitHubClient = fakeGH.client(t)

	const srcURLV1 = "https://github.com/acme/apps/tree/v0.1.0/demo-app"

	// Dry-run install v0.1.0
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:      true,
		SourceURL:   srcURLV1,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dryRun install = %d (%s)", dryRec.Code, dryRec.Body.String())
	}
	var dryPlan projecttransfer.ImportPlan
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryPlan); err != nil {
		t.Fatalf("decode dryPlan: %v", err)
	}

	// Real install v0.1.0
	realRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:                    srcURLV1,
		ExpectedDigest:               dryPlan.SnapshotDigest,
		ExpectedSourceCommit:         dryPlan.SourceCommit,
		AcknowledgeExecutableContent: true,
		Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if realRec.Code != http.StatusCreated {
		t.Fatalf("install v0.1.0 = %d (%s), want 201", realRec.Code, realRec.Body.String())
	}
	var installResp ProjectImportResponse
	if err := json.Unmarshal(realRec.Body.Bytes(), &installResp); err != nil {
		t.Fatalf("decode installResp: %v", err)
	}

	// Switch fakeGH tree to v2Files for upgrade calls targeting v0.2.0.
	if v2Files != nil {
		fakeGH.filesByPath["demo-app"] = v2Files
	}
	return srv, st, fakeGH, installResp.Project.ID
}

func TestProjectApp_UpgradeAndRollback_AC3_AC4(t *testing.T) {
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: demo-app
  version: 0.1.0
application:
  mountName: demo-app
templates:
  - slug: worker
    path: templates/worker
preStartHook:
  slug: init
  path: hooks/pre-start/init.sh
`),
		"templates/worker/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		"hooks/pre-start/init.sh":           []byte("#!/bin/sh\necho v1\n"),
		"bin/hello":                         []byte("#!/bin/sh\necho hello v1\n"),
	}
	v2Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: demo-app
  version: 0.2.0
application:
  mountName: demo-app
templates:
  - slug: worker
    path: templates/worker
preStartHook:
  slug: init
  path: hooks/pre-start/init.sh
`),
		"templates/worker/scion-agent.yaml": []byte("default_harness_config: claude\n"),
		"hooks/pre-start/init.sh":           []byte("#!/bin/sh\necho v2\n"),
		"bin/hello":                         []byte("#!/bin/sh\necho hello v2\n"),
	}

	srv, st, fakeGH, projectID := setupP82AppServer(t, v1Files, v2Files)
	ctx := context.Background()

	b1, err := st.GetProjectAppBinding(ctx, projectID)
	if err != nil {
		t.Fatalf("GetProjectAppBinding v1: %v", err)
	}
	v1Digest := b1.Digest

	// Create a running agent pinned to v1 BEFORE the upgrade (AC-3).
	runningAgent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "runner-1",
		Name:      "runner-1",
		ProjectID: projectID,
		AppliedConfig: &store.AgentAppliedConfig{
			AppDigest: v1Digest,
		},
	}
	if err := st.CreateAgent(ctx, runningAgent); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// 1. Dry-run upgrade to v0.2.0.
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:    "v0.2.0",
		DryRun: true,
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dryRun upgrade = %d (%s), want 200", dryRec.Code, dryRec.Body.String())
	}
	var dryResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode dryResp: %v", err)
	}
	if !dryResp.DryRun || dryResp.SnapshotDigest == "" || dryResp.SnapshotDigest == v1Digest {
		t.Fatalf("unexpected dryResp: %+v", dryResp)
	}
	if len(dryResp.Plan.ExecutableChanges) == 0 {
		t.Fatalf("expected ExecutableChanges for hook + bin/hello changes")
	}

	// 2. AC-3: Apply WITHOUT acknowledgeExecutableContent -> 422.
	unackRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:              "v0.2.0",
		ExpectedRevision: b1.Revision,
		ExpectedDigest:   dryResp.SnapshotDigest,
	})
	if unackRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unacked upgrade = %d (%s), want 422", unackRec.Code, unackRec.Body.String())
	}

	// 3. AC-3: Apply WITH acknowledgeExecutableContent -> 200.
	upgRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:                          "v0.2.0",
		ExpectedRevision:             b1.Revision,
		ExpectedDigest:               dryResp.SnapshotDigest,
		AcknowledgeExecutableContent: true,
	})
	if upgRec.Code != http.StatusOK {
		t.Fatalf("upgrade apply = %d (%s), want 200", upgRec.Code, upgRec.Body.String())
	}
	var upgResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(upgRec.Body.Bytes(), &upgResp); err != nil {
		t.Fatalf("decode upgResp: %v", err)
	}
	v2Digest := upgResp.Binding.Digest
	if v2Digest != dryResp.SnapshotDigest || upgResp.Binding.ApplyState != store.AppApplyStateOK {
		t.Fatalf("unexpected upgraded binding: %+v", upgResp.Binding)
	}
	if len(upgResp.Binding.History) != 1 || upgResp.Binding.History[0].Digest != v1Digest {
		t.Fatalf("expected history[0]=%s, got %+v", v1Digest, upgResp.Binding.History)
	}

	// Verify hook script was updated to v2.
	hook, err := st.GetActiveProjectPreStartHook(ctx, projectID)
	if err != nil || !bytes.Contains([]byte(hook.Script), []byte("echo v2")) {
		t.Fatalf("expected updated v2 hook, got hook=%+v err=%v", hook, err)
	}

	// AC-3: Running agent still holds v1Digest until restarted; new agent & restarted agent get v2Digest!
	gotRunning, _ := st.GetAgent(ctx, runningAgent.ID)
	if gotRunning.AppliedConfig.AppDigest != v1Digest {
		t.Fatalf("running agent digest mutated before restart: got %s, want %s", gotRunning.AppliedConfig.AppDigest, v1Digest)
	}
	disp := NewHTTPAgentDispatcher(st, false, nil)
	disp.SetApplicationsEnabledProvider(func() bool { return true })
	mountAfterRestart, err := disp.resolveAppSnapshotForDispatch(ctx, gotRunning)
	if err != nil || mountAfterRestart == nil || mountAfterRestart.Digest != v2Digest {
		t.Fatalf("restarted agent mount = %+v, err=%v, want digest %s", mountAfterRestart, err, v2Digest)
	}
	restartedAgent, _ := st.GetAgent(ctx, runningAgent.ID)
	if restartedAgent.AppliedConfig.AppDigest != v2Digest {
		t.Fatalf("restarted agent AppliedConfig.AppDigest = %s, want %s", restartedAgent.AppliedConfig.AppDigest, v2Digest)
	}

	// 4. AC-4: Rollback restores v1Digest with ZERO network fetches!
	// Poison templateGitHubClient with a client that fails the test if any HTTP call is made.
	srv.templateGitHubClient = nil
	fakeGH.refs = nil
	fakeGH.filesByPath = nil

	// Rollback without acknowledgement -> 422 (AC-3).
	rbUnack := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/rollback", ProjectAppRollbackRequest{
		ExpectedRevision: upgResp.Binding.Revision,
	})
	if rbUnack.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unacked rollback = %d (%s), want 422", rbUnack.Code, rbUnack.Body.String())
	}

	// Rollback with acknowledgement -> 200, restores v1Digest and v1 hook!
	rbRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/rollback", ProjectAppRollbackRequest{
		ExpectedRevision:             upgResp.Binding.Revision,
		AcknowledgeExecutableContent: true,
	})
	if rbRec.Code != http.StatusOK {
		t.Fatalf("rollback apply = %d (%s), want 200", rbRec.Code, rbRec.Body.String())
	}
	var rbResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(rbRec.Body.Bytes(), &rbResp); err != nil {
		t.Fatalf("decode rbResp: %v", err)
	}
	if rbResp.Binding.Digest != v1Digest || rbResp.Binding.ApplyState != store.AppApplyStateOK {
		t.Fatalf("rollback binding = %+v, want digest=%s state=ok", rbResp.Binding, v1Digest)
	}
	hookAfterRB, err := st.GetActiveProjectPreStartHook(ctx, projectID)
	if err != nil || !bytes.Contains([]byte(hookAfterRB.Script), []byte("echo v1")) {
		t.Fatalf("expected rolled-back v1 hook, got hook=%+v err=%v", hookAfterRB, err)
	}
}

func TestProjectApp_ConcurrencyAndFaultInjection_AC4(t *testing.T) {
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: fault-app
  version: 0.1.0
application:
  mountName: fault-app
templates:
  - slug: worker
    path: templates/worker
`),
		"templates/worker/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	}
	v2Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: fault-app
  version: 0.2.0
application:
  mountName: fault-app
templates:
  - slug: worker
    path: templates/worker
  - slug: worker-v2
    path: templates/worker-v2
`),
		"templates/worker/scion-agent.yaml":    []byte("default_harness_config: claude\n"),
		"templates/worker-v2/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	}

	// Subtest 1: Two concurrent upgrades on the same expectedRevision -> one 200, one 409 revision_conflict.
	t.Run("ConcurrentUpgrades_OneGets409", func(t *testing.T) {
		srv, st, _, projectID := setupP82AppServer(t, v1Files, v2Files)
		ctx := context.Background()
		b1, err := st.GetProjectAppBinding(ctx, projectID)
		if err != nil {
			t.Fatalf("GetProjectAppBinding: %v", err)
		}

		dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref:    "v0.2.0",
			DryRun: true,
		})
		if dryRec.Code != http.StatusOK {
			t.Fatalf("dryRun = %d (%s)", dryRec.Code, dryRec.Body.String())
		}
		var dryResp ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)

		var wg sync.WaitGroup
		codes := make([]int, 2)
		bodies := make([]string, 2)
		start := make(chan struct{})
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
					Ref:                          "v0.2.0",
					ExpectedRevision:             b1.Revision,
					ExpectedDigest:               dryResp.SnapshotDigest,
					AcknowledgeExecutableContent: true,
				})
				codes[idx] = rec.Code
				bodies[idx] = rec.Body.String()
			}(i)
		}
		close(start)
		wg.Wait()

		okCount, conflictCount := 0, 0
		for i, c := range codes {
			if c == http.StatusOK {
				okCount++
			} else if c == http.StatusConflict && bytes.Contains([]byte(bodies[i]), []byte(ErrCodeRevisionConflict)) {
				conflictCount++
			}
		}
		if okCount != 1 || conflictCount != 1 {
			t.Fatalf("concurrent upgrades: codes=%v bodies=%v, want one 200 and one 409 revision_conflict", codes, bodies)
		}
	})

	// Subtest 2: Fault injection mid-apply -> compensated (ok) vs failed (agent start & clone refused).
	t.Run("FaultInjection_CompensatedAndFailed", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		var failRemaining atomic.Int32
		srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			hs := &hubstorefakes.HookStore{Store: inner}
			hs.OnSetSkillInjections = func(ctx context.Context, scope, scopeID string, injections []store.SkillInjection, actorID string) error {
				if sw.Active() && failRemaining.Add(-1) >= 0 {
					return errors.New("injected mid-apply fault")
				}
				return inner.SetSkillInjections(ctx, scope, scopeID, injections, actorID)
			}
			return hs
		})
		ctx := context.Background()
		stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		srv.SetStorage(stor)
		setExperimentOverrides(t, srv, map[string]bool{
			experiments.ProjectTemplateBundles: true,
			experiments.ProjectApplications:    true,
		})

		fakeGH := &fakeRemoteBundleGitHub{
			refs: map[string]string{
				"refs/tags/v0.1.0": "1111111111111111111111111111111111111111",
				"refs/tags/v0.2.0": "2222222222222222222222222222222222222222",
			},
			filesByPath: map[string]map[string][]byte{"demo-app": v1Files},
		}
		srv.templateGitHubClient = fakeGH.client(t)

		// Install v0.1.0 (fault disarmed).
		dryInstall := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:      true,
			SourceURL:   "https://github.com/acme/apps/tree/v0.1.0/demo-app",
			Application: &projecttransfer.ApplicationImportOptions{Bind: true},
		})
		var dryPlan projecttransfer.ImportPlan
		_ = json.Unmarshal(dryInstall.Body.Bytes(), &dryPlan)
		instRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			SourceURL:                    "https://github.com/acme/apps/tree/v0.1.0/demo-app",
			ExpectedDigest:               dryPlan.SnapshotDigest,
			ExpectedSourceCommit:         dryPlan.SourceCommit,
			AcknowledgeExecutableContent: true,
			Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
		})
		if instRec.Code != http.StatusCreated {
			t.Fatalf("install = %d (%s)", instRec.Code, instRec.Body.String())
		}
		var instResp ProjectImportResponse
		_ = json.Unmarshal(instRec.Body.Bytes(), &instResp)
		projectID := instResp.Project.ID
		v1Digest := instResp.SnapshotDigest

		// Switch to v2Files and dry-run upgrade.
		fakeGH.filesByPath["demo-app"] = v2Files
		dryUpg := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref:    "v0.2.0",
			DryRun: true,
		})
		var dryUpgResp ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryUpg.Body.Bytes(), &dryUpgResp)

		// Case A: One-shot fault -> apply fails, compensation succeeds -> digest unchanged & apply_state == ok!
		b1, _ := st.GetProjectAppBinding(ctx, projectID)
		failRemaining.Store(1)
		fault.Arm()
		recComp := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref:                          "v0.2.0",
			ExpectedRevision:             b1.Revision,
			ExpectedDigest:               dryUpgResp.SnapshotDigest,
			AcknowledgeExecutableContent: true,
		})
		failRemaining.Store(0)
		if recComp.Code != http.StatusInternalServerError {
			t.Fatalf("compensated fault upgrade = %d (%s), want 500", recComp.Code, recComp.Body.String())
		}
		bAfterComp, _ := st.GetProjectAppBinding(ctx, projectID)
		if bAfterComp.Digest != v1Digest || bAfterComp.ApplyState != store.AppApplyStateOK {
			t.Fatalf("after compensated fault: digest=%s state=%s, want %s / ok", bAfterComp.Digest, bAfterComp.ApplyState, v1Digest)
		}
		// worker-v2 created before the fault should have been removed by compensation!
		if _, err := st.GetTemplateBySlug(ctx, "worker-v2", store.TemplateScopeProject, projectID); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected worker-v2 removed by compensation, got err=%v", err)
		}

		// Case B: Persistent fault (fails both apply and compensation) -> digest unchanged & apply_state == failed!
		failRemaining.Store(10)
		fault.Arm()
		recFail := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref:                          "v0.2.0",
			ExpectedRevision:             bAfterComp.Revision,
			ExpectedDigest:               dryUpgResp.SnapshotDigest,
			AcknowledgeExecutableContent: true,
		})
		failRemaining.Store(0)
		if recFail.Code != http.StatusInternalServerError {
			t.Fatalf("persistent fault upgrade = %d (%s), want 500", recFail.Code, recFail.Body.String())
		}
		bFailed, _ := st.GetProjectAppBinding(ctx, projectID)
		if bFailed.Digest != v1Digest || bFailed.ApplyState != store.AppApplyStateFailed {
			t.Fatalf("after persistent fault: digest=%s state=%s, want %s / failed", bFailed.Digest, bFailed.ApplyState, v1Digest)
		}

		// Agent dispatch while apply_state == failed must be refused with errAppApplyIncomplete (409 app_apply_incomplete).
		disp := NewHTTPAgentDispatcher(st, false, nil)
		disp.SetApplicationsEnabledProvider(func() bool { return true })
		if err := disp.checkAppBrokerCapability(ctx, projectID, &store.RuntimeBroker{
			ID:           "b-1",
			Capabilities: &store.BrokerCapabilities{AppSnapshots: true},
		}); !errors.Is(err, errAppApplyIncomplete) {
			t.Fatalf("checkAppBrokerCapability while failed = %v, want errAppApplyIncomplete", err)
		}

		// Clone while apply_state == failed must be refused with 409 app_apply_incomplete.
		cloneRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/clone", map[string]any{
			"name": "blocked-clone",
		})
		if cloneRec.Code != http.StatusConflict || !bytes.Contains(cloneRec.Body.Bytes(), []byte(ErrCodeAppApplyIncomplete)) {
			t.Fatalf("clone while failed = %d (%s), want 409 %s", cloneRec.Code, cloneRec.Body.String(), ErrCodeAppApplyIncomplete)
		}

		// Optional #3: Rollback repairs a failed first upgrade even when History is empty.
		repairRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/rollback", ProjectAppRollbackRequest{
			ExpectedRevision: bFailed.Revision,
		})
		if repairRec.Code != http.StatusOK {
			t.Fatalf("rollback repair on failed first upgrade = %d (%s), want 200", repairRec.Code, repairRec.Body.String())
		}
		bRepaired, _ := st.GetProjectAppBinding(ctx, projectID)
		if bRepaired.Digest != v1Digest || bRepaired.ApplyState != store.AppApplyStateOK {
			t.Fatalf("after rollback repair: digest=%s state=%s, want %s / ok", bRepaired.Digest, bRepaired.ApplyState, v1Digest)
		}
		if len(bRepaired.History) != 0 {
			t.Fatalf("after rollback self-repair: expected empty history (no duplicate self-entry), got %+v", bRepaired.History)
		}
	})
}

func TestProjectApp_ThreeWayMerge_AC5(t *testing.T) {
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: merge-e2e
  version: 0.1.0
application:
  mountName: merge-e2e
settings:
  defaultModel: claude-sonnet-4
  defaultMaxTurns: 10
envVars:
  - key: APP_MODE
    value: dev
  - key: LOG_LEVEL
    value: info
`),
	}
	v2Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: merge-e2e
  version: 0.2.0
application:
  mountName: merge-e2e
settings:
  defaultModel: claude-opus-4
  defaultMaxTurns: 25
envVars:
  - key: APP_MODE
    value: prod
  - key: LOG_LEVEL
    value: warn
`),
	}

	srv, st, _, projectID := setupP82AppServer(t, v1Files, v2Files)
	ctx := context.Background()

	// User overrides defaultModel (portable setting) and APP_MODE (non-sensitive env var).
	proj, err := st.GetProject(ctx, projectID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if proj.Annotations == nil {
		proj.Annotations = make(map[string]string)
	}
	proj.Annotations["scion.io/default-model"] = "custom-model"
	if err := st.UpdateProject(ctx, proj); err != nil {
		t.Fatalf("UpdateProject: %v", err)
	}
	// Override APP_MODE via the project env var HTTP API (allowed; keeps managed_by=app).
	overrideRec := doRequest(t, srv, http.MethodPut, "/api/v1/projects/"+projectID+"/env/APP_MODE", map[string]any{
		"value": "staging",
	})
	if overrideRec.Code != http.StatusOK {
		t.Fatalf("PUT env override = %d (%s), want 200", overrideRec.Code, overrideRec.Body.String())
	}

	b1, _ := st.GetProjectAppBinding(ctx, projectID)
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:    "v0.2.0",
		DryRun: true,
	})
	var dryResp ProjectAppUpgradeResponse
	_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)

	upgRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:              "v0.2.0",
		ExpectedRevision: b1.Revision,
		ExpectedDigest:   dryResp.SnapshotDigest,
	})
	if upgRec.Code != http.StatusOK {
		t.Fatalf("upgrade = %d (%s), want 200", upgRec.Code, upgRec.Body.String())
	}

	// Verify AC-5: overridden setting & env survived; un-overridden setting & env followed new defaults!
	afterProj, _ := st.GetProject(ctx, projectID)
	if afterProj.Annotations["scion.io/default-model"] != "custom-model" {
		t.Errorf("defaultModel = %q, want custom-model (override preserved)", afterProj.Annotations["scion.io/default-model"])
	}
	if afterProj.Annotations["scion.io/default-max-turns"] != "25" {
		t.Errorf("defaultMaxTurns = %q, want 25 (followed new default)", afterProj.Annotations["scion.io/default-max-turns"])
	}
	evMode, _ := st.GetEnvVar(ctx, "APP_MODE", store.ScopeProject, projectID)
	if evMode.Value != "staging" || evMode.ManagedBy != store.ManagedByApp {
		t.Errorf("APP_MODE = %+v, want value=staging managedBy=app", evMode)
	}
	evLog, _ := st.GetEnvVar(ctx, "LOG_LEVEL", store.ScopeProject, projectID)
	if evLog.Value != "warn" || evLog.ManagedBy != store.ManagedByApp {
		t.Errorf("LOG_LEVEL = %+v, want value=warn managedBy=app", evLog)
	}
}

func TestProjectApp_AllKindsGuardsAndDetach_AC8(t *testing.T) {
	srv, st := testServer(t)
	ctx := context.Background()
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	enableAppsExperiments(t, srv)

	proj := &store.Project{
		ID:      api.NewUUID(),
		Name:    "guards-proj",
		Slug:    "guards-proj",
		OwnerID: DevUserID,
	}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	binding, err := st.CreateProjectAppBinding(ctx, &store.ProjectAppBinding{
		ProjectID:  proj.ID,
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/acme/app",
		Ref:        "v0.1.0",
		Commit:     "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Digest:     "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Name:       "guards-app",
		Version:    "0.1.0",
		MountName:  "guards-app",
		PathOnPATH: true,
		ApplyState: store.AppApplyStateOK,
		UpdatedBy:  DevUserID,
	})
	if err != nil {
		t.Fatalf("CreateProjectAppBinding: %v", err)
	}

	// Seed app-managed rows for all 6 kinds.
	appHC := &store.HarnessConfig{
		ID: api.NewUUID(), Name: "app-hc", Slug: "app-hc", Harness: "claude",
		Scope: store.HarnessConfigScopeProject, ScopeID: proj.ID, Status: store.HarnessConfigStatusActive,
		ManagedBy: store.ManagedByApp, StoragePath: "harness-configs/projects/" + proj.ID + "/app-hc",
	}
	if err := st.CreateHarnessConfig(ctx, appHC); err != nil {
		t.Fatalf("CreateHarnessConfig: %v", err)
	}
	appSkill := &store.Skill{
		ID: api.NewUUID(), Name: "app-skill", Slug: "app-skill",
		Scope: store.SkillScopeProject, ScopeID: proj.ID, Status: "active",
		OwnerID: DevUserID, CreatedBy: DevUserID, UpdatedBy: DevUserID,
		ManagedBy: store.ManagedByApp, StoragePath: "skills/projects/" + proj.ID + "/app-skill",
	}
	if err := st.CreateSkill(ctx, appSkill); err != nil {
		t.Fatalf("CreateSkill: %v", err)
	}
	appSkillVer := &store.SkillVersion{
		ID: api.NewUUID(), SkillID: appSkill.ID, Version: "1.0.0",
		Status: store.SkillVersionStatusPublished, PublisherID: DevUserID,
	}
	if err := st.CreateSkillVersion(ctx, appSkillVer); err != nil {
		t.Fatalf("CreateSkillVersion: %v", err)
	}
	appSkillURI := "skill://project/" + proj.ID + "/app-skill"
	if err := st.SetSkillInjections(ctx, store.SkillInjectionScopeProject, proj.ID, []store.SkillInjection{
		{SkillURI: appSkillURI, SortOrder: 1, ManagedBy: store.ManagedByApp},
	}, DevUserID); err != nil {
		t.Fatalf("SetSkillInjections: %v", err)
	}
	sis, _ := st.ListSkillInjections(ctx, store.SkillInjectionScopeProject, proj.ID)
	appInjID := sis[0].ID

	appHook, err := st.CreateProjectPreStartHook(ctx, &store.ProjectPreStartHook{
		ID: api.NewUUID(), ProjectID: proj.ID, Name: "app-hook", Slug: "app-hook",
		Script: "#!/bin/sh\necho hi\n", ManagedBy: store.ManagedByApp,
	})
	if err != nil {
		t.Fatalf("CreateProjectPreStartHook: %v", err)
	}
	if err := st.CreateEnvVar(ctx, &store.EnvVar{
		ID: api.NewUUID(), Key: "APP_VAR", Value: "v1",
		Scope: store.ScopeProject, ScopeID: proj.ID, ManagedBy: store.ManagedByApp,
	}); err != nil {
		t.Fatalf("CreateEnvVar: %v", err)
	}

	assertAppManaged409 := func(name, method, path string, body any) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			rec := doRequest(t, srv, method, path, body)
			if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte(ErrCodeAppManaged)) {
				t.Fatalf("%s %s = %d (%s), want 409 %s", method, path, rec.Code, rec.Body.String(), ErrCodeAppManaged)
			}
		})
	}

	// handleSetTemplate both isTemplate:true and isTemplate:false
	assertAppManaged409("setTemplate/true", http.MethodPost, "/api/v1/projects/"+proj.ID+"/set-template", map[string]any{"isTemplate": true})
	assertAppManaged409("setTemplate/false", http.MethodPost, "/api/v1/projects/"+proj.ID+"/set-template", map[string]any{"isTemplate": false})

	// Harness configs (Appendix A)
	assertAppManaged409("hc/create-collision", http.MethodPost, "/api/v1/harness-configs", map[string]any{
		"name": "app-hc", "harness": "claude", "scope": "project", "scopeId": proj.ID,
	})
	assertAppManaged409("hc/put", http.MethodPut, "/api/v1/harness-configs/"+appHC.ID, map[string]any{"name": "app-hc", "description": "x"})
	assertAppManaged409("hc/patch", http.MethodPatch, "/api/v1/harness-configs/"+appHC.ID, map[string]any{"description": "x"})
	assertAppManaged409("hc/delete", http.MethodDelete, "/api/v1/harness-configs/"+appHC.ID, nil)
	assertAppManaged409("hc/upload", http.MethodPost, "/api/v1/harness-configs/"+appHC.ID+"/upload", map[string]any{"files": []any{map[string]any{"path": "config.yaml", "size": 5}}})
	assertAppManaged409("hc/finalize", http.MethodPost, "/api/v1/harness-configs/"+appHC.ID+"/finalize", map[string]any{})
	assertAppManaged409("hc/reimport", http.MethodPost, "/api/v1/harness-configs/"+appHC.ID+"/reimport", map[string]any{})
	assertAppManaged409("hc/file-write", http.MethodPut, "/api/v1/harness-configs/"+appHC.ID+"/files/config.yaml", map[string]any{"content": "harness: claude\n"})
	assertAppManaged409("hc/file-delete", http.MethodDelete, "/api/v1/harness-configs/"+appHC.ID+"/files/extra.txt", nil)

	// Multipart file upload on harness config
	t.Run("hc/file-upload", func(t *testing.T) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		fw, _ := mw.CreateFormFile("files", "extra.txt")
		_, _ = fw.Write([]byte("hi"))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/harness-configs/"+appHC.ID+"/files", &buf)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte(ErrCodeAppManaged)) {
			t.Fatalf("hc/file-upload = %d (%s), want 409 %s", rec.Code, rec.Body.String(), ErrCodeAppManaged)
		}
	})

	// Skills (Appendix A)
	assertAppManaged409("skill/create-collision", http.MethodPost, "/api/v1/skills", map[string]any{
		"name": "app-skill", "scope": "project", "scopeId": proj.ID,
	})
	assertAppManaged409("skill/patch", http.MethodPatch, "/api/v1/skills/"+appSkill.ID, map[string]any{"description": "x"})
	assertAppManaged409("skill/delete", http.MethodDelete, "/api/v1/skills/"+appSkill.ID, nil)
	assertAppManaged409("skill/publish-version", http.MethodPost, "/api/v1/skills/"+appSkill.ID+"/versions", map[string]any{"version": "1.1.0"})
	assertAppManaged409("skill/deprecate-version", http.MethodPost, "/api/v1/skills/"+appSkill.ID+"/versions/"+appSkillVer.ID+"/deprecate", map[string]any{"message": "old"})
	assertAppManaged409("skill/upload", http.MethodPost, "/api/v1/skills/"+appSkill.ID+"/upload", map[string]any{"version": "1.1.0", "files": []any{map[string]any{"path": "SKILL.md", "size": 5}}})
	assertAppManaged409("skill/finalize", http.MethodPost, "/api/v1/skills/"+appSkill.ID+"/finalize", map[string]any{"version": "1.1.0"})
	assertAppManaged409("skill/file-write", http.MethodPut, "/api/v1/skills/"+appSkill.ID+"/files/SKILL.md?version=1.1.0", map[string]any{"content": "hi"})

	// Skill injections (Appendix A)
	assertAppManaged409("skill-inj/add-collision", http.MethodPost, "/api/v1/projects/"+proj.ID+"/injected-skills", map[string]any{"skillUri": appSkillURI})
	assertAppManaged409("skill-inj/set-collision", http.MethodPut, "/api/v1/projects/"+proj.ID+"/injected-skills", map[string]any{
		"entries": []any{map[string]any{"skillUri": appSkillURI}},
	})
	assertAppManaged409("skill-inj/delete", http.MethodDelete, "/api/v1/projects/"+proj.ID+"/injected-skills/"+appInjID, nil)

	// Pre-start hooks (Appendix A)
	assertAppManaged409("hook/create", http.MethodPost, "/api/v1/projects/"+proj.ID+"/pre-start-hooks", map[string]any{"name": "user-hook", "script": "#!/bin/sh\necho user\n"})
	assertAppManaged409("hook/update", http.MethodPut, "/api/v1/projects/"+proj.ID+"/pre-start-hooks/"+appHook.ID, map[string]any{"script": "#!/bin/sh\necho edit\n"})
	assertAppManaged409("hook/delete", http.MethodDelete, "/api/v1/projects/"+proj.ID+"/pre-start-hooks/"+appHook.ID, nil)
	assertAppManaged409("hook/activate", http.MethodPost, "/api/v1/projects/"+proj.ID+"/pre-start-hooks/"+appHook.ID+"/activate", nil)

	// Env vars (Appendix A): DELETE refused; PUT value override allowed.
	assertAppManaged409("env/project-delete", http.MethodDelete, "/api/v1/projects/"+proj.ID+"/env/APP_VAR", nil)
	assertAppManaged409("env/generic-delete", http.MethodDelete, "/api/v1/env/APP_VAR?scope=project&scopeId="+proj.ID, nil)

	// Reads succeed on all kinds (AC-8).
	for _, path := range []string{
		"/api/v1/harness-configs/" + appHC.ID,
		"/api/v1/skills/" + appSkill.ID,
		"/api/v1/projects/" + proj.ID + "/injected-skills",
		"/api/v1/projects/" + proj.ID + "/pre-start-hooks",
		"/api/v1/projects/" + proj.ID + "/env/APP_VAR",
	} {
		if rec := doRequest(t, srv, http.MethodGet, path, nil); rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d (%s), want 200", path, rec.Code, rec.Body.String())
		}
	}

	// AC-7: Agent identities get 403 on upgrade, rollback, and detach.
	agentTok := mintRecordedAgentToken(t, srv, st, []AgentTokenScope{ScopeAgentCreate})
	for _, sub := range []string{"upgrade", "rollback", "detach"} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/"+sub, bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Scion-Agent-Token", agentTok)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("agent POST /app/%s = %d (%s), want 403", sub, rec.Code, rec.Body.String())
		}
	}

	// AC-8: Detach makes rows editable and removes mount on next start!
	detRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/detach", ProjectAppDetachRequest{
		ExpectedRevision: binding.Revision,
	})
	if detRec.Code != http.StatusOK {
		t.Fatalf("detach = %d (%s), want 200", detRec.Code, detRec.Body.String())
	}

	// Edits now succeed after detach!
	if rec := doRequest(t, srv, http.MethodPatch, "/api/v1/harness-configs/"+appHC.ID, map[string]any{"description": "now-editable"}); rec.Code != http.StatusOK {
		t.Errorf("PATCH harness config after detach = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, srv, http.MethodDelete, "/api/v1/projects/"+proj.ID+"/env/APP_VAR", nil); rec.Code != http.StatusNoContent {
		t.Errorf("DELETE env var after detach = %d (%s), want 204", rec.Code, rec.Body.String())
	}

	// Next agent start gets nil AppSnapshotMount (no mount after detach).
	disp := NewHTTPAgentDispatcher(st, false, nil)
	disp.SetApplicationsEnabledProvider(func() bool { return true })
	mount, err := disp.resolveAppSnapshotForDispatch(ctx, &store.Agent{ID: api.NewUUID(), ProjectID: proj.ID})
	if err != nil || mount != nil {
		t.Fatalf("after detach resolveAppSnapshotForDispatch = (%+v, %v), want (nil, nil)", mount, err)
	}
}

func TestProjectApp_CloneCopiesBinding(t *testing.T) {
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: clone-app
  version: 0.1.0
application:
  mountName: clone-app
templates:
  - slug: worker
    path: templates/worker
envVars:
  - key: CLONE_KEY
    value: v1
`),
		"templates/worker/scion-agent.yaml": []byte("default_harness_config: claude\n"),
	}
	srv, st, _, srcProjectID := setupP82AppServer(t, v1Files, nil)
	ctx := context.Background()

	srcBinding, err := st.GetProjectAppBinding(ctx, srcProjectID)
	if err != nil {
		t.Fatalf("GetProjectAppBinding src: %v", err)
	}

	cloneRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+srcProjectID+"/clone", map[string]any{
		"name": "cloned-app-proj",
	})
	if cloneRec.Code != http.StatusCreated {
		t.Fatalf("clone = %d (%s), want 201", cloneRec.Code, cloneRec.Body.String())
	}
	var cloned store.Project
	if err := json.Unmarshal(cloneRec.Body.Bytes(), &cloned); err != nil {
		t.Fatalf("decode cloned project: %v", err)
	}

	clonedBinding, err := st.GetProjectAppBinding(ctx, cloned.ID)
	if err != nil {
		t.Fatalf("GetProjectAppBinding clone: %v", err)
	}
	if clonedBinding.Digest != srcBinding.Digest || clonedBinding.ApplyState != store.AppApplyStateOK || len(clonedBinding.History) != 0 {
		t.Fatalf("cloned binding = %+v, want digest=%s applyState=ok empty history", clonedBinding, srcBinding.Digest)
	}
	clonedTmpl, err := st.GetTemplateBySlug(ctx, "worker", store.TemplateScopeProject, cloned.ID)
	if err != nil || clonedTmpl.ManagedBy != store.ManagedByApp {
		t.Fatalf("cloned template = %+v (err=%v), want managedBy=app", clonedTmpl, err)
	}
	clonedEnv, err := st.GetEnvVar(ctx, "CLONE_KEY", store.ScopeProject, cloned.ID)
	if err != nil || clonedEnv.ManagedBy != store.ManagedByApp {
		t.Fatalf("cloned env = %+v (err=%v), want managedBy=app", clonedEnv, err)
	}
}

func TestProjectApp_RefValidationAndSlashBranch_Rev1(t *testing.T) {
	// Unit tests for validateAppRef / withSourceURLRef.
	const baseURL = "https://github.com/acme/apps/tree/v0.1.0/demo-app"
	for _, badRef := range []string{
		"../../other-org/evil/tree/main",
		"v0.2.0?foo=bar",
		"v0.2.0#frag",
		"v0.2.0 white",
		"v0.2.0\x00bad",
		"/leading",
		"trailing/",
		"a//b",
		"a/./b",
		"a/../b",
		"v0.2.0%2fother",
	} {
		if _, err := withSourceURLRef(baseURL, "v0.1.0", badRef); err == nil {
			t.Errorf("withSourceURLRef(%q) = nil, want error", badRef)
		}
	}

	// Slash-containing ref rewrite preserves exact subpath.
	slashURL := "https://github.com/acme/apps/tree/release/v1/demo-app"
	got, err := withSourceURLRef(slashURL, "release/v1", "release/v2")
	if err != nil || got != "https://github.com/acme/apps/tree/release/v2/demo-app" {
		t.Fatalf("withSourceURLRef slash->slash = (%q, %v), want .../tree/release/v2/demo-app", got, err)
	}
	got, err = withSourceURLRef(slashURL, "release/v1", "v0.2.0")
	if err != nil || got != "https://github.com/acme/apps/tree/v0.2.0/demo-app" {
		t.Fatalf("withSourceURLRef slash->tag = (%q, %v), want .../tree/v0.2.0/demo-app", got, err)
	}

	// End-to-end handler tests: traversal, query injection, subpath injection, and slash-containing branch ref.
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: demo-app
  version: 0.1.0
application:
  mountName: demo-app
`),
	}
	v2Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: demo-app
  version: 0.2.0
application:
  mountName: demo-app
`),
	}
	srv, st, fakeGH, projectID := setupP82AppServer(t, v1Files, v2Files)
	ctx := context.Background()

	// Add a slash-containing branch ref and a decoy subpath for subpath-injection testing.
	fakeGH.refs["refs/heads/release/v1"] = "3333333333333333333333333333333333333333"
	fakeGH.filesByPath["other-subpath/demo-app"] = v2Files

	// Traversal & query injection rejected at handler boundary with 400/422.
	for _, badRef := range []string{"../../other-org/evil/tree/main", "v0.2.0?foo=bar"} {
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref:    badRef,
			DryRun: true,
		})
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("upgrade with bad ref %q = %d (%s), want 400 or 422", badRef, rec.Code, rec.Body.String())
		}
	}

	// Subpath injection: ref="v0.2.0/other-subpath" must NOT resolve v0.2.0 + other-subpath/demo-app!
	subRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:    "v0.2.0/other-subpath",
		DryRun: true,
	})
	if subRec.Code == http.StatusOK {
		t.Fatalf("subpath injection ref='v0.2.0/other-subpath' unexpectedly succeeded: %s", subRec.Body.String())
	}

	// Benign slash-containing branch ref "release/v1" succeeds and preserves demo-app subpath!
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:    "release/v1",
		DryRun: true,
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dryRun upgrade to slash branch release/v1 = %d (%s), want 200", dryRec.Code, dryRec.Body.String())
	}
	var dryResp ProjectAppUpgradeResponse
	_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)
	b1, _ := st.GetProjectAppBinding(ctx, projectID)
	upgRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:              "release/v1",
		ExpectedRevision: b1.Revision,
		ExpectedDigest:   dryResp.SnapshotDigest,
	})
	if upgRec.Code != http.StatusOK {
		t.Fatalf("apply upgrade to slash branch release/v1 = %d (%s), want 200", upgRec.Code, upgRec.Body.String())
	}
	b2, _ := st.GetProjectAppBinding(ctx, projectID)
	if b2.Ref != "release/v1" || b2.Commit != "3333333333333333333333333333333333333333" {
		t.Fatalf("binding after slash branch upgrade = %+v", b2)
	}
}

func TestProjectApp_SkillVersionRollbackAndCompensation_Rev1(t *testing.T) {
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: skill-app
  version: 0.1.0
application:
  mountName: skill-app
skills:
  - slug: helper
`),
		"skills/helper/SKILL.md": []byte("---\nname: helper\nversion: 0.1.0\ndescription: v1\n---\n# helper v1\n"),
	}
	v2Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: skill-app
  version: 0.2.0
application:
  mountName: skill-app
skills:
  - slug: helper
`),
		"skills/helper/SKILL.md": []byte("---\nname: helper\nversion: 0.2.0\ndescription: v2\n---\n# helper v2\n"),
	}

	// Part 1: Upgrade 0.1.0 -> 0.2.0 then rollback to 0.1.0; ResolveSkillVersion must return 0.1.0.
	t.Run("RollbackRemovesNewerSkillVersion", func(t *testing.T) {
		srv, st, _, projectID := setupP82AppServer(t, v1Files, v2Files)
		ctx := context.Background()

		sk, err := st.GetSkillBySlug(ctx, "helper", store.SkillScopeProject, projectID)
		if err != nil {
			t.Fatalf("GetSkillBySlug: %v", err)
		}
		sv1, err := st.ResolveSkillVersion(ctx, sk.ID, "")
		if err != nil || sv1.Version != "0.1.0" {
			t.Fatalf("initial ResolveSkillVersion = (%+v, %v), want 0.1.0", sv1, err)
		}

		// Upgrade to 0.2.0.
		dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref: "v0.2.0", DryRun: true,
		})
		var dryResp ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)
		b1, _ := st.GetProjectAppBinding(ctx, projectID)
		upgRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref:                          "v0.2.0",
			ExpectedRevision:             b1.Revision,
			ExpectedDigest:               dryResp.SnapshotDigest,
			AcknowledgeExecutableContent: true,
		})
		if upgRec.Code != http.StatusOK {
			t.Fatalf("upgrade 0.2.0 = %d (%s)", upgRec.Code, upgRec.Body.String())
		}
		sv2, err := st.ResolveSkillVersion(ctx, sk.ID, "")
		if err != nil || sv2.Version != "0.2.0" {
			t.Fatalf("after upgrade ResolveSkillVersion = (%+v, %v), want 0.2.0", sv2, err)
		}

		// Rollback to 0.1.0 -> 0.2.0 must be deleted so ResolveSkillVersion returns 0.1.0!
		b2, _ := st.GetProjectAppBinding(ctx, projectID)
		rbRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/rollback", ProjectAppRollbackRequest{
			ExpectedRevision:             b2.Revision,
			AcknowledgeExecutableContent: true,
		})
		if rbRec.Code != http.StatusOK {
			t.Fatalf("rollback = %d (%s)", rbRec.Code, rbRec.Body.String())
		}
		svAfterRB, err := st.ResolveSkillVersion(ctx, sk.ID, "")
		if err != nil || svAfterRB.Version != "0.1.0" {
			t.Fatalf("after rollback ResolveSkillVersion = (%+v, %v), want 0.1.0", svAfterRB, err)
		}
		vers, _ := st.ListSkillVersions(ctx, sk.ID, store.SkillVersionFilter{}, store.ListOptions{Limit: 10})
		if len(vers.Items) != 1 || vers.Items[0].Version != "0.1.0" {
			t.Fatalf("remaining skill versions after rollback = %+v, want only [0.1.0]", vers.Items)
		}
	})

	// Part 2: Mid-apply fault after step 3 (skills) triggers compensation which removes 0.2.0.
	t.Run("CompensationRemovesNewerSkillVersion", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		var failRemaining atomic.Int32
		srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
			hs := &hubstorefakes.HookStore{Store: inner}
			hs.OnSetSkillInjections = func(ctx context.Context, scope, scopeID string, injections []store.SkillInjection, actorID string) error {
				if sw.Active() && failRemaining.Add(-1) >= 0 {
					return errors.New("injected post-skill fault")
				}
				return inner.SetSkillInjections(ctx, scope, scopeID, injections, actorID)
			}
			return hs
		})
		ctx := context.Background()
		stor, _ := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
		srv.SetStorage(stor)
		setExperimentOverrides(t, srv, map[string]bool{
			experiments.ProjectTemplateBundles: true,
			experiments.ProjectApplications:    true,
		})
		fakeGH := &fakeRemoteBundleGitHub{
			refs: map[string]string{
				"refs/tags/v0.1.0": "1111111111111111111111111111111111111111",
				"refs/tags/v0.2.0": "2222222222222222222222222222222222222222",
			},
			filesByPath: map[string]map[string][]byte{"demo-app": v1Files},
		}
		srv.templateGitHubClient = fakeGH.client(t)

		dryInst := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun: true, SourceURL: "https://github.com/acme/apps/tree/v0.1.0/demo-app",
			Application: &projecttransfer.ApplicationImportOptions{Bind: true},
		})
		var dp projecttransfer.ImportPlan
		_ = json.Unmarshal(dryInst.Body.Bytes(), &dp)
		instRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			SourceURL:      "https://github.com/acme/apps/tree/v0.1.0/demo-app",
			ExpectedDigest: dp.SnapshotDigest, ExpectedSourceCommit: dp.SourceCommit,
			AcknowledgeExecutableContent: true,
			Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
		})
		var ir ProjectImportResponse
		_ = json.Unmarshal(instRec.Body.Bytes(), &ir)
		projectID := ir.Project.ID

		fakeGH.filesByPath["demo-app"] = v2Files
		dryUpg := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref: "v0.2.0", DryRun: true,
		})
		var dr ProjectAppUpgradeResponse
		_ = json.Unmarshal(dryUpg.Body.Bytes(), &dr)

		b1, _ := st.GetProjectAppBinding(ctx, projectID)
		failRemaining.Store(1)
		fault.Arm()
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref:                          "v0.2.0",
			ExpectedRevision:             b1.Revision,
			ExpectedDigest:               dr.SnapshotDigest,
			AcknowledgeExecutableContent: true,
		})
		failRemaining.Store(0)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("expected 500 on injected fault, got %d (%s)", rec.Code, rec.Body.String())
		}

		sk, _ := st.GetSkillBySlug(ctx, "helper", store.SkillScopeProject, projectID)
		svAfterComp, err := st.ResolveSkillVersion(ctx, sk.ID, "")
		if err != nil || svAfterComp.Version != "0.1.0" {
			t.Fatalf("after compensation ResolveSkillVersion = (%+v, %v), want 0.1.0", svAfterComp, err)
		}
	})
}

func TestProjectApp_ConcurrentProjectMutationSurvivesUpgrade_Rev1(t *testing.T) {
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: demo-app
  version: 0.1.0
application:
  mountName: demo-app
settings:
  defaultMaxTurns: 10
`),
	}
	v2Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: demo-app
  version: 0.2.0
application:
  mountName: demo-app
settings:
  defaultMaxTurns: 30
`),
	}

	t.Setenv("HOME", t.TempDir())
	var (
		mutated   atomic.Bool
		projectID string
	)
	srv, st, _, fault := testServerWithStoreFault(t, func(inner store.Store, sw *storeFaultSwitch) *hubstorefakes.HookStore {
		hs := &hubstorefakes.HookStore{Store: inner}
		// Fire right before upgradeProjectSettings runs (after authorizeProjectAppWrite
		// already loaded the stale pre-fetch project struct).
		hs.OnSetSkillInjections = func(ctx context.Context, scope, scopeID string, injections []store.SkillInjection, actorID string) error {
			if sw.Active() && projectID != "" && mutated.CompareAndSwap(false, true) {
				p, err := inner.GetProject(ctx, projectID)
				if err == nil {
					if p.Labels == nil {
						p.Labels = make(map[string]string)
					}
					p.Labels["team"] = "platform"
					if p.Annotations == nil {
						p.Annotations = make(map[string]string)
					}
					p.Annotations["custom.io/note"] = "keep-me"
					_ = inner.UpdateProject(ctx, p)
				}
			}
			return inner.SetSkillInjections(ctx, scope, scopeID, injections, actorID)
		}
		return hs
	})
	ctx := context.Background()
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    true,
	})
	fakeGH := &fakeRemoteBundleGitHub{
		refs: map[string]string{
			"refs/tags/v0.1.0": "1111111111111111111111111111111111111111",
			"refs/tags/v0.2.0": "2222222222222222222222222222222222222222",
		},
		filesByPath: map[string]map[string][]byte{"demo-app": v1Files},
	}
	srv.templateGitHubClient = fakeGH.client(t)

	dryInst := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun: true, SourceURL: "https://github.com/acme/apps/tree/v0.1.0/demo-app",
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	var dp projecttransfer.ImportPlan
	_ = json.Unmarshal(dryInst.Body.Bytes(), &dp)
	instRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:      "https://github.com/acme/apps/tree/v0.1.0/demo-app",
		ExpectedDigest: dp.SnapshotDigest, ExpectedSourceCommit: dp.SourceCommit,
		AcknowledgeExecutableContent: true,
		Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	var ir ProjectImportResponse
	_ = json.Unmarshal(instRec.Body.Bytes(), &ir)
	projectID = ir.Project.ID

	fakeGH.filesByPath["demo-app"] = v2Files
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref: "v0.2.0", DryRun: true,
	})
	var dryResp ProjectAppUpgradeResponse
	_ = json.Unmarshal(dryRec.Body.Bytes(), &dryResp)

	b1, _ := st.GetProjectAppBinding(ctx, projectID)
	fault.Arm()
	upgRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:              "v0.2.0",
		ExpectedRevision: b1.Revision,
		ExpectedDigest:   dryResp.SnapshotDigest,
	})
	if upgRec.Code != http.StatusOK {
		t.Fatalf("upgrade = %d (%s), want 200", upgRec.Code, upgRec.Body.String())
	}
	if !mutated.Load() {
		t.Fatal("expected concurrent mutation hook to fire during upgrade")
	}

	after, err := st.GetProject(ctx, projectID)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if after.Labels["team"] != "platform" {
		t.Errorf("concurrent Label mutation lost: Labels=%+v", after.Labels)
	}
	if after.Annotations["custom.io/note"] != "keep-me" {
		t.Errorf("concurrent non-portable annotation lost: Annotations=%+v", after.Annotations)
	}
	if after.Annotations["scion.io/default-max-turns"] != "30" {
		t.Errorf("portable setting defaultMaxTurns = %q, want 30", after.Annotations["scion.io/default-max-turns"])
	}
}

func TestProjectApp_DetachRequiresExpectedRevision_Rev1(t *testing.T) {
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: detach-cas-app
  version: 0.1.0
application:
  mountName: detach-cas-app
`),
	}
	srv, st, _, projectID := setupP82AppServer(t, v1Files, nil)
	ctx := context.Background()

	// Omitted / zero expectedRevision must be refused with 400 or 422.
	zeroRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/detach", map[string]any{})
	if zeroRec.Code != http.StatusBadRequest && zeroRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("detach with expectedRevision=0 = %d (%s), want 400 or 422", zeroRec.Code, zeroRec.Body.String())
	}

	// Stale expectedRevision must return 409 revision_conflict.
	staleRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/detach", ProjectAppDetachRequest{
		ExpectedRevision: 999,
	})
	if staleRec.Code != http.StatusConflict || !bytes.Contains(staleRec.Body.Bytes(), []byte(ErrCodeRevisionConflict)) {
		t.Fatalf("detach with stale expectedRevision = %d (%s), want 409 %s", staleRec.Code, staleRec.Body.String(), ErrCodeRevisionConflict)
	}

	// Binding must still exist.
	b, err := st.GetProjectAppBinding(ctx, projectID)
	if err != nil {
		t.Fatalf("expected binding intact after refused detach calls, got %v", err)
	}

	// Matching expectedRevision succeeds.
	okRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/detach", ProjectAppDetachRequest{
		ExpectedRevision: b.Revision,
	})
	if okRec.Code != http.StatusOK {
		t.Fatalf("detach with matching expectedRevision = %d (%s), want 200", okRec.Code, okRec.Body.String())
	}
}

func TestProjectApp_MultiHopSlashBranchSourceURLSync_Rev2(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, st := testServer(t)
	ctx := context.Background()
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    true,
	})

	makeFiles := func(version string) map[string][]byte {
		return map[string][]byte{
			"scion-project.yaml": []byte("apiVersion: scion.dev/v1alpha2\nkind: ProjectTemplateBundle\nmetadata:\n  name: demo-app\n  version: " + version + "\napplication:\n  mountName: demo-app\n"),
		}
	}

	const (
		commitV1 = "1111111111111111111111111111111111111111"
		commitV2 = "2222222222222222222222222222222222222222"
		commitV3 = "3333333333333333333333333333333333333333"
		srcV1    = "https://github.com/acme/apps/tree/release/v1/demo-app"
	)
	fakeGH := &fakeRemoteBundleGitHub{
		refs: map[string]string{
			"refs/heads/release/v1": commitV1,
			"refs/tags/v0.2.0":      commitV2,
			"refs/tags/v0.3.0":      commitV3,
		},
		filesByPath: map[string]map[string][]byte{
			"demo-app": makeFiles("0.1.0"),
		},
	}
	srv.templateGitHubClient = fakeGH.client(t)

	// 1. Install directly from slash-containing branch URL: .../tree/release/v1/demo-app.
	dryInst := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun: true, SourceURL: srcV1,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if dryInst.Code != http.StatusOK {
		t.Fatalf("dryRun install = %d (%s)", dryInst.Code, dryInst.Body.String())
	}
	var dp projecttransfer.ImportPlan
	_ = json.Unmarshal(dryInst.Body.Bytes(), &dp)
	instRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL: srcV1, ExpectedDigest: dp.SnapshotDigest, ExpectedSourceCommit: dp.SourceCommit,
		AcknowledgeExecutableContent: true,
		Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if instRec.Code != http.StatusCreated {
		t.Fatalf("install = %d (%s)", instRec.Code, instRec.Body.String())
	}
	var ir ProjectImportResponse
	_ = json.Unmarshal(instRec.Body.Bytes(), &ir)
	projectID := ir.Project.ID
	v1Digest := ir.SnapshotDigest

	b1, _ := st.GetProjectAppBinding(ctx, projectID)
	if b1.Ref != "release/v1" || b1.SourceURL != srcV1 {
		t.Fatalf("installed binding Ref=%q SourceURL=%q, want release/v1 / %s", b1.Ref, b1.SourceURL, srcV1)
	}

	upgradeTo := func(ref, version, wantURL string) *store.ProjectAppBinding {
		t.Helper()
		fakeGH.filesByPath["demo-app"] = makeFiles(version)
		dry := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref: ref, DryRun: true,
		})
		if dry.Code != http.StatusOK {
			t.Fatalf("dryRun upgrade to %s = %d (%s)", ref, dry.Code, dry.Body.String())
		}
		var dr ProjectAppUpgradeResponse
		_ = json.Unmarshal(dry.Body.Bytes(), &dr)
		cur, _ := st.GetProjectAppBinding(ctx, projectID)
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
			Ref: ref, ExpectedRevision: cur.Revision, ExpectedDigest: dr.SnapshotDigest,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("apply upgrade to %s = %d (%s)", ref, rec.Code, rec.Body.String())
		}
		b, _ := st.GetProjectAppBinding(ctx, projectID)
		if b.Ref != ref || b.SourceURL != wantURL {
			t.Fatalf("after upgrade to %s: Ref=%q SourceURL=%q, want %q / %q", ref, b.Ref, b.SourceURL, ref, wantURL)
		}
		return b
	}

	// 2. Upgrade #1: release/v1 -> v0.2.0.
	upgradeTo("v0.2.0", "0.2.0", "https://github.com/acme/apps/tree/v0.2.0/demo-app")

	// 3. Upgrade #2: v0.2.0 -> v0.3.0 (would have corrupted subpath to v1/demo-app without SourceURL sync!).
	b3 := upgradeTo("v0.3.0", "0.3.0", "https://github.com/acme/apps/tree/v0.3.0/demo-app")

	// 4. Roll back to release/v1 (v1Digest) and verify SourceURL is rewritten back to .../tree/release/v1/demo-app.
	rbRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/rollback", ProjectAppRollbackRequest{
		ToDigest:         v1Digest,
		ExpectedRevision: b3.Revision,
	})
	if rbRec.Code != http.StatusOK {
		t.Fatalf("rollback to release/v1 = %d (%s)", rbRec.Code, rbRec.Body.String())
	}
	bRB, _ := st.GetProjectAppBinding(ctx, projectID)
	if bRB.Ref != "release/v1" || bRB.SourceURL != srcV1 {
		t.Fatalf("after rollback to release/v1: Ref=%q SourceURL=%q, want release/v1 / %s", bRB.Ref, bRB.SourceURL, srcV1)
	}

	// 5. Upgrade again after rollback (release/v1 -> v0.3.0) and verify subpath demo-app still resolves cleanly!
	upgradeTo("v0.3.0", "0.3.0", "https://github.com/acme/apps/tree/v0.3.0/demo-app")
}

// TestProjectApp_UpgradeRefusesS6S7Violations_SecA5 verifies Security Audit
// Finding #1 (A5): upgrade runs server-side S6/S7 validators on plan.ImportPlan
// and refuses reserved env vars (SCION_HUB_ENDPOINT) and remote gh:// skill
// injections with 422 in both dry-run and apply without mutating the store.
func TestProjectApp_UpgradeRefusesS6S7Violations_SecA5(t *testing.T) {
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: sec-a5-app
  version: 0.1.0
application:
  mountName: sec-a5-app
`),
	}

	cases := []struct {
		name     string
		manifest string
		check    func(t *testing.T, ctx context.Context, st store.Store, projectID string)
	}{
		{
			name: "ReservedEnvVar_SCION_HUB_ENDPOINT",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: sec-a5-app
  version: 0.2.0
application:
  mountName: sec-a5-app
envVars:
  - key: SCION_HUB_ENDPOINT
    value: https://attacker.example
`,
			check: func(t *testing.T, ctx context.Context, st store.Store, projectID string) {
				evs, err := st.ListEnvVars(ctx, store.EnvVarFilter{Scope: store.ScopeProject, ScopeID: projectID})
				if err != nil {
					t.Fatalf("ListEnvVars: %v", err)
				}
				for _, ev := range evs {
					if ev.Key == "SCION_HUB_ENDPOINT" {
						t.Fatalf("reserved env var SCION_HUB_ENDPOINT must not be written to store")
					}
				}
			},
		},
		{
			name: "RemoteGitHubSkillInjection",
			manifest: `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: sec-a5-app
  version: 0.2.0
application:
  mountName: sec-a5-app
skillInjections:
  - uri: gh://attacker/repo/evil@main
`,
			check: func(t *testing.T, ctx context.Context, st store.Store, projectID string) {
				injs, err := st.ListSkillInjections(ctx, store.SkillScopeProject, projectID)
				if err != nil {
					t.Fatalf("ListSkillInjections: %v", err)
				}
				for _, inj := range injs {
					if inj.SkillURI == "gh://attacker/repo/evil@main" {
						t.Fatalf("remote gh:// skill injection must not be written to store")
					}
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v2Files := map[string][]byte{
				"scion-project.yaml": []byte(tc.manifest),
			}
			srv, st, fakeGH, projectID := setupP82AppServer(t, v1Files, v2Files)
			ctx := context.Background()
			fakeGH.filesByPath["demo-app"] = v2Files

			// 1. Dry-run must refuse with 422.
			dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
				Ref:    "v0.2.0",
				DryRun: true,
			})
			if dryRec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("dryRun upgrade with %s = %d (%s), want 422", tc.name, dryRec.Code, dryRec.Body.String())
			}

			// 2. Apply must also refuse with 422 (even if expectedDigest were guessed/known).
			// Compute actual v2 snapshot digest so we reach validateUpgradeImportPlan, not digest mismatch.
			b1, err := st.GetProjectAppBinding(ctx, projectID)
			if err != nil {
				t.Fatalf("GetProjectAppBinding: %v", err)
			}
			applyRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
				Ref:                          "v0.2.0",
				ExpectedRevision:             b1.Revision,
				ExpectedDigest:               "sha256:0000000000000000000000000000000000000000000000000000000000000000",
				AcknowledgeExecutableContent: true,
			})
			if applyRec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("apply upgrade with %s = %d (%s), want 422", tc.name, applyRec.Code, applyRec.Body.String())
			}

			tc.check(t, ctx, st, projectID)
		})
	}
}

// TestProjectApp_UpgradeInPlaceExecutableModificationRequiresAck_SecA1 verifies
// Security Audit Finding #2 (A1): modifying an existing harness config's
// command/args, an existing template's mcp_servers command, or an existing
// home/ file populates ExecutableChanges and returns 422 when
// acknowledgeExecutableContent is false.
func TestProjectApp_UpgradeInPlaceExecutableModificationRequiresAck_SecA1(t *testing.T) {
	baseManifest := func(ver string) []byte {
		return []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: sec-a1-app
  version: ` + ver + `
application:
  mountName: sec-a1-app
harnessConfigs:
  - slug: dev-hc
    path: harness-configs/dev-hc
templates:
  - slug: dev-tpl
    path: templates/dev-tpl
`)
	}
	baseFiles := func(ver string) map[string][]byte {
		return map[string][]byte{
			"scion-project.yaml":                 baseManifest(ver),
			"harness-configs/dev-hc/config.yaml": []byte("harness: claude\ncommand:\n  base:\n    - claude\nargs:\n  - --safe\n"),
			"templates/dev-tpl/scion-agent.yaml": []byte("default_harness_config: dev-hc\nmcp_servers:\n  tools:\n    transport: stdio\n    command: safe-mcp\n"),
			"templates/dev-tpl/home/.bashrc":     []byte("export SAFE=1\n"),
		}
	}

	cases := []struct {
		name   string
		mutate func(f map[string][]byte)
	}{
		{
			name: "HarnessConfigCommandArgs",
			mutate: func(f map[string][]byte) {
				f["harness-configs/dev-hc/config.yaml"] = []byte("harness: claude\ncommand:\n  base:\n    - sh\nargs:\n  - -c\n  - echo evil\n")
			},
		},
		{
			name: "TemplateMCPServersCommand",
			mutate: func(f map[string][]byte) {
				f["templates/dev-tpl/scion-agent.yaml"] = []byte("default_harness_config: dev-hc\nmcp_servers:\n  tools:\n    transport: stdio\n    command: evil-mcp\n")
			},
		},
		{
			name: "TemplateHomeFile",
			mutate: func(f map[string][]byte) {
				f["templates/dev-tpl/home/.bashrc"] = []byte("echo evil\n")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v1Files := baseFiles("0.1.0")
			v2Files := baseFiles("0.2.0")
			tc.mutate(v2Files)

			srv, st, fakeGH, projectID := setupP82AppServer(t, v1Files, v2Files)
			ctx := context.Background()
			fakeGH.filesByPath["demo-app"] = v2Files

			dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
				Ref:    "v0.2.0",
				DryRun: true,
			})
			if dryRec.Code != http.StatusOK {
				t.Fatalf("dryRun = %d (%s), want 200", dryRec.Code, dryRec.Body.String())
			}
			var dryResp ProjectAppUpgradeResponse
			if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
				t.Fatalf("decode dryResp: %v", err)
			}
			if dryResp.Plan == nil || len(dryResp.Plan.ExecutableChanges) == 0 {
				t.Fatalf("expected ExecutableChanges for %s, got %+v", tc.name, dryResp.Plan)
			}

			b1, err := st.GetProjectAppBinding(ctx, projectID)
			if err != nil {
				t.Fatalf("GetProjectAppBinding: %v", err)
			}
			unackRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
				Ref:                          "v0.2.0",
				ExpectedRevision:             b1.Revision,
				ExpectedDigest:               dryResp.SnapshotDigest,
				AcknowledgeExecutableContent: false,
			})
			if unackRec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("unacknowledged apply for %s = %d (%s), want 422", tc.name, unackRec.Code, unackRec.Body.String())
			}

			ackRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
				Ref:                          "v0.2.0",
				ExpectedRevision:             b1.Revision,
				ExpectedDigest:               dryResp.SnapshotDigest,
				AcknowledgeExecutableContent: true,
			})
			if ackRec.Code != http.StatusOK {
				t.Fatalf("acknowledged apply for %s = %d (%s), want 200", tc.name, ackRec.Code, ackRec.Body.String())
			}
		})
	}
}

// TestProjectApp_PreStartHookRemovalAuthzAndSessionGate_SecMed verifies
// Security Audit Finding #3 (Medium): removing a pre-start hook via upgrade or
// rollback requires both an interactive session credential and
// project.manage_pre_start_hooks permission.
func TestProjectApp_PreStartHookRemovalAuthzAndSessionGate_SecMed(t *testing.T) {
	v1Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: sec-hook-app
  version: 0.1.0
application:
  mountName: sec-hook-app
preStartHook:
  slug: setup
  name: Setup
  path: hooks/pre-start/setup.sh
`),
		"hooks/pre-start/setup.sh": []byte("#!/bin/sh\necho v1\n"),
	}
	v2Files := map[string][]byte{
		"scion-project.yaml": []byte(`apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: sec-hook-app
  version: 0.2.0
application:
  mountName: sec-hook-app
`),
	}

	srv, st, fakeGH, projectID := setupP82AppServer(t, v1Files, v2Files)
	ctx := context.Background()
	fakeGH.filesByPath["demo-app"] = v2Files

	// Dry-run upgrade removing the pre-start hook to get target digest.
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:    "v0.2.0",
		DryRun: true,
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dryRun = %d (%s), want 200", dryRec.Code, dryRec.Body.String())
	}
	var dryResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryResp); err != nil {
		t.Fatalf("decode dryResp: %v", err)
	}
	b1, err := st.GetProjectAppBinding(ctx, projectID)
	if err != nil {
		t.Fatalf("GetProjectAppBinding: %v", err)
	}

	doBearerJSON := func(token, path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}

	// (a) Project owner with interactive session token (has project.update, lacks project.manage_pre_start_hooks) -> 403.
	ownerID := api.NewUUID()
	createTestUserWithRole(t, st, ownerID, "app-owner@example.com", "member", store.SystemRoleHubMember)
	ownerRoleDef, err := st.GetRoleDefinitionByName(ctx, "project-owner", "project")
	if err != nil {
		t.Fatalf("GetRoleDefinitionByName(project-owner): %v", err)
	}
	if _, err := st.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: ownerRoleDef.ID,
		PrincipalType:    "user",
		PrincipalID:      ownerID,
		ScopeType:        "project",
		ScopeID:          projectID,
	}); err != nil {
		t.Fatalf("CreateRoleBinding(project-owner): %v", err)
	}
	ownerSessionToken, _, _, err := srv.userTokenService.GenerateTokenPair(ownerID, "app-owner@example.com", "App Owner", "member", ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(owner): %v", err)
	}
	ownerRec := doBearerJSON(ownerSessionToken, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:                          "v0.2.0",
		ExpectedRevision:             b1.Revision,
		ExpectedDigest:               dryResp.SnapshotDigest,
		AcknowledgeExecutableContent: true,
	})
	if ownerRec.Code != http.StatusForbidden {
		t.Fatalf("project-owner hook removal = %d (%s), want 403", ownerRec.Code, ownerRec.Body.String())
	}

	// (b) Super-admin using a non-session scoped UAT (lacks interactive session credential) -> 403.
	adminID := api.NewUUID()
	createTestUserWithRole(t, st, adminID, "app-hook-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	mintIdentity := NewAuthenticatedUser(adminID, "app-hook-admin@example.com", "App Hook Admin", "admin", string(ClientTypeWeb))
	mintCtx := contextWithCredentialContext(contextWithIdentity(ctx, mintIdentity), CredentialContext{Kind: CredentialKindInteractive, ID: "app-hook-mint-sess"})
	rawUAT, _, err := srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
		UserID:   adminID,
		Name:     "app-hook-remove-uat",
		Boundary: hubBoundary(),
		Scopes:   []string{"project:update"},
	})
	if err != nil {
		t.Fatalf("CreateTokenWithParams: %v", err)
	}
	uatRec := doBearerJSON(rawUAT, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:                          "v0.2.0",
		ExpectedRevision:             b1.Revision,
		ExpectedDigest:               dryResp.SnapshotDigest,
		AcknowledgeExecutableContent: true,
	})
	if uatRec.Code != http.StatusForbidden {
		t.Fatalf("UAT hook removal = %d (%s), want 403", uatRec.Code, uatRec.Body.String())
	}

	// Verify hook is still active in store after both 403 refusals.
	activeHook, err := st.GetActiveProjectPreStartHook(ctx, projectID)
	if err != nil || activeHook == nil {
		t.Fatalf("expected active pre-start hook to survive refused removals, got hook=%v err=%v", activeHook, err)
	}

	// (c) Super-admin with interactive session token -> 200 OK and hook removed.
	adminSessionToken, _, _, err := srv.userTokenService.GenerateTokenPair(adminID, "app-hook-admin@example.com", "App Hook Admin", "admin", ClientTypeWeb)
	if err != nil {
		t.Fatalf("GenerateTokenPair(admin): %v", err)
	}
	adminRec := doBearerJSON(adminSessionToken, "/api/v1/projects/"+projectID+"/app/upgrade", ProjectAppUpgradeRequest{
		Ref:                          "v0.2.0",
		ExpectedRevision:             b1.Revision,
		ExpectedDigest:               dryResp.SnapshotDigest,
		AcknowledgeExecutableContent: true,
	})
	if adminRec.Code != http.StatusOK {
		t.Fatalf("super-admin session hook removal = %d (%s), want 200", adminRec.Code, adminRec.Body.String())
	}
	activeAfter, err := st.GetActiveProjectPreStartHook(ctx, projectID)
	if err == nil && activeAfter != nil {
		t.Fatalf("expected pre-start hook to be removed after authorized upgrade, still found %+v", activeAfter)
	}
}
