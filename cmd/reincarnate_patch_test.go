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

package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubsync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for the reincarnate patch flags (ptone/scion#3302).

// setReincarnatePatchFlags sets the patch flags and restores them on cleanup.
func setReincarnatePatchFlags(t *testing.T, sa, role, model string, thinking int, auth, image string) {
	t.Helper()
	pSA, pRole, pModel, pTL, pAuth, pImage := reincarnateServiceAccount, reincarnateRole, reincarnateModel, reincarnateThinkingLevel, reincarnateHarnessAuth, reincarnateImage
	pBroker, pDryRun := reincarnateBroker, reincarnateDryRun
	t.Cleanup(func() {
		reincarnateServiceAccount, reincarnateRole, reincarnateModel, reincarnateThinkingLevel, reincarnateHarnessAuth, reincarnateImage = pSA, pRole, pModel, pTL, pAuth, pImage
		reincarnateBroker, reincarnateDryRun = pBroker, pDryRun
	})
	// thinking -1 leaves --thinking-level unset; other values are passed as
	// the flag's string form.
	tl := ""
	if thinking != -1 {
		tl = strconv.Itoa(thinking)
	}
	reincarnateServiceAccount, reincarnateRole, reincarnateModel, reincarnateThinkingLevel, reincarnateHarnessAuth, reincarnateImage = sa, role, model, tl, auth, image
}

func TestValidateReincarnatePatchFlags(t *testing.T) {
	cases := []struct {
		name    string
		role    string
		tl      int
		auth    string
		wantErr string
	}{
		{name: "unset", tl: -1},
		{name: "valid", role: "readonly", tl: 50, auth: "vertex-ai"},
		{name: "valid bedrock", role: "readonly", tl: 50, auth: "bedrock"},
		{name: "bad role", role: "admin", tl: -1, wantErr: "invalid role"},
		{name: "thinking too high", tl: 101, wantErr: "--thinking-level"},
		{name: "thinking negative", tl: -2, wantErr: "--thinking-level"},
		{name: "bad harness auth", tl: -1, auth: "oauth", wantErr: "--harness-auth"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setReincarnatePatchFlags(t, "", tc.role, "", tc.tl, tc.auth, "")
			err := validateReincarnatePatchFlags()
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
			assert.True(t, isUsageError(err), "a bad flag value is a usage error")
		})
	}
}

func TestApplyReincarnatePatchFlags(t *testing.T) {
	setReincarnatePatchFlags(t, "sa-1", "baseline", "m1", 0, "api-key", "img:v1")
	req := &hubclient.ReincarnateAgentRequest{}
	applyReincarnatePatchFlags(req)
	assert.Equal(t, "sa-1", req.ServiceAccount)
	assert.Equal(t, "baseline", req.Role)
	assert.Equal(t, "m1", req.Model)
	require.NotNil(t, req.ThinkingLevel, "thinking level 0 is a value, not unset")
	assert.Equal(t, 0, *req.ThinkingLevel)
	assert.Equal(t, "api-key", req.HarnessAuth)
	assert.Equal(t, "img:v1", req.Image)
	assert.Equal(t, []string{"serviceAccount", "role", "image", "model", "thinkingLevel", "harnessAuth"}, requestedPatchFields(req))

	setReincarnatePatchFlags(t, "", "", "", -1, "", "")
	req = &hubclient.ReincarnateAgentRequest{}
	applyReincarnatePatchFlags(req)
	assert.Nil(t, req.ThinkingLevel)
	assert.Empty(t, requestedPatchFields(req))
}

// patchHub is a fake hub reincarnate endpoint that records each request and
// answers with the given plan.patched list.
type patchHub struct {
	mu       sync.Mutex
	requests []hubclient.ReincarnateAgentRequest
	patched  []string
	// realPatched, when set, is the answer to a non-dry-run request
	// (a skewed hub: the probe and the real request reach different
	// versions).
	realPatched *[]string
}

func (h *patchHub) serve(t *testing.T) *HubContext {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/reincarnate") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var req hubclient.ReincarnateAgentRequest
		_ = json.Unmarshal(body, &req)
		h.mu.Lock()
		h.requests = append(h.requests, req)
		h.mu.Unlock()
		state, code := "planned", http.StatusOK
		if !req.DryRun {
			state, code = "pending", http.StatusAccepted
		}
		patched := h.patched
		if !req.DryRun && h.realPatched != nil {
			patched = *h.realPatched
		}
		resp := hubclient.ReincarnateAgentResponse{AgentID: "agent-1", Generation: 2, State: state,
			Plan: hubclient.ReincarnationPlan{Patched: patched}}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	return &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}
}

