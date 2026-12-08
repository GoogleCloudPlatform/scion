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
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func p7aProbeTrigger(t *testing.T, f *triggersTestFixture, auth Identity, name string, notify *TriggerNotifySpec) *store.Trigger {
	t.Helper()
	epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name: name + "-ep", SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
	var ep WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))
	trRec := f.doTrigger(t, auth, "", http.MethodPost, CreateTriggerRequest{
		Name:   name,
		Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
		Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
		Notify: notify,
	})
	require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
	var resp TriggerResponse
	require.NoError(t, json.Unmarshal(trRec.Body.Bytes(), &resp))
	tr, err := f.store.GetTrigger(context.Background(), resp.ID)
	require.NoError(t, err)
	return tr
}

func p7aFire(f *triggersTestFixture, tr *store.Trigger) *store.TriggerFire {
	return &store.TriggerFire{
		ID: api.NewUUID(), ProjectID: f.projectID, TriggerID: tr.ID, EventID: api.NewUUID(),
		ActionType: store.TriggerActionMessage, ActionIndex: 0,
	}
}

// Two hub replicas (two Servers over one store) each finish a different failed
// fire of the same trigger within the cooldown. Acceptance 12 / §7.4: exactly
// one user notice within the cooldown.
func TestTriggerNotify_CooldownAcrossReplicas(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	fixedNow := time.Date(2026, 11, 27, 15, 10, 0, 0, time.UTC)
	f.srv.setFireNotifyClockForTest(func() time.Time { return fixedNow })

	srvB, _ := testServerOnMigratedStore(t, f.store)
	enableTriggersExperimentForTest(t, srvB, true)
	srvB.setFireNotifyClockForTest(func() time.Time { return fixedNow.Add(5 * time.Minute) })

	tr := p7aProbeTrigger(t, f, f.ownerAuth, "p7a-replicas", nil)
	out := hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "message failed"}
	f.srv.notifyTriggerFire(ctx, tr, p7aFire(f, tr), out)
	srvB.notifyTriggerFire(ctx, tr, p7aFire(f, tr), out)

	notifs, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.owner.ID, false)
	require.NoError(t, err)
	t.Logf("user notices after 2 failures on 2 replicas within cooldown: %d", len(notifs))
	assert.Len(t, notifs, 1, "exactly one user notice per trigger within the cooldown, across replicas")
}

// Same for a restart: a fresh Server must still honor the durable cooldown
// within the hour bucket.
func TestTriggerNotify_CooldownAcrossRestart(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	fixedNow := time.Date(2026, 11, 27, 15, 10, 0, 0, time.UTC)
	f.srv.setFireNotifyClockForTest(func() time.Time { return fixedNow })

	tr := p7aProbeTrigger(t, f, f.ownerAuth, "p7a-restart", nil)
	out := hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "message failed"}
	f.srv.notifyTriggerFire(ctx, tr, p7aFire(f, tr), out)
	restarted, _ := testServerOnMigratedStore(t, f.store)
	enableTriggersExperimentForTest(t, restarted, true)
	restarted.setFireNotifyClockForTest(func() time.Time { return fixedNow.Add(5 * time.Minute) })
	restarted.notifyTriggerFire(ctx, tr, p7aFire(f, tr), out)

	notifs, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.owner.ID, false)
	require.NoError(t, err)
	t.Logf("user notices after restart within cooldown: %d", len(notifs))
	assert.Len(t, notifs, 1)
}

