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

package trigger

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWebhookTester_SamplesAndSynthesize(t *testing.T) {
	ctx := context.Background()
	tester := WebhookTester{}

	cases := []struct {
		name        string
		ep          *store.WebhookEndpoint
		wantSample  string
		wantType    string
		wantSubject string
		wantSigAttr string
	}{
		{
			name: "scion_v1 default",
			ep: &store.WebhookEndpoint{
				ID:            "ep-scion",
				ProjectID:     "proj-1",
				Name:          "hook-scion",
				AuthMode:      store.WebhookAuthModeHMAC,
				SignatureMode: store.WebhookSignatureModeScionV1,
			},
			wantSample:  "generic",
			wantType:    "webhook.received",
			wantSubject: "webhook:ep-scion",
			wantSigAttr: store.WebhookSignatureModeScionV1,
		},
		{
			name: "github_v1",
			ep: &store.WebhookEndpoint{
				ID:            "ep-gh",
				ProjectID:     "proj-1",
				Name:          "hook-gh",
				AuthMode:      store.WebhookAuthModeHMAC,
				SignatureMode: store.WebhookSignatureModeGitHubV1,
			},
			wantSample:  "issues",
			wantType:    "webhook.issues",
			wantSubject: "webhook:ep-gh",
			wantSigAttr: store.WebhookSignatureModeGitHubV1,
		},
		{
			name: "stripe_v1 default routing hints",
			ep: &store.WebhookEndpoint{
				ID:            "ep-stripe",
				ProjectID:     "proj-1",
				Name:          "hook-stripe",
				AuthMode:      store.WebhookAuthModeHMAC,
				SignatureMode: store.WebhookSignatureModeStripeV1,
			},
			wantSample:  "invoice.payment_succeeded",
			wantType:    "webhook.invoice.payment_succeeded",
			wantSubject: "webhook:ep-stripe/in_456",
			wantSigAttr: store.WebhookSignatureModeStripeV1,
		},
		{
			name: "hub_token",
			ep: &store.WebhookEndpoint{
				ID:            "ep-tok",
				ProjectID:     "proj-1",
				Name:          "hook-tok",
				AuthMode:      store.WebhookAuthModeHubToken,
				SignatureMode: store.WebhookSignatureModeScionV1,
			},
			wantSample:  "generic",
			wantType:    "webhook.received",
			wantSubject: "webhook:ep-tok",
			wantSigAttr: store.WebhookAuthModeHubToken,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ep.Status == "" {
				tc.ep.Status = store.WebhookEndpointStatusActive
			}
			inst := source.Instance{
				ProjectID: tc.ep.ProjectID,
				Kind:      store.TriggerSourceKindWebhook,
				ID:        tc.ep.ID,
				Name:      tc.ep.Name,
				Config:    tc.ep,
			}
			assert.True(t, tester.Live(inst), "Live must be true for active webhook endpoints")
			disabledEp := *tc.ep
			disabledEp.Status = store.WebhookEndpointStatusDisabled
			disabledInst := inst
			disabledInst.Config = &disabledEp
			assert.False(t, tester.Live(disabledInst), "Live must be false for disabled webhook endpoints")

			samples, err := tester.Samples(ctx, inst)
			require.NoError(t, err)
			require.NotEmpty(t, samples)
			assert.Equal(t, tc.wantSample, samples[0].Name)
			assert.Equal(t, tc.wantType, samples[0].Type)

			ev, err := tester.Synthesize(ctx, inst, source.Sample{Name: samples[0].Name})
			require.NoError(t, err)
			assert.Empty(t, ev.ID)
			assert.True(t, ev.ReceivedAt.IsZero())
			assert.Equal(t, store.TriggerSourceKindWebhook, ev.SourceKind)
			assert.Equal(t, tc.ep.ID, ev.SourceID)
			assert.Equal(t, tc.wantType, ev.Type)
			assert.Equal(t, tc.wantSubject, ev.Subject)
			assert.Equal(t, tc.wantSigAttr, ev.Attributes["signature_mode"])
			assert.Equal(t, "dry-run", ev.Attributes["remote_ip"])
		})
	}
}

