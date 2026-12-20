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
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	systemoneruntime "github.com/GoogleCloudPlatform/scion/pkg/systemone/runtime"
)

func mpgEnableSystemOne(t *testing.T, srv *Server, s store.Store, projectID, instanceName string, handler http.HandlerFunc) (*httptest.Server, *store.User) {
	t.Helper()
	ctx := context.Background()

	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.MessagePolicies, experiments.Decisions, experiments.SystemOne:
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg

	localBackend := secret.NewLocalBackend(s, "test-hub-id", "test-secret-signing-key")
	srv.SetSecretBackend(localBackend)
	srv.SetSystemOneADCForTesting(t, func(context.Context, []string) (*SystemOneADCCredentials, error) {
		return nil, egress.ErrAuth
	})

	tlsSrv := httptest.NewTLSServer(handler)
	t.Cleanup(tlsSrv.Close)

	srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithLoopbackServerForTesting(tlsSrv.URL, tlsSrv.Client()),
		),
	)

	admin, err := s.GetUser(ctx, hubConfigTokenUser(t, s, "mp-s1-admin-"+instanceName, store.SystemRoleSuperAdmin))
	require.NoError(t, err)

	createRec := doRequestAsUser(t, srv, admin, http.MethodPost, systemOneAdminPath, map[string]any{
		"name":    instanceName,
		"adapter": "typesafe",
		"model":   "jev-1.14.0",
		"auth":    map[string]any{"kind": "api_key", "apiKey": "sk-mp-s1-secret-canary-9988"},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())

	instRow, err := s.GetSystemOneInstanceByName(ctx, instanceName)
	require.NoError(t, err)
	instRow.Endpoint = tlsSrv.URL
	require.NoError(t, s.UpdateSystemOneInstance(ctx, instRow))
	if projectID != "" {
		_, _, err = s.AddProjectSystemOneInstance(ctx, projectID, instanceName)
		require.NoError(t, err)
	}

	return tlsSrv, admin
}

func mpgWaitForDecisionCount(t *testing.T, s store.Store, projectID string, want int) []store.MessagePolicyDecision {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		res, err := s.ListMessagePolicyDecisions(context.Background(), store.MessagePolicyDecisionFilter{
			ProjectID: projectID,
		}, store.ListOptions{Limit: 50})
		require.NoError(t, err)
		if len(res.Items) >= want {
			return res.Items
		}
		time.Sleep(15 * time.Millisecond)
	}
	res, err := s.ListMessagePolicyDecisions(context.Background(), store.MessagePolicyDecisionFilter{
		ProjectID: projectID,
	}, store.ListOptions{Limit: 50})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(res.Items), want, "timed out waiting for %d decision rows", want)
	return res.Items
}

func TestMessagePolicySystemOne_AuthoringMatrixAndPolicyTest(t *testing.T) {
	f := newMPHFixture(t, true)
	var providerCalls atomic.Int32
	mpgEnableSystemOne(t, f.srv, f.s, f.project, "ts-authoring", func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "jev-1.14.0",
			"answers": {"asks_choice": {"type": "noul", "noul": 0.92}},
			"usage": {"input_tokens": 18, "output_tokens": 1}
		}`))
	})

	base := f.basePath()
	decodeErr := func(rec *httptest.ResponseRecorder) APIError {
		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp.Error
	}

	validS1Rule := `{
		"dialect": "system_one",
		"inputs": ["message.body"],
		"on_oversize": "reject",
		"spec": {
			"version": 1,
			"binding": {"instance": "ts-authoring"},
			"questions": [{"id": "asks_choice", "type": "binary", "instructions": "Does the message ask the recipient to choose among alternatives?"}]
		}
	}`

	// Legacy system_one_rule is rejected with 400 validation_error across POST, PATCH, and /test with 0 provider calls.
	rec := mphSessionDo(t, f.srv, f.owner, http.MethodPost, base, map[string]any{
		"name":            "prose-choices-s1",
		"mode":            store.MessagePolicyModeShadow,
		"scope":           map[string]any{"surfaces": []string{store.MessagePolicySurfaceAgentToUser}},
		"system_one_rule": validS1Rule,
		"on_uncertain":    store.MessagePolicyOutcomeAdmit,
		"on_failed":       store.MessagePolicyOutcomeReject,
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	apiErr := decodeErr(rec)
	assert.Equal(t, messagepolicy.ErrCodeValidation, apiErr.Code)
	assert.Equal(t, "system_one_rule", apiErr.Details["field"])

	// Seed a chain System One row and verify PATCH still refuses retired system_one_rule.
	seeded := &store.MessagePolicy{
		ProjectID:     f.project,
		Name:          "seeded-chain-s1",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         testChainSpec(`judgment_flags.asks_choice`, validS1Rule, "", ""),
		SystemOneRefs: []string{"ts-authoring"},
		OnUncertain:   store.MessagePolicyOutcomeAdmit,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	require.NoError(t, f.s.CreateMessagePolicy(context.Background(), seeded))

	patchRec := mphSessionDo(t, f.srv, f.owner, http.MethodPatch, base+"/"+seeded.ID, map[string]any{
		"system_one_rule": "",
	})
	require.Equal(t, http.StatusBadRequest, patchRec.Code, patchRec.Body.String())
	assert.Equal(t, "system_one_rule", decodeErr(patchRec).Details["field"])
	assert.Zero(t, providerCalls.Load(), "rejected legacy authoring must make 0 provider calls")
}

func TestMessagePolicySystemOne_ShadowDeliveryAndContentFreeProjection(t *testing.T) {
	f := newMpgFixture(t, true)
	const bodyCanary = "SHADOW_CONFIDENTIAL_BODY_CANARY_7711"

	var providerCalls atomic.Int32
	mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-shadow", func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "jev-1.14.0",
			"answers": {"asks_choice": {"type": "noul", "noul": 0.91}},
			"usage": {"input_tokens": 22, "output_tokens": 1}
		}`))
	})

	pol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "shadow-prose-choices",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         testChainSpec(`recipient.kind != "agent" && !message.has_choices && judgment_flags.asks_choice`, `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"ts-shadow"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Does the message ask the recipient to choose among alternatives?"}]}}`, "Prose choice menu detected.", "Resend with --choices-file."),
		SystemOneRefs: []string{"ts-shadow"},
		OnUncertain:   store.MessagePolicyOutcomeAdmit,
		OnFailed:      store.MessagePolicyOutcomeAdmit,
	}
	seedChainPolicy(t, context.Background(), f.s, pol)

	rr := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Would you like option A or option B? " + bodyCanary,
	})
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Equal(t, 1, f.recordChannel.count(), "shadow policy must deliver message")

	decisions := mpgWaitForDecisionCount(t, f.s, f.project.ID, 1)
	require.Len(t, decisions, 1)
	dec := decisions[0]
	assert.Equal(t, store.MessagePolicyActionShadow, dec.Action)
	assert.Equal(t, store.MessagePolicyClassViolation, dec.Class)
	assert.NotEmpty(t, dec.MessageID)
	assert.Equal(t, int32(1), providerCalls.Load())

	require.NotEmpty(t, dec.Evaluation)
	evalJSON := string(dec.Evaluation)
	assert.NotContains(t, evalJSON, bodyCanary, "decision evaluation must never contain message body")
	assert.NotContains(t, evalJSON, `"sha256":`, "decision evaluation must omit input sha256")
	assert.NotContains(t, evalJSON, "sk-mp-s1-secret", "decision evaluation must never contain secrets")

	var proj messagepolicy.EvaluationProjection
	require.NoError(t, json.Unmarshal(dec.Evaluation, &proj))
	assert.Equal(t, "success", proj.Class)
	assert.Equal(t, "jev-1.14.0", proj.ConfiguredModel)
	assert.Equal(t, "ts-shadow", proj.Instance)
	assert.False(t, proj.Truncated)
	require.Contains(t, proj.Answers, "asks_choice")
	require.NotNil(t, proj.Answers["asks_choice"].Bool)
	assert.True(t, *proj.Answers["asks_choice"].Bool)
}