// Design §10: cooldown is per (definition, sink, outcome, reason). A
// project-cap skip notice must not suppress a later, different refused outcome
// within the hour, while a repeated refused with the same reason is suppressed.
func TestTriggerNotify_CooldownKeyPerOutcomeReason(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	fixedNow := time.Date(2026, 11, 27, 15, 10, 0, 0, time.UTC)
	f.srv.setFireNotifyClockForTest(func() time.Time { return fixedNow })

	tr := p7aProbeTrigger(t, f, f.ownerAuth, "p7a-key", nil)
	f.srv.notifyTriggerFire(ctx, tr, p7aFire(f, tr), hubfire.FireOutcome{Status: hubfire.FireStatusSkipped, Error: trigger.ErrFireProjectTriggerAgentCap})
	f.srv.notifyTriggerFire(ctx, tr, p7aFire(f, tr), hubfire.FireOutcome{Status: hubfire.FireStatusRefused, Error: "message refused"})
	notifs, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.owner.ID, false)
	require.NoError(t, err)
	t.Logf("user notices after cap-skip then refused within 1h: %d", len(notifs))
	assert.Len(t, notifs, 2, "different (outcome, reason) must not share a cooldown per §10")

	// Second refused with the same reason within the same hour bucket -> suppressed (stays 2).
	f.srv.notifyTriggerFire(ctx, tr, p7aFire(f, tr), hubfire.FireOutcome{Status: hubfire.FireStatusRefused, Error: "message refused"})
	notifsAfterDup, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.owner.ID, false)
	require.NoError(t, err)
	t.Logf("user notices after second identical refused within 1h: %d", len(notifsAfterDup))
	assert.Len(t, notifsAfterDup, 2, "identical (outcome, reason) within the hour bucket must be suppressed")
}

// Live authz at notification: admin authors a trigger with a notify agent,
// then loses project membership. The agent sink must not deliver.
func TestTriggerNotify_AgentSinkLiveAuthzAfterRevocation(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	disp := &notifyTestDispatcher{}
	f.srv.SetDispatcher(disp)
	tr := p7aProbeTrigger(t, f, f.adminAuth, "p7a-revoke", &TriggerNotifySpec{AgentID: f.agentA.ID, UserNotice: boolPtr(false)})

	_, delErr := f.store.DeleteRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.admin.ID)
	require.NoError(t, delErr)

	f.srv.notifyTriggerFire(ctx, tr, p7aFire(f, tr), hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "message failed"})
	for _, c := range disp.getCalls() {
		assert.NotEqual(t, f.agentA.ID, c.Agent.ID, "revoked author's notify message must not be delivered")
	}
	fires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{ProjectID: f.projectID, TriggerID: tr.ID}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	for _, fr := range fires.Items {
		if fr.ActionType == store.TriggerActionNotify {
			t.Logf("notify row status=%s error=%q", fr.Status, fr.Error)
			assert.Equal(t, store.TriggerFireStatusRefused, fr.Status)
		}
	}
}

// O4: user notices must not be delivered to a creator who no longer holds
// trigger.read on the project.
func TestTriggerNotify_UserNoticeSkippedForRemovedProjectMember(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	fixedNow := time.Date(2026, 11, 27, 15, 10, 0, 0, time.UTC)
	f.srv.setFireNotifyClockForTest(func() time.Time { return fixedNow })

	tr := p7aProbeTrigger(t, f, f.adminAuth, "p7a-removed-member", &TriggerNotifySpec{UserNotice: boolPtr(true)})

	// Remove admin's project role bindings so they no longer hold trigger.read.
	_, err := f.store.DeleteRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, f.admin.ID)
	require.NoError(t, err)

	f.srv.notifyTriggerFire(ctx, tr, p7aFire(f, tr), hubfire.FireOutcome{Status: hubfire.FireStatusFailed, Error: "message failed"})

	notifs, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.admin.ID, false)
	require.NoError(t, err)
	assert.Empty(t, notifs, "removed project member must not receive trigger failure user notices")
}

