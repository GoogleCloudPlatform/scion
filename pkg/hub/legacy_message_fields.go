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
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// ErrCodeLegacyMessageField is returned with HTTP 400 when a client sends a
	// non-zero retired message wire field (channel, thread_id, observer_only,
	// or plain:true) on an agent/user message ingress or scheduled payload.
	ErrCodeLegacyMessageField = "legacy_message_field"

	// ErrCodeInboundSurfaceRequired is returned with HTTP 400 when a broker
	// inbound request omits the required top-level surface field.
	ErrCodeInboundSurfaceRequired = "inbound_surface_required"

	// ErrCodeInboundSurfaceMismatch is returned with HTTP 400 when a broker
	// inbound request's surface or message.channel disagrees with the
	// authenticated plugin identity.
	ErrCodeInboundSurfaceMismatch = "inbound_surface_mismatch"

	// maxInboundConversationFieldLen bounds display_name, external_ref,
	// parent_ref, and legacy_ref on broker inbound requests (audit I-2).
	maxInboundConversationFieldLen = 1024
)

// legacyFieldPolicy selects which non-zero legacy fields are rejected on a
// given ingress, and which nested JSON objects (e.g. "structured_message") are
// also inspected.
type legacyFieldPolicy struct {
	rejectChannel      bool
	rejectThreadID     bool
	rejectObserverOnly bool
	rejectPlain        bool
	nested             []string
}

var (
	legacyPolicyAgentMessage = legacyFieldPolicy{
		rejectChannel:      true,
		rejectThreadID:     true,
		rejectObserverOnly: true,
		rejectPlain:        true,
		nested:             []string{"structured_message"},
	}
	legacyPolicyOutboundMessage = legacyFieldPolicy{
		rejectChannel:  true,
		rejectThreadID: true,
	}
	legacyPolicyBroadcast = legacyFieldPolicy{
		rejectChannel:      true,
		rejectThreadID:     true,
		rejectObserverOnly: true,
		rejectPlain:        true,
		nested:             []string{"structured_message"},
	}
	legacyPolicyScheduledPayload = legacyFieldPolicy{
		rejectChannel:      true,
		rejectThreadID:     true,
		rejectObserverOnly: true,
		rejectPlain:        false, // triggers and schedules keep plain (D4)
	}
)

const (
	legacyReplacementChannel      = "routing is hub-derived; address a conversation with conversation_ref"
	legacyReplacementThreadID     = "conversation_ref / conversation_id"
	legacyReplacementObserverOnly = "hub-internal; omit observer_only"
	legacyReplacementPlain        = "use a trigger or scheduled event with plain"
)

func isNonEmptyJSONString(raw json.RawMessage) bool {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return false
	}
	return s != ""
}

func isTrueJSONBool(raw json.RawMessage) bool {
	var b bool
	if err := json.Unmarshal(raw, &b); err != nil {
		return false
	}
	return b
}

func checkLegacyMessageObject(obj map[string]json.RawMessage, policy legacyFieldPolicy) (field, replacement string) {
	// Match keys with strings.EqualFold — the same case-folding rule Go's
	// encoding/json uses — and scan every entry so mixed-case or duplicate-key
	// payloads (e.g. {"channel": "", "Channel": "slack"}) cannot bypass the 400.
	var hasChannel, hasThreadID, hasObserverOnly, hasPlain bool
	for k, raw := range obj {
		switch {
		case policy.rejectChannel && strings.EqualFold(k, "channel") && isNonEmptyJSONString(raw):
			hasChannel = true
		case policy.rejectThreadID && strings.EqualFold(k, "thread_id") && isNonEmptyJSONString(raw):
			hasThreadID = true
		case policy.rejectObserverOnly && strings.EqualFold(k, "observer_only") && isTrueJSONBool(raw):
			hasObserverOnly = true
		case policy.rejectPlain && strings.EqualFold(k, "plain") && isTrueJSONBool(raw):
			hasPlain = true
		}
	}
	switch {
	case hasChannel:
		return "channel", legacyReplacementChannel
	case hasThreadID:
		return "thread_id", legacyReplacementThreadID
	case hasObserverOnly:
		return "observer_only", legacyReplacementObserverOnly
	case hasPlain:
		return "plain", legacyReplacementPlain
	default:
		return "", ""
	}
}