func TestMessagePolicySystemOne_EnforceOutcomesAndFailClosedMatrix(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	// Handler mode:
	// 0 = asks_choice true (violation)
	// 1 = choice abstained (uncertain)
	// 2 = provider 503 unavailable (failed)
	// 3 = slow hang for timeout (failed: timeout)
	// 4 = choice label "out_of_scope" (violation with label template substitution)
	var handlerMode atomic.Int32
	var providerCalls atomic.Int32

	_, admin := mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-enforce", func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		switch handlerMode.Load() {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "jev-1.14.0",
				"answers": {
					"topic": {
						"type": "choice",
						"choice": "unsure",
						"confidence": 0.7,
						"probabilities": {"in_scope": 0.1, "out_of_scope": 0.1, "unsure": 0.8}
					}
				},
				"usage": {"input_tokens": 12, "output_tokens": 1}
			}`))
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error": "SECRET_UPSTREAM_ERROR_TEXT_DO_NOT_ECHO"}`))
		case 3:
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			w.WriteHeader(http.StatusGatewayTimeout)
		case 4:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "jev-1.14.0",
				"answers": {
					"topic": {
						"type": "choice",
						"choice": "out_of_scope",
						"confidence": 0.85,
						"probabilities": {"in_scope": 0.05, "out_of_scope": 0.90, "unsure": 0.05}
					}
				},
				"usage": {"input_tokens": 12, "output_tokens": 1}
			}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "jev-1.14.0",
				"answers": {"asks_choice": {"type": "noul", "noul": 0.94}},
				"usage": {"input_tokens": 18, "output_tokens": 1}
			}`))
		}
	})

	proseRule := `{"dialect":"system_one","inputs":["message.body"],"on_oversize":"reject","spec":{"version":1,"binding":{"instance":"ts-enforce"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Does the message ask the recipient to choose among alternatives?"}]}}`
	topicRule := `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"ts-enforce"},"questions":[{"id":"topic","type":"choice","instructions":"Topic?","options":[{"id":"in_scope","description":"In scope"},{"id":"out_of_scope","description":"Out of scope"},{"id":"unsure","description":"Unsure","abstain":true}]}]}}`

	// 1. Prose-choices enforce violation -> 422 with policy reason/remediation; structured choices -> 200.
	prosePol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "a-prose-choices",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         testChainSpec(`recipient.kind != "agent" && !message.has_choices && judgment_flags.asks_choice`, proseRule, "Policy {policy}: prose choices are not allowed.", "Resend with --choices-file."),
		SystemOneRefs: []string{"ts-enforce"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, prosePol)

	handlerMode.Store(0)
	f.recordChannel.reset()
	rr := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Pick A or B please.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	assert.Zero(t, f.recordChannel.count(), "rejected message must not be delivered")
	var errResp ErrorResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &errResp))
	assert.Equal(t, string(MessageDenialPolicyRejected), errResp.Error.Code)
	assert.Equal(t, "Policy a-prose-choices: prose choices are not allowed.", errResp.Error.Message)
	assert.Equal(t, "a-prose-choices", errResp.Error.Details["policy"])
	assert.Equal(t, "violation", errResp.Error.Details["class"])
	assert.Equal(t, "Resend with --choices-file.", errResp.Error.Details["remediation"])

	// Structured decisions satisfies !message.has_choices == false -> admitted!
	var structuredDecisions []messages.DecisionInput
	require.NoError(t, json.Unmarshal([]byte(mpgOneDecision), &structuredDecisions))
	rrOK := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Please decide.",
		Decisions: structuredDecisions,
	})
	require.Equal(t, http.StatusOK, rrOK.Code, rrOK.Body.String())
	assert.Equal(t, 1, f.recordChannel.count())

	// 2. Oversize reject -> Failed{input_too_large} with 0 provider calls -> 422.
	// Use multi-byte UTF-8 runes (9000 runes <= 16000 char ingress cap, 18000 bytes > 16384 byte field cap).
	callsBeforeOversize := providerCalls.Load()
	rrBig := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       strings.Repeat("é", 9000),
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrBig.Code, rrBig.Body.String())
	assert.Equal(t, callsBeforeOversize, providerCalls.Load(), "oversize reject must make 0 provider calls")
	var bigErr ErrorResponse
	require.NoError(t, json.Unmarshal(rrBig.Body.Bytes(), &bigErr))
	assert.Equal(t, "failed", bigErr.Error.Details["class"])
	oversizeDecs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
		Class:     store.MessagePolicyClassFailed,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.NotEmpty(t, oversizeDecs.Items)
	assert.Equal(t, string(systemoneprovider.FailInputTooLarge), oversizeDecs.Items[0].CELErrorReason)

	// 3. Provider error (503) -> Failed{unavailable} -> 422 without leaking upstream error text.
	handlerMode.Store(2)
	rrFail := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Normal message during outage.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrFail.Code, rrFail.Body.String())
	assert.NotContains(t, rrFail.Body.String(), "SECRET_UPSTREAM_ERROR_TEXT", "provider error text must never leak to sender")

	// Per-reason override: on_failed_reasons["unavailable"] = "admit" overrides on_failed="reject"!
	prosePol.OnFailedReasons = map[string]string{
		string(systemoneprovider.FailUnavailable): store.MessagePolicyOutcomeAdmit,
	}
	require.NoError(t, f.s.UpdateMessagePolicy(ctx, prosePol))
	rrOverride := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Normal message admitted by per-reason override.",
	})
	require.Equal(t, http.StatusOK, rrOverride.Code, rrOverride.Body.String())

	// 4. Timeout -> Failed{timeout} -> 422 (on_failed=reject, timeout not overridden).
	f.srv.messagePolicyGate.newSystemOneBudget = func() time.Duration { return 120 * time.Millisecond }
	handlerMode.Store(3)
	rrTimeout := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Slow provider call.",
	})
	f.srv.messagePolicyGate.newSystemOneBudget = nil
	require.Equal(t, http.StatusUnprocessableEntity, rrTimeout.Code, rrTimeout.Body.String())
	var timeoutErr ErrorResponse
	require.NoError(t, json.Unmarshal(rrTimeout.Body.Bytes(), &timeoutErr))
	assert.Equal(t, "failed", timeoutErr.Error.Details["class"])

	// 5. on_uncertain reject vs admit + choice label template substitution + mixed CEL + shadow.
	require.NoError(t, f.s.DeleteMessagePolicy(ctx, prosePol.ID))
	topicPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "b-topic-check",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         testChainSpec(`judgment_labels.topic == "out_of_scope"`, topicRule, "Message classified as {judgment.topic} by {policy}.", "Keep messages on topic."),
		SystemOneRefs: []string{"ts-enforce"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, topicPol)

	// Mixed CEL enforce policy (passes for normal body, rejects on "FORBIDDEN_CEL") + shadow policy (never blocks).
	celPol := &store.MessagePolicy{
		ProjectID: f.project.ID,
		Name:      "a-cel-check",
		Enabled:   true,
		Mode:      store.MessagePolicyModeEnforce,
		Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:     testChainSpec(`message.body.contains("FORBIDDEN_CEL")`, "", "CEL policy rejected message.", ""),
		OnFailed:  store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, celPol)

	shadowPol := &store.MessagePolicy{
		ProjectID: f.project.ID,
		Name:      "z-shadow-always",
		Enabled:   true,
		Mode:      store.MessagePolicyModeShadow,
		Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:     testChainSpec(`true`, "", "Shadow only.", ""),
		OnFailed:  store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, shadowPol)

	// 5a. Uncertain with on_uncertain=reject -> 422 class=uncertain.
	handlerMode.Store(1)
	rrUncRej := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Ambiguous topic message.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrUncRej.Code, rrUncRej.Body.String())
	var uncErr ErrorResponse
	require.NoError(t, json.Unmarshal(rrUncRej.Body.Bytes(), &uncErr))
	assert.Equal(t, "uncertain", uncErr.Error.Details["class"])

	// 5b. Uncertain with on_uncertain=admit -> 200 (shadow policy still never blocks!).
	topicPol.OnUncertain = store.MessagePolicyOutcomeAdmit
	require.NoError(t, f.s.UpdateMessagePolicy(ctx, topicPol))
	rrUncAdmit := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Ambiguous topic message admitted.",
	})
	require.Equal(t, http.StatusOK, rrUncAdmit.Code, rrUncAdmit.Body.String())

	// 5c. Label template substitution with policy-authored choice ID ("out_of_scope").
	handlerMode.Store(4)
	rrLabel := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Off-topic chatter.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrLabel.Code, rrLabel.Body.String())
	var lblErr ErrorResponse
	require.NoError(t, json.Unmarshal(rrLabel.Body.Bytes(), &lblErr))
	assert.Equal(t, "Message classified as out_of_scope by b-topic-check.", lblErr.Error.Message)

	// 5d. Mixed CEL + System One: CEL policy "a-cel-check" comes first in name order and determines 422 body.
	rrMixed := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "FORBIDDEN_CEL and off-topic.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrMixed.Code, rrMixed.Body.String())
	var mixErr ErrorResponse
	require.NoError(t, json.Unmarshal(rrMixed.Body.Bytes(), &mixErr))
	assert.Equal(t, "a-cel-check", mixErr.Error.Details["policy"])

	// 5b (O3). Disabled allowlisted instance -> Failed{no_eligible_instance} with 0 provider calls -> 422.
	instRow, gErr := f.s.GetSystemOneInstanceByName(ctx, "ts-enforce")
	require.NoError(t, gErr)
	instRow.Enabled = false
	require.NoError(t, f.s.UpdateSystemOneInstance(ctx, instRow))

	callsBeforeDisabled := providerCalls.Load()
	rrDisabled := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Message while instance is disabled.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrDisabled.Code, rrDisabled.Body.String())
	assert.Equal(t, callsBeforeDisabled, providerCalls.Load(), "disabled instance must make 0 provider calls")
	var disErr ErrorResponse
	require.NoError(t, json.Unmarshal(rrDisabled.Body.Bytes(), &disErr))
	assert.Equal(t, "failed", disErr.Error.Details["class"])
	assert.Equal(t, "b-topic-check", disErr.Error.Details["policy"])
	disDecs, dErr := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
		PolicyID:  topicPol.ID,
	}, store.ListOptions{Limit: 1})
	require.NoError(t, dErr)
	require.NotEmpty(t, disDecs.Items)
	assert.Equal(t, string(systemoneprovider.FailNoEligibleInstance), disDecs.Items[0].CELErrorReason)

	// Re-enable before step 6 tests deletion.
	instRow.Enabled = true
	require.NoError(t, f.s.UpdateSystemOneInstance(ctx, instRow))

	// 6. Removed/disabled instance -> Failed{no_eligible_instance} with 0 provider calls -> 422.
	delRec := doRequestAsUser(t, f.srv, admin, http.MethodDelete, systemOneAdminPath+"/ts-enforce", nil)
	require.Equal(t, http.StatusNoContent, delRec.Code, delRec.Body.String())

	callsBeforeRemoved := providerCalls.Load()
	rrRemoved := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Message after instance removal.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrRemoved.Code, rrRemoved.Body.String())
	assert.Equal(t, callsBeforeRemoved, providerCalls.Load(), "removed instance must make 0 provider calls")
	var remErr ErrorResponse
	require.NoError(t, json.Unmarshal(rrRemoved.Body.Bytes(), &remErr))
	assert.Equal(t, "failed", remErr.Error.Details["class"])
	assert.Equal(t, "b-topic-check", remErr.Error.Details["policy"])
}

