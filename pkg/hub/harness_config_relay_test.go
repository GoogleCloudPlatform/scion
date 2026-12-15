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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Broker harness-config refusals relayed by the hub (ptone/scion#3132).

const (
	harnessUnusableMessage  = `Failed to create agent: harness-config "scripted" provisioner is not usable: missing script; fix the harness-config`
	storageMigrationMessage = `Failed to start agent: the global settings file sets a removed storage override: profiles.p1.shared_dir_storage_backend ("nfs").`
	harnessPolicyMessage    = `harness-config "scripted" uses scripted provisioning but this broker has allow_container_script_harnesses=false.`
	// The broker's text names configuration fields, never the path
	// (runtime.ProjectShareUnavailableText).
	// The broker's git config refusal text (util.RepoConfigRefusals): every
	// refused key and its remedy, no value or path (ptone/scion#6835).
	gitConfigRefusedMessage = `agent git config refused: repository config sets 2 keys that are not allowed: core.editor (not on the linked-checkout allow-list), grep.threads (not on the linked-checkout allow-list): remove each from the repository's .git/config. The git-based checks (the cross-check and the submodule check) run once these are fixed and can report more.`
	// The broker's host-networking metadata policy refusal text (ptone/scion#7521).
	hostNetworkPolicyRefusedMessage = `Failed to start agent: GCP metadata mode "block" is not enforced under host networking, and this broker runs on a detected cloud host; configure a public or bridge-reachable hub URL (SCION_SERVER_BASE_URL) so agents run on bridge networking, and leave SCION_FORCE_HOST_NETWORK unset on the broker, or set SCION_HOST_NETWORK_BLOCK_POLICY to allow on the broker to start anyway`
	projectStorageMessage           = `project storage share is not visible on this broker at its configured mount point: make the share (the same storage the hub uses) available in this broker's container at that path`
	imageDigestRequiredMessage      = `Failed to create agent: the runtime requires an agent image pinned by sha256 digest: bare image "scion-gemini-cli:latest" has no registry host; configure image_registry or pass a registry-qualified image reference (e.g. registry/repo:tag or registry/repo@sha256:...)`
	sharedDirUnconfiguredMessage    = `shared directory storage is not configured: set shared_dir_storage_class to a ReadWriteMany storage class, configure NFS project storage, or disable default_scratchpad and remove the project's shared directories`
)

// brokerHarnessConfigErr is a broker error answer as it reaches the hub.
// Details carry the broker's start markers, which are not relayed.
func brokerHarnessConfigErr(status int, code, message string) error {
	body, _ := json.Marshal(map[string]any{"error": map[string]any{
		"code":    code,
		"message": message,
		"details": map[string]any{"startAttempted": true, "runId": "run-1"},
	}})
	return &brokerStatusError{StatusCode: status, Body: string(body)}
}

// brokerRefusals are the broker refusals relayBrokerRefusal relays.
var brokerRefusals = []struct {
	name    string
	status  int
	code    string
	message string
}{
	{name: "422 unusable", status: http.StatusUnprocessableEntity, code: "harness_config_unusable", message: harnessUnusableMessage},
	// The broker's refusal of a start whose storage would be placed
	// differently than configured (ptone/scion#6371) is relayed the same way.
	{name: "422 storage migration", status: http.StatusUnprocessableEntity, code: "storage_migration_required", message: storageMigrationMessage},
	// A start refused because the repository's git config sets keys agents
	// may not be given: the refusal text reaches the client, not "Failed to
	// start agent" (ptone/scion#6835).
	{name: "422 git config refused", status: http.StatusUnprocessableEntity, code: "git_config_refused", message: gitConfigRefusedMessage},
	// A start refused because the runtime requires a digest-pinned image and
	// the configured reference is unpinned/unresolvable (GoogleCloudPlatform/scion#7094).
	{name: "422 image digest required", status: http.StatusUnprocessableEntity, code: api.LaunchCodeImageDigestRequired, message: imageDigestRequiredMessage},
	// A Kubernetes start refused because a shared dir requires a new PVC and
	// neither NFS nor shared_dir_storage_class is configured (GoogleCloudPlatform/scion#7311).
	{name: "422 shared dir storage unconfigured", status: http.StatusUnprocessableEntity, code: api.LaunchCodeSharedDirStorageUnconfigured, message: sharedDirUnconfiguredMessage},
	{name: "403 policy", status: http.StatusForbidden, code: "forbidden", message: harnessPolicyMessage},
	// A broker 400 agent_policy_refused (operator agent_policy or host-network
	// metadata policy, ptone/scion#7521) is relayed with its public text.
	{name: "400 agent policy refused", status: http.StatusBadRequest, code: api.LaunchCodeAgentPolicyRefused, message: hostNetworkPolicyRefusedMessage},
	// A broker 400 validation_error is relayed by the same helper
	// (ptone/scion#2666).
	{name: "400 validation", status: http.StatusBadRequest, code: "validation_error", message: brokerValidationMessage},
	{name: "412 unsupported capability", status: http.StatusPreconditionFailed, code: "unsupported_capability", message: `agent "a1": "Worktree per agent" (worktree-per-agent) workspaces are not supported on the Cloud Run runtime`},
	// A broker that does not see the project storage share
	// (ptone/scion#5823): its path-free text and code reach the client.
	{name: "503 project storage", status: http.StatusServiceUnavailable, code: "project_storage_unavailable", message: projectStorageMessage},
	// A missing harness-config or template on create, start, or restart
	// (ptone/scion#5682): relayed as 404 not_found with the broker's message.
	{name: "404 not_found", status: http.StatusNotFound, code: ErrCodeNotFound, message: `Failed to start agent: harness-config "claude-custom" not found`},
}

func TestDispatchCreateErrorResponse_RelaysHarnessConfigRefusal(t *testing.T) {
	for _, tc := range brokerRefusals {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			dispatchCreateErrorResponse(w, brokerHarnessConfigErr(tc.status, tc.code, tc.message), "")
			assertBrokerRefusalRelayed(t, w, tc.status, tc.code, tc.message)
		})
	}
}

