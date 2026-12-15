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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Typed errors returned by WebhookTester.Synthesize so HTTP handlers can map
// them cleanly to 413 vs 400 without echoing untrusted payload bytes.
var (
	ErrSimulatePayloadTooLarge    = errors.New("payload exceeds maximum size of 65536 bytes")
	ErrSimulateInvalidPayload     = errors.New("payload must be a valid JSON object")
	ErrSimulateInvalidType        = errors.New("event type does not match allowed bounds or format")
	ErrSimulateInvalidSubject     = errors.New("event subject does not match allowed bounds or format")
	ErrSimulateUnknownSample      = errors.New("unknown sample for endpoint")
	ErrSimulateAttributesTooLarge = errors.New("attributes exceed maximum size of 8192 bytes")
)

// WebhookTester implements source.Tester for webhook endpoints
// (test-events-and-simulate-design §3.2). It never calls EnqueueEvent or
// touches persistent storage.
type WebhookTester struct{}

var _ source.Tester = WebhookTester{}

type webhookSampleDef struct {
	name         string
	title        string
	defaultEvent string
	payload      json.RawMessage
}

func webhookSamplesForEndpoint(ep *store.WebhookEndpoint) []webhookSampleDef {
	if ep != nil && ep.AuthMode == store.WebhookAuthModeHubToken {
		return []webhookSampleDef{
			{
				name:    "generic",
				title:   "Generic JSON",
				payload: json.RawMessage(`{"status":"ok","commit":"abc1234"}`),
			},
		}
	}
	sigMode := store.WebhookSignatureModeScionV1
	if ep != nil && ep.SignatureMode != "" {
		sigMode = ep.SignatureMode
	}
	switch sigMode {
	case store.WebhookSignatureModeGitHubV1:
		return []webhookSampleDef{
			{
				name:         "issues",
				title:        "GitHub Issues",
				defaultEvent: "issues",
				payload:      json.RawMessage(`{"action":"opened","repository":{"full_name":"org/repo"}}`),
			},
		}
	case store.WebhookSignatureModeStripeV1:
		return []webhookSampleDef{
			{
				name:    "invoice.payment_succeeded",
				title:   "Stripe Invoice Payment Succeeded",
				payload: json.RawMessage(`{"id":"evt_123","type":"invoice.payment_succeeded","data":{"object":{"id":"in_456"}}}`),
			},
		}
	default:
		return []webhookSampleDef{
			{
				name:    "generic",
				title:   "Generic JSON",
				payload: json.RawMessage(`{"status":"ok","commit":"abc1234"}`),
			},
		}
	}
}

func webhookEndpointFromInstance(inst source.Instance) (*store.WebhookEndpoint, error) {
	ep, ok := inst.Config.(*store.WebhookEndpoint)
	if !ok || ep == nil {
		return nil, errors.New("webhook tester requires *store.WebhookEndpoint in Instance.Config")
	}
	return ep, nil
}

// Samples returns the mode-appropriate sample events for the webhook endpoint
// with EffectiveRoutingHints + ResolveRoutingHints applied so Type and Subject
// reflect what live ingress would derive.
func (WebhookTester) Samples(_ context.Context, inst source.Instance) ([]source.Sample, error) {
	ep, err := webhookEndpointFromInstance(inst)
	if err != nil {
		return nil, err
	}
	defs := webhookSamplesForEndpoint(ep)
	sigMode := effectiveWebhookSigMode(ep)
	hints := EffectiveRoutingHints(sigMode, ep.RoutingHints)

	out := make([]source.Sample, 0, len(defs))
	for _, d := range defs {
		resolved, _ := ResolveRoutingHints(d.payload, hints, VerifiedHeaders{
			Event:    d.defaultEvent,
			Delivery: "dry-run",
		})
		out = append(out, source.Sample{
			Name:    d.name,
			Title:   d.title,
			Type:    WebhookEventType(resolved.Event),
			Subject: resolved.Subject,
			Payload: append(json.RawMessage(nil), d.payload...),
		})
	}
	return out, nil
}