func TestMessagePolicySystemOne_I3AuthorizedProjectIDAndProjectScopedSecret(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.MessagePolicies, experiments.Decisions, experiments.SystemOne:
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	f.srv.experiments = reg

	localBackend := secret.NewLocalBackend(f.s, "test-hub-id", "test-secret-signing-key")
	f.srv.SetSecretBackend(localBackend)
	f.srv.SetSystemOneADCForTesting(t, func(context.Context, []string) (*SystemOneADCCredentials, error) {
		return nil, egress.ErrAuth
	})

	admin, err := f.s.GetUser(ctx, hubConfigTokenUser(t, f.s, "mp-i3-admin", store.SystemRoleSuperAdmin))
	require.NoError(t, err)

	const projAPIKey = "AIza-mp-i3-project-secret-canary-4455"
	const projBAPIKey = "AIza-mp-i3-project-B-conflict-9999"
	_, _, err = f.srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:       systemoneprovider.DefaultGeminiAPIKeySecretName,
		Value:      projAPIKey,
		SecretType: store.SecretTypeEnvironment,
		Scope:      store.ScopeProject,
		ScopeID:    f.project.ID,
	})
	require.NoError(t, err)

	// O1: Seed a second project B with a same-named project secret holding a different value.
	projB := &store.Project{
		ID:   tid("proj-i3-conflict-b"),
		Name: "I3 Conflict Project B",
		Slug: "i3-conflict-project-b",
	}
	require.NoError(t, f.s.CreateProject(ctx, projB))
	_, _, err = f.srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:       systemoneprovider.DefaultGeminiAPIKeySecretName,
		Value:      projBAPIKey,
		SecretType: store.SecretTypeEnvironment,
		Scope:      store.ScopeProject,
		ScopeID:    projB.ID,
	})
	require.NoError(t, err)

	var (
		providerCalls atomic.Int32
		seenKeyHeader string
	)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		seenKeyHeader = r.Header.Get("x-goog-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {"asks_choice": {"type": "noul", "noul": 0.96, "confidence": 0.96}},
			"usage": {"total_input_tokens": 16, "total_output_tokens": 0, "total_tokens": 16}
		}`))
	}))
	t.Cleanup(tlsSrv.Close)

	f.srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithDialerForTesting(hubDialectPublicResolver{}, hubDialectTargetDialer{targetAddr: tlsSrv.Listener.Addr().String()}),
			egress.WithTLSConfigForTesting(&tls.Config{InsecureSkipVerify: true}), //nolint:gosec // offline test TLS server
		),
	)

	createRec := doRequestAsUser(t, f.srv, admin, http.MethodPost, systemOneAdminPath, map[string]any{
		"name":    "gemini-i3-mp",
		"adapter": "gemini_decisions",
		"model":   "gemini-2.5-flash",
		"auth": map[string]any{
			"kind": "api_key",
			"secretRef": map[string]any{
				"name":  systemoneprovider.DefaultGeminiAPIKeySecretName,
				"scope": systemoneprovider.SecretScopeProject,
			},
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	_, _, err = f.s.AddProjectSystemOneInstance(ctx, f.project.ID, "gemini-i3-mp")
	require.NoError(t, err)

	pol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "i3-proj-secret-policy",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         testChainSpec(`!message.has_choices && judgment_flags.asks_choice`, `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"gemini-i3-mp"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Asks choice?"}]}}`, "Rejected via I3 project-scoped secret.", ""),
		SystemOneRefs: []string{"gemini-i3-mp"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, pol)

	rr := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Choose A or B?",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	assert.Equal(t, int32(1), providerCalls.Load())
	assert.Equal(t, projAPIKey, seenKeyHeader, "message_policy gate must forward the message's authorized ProjectID so project-scoped secrets resolve")

	decisions := mpgWaitForDecisionCount(t, f.s, f.project.ID, 1)
	require.Len(t, decisions, 1)
	assert.NotContains(t, string(decisions[0].Evaluation), projAPIKey, "decision evaluation must never contain project secret")
	var proj messagepolicy.EvaluationProjection
	require.NoError(t, json.Unmarshal(decisions[0].Evaluation, &proj))
	assert.Equal(t, "success", proj.Class)
	assert.Equal(t, "gemini-i3-mp", proj.Instance)

	// O1: Even when the caller's token claims a conflicting ProjectID (projB.ID),
	// the gate MUST derive ProjectID from the stored agent record (f.project.ID)
	// and resolve project A's secret, NEVER project B's same-named secret.
	_, _, err = f.s.AddProjectSystemOneInstance(ctx, projB.ID, "gemini-i3-mp")
	require.NoError(t, err)
	seenKeyHeader = ""
	rawBody, err := json.Marshal(OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Conflicting token claim test: choose A or B?",
	})
	require.NoError(t, err)
	conflictReq := httptest.NewRequest(http.MethodPost,
		"/api/v1/projects/"+f.project.ID+"/agents/"+f.sender.ID+"/outbound-message",
		bytes.NewReader(rawBody))
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictReq = conflictReq.WithContext(contextWithIdentity(conflictReq.Context(), &agentIdentityWrapper{&AgentTokenClaims{
		Claims:    jwt.Claims{Subject: f.sender.ID},
		ProjectID: projB.ID, // conflicting claim!
		Ancestry:  f.sender.Ancestry,
	}}))
	conflictRec := httptest.NewRecorder()
	f.srv.handleAgentOutboundMessage(conflictRec, conflictReq, f.sender.ID)
	require.Equal(t, http.StatusUnprocessableEntity, conflictRec.Code, conflictRec.Body.String())
	assert.Equal(t, int32(2), providerCalls.Load())
	assert.Equal(t, projAPIKey, seenKeyHeader, "stored agent ProjectID (A) must win over conflicting token claim (B)")
	assert.NotEqual(t, projBAPIKey, seenKeyHeader)
}

type mpCountingSecretBackend struct {
	secret.SecretBackend
	getCalls atomic.Int32
}

func (c *mpCountingSecretBackend) Get(ctx context.Context, key, scope, scopeID string) (*secret.SecretWithValue, error) {
	c.getCalls.Add(1)
	return c.SecretBackend.Get(ctx, key, scope, scopeID)
}

func TestMessagePolicySystemOne_FullBodyLimitsRunBeforeCredentialIO(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.MessagePolicies, experiments.Decisions, experiments.SystemOne:
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	f.srv.experiments = reg

	innerBackend := secret.NewLocalBackend(f.s, "test-hub-id", "test-secret-signing-key")
	countingSecrets := &mpCountingSecretBackend{SecretBackend: innerBackend}
	f.srv.SetSecretBackend(countingSecrets)

	var (
		adcMints      atomic.Int32
		providerCalls atomic.Int32
	)
	f.srv.SetSystemOneADCForTesting(t, func(context.Context, []string) (*SystemOneADCCredentials, error) {
		adcMints.Add(1)
		return &SystemOneADCCredentials{
			TokenSource: oauth2.StaticTokenSource(&oauth2.Token{
				AccessToken: "ya29.test-adc",
				TokenType:   "Bearer",
			}),
			CredentialType: "service_account",
		}, nil
	})

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {"asks_choice": {"type": "noul", "noul": 0.91, "confidence": 0.91}},
			"usage": {"total_input_tokens": 20, "total_output_tokens": 0, "total_tokens": 20}
		}`))
	}))
	t.Cleanup(tlsSrv.Close)

	f.srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithDialerForTesting(hubDialectPublicResolver{}, hubDialectTargetDialer{targetAddr: tlsSrv.Listener.Addr().String()}),
			egress.WithTLSConfigForTesting(&tls.Config{InsecureSkipVerify: true}), //nolint:gosec // offline test TLS server
		),
	)

	adminID := hubConfigTokenUser(t, f.s, "mp-oversize-admin", store.SystemRoleSuperAdmin)
	admin, err := f.s.GetUser(ctx, adminID)
	require.NoError(t, err)

	_, _, err = innerBackend.Set(ctx, &secret.SetSecretInput{
		Name:       systemoneprovider.DefaultGeminiAPIKeySecretName,
		Value:      "AIza-oversize-project-key",
		SecretType: store.SecretTypeEnvironment,
		Scope:      store.ScopeProject,
		ScopeID:    f.project.ID,
	})
	require.NoError(t, err)

	createRec := doRequestAsUser(t, f.srv, admin, http.MethodPost, systemOneAdminPath, map[string]any{
		"name":    "gemini-oversize",
		"adapter": "gemini_decisions",
		"model":   "gemini-2.5-flash",
		"auth": map[string]any{
			"kind":      "api_key",
			"secretRef": map[string]any{"name": systemoneprovider.DefaultGeminiAPIKeySecretName, "scope": systemoneprovider.SecretScopeProject},
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	_, _, err = f.s.AddProjectSystemOneInstance(ctx, f.project.ID, "gemini-oversize")
	require.NoError(t, err)

	// Oversize body: 9000 'é' runes (<= 16000 rune ingress limit, 18000 bytes > 16384 byte field limit).
	oversizeBody := strings.Repeat("é", 9000)

	// 1. on_oversize: reject -> input_too_large BEFORE any secret lookup, ADC mint, or provider call.
	rejectPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "a-s1-oversize-reject",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         testChainSpec(`judgment_flags.asks_choice`, `{"dialect":"system_one","inputs":["message.body"],"on_oversize":"reject","spec":{"version":1,"binding":{"instance":"gemini-oversize"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Check."}]}}`, "Oversize rejected.", ""),
		SystemOneRefs: []string{"gemini-oversize"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, rejectPol)

	// CEL-only policy on the same send keeps exact M1 body_truncated behavior.
	celPol := &store.MessagePolicy{
		ProjectID: f.project.ID,
		Name:      "b-cel-only",
		Enabled:   true,
		Mode:      store.MessagePolicyModeEnforce,
		Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:     testChainSpec(`false`, "", "", ""),
		OnFailed:  store.MessagePolicyOutcomeAdmit,
	}
	seedChainPolicy(t, ctx, f.s, celPol)

	sBefore := countingSecrets.getCalls.Load()
	mBefore := adcMints.Load()
	pBefore := providerCalls.Load()

	rr := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       oversizeBody,
	})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	assert.Equal(t, sBefore, countingSecrets.getCalls.Load(), "on_oversize: reject must fail BEFORE secret lookup")
	assert.Equal(t, mBefore, adcMints.Load(), "on_oversize: reject must fail BEFORE ADC token mint")
	assert.Equal(t, pBefore, providerCalls.Load(), "on_oversize: reject must fail BEFORE provider call")

	decs, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
	}, store.ListOptions{Limit: 10})
	require.NoError(t, err)
	require.Len(t, decs.Items, 2)
	reasonsByPolicy := map[string]string{}
	for _, d := range decs.Items {
		reasonsByPolicy[d.PolicyName] = d.CELErrorReason
	}
	assert.Equal(t, string(systemoneprovider.FailInputTooLarge), reasonsByPolicy["a-s1-oversize-reject"])
	assert.Equal(t, messagepolicy.ReasonBodyTruncated, reasonsByPolicy["b-cel-only"])

	// 2. on_oversize: truncate -> truncates UTF-8 cleanly and records Truncated: true in provenance.
	rejectPol.Chain.Steps[0].SystemOne = json.RawMessage(`{"dialect":"system_one","inputs":["message.body"],"on_oversize":"truncate","spec":{"version":1,"binding":{"instance":"gemini-oversize"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Check."}]}}`)
	require.NoError(t, f.s.UpdateMessagePolicy(ctx, rejectPol))

	rrTrunc := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       oversizeBody,
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrTrunc.Code, rrTrunc.Body.String())
	assert.Equal(t, pBefore+1, providerCalls.Load())

	decs2, err := f.s.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{
		ProjectID: f.project.ID,
		PolicyID:  rejectPol.ID,
	}, store.ListOptions{Limit: 5})
	require.NoError(t, err)
	require.NotEmpty(t, decs2.Items)
	var proj messagepolicy.EvaluationProjection
	require.NoError(t, json.Unmarshal(decs2.Items[0].Evaluation, &proj))
	assert.True(t, proj.Truncated, "oversize truncate must record truncated=true in EvaluationProjection")
	require.Len(t, proj.InputFields, 1)
	assert.True(t, proj.InputFields[0].Truncated)
}