// TestDispatchCreateErrorResponse_OtherBrokerErrorsStay502 keeps the relay
// narrow: a broker 5xx (even with a harness-config code), a 4xx with another
// code, and transport errors keep the generic 502 runtime_error.
func TestDispatchCreateErrorResponse_OtherBrokerErrorsStay502(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "500 runtime_error", err: brokerHarnessConfigErr(http.StatusInternalServerError, "runtime_error", "boom")},
		{name: "500 harness_config_unusable", err: brokerHarnessConfigErr(http.StatusInternalServerError, "harness_config_unusable", "boom")},
		{name: "500 storage_migration_required", err: brokerHarnessConfigErr(http.StatusInternalServerError, "storage_migration_required", "boom")},
		{name: "503 forbidden", err: brokerHarnessConfigErr(http.StatusServiceUnavailable, "forbidden", "boom")},
		{name: "500 git_config_refused", err: brokerHarnessConfigErr(http.StatusInternalServerError, "git_config_refused", "boom")},
		{name: "500 image_digest_required", err: brokerHarnessConfigErr(http.StatusInternalServerError, api.LaunchCodeImageDigestRequired, "boom")},
		{name: "502 image_digest_required", err: brokerHarnessConfigErr(http.StatusBadGateway, api.LaunchCodeImageDigestRequired, "boom")},
		{name: "500 shared_dir_storage_unconfigured", err: brokerHarnessConfigErr(http.StatusInternalServerError, api.LaunchCodeSharedDirStorageUnconfigured, "boom")},
		{name: "502 shared_dir_storage_unconfigured", err: brokerHarnessConfigErr(http.StatusBadGateway, api.LaunchCodeSharedDirStorageUnconfigured, "boom")},
		{name: "500 agent_policy_refused", err: brokerHarnessConfigErr(http.StatusInternalServerError, api.LaunchCodeAgentPolicyRefused, "boom")},
		{name: "500 project_storage_unavailable", err: brokerHarnessConfigErr(http.StatusInternalServerError, "project_storage_unavailable", "boom")},
		{name: "403 without broker envelope", err: &brokerStatusError{StatusCode: http.StatusForbidden, Body: "<html>Forbidden</html>"}},
		{name: "422 other code", err: brokerHarnessConfigErr(http.StatusUnprocessableEntity, "validation_error", "boom")},
		{name: "403 unusable code", err: brokerHarnessConfigErr(http.StatusForbidden, "harness_config_unusable", "boom")},
		{name: "400 other code", err: brokerHarnessConfigErr(http.StatusBadRequest, "bad_request", "boom")},
		{name: "400 without broker envelope", err: &brokerStatusError{StatusCode: http.StatusBadRequest, Body: "<html>Bad Request</html>"}},
		{name: "500 validation_error", err: brokerHarnessConfigErr(http.StatusInternalServerError, "validation_error", "boom")},
		{name: "500 not_found", err: brokerHarnessConfigErr(http.StatusInternalServerError, ErrCodeNotFound, "boom")},
		{name: "transport error", err: errors.New("dial tcp: connection refused")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			dispatchCreateErrorResponse(w, tc.err, "")
			require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
			var resp ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, ErrCodeRuntimeError, resp.Error.Code)
		})
	}
}

