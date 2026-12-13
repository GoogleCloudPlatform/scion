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

// Frozen group F (dispatch half) Hub tests of the flat Runtime Broker
// contract (.design/flat-runtime-brokers-contract.md section 15). They were
// written in full in P1.1; P1.2 (ptone/scion#3268) wired flat dispatch and
// changed only the bodies of the named F-arrange helpers
// (registerEmbeddedFlatForTest). Fields that P1.1 does not add to request
// structs (expectedRuntimeTargetId on the Hub create request and on the
// Runtime Broker request) are sent and asserted as raw JSON.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokeridentity"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// --- fixture -------------------------------------------------------------

// jsonField marshals v and returns the top-level field key ("" if absent).
func jsonField(t *testing.T, v interface{}, key string) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(b, &m))
	s, _ := m[key].(string)
	return s
}

// countingTokenGen counts agent credential mints: a mint is a
// SignAgentToken call (AuthorizeAgentToken only computes the grant and has
// no side effects).
type countingTokenGen struct {
	inner AgentTokenGenerator
	mints int
}

func (c *countingTokenGen) AuthorizeAgentToken(ctx context.Context, agent *store.Agent) (AgentTokenGrant, error) {
	return c.inner.AuthorizeAgentToken(ctx, agent)
}

func (c *countingTokenGen) SignAgentToken(grant AgentTokenGrant, runID string) (string, *store.AgentCredential, error) {
	c.mints++
	return c.inner.SignAgentToken(grant, runID)
}

// racingPinStore lands a competing first placement just before the handler's
// own SetAgentPinnedRuntimeTarget, so the handler loses the compare-and-set.
type racingPinStore struct {
	store.Store
	fault     *storeFaultSwitch
	competing store.PinnedPlacement
	raced     bool
}

func (r *racingPinStore) SetAgentPinnedRuntimeTarget(ctx context.Context, agentID string, expected, next store.PinnedPlacement) (*store.Agent, error) {
	if !r.fault.Active() {
		return r.Store.SetAgentPinnedRuntimeTarget(ctx, agentID, expected, next)
	}
	if !r.raced {
		r.raced = true
		if _, err := r.Store.SetAgentPinnedRuntimeTarget(ctx, agentID, expected, r.competing); err != nil {
			return nil, err
		}
	}
	return r.Store.SetAgentPinnedRuntimeTarget(ctx, agentID, expected, next)
}

// slogRecords captures records written through slog's default logger for the
// rest of the test.
type slogRecords struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *slogRecords) Enabled(context.Context, slog.Level) bool { return true }
func (h *slogRecords) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, r.Clone())
	return nil
}
func (h *slogRecords) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *slogRecords) WithGroup(string) slog.Handler      { return h }

func (h *slogRecords) messages() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.recs))
	for _, r := range h.recs {
		out = append(out, r.Message)
	}
	return out
}

func captureFlatSlog(t *testing.T) *slogRecords {
	t.Helper()
	h := &slogRecords{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return h
}

// flatOwnerUser is a project owner, admitted to project update and agent
// create. Dispatch admission on the non-auto-provide flat row comes only from
// canDispatchToBroker, which admits that row's creator; this user is not its
// creator.
func flatOwnerUser(t *testing.T, s store.Store, projectID, name string) *store.User {
	t.Helper()
	u := &store.User{ID: tid(name), Email: name + "@example.com", DisplayName: name, Role: store.UserRoleMember, Status: "active", Created: time.Now()}
	require.NoError(t, s.CreateUser(context.Background(), u))
	createTestUserWithProjectRole(t, s, u.ID, u.Email, projectID, store.ProjectRoleOwner)
	return u
}

// --- create ----------------------------------------------------------------

func TestFlatCreate_ExpectedTargetMismatchRejectedBeforeSideEffects(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	// The flat row is not linked, so a successful create would also have to
	// link it: the refusal must come before any link.
	rec := f.create(t, map[string]interface{}{
		"name": "mismatch", "runtimeBrokerId": f.flat.ID, "task": "t",
		"expectedRuntimeTargetId": "some-other-target",
	})
	// Unlinked flat rows are answered by the resolver first (422, nothing
	// written); then link it so the mismatch itself is exercised.
	requireAPIError(t, rec, http.StatusUnprocessableEntity, ErrCodeRuntimeBrokerNotLinked)
	f.noAgentWritten(t, "mismatch")
	require.NoError(t, f.s.AddProjectProvider(context.Background(), &store.ProjectProvider{ProjectID: f.project.ID, BrokerID: f.flat.ID, BrokerName: f.flat.Name, Status: store.BrokerStatusOnline}))
	before := f.providerIDs(t, f.project.ID)
	reservationsBefore := brokerReservationCount(t, f.s, f.flat.ID)
	rec = f.create(t, map[string]interface{}{
		"name": "mismatch", "runtimeBrokerId": f.flat.ID, "task": "t",
		"expectedRuntimeTargetId": "some-other-target",
	})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetMismatch)
	assert.Equal(t, f.flat.ID, d["runtimeBrokerId"])
	assert.Equal(t, "some-other-target", d["expectedRuntimeTargetId"])
	assert.Equal(t, f.flat.RuntimeTarget.ID, d["actualRuntimeTargetId"])
	requireNoStartMarkers(t, d)
	f.noAgentWritten(t, "mismatch")
	assert.ElementsMatch(t, before, f.providerIDs(t, f.project.ID), "no provider link may be written")
	assert.Equal(t, f.legacy.ID, f.projectDefault(t, f.project.ID), "the project default must not change")
	assert.Equal(t, reservationsBefore, brokerReservationCount(t, f.s, f.flat.ID), "no quota reservation")
}

func TestFlatCreate_ExpectedTargetTowardLegacyBrokerRejected(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	rec := f.create(t, map[string]interface{}{
		"name": "toward-legacy", "runtimeBrokerId": f.legacy.ID, "task": "t",
		"expectedRuntimeTargetId": f.flat.RuntimeTarget.ID,
	})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetMismatch)
	assert.Equal(t, "", d["actualRuntimeTargetId"], "a legacy row has no runtime target")
	f.noAgentWritten(t, "toward-legacy")

	// Experiment off: the same request gets 412 experiment_disabled.
	setFlatExperiment(t, f.srv, false)
	rec = f.create(t, map[string]interface{}{
		"name": "toward-legacy-off", "runtimeBrokerId": f.legacy.ID, "task": "t",
		"expectedRuntimeTargetId": f.flat.RuntimeTarget.ID,
	})
	requireAPIError(t, rec, http.StatusPreconditionFailed, ErrCodeExperimentDisabled)
	f.noAgentWritten(t, "toward-legacy-off")
}

func TestFlatCreate_CheckPrecedence(t *testing.T) {
	ctx := context.Background()
	t.Run("new create: empty-per-agent capability 412 before experiment_disabled", func(t *testing.T) {
		f := newFlatHubFixture(t, flatHubOpts{experimentOn: false, linkFlat: true})
		f.project.Labels = map[string]string{store.LabelWorkspaceMode: string(store.SharingModeEmptyPerAgent)}
		require.NoError(t, f.s.UpdateProject(ctx, f.project))
		rec := f.create(t, map[string]interface{}{"name": "p1", "runtimeBrokerId": f.flat.ID, "task": "t",
			"profile": "local", "expectedRuntimeTargetId": "other"})
		requireAPIError(t, rec, http.StatusPreconditionFailed, ErrCodeUnsupportedCapability)
		// With the capability present, the flat refusal is experiment_disabled.
		f.flat.Capabilities.EmptyPerAgentWorkspace = true
		require.NoError(t, f.s.UpdateRuntimeBroker(ctx, f.flat))
		rec = f.create(t, map[string]interface{}{"name": "p1", "runtimeBrokerId": f.flat.ID, "task": "t",
			"profile": "local", "expectedRuntimeTargetId": "other"})
		requireAPIError(t, rec, http.StatusPreconditionFailed, ErrCodeExperimentDisabled)
		f.noAgentWritten(t, "p1")
	})
	t.Run("new create: experiment, then target, then profile", func(t *testing.T) {
		f := newFlatHubFixture(t, flatHubOpts{experimentOn: false, linkFlat: true})
		body := map[string]interface{}{"name": "p2", "runtimeBrokerId": f.flat.ID, "task": "t",
			"profile": "local", "expectedRuntimeTargetId": "other"}
		requireAPIError(t, f.create(t, body), http.StatusPreconditionFailed, ErrCodeExperimentDisabled)
		setFlatExperiment(t, f.srv, true)
		requireAPIError(t, f.create(t, body), http.StatusConflict, ErrCodeRuntimeTargetMismatch)
		delete(body, "expectedRuntimeTargetId")
		requireAPIError(t, f.create(t, body), http.StatusUnprocessableEntity, ErrCodeRuntimeProfileUnsupported)
		f.noAgentWritten(t, "p2")
	})
	t.Run("lifecycle branch: stale pin, then client target, then profile", func(t *testing.T) {
		f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
		// "resume": true resumes a stopped agent in place (the lifecycle
		// branch of section 9 step 4).
		f.stalePinnedAgent(t, "stale-p", string(state.PhaseStopped))
		body := map[string]interface{}{"name": "stale-p", "task": "t", "resume": true, "profile": "local", "expectedRuntimeTargetId": "other"}
		requireAPIError(t, f.create(t, body), http.StatusConflict, ErrCodeRuntimeTargetPinStale)

		f.pinnedAgent(t, "pinned-p", string(state.PhaseStopped))
		body = map[string]interface{}{"name": "pinned-p", "task": "t", "resume": true, "profile": "local", "expectedRuntimeTargetId": "other"}
		requireAPIError(t, f.create(t, body), http.StatusConflict, ErrCodeRuntimeTargetMismatch)
		delete(body, "expectedRuntimeTargetId")
		requireAPIError(t, f.create(t, body), http.StatusUnprocessableEntity, ErrCodeRuntimeProfileUnsupported)
		assert.False(t, f.client.startCalled)
	})
}

func TestFlatCreate_ExplicitProfileRejected(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	rec := f.create(t, map[string]interface{}{"name": "with-profile", "runtimeBrokerId": f.flat.ID, "task": "t", "profile": "local"})
	d := requireAPIError(t, rec, http.StatusUnprocessableEntity, ErrCodeRuntimeProfileUnsupported)
	assert.Equal(t, f.flat.ID, d["runtimeBrokerId"])
	assert.Equal(t, "local", d["profile"])
	f.noAgentWritten(t, "with-profile")
}

func TestFlatCreate_DefaultProfileNotAppliedWithWarning(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	setProjectAnnotations(t, f.s, f.project, map[string]string{projectSettingActiveProfile: "local"})
	rec := f.create(t, map[string]interface{}{"name": "default-profile", "runtimeBrokerId": f.flat.ID, "task": "t"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var resp CreateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))

	a := f.agentBySlug(t, "default-profile")
	require.NotNil(t, a)
	require.NotNil(t, a.AppliedConfig)
	assert.Empty(t, a.AppliedConfig.Profile, "a project default profile is not applied to a flat target")
	if a.AppliedConfig.CreateInputs != nil {
		assert.Empty(t, a.AppliedConfig.CreateInputs.Profile)
	}
	require.True(t, f.client.createCalled)
	require.NotNil(t, f.client.lastCreateReq.Config)
	assert.Empty(t, f.client.lastCreateReq.Config.Profile, "no profile is sent to a flat Runtime Broker")
	found := false
	for _, w := range resp.Warnings {
		if strings.Contains(w, `default Runtime Broker Profile "local" was not applied`) {
			found = true
		}
	}
	assert.True(t, found, "a dispatch warning must report the dropped default profile, got %v", resp.Warnings)
}

func TestFlatCreate_PassthroughGateUsesTargetType(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	f.srv.SetEmbeddedBrokerID(f.flat.ID)
	allowed, pinnedProfile := f.srv.hubDefaultPassthroughAllowed(context.Background(), f.flat.ID, f.project.ID, "agent", "")
	assert.True(t, allowed, "a docker flat target is a local container runtime: the gate evaluates RuntimeTarget.Type")
	assert.Empty(t, pinnedProfile, "no profile is pinned for a flat target")

	// A non-local target type is denied by the same gate.
	k8s := &store.RuntimeBroker{ID: tid("flat-k8s-" + t.Name()), Name: "flat-k8s", Slug: "flat-k8s", Status: store.BrokerStatusOnline,
		Endpoint: "http://k8s.invalid", RuntimeTarget: &api.RuntimeTargetDescriptor{ID: tid("flat-k8s-target-" + t.Name()), Type: "kubernetes"}}
	require.NoError(t, f.s.CreateRuntimeBroker(context.Background(), k8s))
	f.srv.SetEmbeddedBrokerID(k8s.ID)
	allowed, pinnedProfile = f.srv.hubDefaultPassthroughAllowed(context.Background(), k8s.ID, f.project.ID, "agent", "")
	assert.False(t, allowed, "a kubernetes target is not a local container runtime")
	assert.Empty(t, pinnedProfile)

	// A cloudrun target is denied too: the gate stays limited to the docker
	// and podman runtime types (amendment P5-CR, E-10).
	cr := &store.RuntimeBroker{ID: tid("flat-cr-" + t.Name()), Name: "flat-cr", Slug: "flat-cr", Status: store.BrokerStatusOnline,
		Endpoint: "http://cr.invalid", RuntimeTarget: &api.RuntimeTargetDescriptor{ID: tid("flat-cr-target-" + t.Name()), Type: "cloudrun"}}
	require.NoError(t, f.s.CreateRuntimeBroker(context.Background(), cr))
	f.srv.SetEmbeddedBrokerID(cr.ID)
	allowed, pinnedProfile = f.srv.hubDefaultPassthroughAllowed(context.Background(), cr.ID, f.project.ID, "agent", "")
	assert.False(t, allowed, "a cloudrun target is not a local container runtime")
	assert.Empty(t, pinnedProfile)
}

func TestFlatCreate_PinsPlacementAndSendsExpectedTarget(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	rec := f.create(t, map[string]interface{}{"name": "pinned", "runtimeBrokerId": f.flat.ID, "task": "t"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	a := f.agentBySlug(t, "pinned")
	require.NotNil(t, a)
	assert.Equal(t, f.flat.ID, a.RuntimeBrokerID)
	assert.Equal(t, f.flat.ID, a.PinnedRuntimeBrokerID)
	assert.Equal(t, f.flat.RuntimeTarget.ID, a.PinnedRuntimeTargetID)
	assert.Equal(t, "docker", a.PinnedRuntimeTargetType)
	require.True(t, f.client.createCalled)
	assert.Equal(t, f.flat.ID, f.client.lastBrokerID)
	assert.Equal(t, f.flat.RuntimeTarget.ID, jsonField(t, f.client.lastCreateReq, "expectedRuntimeTargetId"))
}

func TestFlatCreate_ExperimentOffRejected(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: false, linkFlat: true})
	rec := f.create(t, map[string]interface{}{"name": "off", "runtimeBrokerId": f.flat.ID, "task": "t"})
	d := requireAPIError(t, rec, http.StatusPreconditionFailed, ErrCodeExperimentDisabled)
	assert.Equal(t, experiments.FlatRuntimeBrokers, d["experiment"])
	f.noAgentWritten(t, "off")
}