// ResolveWebhookTestInput validates and resolves the raw JSON body and optional
// event/subject headers for a webhook dry-run or live test send against ep,
// enforcing maxBodyBytes (64 KiB for dry-run simulate; EffectiveMaxBodyBytes
// for live test-send).
func ResolveWebhookTestInput(ep *store.WebhookEndpoint, s source.Sample, maxBodyBytes int) ([]byte, string, string, error) {
	if maxBodyBytes <= 0 {
		maxBodyBytes = MaxPayloadBytes
	}
	defs := webhookSamplesForEndpoint(ep)
	var matchedDef *webhookSampleDef
	if name := strings.TrimSpace(s.Name); name != "" {
		for i := range defs {
			if defs[i].name == name {
				matchedDef = &defs[i]
				break
			}
		}
		if matchedDef == nil {
			return nil, "", "", fmt.Errorf("%w: %q", ErrSimulateUnknownSample, name)
		}
	} else if len(bytes.TrimSpace(s.Payload)) == 0 && len(defs) > 0 {
		matchedDef = &defs[0]
	}

	body := bytes.TrimSpace(s.Payload)
	if len(body) == 0 && matchedDef != nil {
		body = matchedDef.payload
	}
	if len(body) == 0 {
		body = []byte(`{}`)
	}

	// Enforce body cap on raw length BEFORE any JSON parse (R3').
	if len(body) > maxBodyBytes {
		return nil, "", "", ErrSimulatePayloadTooLarge
	}
	if !json.Valid(body) || body[0] != '{' {
		return nil, "", "", ErrSimulateInvalidPayload
	}

	eventHdr := strings.TrimSpace(s.Type)
	if eventHdr != "" {
		eventHdr = strings.TrimPrefix(eventHdr, "webhook.")
		if eventHdr == "received" {
			eventHdr = ""
		} else if len(eventHdr) > MaxEventBytes || !eventNamePattern.MatchString(eventHdr) {
			return nil, "", "", ErrSimulateInvalidType
		}
	} else if matchedDef != nil && matchedDef.defaultEvent != "" {
		eventHdr = matchedDef.defaultEvent
	}

	subjectHdr := strings.TrimSpace(s.Subject)
	if subjectHdr != "" {
		if len(subjectHdr) > MaxSubjectBytes || !isPrintableString(subjectHdr) {
			return nil, "", "", ErrSimulateInvalidSubject
		}
	}

	return body, eventHdr, subjectHdr, nil
}

// Synthesize builds a normalised dry-run FireEvent for the webhook endpoint
// without enqueuing or persisting anything.
func (WebhookTester) Synthesize(_ context.Context, inst source.Instance, s source.Sample) (*hubfire.FireEvent, error) {
	ep, err := webhookEndpointFromInstance(inst)
	if err != nil {
		return nil, err
	}

	body, eventHdr, subjectHdr, err := ResolveWebhookTestInput(ep, s, MaxPayloadBytes)
	if err != nil {
		return nil, err
	}

	sigMode := effectiveWebhookSigMode(ep)
	hints := EffectiveRoutingHints(sigMode, ep.RoutingHints)
	resolved, hintErr := ResolveRoutingHints(body, hints, VerifiedHeaders{
		Event:    eventHdr,
		Subject:  subjectHdr,
		Delivery: "dry-run",
	})

	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	if resolved.Delivery != "" {
		hdr.Set("X-Scion-Delivery", resolved.Delivery)
	}
	if resolved.Event != "" {
		hdr.Set("X-Scion-Event", resolved.Event)
	}
	if resolved.Subject != "" {
		hdr.Set("X-Scion-Subject", resolved.Subject)
	}

	sigModeAttr := ep.SignatureMode
	if ep.AuthMode == store.WebhookAuthModeHubToken {
		sigModeAttr = store.WebhookAuthModeHubToken
	}

	ev, _, attrOK := buildWebhookTriggerEvent(
		ep,
		HubTokenAuthResult{},
		hdr,
		resolved.Delivery,
		resolved.Event,
		resolved.Subject,
		"dry-run",
		sigModeAttr,
		"",
		hintErr,
		body,
		false, // dry run never uses overflow storage
		time.Time{},
		func() string { return "" },
		nil,
	)
	if !attrOK {
		return nil, ErrSimulateAttributesTooLarge
	}
	// Synthetic events carry no persisted ID or receivedAt timestamp.
	ev.ID = ""
	ev.ReceivedAt = time.Time{}

	return FireEventFromStored(&ev, nil), nil
}

// Live reports whether live test delivery is supported for inst.
// Active webhook endpoints support in-process signed live test delivery.
func (WebhookTester) Live(inst source.Instance) bool {
	ep, err := webhookEndpointFromInstance(inst)
	if err != nil {
		return false
	}
	return ep.Status == store.WebhookEndpointStatusActive
}

// MergeSyntheticAttributes merges optional caller-supplied attributes into ev
// without setting or overwriting hub-reserved keys derived from
// ReservedWebhookAttributeKeys, enforcing MaxAttributesBytes (8 KiB).
func MergeSyntheticAttributes(ev *hubfire.FireEvent, extra map[string]string) error {
	if ev == nil || len(extra) == 0 {
		return nil
	}
	reservedKeys := ReservedWebhookAttributeKeys()
	reserved := make(map[string]struct{}, len(reservedKeys))
	for _, k := range reservedKeys {
		reserved[k] = struct{}{}
	}
	merged := make(map[string]string, len(ev.Attributes)+len(extra))
	for k, v := range extra {
		if _, isReserved := reserved[k]; isReserved {
			continue
		}
		merged[k] = v
	}
	// Hub-assigned attributes always take precedence.
	maps.Copy(merged, ev.Attributes)
	raw, err := json.Marshal(merged)
	if err != nil || len(raw) > MaxAttributesBytes {
		return ErrSimulateAttributesTooLarge
	}
	ev.Attributes = merged
	return nil
}

func effectiveWebhookSigMode(ep *store.WebhookEndpoint) string {
	if ep == nil {
		return store.WebhookSignatureModeScionV1
	}
	if ep.AuthMode == store.WebhookAuthModeHubToken {
		return store.WebhookAuthModeHubToken
	}
	if ep.SignatureMode != "" {
		return ep.SignatureMode
	}
	return store.WebhookSignatureModeScionV1
}