func TestAgentLifecycle_StartRelaysHarnessConfigRefusal(t *testing.T) {
	for _, tc := range brokerRefusals {
		for _, action := range []string{"start", "restart"} {
			t.Run(tc.name+"/"+action, func(t *testing.T) {
				disp := &skillFailDispatcher{startErr: brokerHarnessConfigErr(tc.status, tc.code, tc.message)}
				srv, s, project := setupCreateAgentServer(t, disp)
				agent := createLifecycleTestAgent(t, s, project, "lc-hc-"+action, state.PhaseStopped)

				rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+action, nil)

				assertBrokerRefusalRelayed(t, rec, tc.status, tc.code, tc.message)
			})
		}
	}

	// Only 404 not_found is relayed on start/restart; 404 agent_not_found
	// keeps the generic 502 runtime_error mapping (ptone/scion#5682).
	for _, action := range []string{"start", "restart"} {
		t.Run("404 agent_not_found stays 502/"+action, func(t *testing.T) {
			disp := &skillFailDispatcher{startErr: brokerHarnessConfigErr(http.StatusNotFound, ErrCodeAgentNotFound, "Agent not found")}
			srv, s, project := setupCreateAgentServer(t, disp)
			agent := createLifecycleTestAgent(t, s, project, "lc-anf-"+action, state.PhaseStopped)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/"+action, nil)

			require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
			var resp ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, ErrCodeRuntimeError, resp.Error.Code)
		})
	}
}

// TestCreateAgent_ExistingAgentStartRelaysHarnessConfigRefusal covers the
// create calls that start an existing agent in place.
func TestCreateAgent_ExistingAgentStartRelaysHarnessConfigRefusal(t *testing.T) {
	phases := []struct {
		name   string
		phase  state.Phase
		resume bool
	}{
		{name: "suspended", phase: state.PhaseSuspended, resume: true},
		{name: "stopped resume", phase: state.PhaseStopped, resume: true},
		{name: "created", phase: state.PhaseCreated},
	}
	for _, tc := range brokerRefusals {
		for _, ph := range phases {
			t.Run(tc.name+"/"+ph.name, func(t *testing.T) {
				disp := &skillFailDispatcher{startErr: brokerHarnessConfigErr(tc.status, tc.code, tc.message)}
				srv, s, project := setupCreateAgentServer(t, disp)
				agent := createLifecycleTestAgent(t, s, project, "existing-hc-fail", ph.phase)

				rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents", CreateAgentRequest{
					Name:      agent.Name,
					ProjectID: project.ID,
					Task:      "x",
					Resume:    ph.resume,
				})

				require.True(t, disp.startCalled, "the existing agent must have been started")
				assertBrokerRefusalRelayed(t, rec, tc.status, tc.code, tc.message)
			})
		}
	}
}

func TestWorkspaceSyncToFinalize_RelaysHarnessConfigRefusal(t *testing.T) {
	for _, tc := range brokerRefusals {
		t.Run(tc.name, func(t *testing.T) {
			disp := &skillFailDispatcher{createErr: brokerHarnessConfigErr(tc.status, tc.code, tc.message)}
			srv, s, project := setupCreateAgentServer(t, disp)
			srv.SetStorage(newMockStorage("test-bucket"))
			agent := createSiteAgent(t, s, project, "ws-hc-fail", state.PhaseProvisioning, store.RunIntentStopped)

			rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/workspace/sync-to/finalize",
				map[string]any{"manifest": map[string]any{"version": "1.0", "files": []any{}}})

			assertBrokerRefusalRelayed(t, rec, tc.status, tc.code, tc.message)
		})
	}
}

