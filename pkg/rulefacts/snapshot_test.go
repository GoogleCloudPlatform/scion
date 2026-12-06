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

package rulefacts_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testSnapshotCapBytes = 64 * 1024

// TestAllScopes_NoTriggerNamespaceCollision enforces R4 Amendment A2 §A2.2:
// no facts scope may ever be named "trigger" because that namespace is reserved
// for environment-root object types (such as "trigger.Event").
func TestAllScopes_NoTriggerNamespaceCollision(t *testing.T) {
	for _, sc := range rulefacts.AllScopes {
		assert.NotEqual(t, "trigger", string(sc), "facts scope name %q collides with reserved environment namespace 'trigger'", sc)
	}
	assert.Equal(t, "trigger.Event", rulefacts.EnvTypeName("trigger", "Event"))
}

// TestTriggerChatSnapshot_RoundTripAndNoInvisibleFields pins R4-1 [D1] + A4:
// MarshalTriggerChatSnapshot serializes only ProjectObjects(trigger_chat) fields
// and UnmarshalTriggerChatSnapshot hydrates typed *Object values faithfully.
func TestTriggerChatSnapshot_RoundTripAndNoInvisibleFields(t *testing.T) {
	f := fullSampleFacts()
	raw, err := rulefacts.MarshalTriggerChatSnapshot(f, testSnapshotCapBytes)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(raw), testSnapshotCapBytes)

	// rev10048 R1 [D1]: recursively verify every marshaled JSON key against
	// rulefacts.TypeSet(ScopeTriggerChat) so no invisible path can ever leak.
	typeByName := make(map[string]celengine.ObjectTypeDecl)
	for _, decl := range rulefacts.TypeSet(rulefacts.ScopeTriggerChat) {
		typeByName[decl.Name] = decl
	}
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	var walkObject func(path, typeName string, obj map[string]any)
	walkObject = func(path, typeName string, obj map[string]any) {
		decl, ok := typeByName[typeName]
		require.True(t, ok, "unknown declared type %q at %s", typeName, path)
		for k, v := range obj {
			ft, allowed := decl.Fields[k]
			require.True(t, allowed, "R1 [D1]: undeclared field %s.%s found in trigger_chat snapshot", path, k)
			if _, isObjType := typeByName[ft.String()]; isObjType {
				if subMap, isMap := v.(map[string]any); isMap {
					walkObject(path+"."+k, ft.String(), subMap)
				}
			}
		}
	}
	for topKey, topVal := range decoded {
		subMap, ok := topVal.(map[string]any)
		require.True(t, ok, "top-level key %q must be an object", topKey)
		switch topKey {
		case "message":
			walkObject("message", rulefacts.ScopedTypeName(rulefacts.ScopeTriggerChat, "Message"), subMap)
		case "actor", "target":
			walkObject(topKey, rulefacts.ScopedTypeName(rulefacts.ScopeTriggerChat, "End"), subMap)
		default:
			t.Fatalf("R1 [D1]: unexpected top-level key %q in trigger_chat snapshot", topKey)
		}
	}

	hydrated, err := rulefacts.UnmarshalTriggerChatSnapshot(raw, testSnapshotCapBytes)
	require.NoError(t, err)
	require.Contains(t, hydrated, "message")
	assert.Equal(t, "trigger_chat.Message", hydrated["message"].ObjectTypeName())
	assert.True(t, hydrated["message"].Has("context"))
	if actor, ok := hydrated["actor"]; ok {
		assert.Equal(t, "trigger_chat.End", actor.ObjectTypeName())
	}

	// Malformed / unexpected top-level key fails closed.
	_, err = rulefacts.UnmarshalTriggerChatSnapshot([]byte(`{"message":{},"recipient":{"id":"leak"}}`), testSnapshotCapBytes)
	require.Error(t, err)

	// rev10048 R1: unexpected nested keys fail closed at every nesting depth (kills mutant M7).
	_, err = rulefacts.UnmarshalTriggerChatSnapshot([]byte(`{"message":{"kind":"text","invisible_field":"secret"}}`), testSnapshotCapBytes)
	require.Error(t, err, "UnmarshalTriggerChatSnapshot must reject undeclared nested key in message")
	_, err = rulefacts.UnmarshalTriggerChatSnapshot([]byte(`{"message":{"kind":"text"},"actor":{"kind":"user","secret_attr":"leak"}}`), testSnapshotCapBytes)
	require.Error(t, err, "UnmarshalTriggerChatSnapshot must reject undeclared nested key in actor")
	_, err = rulefacts.UnmarshalTriggerChatSnapshot([]byte(`{"message":{"kind":"text","context":{"conversation":{"id":"c1","bogus":"x"}}}}`), testSnapshotCapBytes)
	require.Error(t, err, "UnmarshalTriggerChatSnapshot must reject undeclared nested key in message.context.conversation")

	// sec10048 L3 + O4 FINAL ruling: snapshots exceeding maxBytes fail closed with *SnapshotTooLargeError.
	oversizedJSON := []byte(`{"message":{"kind":"text","body":"` + strings.Repeat("b", testSnapshotCapBytes+1) + `"}}`)
	_, err = rulefacts.UnmarshalTriggerChatSnapshot(oversizedJSON, testSnapshotCapBytes)
	require.Error(t, err, "UnmarshalTriggerChatSnapshot must reject snapshots > maxBytes")
	assert.True(t, errors.Is(err, rulefacts.ErrTriggerChatSnapshotTooLarge))
}