// N3: sanitizeFireNotifyReason must truncate on a UTF-8 rune boundary.
func TestTriggerNotify_SanitizeReasonUTF8Boundary(t *testing.T) {
	// 45 four-byte runes = 180 bytes (> maxFireNotifyReasonBytes=120).
	raw := strings.Repeat("🔥", 45)
	got := sanitizeFireNotifyReason(hubfire.FireStatusFailed, raw)
	assert.True(t, utf8.ValidString(got), "truncated reason must remain valid UTF-8")
	assert.LessOrEqual(t, len(got), maxFireNotifyReasonBytes)
	assert.Equal(t, strings.Repeat("🔥", 30), got)

	// Offset by 1 ASCII byte so byte 120 falls inside a 4-byte rune.
	rawOffset := "a" + strings.Repeat("🔥", 45)
	gotOffset := sanitizeFireNotifyReason(hubfire.FireStatusFailed, rawOffset)
	assert.True(t, utf8.ValidString(gotOffset), "offset truncated reason must remain valid UTF-8")
	assert.LessOrEqual(t, len(gotOffset), maxFireNotifyReasonBytes)
	assert.Equal(t, "a"+strings.Repeat("🔥", 29), gotOffset)
}

// O4 (review 2): NoWake must suppress hub auto-wake even when IdleSuspend is
// enabled and the notify target carries an auto-waking SuspendReason (idle).
// The agent must not be resumed and the notify row must end skipped
// "target not running".
func TestTriggerNotify_NoWakeSuppressesIdleAutoWake(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()
	setIdleSuspendExperiment(t, f.srv, true)
	enableTriggersExperimentForTest(t, f.srv, true)
	t.Cleanup(f.srv.waitAutoWakeIdle)

	idleAgent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "idle-notify-target",
		Name:      "idle-notify-target",
		ProjectID: f.projectID,
		Phase:     string(state.PhaseRunning),
		OwnerID:   f.owner.ID,
	}
	require.NoError(t, f.store.CreateAgent(ctx, idleAgent))
	awSuspendFor(t, f.store, idleAgent, state.SuspendReasonIdle)
	require.Equal(t, autoWakeResume, f.srv.autoWakeModeOf(idleAgent),
		"fixture precondition: agent must qualify for auto-wake when NoWake is false")

	disp := &wakeTrackingDispatcher{}
	f.srv.SetDispatcher(disp)

	tr := p7aProbeTrigger(t, f, f.ownerAuth, "p7a-nowake-idle", &TriggerNotifySpec{
		AgentID:    idleAgent.ID,
		UserNotice: boolPtr(false),
	})

	f.srv.notifyTriggerFire(ctx, tr, p7aFire(f, tr), hubfire.FireOutcome{
		Status: hubfire.FireStatusFailed,
		Error:  "message failed",
	})

	disp.mu2.Lock()
	starts := len(disp.startCalls)
	msgs := len(disp.messageCalls)
	disp.mu2.Unlock()
	assert.Zero(t, starts, "notify with NoWake must not attempt to wake/resume an idle-suspended agent")
	assert.Zero(t, msgs, "notify with NoWake must not deliver to a suspended agent")

	afterAgent, err := f.store.GetAgent(ctx, idleAgent.ID)
	require.NoError(t, err)
	assert.Equal(t, string(state.PhaseSuspended), afterAgent.Phase, "agent phase must remain suspended")

	fires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{
		ProjectID: f.projectID,
		TriggerID: tr.ID,
	}, store.ListOptions{Limit: 20})
	require.NoError(t, err)
	var notifyRow *store.TriggerFire
	for i := range fires.Items {
		if fires.Items[i].ActionType == store.TriggerActionNotify && fires.Items[i].ActionIndex == store.TriggerFireActionIndexNotify {
			notifyRow = &fires.Items[i]
			break
		}
	}
	require.NotNil(t, notifyRow, "expected agent-sink notify row in trigger_fires")
	assert.Equal(t, store.TriggerFireStatusSkipped, notifyRow.Status)
	assert.Equal(t, trigger.ErrFireTargetNotRunning, notifyRow.Error)
}