func TestMessagePolicySystemOne_P2bAllowlistAndCapacityEnforcement(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	var active []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.MessagePolicies, experiments.Decisions, experiments.SystemOne:
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	f.srv.experiments = reg

	innerBackend := secret.NewLocalBackend(f.s, "test-hub-id", "test-secret-signing-key")
	countingSecrets := &mpCountingSecretBackend{SecretBackend: innerBackend}
	f.srv.SetSecretBackend(countingSecrets)
	f.srv.SetSystemOneADCForTesting(t, func(context.Context, []string) (*SystemOneADCCredentials, error) {
		return nil, egress.ErrAuth
	})

	var providerCalls atomic.Int32
	var holdNext atomic.Bool
	inFlightEntered := make(chan struct{}, 4)
	releaseInFlight := make(chan struct{})

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		if holdNext.CompareAndSwap(true, false) {
			inFlightEntered <- struct{}{}
			select {
			case <-releaseInFlight:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {"asks_choice": {"type": "noul", "noul": 0.04, "confidence": 0.96}},
			"usage": {"total_input_tokens": 14, "total_output_tokens": 6, "total_tokens": 20}
		}`))
	}))
	t.Cleanup(tlsSrv.Close)

	// Short admission wait so capacity rejection is fast and deterministic.
	f.srv.config.SystemOneAdmissionWait = 25 * time.Millisecond
	f.srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithDialerForTesting(hubDialectPublicResolver{}, hubDialectTargetDialer{targetAddr: tlsSrv.Listener.Addr().String()}),
			egress.WithTLSConfigForTesting(&tls.Config{InsecureSkipVerify: true}), //nolint:gosec // offline test TLS server
		),
	)

	adminID := hubConfigTokenUser(t, f.s, "mp-p2b-admin", store.SystemRoleSuperAdmin)
	admin, err := f.s.GetUser(ctx, adminID)
	require.NoError(t, err)

	owner := projectOpsUser(t, f.s, "mp-p2b-owner", false)
	projectOpsGrant(t, f.s, owner, f.project.ID, store.ProjectRoleOwner)

	_, _, err = innerBackend.Set(ctx, &secret.SetSecretInput{
		Name:       systemoneprovider.DefaultGeminiAPIKeySecretName,
		Value:      "AIza-p2b-project-key",
		SecretType: store.SecretTypeEnvironment,
		Scope:      store.ScopeProject,
		ScopeID:    f.project.ID,
	})
	require.NoError(t, err)

	// Create a System One instance with maxInFlight=1 and a project-scoped named secret ref.
	// Initially it is NOT on f.project's allowlist (empty by default).
	createInstRec := doRequestAsUser(t, f.srv, admin, http.MethodPost, systemOneAdminPath, map[string]any{
		"name":    "gemini-p2b",
		"adapter": "gemini_decisions",
		"model":   "gemini-2.5-flash",
		"limits":  map[string]any{"maxInFlight": 1},
		"auth": map[string]any{
			"kind":      "api_key",
			"secretRef": map[string]any{"name": systemoneprovider.DefaultGeminiAPIKeySecretName, "scope": systemoneprovider.SecretScopeProject},
		},
	})
	require.Equal(t, http.StatusCreated, createInstRec.Code, createInstRec.Body.String())

	allowlistPath := "/api/v1/projects/" + f.project.ID + "/system-one/instances/gemini-p2b"
	s1Rule := `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"gemini-p2b"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Asks choice?"}]}}`

	// Seed existing old-format shadow and enforce policies directly in the store
	// (runtime allowlist and capacity enforcement remain active for existing rows).
	shadowCreated := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "a-p2b-shadow",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         testChainSpec(`judgment_flags.asks_choice`, s1Rule, "", ""),
		SystemOneRefs: []string{"gemini-p2b"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, shadowCreated)

	enforceCreated := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "b-p2b-enforce",
		Enabled:       false,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         testChainSpec(`judgment_flags.asks_choice`, s1Rule, "Policy failed.", ""),
		SystemOneRefs: []string{"gemini-p2b"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, enforceCreated)

	setEnabled := func(policyID string, on bool) {
		p, gErr := f.s.GetMessagePolicy(ctx, policyID)
		require.NoError(t, gErr)
		p.Enabled = on
		require.NoError(t, f.s.UpdateMessagePolicy(ctx, p))
	}

	// gemini-p2b is NOT on the project allowlist -> immediate no_eligible_instance
	// with 0 provider requests AND 0 secret reads across shadow and enforce.

	t.Run("allowlist_refusal_shadow", func(t *testing.T) {
		s0 := countingSecrets.getCalls.Load()
		p0 := providerCalls.Load()

		rr := f.sendOutbound(t, OutboundMessageRequest{
			Recipient: "user:" + f.alice.Email,
			Msg:       "Shadow send while unlisted.",
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		decs := mpgWaitForDecisionCount(t, f.s, f.project.ID, 1)
		assert.Equal(t, store.MessagePolicyModeShadow, decs[0].Mode)
		assert.Equal(t, store.MessagePolicyClassFailed, decs[0].Class)
		assert.Equal(t, string(systemoneprovider.FailNoEligibleInstance), decs[0].CELErrorReason)
		assert.Equal(t, s0, countingSecrets.getCalls.Load(), "shadow allowlist refusal must make 0 secret reads")
		assert.Equal(t, p0, providerCalls.Load(), "shadow allowlist refusal must make 0 provider requests")
	})

	t.Run("allowlist_refusal_enforce", func(t *testing.T) {
		setEnabled(shadowCreated.ID, false)
		setEnabled(enforceCreated.ID, true)

		s0 := countingSecrets.getCalls.Load()
		p0 := providerCalls.Load()

		rr := f.sendOutbound(t, OutboundMessageRequest{
			Recipient: "user:" + f.alice.Email,
			Msg:       "Enforce send while unlisted.",
		})
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
		decs := mpgWaitForDecisionCount(t, f.s, f.project.ID, 2)
		var enfDec *store.MessagePolicyDecision
		for i := range decs {
			if decs[i].PolicyID == enforceCreated.ID {
				enfDec = &decs[i]
				break
			}
		}
		require.NotNil(t, enfDec)
		assert.Equal(t, store.MessagePolicyClassFailed, enfDec.Class)
		assert.Equal(t, string(systemoneprovider.FailNoEligibleInstance), enfDec.CELErrorReason)
		assert.Equal(t, store.MessagePolicyActionRejected, enfDec.Action)
		assert.Equal(t, s0, countingSecrets.getCalls.Load(), "enforce allowlist refusal must make 0 secret reads")
		assert.Equal(t, p0, providerCalls.Load(), "enforce allowlist refusal must make 0 provider requests")
	})

	// 4. Allowlist gemini-p2b and saturate its maxInFlight=1 slot -> capacity
	//    rejection across enforce and shadow with 0 additional provider requests.
	reAllowRec := mphSessionDo(t, f.srv, owner, http.MethodPut, allowlistPath, nil)
	require.Equal(t, http.StatusOK, reAllowRec.Code, reAllowRec.Body.String())

	holdNext.Store(true)
	holderDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		holderDone <- f.sendOutbound(t, OutboundMessageRequest{
			Recipient: "user:" + f.alice.Email,
			Msg:       "Occupies maxInFlight=1 slot.",
		})
	}()
	select {
	case <-inFlightEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for holder request to enter mock provider")
	}

	pWhileFull := providerCalls.Load()

	t.Run("capacity_enforce", func(t *testing.T) {
		rr := f.sendOutbound(t, OutboundMessageRequest{
			Recipient: "user:" + f.alice.Email,
			Msg:       "Enforce send at capacity.",
		})
		require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
		decs := mpgWaitForDecisionCount(t, f.s, f.project.ID, 3)
		assert.Equal(t, store.MessagePolicyClassFailed, decs[0].Class)
		assert.Equal(t, string(systemoneprovider.FailCapacity), decs[0].CELErrorReason)
		assert.Equal(t, store.MessagePolicyActionRejected, decs[0].Action)
		assert.Equal(t, pWhileFull, providerCalls.Load(), "capacity enforce refusal must make 0 additional provider requests")
	})

	t.Run("capacity_shadow", func(t *testing.T) {
		setEnabled(enforceCreated.ID, false)
		setEnabled(shadowCreated.ID, true)

		rr := f.sendOutbound(t, OutboundMessageRequest{
			Recipient: "user:" + f.alice.Email,
			Msg:       "Shadow send at capacity.",
		})
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		decs := mpgWaitForDecisionCount(t, f.s, f.project.ID, 4)
		assert.Equal(t, store.MessagePolicyModeShadow, decs[0].Mode)
		assert.Equal(t, store.MessagePolicyClassFailed, decs[0].Class)
		assert.Equal(t, string(systemoneprovider.FailCapacity), decs[0].CELErrorReason)
		assert.Equal(t, pWhileFull, providerCalls.Load(), "capacity shadow refusal must make 0 additional provider requests")
	})

	// Release the held slot and verify subsequent evaluation succeeds.
	close(releaseInFlight)
	holderRec := <-holderDone
	require.Equal(t, http.StatusOK, holderRec.Code, holderRec.Body.String())

	setEnabled(shadowCreated.ID, false)
	setEnabled(enforceCreated.ID, true)
	afterRec := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Post-capacity send succeeds.",
	})
	require.Equal(t, http.StatusOK, afterRec.Code, afterRec.Body.String())
}