func TestFlatCreate_ExperimentOffExistingPinnedAgentLifecycleWorks(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: false, linkFlat: true})
	a := f.pinnedAgent(t, "resume-me", string(state.PhaseStopped))
	// No runtimeBrokerId: the resolved default (legacy) differs from the
	// agent's Runtime Broker; create-on-existing with resume resumes it in
	// place on its own Runtime Broker.
	rec := f.create(t, map[string]interface{}{"name": "resume-me", "task": "t", "resume": true})
	require.Truef(t, rec.Code == http.StatusOK || rec.Code == http.StatusCreated, "resume must work with the experiment off: %d %s", rec.Code, rec.Body.String())
	require.True(t, f.client.startCalled)
	assert.Equal(t, f.flat.ID, f.client.lastBrokerID, "dispatched to the agent's own Runtime Broker")
	assert.Equal(t, f.flat.RuntimeTarget.ID, startExtrasWireKey(f.client.lastStartExtras, "expectedRuntimeTargetId"),
		"the expected target is sent whatever the experiment state")

	// Stop it again and resume with a matching client-supplied target.
	got, err := f.s.GetAgent(context.Background(), a.ID)
	require.NoError(t, err)
	got.Phase = string(state.PhaseStopped)
	require.NoError(t, f.s.UpdateAgent(context.Background(), got))
	require.NoError(t, f.s.UpdateAgentStatus(context.Background(), got.ID, store.AgentStatusUpdate{Phase: string(state.PhaseStopped)}))
	f.client.startCalled = false
	rec = f.create(t, map[string]interface{}{"name": "resume-me", "task": "t", "resume": true, "expectedRuntimeTargetId": f.flat.RuntimeTarget.ID})
	require.Truef(t, rec.Code == http.StatusOK || rec.Code == http.StatusCreated, "matching target accepted with the experiment off: %d %s", rec.Code, rec.Body.String())
	assert.True(t, f.client.startCalled)
	assert.Equal(t, f.flat.RuntimeTarget.ID, startExtrasWireKey(f.client.lastStartExtras, "expectedRuntimeTargetId"))
}

func TestFlatCreate_ExistingAgentChecksUseAgentBrokerNotResolved(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	f.pinnedAgent(t, "existing", string(state.PhaseStopped))
	// The request names the legacy row explicitly, but a resumed existing
	// agent is checked against its own Runtime Broker and pin: a mismatching
	// expected target is refused with the pin as the actual target (not the
	// resolved legacy row's empty one), before anything is dispatched.
	rec := f.create(t, map[string]interface{}{"name": "existing", "runtimeBrokerId": f.legacy.ID, "task": "t", "resume": true,
		"expectedRuntimeTargetId": "other"})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetMismatch)
	assert.Equal(t, f.flat.ID, d["runtimeBrokerId"])
	assert.Equal(t, f.flat.RuntimeTarget.ID, d["actualRuntimeTargetId"])
	assert.False(t, f.client.startCalled)

	// A matching expected target passes; the start goes to the agent's own
	// Runtime Broker with the pinned target.
	rec = f.create(t, map[string]interface{}{"name": "existing", "runtimeBrokerId": f.legacy.ID, "task": "t", "resume": true,
		"expectedRuntimeTargetId": f.flat.RuntimeTarget.ID})
	require.Truef(t, rec.Code == http.StatusOK || rec.Code == http.StatusCreated, "%d %s", rec.Code, rec.Body.String())
	assert.Equal(t, f.flat.ID, f.client.lastBrokerID)
	assert.Equal(t, f.flat.RuntimeTarget.ID, startExtrasWireKey(f.client.lastStartExtras, "expectedRuntimeTargetId"))
}

func TestFlatCreate_DeleteAndRecreateChecksBeforeDelete(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: false, linkFlat: true})
	// A legacy agent still provisioning, re-created with gatherEnv: the
	// env-gather re-provisioning branch deletes and re-creates it. Re-creating
	// it on the flat row is a new create, refused (experiment off) before the
	// delete.
	old := f.unpinnedAgentOn(t, "recreate-me", f.legacy.ID, string(state.PhaseProvisioning))
	rec := f.create(t, map[string]interface{}{"name": "recreate-me", "runtimeBrokerId": f.flat.ID, "task": "t", "gatherEnv": true})
	requireAPIError(t, rec, http.StatusPreconditionFailed, ErrCodeExperimentDisabled)
	still, err := f.s.GetAgent(context.Background(), old.ID)
	require.NoError(t, err, "the existing agent row must not be deleted")
	assert.Equal(t, f.legacy.ID, still.RuntimeBrokerID)
	assert.Equal(t, string(state.PhaseProvisioning), still.Phase)
	assert.False(t, f.client.deleteCalled, "no delete is dispatched")
	assert.False(t, f.client.createCalled)
}

func TestFlatCreate_ExistingAgentWithoutBrokerTreatedAsNewCreate(t *testing.T) {
	ctx := context.Background()
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true,
		storeWrap: func(inner store.Store, fault *storeFaultSwitch) store.Store {
			return &racingPinStore{Store: inner, fault: fault}
		}})

	// The new-create checks run: with the experiment off the first placement
	// is refused and nothing is pinned or dispatched.
	off := f.unpinnedAgentOn(t, "no-broker-off", "", string(state.PhaseCreated))
	setFlatExperiment(t, f.srv, false)
	rec := f.create(t, map[string]interface{}{"name": "no-broker-off", "runtimeBrokerId": f.flat.ID, "task": "t"})
	requireAPIError(t, rec, http.StatusPreconditionFailed, ErrCodeExperimentDisabled)
	gotOff, err := f.s.GetAgent(ctx, off.ID)
	require.NoError(t, err)
	assert.False(t, gotOff.IsPinned())
	assert.Equal(t, "", gotOff.RuntimeBrokerID)
	assert.False(t, f.client.startCalled)
	setFlatExperiment(t, f.srv, true)

	// Success: pinned with runtime_broker_id in one state_version-bumping
	// write before the start dispatch, which carries the expected target.
	a := f.unpinnedAgentOn(t, "no-broker", "", string(state.PhaseCreated))
	before := a.StateVersion
	rec = f.create(t, map[string]interface{}{"name": "no-broker", "runtimeBrokerId": f.flat.ID, "task": "t"})
	require.Truef(t, rec.Code == http.StatusOK || rec.Code == http.StatusCreated, "%d %s", rec.Code, rec.Body.String())
	got, err := f.s.GetAgent(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, f.flat.ID, got.RuntimeBrokerID)
	assert.True(t, got.PinValid(), "pinned together with runtime_broker_id")
	assert.Greater(t, got.StateVersion, before)
	assert.Equal(t, f.flat.RuntimeTarget.ID, startExtrasWireKey(f.client.lastStartExtras, "expectedRuntimeTargetId"))
	assert.NotEqual(t, string(state.PhaseCreated), got.Phase, "the post-dispatch update landed without a version conflict")

	// A failed start leaves the first placement persisted.
	b := f.unpinnedAgentOn(t, "no-broker-fail", "", string(state.PhaseCreated))
	f.client.returnErr = &brokerStatusError{StatusCode: http.StatusInternalServerError, Body: `{"error":{"code":"runtime_error","message":"boom"}}`}
	_ = f.create(t, map[string]interface{}{"name": "no-broker-fail", "runtimeBrokerId": f.flat.ID, "task": "t"})
	gotB, err := f.s.GetAgent(ctx, b.ID)
	require.NoError(t, err)
	assert.True(t, gotB.PinValid(), "the first placement stays persisted when the start fails")
	f.client.returnErr = nil

	// A concurrent placement lands between the handler's read and its
	// compare-and-set: the handler answers 409 conflict before any dispatch.
	other := &store.RuntimeBroker{ID: tid("racing-flat-" + t.Name()), Name: "racing-flat", Slug: "racing-flat", Status: store.BrokerStatusOnline,
		Endpoint: "http://racing.invalid", RuntimeTarget: &api.RuntimeTargetDescriptor{ID: tid("racing-target-" + t.Name()), Type: "docker"}}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, other))
	c := f.unpinnedAgentOn(t, "no-broker-race", "", string(state.PhaseCreated))
	racing := f.storeWrapper.(*racingPinStore)
	racing.competing = store.PinnedPlacement{RuntimeBrokerID: other.ID, RuntimeTargetID: other.RuntimeTarget.ID, RuntimeTargetType: "docker"}
	f.storeFault.Arm()
	f.client.startCalled = false
	rec = f.create(t, map[string]interface{}{"name": "no-broker-race", "runtimeBrokerId": f.flat.ID, "task": "t"})
	requireAPIError(t, rec, http.StatusConflict, ErrCodeConflict)
	assert.False(t, f.client.startCalled, "nothing is dispatched after a lost placement")
	gotC, err := f.s.GetAgent(ctx, c.ID)
	require.NoError(t, err)
	assert.Equal(t, other.ID, gotC.RuntimeBrokerID, "the concurrent placement stands")
}

func TestFlatCreate_LifecycleClientExpectedTargetComparedWithPin(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	f.pinnedAgent(t, "pinned-life", string(state.PhaseStopped))
	rec := f.create(t, map[string]interface{}{"name": "pinned-life", "task": "t", "resume": true, "expectedRuntimeTargetId": "other"})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetMismatch)
	assert.Equal(t, f.flat.RuntimeTarget.ID, d["actualRuntimeTargetId"])

	// An unpinned agent on a legacy row mismatches with an empty actual.
	f.unpinnedAgentOn(t, "legacy-life", f.legacy.ID, string(state.PhaseStopped))
	rec = f.create(t, map[string]interface{}{"name": "legacy-life", "task": "t", "resume": true, "expectedRuntimeTargetId": "other"})
	d = requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetMismatch)
	assert.Equal(t, "", d["actualRuntimeTargetId"])
	assert.False(t, f.client.startCalled)
}

func TestFlatCreate_RuntimeBrokerRejectionRelayed(t *testing.T) {
	cases := []struct {
		status  int
		code    string
		details string
		keys    []string
	}{
		{http.StatusConflict, ErrCodeRuntimeTargetMismatch, `"expectedRuntimeTargetId":"x","actualRuntimeTargetId":"y"`,
			[]string{"runtimeBrokerId", "expectedRuntimeTargetId", "actualRuntimeTargetId"}},
		{http.StatusUnprocessableEntity, ErrCodeRuntimeProfileUnsupported, `"profile":"local"`,
			[]string{"runtimeBrokerId", "profile"}},
		{http.StatusPreconditionFailed, ErrCodeRuntimeTargetRequired, ``,
			[]string{"runtimeBrokerId"}},
	}
	for _, c := range cases {
		t.Run(c.code, func(t *testing.T) {
			f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
			extra := ""
			if c.details != "" {
				extra = "," + c.details
			}
			// The Runtime Broker envelope carries start markers, which the
			// Hub public envelope strips.
			f.client.returnErr = &brokerStatusError{StatusCode: c.status, Body: fmt.Sprintf(
				`{"error":{"code":%q,"message":"refused","details":{"runtimeBrokerId":%q%s,"startAttempted":true,"runId":"run-1"}}}`, c.code, f.flat.ID, extra)}
			rec := f.create(t, map[string]interface{}{"name": "relayed", "runtimeBrokerId": f.flat.ID, "task": "t"})
			d := requireAPIError(t, rec, c.status, c.code)
			for _, k := range c.keys {
				assert.Contains(t, d, k, "frozen details key %q", k)
			}
			assert.Equal(t, f.flat.ID, d["runtimeBrokerId"])
			requireNoStartMarkers(t, d)
			assert.Nil(t, f.agentBySlug(t, "relayed"), "the create is rolled back")
		})
	}
}

func TestFlatCreate_AccessCheckBeforeLink(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	// The caller is a project owner admitted to project update and agent
	// create; dispatch admission on the non-auto-provide flat row comes only
	// from canDispatchToBroker. Dispatch authorization runs before any link:
	// today's authorization response, no provider row and no project default
	// written. This deliberately overlaps
	// TestFlatCreate_UnlinkedFlatRowAuthorizationWins (both are section 15
	// names): this test pins the no-write side effects, that one the
	// precedence over runtime_broker_not_linked with an admitted control.
	owner := flatOwnerUser(t, f.s, f.project.ID, "flat-access-owner")
	before := f.providerIDs(t, f.project.ID)
	rec := doRequestAsUser(t, f.srv, owner, http.MethodPost, "/api/v1/projects/"+f.project.ID+"/agents",
		map[string]interface{}{"name": "access", "runtimeBrokerId": f.flat.ID, "task": "t"})
	assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	assert.ElementsMatch(t, before, f.providerIDs(t, f.project.ID), "no provider row is written before dispatch authorization")
	assert.Equal(t, f.legacy.ID, f.projectDefault(t, f.project.ID))
	f.noAgentWritten(t, "access")
}

func TestFlatCreate_UnlinkedFlatBrokerNotAutoLinked(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	rec := f.create(t, map[string]interface{}{"name": "unlinked", "runtimeBrokerId": f.flat.ID, "task": "t"})
	d := requireAPIError(t, rec, http.StatusUnprocessableEntity, ErrCodeRuntimeBrokerNotLinked)
	apiErr := decodeFlatAPIError(t, rec)
	assert.Contains(t, apiErr.Message, "Project Settings → Brokers")
	assert.Contains(t, apiErr.Message, "scion runtime-broker provide")
	assert.Contains(t, apiErr.Message, "ask a project owner / broker admin to link it.")
	assert.Equal(t, f.flat.ID, d["runtimeBrokerId"])
	assert.Equal(t, f.project.ID, d["projectId"])
	assert.NotContains(t, f.providerIDs(t, f.project.ID), f.flat.ID, "no provider row")
	assert.Equal(t, f.legacy.ID, f.projectDefault(t, f.project.ID), "no project default")
	f.noAgentWritten(t, "unlinked")
}