// O5 (review 2): notify-agent authoring must be exactly as strict as
// message-action authoring for every principal: for each principal P, let A_P
// be the set of agents P can target with a message action. With a known-good
// action target, creating a trigger whose notify.agentId = T must succeed iff
// T is in A_P.
func TestTriggerNotify_AuthoringParityAcrossPrincipals(t *testing.T) {
	f := setupTriggersTestFixture(t)
	ctx := context.Background()

	otherAgent := &store.Agent{
		ID: api.NewUUID(), Slug: "rev2-other", Name: "rev2-other", ProjectID: f.otherProjID,
		Phase: string(state.PhaseRunning), OwnerID: f.owner.ID,
	}
	require.NoError(t, f.store.CreateAgent(ctx, otherAgent))

	targets := map[string]string{
		"target": f.targetAgent.ID, "agentA": f.agentA.ID, "agentB": f.agentB.ID,
		"agentNone": f.agentNone.ID, "otherProj": otherAgent.ID,
	}

	ownerEpRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name: "rev2-owner-ep", SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, ownerEpRec.Code, ownerEpRec.Body.String())
	var ownerEp WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(ownerEpRec.Body.Bytes(), &ownerEp))

	agentEpRec := f.doWebhookEndpoint(t, f.agentAAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
		Name: "rev2-agenta-ep", SignatureMode: store.WebhookSignatureModeScionV1,
	})
	require.Equal(t, http.StatusCreated, agentEpRec.Code, agentEpRec.Body.String())
	var agentEp WebhookEndpointCreatedResponse
	require.NoError(t, json.Unmarshal(agentEpRec.Body.Bytes(), &agentEp))

	projBoundary := TokenBoundary{Kind: BoundaryKindProject, ProjectID: f.projectID}
	principals := []struct {
		name string
		id   Identity
		ep   string
	}{
		{"owner", f.ownerAuth, ownerEp.ID},
		{"admin", f.adminAuth, ownerEp.ID},
		{"member", f.memberAuth, ownerEp.ID},
		{"viewer", f.viewerAuth, ownerEp.ID},
		{"agentA-baseline", f.agentAAuth, agentEp.ID},
		{"uat-full", scheduleTestUAT(t, f.ownerAuth, projBoundary, "trigger:create", "trigger:read", "webhook_endpoint:read", "agent:message"), ownerEp.ID},
		{"uat-no-message", scheduleTestUAT(t, f.ownerAuth, projBoundary, "trigger:create", "trigger:read", "webhook_endpoint:read"), ownerEp.ID},
	}

	n := 0
	create := func(p Identity, ep, action string, notify *TriggerNotifySpec) int {
		n++
		rec := f.doTrigger(t, p, "", http.MethodPost, CreateTriggerRequest{
			Name:   fmt.Sprintf("rev2-parity-%d", n),
			Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep},
			Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: action, Message: "hi"},
			Notify: notify,
		})
		if rec.Code == http.StatusCreated {
			var resp TriggerResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			_ = f.store.DeleteTrigger(ctx, resp.ID, 0)
		}
		return rec.Code
	}

	for _, p := range principals {
		allowed := map[string]bool{}
		good := ""
		for name, tid := range targets {
			code := create(p.id, p.ep, tid, nil)
			t.Logf("principal=%s message-action target=%s -> %d", p.name, name, code)
			if code == http.StatusCreated {
				allowed[name] = true
				good = tid
			}
		}
		if good == "" {
			t.Logf("principal=%s cannot author any message trigger; notify parity vacuous", p.name)
			continue
		}
		for name, tid := range targets {
			code := create(p.id, p.ep, good, &TriggerNotifySpec{AgentID: tid})
			t.Logf("principal=%s notify target=%s -> %d (message-action allowed=%v)", p.name, name, code, allowed[name])
			assert.Equal(t, allowed[name], code == http.StatusCreated,
				"principal=%s notify target=%s: notify authoring must match message authoring", p.name, name)
		}
	}
}