func TestSubmitAgentEnv_RelaysHarnessConfigRefusal(t *testing.T) {
	for _, tc := range brokerRefusals {
		t.Run(tc.name, func(t *testing.T) {
			rec := submitEnvWithFinalizeErr(t, "env-hc-fail", brokerHarnessConfigErr(tc.status, tc.code, tc.message))
			assertBrokerRefusalRelayed(t, rec, tc.status, tc.code, tc.message)
		})
	}
}

func TestSubmitAgentEnv_OtherBrokerErrorsStay502(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "500 runtime_error", err: brokerHarnessConfigErr(http.StatusInternalServerError, "runtime_error", "boom")},
		{name: "transport error", err: errors.New("dial tcp: connection refused")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := submitEnvWithFinalizeErr(t, "env-other-fail", tc.err)
			require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
		})
	}
}

// A broker 503 project_storage_unavailable is relayed with its status and
// code, but its message only when it is one of the known path-free texts. A
// broker built before those texts named the host mount path in the message;
// the hub answers with a fixed text instead, never the path.
func TestDispatchCreateErrorResponse_ProjectStorageMessageFiltered(t *testing.T) {
	for _, known := range scionrt.ProjectShareClientTexts() {
		w := httptest.NewRecorder()
		dispatchCreateErrorResponse(w, brokerHarnessConfigErr(http.StatusServiceUnavailable, "project_storage_unavailable", known), "")
		assertBrokerRefusalRelayed(t, w, http.StatusServiceUnavailable, "project_storage_unavailable", known)
	}
	old := "project storage share is not mounted on this broker (/mnt/nfs/hub-a; mount it or set nfs.auto_mount)"
	w := httptest.NewRecorder()
	dispatchCreateErrorResponse(w, brokerHarnessConfigErr(http.StatusServiceUnavailable, "project_storage_unavailable", old), "")
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "project_storage_unavailable", resp.Error.Code)
	assert.Equal(t, projectStorageRefusalFallback, resp.Error.Message)
	assert.NotContains(t, w.Body.String(), "/mnt/nfs", "an older broker's mount path must not reach the client")
}