func TestMessagePolicySystemOne_H2DialectDisabledShadowEnforceMixed(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	var providerCalls atomic.Int32
	mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-dis", func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"asks_choice":{"type":"noul","noul":0.1}},"usage":{"input_tokens":10,"output_tokens":1}}`))
	})

	s1Rule := `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"ts-dis"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Asks choice?"}]}}`

	// Author policies while hub.system_one is ON: on_failed=admit, but
	// on_failed_reasons[dialect_disabled]=reject.
	shadowPol := &store.MessagePolicy{
		ProjectID:       f.project.ID,
		Name:            "a-s1-shadow-dis",
		Enabled:         true,
		Mode:            store.MessagePolicyModeShadow,
		Scope:           store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:           testChainSpec(`judgment_flags.asks_choice`, s1Rule, "", ""),
		SystemOneRefs:   []string{"ts-dis"},
		OnUncertain:     store.MessagePolicyOutcomeAdmit,
		OnFailed:        store.MessagePolicyOutcomeAdmit,
		OnFailedReasons: map[string]string{systemone.ReasonDialectDisabled: store.MessagePolicyOutcomeReject},
	}
	seedChainPolicy(t, ctx, f.s, shadowPol)

	enforcePol := &store.MessagePolicy{
		ProjectID:       f.project.ID,
		Name:            "b-s1-enforce-dis",
		Enabled:         false,
		Mode:            store.MessagePolicyModeEnforce,
		Scope:           store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:           testChainSpec(`judgment_flags.asks_choice`, s1Rule, "System One dialect is disabled.", ""),
		SystemOneRefs:   []string{"ts-dis"},
		OnUncertain:     store.MessagePolicyOutcomeAdmit,
		OnFailed:        store.MessagePolicyOutcomeAdmit,
		OnFailedReasons: map[string]string{systemone.ReasonDialectDisabled: store.MessagePolicyOutcomeReject},
	}
	seedChainPolicy(t, ctx, f.s, enforcePol)

	celPol := &store.MessagePolicy{
		ProjectID: f.project.ID,
		Name:      "c-cel-pass",
		Enabled:   false,
		Mode:      store.MessagePolicyModeEnforce,
		Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:     testChainSpec(`false`, "", "", ""),
		OnFailed:  store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, celPol)

	// Flip hub.system_one OFF (keep hub.message_policies ON).
	var exps []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.MessagePolicies, experiments.Decisions:
			e.Default = true
		case experiments.SystemOne:
			e.Default = false
		}
		exps = append(exps, e)
	}
	regOff, err := experiments.NewRegistry(exps, nil)
	require.NoError(t, err)
	f.srv.experiments = regOff

	admErrsBefore := f.srv.messagePolicyAdmissionErrors.Load()

	// 1. Shadow mode: delivers 200, records class=failed, reason=dialect_disabled, 0 provider calls, 0 admission errors.
	rrShadow := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Shadow send while hub.system_one is disabled.",
	})
	require.Equal(t, http.StatusOK, rrShadow.Code, rrShadow.Body.String())
	decs := mpgWaitForDecisionCount(t, f.s, f.project.ID, 1)
	assert.Equal(t, store.MessagePolicyModeShadow, decs[0].Mode)
	assert.Equal(t, store.MessagePolicyClassFailed, decs[0].Class)
	assert.Equal(t, systemone.ReasonDialectDisabled, decs[0].CELErrorReason)
	assert.Zero(t, providerCalls.Load())
	assert.Equal(t, admErrsBefore, f.srv.messagePolicyAdmissionErrors.Load(), "dialect_disabled must not increment admission error counter")

	// 2. Enforce + mixed (CEL pass + System One disabled): on_failed_reasons[dialect_disabled]=reject overrides on_failed=admit -> 422.
	shadowPol.Enabled = false
	require.NoError(t, f.s.UpdateMessagePolicy(ctx, shadowPol))
	enforcePol.Enabled = true
	require.NoError(t, f.s.UpdateMessagePolicy(ctx, enforcePol))
	celPol.Enabled = true
	require.NoError(t, f.s.UpdateMessagePolicy(ctx, celPol))

	rrEnf := f.sendOutbound(t, OutboundMessageRequest{
		Recipient: "user:" + f.alice.Email,
		Msg:       "Mixed enforce send while hub.system_one is disabled.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrEnf.Code, rrEnf.Body.String())
	var enfErr ErrorResponse
	require.NoError(t, json.Unmarshal(rrEnf.Body.Bytes(), &enfErr))
	assert.Equal(t, "failed", enfErr.Error.Details["class"])
	assert.Equal(t, "b-s1-enforce-dis", enfErr.Error.Details["policy"])
	assert.Zero(t, providerCalls.Load())
	assert.Equal(t, admErrsBefore, f.srv.messagePolicyAdmissionErrors.Load(), "dialect_disabled must not increment admission error counter")

	decsAll := mpgWaitForDecisionCount(t, f.s, f.project.ID, 3)
	foundEnf := false
	for _, d := range decsAll {
		if d.PolicyID == enforcePol.ID {
			foundEnf = true
			assert.Equal(t, store.MessagePolicyClassFailed, d.Class)
			assert.Equal(t, systemone.ReasonDialectDisabled, d.CELErrorReason)
			assert.Equal(t, store.MessagePolicyActionRejected, d.Action)
		}
	}
	assert.True(t, foundEnf, "expected enforce decision row for b-s1-enforce-dis")
}

type mpListAgentsFaultStore struct {
	store.Store
	sw    *storeFaultSwitch
	calls atomic.Int32
}

func (w *mpListAgentsFaultStore) ListAgents(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
	if w.sw.Active() {
		w.calls.Add(1)
		return nil, errors.New("injected ListAgents fault")
	}
	return w.Store.ListAgents(ctx, filter, opts)
}

func TestMessagePolicySystemOne_R2GroupSendCELOnlySkipsAgentListing(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	// Create a second agent participant in the group conversation.
	peerAgent := &store.Agent{
		ID:        tid("ag-r2-peer"),
		Slug:      "r2-peer-agent",
		Name:      "R2 Peer Agent",
		ProjectID: f.project.ID,
		Phase:     "running",
	}
	require.NoError(t, f.s.CreateAgent(ctx, peerAgent))

	projID := f.project.ID
	conv := &store.Conversation{
		ID:          tid("conv-r2-group"),
		ProjectID:   &projID,
		Kind:        "group",
		DisplayName: "r2-team-thread",
		Surface:     "native",
	}
	require.NoError(t, f.s.CreateConversation(ctx, conv))
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    f.sender.ID,
	}))
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    peerAgent.ID,
	}))

	// Create a CEL-only enforce policy with on_failed=reject.
	celPol := &store.MessagePolicy{
		ProjectID: f.project.ID,
		Name:      "r2-cel-only-group",
		Enabled:   true,
		Mode:      store.MessagePolicyModeEnforce,
		Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToConversation}},
		Chain:     testChainSpec(`message.body.contains("FORBIDDEN")`, "", "", ""),
		OnFailed:  store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, celPol)

	// Arm a ListAgents fault: CEL-only policy must NOT list project agents on a
	// group send without prose @-mentions, so the send admits with 0 ListAgents calls.
	hook, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *mpListAgentsFaultStore {
		return &mpListAgentsFaultStore{Store: inner, sw: sw}
	})
	fault.Arm()

	rr := f.sendOutbound(t, OutboundMessageRequest{
		ConversationRef: "conv:" + conv.ID,
		Msg:             "Normal group update with no mentions.",
	})
	require.Equal(t, http.StatusOK, rr.Code, "CEL-only group send must admit without listing project agents: %s", rr.Body.String())
	assert.Zero(t, hook.calls.Load(), "CEL-only group send must make 0 ListAgents calls")
}

// TestMessagePolicySystemOne_R1PureDisableSkipsBindingValidation verifies Fix
// Round 2 Item 1 (rev2-hub R1): PATCH resulting in a disabled policy with
// system_one_rule unchanged skips System One runtime binding validation
// (ValidateCompiled and hub.system_one check), while re-enabling or modifying
// system_one_rule remains strictly validated.
func TestMessagePolicySystemOne_R1PureDisableSkipsBindingValidation(t *testing.T) {
	ctx := context.Background()
	f := newMPHFixture(t, true)
	var providerCalls atomic.Int32
	tlsSrv, admin := mpgEnableSystemOne(t, f.srv, f.s, f.project, "ts-r1-primary", func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"asks_choice":{"type":"noul","noul":0.9}},"usage":{"input_tokens":5,"output_tokens":1}}`))
	})

	// Create a second enabled hub-wide instance (NOT allowlisted on f.project).
	createInst := func(name string) {
		rec := doRequestAsUser(t, f.srv, admin, http.MethodPost, systemOneAdminPath, map[string]any{
			"name":    name,
			"adapter": "typesafe",
			"model":   "jev-1.14.0",
			"auth":    map[string]any{"kind": "api_key", "apiKey": "sk-r1-" + name},
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		row, err := f.s.GetSystemOneInstanceByName(ctx, name)
		require.NoError(t, err)
		row.Endpoint = tlsSrv.URL
		require.NoError(t, f.s.UpdateSystemOneInstance(ctx, row))
	}
	createInst("ts-r1-secondary")
	createInst("ts-r1-bound-dis")
	createInst("ts-r1-bound-del")

	base := f.basePath()
	boolPtr := func(v bool) *bool { return &v }
	patchEnabled := func(polID string, enabled bool) *httptest.ResponseRecorder {
		return mphSessionDo(t, f.srv, f.owner, http.MethodPatch, base+"/"+polID, PatchMessagePolicyRequest{
			Enabled: boolPtr(enabled),
		})
	}
	seedPolicy := func(name, s1Rule string) *store.MessagePolicy {
		pol := &store.MessagePolicy{
			ProjectID:   f.project,
			Name:        name,
			Enabled:     true,
			Mode:        store.MessagePolicyModeShadow,
			Scope:       store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
			Chain:       testChainSpec(`judgment_flags.asks_choice`, s1Rule, "", ""),
			OnUncertain: store.MessagePolicyOutcomeAdmit,
			OnFailed:    store.MessagePolicyOutcomeReject,
		}
		seedChainPolicy(t, ctx, f.s, pol)
		return pol
	}

	// (a) Seeded old-format unbound rule: pure disable returns 200; changing system_one_rule returns 400 validation_error.
	unboundRule := `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"questions":[{"id":"asks_choice","type":"binary","instructions":"Asks choice?"}]}}`
	polUnbound := seedPolicy("r1-unbound", unboundRule)

	rec := patchEnabled(polUnbound.ID, false)
	require.Equal(t, http.StatusOK, rec.Code, "(a) pure disable must return 200: %s", rec.Body.String())

	// Changing system_one_rule while disabled is rejected with 400 validation_error (retired field).
	rec = mphSessionDo(t, f.srv, f.owner, http.MethodPatch, base+"/"+polUnbound.ID, map[string]any{
		"enabled":         false,
		"system_one_rule": unboundRule,
	})
	require.Equal(t, http.StatusBadRequest, rec.Code, "(a) changing system_one_rule while disabled must return 400: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), "system_one_rule")

	// (b) Bound instance disabled: pure disable returns 200.
	_, _, err := f.s.AddProjectSystemOneInstance(ctx, f.project, "ts-r1-bound-dis")
	require.NoError(t, err)
	boundDisRule := `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"ts-r1-bound-dis"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Asks choice?"}]}}`
	polBoundDis := seedPolicy("r1-bound-disabled", boundDisRule)
	disRow, err := f.s.GetSystemOneInstanceByName(ctx, "ts-r1-bound-dis")
	require.NoError(t, err)
	disRow.Enabled = false
	require.NoError(t, f.s.UpdateSystemOneInstance(ctx, disRow))

	rec = patchEnabled(polBoundDis.ID, false)
	require.Equal(t, http.StatusOK, rec.Code, "(b) pure disable with disabled bound instance must return 200: %s", rec.Body.String())

	// (c) Bound instance deleted: pure disable returns 200.
	_, _, err = f.s.AddProjectSystemOneInstance(ctx, f.project, "ts-r1-bound-del")
	require.NoError(t, err)
	boundDelRule := `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"ts-r1-bound-del"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Asks choice?"}]}}`
	polBoundDel := seedPolicy("r1-bound-deleted", boundDelRule)
	require.Equal(t, http.StatusNoContent, doRequestAsUser(t, f.srv, admin, http.MethodDelete, systemOneAdminPath+"/ts-r1-bound-del", nil).Code)

	rec = patchEnabled(polBoundDel.ID, false)
	require.Equal(t, http.StatusOK, rec.Code, "(c) pure disable with deleted bound instance must return 200: %s", rec.Body.String())

	// (d) hub.system_one off: pure disable returns 200.
	boundPrimaryRule := `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"ts-r1-primary"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Asks choice?"}]}}`
	polS1Off := seedPolicy("r1-s1-off", boundPrimaryRule)

	var offExps []experiments.Experiment
	for _, e := range experiments.Default().All() {
		switch e.Name {
		case experiments.MessagePolicies, experiments.Decisions:
			e.Default = true
		case experiments.SystemOne:
			e.Default = false
		}
		offExps = append(offExps, e)
	}
	offReg, err := experiments.NewRegistry(offExps, nil)
	require.NoError(t, err)
	f.srv.experiments = offReg

	rec = patchEnabled(polS1Off.ID, false)
	require.Equal(t, http.StatusOK, rec.Code, "(d) pure disable while hub.system_one is off must return 200: %s", rec.Body.String())
	assert.Zero(t, providerCalls.Load(), "PATCH enable/disable must make 0 provider calls")
}