// L1 (ptone/scion#9804): hub-authored agent-sink failure notifications must
// skip trigger template rendering and deliver trigger names containing "${"
// verbatim (never refused as invalid template syntax and never expanding hub
// metadata or event attributes). The user-notice sink is also verbatim.
func TestTriggerNotify_AgentSinkVerbatimTemplateChars(t *testing.T) {
	cases := []struct {
		label string
		name  string
	}{
		{label: "unclosed-placeholder", name: "deploy ${oops"},
		{label: "trusted-placeholder", name: "${project.name}"},
		{label: "untrusted-placeholder", name: "${event.attributes.x}"},
	}

	for i, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			f := setupTriggersTestFixture(t)
			ctx := context.Background()
			fixedNow := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
			f.srv.setFireNotifyClockForTest(func() time.Time { return fixedNow })

			disp := &notifyTestDispatcher{}
			f.srv.SetDispatcher(disp)

			epRec := f.doWebhookEndpoint(t, f.ownerAuth, "", http.MethodPost, CreateWebhookEndpointRequest{
				Name: fmt.Sprintf("verbatim-ep-%d", i), SignatureMode: store.WebhookSignatureModeScionV1,
			})
			require.Equal(t, http.StatusCreated, epRec.Code, epRec.Body.String())
			var ep WebhookEndpointCreatedResponse
			require.NoError(t, json.Unmarshal(epRec.Body.Bytes(), &ep))

			trRec := f.doTrigger(t, f.ownerAuth, "", http.MethodPost, CreateTriggerRequest{
				Name:   tc.name,
				Source: TriggerSourceSpec{Kind: store.TriggerSourceKindWebhook, ID: ep.ID},
				Action: TriggerActionSpec{Type: store.TriggerActionMessage, AgentID: f.targetAgent.ID, Message: "hi"},
				Notify: &TriggerNotifySpec{
					UserNotice: boolPtr(true),
					AgentID:    f.agentA.ID,
				},
			})
			require.Equal(t, http.StatusCreated, trRec.Code, trRec.Body.String())
			var trResp TriggerResponse
			require.NoError(t, json.Unmarshal(trRec.Body.Bytes(), &trResp))
			tr, err := f.store.GetTrigger(ctx, trResp.ID)
			require.NoError(t, err)

			proj, err := f.store.GetProject(ctx, f.projectID)
			require.NoError(t, err)

			f.srv.notifyTriggerFire(ctx, tr, p7aFire(f, tr), hubfire.FireOutcome{
				Status: hubfire.FireStatusFailed,
				Error:  "message failed",
			})

			wantQuoted := fmt.Sprintf("%q", tc.name)

			// Agent sink: delivered verbatim, never refused, never expanded.
			calls := disp.getCalls()
			require.Len(t, calls, 1, "agent-sink notify for trigger %q must be delivered", tc.name)
			assert.Equal(t, f.agentA.ID, calls[0].Agent.ID)
			assert.Contains(t, calls[0].Message, wantQuoted, "agent-sink message must contain trigger name verbatim")
			if tc.name == "${project.name}" && proj.Name != "" {
				assert.NotContains(t, calls[0].Message, proj.Name, "agent-sink message must not expand ${project.name}")
			}

			fires, err := f.store.ListTriggerFires(ctx, store.TriggerFireFilter{
				ProjectID: f.projectID,
				TriggerID: tr.ID,
			}, store.ListOptions{Limit: 20})
			require.NoError(t, err)
			var agentNotifyRow *store.TriggerFire
			for j := range fires.Items {
				if fires.Items[j].ActionType == store.TriggerActionNotify && fires.Items[j].ActionIndex == store.TriggerFireActionIndexNotify {
					agentNotifyRow = &fires.Items[j]
					break
				}
			}
			require.NotNil(t, agentNotifyRow, "expected agent-sink notify row in trigger_fires")
			assert.Equal(t, store.TriggerFireStatusFired, agentNotifyRow.Status, "notify row must be fired, not refused")
			assert.Empty(t, agentNotifyRow.Error)

			// User-notice sink: unaffected and verbatim.
			notifs, err := f.store.GetNotifications(ctx, store.SubscriberTypeUser, f.owner.ID, false)
			require.NoError(t, err)
			require.Len(t, notifs, 1, "user-notice sink must emit 1 notice")
			assert.Contains(t, notifs[0].Message, wantQuoted, "user notice must contain trigger name verbatim")
		})
	}
}