func TestFlatCreate_ExplicitLinkThenCreateWithBrokerIDOnly(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	// The link gives the remote broker its own checkout of the hub-managed
	// project; one without a path is refused at create (ptone/scion#5813).
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/projects/"+f.project.ID+"/providers", AddProviderRequest{BrokerID: f.flat.ID, LocalPath: fixtureProviderCheckout(t)})
	require.Truef(t, rec.Code == http.StatusOK || rec.Code == http.StatusCreated, "explicit link: %d %s", rec.Code, rec.Body.String())
	assert.Contains(t, f.providerIDs(t, f.project.ID), f.flat.ID)

	rec = f.create(t, map[string]interface{}{"name": "slice", "runtimeBrokerId": f.flat.ID, "task": "t"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	a := f.agentBySlug(t, "slice")
	require.NotNil(t, a)
	assert.True(t, a.PinValid())
	assert.Equal(t, f.flat.RuntimeTarget.ID, a.PinnedRuntimeTargetID)
}

func TestFlatCreate_UnlinkedFlatRowAuthorizationWins(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	owner := flatOwnerUser(t, f.s, f.project.ID, "flat-unlinked-owner")
	rec := doRequestAsUser(t, f.srv, owner, http.MethodPost, "/api/v1/projects/"+f.project.ID+"/agents",
		map[string]interface{}{"name": "authz-wins", "runtimeBrokerId": f.flat.ID, "task": "t"})
	assert.Equal(t, http.StatusForbidden, rec.Code, "authorization wins over runtime_broker_not_linked: %s", rec.Body.String())
	assert.NotEqual(t, ErrCodeRuntimeBrokerNotLinked, decodeFlatAPIError(t, rec).Code)
	assert.NotContains(t, f.providerIDs(t, f.project.ID), f.flat.ID, "no provider row")
	f.noAgentWritten(t, "authz-wins")

	// Positive control: an admitted caller gets runtime_broker_not_linked.
	rec = f.create(t, map[string]interface{}{"name": "authz-wins", "runtimeBrokerId": f.flat.ID, "task": "t"})
	requireAPIError(t, rec, http.StatusUnprocessableEntity, ErrCodeRuntimeBrokerNotLinked)
	assert.NotContains(t, f.providerIDs(t, f.project.ID), f.flat.ID)
}

func TestFlatCreate_UnlinkedFlatRowNotReachedThroughDefaults(t *testing.T) {
	ctx := context.Background()
	t.Run("project default pointing at an unlinked flat row", func(t *testing.T) {
		f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
		// Defaults select only among the project's linked providers, so an
		// unlinked flat project default answers today's 422
		// no_runtime_broker; it never becomes runtime_broker_not_linked.
		f.project.DefaultRuntimeBrokerID = f.flat.ID
		require.NoError(t, f.s.UpdateProject(ctx, f.project))
		rec := f.create(t, map[string]interface{}{"name": "defaults", "task": "t"})
		requireAPIError(t, rec, http.StatusUnprocessableEntity, ErrCodeNoRuntimeBroker)
		assert.NotContains(t, f.providerIDs(t, f.project.ID), f.flat.ID, "no link is written")
		f.noAgentWritten(t, "defaults")
	})
	t.Run("hub default pointing at an unlinked flat row falls through", func(t *testing.T) {
		f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
		f.project.DefaultRuntimeBrokerID = ""
		require.NoError(t, f.s.UpdateProject(ctx, f.project))
		f.srv.mu.Lock()
		f.srv.config.AgentDefaults.DefaultRuntimeBroker = f.flat.ID
		f.srv.mu.Unlock()
		rec := f.create(t, map[string]interface{}{"name": "hub-default", "task": "t"})
		require.Equal(t, http.StatusCreated, rec.Code, "the hub default falls through to the single linked provider: %s", rec.Body.String())
		a := f.agentBySlug(t, "hub-default")
		require.NotNil(t, a)
		assert.Equal(t, f.legacy.ID, a.RuntimeBrokerID)
		assert.False(t, a.IsPinned())
		assert.NotContains(t, f.providerIDs(t, f.project.ID), f.flat.ID, "no link is written")
	})
}

func TestFlatCreate_AuthorizationBeforeFlatChecks(t *testing.T) {
	// Fixture: a linked flat row, experiment off, with a profile and a
	// mismatching expected target: every flat check would fail.
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: false, linkFlat: true})
	body := map[string]interface{}{"name": "authz-first", "runtimeBrokerId": f.flat.ID, "task": "t",
		"profile": "local", "expectedRuntimeTargetId": "other"}
	member := flatMemberUser(t, f.s, f.project.ID, "flat-authz-member")
	rec := doRequestAsUser(t, f.srv, member, http.MethodPost, "/api/v1/projects/"+f.project.ID+"/agents", body)
	assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	code := decodeFlatAPIError(t, rec).Code
	for _, flatCode := range []string{ErrCodeExperimentDisabled, ErrCodeRuntimeTargetMismatch, ErrCodeRuntimeProfileUnsupported} {
		assert.NotEqual(t, flatCode, code, "no flat code is reported when authorization fails")
	}
	f.noAgentWritten(t, "authz-first")

	// Positive control: the same request from an admitted caller gets the
	// first flat code.
	requireAPIError(t, f.create(t, body), http.StatusPreconditionFailed, ErrCodeExperimentDisabled)
	f.noAgentWritten(t, "authz-first")
}

func TestFlatCreate_FlatChecksDoNotGrantDispatch(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	member := flatMemberUser(t, f.s, f.project.ID, "flat-nogrant-member")
	// Passes every flat check (experiment on, matching target, no profile).
	body := map[string]interface{}{"name": "no-grant", "runtimeBrokerId": f.flat.ID, "task": "t",
		"expectedRuntimeTargetId": f.flat.RuntimeTarget.ID}
	rec := doRequestAsUser(t, f.srv, member, http.MethodPost, "/api/v1/projects/"+f.project.ID+"/agents", body)
	assert.Equal(t, http.StatusForbidden, rec.Code, "canDispatchToBroker still decides: %s", rec.Body.String())
	f.noAgentWritten(t, "no-grant")

	// Positive control: an admitted caller's identical request is created
	// and pinned.
	rec = f.create(t, body)
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	a := f.agentBySlug(t, "no-grant")
	require.NotNil(t, a)
	assert.True(t, a.PinValid())
	assert.Equal(t, f.flat.RuntimeTarget.ID, a.PinnedRuntimeTargetID)
}

func TestLegacyCreate_AgentCallerCreateTimeLinkUnchanged(t *testing.T) {
	f := brokerLinkAuthzSetup(t)
	f.unlinked.AutoProvide = false
	require.NoError(t, f.store.UpdateRuntimeBroker(context.Background(), f.unlinked))
	setFlatExperiment(t, f.srv, true)

	// An agent caller with agent-create scope names an explicit, unlinked
	// legacy row: the resolver's project-update CheckAccess denies it, so it
	// gets today's 403 and no provider link is written (unchanged).
	rec := f.asAgent(t, http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/agents",
		CreateAgentRequest{Name: "agent-linked", RuntimeBrokerID: f.unlinked.ID}, ScopeAgentCreate)
	assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
	assert.NotEqual(t, ErrCodeRuntimeBrokerNotLinked, decodeAPIErrorIfAny(rec))
	providers, err := f.store.GetProjectProviders(context.Background(), f.proj.ID)
	require.NoError(t, err)
	for _, p := range providers {
		assert.NotEqual(t, f.unlinked.ID, p.BrokerID, "no provider link may be written for the agent caller")
	}

	// A caller denied by canDispatchToBroker who sends an
	// expectedRuntimeTargetId toward an unlinked legacy row gets today's 403.
	rec = doRequestAsUser(t, f.srv, f.member, http.MethodPost, "/api/v1/projects/"+f.proj.ID+"/agents",
		map[string]interface{}{"name": "denied-legacy", "runtimeBrokerId": f.unlinked.ID, "expectedRuntimeTargetId": "x"})
	assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())
}

func decodeAPIErrorIfAny(rec *httptest.ResponseRecorder) string {
	var resp ErrorResponse
	if json.Unmarshal(rec.Body.Bytes(), &resp) != nil {
		return ""
	}
	return resp.Error.Code
}

func TestLegacyCreate_ExperimentOffUnchanged(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: false})
	rec := f.create(t, map[string]interface{}{"name": "legacy", "runtimeBrokerId": f.legacy.ID, "task": "t", "profile": "local"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	a := f.agentBySlug(t, "legacy")
	require.NotNil(t, a)
	assert.False(t, a.IsPinned())
	assert.Equal(t, "local", a.AppliedConfig.Profile)
	require.True(t, f.client.createCalled)
	assert.Equal(t, "", jsonField(t, f.client.lastCreateReq, "expectedRuntimeTargetId"), "never sent toward a legacy row")
	require.NotNil(t, f.client.lastCreateReq.Config)
	assert.Equal(t, "local", f.client.lastCreateReq.Config.Profile)
}

// --- start / restart / wake / reconcile -------------------------------------

func requireStalePinDetails(t *testing.T, d map[string]interface{}, a *store.Agent, f *flatHubFixture) {
	t.Helper()
	assert.Equal(t, a.ID, d["agentId"])
	assert.Equal(t, f.flat.ID, d["pinnedRuntimeBrokerId"])
	assert.Equal(t, f.legacy.ID, d["runtimeBrokerId"])
}

func TestFlatStart_StalePinRefused_Handler(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.stalePinnedAgent(t, "stale-start", string(state.PhaseStopped))
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/start", nil)
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetPinStale)
	requireStalePinDetails(t, d, a, f)
	assert.False(t, f.client.startCalled, "refused before dispatch, never 502")
	got, err := f.s.GetAgent(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, a.RunIntent, got.RunIntent, "refused before the run intent write")
}

func TestFlatStart_StalePinRefused_Restart(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.stalePinnedAgent(t, "stale-restart", string(state.PhaseRunning))
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/restart", nil)
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetPinStale)
	requireStalePinDetails(t, d, a, f)
}

func TestFlatStart_StalePinRefused_Reconcile(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.stalePinnedAgent(t, "stale-reconcile", string(state.PhaseStopped))
	args, err := MarshalDispatchArgs(&StartDispatchArgs{Task: "t"})
	require.NoError(t, err)
	d := store.BrokerDispatch{ID: tid("dispatch-" + t.Name()), BrokerID: a.RuntimeBrokerID, AgentID: a.ID, Op: "start", Args: args}
	_, execErr := f.srv.executeDispatch(context.Background(), d)
	require.Error(t, execErr, "the dispatcher backstop refuses")
	assert.False(t, f.client.startCalled)

	// The executing node carries the typed refusal in the dispatch failure
	// envelope (what reconcileBroker records with FailBrokerDispatch), and
	// the requesting node rebuilds it from that envelope.
	envelope := dispatchFailureResult(execErr)
	require.NotEmpty(t, envelope, "the refusal travels in the dispatch failure envelope")
	rebuilt := dispatchFailureError(&store.BrokerDispatch{Op: "start", Result: envelope, Error: execErr.Error()})
	var refusal *RuntimeTargetRefusal
	require.True(t, errors.As(rebuilt, &refusal), "a typed refusal rebuilt from the envelope, got %v", rebuilt)
	assert.Equal(t, ErrCodeRuntimeTargetPinStale, refusal.Code)
	assert.Equal(t, http.StatusConflict, refusal.Status)
	assert.Equal(t, a.ID, refusal.Details["agentId"])
	assert.Equal(t, f.flat.ID, refusal.Details["pinnedRuntimeBrokerId"])
	assert.Equal(t, f.legacy.ID, refusal.Details["runtimeBrokerId"])
}

func TestFlatStart_StalePinRefused_WakeDM(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.stalePinnedAgent(t, "stale-wake", string(state.PhaseSuspended))
	_, dmErr := f.srv.wakeAgentForDM(context.Background(), a)
	require.NotNil(t, dmErr)
	assert.Equal(t, http.StatusConflict, dmErr.HTTPStatus)
	assert.Equal(t, ErrCodeRuntimeTargetPinStale, dmErr.Code)
	requireStalePinDetails(t, dmErr.Details, a, f)
	assert.False(t, f.client.startCalled)
}

func TestFlatRestart_StalePinRefusedBeforeStopLeg(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.stalePinnedAgent(t, "stale-restart-stop", string(state.PhaseRunning))
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/restart", nil)
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetPinStale)
	requireStalePinDetails(t, d, a, f)
	assert.False(t, f.client.stopCalled, "no stop leg is dispatched")
	assert.False(t, f.client.startCalled)
	got, err := f.s.GetAgent(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, a.RunIntent, got.RunIntent, "run intent unchanged")
	assert.Equal(t, string(state.PhaseRunning), got.Phase, "no reservation or phase change")
}

func TestFlatStart_StalePinRefusalIsConfirmedNotActedOn(t *testing.T) {
	refusal := &RuntimeTargetRefusal{Code: ErrCodeRuntimeTargetPinStale, Status: http.StatusConflict, Message: "stale"}
	assert.True(t, isConfirmedStartNotActedOnError(refusal))
	assert.True(t, isConfirmedStartNotActedOnError(fmt.Errorf("wrapped: %w", refusal)))

	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.stalePinnedAgent(t, "stale-classify", string(state.PhaseStopped))
	// A dispatcher that mints agent credentials through the Hub, counted.
	minter := &countingTokenGen{inner: f.srv}
	disp := NewHTTPAgentDispatcherWithClient(f.s, f.client, false, slog.Default())
	disp.SetTokenGenerator(minter)
	err := disp.DispatchAgentStart(context.Background(), a, "t", false)
	require.Error(t, err)
	assert.True(t, isConfirmedStartNotActedOnError(err))
	var typed *RuntimeTargetRefusal
	require.True(t, errors.As(err, &typed))
	assert.Equal(t, ErrCodeRuntimeTargetPinStale, typed.Code)
	assert.Equal(t, 0, minter.mints, "no agent credential is minted")
	assert.False(t, f.client.startCalled, "nothing is sent")
	assert.False(t, f.client.stopCalled, "no compensating stop")
}

func TestFlatStart_UnpinnedAgentOnFlatRowIsStale(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.unpinnedAgentOn(t, "unpinned-on-flat", f.flat.ID, string(state.PhaseStopped))
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/start", nil)
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetPinStale)
	assert.Equal(t, "", d["pinnedRuntimeBrokerId"])
	assert.Equal(t, f.flat.ID, d["runtimeBrokerId"])
}

func TestFlatStart_RuntimeBrokerMismatchOnStartRelayed(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.pinnedAgent(t, "mismatch-start", string(state.PhaseStopped))
	f.client.returnErr = &brokerStatusError{StatusCode: http.StatusConflict, Body: fmt.Sprintf(
		`{"error":{"code":%q,"message":"refused","details":{"runtimeBrokerId":%q,"expectedRuntimeTargetId":"x","actualRuntimeTargetId":%q}}}`,
		ErrCodeRuntimeTargetMismatch, f.flat.ID, f.flat.RuntimeTarget.ID)}
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/start", nil)
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetMismatch)
	assert.NotEqual(t, http.StatusBadGateway, rec.Code)
	requireNoStartMarkers(t, d)
}