func TestDispatchCreateErrorResponse_RelaysBrokerLayoutRefusal(t *testing.T) {
	makeLayoutErr := func(status int, code, msg string, details map[string]any) error {
		body, _ := json.Marshal(map[string]any{"error": map[string]any{
			"code":    code,
			"message": msg,
			"details": details,
		}})
		return &brokerStatusError{StatusCode: status, Body: string(body)}
	}

	known := []struct {
		name string
		code string
		msg  string
	}{
		{
			name: "private_state_permissions default",
			code: api.LaunchCodePrivateStatePermissions,
			msg:  "broker state directories are group or world writable; run scion doctor on the broker host",
		},
		{
			name: "private_state_permissions repair disabled",
			code: api.LaunchCodePrivateStatePermissions,
			msg:  "broker state directories are group or world writable; automatic repair is disabled on this hub (experiment " + experiments.BrokerLayoutRepair + "); run scion doctor on the broker host",
		},
		{
			name: "retired_project_layout default",
			code: api.LaunchCodeRetiredProjectLayout,
			msg:  "the project directory on this broker uses a retired layout; run scion doctor on the broker host",
		},
		{
			name: "retired_project_layout repair disabled",
			code: api.LaunchCodeRetiredProjectLayout,
			msg:  "the project directory on this broker uses a retired layout; automatic repair is disabled on this hub (experiment " + experiments.BrokerLayoutRepair + "); run scion doctor on the broker host",
		},
	}

	for _, tc := range known {
		t.Run(tc.name, func(t *testing.T) {
			err := makeLayoutErr(http.StatusPreconditionFailed, tc.code, tc.msg, map[string]any{
				"experiment":     experiments.BrokerLayoutRepair,
				"startAttempted": true,
				"runId":          "run-1",
				"path":           "/var/secret/host/.scion",
			})
			w := httptest.NewRecorder()
			dispatchCreateErrorResponse(w, err, "")
			require.Equal(t, http.StatusPreconditionFailed, w.Code, w.Body.String())

			var resp ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tc.code, resp.Error.Code)
			assert.Equal(t, tc.msg, resp.Error.Message)
			assert.Equal(t, map[string]any{"experiment": experiments.BrokerLayoutRepair}, resp.Error.Details)
			assert.NotContains(t, w.Body.String(), "startAttempted")
			assert.NotContains(t, w.Body.String(), "run-1")
			assert.NotContains(t, w.Body.String(), "/var/secret/host")
		})
	}

	t.Run("unknown message and unknown experiment do not leak host paths", func(t *testing.T) {
		err := makeLayoutErr(
			http.StatusPreconditionFailed,
			api.LaunchCodePrivateStatePermissions,
			"/home/scion/.scion/project-configs is mode 0775",
			map[string]any{"experiment": "/secret/exp"},
		)
		w := httptest.NewRecorder()
		dispatchCreateErrorResponse(w, err, "")
		require.Equal(t, http.StatusPreconditionFailed, w.Code, w.Body.String())

		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, api.LaunchCodePrivateStatePermissions, resp.Error.Code)
		assert.Equal(t, "broker state directories are group or world writable; run scion doctor on the broker host", resp.Error.Message)
		assert.Nil(t, resp.Error.Details)
		assert.NotContains(t, w.Body.String(), "/home/scion")
		assert.NotContains(t, w.Body.String(), "/secret/exp")
	})

	t.Run("non-412 stays 502", func(t *testing.T) {
		err := makeLayoutErr(http.StatusInternalServerError, api.LaunchCodePrivateStatePermissions, "boom", map[string]any{
			"experiment": experiments.BrokerLayoutRepair,
		})
		w := httptest.NewRecorder()
		dispatchCreateErrorResponse(w, err, "")
		require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
	})

	t.Run("lifecycle start relays 412 with experiment detail", func(t *testing.T) {
		msg := "broker state directories are group or world writable; run scion doctor on the broker host"
		disp := &skillFailDispatcher{
			startErr: makeLayoutErr(http.StatusPreconditionFailed, api.LaunchCodePrivateStatePermissions, msg, map[string]any{
				"experiment": experiments.BrokerLayoutRepair,
			}),
		}
		srv, s, project := setupCreateAgentServer(t, disp)
		agent := createLifecycleTestAgent(t, s, project, "lc-layout-412", state.PhaseStopped)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/agents/"+agent.ID+"/start", nil)
		require.Equal(t, http.StatusPreconditionFailed, rec.Code, rec.Body.String())

		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, api.LaunchCodePrivateStatePermissions, resp.Error.Code)
		assert.Equal(t, msg, resp.Error.Message)
		assert.Equal(t, map[string]any{"experiment": experiments.BrokerLayoutRepair}, resp.Error.Details)
	})
}

func TestDispatchCreateErrorResponse_SharedDirStorageMessageFixed(t *testing.T) {
	leakingErr := brokerHarnessConfigErr(
		http.StatusUnprocessableEntity,
		api.LaunchCodeSharedDirStorageUnconfigured,
		"shared dir scratchpad claim ns-secret/scion-shared-secret has no StorageClass",
	)
	w := httptest.NewRecorder()
	dispatchCreateErrorResponse(w, leakingErr, "")
	assertBrokerRefusalRelayed(t, w, http.StatusUnprocessableEntity, api.LaunchCodeSharedDirStorageUnconfigured, sharedDirUnconfiguredMessage)
	assert.NotContains(t, w.Body.String(), "ns-secret")
	assert.NotContains(t, w.Body.String(), "scion-shared-secret")

	recorded := dispatchFailureText(leakingErr)
	assert.Equal(t, api.LaunchCodeSharedDirStorageUnconfigured+": "+sharedDirUnconfiguredMessage, recorded)
	assert.NotContains(t, recorded, "ns-secret")
	assert.NotContains(t, recorded, "scion-shared-secret")
}