// TestMessagePolicySystemOne_ND1EscapedInputNameThroughH2Send verifies Fix
// Round 2 Item 3 (ND1 + Addendum): a System One rule whose input name uses JSON
// Unicode escapes ("conversation\u002e\u0075nmentioned_agent_slugs") still
// triggers unmentioned-agent-slug population through the H2 send path, respects
// selected-field byte bounds, discloses zero unreferenced inputs to the
// provider, and fails as facts_unavailable (never an empty list) when
// ListAgents faults.
func TestMessagePolicySystemOne_ND1EscapedInputNameThroughH2Send(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	var (
		providerCalls atomic.Int32
		lastReqBody   atomic.Value
	)
	mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-nd1", func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		lastReqBody.Store(buf.String())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"missed_peer":{"type":"noul","noul":0.95}},"usage":{"input_tokens":10,"output_tokens":1}}`))
	})

	peerAgent := &store.Agent{
		ID:        tid("ag-nd1-peer"),
		Slug:      "nd1-unmentioned-peer",
		Name:      "ND1 Peer Agent",
		ProjectID: f.project.ID,
		Phase:     "running",
	}
	require.NoError(t, f.s.CreateAgent(ctx, peerAgent))

	projID := f.project.ID
	conv := &store.Conversation{
		ID:          tid("conv-nd1-group"),
		ProjectID:   &projID,
		Kind:        "group",
		DisplayName: "nd1-secret-thread-title",
		Surface:     "native",
	}
	require.NoError(t, f.s.CreateConversation(ctx, conv))
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    f.sender.ID,
	}))
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    peerAgent.ID,
	}))

	// JSON-escaped input name: "conversation\u002e\u0075nmentioned_agent_slugs"
	// Only this field is referenced; message.body and sender/recipient fields
	// are NOT referenced and must never be disclosed to the provider.
	escapedRule := `{"dialect":"system_one","inputs":["conversation\u002e\u0075nmentioned_agent_slugs"],"spec":{"version":1,"binding":{"instance":"ts-nd1"},"questions":[{"id":"missed_peer","type":"binary","instructions":"Are there unmentioned peers?"}]}}`
	pol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "nd1-escaped-unmentioned",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToConversation}},
		Chain:         testChainSpec(`judgment_flags.missed_peer`, escapedRule, "", ""),
		SystemOneRefs: []string{"ts-nd1"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, pol)

	const unrefBodyCanary = "UNREFERENCED_BODY_CANARY_9911"
	rr := f.sendOutbound(t, OutboundMessageRequest{
		ConversationRef: "conv:" + conv.ID,
		Msg:             "Status update " + unrefBodyCanary,
	})
	require.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
	require.Equal(t, int32(1), providerCalls.Load())
	rawProviderReq, _ := lastReqBody.Load().(string)
	assert.Contains(t, rawProviderReq, "nd1-unmentioned-peer", "escaped input name must populate conversation.unmentioned_agent_slugs")
	assert.NotContains(t, rawProviderReq, unrefBodyCanary, "unreferenced message.body must not be disclosed to provider")
	assert.NotContains(t, rawProviderReq, f.sender.Slug, "unreferenced sender.slug must not be disclosed to provider")
	assert.NotContains(t, rawProviderReq, "nd1-secret-thread-title", "unreferenced conversation metadata must not be disclosed to provider")
	assert.LessOrEqual(t, len(rawProviderReq), messagepolicy.MaxSystemOneEnvTotalBytes, "provider request must stay within selected-field byte bounds")

	// When ListAgents faults, the escaped-input policy must fail with
	// facts_unavailable (0 additional provider calls), never sending an empty list.
	_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *mpListAgentsFaultStore {
		return &mpListAgentsFaultStore{Store: inner, sw: sw}
	})
	fault.Arm()

	rrFault := f.sendOutbound(t, OutboundMessageRequest{
		ConversationRef: "conv:" + conv.ID,
		Msg:             "Second update under ListAgents fault.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrFault.Code, rrFault.Body.String())
	assert.Equal(t, int32(1), providerCalls.Load(), "ListAgents fault must fail closed with 0 provider calls")
	decs := mpgWaitForDecisionCount(t, f.s, f.project.ID, 2)
	assert.Equal(t, store.MessagePolicyClassFailed, decs[0].Class)
	assert.Equal(t, messagepolicy.ReasonFactsUnavailable, decs[0].CELErrorReason)
}

// TestMessagePolicySystemOne_R2FaultIsolationKillsR2Join verifies Fix Round 2
// Item 4 (rev-hub): on a single send under an armed ListAgents fault, a policy
// needing conversation.unmentioned_agent_slugs fails with facts_unavailable
// while a CEL-only policy and a System One policy not needing unmentioned slugs
// both keep their own outcomes (tested in both shadow and enforce orderings).
func TestMessagePolicySystemOne_R2FaultIsolationKillsR2Join(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	var providerCalls atomic.Int32
	mpgEnableSystemOne(t, f.srv, f.s, f.project.ID, "ts-r2iso", func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model":"jev-1.14.0","answers":{"flag":{"type":"noul","noul":0.95}},"usage":{"input_tokens":8,"output_tokens":1}}`))
	})

	peerAgent := &store.Agent{
		ID:        tid("ag-r2iso-peer"),
		Slug:      "r2iso-peer",
		Name:      "R2Iso Peer",
		ProjectID: f.project.ID,
		Phase:     "running",
	}
	require.NoError(t, f.s.CreateAgent(ctx, peerAgent))

	projID := f.project.ID
	conv := &store.Conversation{
		ID:          tid("conv-r2iso-group"),
		ProjectID:   &projID,
		Kind:        "group",
		DisplayName: "r2iso-thread",
		Surface:     "native",
	}
	require.NoError(t, f.s.CreateConversation(ctx, conv))
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    f.sender.ID,
	}))
	require.NoError(t, f.s.AddParticipant(ctx, &store.ConversationParticipant{
		ConversationID: conv.ID,
		PrincipalKind:  "agent",
		PrincipalID:    peerAgent.ID,
	}))

	_, fault := installStoreFault(t, f.srv, func(inner store.Store, sw *storeFaultSwitch) *mpListAgentsFaultStore {
		return &mpListAgentsFaultStore{Store: inner, sw: sw}
	})
	fault.Arm()

	s1NeedsUnmentioned := `{"dialect":"system_one","inputs":["message.body","conversation.unmentioned_agent_slugs"],"spec":{"version":1,"binding":{"instance":"ts-r2iso"},"questions":[{"id":"flag","type":"binary","instructions":"Flag?"}]}}`
	s1NoUnmentioned := `{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"ts-r2iso"},"questions":[{"id":"flag","type":"binary","instructions":"Flag?"}]}}`

	polNeeds := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "a-needs-unmentioned",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToConversation}},
		Chain:         testChainSpec(`judgment_flags.flag`, s1NeedsUnmentioned, "", ""),
		SystemOneRefs: []string{"ts-r2iso"},
		OnUncertain:   store.MessagePolicyOutcomeAdmit,
		OnFailed:      store.MessagePolicyOutcomeAdmit,
	}
	polCEL := &store.MessagePolicy{
		ProjectID: f.project.ID,
		Name:      "b-cel-only",
		Enabled:   true,
		Mode:      store.MessagePolicyModeShadow,
		Scope:     store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToConversation}},
		Chain:     testChainSpec(`message.body.contains("CEL_TRIGGER")`, "", "", ""),
		OnFailed:  store.MessagePolicyOutcomeAdmit,
	}
	polS1Other := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "c-s1-no-unmentioned",
		Enabled:       true,
		Mode:          store.MessagePolicyModeShadow,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToConversation}},
		Chain:         testChainSpec(`judgment_flags.flag`, s1NoUnmentioned, "", ""),
		SystemOneRefs: []string{"ts-r2iso"},
		OnUncertain:   store.MessagePolicyOutcomeAdmit,
		OnFailed:      store.MessagePolicyOutcomeAdmit,
	}
	seedChainPolicy(t, ctx, f.s, polNeeds)
	seedChainPolicy(t, ctx, f.s, polCEL)
	seedChainPolicy(t, ctx, f.s, polS1Other)

	byName := func(decs []store.MessagePolicyDecision) map[string]store.MessagePolicyDecision {
		m := make(map[string]store.MessagePolicyDecision, len(decs))
		for _, d := range decs {
			m[d.PolicyName] = d
		}
		return m
	}

	// 1. Shadow ordering: all 3 policies in shadow mode on one send.
	pBefore := providerCalls.Load()
	rrShadow := f.sendOutbound(t, OutboundMessageRequest{
		ConversationRef: "conv:" + conv.ID,
		Msg:             "Shadow send with CEL_TRIGGER.",
	})
	require.Equal(t, http.StatusOK, rrShadow.Code, rrShadow.Body.String())
	shadowDecs := byName(mpgWaitForDecisionCount(t, f.s, f.project.ID, 3))
	assert.Equal(t, store.MessagePolicyClassFailed, shadowDecs["a-needs-unmentioned"].Class)
	assert.Equal(t, messagepolicy.ReasonFactsUnavailable, shadowDecs["a-needs-unmentioned"].CELErrorReason)
	assert.Equal(t, store.MessagePolicyClassViolation, shadowDecs["b-cel-only"].Class, "CEL-only shadow policy must keep its own outcome")
	assert.Equal(t, store.MessagePolicyClassViolation, shadowDecs["c-s1-no-unmentioned"].Class, "System One shadow policy not needing unmentioned slugs must keep its own outcome")
	assert.Equal(t, pBefore+1, providerCalls.Load(), "only c-s1-no-unmentioned should invoke the provider")

	// 2. Enforce ordering: switch all 3 policies to enforce mode on one send.
	for _, p := range []*store.MessagePolicy{polNeeds, polCEL, polS1Other} {
		p.Mode = store.MessagePolicyModeEnforce
		require.NoError(t, f.s.UpdateMessagePolicy(ctx, p))
	}
	pBefore = providerCalls.Load()
	rrEnforce := f.sendOutbound(t, OutboundMessageRequest{
		ConversationRef: "conv:" + conv.ID,
		Msg:             "Enforce send with CEL_TRIGGER.",
	})
	require.Equal(t, http.StatusUnprocessableEntity, rrEnforce.Code, rrEnforce.Body.String())
	allDecs := mpgWaitForDecisionCount(t, f.s, f.project.ID, 6)
	enforceDecs := make(map[string]store.MessagePolicyDecision, 3)
	for _, d := range allDecs {
		if d.Mode == store.MessagePolicyModeEnforce {
			enforceDecs[d.PolicyName] = d
		}
	}
	assert.Equal(t, store.MessagePolicyClassFailed, enforceDecs["a-needs-unmentioned"].Class)
	assert.Equal(t, messagepolicy.ReasonFactsUnavailable, enforceDecs["a-needs-unmentioned"].CELErrorReason)
	assert.Equal(t, store.MessagePolicyActionAdmitted, enforceDecs["a-needs-unmentioned"].Action)
	assert.Equal(t, store.MessagePolicyClassViolation, enforceDecs["b-cel-only"].Class, "CEL-only enforce policy must keep its own outcome")
	assert.Equal(t, store.MessagePolicyActionRejected, enforceDecs["b-cel-only"].Action)
	assert.Equal(t, store.MessagePolicyClassViolation, enforceDecs["c-s1-no-unmentioned"].Class, "System One enforce policy not needing unmentioned slugs must keep its own outcome")
	assert.Equal(t, store.MessagePolicyActionRejected, enforceDecs["c-s1-no-unmentioned"].Action)
	assert.Equal(t, pBefore+1, providerCalls.Load(), "only c-s1-no-unmentioned should invoke the provider")
}