func TestFlatStart_RefusalIsTerminalForIntent(t *testing.T) {

	// Executor leg: a queued start reaches the refusal only in the executing
	// node's dispatcher backstop. The row ends failed with the typed refusal
	// in its envelope, nothing is dispatched, and the row is never
	// re-executed. (Section 7: the executor is not a retry loop and does not
	// settle the intent itself.)
	t.Run("executor", func(t *testing.T) {
		ctx := context.Background()
		f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
		a := f.stalePinnedAgent(t, "terminal", string(state.PhaseStopped))
		_, err := f.s.SetRunIntent(ctx, a.ID, store.RunIntentRunning)
		require.NoError(t, err)
		args, err := MarshalDispatchArgs(&StartDispatchArgs{Task: "t"})
		require.NoError(t, err)
		row := &store.BrokerDispatch{ID: tid("dispatch-terminal-" + t.Name()), BrokerID: a.RuntimeBrokerID, AgentID: a.ID, Op: "start", Args: args}
		require.NoError(t, f.s.InsertBrokerDispatch(ctx, row))

		f.srv.ReconcileBroker(ctx, a.RuntimeBrokerID)
		failed, err := f.s.GetBrokerDispatch(ctx, row.ID)
		require.NoError(t, err)
		require.Equal(t, store.DispatchStateFailed, failed.State, "the refused start is recorded as failed")
		var refusal *RuntimeTargetRefusal
		require.True(t, errors.As(dispatchFailureError(failed), &refusal), "the failure envelope carries the typed refusal")
		assert.Equal(t, ErrCodeRuntimeTargetPinStale, refusal.Code)
		require.NotEmpty(t, refusal.Message)
		assert.False(t, f.client.startCalled, "nothing is dispatched")

		attempts := failed.Attempts
		f.srv.ReconcileBroker(ctx, a.RuntimeBrokerID)
		again, err := f.s.GetBrokerDispatch(ctx, row.ID)
		require.NoError(t, err)
		assert.Equal(t, store.DispatchStateFailed, again.State)
		assert.Equal(t, attempts, again.Attempts, "the same intent is never re-dispatched")
		assert.False(t, f.client.startCalled)
	})

	// Requester leg: the requesting node's handler recorded the intent and
	// deferred the start to the node holding the broker's control channel.
	// The owner's backstop refuses (state changed after the requester's own
	// backstop passed); the requester rebuilds the typed refusal from the
	// row's envelope and settles the intent as a definite start failure,
	// setting the agent message to the refusal message (section 7).
	t.Run("requester", func(t *testing.T) {
		ctx := context.Background()
		f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
		a := f.pinnedAgent(t, "terminal-requester", string(state.PhaseStopped))
		refusal := &RuntimeTargetRefusal{
			Code:    ErrCodeRuntimeTargetPinStale,
			Status:  http.StatusConflict,
			Message: "agent placement is stale (owner-side refusal)",
			Details: map[string]interface{}{"agentId": a.ID, "pinnedRuntimeBrokerId": a.PinnedRuntimeBrokerID, "runtimeBrokerId": a.RuntimeBrokerID},
		}

		events := NewChannelEventPublisher()
		t.Cleanup(events.Close)
		ownerDisp := &ownerErrDispatcher{err: refusal}
		owner := &Server{store: f.s, instanceID: "hub-owner-" + t.Name(), agentLifecycleLog: slog.Default(), events: events}
		owner.SetDispatcher(ownerDisp)
		owner.execDispatch = owner.executeDispatch

		requester := NewHTTPAgentDispatcherWithClient(f.s, &deferredTestClient{localBroker: "some-other-broker"}, false, slog.Default())
		requester.SetCrossNodeDeps(events, ownerSignalBus{owner: owner})
		f.srv.SetDispatcher(requester)

		reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+a.ID+"/start", nil).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		f.srv.Handler().ServeHTTP(rec, req)

		d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetPinStale)
		assert.Equal(t, a.ID, d["agentId"])
		got, err := f.s.GetAgent(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, refusal.Message, got.Message, "the requesting node settles the intent with the refusal message")
	})
}

func TestFlatStart_CrossNodeRefusalRebuiltFromEnvelope(t *testing.T) {
	refusal := &RuntimeTargetRefusal{
		Code: ErrCodeRuntimeTargetPinStale, Status: http.StatusConflict, Message: "stale",
		Details: map[string]interface{}{"agentId": "a", "pinnedRuntimeBrokerId": "p", "runtimeBrokerId": "r"},
	}
	// Encode on the executing node.
	result := dispatchFailureResult(fmt.Errorf("start: %w", refusal))
	require.NotEmpty(t, result, "the executing node carries the typed refusal in the envelope")
	// Decode on the requesting node.
	rebuilt := dispatchFailureError(&store.BrokerDispatch{Op: "start", Result: result, Error: "start: " + refusal.Error()})
	var got *RuntimeTargetRefusal
	require.True(t, errors.As(rebuilt, &got), "rebuilt as the typed refusal, got %v", rebuilt)
	assert.Equal(t, refusal.Code, got.Code)
	assert.Equal(t, refusal.Status, got.Status)
	assert.Equal(t, refusal.Message, got.Message)
	assert.Equal(t, refusal.Details, got.Details)
	assert.True(t, isConfirmedStartNotActedOnError(rebuilt), "the rebuilt refusal is confirmed not-acted-on")
}

// --- reincarnate / finalize-env ----------------------------------------------

func TestFlatReincarnate_StalePinRefusedBeforeStop(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.stalePinnedAgentWith(t, "stale-reinc", string(state.PhaseRunning), reincarnationEligible)
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetPinStale)
	requireStalePinDetails(t, d, a, f)
	assert.False(t, f.client.stopCalled, "no stop")
	assert.False(t, f.client.createCalled, "no reprovision, no credential mint")
	got, err := f.s.GetAgent(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, a.Generation, got.Generation, "no reincarnation record")
	assert.Equal(t, a.ReincarnationState, got.ReincarnationState)
}

func TestFlatReincarnate_ReprovisionSendsExpectedTarget(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.pinnedAgent(t, "reprovision", string(state.PhaseStopped))
	require.NoError(t, f.srv.GetDispatcher().DispatchAgentReprovision(context.Background(), a, ReprovisionOptions{}))
	require.True(t, f.client.createCalled)
	assert.Equal(t, f.flat.RuntimeTarget.ID, jsonField(t, f.client.lastCreateReq, "expectedRuntimeTargetId"))
}

func TestFlatFinalizeEnv_SendsExpectedTarget(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.pinnedAgent(t, "finalize", string(state.PhaseProvisioning))
	_, err := f.srv.GetDispatcher().DispatchFinalizeEnv(context.Background(), a, map[string]string{"K": "v"})
	require.NoError(t, err)
	require.True(t, f.client.createCalled)
	assert.Equal(t, f.flat.RuntimeTarget.ID, jsonField(t, f.client.lastCreateReq, "expectedRuntimeTargetId"))
}

// TestFlatReincarnate_MoveRefusedBeforeMoveWork: with real moves, a
// non-dry-run move of a pinned agent off its flat Runtime Broker gets 409
// runtime_target_move_unsupported (verdict: runtime_target failed, the rest
// not evaluated) before any move work. The move is otherwise fully
// eligible (the move fixture), so only the runtime_target check stands
// between the request and the claim: no reincarnation or move record, no
// worker, no stop or other dispatch, and the agent row (runtime_broker_id,
// pin, state_version) unchanged.
func TestFlatReincarnate_MoveRefusedBeforeMoveWork(t *testing.T) {
	ctx := context.Background()
	f := setupMoveFixture(t, true, nil)
	// The flat source mirrors the fixture's source (same export, move
	// capability, online), so every other check would pass.
	target := &api.RuntimeTargetDescriptor{ID: tid("move-flat-target-" + t.Name()), Type: "docker", DisplayName: "Local Docker"}
	src := &store.RuntimeBroker{
		ID:               tid("move-flat-src-" + t.Name()),
		Name:             "move-flat-src",
		Slug:             "move-flat-src-" + tidSlugSafe(t.Name()),
		Status:           store.BrokerStatusOnline,
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, AgentMove: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget:    target,
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, src))
	require.True(t, src.IsFlat(), "the source is a flat Runtime Broker")
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: src.ID, BrokerName: src.Name, Status: store.BrokerStatusOnline,
	}))
	pin := store.PinnedPlacement{RuntimeBrokerID: src.ID, RuntimeTargetID: target.ID, RuntimeTargetType: target.Type}
	pinned, err := f.s.SetAgentPinnedRuntimeTarget(ctx, f.agent.ID, store.PinnedPlacement{RuntimeBrokerID: f.src.ID}, pin)
	require.NoError(t, err)
	require.True(t, pinned.IsPinned())
	f.agent = pinned
	agents := f.agentCount(t)

	rec := f.reincarnate(t, ReincarnateAgentRequest{Handoff: "moving on", TargetBroker: f.dst.ID})
	code, _, verdict := decodeMoveRefusal(t, rec)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	require.Equal(t, ErrCodeRuntimeTargetMoveUnsupported, code)
	require.NotEmpty(t, verdict.Checks)
	assert.Equal(t, moveCheckRuntimeTarget, verdict.Checks[0].Name)
	assert.Equal(t, MoveCheckFailed, verdict.Checks[0].Result)
	for _, c := range verdict.Checks[1:] {
		assert.Equal(t, MoveCheckNotEvaluated, c.Result, "check %s", c.Name)
	}

	f.assertNoMoveSideEffects(t, agents)
	after, err := f.s.GetAgent(ctx, f.agent.ID)
	require.NoError(t, err)
	assert.Equal(t, src.ID, after.RuntimeBrokerID)
	assert.Equal(t, pin, store.PinnedPlacement{RuntimeBrokerID: after.PinnedRuntimeBrokerID, RuntimeTargetID: after.PinnedRuntimeTargetID, RuntimeTargetType: after.PinnedRuntimeTargetType}, "the pin is unchanged")
	provisions, deletes, starts := f.disp.moveSnapshot()
	assert.Empty(t, provisions, "no move provision")
	assert.Empty(t, deletes, "no source cleanup")
	assert.Empty(t, starts, "no start on any broker")
}

func TestFlatReincarnate_MoveDryRunReportsPinnedIneligible(t *testing.T) {
	ctx := context.Background()
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	// Configure a git-backed (non-linked) project, shared NFS export, and
	// AgentMove capability so eligibility depends solely on the flat runtime
	// target contract.
	f.project.GitRemote = "https://example.com/flat-move.git"
	require.NoError(t, f.s.UpdateProject(ctx, f.project))
	require.NoError(t, f.s.RemoveProjectProvider(ctx, f.project.ID, f.legacy.ID))
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: f.legacy.ID, BrokerName: f.legacy.Name, Status: store.BrokerStatusOnline,
	}))

	f.legacy.WorkspaceStorage = moveFixtureStorage()
	f.legacy.Capabilities = &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true}
	f.legacy.Profiles = moveFixtureProfiles()
	f.legacy.DefaultProfile = "k8s"
	require.NoError(t, f.s.UpdateRuntimeBroker(ctx, f.legacy))

	flatK8s1 := &store.RuntimeBroker{
		ID:               tid("flat-k8s-1-" + t.Name()),
		Name:             "flat-k8s-1",
		Slug:             "flat-k8s-1",
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://flat-k8s-1.invalid",
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget:    &api.RuntimeTargetDescriptor{ID: tid("flat-k8s-1-target-" + t.Name()), Type: "kubernetes", DisplayName: "Flat K8s 1"},
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, flatK8s1))
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: flatK8s1.ID, BrokerName: flatK8s1.Name, Status: store.BrokerStatusOnline,
	}))
	flatK8s2 := &store.RuntimeBroker{
		ID:               tid("flat-k8s-2-" + t.Name()),
		Name:             "flat-k8s-2",
		Slug:             "flat-k8s-2",
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://flat-k8s-2.invalid",
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget:    &api.RuntimeTargetDescriptor{ID: tid("flat-k8s-2-target-" + t.Name()), Type: "kubernetes", DisplayName: "Flat K8s 2"},
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, flatK8s2))
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: flatK8s2.ID, BrokerName: flatK8s2.Name, Status: store.BrokerStatusOnline,
	}))

	// Flat -> legacy remains refused at Check 0 with 409 runtime_target_move_unsupported.
	a := f.pinnedAgentWith(t, "move-dry-flat-legacy", string(state.PhaseRunning), reincarnationEligible)
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{DryRun: true, TargetBroker: f.legacy.ID})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetMoveUnsupported)
	verdictJSON, err := json.Marshal(d["verdict"])
	require.NoError(t, err)
	var verdict MoveVerdict
	require.NoError(t, json.Unmarshal(verdictJSON, &verdict))
	require.NotEmpty(t, verdict.Checks)
	assert.Equal(t, moveCheckRuntimeTarget, verdict.Checks[0].Name, "runtime_target is the first check")
	assert.Equal(t, MoveCheckFailed, verdict.Checks[0].Result)
	for _, c := range verdict.Checks[1:] {
		assert.Equal(t, MoveCheckNotEvaluated, c.Result, "check %s", c.Name)
	}

	// Legacy -> flat is eligible on dry-run (drops inherited profile, sets runtimeType from target).
	l := f.unpinnedAgentOnWith(t, "move-onto-flat", f.legacy.ID, string(state.PhaseRunning), func(ag *store.Agent) {
		reincarnationEligible(ag)
		ag.Runtime = "kubernetes"
		ag.AppliedConfig.Profile = "k8s"
		ag.AppliedConfig.CreateInputs.Profile = "k8s"
	})
	require.NoError(t, f.s.SetAgentWorkspacePlacement(ctx, l.ID, api.WorkspacePlacementExport))
	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+l.ID+"/reincarnate", ReincarnateAgentRequest{DryRun: true, TargetBroker: flatK8s1.ID})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var legacyResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &legacyResp))
	require.NotNil(t, legacyResp.MoveVerdict)
	assert.True(t, legacyResp.MoveVerdict.Eligible)
	assert.Equal(t, MoveTransferModeExport, legacyResp.MoveVerdict.TransferMode)
	assert.Empty(t, legacyResp.MoveVerdict.Profile)
	assert.Equal(t, "kubernetes", legacyResp.MoveVerdict.RuntimeType)
	assert.Equal(t, MoveCheckPassed, legacyResp.MoveVerdict.Checks[0].Result)
	assert.NotEmpty(t, legacyResp.Plan.Warnings, "dropping inherited legacy profile must emit a plan warning")

	// Flat -> flat is eligible on dry-run.
	p := f.unpinnedAgentOnWith(t, "move-flat-to-flat", flatK8s1.ID, string(state.PhaseRunning), func(ag *store.Agent) {
		reincarnationEligible(ag)
		ag.Runtime = "kubernetes"
		ag.PinnedRuntimeBrokerID = flatK8s1.ID
		ag.PinnedRuntimeTargetID = flatK8s1.RuntimeTarget.ID
		ag.PinnedRuntimeTargetType = flatK8s1.RuntimeTarget.Type
	})
	require.NoError(t, f.s.SetAgentWorkspacePlacement(ctx, p.ID, api.WorkspacePlacementExport))
	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+p.ID+"/reincarnate", ReincarnateAgentRequest{DryRun: true, TargetBroker: flatK8s2.ID})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var flatResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &flatResp))
	require.NotNil(t, flatResp.MoveVerdict)
	assert.True(t, flatResp.MoveVerdict.Eligible)
	assert.Equal(t, MoveTransferModeExport, flatResp.MoveVerdict.TransferMode)
	assert.Empty(t, flatResp.MoveVerdict.Profile)
	assert.Equal(t, "kubernetes", flatResp.MoveVerdict.RuntimeType)
	assert.Equal(t, MoveCheckPassed, flatResp.MoveVerdict.Checks[0].Result)
}