// TestReincarnatePatch_OldHubIgnoringPatch_NoRealRequest: a hub that
// predates the patch fields ignores --role. The CLI checks the plan with a
// dry run first and never sends the real request.
func TestReincarnatePatch_OldHubIgnoringPatch_NoRealRequest(t *testing.T) {
	hub := &patchHub{} // answers with no plan.patched
	hubCtx := hub.serve(t)
	setReincarnatePatchFlags(t, "", "readonly", "", -1, "", "")
	reincarnateBroker, reincarnateDryRun = "", false

	err := reincarnateAgentViaHub(hubCtx, "agent-1", "handoff", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support reincarnate patch flags")
	require.Len(t, hub.requests, 1)
	assert.True(t, hub.requests[0].DryRun, "only the dry-run probe may reach the hub")
	assert.Equal(t, "readonly", hub.requests[0].Role)
}

// TestReincarnatePatch_SupportingHub: the probe passes, then the real
// request carries the patch.
func TestReincarnatePatch_SupportingHub(t *testing.T) {
	hub := &patchHub{patched: []string{"role", "thinkingLevel"}}
	hubCtx := hub.serve(t)
	setReincarnatePatchFlags(t, "", "readonly", "", 30, "", "")
	reincarnateBroker, reincarnateDryRun = "", false

	require.NoError(t, reincarnateAgentViaHub(hubCtx, "agent-1", "handoff", false))
	require.Len(t, hub.requests, 2)
	assert.True(t, hub.requests[0].DryRun)
	real := hub.requests[1]
	assert.False(t, real.DryRun)
	assert.Equal(t, "readonly", real.Role)
	require.NotNil(t, real.ThinkingLevel)
	assert.Equal(t, 30, *real.ThinkingLevel)
	assert.Equal(t, "handoff", real.Handoff)
}

// TestReincarnatePatch_DryRunOnOldHubFails: a dry run whose plan lacks the
// patch is reported, not shown as if patched.
func TestReincarnatePatch_DryRunOnOldHubFails(t *testing.T) {
	hub := &patchHub{}
	hubCtx := hub.serve(t)
	setReincarnatePatchFlags(t, "sa-1", "", "", -1, "", "")
	reincarnateBroker, reincarnateDryRun = "", true

	err := reincarnateAgentViaHub(hubCtx, "agent-1", "", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support reincarnate patch flags")
	require.Len(t, hub.requests, 1)
}

// TestReincarnatePatch_NoFlagsSingleRequest: without patch flags there is
// no probe; behaviour is unchanged.
func TestReincarnatePatch_NoFlagsSingleRequest(t *testing.T) {
	hub := &patchHub{}
	hubCtx := hub.serve(t)
	setReincarnatePatchFlags(t, "", "", "", -1, "", "")
	reincarnateBroker, reincarnateDryRun = "", false

	require.NoError(t, reincarnateAgentViaHub(hubCtx, "agent-1", "handoff", false))
	require.Len(t, hub.requests, 1)
	assert.False(t, hub.requests[0].DryRun)
}

// TestReincarnatePatch_CombinesWithBroker: patch flags pass through with
// --broker --dry-run.
func TestReincarnatePatch_CombinesWithBroker(t *testing.T) {
	hub := &patchHub{patched: []string{"model"}}
	hubCtx := hub.serve(t)
	setReincarnatePatchFlags(t, "", "", "m2", -1, "", "")
	reincarnateBroker, reincarnateDryRun = "b2", true

	// The fake hub omits targetBrokerId, so the move check fails after the
	// request; what matters is the request carried both.
	_ = reincarnateAgentViaHub(hubCtx, "agent-1", "", false)
	require.Len(t, hub.requests, 1)
	assert.Equal(t, "b2", hub.requests[0].TargetBroker)
	assert.Equal(t, "m2", hub.requests[0].Model)
}

// TestReincarnatePatch_PartialPatchedAnswer_NoRealRequest: a hub that
// applies only some of the requested fields is refused per field.
func TestReincarnatePatch_PartialPatchedAnswer_NoRealRequest(t *testing.T) {
	hub := &patchHub{patched: []string{"role"}}
	hubCtx := hub.serve(t)
	setReincarnatePatchFlags(t, "", "readonly", "", 30, "", "")
	reincarnateBroker, reincarnateDryRun = "", false

	err := reincarnateAgentViaHub(hubCtx, "agent-1", "handoff", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not support reincarnate patch flags")
	require.Len(t, hub.requests, 1)
	assert.True(t, hub.requests[0].DryRun, "only the dry-run probe may reach the hub")
}

// TestReincarnatePatch_SkewedHubAfter202_SaysStartedWithoutPatch: when the
// probe passes but the real request reaches a hub that ignores the patch,
// the error says the reincarnation started without it.
func TestReincarnatePatch_SkewedHubAfter202_SaysStartedWithoutPatch(t *testing.T) {
	none := []string{}
	hub := &patchHub{patched: []string{"role"}, realPatched: &none}
	hubCtx := hub.serve(t)
	setReincarnatePatchFlags(t, "", "readonly", "", -1, "", "")
	reincarnateBroker, reincarnateDryRun = "", false

	err := reincarnateAgentViaHub(hubCtx, "agent-1", "handoff", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "started without the requested changes (role)")
	require.Len(t, hub.requests, 2)
}

// forbiddenPatchHub answers every request with the hub's D4 refusal.
func forbiddenPatchHub(t *testing.T, cred hubsync.CredentialKind) (*HubContext, *int) {
	t.Helper()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"forbidden","message":"Reincarnate patch flags need permission to update the agent (agent.update) in addition to lifecycle; a user access token also needs the agent:update scope"}}`))
	}))
	t.Cleanup(srv.Close)
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	return &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1", CredentialKind: cred}, &calls
}

// TestReincarnatePatch_ForbiddenPatchExplainsUAT: with a UAT
// (SCION_HUB_TOKEN) credential, the hub's D4 refusal becomes a plain error
// naming the UAT limitation, and no real request follows the refused probe.
func TestReincarnatePatch_ForbiddenPatchExplainsUAT(t *testing.T) {
	hubCtx, calls := forbiddenPatchHub(t, hubsync.CredentialKindHubToken)
	setReincarnatePatchFlags(t, "", "", "m1", -1, "", "")
	reincarnateBroker, reincarnateDryRun = "", false

	err := reincarnateAgentViaHub(hubCtx, "agent-1", "handoff", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "A user access token (UAT) needs the agent:update scope to use patch flags")
	assert.Contains(t, err.Error(), "scion hub auth login")
	assert.Equal(t, 1, *calls, "the refused probe is the only request")
}

// TestReincarnatePatch_ForbiddenPatchSessionNeedsUpdate: a signed-in
// session (or any non-UAT credential) lacking agent.update is told it needs
// that permission, not to sign in again.
func TestReincarnatePatch_ForbiddenPatchSessionNeedsUpdate(t *testing.T) {
	for _, cred := range []hubsync.CredentialKind{hubsync.CredentialKindOAuth, hubsync.CredentialKindDevAuto, hubsync.CredentialKindUnknown} {
		t.Run(string(cred), func(t *testing.T) {
			hubCtx, calls := forbiddenPatchHub(t, cred)
			setReincarnatePatchFlags(t, "", "readonly", "", -1, "", "")
			reincarnateBroker, reincarnateDryRun = "", true

			err := reincarnateAgentViaHub(hubCtx, "agent-1", "", false)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "grant you agent.update on this agent")
			assert.NotContains(t, err.Error(), "A user access token (UAT) needs the agent:update scope to use patch flags")
			assert.NotContains(t, err.Error(), "scion hub auth login")
			assert.Equal(t, 1, *calls)
		})
	}

	// A 403 without patch flags is not rewritten.
	assert.Nil(t, patchNeedsUpdateError(fmt.Errorf("x"), nil, hubsync.CredentialKindOAuth))
}

// TestReincarnate_ConflictKeepsHubReason: the hub answers 409 for several
// reasons. The CLI keeps the hub's reason and does not claim that a
// reincarnation is pending when the hub said a start is in progress.
func TestReincarnate_ConflictKeepsHubReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"conflict","message":"a start is in progress for this agent; retry once it completes"}}`))
	}))
	t.Cleanup(srv.Close)
	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}
	setReincarnatePatchFlags(t, "", "", "", -1, "", "")
	reincarnateBroker, reincarnateDryRun = "", false

	err = reincarnateAgentViaHub(hubCtx, "agent-1", "handoff", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot reincarnate 'agent-1' now")
	assert.Contains(t, err.Error(), "a start is in progress for this agent")
	assert.NotContains(t, err.Error(), "already pending")
}