// findLegacyMessageField inspects a JSON request body for non-zero legacy
// message fields according to policy. It is value-sensitive (zero values such
// as plain:false, channel:"", thread_id:"", observer_only:false, recipient:"",
// and any recipients value are accepted) and matches keys case-insensitively
// via strings.EqualFold to align with encoding/json.
func findLegacyMessageField(body []byte, policy legacyFieldPolicy) (field, replacement string) {
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&top); err != nil || top == nil {
		return "", ""
	}
	if f, r := checkLegacyMessageObject(top, policy); f != "" {
		return f, r
	}
	for _, key := range policy.nested {
		for k, raw := range top {
			if !strings.EqualFold(k, key) {
				continue
			}
			var sub map[string]json.RawMessage
			if err := json.Unmarshal(raw, &sub); err != nil || sub == nil {
				continue
			}
			if f, r := checkLegacyMessageObject(sub, policy); f != "" {
				return f, r
			}
		}
	}
	return "", ""
}

// hasTrailingJSONData reports whether body contains a valid first JSON value
// followed by non-whitespace trailing data.
func hasTrailingJSONData(body []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	var first json.RawMessage
	if err := dec.Decode(&first); err != nil {
		return false
	}
	var extra json.RawMessage
	return dec.Decode(&extra) != io.EOF
}

// rejectDecodedLegacyMessageFields enforces the retired-field 400 on decoded
// struct values (defense-in-depth after encoding/json decode so no key-folding
// or decoder quirk can populate retired fields on agent/broadcast ingress).
func rejectDecodedLegacyMessageFields(w http.ResponseWriter, topPlain bool, sm *messages.StructuredMessage) bool {
	if sm != nil {
		if sm.Channel != "" {
			writeLegacyMessageFieldError(w, "channel", legacyReplacementChannel)
			return true
		}
		if sm.ObserverOnly {
			writeLegacyMessageFieldError(w, "observer_only", legacyReplacementObserverOnly)
			return true
		}
		if sm.Plain {
			writeLegacyMessageFieldError(w, "plain", legacyReplacementPlain)
			return true
		}
	}
	if topPlain {
		writeLegacyMessageFieldError(w, "plain", legacyReplacementPlain)
		return true
	}
	return false
}

// rejectLegacyMessageFields buffers r.Body (bounded by maxBytes when positive),
// restores it byte-for-byte for the caller's decoder, and writes a typed HTTP
// 400 legacy_message_field error if a non-zero legacy field is present.
// Returns true when a response has already been written and the caller must
// return immediately without side effects.
func (s *Server) rejectLegacyMessageFields(w http.ResponseWriter, r *http.Request, policy legacyFieldPolicy, maxBytes int64) bool {
	if r.Body == nil {
		return false
	}
	reader := io.Reader(r.Body)
	if maxBytes > 0 {
		reader = http.MaxBytesReader(w, r.Body, maxBytes)
	}
	body, err := io.ReadAll(reader)
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large",
				"request body exceeds the maximum size", nil)
			return true
		}
	}
	field, replacement := findLegacyMessageField(body, policy)
	if field != "" {
		writeLegacyMessageFieldError(w, field, replacement)
		return true
	}
	if hasTrailingJSONData(body) {
		BadRequest(w, "Invalid request body: unexpected trailing data after JSON value")
		return true
	}
	return false
}

func writeLegacyMessageFieldError(w http.ResponseWriter, field, replacement string) {
	writeError(w, http.StatusBadRequest, ErrCodeLegacyMessageField,
		fmt.Sprintf("legacy message field %q is no longer accepted", field),
		map[string]interface{}{
			"field":       field,
			"replacement": replacement,
		})
}