func TestFlatReincarnate_DryRunMoveOfStalePinGetsPlanAnswer(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	a := f.stalePinnedAgentWith(t, "stale-move-dry", string(state.PhaseRunning), reincarnationEligible)
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{DryRun: true, TargetBroker: f.flat.ID})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetPinStale)
	verdictJSON, err := json.Marshal(d["verdict"])
	require.NoError(t, err)
	var verdict MoveVerdict
	require.NoError(t, json.Unmarshal(verdictJSON, &verdict))
	require.NotEmpty(t, verdict.Checks)
	assert.Equal(t, moveCheckRuntimeTarget, verdict.Checks[0].Name)
	assert.Equal(t, MoveCheckFailed, verdict.Checks[0].Result)
	for _, c := range verdict.Checks[1:] {
		assert.Equal(t, MoveCheckNotEvaluated, c.Result, "check %s", c.Name)
	}
}

// TestFlatReincarnate_FlatToFlatExportMoveEndToEnd proves a flat -> flat
// export move succeeds end-to-end through the real HTTPAgentDispatcher:
// dry-run reports MoveVerdict with profile="" and runtimeType=dst.RuntimeTarget.Type,
// live move sends expectedRuntimeTargetId==dst.RuntimeTarget.ID on provision and
// start, atomically re-pins the agent row to dst, records source pin metadata on
// the reincarnation record, and runs local-only source cleanup with src's pin.
func TestFlatReincarnate_FlatToFlatExportMoveEndToEnd(t *testing.T) {
	ctx := context.Background()
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	f.project.GitRemote = "https://example.com/flat-e2e.git"
	require.NoError(t, f.s.UpdateProject(ctx, f.project))

	src := &store.RuntimeBroker{
		ID:               tid("flat-e2e-src-" + t.Name()),
		Name:             "flat-e2e-src",
		Slug:             "flat-e2e-src",
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://flat-e2e-src.invalid",
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget:    &api.RuntimeTargetDescriptor{ID: tid("flat-e2e-src-target-" + t.Name()), Type: "kubernetes", DisplayName: "Flat K8s Src"},
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, src))
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: src.ID, BrokerName: src.Name, Status: store.BrokerStatusOnline,
	}))

	dst := &store.RuntimeBroker{
		ID:               tid("flat-e2e-dst-" + t.Name()),
		Name:             "flat-e2e-dst",
		Slug:             "flat-e2e-dst",
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://flat-e2e-dst.invalid",
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget:    &api.RuntimeTargetDescriptor{ID: tid("flat-e2e-dst-target-" + t.Name()), Type: "kubernetes", DisplayName: "Flat K8s Dst"},
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, dst))
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: dst.ID, BrokerName: dst.Name, Status: store.BrokerStatusOnline,
	}))

	a := f.unpinnedAgentOnWith(t, "flat-e2e-agent", src.ID, string(state.PhaseRunning), func(ag *store.Agent) {
		reincarnationEligible(ag)
		ag.Runtime = "kubernetes"
		ag.PinnedRuntimeBrokerID = src.ID
		ag.PinnedRuntimeTargetID = src.RuntimeTarget.ID
		ag.PinnedRuntimeTargetType = src.RuntimeTarget.Type
	})
	require.NoError(t, f.s.SetAgentWorkspacePlacement(ctx, a.ID, api.WorkspacePlacementExport))
	_, err := f.s.SetAgentRunID(ctx, a.ID, "run-src-1", nil)
	require.NoError(t, err)

	// 1. Dry-run returns eligible MoveVerdict with profile="" and runtimeType="kubernetes".
	dryRec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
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
	assert.Equal(t, dst.RuntimeTarget.Type, dryResp.MoveVerdict.RuntimeType)

	// 2. Live move executes end-to-end.
	liveRec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{
		Handoff:      "moving flat to flat",
		TargetBroker: dst.ID,
	})
	require.Equal(t, http.StatusAccepted, liveRec.Code, liveRec.Body.String())
	var liveResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(liveRec.Body.Bytes(), &liveResp))
	require.NotEmpty(t, liveResp.ReincarnationID)

	var after *store.Agent
	require.Eventually(t, func() bool {
		cur, err := f.s.GetAgent(ctx, a.ID)
		if err != nil {
			return false
		}
		after = cur
		return cur.Generation > a.Generation && cur.ReincarnationState == store.ReincarnationStateNone
	}, 10*time.Second, 20*time.Millisecond, "flat -> flat export move completes")

	// Wait for source cleanup to record its outcome on the reincarnation record.
	var recRow *store.AgentReincarnation
	require.Eventually(t, func() bool {
		r, err := f.s.GetAgentReincarnation(ctx, liveResp.ReincarnationID)
		if err != nil {
			return false
		}
		recRow = r
		return r.State == store.AgentReincarnationStateCompleted && r.SourceCleanup == store.SourceCleanupDone
	}, 10*time.Second, 20*time.Millisecond, "source local-only cleanup completes")

	// Agent row is atomically re-pinned to dst.
	assert.Equal(t, dst.ID, after.RuntimeBrokerID)
	assert.Equal(t, dst.ID, after.PinnedRuntimeBrokerID)
	assert.Equal(t, dst.RuntimeTarget.ID, after.PinnedRuntimeTargetID)
	assert.Equal(t, dst.RuntimeTarget.Type, after.PinnedRuntimeTargetType)
	assert.True(t, after.PinValid())
	require.NotNil(t, after.AppliedConfig)
	assert.Empty(t, after.AppliedConfig.Profile)

	// Reincarnation record persisted source pin snapshot for stale-sweep safety.
	assert.Equal(t, src.ID, recRow.SourceBrokerID)
	assert.Equal(t, dst.ID, recRow.TargetBrokerID)
	assert.Equal(t, src.RuntimeTarget.ID, recRow.SourcePinnedRuntimeTargetID)
	assert.Equal(t, src.RuntimeTarget.Type, recRow.SourcePinnedRuntimeTargetType)

	// Provision and start on dst carried dst's expectedRuntimeTargetId and empty profile.
	require.True(t, f.client.createCalled, "dst provision ran")
	require.NotNil(t, f.client.lastCreateReq)
	assert.True(t, f.client.lastCreateReq.ProvisionOnly)
	assert.Equal(t, dst.RuntimeTarget.ID, f.client.lastCreateReq.ExpectedRuntimeTargetID)
	if f.client.lastCreateReq.Config != nil {
		assert.Empty(t, f.client.lastCreateReq.Config.Profile)
	}
	require.True(t, f.client.startCalled, "dst start ran")
	assert.Equal(t, dst.RuntimeTarget.ID, f.client.lastStartExtras.ExpectedRuntimeTargetID)

	// Source local-only delete ran on src with src's runID.
	require.True(t, f.client.deleteCalled, "src local-only cleanup ran")
	assert.True(t, f.client.lastDeleteOpts.localOnly)
	assert.True(t, f.client.lastDeleteOpts.deleteFiles)
	assert.Equal(t, "run-src-1", f.client.lastDeleteOpts.runID)
	assert.Equal(t, src.ID, f.client.lastBrokerID)
}

// TestFlatReincarnate_MoveHostSARecordPrecedenceAndCloudRunIdentityPrecheck
// verifies that:
//  1. A source-bound broker host service account record reaches
//     evaluateMoveEligibility instead of failing pre-verdict with 400
//     validation_error, preserving Check 0 (runtime_target), Check 7 authz
//     (dispatch authorization), and Check 7 HostSARecord (409 conflict with
//     MoveVerdict).
//  2. Moving onto a flat Cloud Run target gates on hub.flat_cloudrun_target at
//     Check 0 (412 experiment_disabled when off) and, when enabled, admits
//     assign (project-scoped verified SA) and explicit passthrough through
//     planReincarnateMove (matching create and in-place reincarnate; broker
//     decides fail-closed).
func TestFlatReincarnate_MoveHostSARecordPrecedenceAndCloudRunIdentityPrecheck(t *testing.T) {
	const crHostSA = "cr-instance@cr-project.iam.gserviceaccount.com"
	ctx := context.Background()
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	enforceSAAssign(f.srv, store.NewFakeCallerPermissionChecker().AllowTarget(crHostSA))
	f.project.GitRemote = "https://example.com/flat-host-sa.git"
	require.NoError(t, f.s.UpdateProject(ctx, f.project))

	src := &store.RuntimeBroker{
		ID:               tid("flat-hsa-src-" + t.Name()),
		Name:             "flat-hsa-src",
		Slug:             "flat-hsa-src",
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://flat-hsa-src.invalid",
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget:    &api.RuntimeTargetDescriptor{ID: tid("flat-hsa-src-target-" + t.Name()), Type: "kubernetes", DisplayName: "Flat K8s Src"},
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, src))
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: src.ID, BrokerName: src.Name, Status: store.BrokerStatusOnline,
	}))

	dst := &store.RuntimeBroker{
		ID:               tid("flat-hsa-dst-" + t.Name()),
		Name:             "flat-hsa-dst",
		Slug:             "flat-hsa-dst",
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://flat-hsa-dst.invalid",
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget:    &api.RuntimeTargetDescriptor{ID: tid("flat-hsa-dst-target-" + t.Name()), Type: "kubernetes", DisplayName: "Flat K8s Dst"},
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, dst))
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: dst.ID, BrokerName: dst.Name, Status: store.BrokerStatusOnline,
	}))

	hostSA := &store.GCPServiceAccount{
		ID:                 tid("flat-hsa-rec-" + t.Name()),
		Scope:              store.ScopeHub,
		ScopeID:            src.ID,
		Email:              "broker-host@hsa-project.iam.gserviceaccount.com",
		ProjectID:          "hsa-project",
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: store.GCPVerificationVerified,
		CreatedBy:          hostSATranslationCreator,
		CreatedAt:          time.Now(),
	}
	require.NoError(t, f.s.CreateGCPServiceAccount(ctx, hostSA))

	agentWithHostSA := f.unpinnedAgentOnWith(t, "flat-hsa-agent", src.ID, string(state.PhaseRunning), func(ag *store.Agent) {
		reincarnationEligible(ag)
		ag.Runtime = "kubernetes"
		ag.PinnedRuntimeBrokerID = src.ID
		ag.PinnedRuntimeTargetID = src.RuntimeTarget.ID
		ag.PinnedRuntimeTargetType = src.RuntimeTarget.Type
		ag.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
			MetadataMode:        store.GCPMetadataModeAssign,
			ServiceAccountID:    hostSA.ID,
			ServiceAccountEmail: hostSA.Email,
			ProjectID:           hostSA.ProjectID,
		}
	})
	require.NoError(t, f.s.SetAgentWorkspacePlacement(ctx, agentWithHostSA.ID, api.WorkspacePlacementExport))

	// 1. Flat -> flat move with src-bound host SA fails at Check 7 (access / HostSARecord) with 409 + MoveVerdict.
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agentWithHostSA.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		TargetBroker: dst.ID,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	code, _, verdict := decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeConflict, code)
	assertVerdictFailedAt(t, verdict, moveCheckAccess)

	// 2. Flat -> legacy move with src-bound host SA fails at Check 0 (runtime_target) with 409 runtime_target_move_unsupported.
	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agentWithHostSA.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		TargetBroker: f.legacy.ID,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	code, _, verdict = decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeRuntimeTargetMoveUnsupported, code)
	assertVerdictFailedAt(t, verdict, moveCheckRuntimeTarget)

	// 3. Unauthorized target (caller lacks dispatch authorization via canDispatchToBroker) fails at Check 7 with 403 before HostSARecord.
	dstAdminOnly := &store.RuntimeBroker{
		ID:               tid("flat-hsa-admin-dst-" + t.Name()),
		Name:             "flat-hsa-admin-dst",
		Slug:             "flat-hsa-admin-dst",
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://flat-hsa-admin-dst.invalid",
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget:    &api.RuntimeTargetDescriptor{ID: tid("flat-hsa-admin-dst-target-" + t.Name()), Type: "kubernetes", DisplayName: "Flat K8s Admin"},
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, dstAdminOnly))
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: dstAdminOnly.ID, BrokerName: dstAdminOnly.Name, Status: store.BrokerStatusOnline,
	}))
	member := flatMemberUser(t, f.s, f.project.ID, "flat-hsa-member-"+tidSlugSafe(t.Name()))
	agentWithHostSA.OwnerID = member.ID
	require.NoError(t, f.s.UpdateAgent(ctx, agentWithHostSA))
	rec = doRequestAsUser(t, f.srv, member, http.MethodPost, "/api/v1/agents/"+agentWithHostSA.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		TargetBroker: dstAdminOnly.ID,
	})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	code, _, verdict = decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeForbidden, code)
	assertVerdictFailedAt(t, verdict, moveCheckAccess)

	// 4. Flat Cloud Run target gates on hub.flat_cloudrun_target at Check 0 and admits assign and explicit passthrough when enabled.
	dstCR := &store.RuntimeBroker{
		ID:               tid("flat-cr-dst-" + t.Name()),
		Name:             "flat-cr-dst",
		Slug:             "flat-cr-dst",
		Status:           store.BrokerStatusOnline,
		Endpoint:         "http://flat-cr-dst.invalid",
		Capabilities:     &store.BrokerCapabilities{Reprovision: true, Sync: true, AgentMove: true, AgentMoveRecreate: true},
		WorkspaceStorage: moveFixtureStorage(),
		RuntimeTarget:    &api.RuntimeTargetDescriptor{ID: tid("flat-cr-dst-target-" + t.Name()), Type: "cloudrun", DisplayName: "Flat Cloud Run"},
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, dstCR))
	_, err := f.s.SetRuntimeBrokerGCPHost(ctx, dstCR.ID, crHostSA, "cr-project")
	require.NoError(t, err)
	require.NoError(t, f.s.AddProjectProvider(ctx, &store.ProjectProvider{
		ProjectID: f.project.ID, BrokerID: dstCR.ID, BrokerName: dstCR.Name, Status: store.BrokerStatusOnline,
	}))

	projSA := &store.GCPServiceAccount{
		ID:                 tid("flat-proj-sa-" + t.Name()),
		Scope:              store.ScopeProject,
		ScopeID:            f.project.ID,
		Email:              "agent-sa@cr-project.iam.gserviceaccount.com",
		ProjectID:          "cr-project",
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: store.GCPVerificationVerified,
		CreatedAt:          time.Now(),
	}
	require.NoError(t, f.s.CreateGCPServiceAccount(ctx, projSA))

	agentWithAssignSA := f.unpinnedAgentOnWith(t, "flat-cr-assign-agent", src.ID, string(state.PhaseRunning), func(ag *store.Agent) {
		reincarnationEligible(ag)
		ag.Runtime = "kubernetes"
		ag.PinnedRuntimeBrokerID = src.ID
		ag.PinnedRuntimeTargetID = src.RuntimeTarget.ID
		ag.PinnedRuntimeTargetType = src.RuntimeTarget.Type
		ag.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
			MetadataMode:        store.GCPMetadataModeAssign,
			ServiceAccountID:    projSA.ID,
			ServiceAccountEmail: projSA.Email,
			ProjectID:           projSA.ProjectID,
		}
	})
	require.NoError(t, f.s.SetAgentWorkspacePlacement(ctx, agentWithAssignSA.ID, api.WorkspacePlacementExport))

	// With hub.flat_cloudrun_target off, Check 0 fails with 412 experiment_disabled.
	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agentWithAssignSA.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		ForceMove:    true,
		TargetBroker: dstCR.ID,
	})
	require.Equal(t, http.StatusPreconditionFailed, rec.Code, rec.Body.String())
	code, _, verdict = decodeMoveRefusal(t, rec)
	assert.Equal(t, ErrCodeExperimentDisabled, code)
	assertVerdictFailedAt(t, verdict, moveCheckRuntimeTarget)

	// With hub.flat_cloudrun_target enabled, dry-run moves with assign and explicit passthrough pass planReincarnateMove.
	setFlatExperiments(t, f.srv, true, true)
	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agentWithAssignSA.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		ForceMove:    true,
		TargetBroker: dstCR.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var assignCRResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &assignCRResp))
	require.NotNil(t, assignCRResp.MoveVerdict)
	assert.True(t, assignCRResp.MoveVerdict.Eligible)
	assert.Equal(t, "cloudrun", assignCRResp.MoveVerdict.RuntimeType)

	agentWithPassthrough := f.unpinnedAgentOnWith(t, "flat-cr-passthrough-agent", src.ID, string(state.PhaseRunning), func(ag *store.Agent) {
		reincarnationEligible(ag)
		ag.Runtime = "kubernetes"
		ag.PinnedRuntimeBrokerID = src.ID
		ag.PinnedRuntimeTargetID = src.RuntimeTarget.ID
		ag.PinnedRuntimeTargetType = src.RuntimeTarget.Type
		ag.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{
			MetadataMode: store.GCPMetadataModePassthrough,
		}
	})
	require.NoError(t, f.s.SetAgentWorkspacePlacement(ctx, agentWithPassthrough.ID, api.WorkspacePlacementExport))
	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+agentWithPassthrough.ID+"/reincarnate", ReincarnateAgentRequest{
		DryRun:       true,
		ForceMove:    true,
		TargetBroker: dstCR.ID,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var passthroughCRResp ReincarnateAgentResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &passthroughCRResp))
	require.NotNil(t, passthroughCRResp.MoveVerdict)
	assert.True(t, passthroughCRResp.MoveVerdict.Eligible)
	assert.Equal(t, "cloudrun", passthroughCRResp.MoveVerdict.RuntimeType)
}