// TestTriggerChatSnapshot_O4FinalBudgetPins enforces triggers-arch O4 FINAL ruling:
//  1. Worst-case realistic object (16 KiB all-quote body, 200 participants, 50 mentions,
//     20 labels, max-ish strings, HTML chars <>& without 6x escaping) fits under 64 KiB.
//  2. 16 KiB all-control-char body exceeds 64 KiB and returns *SnapshotTooLargeError
//     with exact size/cap metadata (and no body text).
//  3. Over-cap [D2] body (>16 KiB) sets body_truncated=true, bytes=original length,
//     and snapshot body equals rulefacts.Project's body for the same input.
func TestTriggerChatSnapshot_O4FinalBudgetPins(t *testing.T) {
	// Pin (1): worst-case realistic object fits under 64 KiB.
	realistic := fullSampleFacts()
	realistic.Message.Body = strings.Repeat(`"`, rulefacts.MaxBodyBytes)
	realistic.Message.Bytes = int64(len(realistic.Message.Body))
	realistic.Message.BodyTruncated = false
	realistic.Conversation.UserParticipantIDs = make([]string, 100)
	realistic.Conversation.AgentParticipantIDs = make([]string, 100)
	for i := 0; i < 100; i++ {
		realistic.Conversation.UserParticipantIDs[i] = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		realistic.Conversation.AgentParticipantIDs[i] = fmt.Sprintf("11111111-1111-4111-8111-%012d", i)
	}
	realistic.Mentions.UserIDs = realistic.Conversation.UserParticipantIDs[:25]
	realistic.Mentions.AgentIDs = realistic.Conversation.AgentParticipantIDs[:25]
	realistic.Sender.Attributes.Labels = make(map[string]string, 20)
	for i := 0; i < 20; i++ {
		realistic.Sender.Attributes.Labels[fmt.Sprintf("label-key-%02d", i)] = strings.Repeat("v", 40)
	}

	rawRealistic, err := rulefacts.MarshalTriggerChatSnapshot(realistic, testSnapshotCapBytes)
	require.NoError(t, err, "O4 Pin 1: worst-case realistic object must fit under 64 KiB")
	assert.LessOrEqual(t, len(rawRealistic), testSnapshotCapBytes)
	assert.False(t, strings.HasSuffix(string(rawRealistic), "\n"), "encoded snapshot must trim trailing newline")

	// Also confirm SetEscapeHTML(false) avoids 6x expansion on '<', '>', '&'.
	htmlFacts := fullSampleFacts()
	htmlFacts.Message.Body = strings.Repeat("<>&", 100)
	rawHTML, err := rulefacts.MarshalTriggerChatSnapshot(htmlFacts, testSnapshotCapBytes)
	require.NoError(t, err)
	assert.Contains(t, string(rawHTML), "<>&", "SetEscapeHTML(false) must preserve <>& verbatim")

	// Pin (2): 16 KiB all-control-char body expands 6x (~96 KiB) and returns *SnapshotTooLargeError.
	ctrlFacts := fullSampleFacts()
	ctrlFacts.Message.Body = strings.Repeat("\x00", rulefacts.MaxBodyBytes)
	ctrlFacts.Message.Bytes = int64(len(ctrlFacts.Message.Body))
	_, err = rulefacts.MarshalTriggerChatSnapshot(ctrlFacts, testSnapshotCapBytes)
	require.Error(t, err, "O4 Pin 2: 16 KiB all-control-char body must exceed 64 KiB")
	assert.True(t, errors.Is(err, rulefacts.ErrTriggerChatSnapshotTooLarge))
	var tooLarge *rulefacts.SnapshotTooLargeError
	require.True(t, errors.As(err, &tooLarge))
	assert.Greater(t, tooLarge.Size, testSnapshotCapBytes)
	assert.Equal(t, testSnapshotCapBytes, tooLarge.MaxBytes)
	assert.NotContains(t, err.Error(), "\x00", "error text must never contain message body")

	// Pin (3): over-cap [D2] body (>16 KiB) preserves rulefacts.Project body, bytes=original, body_truncated=true.
	rawOverCap := strings.Repeat("hello-world-1234", (rulefacts.MaxBodyBytes/16)+100)
	require.Greater(t, len(rawOverCap), rulefacts.MaxBodyBytes)
	overFacts := fullSampleFacts()
	overFacts.Message.Body = rawOverCap
	overFacts.Message.Bytes = 0
	overFacts.Message.BodyTruncated = false

	projected := rulefacts.Project(overFacts, rulefacts.ScopeTriggerChat)
	projMsg := projected.Map()["message"].(map[string]any)
	snapRaw, err := rulefacts.MarshalTriggerChatSnapshot(overFacts, testSnapshotCapBytes)
	require.NoError(t, err, "O4 Pin 3: over-cap normal body must marshal cleanly under 64 KiB after rulefacts truncation")
	snapObjs, err := rulefacts.UnmarshalTriggerChatSnapshot(snapRaw, testSnapshotCapBytes)
	require.NoError(t, err)
	snapBody, _ := snapObjs["message"].ObjectField("body")
	snapBytes, _ := snapObjs["message"].ObjectField("bytes")
	snapTrunc, _ := snapObjs["message"].ObjectField("body_truncated")
	assert.Equal(t, projMsg["body"], snapBody, "O4 Pin 3: snapshot body must equal rulefacts.Project body verbatim")
	assert.Equal(t, int64(len(rawOverCap)), snapBytes, "O4 Pin 3: message.bytes must equal original untruncated length")
	assert.Equal(t, true, snapTrunc, "O4 Pin 3: message.body_truncated must be true")
}