// validateAndBindBrokerInboundSurface enforces the P5d broker inbound surface
// contract:
//  1. surface is required (400 inbound_surface_required).
//  2. surface="native" is refused (400, audit I-1); surface must be a valid
//     external surface.
//  3. display_name, external_ref, parent_ref, and legacy_ref are bounded to
//     <= 1024 bytes (400, audit I-2); parent_ref requires external_ref.
//  4. Channel and canonical surface are derived from the authenticated plugin
//     broker identity (Labels[pluginBrokerLabel] -> registered spoke ChannelID).
//     A disagreeing surface or message.channel returns 400
//     inbound_surface_mismatch.
func (s *Server) validateAndBindBrokerInboundSurface(
	ctx context.Context,
	w http.ResponseWriter,
	broker BrokerIdentity,
	surface, externalRef, parentRef, displayName, legacyRef string,
	bodyChannel string,
) (string, bool) {
	if surface == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInboundSurfaceRequired,
			"surface is required on broker inbound requests",
			map[string]interface{}{"field": "surface"})
		return "", false
	}
	if strings.EqualFold(surface, "native") {
		ValidationError(w, `surface "native" is reserved for hub-native conversations`,
			map[string]interface{}{"field": "surface"})
		return "", false
	}
	if _, err := messaging.SurfaceToChannel(surface); err != nil {
		ValidationError(w, fmt.Sprintf("invalid surface %q", surface),
			map[string]interface{}{"field": "surface"})
		return "", false
	}

	for _, f := range []struct {
		name string
		val  string
	}{
		{"display_name", displayName},
		{"external_ref", externalRef},
		{"parent_ref", parentRef},
		{"legacy_ref", legacyRef},
	} {
		if len(f.val) > maxInboundConversationFieldLen {
			ValidationError(w, fmt.Sprintf("%s exceeds maximum length of %d bytes", f.name, maxInboundConversationFieldLen),
				map[string]interface{}{"field": f.name})
			return "", false
		}
	}
	if parentRef != "" && externalRef == "" {
		ValidationError(w, "parent_ref requires external_ref to be set",
			map[string]interface{}{"field": "parent_ref"})
		return "", false
	}

	// Resolve authenticated plugin identity -> spoke channel -> canonical surface.
	// Fail closed on store errors (503) and refuse non-plugin runtime-broker
	// credentials (403); only plugin-labelled broker identities may deliver
	// chat inbound.
	if broker == nil || s.store == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"unable to verify plugin broker identity", nil)
		return "", false
	}
	rb, rbErr := s.store.GetRuntimeBroker(ctx, broker.ID())
	if rbErr != nil {
		if errors.Is(rbErr, store.ErrNotFound) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"broker inbound requires a registered plugin broker identity", nil)
			return "", false
		}
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"failed to verify plugin broker identity", nil)
		return "", false
	}
	var pluginName string
	if rb != nil && rb.Labels != nil {
		pluginName = rb.Labels[pluginBrokerLabel]
	}
	if pluginName == "" {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"broker inbound requires a plugin-labelled broker identity", nil)
		return "", false
	}

	spokeChannel := pluginName
	if bp := s.GetMessageBrokerProxy(); bp != nil {
		for _, ch := range bp.ListChannels() {
			if ch.Name == pluginName {
				spokeChannel = ch.RoutingKey()
				break
			}
		}
	}
	expectedSurface, mapErr := s.channelToSurfaceStrict(spokeChannel)
	if mapErr != nil || expectedSurface == "" || expectedSurface == "native" {
		// Fail closed: every broker plugin delivering inbound messages must
		// resolve to a built-in or declared non-native external surface.
		writeError(w, http.StatusBadRequest, ErrCodeInboundSurfaceMismatch,
			fmt.Sprintf("authenticated plugin %q has no declared external surface; declare a surface in plugin registration", spokeChannel),
			map[string]interface{}{"field": "surface"})
		return "", false
	}
	if surface != expectedSurface {
		writeError(w, http.StatusBadRequest, ErrCodeInboundSurfaceMismatch,
			fmt.Sprintf("surface %q does not match authenticated plugin surface %q", surface, expectedSurface),
			map[string]interface{}{"field": "surface", "expected": expectedSurface})
		return "", false
	}
	if bodyChannel != "" && bodyChannel != spokeChannel {
		bodySurf, bodyErr := s.channelToSurfaceStrict(bodyChannel)
		if bodyErr != nil || bodySurf != expectedSurface {
			writeError(w, http.StatusBadRequest, ErrCodeInboundSurfaceMismatch,
				fmt.Sprintf("message.channel %q does not match authenticated plugin channel %q", bodyChannel, spokeChannel),
				map[string]interface{}{"field": "channel", "expected": spokeChannel})
			return "", false
		}
	}
	return spokeChannel, true
}