// TestFlatReincarnate_LegacyToFlatMoveDoesNotLeakProfileImageOverride verifies
// that buildPatchedAppliedConfig resolves Hub settings with
// ProfileResolutionFlatInstance when moving an unpinned legacy agent onto a
// flat targetBroker, so profiles.<active_profile>.harness_overrides.<hc>.image
// never leaks into fresh.Image.
func TestFlatReincarnate_LegacyToFlatMoveDoesNotLeakProfileImageOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	globalDir := filepath.Join(home, ".scion")
	require.NoError(t, os.MkdirAll(globalDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(globalDir, "settings.yaml"), []byte(`schema_version: "1"
active_profile: legacy-prof
harness_configs:
  claude:
    harness: claude
    image: base-image:v1
profiles:
  legacy-prof:
    runtime: docker
    harness_overrides:
      claude:
        image: profile-override:v9
`), 0o644))

	ctx := context.Background()
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	hc := &store.HarnessConfig{
		ID:      tid("hc-claude-" + t.Name()),
		Name:    "claude",
		Slug:    "claude",
		Harness: "claude",
		Scope:   store.HarnessConfigScopeGlobal,
		Status:  store.HarnessConfigStatusActive,
		Config:  &store.HarnessConfigData{Harness: "claude"},
	}
	require.NoError(t, f.s.CreateHarnessConfig(ctx, hc))
	legacyAgent := f.unpinnedAgentOnWith(t, "legacy-img-override", f.legacy.ID, string(state.PhaseRunning), func(ag *store.Agent) {
		reincarnationEligible(ag)
		ag.AppliedConfig.HarnessConfig = "claude"
		ag.AppliedConfig.HarnessConfigID = hc.ID
		ag.AppliedConfig.Profile = "legacy-prof"
		ag.AppliedConfig.CreateInputs.HarnessConfig = "claude"
		ag.AppliedConfig.CreateInputs.Profile = "legacy-prof"
	})

	// Control: in-place legacy reincarnation sees the active_profile override image.
	inPlace, _, err := f.srv.buildPatchedAppliedConfig(ctx, legacyAgent, f.project, fixedImageRegistry(""), nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "profile-override:v9", inPlace.Image)

	// Legacy -> flat move must NOT inherit the legacy profile's override image.
	ontoFlat, warnings, err := f.srv.buildPatchedAppliedConfig(ctx, legacyAgent, f.project, fixedImageRegistry(""), nil, nil, f.flat)
	require.NoError(t, err)
	assert.Empty(t, ontoFlat.Profile)
	assert.NotEqual(t, "profile-override:v9", ontoFlat.Image)
	assert.Equal(t, "base-image:v1", ontoFlat.Image)
	assert.NotEmpty(t, warnings)
}

func TestFlatReincarnate_ProfileNotRederived(t *testing.T) {
	ctx := context.Background()
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	setProjectAnnotations(t, f.s, f.project, map[string]string{projectSettingActiveProfile: "local"})

	// reincarnateInPlace runs a real in-place reincarnation and waits for
	// the worker to finish; it returns the stored agent and the reprovision
	// request.
	reincarnateInPlace := func(t *testing.T, a *store.Agent) (*store.Agent, *RemoteCreateAgentRequest) {
		t.Helper()
		f.client.createCalled = false
		f.client.lastCreateReq = nil
		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/agents/"+a.ID+"/reincarnate", ReincarnateAgentRequest{})
		require.Truef(t, rec.Code == http.StatusOK || rec.Code == http.StatusAccepted, "reincarnate: %d %s", rec.Code, rec.Body.String())
		var got *store.Agent
		require.Eventually(t, func() bool {
			cur, err := f.s.GetAgent(ctx, a.ID)
			if err != nil {
				return false
			}
			got = cur
			return cur.Generation > a.Generation && cur.ReincarnationState == store.ReincarnationStateNone
		}, 10*time.Second, 20*time.Millisecond, "the reincarnation completes")
		require.True(t, f.client.createCalled, "the worker reprovisions")
		return got, f.client.lastCreateReq
	}

	// Positive control: a legacy agent re-derives the project active profile.
	legacy := f.unpinnedAgentOnWith(t, "reinc-legacy", f.legacy.ID, string(state.PhaseStopped), reincarnationEligible)
	gotLegacy, reqLegacy := reincarnateInPlace(t, legacy)
	require.NotNil(t, gotLegacy.AppliedConfig)
	assert.Equal(t, "local", gotLegacy.AppliedConfig.Profile, "control: a legacy agent re-derives the project active profile")
	require.NotNil(t, reqLegacy)
	require.NotNil(t, reqLegacy.Config)
	assert.Equal(t, "local", reqLegacy.Config.Profile)

	// A pinned agent does not.
	a := f.pinnedAgentWith(t, "reinc-profile", string(state.PhaseStopped), reincarnationEligible)
	got, req := reincarnateInPlace(t, a)
	require.NotNil(t, got.AppliedConfig)
	assert.Empty(t, got.AppliedConfig.Profile, "the project active profile is not re-derived for a pinned agent")
	require.NotNil(t, req)
	require.NotNil(t, req.Config)
	assert.Empty(t, req.Config.Profile, "the reprovision request carries no profile")
	assert.True(t, got.PinValid(), "the pin is kept")
}

// --- scheduler -------------------------------------------------------------

func fireScheduledCreate(t *testing.T, srv *Server, s store.Store, projectID, agentName string) error {
	t.Helper()
	ctx := context.Background()
	if _, err := s.GetUser(ctx, DevUserID); errors.Is(err, store.ErrNotFound) {
		require.NoError(t, s.CreateUser(ctx, &store.User{ID: DevUserID, Email: "dev@localhost", DisplayName: "Dev User", Role: store.UserRoleAdmin}))
	}
	payload, err := json.Marshal(DispatchAgentEventPayload{AgentName: agentName, Task: "scheduled"})
	require.NoError(t, err)
	// The event carries the recorded authorization revision a session
	// create by the dev user writes (a fire refuses an event without one).
	return fireScheduledActionForTest(ctx, srv, "dispatch_agent", withSessionRevision(store.ScheduledEvent{
		ID: tid("sched-" + agentName + "-" + t.Name()), ProjectID: projectID, EventType: "dispatch_agent",
		Payload: string(payload), CreatedBy: DevUserID,
	}, DevUserID))
}

func TestFlatScheduledCreate_PinsPlacement(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	p := f.flatOnlyProject(t)
	f.srv.SetEmbeddedBrokerID(f.flat.ID) // the passthrough default could otherwise pin a profile
	require.NoError(t, fireScheduledCreate(t, f.srv, f.s, p.ID, "scheduled"))
	a, err := f.s.GetAgentBySlug(context.Background(), p.ID, "scheduled")
	require.NoError(t, err)
	assert.True(t, a.PinValid())
	assert.Equal(t, f.flat.RuntimeTarget.ID, a.PinnedRuntimeTargetID)
	require.NotNil(t, a.AppliedConfig)
	assert.Empty(t, a.AppliedConfig.Profile, "neither the passthrough nor the project active profile is applied")
	if a.AppliedConfig.CreateInputs != nil {
		assert.Empty(t, a.AppliedConfig.CreateInputs.Profile, "no profile recorded in the create inputs")
	}
	require.True(t, f.client.createCalled)
	assert.Equal(t, f.flat.RuntimeTarget.ID, jsonField(t, f.client.lastCreateReq, "expectedRuntimeTargetId"))
	require.NotNil(t, f.client.lastCreateReq.Config)
	assert.Empty(t, f.client.lastCreateReq.Config.Profile,
		"flatCreatePlacement ran before applyScheduledProjectDefaultGCPIdentity and deriveAgentConfig")
}

func TestFlatScheduledCreate_ExperimentOffRefused(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: false})
	p := f.flatOnlyProject(t)
	err := fireScheduledCreate(t, f.srv, f.s, p.ID, "scheduled-off")
	require.Error(t, err, "the scheduler records a failed run")
	var refusal *RuntimeTargetRefusal
	require.True(t, errors.As(err, &refusal), "a typed refusal, got %v", err)
	assert.Equal(t, ErrCodeExperimentDisabled, refusal.Code)
	_, getErr := f.s.GetAgentBySlug(context.Background(), p.ID, "scheduled-off")
	assert.ErrorIs(t, getErr, store.ErrNotFound, "refused before any write")
	assert.False(t, f.client.createCalled)
}

// --- links and auto-provide --------------------------------------------------