// TestAllowMessagePolicyLiveTest_MissingIdentityFailsClosed verifies Part A
// item 3: when no verified identity is present on the request context,
// messagePolicyTestBucketKey and allowMessagePolicyLiveTestN fail closed (401
// Unauthorized, returning false) without creating or sharing any rate-limit
// bucket.
func TestAllowMessagePolicyLiveTest_MissingIdentityFailsClosed(t *testing.T) {
	srv := &Server{
		messagePolicyTestLimiter: newKeysRateLimiter(messagePolicyTestRatePerSecond, messagePolicyTestBurst),
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/proj-1/message-policies/test", nil)
	key, ok := messagePolicyTestBucketKey(req.Context(), "proj-1")
	assert.False(t, ok, "missing identity must not produce a bucket key")
	assert.Empty(t, key)

	rec := httptest.NewRecorder()
	allowed := srv.allowMessagePolicyLiveTestN(rec, req, "proj-1", 1)
	assert.False(t, allowed, "missing identity must fail closed")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)

	srv.messagePolicyTestLimiter.mu.Lock()
	bucketCount := len(srv.messagePolicyTestLimiter.buckets)
	srv.messagePolicyTestLimiter.mu.Unlock()
	assert.Zero(t, bucketCount, "missing identity must not allocate or share a rate-limit bucket")
}

// TestMessagePolicySystemOne_TestRoute_UATSecretRead verifies UAT authorization
// for POST /api/v1/projects/{id}/message-policies[/{policyId}]/test against a
// System One rule referencing a project-scoped named secret:
//   - UAT without project:secret_read gets 403 (0 secret lookups, 0 provider calls);
//   - UAT with project:secret_read (and project:manage_message_policies +
//     project:read, with hub.uat_secret_read_selector enabled) passes authz and
//     completes live evaluation (200);
//   - flipping hub.uat_secret_read_selector off (kill switch, E3) makes the
//     same minted UAT get 403 (0 secret lookups, 0 provider calls).
func TestMessagePolicySystemOne_TestRoute_UATSecretRead(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	setExps := func(uatSecretReadOn bool) {
		var active []experiments.Experiment
		for _, e := range experiments.Default().All() {
			switch e.Name {
			case experiments.MessagePolicies, experiments.Decisions, experiments.SystemOne:
				e.Default = true
			case experiments.UATSecretReadSelector:
				e.Default = uatSecretReadOn
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, experiments.Default().Retired())
		require.NoError(t, err)
		f.srv.setExperimentRegistry(reg)
		require.Equal(t, uatSecretReadOn, f.srv.experimentEnabled(experiments.UATSecretReadSelector))
	}
	setExps(true)

	localBackend := secret.NewLocalBackend(f.s, "test-hub-id", "test-secret-signing-key")
	countingBackend := &mpCountingSecretBackend{SecretBackend: localBackend}
	f.srv.SetSecretBackend(countingBackend)
	f.srv.SetSystemOneADCForTesting(t, func(context.Context, []string) (*SystemOneADCCredentials, error) {
		return nil, egress.ErrAuth
	})

	admin, err := f.s.GetUser(ctx, hubConfigTokenUser(t, f.s, "mp-uat-sr-admin", store.SystemRoleSuperAdmin))
	require.NoError(t, err)
	projOwner, err := f.s.GetUser(ctx, hubConfigTokenUser(t, f.s, "mp-uat-sr-owner", store.SystemRoleHubMember))
	require.NoError(t, err)
	ensureHubMembership(ctx, f.s, projOwner.ID)

	ownerRole, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      projOwner.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.project.ID,
		CreatedBy:        admin.ID,
	})
	require.NoError(t, err)

	const projAPIKey = "AIza-mp-uat-sr-project-secret-canary-7711"
	_, _, err = localBackend.Set(ctx, &secret.SetSecretInput{
		Name:       systemoneprovider.DefaultGeminiAPIKeySecretName,
		Value:      projAPIKey,
		SecretType: store.SecretTypeEnvironment,
		Scope:      store.ScopeProject,
		ScopeID:    f.project.ID,
	})
	require.NoError(t, err)

	var (
		providerCalls atomic.Int32
		seenKeyHeader string
	)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		seenKeyHeader = r.Header.Get("x-goog-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {"asks_choice": {"type": "noul", "noul": 0.96, "confidence": 0.96}},
			"usage": {"total_input_tokens": 16, "total_output_tokens": 0, "total_tokens": 16}
		}`))
	}))
	t.Cleanup(tlsSrv.Close)

	f.srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithDialerForTesting(hubDialectPublicResolver{}, hubDialectTargetDialer{targetAddr: tlsSrv.Listener.Addr().String()}),
			egress.WithTLSConfigForTesting(&tls.Config{InsecureSkipVerify: true}), //nolint:gosec // offline test TLS server
		),
	)

	createRec := doRequestAsUser(t, f.srv, admin, http.MethodPost, systemOneAdminPath, map[string]any{
		"name":    "gemini-uat-mp-test",
		"adapter": "gemini_decisions",
		"model":   "gemini-2.5-flash",
		"auth": map[string]any{
			"kind": "api_key",
			"secretRef": map[string]any{
				"name":  systemoneprovider.DefaultGeminiAPIKeySecretName,
				"scope": systemoneprovider.SecretScopeProject,
			},
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	_, _, err = f.s.AddProjectSystemOneInstance(ctx, f.project.ID, "gemini-uat-mp-test")
	require.NoError(t, err)

	chainSpec := testChainSpec(
		`!message.has_choices && judgment_flags.asks_choice`,
		`{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"gemini-uat-mp-test"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Asks choice?"}]}}`,
		"Rejected via UAT secret_read test.",
		"",
	)
	storedPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "uat-sr-stored-policy",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         chainSpec,
		SystemOneRefs: []string{"gemini-uat-mp-test"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, storedPol)

	mintCtx := contextWithCredentialContext(
		contextWithIdentity(ctx, authUser(projOwner)),
		CredentialContext{Kind: CredentialKindInteractive},
	)
	rawWithout, _, err := f.srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
		UserID:    projOwner.ID,
		Name:      "mp-test-uat-without-secret-read",
		ProjectID: f.project.ID,
		Scopes: []string{
			"project:manage_message_policies",
			store.UATScopeProjectRead,
		},
	})
	require.NoError(t, err)

	rawWith, _, err := f.srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
		UserID:    projOwner.ID,
		Name:      "mp-test-uat-with-secret-read",
		ProjectID: f.project.ID,
		Scopes: []string{
			"project:manage_message_policies",
			store.UATScopeProjectRead,
			store.UATScopeProjectSecretRead,
		},
	})
	require.NoError(t, err)

	base := "/api/v1/projects/" + f.project.ID + "/message-policies"
	sample := &MessagePolicyTestSample{
		Surface:   store.MessagePolicySurfaceAgentToUser,
		Body:      "Choose A or B?",
		Recipient: &messagepolicy.RecipientFacts{Kind: "user", ID: f.alice.ID, Slug: "alice"},
	}
	inlineBody := TestMessagePolicyRequest{
		Mode:        store.MessagePolicyModeEnforce,
		Scope:       &store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Steps:       chainSpec.Steps,
		OnUncertain: store.MessagePolicyOutcomeReject,
		OnFailed:    store.MessagePolicyOutcomeReject,
		Sample:      sample,
	}
	storedBody := TestMessagePolicyRequest{
		Sample: sample,
	}

	endpoints := []struct {
		name string
		path string
		body TestMessagePolicyRequest
	}{
		{"inline_test", base + "/test", inlineBody},
		{"stored_test", base + "/" + storedPol.ID + "/test", storedBody},
	}

	// 1. UAT without project:secret_read gets 403 on both /test and /{policyId}/test.
	for _, ep := range endpoints {
		t.Run("without_project_secret_read/"+ep.name, func(t *testing.T) {
			countingBackend.getCalls.Store(0)
			providerCalls.Store(0)
			rec := doRequestWithToken(t, f.srv, rawWithout, http.MethodPost, ep.path, ep.body)
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Zero(t, countingBackend.getCalls.Load(), "403 must make 0 SecretBackend.Get calls")
			assert.Zero(t, providerCalls.Load(), "403 must make 0 provider calls")
			assert.NotContains(t, rec.Body.String(), projAPIKey)
		})
	}

	// 2. UAT with project:secret_read (flag on) passes authz and evaluates live (200).
	for _, ep := range endpoints {
		t.Run("with_project_secret_read_flag_on/"+ep.name, func(t *testing.T) {
			countingBackend.getCalls.Store(0)
			providerCalls.Store(0)
			seenKeyHeader = ""
			rec := doRequestWithToken(t, f.srv, rawWith, http.MethodPost, ep.path, ep.body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, int32(1), providerCalls.Load(), "authorized UAT should reach live provider")
			assert.Equal(t, projAPIKey, seenKeyHeader)
			assert.NotContains(t, rec.Body.String(), projAPIKey)
		})
	}

	// 3. Kill switch: turning hub.uat_secret_read_selector off revokes project:secret_read via E3.
	setExps(false)
	for _, ep := range endpoints {
		t.Run("kill_switch_flag_off/"+ep.name, func(t *testing.T) {
			countingBackend.getCalls.Store(0)
			providerCalls.Store(0)
			rec := doRequestWithToken(t, f.srv, rawWith, http.MethodPost, ep.path, ep.body)
			assert.Equal(t, http.StatusForbidden, rec.Code, "kill switch off must refuse same minted UAT: %s", rec.Body.String())
			assert.Zero(t, countingBackend.getCalls.Load(), "kill switch 403 must make 0 SecretBackend.Get calls")
			assert.Zero(t, providerCalls.Load(), "kill switch 403 must make 0 provider calls")
			assert.NotContains(t, rec.Body.String(), projAPIKey)
		})
	}
}