// googleChatThreadRefRegexp matches Google Chat thread resource names
// ("spaces/<space>/threads/<thread>").
// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
var googleChatThreadRefRegexp = regexp.MustCompile(`^spaces/[A-Za-z0-9_-]+/threads/[A-Za-z0-9_.-]+$`)

// isGoogleChatThreadRef reports whether ref is a valid Google Chat thread
// resource name within the inbound field length bound.
// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
func isGoogleChatThreadRef(ref string) bool {
	return ref != "" && len(ref) <= maxInboundConversationFieldLen && googleChatThreadRefRegexp.MatchString(ref)
}

// parseNativeGoogleChatThreadRef checks whether a native group conversation's
// external_ref ("thread:<project>:<nativeRef>") holds a Google Chat thread
// resource name and returns the stripped surface-native ref.
// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
func parseNativeGoogleChatThreadRef(surface, kind, externalRef string) (string, bool) {
	if (surface != "" && surface != "native") || kind != "group" || !strings.HasPrefix(externalRef, "thread:") {
		return "", false
	}
	_, nativeRef, err := messaging.ParseThreadConversationExternalRef(externalRef)
	if err != nil || !isGoogleChatThreadRef(nativeRef) {
		return "", false
	}
	return nativeRef, true
}

// isNativeGoogleChatThreadConversation checks whether conv is a native group
// conversation carrying a Google Chat thread ref and returns the stripped ref.
// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
func isNativeGoogleChatThreadConversation(conv *store.Conversation) (string, bool) {
	if conv == nil {
		return "", false
	}
	return parseNativeGoogleChatThreadRef(conv.Surface, conv.Kind, conv.ExternalRef)
}

// isGChatSpokeIdentifier reports whether a registered spoke's routing key or
// plugin name identifies the scion-chat-app Google Chat spoke.
// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
func isGChatSpokeIdentifier(id string) bool {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "gchat", "googlechat", "google-chat", "google_chat", "chat-app", "scion-chat-app":
		return true
	default:
		return false
	}
}

// registeredGChatSpokeChannel looks up the registered scion-chat-app spoke's
// routing key (ChannelID) from the server's broker proxy. Never reads client
// input. Returns "" if no gchat/googlechat spoke is registered.
// TODO(#9690): remove once scion-chat-app moves to broker-authenticated inbound.
func (s *Server) registeredGChatSpokeChannel() string {
	bp := s.GetMessageBrokerProxy()
	if bp == nil {
		return ""
	}
	for _, ch := range bp.ListChannels() {
		rk := ch.RoutingKey()
		if isGChatSpokeIdentifier(rk) || isGChatSpokeIdentifier(ch.Name) {
			return rk
		}
		if surf, err := s.channelToSurfaceStrict(rk); err == nil && surf == "gchat" {
			return rk
		}
		if surf, err := s.channelToSurfaceStrict(ch.Name); err == nil && surf == "gchat" {
			return rk
		}
	}
	return ""
}