func TestFlatAutoProvide_NoAutomaticProjectLink(t *testing.T) {
	createProject := func(t *testing.T, f *flatHubFixture, name string) string {
		t.Helper()
		rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/projects", map[string]interface{}{"name": name})
		require.Truef(t, rec.Code == http.StatusOK || rec.Code == http.StatusCreated, "%d %s", rec.Code, rec.Body.String())
		var created struct {
			ID      string         `json:"id"`
			Project *store.Project `json:"project"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
		pid := created.ID
		if created.Project != nil {
			pid = created.Project.ID
		}
		require.NotEmpty(t, pid)
		return pid
	}
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("experiment=%v", on), func(t *testing.T) {
			f := newFlatHubFixture(t, flatHubOpts{experimentOn: on})
			// Positive control: an auto-provide legacy row is linked to a new
			// project, as today.
			f.legacy.AutoProvide = true
			require.NoError(t, f.s.UpdateRuntimeBroker(context.Background(), f.legacy))
			f.flat.AutoProvide = true
			require.NoError(t, f.s.UpdateRuntimeBroker(context.Background(), f.flat))
			f.srv.SetEmbeddedBrokerID(f.flat.ID) // the embedded flat instance gets no link either
			pid := createProject(t, f, "auto-provide-target")
			assert.Contains(t, f.providerIDs(t, pid), f.legacy.ID, "control: auto-provide still links a legacy row")
			assert.NotContains(t, f.providerIDs(t, pid), f.flat.ID, "no automatic link to a flat row")
			assert.NotEqual(t, f.flat.ID, f.projectDefault(t, pid), "no default set to a flat row")
		})
	}
}

func TestRegisterProjectBrokerID_FlatRowRefused(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{Name: "linked-by-id", BrokerID: f.flat.ID})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeBrokerLinkPathUnsupported)
	assert.Equal(t, f.flat.ID, d["runtimeBrokerId"])
	projects, err := f.s.ListProjects(context.Background(), store.ProjectFilter{Name: "linked-by-id"}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, projects.Items, "refused before any project mutation")

	// A legacy row is linked as today.
	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{Name: "linked-legacy", BrokerID: f.legacy.ID})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var resp RegisterProjectResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.Project)
	assert.Contains(t, f.providerIDs(t, resp.Project.ID), f.legacy.ID, "the legacy link row exists")
}

func TestDeprecatedRegisterProject_DoesNotAdoptFlatRow(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	// A flat row found only by name: no adoption, no duplicate.
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name: "deprecated-by-name", Broker: &RegisterProjectBrokerInfo{Name: strings.ToUpper(f.flat.Name)},
	})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeBrokerNameConflict)
	requireNameConflictDetails(t, rec, d, f.flat.ID)
	// A flat row found by ID.
	rec = doRequest(t, f.srv, http.MethodPost, "/api/v1/projects/register", RegisterProjectRequest{
		Name: "deprecated-by-id", Broker: &RegisterProjectBrokerInfo{ID: f.flat.ID, Name: "whatever",
			Profiles: []store.BrokerProfile{{Name: "local", Type: "docker"}}},
	})
	requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetChanged)
	for _, name := range []string{"deprecated-by-name", "deprecated-by-id"} {
		projects, err := f.s.ListProjects(context.Background(), store.ProjectFilter{Name: name}, store.ListOptions{})
		require.NoError(t, err)
		assert.Empty(t, projects.Items, "decided before any project mutation")
	}
	got, err := f.s.GetRuntimeBroker(context.Background(), f.flat.ID)
	require.NoError(t, err)
	assert.Equal(t, f.flat.Name, got.Name)
	assert.Empty(t, got.Profiles, "never writes profiles to a flat row")
}

func TestAdminPatch_RenameCollidingWithFlatRowRejected(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	rec := doRequest(t, f.srv, http.MethodPatch, "/api/v1/runtime-brokers/"+f.legacy.ID, map[string]interface{}{"name": f.flat.Name})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeBrokerNameConflict)
	requireNameConflictDetails(t, rec, d, f.flat.ID)
	rec = doRequest(t, f.srv, http.MethodPatch, "/api/v1/runtime-brokers/"+f.flat.ID, map[string]interface{}{"name": f.legacy.Name})
	d = requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeBrokerNameConflict)
	requireNameConflictDetails(t, rec, d, f.legacy.ID)
	got, err := f.s.GetRuntimeBroker(context.Background(), f.legacy.ID)
	require.NoError(t, err)
	assert.Equal(t, "legacy-broker", got.Name)
}

func TestHeartbeat_DropsProfilesForFlatRow(t *testing.T) {
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
	logs := captureFlatSlog(t)
	rec := doRequest(t, f.srv, http.MethodPost, "/api/v1/runtime-brokers/"+f.flat.ID+"/heartbeat", map[string]interface{}{
		"status":         "online",
		"defaultProfile": "local",
		"profileAttach":  []map[string]interface{}{{"name": "local", "attach": true}},
		"capabilities":   map[string]interface{}{"sync": true, "reprovision": true, "attach": true},
	})
	require.Truef(t, rec.Code == http.StatusOK || rec.Code == http.StatusNoContent, "%d %s", rec.Code, rec.Body.String())
	got, err := f.s.GetRuntimeBroker(context.Background(), f.flat.ID)
	require.NoError(t, err)
	assert.Empty(t, got.DefaultProfile)
	assert.Empty(t, got.Profiles)
	require.NotNil(t, got.Capabilities)
	assert.True(t, got.Capabilities.Attach, "capabilities refresh as today")
	assert.NotNil(t, got.RuntimeTarget)
	// The heartbeat handler drops DefaultProfile/ProfileAttach for a flat
	// row before writing (section 6), so the store's own last-resort strip
	// never has a profile to drop.
	assert.NotContains(t, logs.messages(), store.FlatRuntimeBrokerProfilesDroppedMessage,
		"the heartbeat handler drops the profile before the store write")
}

// --- registration ------------------------------------------------------------

func TestFlatRegistration_TargetChangeRejected(t *testing.T) {
	f := newFlatRegFixture(t, true)
	id := f.registerFlat(t, tid("flat-reg-change"), "flat-change")
	other := &api.RuntimeTargetDescriptor{ID: tid("other-target"), Type: "docker"}
	rec := f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: id, Name: "flat-change", RuntimeTarget: other})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetChanged)
	assert.Equal(t, id, d["runtimeBrokerId"])
	assert.Equal(t, f.target.ID, d["storedRuntimeTargetId"])
	assert.Equal(t, other.ID, d["reportedRuntimeTargetId"])
	got, err := f.s.GetRuntimeBroker(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, f.target.ID, got.RuntimeTarget.ID, "stored target unchanged")
}

func TestFlatRegistration_JoinDescriptorMismatchKeepsSecret(t *testing.T) {
	ctx := context.Background()
	f := newFlatRegFixture(t, true)
	id := f.registerFlat(t, tid("flat-reg-secret"), "flat-secret")
	before, err := f.s.GetBrokerSecret(ctx, id)
	require.NoError(t, err)

	rec := f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: id, Name: "flat-secret", RuntimeTarget: f.target})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var resp CreateBrokerRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	rec = f.join(t, BrokerJoinRequest{BrokerID: id, JoinToken: resp.JoinToken, Hostname: "flat-secret", Version: "0.1.0",
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: tid("wrong-target"), Type: "docker"}})
	requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetChanged)
	after, err := f.s.GetBrokerSecret(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, before.SecretKey, after.SecretKey, "a refused join leaves the existing secret untouched")

	// A flat row joined without a descriptor is refused the same way.
	rec = f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: id, Name: "flat-secret", RuntimeTarget: f.target})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	rec = f.join(t, BrokerJoinRequest{BrokerID: id, JoinToken: resp.JoinToken, Hostname: "flat-secret", Version: "0.1.0"})
	requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetChanged)
	after, err = f.s.GetBrokerSecret(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, before.SecretKey, after.SecretKey)
}

func TestFlatRegistration_ResponseEchoesRuntimeTarget(t *testing.T) {
	f := newFlatRegFixture(t, true)
	rec := f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: tid("flat-reg-echo"), Name: "flat-echo", RuntimeTarget: f.target})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var resp CreateBrokerRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.NotNil(t, resp.RuntimeTarget, "the registration response acknowledges the stored binding")
	assert.Equal(t, f.target.ID, resp.RuntimeTarget.ID)
	assert.Equal(t, f.target.Type, resp.RuntimeTarget.Type)

	rec = f.join(t, BrokerJoinRequest{BrokerID: resp.BrokerID, JoinToken: resp.JoinToken, Hostname: "flat-echo", Version: "0.1.0", RuntimeTarget: f.target})
	require.Equal(t, http.StatusOK, rec.Code, "body: %s", rec.Body.String())
	var join BrokerJoinResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &join))
	require.NotNil(t, join.RuntimeTarget, "the join response acknowledges the stored binding")
	assert.Equal(t, f.target.ID, join.RuntimeTarget.ID)

	// A legacy row gets no acknowledgement.
	rec = f.register(t, f.operator, CreateBrokerRegistrationRequest{Name: "legacy-echo"})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var legacy CreateBrokerRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &legacy))
	assert.Nil(t, legacy.RuntimeTarget)
}

func TestFlatRegistration_LegacyRowNotConverted(t *testing.T) {
	f := newFlatRegFixture(t, true)
	legacyID := tid("flat-reg-legacy-row")
	require.NoError(t, f.s.CreateRuntimeBroker(context.Background(), &store.RuntimeBroker{
		ID: legacyID, Name: "legacy-row", Slug: "legacy-row", Status: store.BrokerStatusOffline, CreatedBy: f.operator.ID,
		Profiles: []store.BrokerProfile{{Name: "local", Type: "docker"}},
	}))
	rec := f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: legacyID, Name: "legacy-row", RuntimeTarget: f.target})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeBrokerNotFlat)
	assert.Equal(t, legacyID, d["runtimeBrokerId"])
	got, err := f.s.GetRuntimeBroker(context.Background(), legacyID)
	require.NoError(t, err)
	assert.Nil(t, got.RuntimeTarget, "a legacy row is never converted")
	assert.NotEmpty(t, got.Profiles)
}

func TestFlatRegistration_LegacyReRegistrationOfFlatIDRejected(t *testing.T) {
	f := newFlatRegFixture(t, true)
	id := f.registerFlat(t, tid("flat-reg-legacy-rereg"), "flat-legacy-rereg")
	rec := f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: id, Name: "flat-legacy-rereg"})
	requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeTargetChanged)
	got, err := f.s.GetRuntimeBroker(context.Background(), id)
	require.NoError(t, err)
	require.NotNil(t, got.RuntimeTarget)
}

func TestFlatRegistration_NameOrSlugCollisionOnCreateRejected(t *testing.T) {
	ctx := context.Background()
	f := newFlatRegFixture(t, true)
	existing := &store.RuntimeBroker{ID: tid("taken-row"), Name: "Taken-Name", Slug: "taken-slug", Status: store.BrokerStatusOffline}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, existing))
	for _, name := range []string{"taken-name", "taken-slug"} {
		rec := f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: tid("new-flat-" + name), Name: name, RuntimeTarget: f.target})
		d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeBrokerNameConflict)
		requireNameConflictDetails(t, rec, d, existing.ID)
		_, err := f.s.GetRuntimeBroker(ctx, tid("new-flat-"+name))
		assert.ErrorIs(t, err, store.ErrNotFound, "no row is created")
	}
}

func TestFlatRegistration_ReRegistrationNotBlockedByLaterNameCollision(t *testing.T) {
	f := newFlatRegFixture(t, true)
	id := f.registerFlat(t, tid("flat-reg-later"), "flat-later")
	// An older binary later created a legacy row with the same name.
	require.NoError(t, f.s.CreateRuntimeBroker(context.Background(), &store.RuntimeBroker{
		ID: tid("later-legacy"), Name: "flat-later", Slug: "flat-later-2", Status: store.BrokerStatusOffline}))
	rec := f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: id, Name: "flat-later", RuntimeTarget: f.target})
	require.Equal(t, http.StatusCreated, rec.Code, "re-registration by ID is never blocked by a later collision: %s", rec.Body.String())
	var resp CreateBrokerRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, id, resp.BrokerID, "matched by ID, never by name")
	require.NotNil(t, resp.RuntimeTarget, "the stored binding is acknowledged")
	assert.Equal(t, f.target.ID, resp.RuntimeTarget.ID)
}

func TestFlatRegistration_NameChangeInConfigNotApplied(t *testing.T) {
	f := newFlatRegFixture(t, true)
	id := f.registerFlat(t, tid("flat-reg-rename"), "flat-original")
	rec := f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: id, Name: "flat-renamed", RuntimeTarget: f.target})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var resp CreateBrokerRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, id, resp.BrokerID)
	require.NotNil(t, resp.RuntimeTarget, "the stored binding is acknowledged")
	assert.Equal(t, f.target.ID, resp.RuntimeTarget.ID)
	got, err := f.s.GetRuntimeBroker(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "flat-original", got.Name, "name is set only at creation")
}

func TestFlatRegistration_ReRegistrationRequiresOwner(t *testing.T) {
	f := newFlatRegFixture(t, true)
	id := f.registerFlat(t, tid("flat-reg-owner"), "flat-owner")
	rec := f.register(t, f.other, CreateBrokerRegistrationRequest{BrokerID: id, Name: "flat-owner", RuntimeTarget: f.target})
	assert.Equal(t, http.StatusForbidden, rec.Code, "body: %s", rec.Body.String())

	// Positive control: the owner's identical flat re-registration passes
	// the same gate and is acknowledged with the stored binding.
	rec = f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: id, Name: "flat-owner", RuntimeTarget: f.target})
	require.Equal(t, http.StatusCreated, rec.Code, "body: %s", rec.Body.String())
	var resp CreateBrokerRegistrationResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, id, resp.BrokerID)
	require.NotNil(t, resp.RuntimeTarget, "the stored binding is acknowledged")
	assert.Equal(t, f.target.ID, resp.RuntimeTarget.ID)
}

func TestFlatRegistration_ExperimentOffRejectsNewAllowsExisting(t *testing.T) {
	f := newFlatRegFixture(t, true)
	id := f.registerFlat(t, tid("flat-reg-existing"), "flat-existing")
	setFlatExperiment(t, f.srv, false)

	rec := f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: tid("flat-reg-new"), Name: "flat-new", RuntimeTarget: f.target})
	d := requireAPIError(t, rec, http.StatusPreconditionFailed, ErrCodeExperimentDisabled)
	assert.Equal(t, experiments.FlatRuntimeBrokers, d["experiment"])

	rec = f.register(t, f.operator, CreateBrokerRegistrationRequest{BrokerID: id, Name: "flat-existing", RuntimeTarget: f.target})
	require.Equal(t, http.StatusCreated, rec.Code, "an existing flat row re-registers with the experiment off: %s", rec.Body.String())
}

// requireNameConflictDetails asserts the runtime_broker_name_conflict details
// carry name and slug only: no other Runtime Broker's ID appears anywhere in
// the response.
func requireNameConflictDetails(t *testing.T, rec *httptest.ResponseRecorder, d map[string]interface{}, otherID string) {
	t.Helper()
	assert.Contains(t, d, "name")
	assert.Contains(t, d, "slug")
	assert.NotContains(t, d, "existingRuntimeBrokerId")
	assert.NotContains(t, rec.Body.String(), otherID, "the response must not include the other Runtime Broker's ID")
}

func TestLegacyRegistration_NameCollidingWithFlatRowRefused_Brokerauth(t *testing.T) {
	f := newFlatRegFixture(t, true)
	flatID := f.registerFlat(t, tid("flat-reg-collide"), "flat-collide")
	rec := f.register(t, f.other, CreateBrokerRegistrationRequest{Name: "FLAT-COLLIDE"})
	d := requireAPIError(t, rec, http.StatusConflict, ErrCodeRuntimeBrokerNameConflict)
	requireNameConflictDetails(t, rec, d, flatID)
	_, err := f.s.GetLegacyRuntimeBrokerByName(context.Background(), "flat-collide")
	assert.ErrorIs(t, err, store.ErrNotFound, "no duplicate legacy row next to a flat row")
}

// --- embedded flat registration (F-arrange) ---------------------------------

// registerEmbeddedFlatForTest is the F-arrange helper for the embedded flat
// path. P1.2 replaces its body with a call to
// (*Server).RegisterEmbeddedFlatRuntimeBroker and returns its stored row and
// the activation result (the CheckActivationAck outcome for phase embedded).
func registerEmbeddedFlatForTest(t *testing.T, srv *Server, brokerID, name string, target *api.RuntimeTargetDescriptor) (*store.RuntimeBroker, error) {
	t.Helper()
	id := &brokeridentity.Identity{
		SchemaVersion:   brokeridentity.SchemaVersion,
		InstanceKey:     "local-docker",
		RuntimeBrokerID: brokerID,
		RuntimeTarget:   api.RuntimeTargetDescriptor{ID: target.ID, Type: target.Type},
		ExecutionScope:  brokeridentity.ExecutionScope{Type: target.Type, Docker: &brokeridentity.DockerScope{DaemonID: "daemon-1"}},
		CreatedAt:       time.Now(),
	}
	inst := config.V1RuntimeBrokerInstanceConfig{
		Key:           "local-docker",
		Name:          name,
		RuntimeTarget: &config.V1RuntimeTargetConfig{Type: target.Type, DisplayName: target.DisplayName},
	}
	return srv.RegisterEmbeddedFlatRuntimeBroker(context.Background(), id, inst)
}

// embeddedRegCode extracts a Hub error code from an embedded registration
// error (a *RuntimeTargetRefusal, or an error whose message carries the code,
// such as a binding-conflict acknowledgement error).
func embeddedRegCode(err error) string {
	var refusal *RuntimeTargetRefusal
	if errors.As(err, &refusal) {
		return refusal.Code
	}
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, c := range []string{ErrCodeRuntimeTargetChanged, ErrCodeRuntimeBrokerNotFlat, ErrCodeRuntimeBrokerNameConflict,
		ErrCodeExperimentDisabled, api.ErrCodeRuntimeTargetBindingConflict, api.ErrCodeRuntimeTargetAckMissing} {
		if strings.Contains(msg, c) {
			return c
		}
	}
	return msg
}

// TestFlatRegistration_EmbeddedPathUsesSharedRules is F-arrange: its act
// step goes through registerEmbeddedFlatForTest, whose body P1.2 replaces.
func TestFlatRegistration_EmbeddedPathUsesSharedRules(t *testing.T) {
	f := newFlatRegFixture(t, false)
	// Experiment off: a new embedded flat registration is refused like an
	// HTTP one.
	_, err := registerEmbeddedFlatForTest(t, f.srv, tid("embedded-new"), "embedded-new", f.target)
	assert.Equal(t, ErrCodeExperimentDisabled, embeddedRegCode(err))
	setFlatExperiment(t, f.srv, true)
	row, err := registerEmbeddedFlatForTest(t, f.srv, tid("embedded-new"), "embedded-new", f.target)
	require.NoError(t, err)
	require.NotNil(t, row.RuntimeTarget)
	assert.Equal(t, f.target.ID, row.RuntimeTarget.ID)
	assert.Empty(t, row.Profiles)
}

// TestFlatRegistration_EmbeddedSideDuties is F-arrange: its act step goes
// through registerEmbeddedFlatForTest, whose body P1.2 replaces. R7 places
// reporting on the embedded flat path itself, so after a refusal the helper
// must leave the Hub exactly as the startup path leaves it: the refusal
// reported through EmbeddedBrokerRegistrationFailed (asserted here on the Hub
// side), not embedded, and no legacy fallback.
func TestFlatRegistration_EmbeddedSideDuties(t *testing.T) {
	ctx := context.Background()
	f := newFlatRegFixture(t, true)
	row, err := registerEmbeddedFlatForTest(t, f.srv, tid("embedded-duties"), "embedded-duties", f.target)
	require.NoError(t, err)
	assert.True(t, f.srv.isEmbeddedBroker(row.ID), "SetEmbeddedBrokerID(flatID) recorded")
	global, err := f.s.GetProjectBySlug(ctx, "global")
	require.NoError(t, err, "the global project exists")
	providers, err := f.s.GetProjectProviders(ctx, global.ID)
	require.NoError(t, err)
	for _, p := range providers {
		assert.NotEqual(t, row.ID, p.BrokerID, "no provider link for the flat row")
	}
	assert.NotEqual(t, row.ID, global.DefaultRuntimeBrokerID, "no default for the flat row")

	// No legacy fallback: a fresh server that refuses on first boot
	// (experiment off) is not embedded and creates no legacy row.
	fresh := newFlatRegFixture(t, false)
	freshID := tid("embedded-refused-first-boot")
	_, err = registerEmbeddedFlatForTest(t, fresh.srv, freshID, "embedded-refused", fresh.target)
	require.Error(t, err)
	assert.Equal(t, ErrCodeExperimentDisabled, embeddedRegCode(err))
	assert.False(t, fresh.srv.isEmbeddedBroker(freshID), "not embedded after a refusal")
	requireEmbeddedRegistrationFailedReported(t, fresh.srv, ErrCodeExperimentDisabled)
	_, err = fresh.s.GetLegacyRuntimeBrokerByName(ctx, "embedded-refused")
	assert.ErrorIs(t, err, store.ErrNotFound, "no legacy row as a fallback")
	_, err = fresh.s.GetRuntimeBroker(ctx, freshID)
	assert.ErrorIs(t, err, store.ErrNotFound, "no row for the refused identity")
}

// TestFlatRegistration_EmbeddedBoundResultRequired is F-arrange: its act
// step goes through registerEmbeddedFlatForTest, whose body P1.2 replaces.
func TestFlatRegistration_EmbeddedBoundResultRequired(t *testing.T) {
	f := newFlatRegFixture(t, true)
	id := tid("embedded-bound")
	row, err := registerEmbeddedFlatForTest(t, f.srv, id, "embedded-bound", f.target)
	require.NoError(t, err)
	assert.Equal(t, id, row.ID)
	require.NotNil(t, row.RuntimeTarget)
	assert.Equal(t, f.target.ID, row.RuntimeTarget.ID)
	assert.Equal(t, f.target.Type, row.RuntimeTarget.Type)
	assert.True(t, f.srv.isEmbeddedBroker(id), "activated only on a bound result")
}

// TestFlatRegistration_EmbeddedConflictingRowNotActivated is F-arrange: its
// act step goes through registerEmbeddedFlatForTest, whose body P1.2
// replaces.
func TestFlatRegistration_EmbeddedConflictingRowNotActivated(t *testing.T) {
	f := newFlatRegFixture(t, true)
	id := tid("embedded-conflict")
	require.NoError(t, f.s.CreateRuntimeBroker(context.Background(), &store.RuntimeBroker{
		ID: id, Name: "embedded-conflict", Slug: "embedded-conflict", Status: store.BrokerStatusOffline,
		RuntimeTarget: &api.RuntimeTargetDescriptor{ID: tid("stored-other"), Type: "docker"},
	}))
	_, err := registerEmbeddedFlatForTest(t, f.srv, id, "embedded-conflict", f.target)
	require.Error(t, err)
	code := embeddedRegCode(err)
	assert.Contains(t, []string{ErrCodeRuntimeTargetChanged, api.ErrCodeRuntimeTargetBindingConflict}, code)
	assert.False(t, f.srv.isEmbeddedBroker(id), "not activated")
	requireEmbeddedRegistrationFailedReported(t, f.srv, code)
	got, getErr := f.s.GetRuntimeBroker(context.Background(), id)
	require.NoError(t, getErr)
	assert.Equal(t, tid("stored-other"), got.RuntimeTarget.ID, "the stored target is unchanged")
}

// TestFlatRegistration_EmbeddedLegacyRowNotActivated is F-arrange: its act
// step goes through registerEmbeddedFlatForTest, whose body P1.2 replaces.
func TestFlatRegistration_EmbeddedLegacyRowNotActivated(t *testing.T) {
	f := newFlatRegFixture(t, true)
	id := tid("embedded-legacy")
	require.NoError(t, f.s.CreateRuntimeBroker(context.Background(), &store.RuntimeBroker{
		ID: id, Name: "embedded-legacy", Slug: "embedded-legacy", Status: store.BrokerStatusOffline}))
	_, err := registerEmbeddedFlatForTest(t, f.srv, id, "embedded-legacy", f.target)
	assert.Equal(t, ErrCodeRuntimeBrokerNotFlat, embeddedRegCode(err))
	assert.False(t, f.srv.isEmbeddedBroker(id))
	requireEmbeddedRegistrationFailedReported(t, f.srv, ErrCodeRuntimeBrokerNotFlat)
	got, getErr := f.s.GetRuntimeBroker(context.Background(), id)
	require.NoError(t, getErr, "no automatic cleanup")
	assert.Nil(t, got.RuntimeTarget)
}

// TestFlatRegistration_EmbeddedNameCollisionNotAdopted is F-arrange: its act
// step goes through registerEmbeddedFlatForTest, whose body P1.2 replaces.
func TestFlatRegistration_EmbeddedNameCollisionNotAdopted(t *testing.T) {
	f := newFlatRegFixture(t, true)
	existing := &store.RuntimeBroker{ID: tid("embedded-taken"), Name: "embedded-taken", Slug: "embedded-taken", Status: store.BrokerStatusOffline}
	require.NoError(t, f.s.CreateRuntimeBroker(context.Background(), existing))
	newID := tid("embedded-new-id")
	_, err := registerEmbeddedFlatForTest(t, f.srv, newID, "embedded-taken", f.target)
	assert.Equal(t, ErrCodeRuntimeBrokerNameConflict, embeddedRegCode(err))
	got, getErr := f.s.GetRuntimeBroker(context.Background(), existing.ID)
	require.NoError(t, getErr)
	assert.Nil(t, got.RuntimeTarget, "the existing row is not adopted")
	_, getErr = f.s.GetRuntimeBroker(context.Background(), newID)
	assert.ErrorIs(t, getErr, store.ErrNotFound, "no row with the new ID")
	assert.False(t, f.srv.isEmbeddedBroker(newID), "not activated")
	assert.False(t, f.srv.isEmbeddedBroker(existing.ID))
	requireEmbeddedRegistrationFailedReported(t, f.srv, ErrCodeRuntimeBrokerNameConflict)
}

// requireEmbeddedRegistrationFailedReported asserts the refusal was reported
// through EmbeddedBrokerRegistrationFailed (appendix R7/R10: the embedded flat
// path reports every refusal there, never falling back to the legacy
// identity).
func requireEmbeddedRegistrationFailedReported(t *testing.T, srv *Server, code string) {
	t.Helper()
	srv.mu.Lock()
	regErr := srv.embeddedBrokerRegErr
	srv.mu.Unlock()
	require.NotEmpty(t, regErr, "the refusal must be reported through EmbeddedBrokerRegistrationFailed")
	assert.Contains(t, regErr, code)
}

func TestLegacyCreate_UnlinkedBrokerAutoLinkForbiddenMessage(t *testing.T) {
	ctx := context.Background()
	f := newFlatHubFixture(t, flatHubOpts{experimentOn: true})
	unlinkedLegacy := &store.RuntimeBroker{
		ID:       tid("unlinked-legacy-broker"),
		Name:     "unlinked-legacy",
		Slug:     "unlinked-legacy",
		Status:   store.BrokerStatusOnline,
		Profiles: []store.BrokerProfile{{Name: "docker", Type: "docker", Available: true}},
	}
	require.NoError(t, f.s.CreateRuntimeBroker(ctx, unlinkedLegacy))

	member := flatMemberUser(t, f.s, f.project.ID, "legacy-unlinked-member")
	rec := doRequestAsUser(t, f.srv, member, http.MethodPost, "/api/v1/projects/"+f.project.ID+"/agents",
		map[string]interface{}{"name": "legacy-unlinked", "runtimeBrokerId": unlinkedLegacy.ID, "task": "t"})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	apiErr := decodeFlatAPIError(t, rec)
	assert.Equal(t, ErrCodeForbidden, apiErr.Code)
	assert.Equal(t, "project", apiErr.Details["resource_type"])
	assert.Equal(t, string(ActionUpdate), apiErr.Details["denied_action"])
	assert.Contains(t, apiErr.Message, unlinkedLegacy.ID)
	assert.Contains(t, apiErr.Message, f.project.ID)
	assert.Contains(t, apiErr.Message, "Ask a project owner or broker admin to add it in Project Settings → Brokers.")
	assert.NotContains(t, f.providerIDs(t, f.project.ID), unlinkedLegacy.ID)
}

func TestAgentSlugHeld_MappedTo409Conflict(t *testing.T) {
	t.Run("relayDispatchRefusal maps 409 agent_slug_held and filters details", func(t *testing.T) {
		body := `{"error":{"code":"agent_slug_held","message":"Agent slug \"alpha\" is held in this project by another agent (ID ag-1) of Runtime Broker instance br-1.","details":{"slug":"alpha","holderAgentId":"ag-1","runtimeBrokerId":"br-1","startAttempted":true,"internal":"secret"}}}`
		err := &brokerStatusError{StatusCode: http.StatusConflict, Body: body}

		rec := httptest.NewRecorder()
		require.True(t, relayDispatchRefusal(rec, err))
		require.Equal(t, http.StatusConflict, rec.Code)
		apiErr := decodeFlatAPIError(t, rec)
		assert.Equal(t, api.BrokerErrCodeAgentSlugHeld, apiErr.Code)
		assert.Contains(t, apiErr.Message, `Agent slug "alpha" is held`)
		assert.Equal(t, "alpha", apiErr.Details["slug"])
		assert.Equal(t, "ag-1", apiErr.Details["holderAgentId"])
		assert.Equal(t, "br-1", apiErr.Details["runtimeBrokerId"])
		assert.NotContains(t, apiErr.Details, "startAttempted")
		assert.NotContains(t, apiErr.Details, "internal")
	})

	t.Run("fallback message when broker omits message", func(t *testing.T) {
		err := &brokerStatusError{
			StatusCode: http.StatusConflict,
			Body:       `{"error":{"code":"agent_slug_held","details":{"slug":"alpha"}}}`,
		}
		rec := httptest.NewRecorder()
		require.True(t, relayDispatchRefusal(rec, err))
		require.Equal(t, http.StatusConflict, rec.Code)
		apiErr := decodeFlatAPIError(t, rec)
		assert.Equal(t, api.BrokerErrCodeAgentSlugHeld, apiErr.Code)
		assert.Equal(t, agentSlugHeldFallbackMessage, apiErr.Message)
	})

	t.Run("non-409 status is not relayed", func(t *testing.T) {
		err := &brokerStatusError{
			StatusCode: http.StatusInternalServerError,
			Body:       `{"error":{"code":"agent_slug_held","message":"bad"}}`,
		}
		rec := httptest.NewRecorder()
		assert.False(t, relayDispatchRefusal(rec, err))
	})

	t.Run("runtimeTargetDMErrorIfAny maps wake path to 409", func(t *testing.T) {
		err := &brokerStatusError{
			StatusCode: http.StatusConflict,
			Body:       `{"error":{"code":"agent_slug_held","message":"slug held on broker","details":{"slug":"alpha","holderAgentId":"ag-1","runtimeBrokerId":"br-1"}}}`,
		}
		dmErr := runtimeTargetDMErrorIfAny(err)
		require.NotNil(t, dmErr)
		assert.Equal(t, http.StatusConflict, dmErr.HTTPStatus)
		assert.Equal(t, api.BrokerErrCodeAgentSlugHeld, dmErr.Code)
		assert.Equal(t, "slug held on broker", dmErr.Message)
		assert.Equal(t, "alpha", dmErr.Details["slug"])
	})

	t.Run("create dispatch returns 409 Conflict instead of 502", func(t *testing.T) {
		f := newFlatHubFixture(t, flatHubOpts{experimentOn: true, linkFlat: true})
		f.client.returnErr = &brokerStatusError{
			StatusCode: http.StatusConflict,
			Body:       `{"error":{"code":"agent_slug_held","message":"Agent slug \"held-agent\" is held in this project by another agent (ID ag-prev) of Runtime Broker instance br-1.","details":{"slug":"held-agent","holderAgentId":"ag-prev","runtimeBrokerId":"br-1"}}}`,
		}
		rec := f.create(t, map[string]interface{}{"name": "held-agent", "runtimeBrokerId": f.flat.ID, "task": "t"})
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		apiErr := decodeFlatAPIError(t, rec)
		assert.Equal(t, api.BrokerErrCodeAgentSlugHeld, apiErr.Code)
		assert.Contains(t, apiErr.Message, `Agent slug "held-agent" is held`)
		assert.Equal(t, "held-agent", apiErr.Details["slug"])
		assert.Equal(t, "ag-prev", apiErr.Details["holderAgentId"])
		assert.Equal(t, "br-1", apiErr.Details["runtimeBrokerId"])
	})
}