func TestFprintReincarnationPlan_PendingAppliedAndSkipped(t *testing.T) {
	plan := hubclient.ReincarnationPlan{
		Template:       hubclient.FieldChange{Old: "default", New: "default"},
		Image:          hubclient.FieldChange{Old: "img:v1", New: "img:v1"},
		HarnessCfg:     hubclient.FieldChange{Old: "h1", New: "h1"},
		Model:          hubclient.FieldChange{Old: "m1", New: "m1"},
		Branch:         "main",
		ServiceAccount: &hubclient.FieldChange{Old: "block", New: "worker@proj.iam.gserviceaccount.com"},
		PendingApplied: []string{"config.system_prompt", "gcp_identity"},
		PendingSkipped: []hubclient.PendingSkippedEdit{
			{Key: "agentRole", Reason: "self-reincarnation cannot apply held role or GCP identity edits"},
		},
	}

	var out, errOut strings.Builder
	fprintReincarnationPlan(&out, &errOut, plan)
	got := out.String()
	assert.Contains(t, got, "  Pending edits: config.system_prompt, gcp_identity\n")
	assert.Contains(t, got, "  Pending skipped:\n    - agentRole: self-reincarnation cannot apply held role or GCP identity edits\n")

	// JSON round-trip preserves pendingApplied and pendingSkipped.
	raw, err := json.Marshal(plan)
	require.NoError(t, err)
	var decoded hubclient.ReincarnationPlan
	require.NoError(t, json.Unmarshal(raw, &decoded))
	assert.Equal(t, plan.PendingApplied, decoded.PendingApplied)
	assert.Equal(t, plan.PendingSkipped, decoded.PendingSkipped)
}