func TestWebhookTester_SynthesizeRoutingHintsAndBounds(t *testing.T) {
	ctx := context.Background()
	tester := WebhookTester{}
	ep := &store.WebhookEndpoint{
		ID:            "ep-hints",
		ProjectID:     "proj-1",
		Name:          "hook-hints",
		AuthMode:      store.WebhookAuthModeHMAC,
		SignatureMode: store.WebhookSignatureModeScionV1,
		RoutingHints: &store.WebhookRoutingHints{
			TypePath:    "/kind",
			SubjectPath: "/service/name",
		},
	}
	inst := source.Instance{
		ProjectID: ep.ProjectID,
		Kind:      store.TriggerSourceKindWebhook,
		ID:        ep.ID,
		Name:      ep.Name,
		Config:    ep,
	}

	ev, err := tester.Synthesize(ctx, inst, source.Sample{
		Payload: json.RawMessage(`{"kind":"deploy.started","service":{"name":"api"}}`),
	})
	require.NoError(t, err)
	assert.Equal(t, "webhook.deploy.started", ev.Type)
	assert.Equal(t, "webhook:ep-hints/api", ev.Subject)

	// Payload > 64 KiB rejected before JSON parse with ErrSimulatePayloadTooLarge.
	over := []byte(`{"x":"` + strings.Repeat("a", MaxPayloadBytes) + `"}`)
	_, err = tester.Synthesize(ctx, inst, source.Sample{Payload: over})
	assert.True(t, errors.Is(err, ErrSimulatePayloadTooLarge), "got %v", err)

	// Malformed JSON and non-object JSON rejected with ErrSimulateInvalidPayload.
	_, err = tester.Synthesize(ctx, inst, source.Sample{Payload: json.RawMessage(`{bad`)})
	assert.True(t, errors.Is(err, ErrSimulateInvalidPayload), "got %v", err)
	_, err = tester.Synthesize(ctx, inst, source.Sample{Payload: json.RawMessage(`[1,2,3]`)})
	assert.True(t, errors.Is(err, ErrSimulateInvalidPayload), "got %v", err)

	// Unknown sample rejected.
	_, err = tester.Synthesize(ctx, inst, source.Sample{Name: "no-such-sample"})
	assert.True(t, errors.Is(err, ErrSimulateUnknownSample), "got %v", err)

	// Invalid type rejected.
	_, err = tester.Synthesize(ctx, inst, source.Sample{Type: "BAD TYPE!"})
	assert.True(t, errors.Is(err, ErrSimulateInvalidType), "got %v", err)

	// MergeSyntheticAttributes preserves hub-assigned keys, strips omitted
	// hub-reserved keys, and enforces the 8 KiB cap.
	require.NoError(t, MergeSyntheticAttributes(ev, map[string]string{
		"custom":             "ok",
		"endpoint_name":      "spoofed",
		"sender":             "spoofed-sender",
		"payload_ref":        "blob://spoofed",
		"routing_hint_error": "spoofed-err",
		"test":               "false",
		"test_by":            "spoofed-actor",
	}))
	assert.Equal(t, "ok", ev.Attributes["custom"])
	assert.Equal(t, "hook-hints", ev.Attributes["endpoint_name"])
	for _, reserved := range []string{"sender", "payload_ref", "routing_hint_error", "test", "test_by"} {
		_, exists := ev.Attributes[reserved]
		assert.False(t, exists, "reserved key %q must be stripped from caller attributes", reserved)
	}

	err = MergeSyntheticAttributes(ev, map[string]string{
		"huge": strings.Repeat("z", MaxAttributesBytes+10),
	})
	assert.True(t, errors.Is(err, ErrSimulateAttributesTooLarge), "got %v", err)
}

func TestMergeSyntheticAttributes_StripsLiveAndReservedHubKeys(t *testing.T) {
	ctx := context.Background()
	ep := &store.WebhookEndpoint{
		ID:            "ep-reserved",
		ProjectID:     "550e8400-e29b-41d4-a716-446655440000",
		Name:          "hook-reserved",
		AuthMode:      store.WebhookAuthModeHMAC,
		SignatureMode: store.WebhookSignatureModeScionV1,
	}

	// Build a live ingress event with every optional hub-assigned attribute
	// populated so the test enumerates the real keys produced by live ingress.
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	liveEv, _, attrOK := buildWebhookTriggerEvent(
		ep,
		HubTokenAuthResult{},
		hdr,
		"deliv-1",
		"received",
		"subj",
		"127.0.0.1",
		store.WebhookSignatureModeScionV1,
		"sender-identity",
		"routing-hint-err",
		[]byte(`{"ok":true}`),
		true, // populate payload_ref
		time.Now().UTC(),
		func() string { return "660e8400-e29b-41d4-a716-446655440000" },
		&TestMark{By: "user:tester"},
	)
	require.True(t, attrOK)
	require.NotEmpty(t, liveEv.Attributes)

	// Every key populated by buildWebhookTriggerEvent must be in ReservedWebhookAttributeKeys.
	reservedSet := make(map[string]bool, len(ReservedWebhookAttributeKeys()))
	for _, k := range ReservedWebhookAttributeKeys() {
		reservedSet[k] = true
	}
	for k := range liveEv.Attributes {
		assert.True(t, reservedSet[k], "live ingress attribute key %q missing from ReservedWebhookAttributeKeys()", k)
	}

	// Synthesize a dry-run event and attempt to set/override every live-built
	// key plus every key in ReservedWebhookAttributeKeys via caller attributes.
	tester := WebhookTester{}
	inst := source.Instance{
		ProjectID: ep.ProjectID,
		Kind:      store.TriggerSourceKindWebhook,
		ID:        ep.ID,
		Name:      ep.Name,
		Config:    ep,
	}
	synthEv, err := tester.Synthesize(ctx, inst, source.Sample{Payload: json.RawMessage(`{"ok":true}`)})
	require.NoError(t, err)

	origAttrs := make(map[string]string, len(synthEv.Attributes))
	for k, v := range synthEv.Attributes {
		origAttrs[k] = v
	}

	callerAttrs := map[string]string{"custom": "allowed"}
	for k := range liveEv.Attributes {
		callerAttrs[k] = "caller-override-" + k
	}
	for _, k := range ReservedWebhookAttributeKeys() {
		callerAttrs[k] = "caller-override-" + k
	}

	require.NoError(t, MergeSyntheticAttributes(synthEv, callerAttrs))
	assert.Equal(t, "allowed", synthEv.Attributes["custom"])

	for k := range reservedSet {
		origVal, wasPresent := origAttrs[k]
		gotVal, nowPresent := synthEv.Attributes[k]
		if wasPresent {
			assert.True(t, nowPresent, "hub-assigned key %q was dropped", k)
			assert.Equal(t, origVal, gotVal, "hub-assigned key %q was overwritten by caller", k)
		} else {
			assert.False(t, nowPresent, "omitted reserved key %q must not be injected by caller", k)
		}
	}
}