// TestMessagePolicySystemOne_TestRoute_LiveJudgmentRequiresManageBoundary
// verifies that POST /api/v1/projects/{id}/message-policies[/{policyId}]/test
// refuses live System One provider evaluation (hub-credentialed instance,
// no synthetic sample.step_judgments) with 403 and zero provider calls for
// same-project agents, project-member sessions, and project:test_message_policies
// UATs, while allowing pure dry-run testing with synthetic sample.step_judgments
// and continuing to allow active project owners to run live judgment tests.
func TestMessagePolicySystemOne_TestRoute_LiveJudgmentRequiresManageBoundary(t *testing.T) {
	ctx := context.Background()
	f := newMpgFixture(t, true)

	localBackend := secret.NewLocalBackend(f.s, "test-hub-id", "test-secret-signing-key")
	f.srv.SetSecretBackend(localBackend)
	f.srv.SetSystemOneADCForTesting(t, func(context.Context, []string) (*SystemOneADCCredentials, error) {
		return nil, egress.ErrAuth
	})

	admin, err := f.s.GetUser(ctx, hubConfigTokenUser(t, f.s, "mp-live-s1-admin", store.SystemRoleSuperAdmin))
	require.NoError(t, err)
	projOwner, err := f.s.GetUser(ctx, hubConfigTokenUser(t, f.s, "mp-live-s1-owner", store.SystemRoleHubMember))
	require.NoError(t, err)
	projMember, err := f.s.GetUser(ctx, hubConfigTokenUser(t, f.s, "mp-live-s1-member", store.SystemRoleHubMember))
	require.NoError(t, err)
	ensureHubMembership(ctx, f.s, projOwner.ID)
	ensureHubMembership(ctx, f.s, projMember.ID)

	ownerRole, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      projOwner.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.project.ID,
		CreatedBy:        admin.ID,
	})
	require.NoError(t, err)

	memberRole, err := f.s.GetRoleDefinitionByName(ctx, store.ProjectRoleMember, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = f.s.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: memberRole.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      projMember.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          f.project.ID,
		CreatedBy:        admin.ID,
	})
	require.NoError(t, err)

	// Hub-credentialed System One instance (secret_scope: hub).
	_, _, err = localBackend.Set(ctx, &secret.SetSecretInput{
		Name:       systemoneprovider.DefaultGeminiAPIKeySecretName,
		Value:      "AIza-mp-live-s1-hub-secret-canary-9901",
		SecretType: store.SecretTypeEnvironment,
		Scope:      store.ScopeHub,
		ScopeID:    "test-hub-id",
	})
	require.NoError(t, err)

	var providerCalls atomic.Int32
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {"asks_choice": {"type": "noul", "noul": 0.96, "confidence": 0.96}},
			"usage": {"total_input_tokens": 16, "total_output_tokens": 0, "total_tokens": 16}
		}`))
	}))
	t.Cleanup(tlsSrv.Close)

	f.srv.setSystemOneRuntimeOptions(
		systemoneruntime.WithEgressOptionsForTesting(
			egress.WithDialerForTesting(hubDialectPublicResolver{}, hubDialectTargetDialer{targetAddr: tlsSrv.Listener.Addr().String()}),
			egress.WithTLSConfigForTesting(&tls.Config{InsecureSkipVerify: true}), //nolint:gosec // offline test TLS server
		),
	)

	createRec := doRequestAsUser(t, f.srv, admin, http.MethodPost, systemOneAdminPath, map[string]any{
		"name":    "gemini-hub-mp-test",
		"adapter": "gemini_decisions",
		"model":   "gemini-2.5-flash",
		"auth": map[string]any{
			"kind": "api_key",
			"secretRef": map[string]any{
				"name":  systemoneprovider.DefaultGeminiAPIKeySecretName,
				"scope": systemoneprovider.SecretScopeHub,
			},
		},
	})
	require.Equal(t, http.StatusCreated, createRec.Code, createRec.Body.String())
	_, _, err = f.s.AddProjectSystemOneInstance(ctx, f.project.ID, "gemini-hub-mp-test")
	require.NoError(t, err)

	chainSpec := testChainSpec(
		`!message.has_choices && judgment_flags.asks_choice`,
		`{"dialect":"system_one","inputs":["message.body"],"spec":{"version":1,"binding":{"instance":"gemini-hub-mp-test"},"questions":[{"id":"asks_choice","type":"binary","instructions":"Asks choice?"}]}}`,
		"Rejected via hub-credentialed System One test.",
		"",
	)
	storedPol := &store.MessagePolicy{
		ProjectID:     f.project.ID,
		Name:          "hub-s1-stored-policy",
		Enabled:       true,
		Mode:          store.MessagePolicyModeEnforce,
		Scope:         store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
		Chain:         chainSpec,
		SystemOneRefs: []string{"gemini-hub-mp-test"},
		OnUncertain:   store.MessagePolicyOutcomeReject,
		OnFailed:      store.MessagePolicyOutcomeReject,
	}
	seedChainPolicy(t, ctx, f.s, storedPol)

	mintCtx := contextWithCredentialContext(
		contextWithIdentity(ctx, authUser(projOwner)),
		CredentialContext{Kind: CredentialKindInteractive},
	)
	ownerTestOnlyUAT, _, err := f.srv.uatService.CreateTokenWithParams(mintCtx, CreateTokenParams{
		UserID:    projOwner.ID,
		Name:      "mp-owner-test-only-uat",
		ProjectID: f.project.ID,
		Scopes:    []string{"project:test_message_policies"},
	})
	require.NoError(t, err)

	memberMintCtx := contextWithCredentialContext(
		contextWithIdentity(ctx, authUser(projMember)),
		CredentialContext{Kind: CredentialKindInteractive},
	)
	memberTestUAT, _, err := f.srv.uatService.CreateTokenWithParams(memberMintCtx, CreateTokenParams{
		UserID:    projMember.ID,
		Name:      "mp-member-test-uat",
		ProjectID: f.project.ID,
		Scopes:    []string{"project:test_message_policies"},
	})
	require.NoError(t, err)

	projAgentIdent := dcAgentIdentity(f.sender.ID, f.project.ID, AgentRoleBaseline)

	base := "/api/v1/projects/" + f.project.ID + "/message-policies"
	liveSample := &MessagePolicyTestSample{
		Surface:   store.MessagePolicySurfaceAgentToUser,
		Body:      "Choose A or B?",
		Recipient: &messagepolicy.RecipientFacts{Kind: "user", ID: f.alice.ID, Slug: "alice"},
	}
	syntheticSample := &MessagePolicyTestSample{
		Surface:   store.MessagePolicySurfaceAgentToUser,
		Body:      "Choose A or B?",
		Recipient: &messagepolicy.RecipientFacts{Kind: "user", ID: f.alice.ID, Slug: "alice"},
		StepJudgments: map[string]json.RawMessage{
			chainSpec.Steps[0].ID: json.RawMessage(`{"class":"success","answers":{"asks_choice":{"type":"binary","value":true}}}`),
		},
	}

	makeBody := func(stored bool, sample *MessagePolicyTestSample) TestMessagePolicyRequest {
		if stored {
			return TestMessagePolicyRequest{Sample: sample}
		}
		return TestMessagePolicyRequest{
			Mode:        store.MessagePolicyModeEnforce,
			Scope:       &store.MessagePolicyScope{Surfaces: []string{store.MessagePolicySurfaceAgentToUser}},
			Steps:       chainSpec.Steps,
			OnUncertain: store.MessagePolicyOutcomeReject,
			OnFailed:    store.MessagePolicyOutcomeReject,
			Sample:      sample,
		}
	}

	type caller struct {
		name      string
		allowLive bool
		do        func(path string, body TestMessagePolicyRequest) *httptest.ResponseRecorder
	}
	callers := []caller{
		{
			name:      "same_project_agent_jwt",
			allowLive: false,
			do: func(path string, body TestMessagePolicyRequest) *httptest.ResponseRecorder {
				return mphIdentityDo(t, f.srv, projAgentIdent, CredentialContext{Kind: CredentialKindAgentJWT, ID: "ajwt-s1"}, http.MethodPost, path, body)
			},
		},
		{
			name:      "project_member_session",
			allowLive: false,
			do: func(path string, body TestMessagePolicyRequest) *httptest.ResponseRecorder {
				return doRequestAsUser(t, f.srv, projMember, http.MethodPost, path, body)
			},
		},
		{
			name:      "project_member_test_uat",
			allowLive: false,
			do: func(path string, body TestMessagePolicyRequest) *httptest.ResponseRecorder {
				return doRequestWithToken(t, f.srv, memberTestUAT, http.MethodPost, path, body)
			},
		},
		{
			name:      "project_owner_test_only_uat",
			allowLive: false,
			do: func(path string, body TestMessagePolicyRequest) *httptest.ResponseRecorder {
				return doRequestWithToken(t, f.srv, ownerTestOnlyUAT, http.MethodPost, path, body)
			},
		},
		{
			name:      "project_owner_session",
			allowLive: true,
			do: func(path string, body TestMessagePolicyRequest) *httptest.ResponseRecorder {
				return doRequestAsUser(t, f.srv, projOwner, http.MethodPost, path, body)
			},
		},
	}

	routes := []struct {
		name   string
		path   string
		stored bool
	}{
		{"inline", base + "/test", false},
		{"stored", base + "/" + storedPol.ID + "/test", true},
	}

	for _, c := range callers {
		for _, rt := range routes {
			t.Run("live/"+c.name+"/"+rt.name, func(t *testing.T) {
				providerCalls.Store(0)
				rec := c.do(rt.path, makeBody(rt.stored, liveSample))
				if c.allowLive {
					require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
					assert.Equal(t, int32(1), providerCalls.Load(), "managing caller should reach live provider")
				} else {
					assert.Equal(t, http.StatusForbidden, rec.Code, "non-managing caller must be refused live System One /test: %s", rec.Body.String())
					assert.Zero(t, providerCalls.Load(), "403 must make 0 live provider calls")
				}
			})

			t.Run("synthetic/"+c.name+"/"+rt.name, func(t *testing.T) {
				providerCalls.Store(0)
				rec := c.do(rt.path, makeBody(rt.stored, syntheticSample))
				require.Equal(t, http.StatusOK, rec.Code, "synthetic step_judgments dry-run must succeed: %s", rec.Body.String())
				assert.Zero(t, providerCalls.Load(), "synthetic dry-run must make 0 live provider calls")
			})
		}
	}
}
