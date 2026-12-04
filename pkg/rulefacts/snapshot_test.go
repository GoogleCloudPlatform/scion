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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
	raw, err := rulefacts.MarshalTriggerChatSnapshot(f)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(raw), rulefacts.MaxTriggerChatSnapshotBytes)

	hydrated, err := rulefacts.UnmarshalTriggerChatSnapshot(raw)
	require.NoError(t, err)
	require.Contains(t, hydrated, "message")
	assert.Equal(t, "trigger_chat.Message", hydrated["message"].ObjectTypeName())
	assert.True(t, hydrated["message"].Has("context"))
	if actor, ok := hydrated["actor"]; ok {
		assert.Equal(t, "trigger_chat.End", actor.ObjectTypeName())
	}

	// Malformed / unexpected top-level key fails closed.
	_, err = rulefacts.UnmarshalTriggerChatSnapshot([]byte(`{"message":{},"recipient":{"id":"leak"}}`))
	require.Error(t, err)
}
