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
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reflectFillForPeerProjection populates every exported field of v recursively
// with a deterministic non-zero value so allowlist projection tests fail closed
// if any field is added to store.Agent or AgentWithCapabilities in the future.
func reflectFillForPeerProjection(v reflect.Value, depth int) {
	if !v.IsValid() || !v.CanSet() || depth > 5 {
		return
	}
	t := v.Type()
	if t == reflect.TypeOf(time.Time{}) {
		v.Set(reflect.ValueOf(time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC)))
		return
	}
	switch t.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(7)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(7)
	case reflect.Float32, reflect.Float64:
		v.SetFloat(1.5)
	case reflect.String:
		v.SetString("filled")
	case reflect.Interface:
		v.Set(reflect.ValueOf(map[string]any{"ok": true}))
	case reflect.Ptr:
		elem := reflect.New(t.Elem())
		reflectFillForPeerProjection(elem.Elem(), depth+1)
		v.Set(elem)
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			v.SetBytes([]byte("filled"))
			return
		}
		s := reflect.MakeSlice(t, 1, 1)
		reflectFillForPeerProjection(s.Index(0), depth+1)
		v.Set(s)
	case reflect.Map:
		m := reflect.MakeMapWithSize(t, 1)
		k := reflect.New(t.Key()).Elem()
		reflectFillForPeerProjection(k, depth+1)
		val := reflect.New(t.Elem()).Elem()
		reflectFillForPeerProjection(val, depth+1)
		m.SetMapIndex(k, val)
		v.Set(m)
	case reflect.Struct:
		for i := range t.NumField() {
			if t.Field(i).IsExported() {
				reflectFillForPeerProjection(v.Field(i), depth+1)
			}
		}
	}
}

// TestProjectPeerAgentSummary_OnlyAllowlistedFieldsNonZero populates every
// exported field of store.Agent and AgentWithCapabilities, runs
// projectPeerAgentSummary, and verifies both struct-level reflection and wire
// JSON keys against the exact allowlist.
func TestProjectPeerAgentSummary_OnlyAllowlistedFieldsNonZero(t *testing.T) {
	var full AgentWithCapabilities
	reflectFillForPeerProjection(reflect.ValueOf(&full).Elem(), 0)

	projected := projectPeerAgentSummary(full)

	allowedAgentFields := map[string]bool{
		"ID":                  true,
		"Slug":                true,
		"Name":                true,
		"Template":            true,
		"ProjectID":           true,
		"Project":             true,
		"ProjectSlug":         true,
		"Labels":              true,
		"Phase":               true,
		"Activity":            true,
		"SuspendReason":       true,
		"SuspendPolicy":       true,
		"ContainerStatus":     true,
		"MessageMode":         true,
		"Ancestry":            true,
		"CreatedBy":           true,
		"Created":             true,
		"Updated":             true,
		"LastActivityEvent":   true,
		"Deletion":            true,
		"HarnessConfig":       true,
		"DeletedAt":           true,
		"LastSeen":            true,
		"ExitReason":          true,
		"StalledFromActivity": true,
		"ProvisionedOnly":     true,
	}
	allowedWrapperFields := map[string]bool{
		"Agent":          true,
		"Cap":            true,
		"Messageability": true,
		"Harness":        true,
		"HarnessVendor":  true,
		"ModelSize":      true,
		"Decisions":      true,
	}

	// 1. Struct-level reflection check on store.Agent: every non-allowlisted
	// field must be strictly zero, and every allowlisted field must be non-zero.
	agentVal := reflect.ValueOf(projected.Agent)
	agentType := agentVal.Type()
	for i := range agentType.NumField() {
		f := agentType.Field(i)
		if !f.IsExported() {
			continue
		}
		isZero := agentVal.Field(i).IsZero()
		if allowedAgentFields[f.Name] {
			assert.False(t, isZero, "allowlisted store.Agent.%s must be copied", f.Name)
		} else {
			assert.True(t, isZero, "non-allowlisted store.Agent.%s must be zero on peer rows", f.Name)
		}
	}

	// 2. Struct-level reflection check on AgentWithCapabilities wrapper fields.
	wrapVal := reflect.ValueOf(projected)
	wrapType := wrapVal.Type()
	for i := range wrapType.NumField() {
		f := wrapType.Field(i)
		if !f.IsExported() || f.Name == "Agent" {
			continue
		}
		isZero := wrapVal.Field(i).IsZero()
		if allowedWrapperFields[f.Name] {
			assert.False(t, isZero, "allowlisted AgentWithCapabilities.%s must be copied", f.Name)
		} else {
			assert.True(t, isZero, "non-allowlisted AgentWithCapabilities.%s must be zero on peer rows", f.Name)
		}
	}

	// 3. Wire JSON key check: every emitted JSON key is either in the allowlist
	// or one of the non-omitempty Go zero scalars carrying no peer data.
	raw, err := json.Marshal(projected)
	require.NoError(t, err)
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &wire))

	allowedJSONKeys := map[string]bool{
		"id":                  true,
		"slug":                true,
		"name":                true,
		"template":            true,
		"projectId":           true,
		"project":             true,
		"projectSlug":         true,
		"labels":              true,
		"phase":               true,
		"activity":            true,
		"suspendReason":       true,
		"suspendPolicy":       true,
		"containerStatus":     true,
		"messageMode":         true,
		"ancestry":            true,
		"createdBy":           true,
		"created":             true,
		"updated":             true,
		"lastActivityEvent":   true,
		"deletion":            true,
		"harnessConfig":       true,
		"deletedAt":           true,
		"lastSeen":            true,
		"exitReason":          true,
		"stalledFromActivity": true,
		"provisionedOnly":     true,
		"_capabilities":       true,
		"_messageability":     true,
		"harness":             true,
		"harnessVendor":       true,
		"modelSize":           true,
		"decisions":           true,
	}
	nonOmitEmptyZeroWire := map[string]string{
		"detached":     "false",
		"stateVersion": "0",
		"generation":   "0",
		"startedAt":    `"0001-01-01T00:00:00Z"`,
	}

	for key := range allowedJSONKeys {
		assert.Contains(t, wire, key, "allowlisted JSON key %q must be emitted", key)
	}
	for key, val := range wire {
		if allowedJSONKeys[key] {
			continue
		}
		wantZero, ok := nonOmitEmptyZeroWire[key]
		if assert.True(t, ok, "unexpected non-allowlisted JSON key %q=%s emitted on peer row", key, string(val)) {
			assert.Equal(t, wantZero, string(val), "non-omitempty zero key %q must carry zero value", key)
		}
	}

	// 4. Compact view parity on projected peer row: creatorName and message are
	// empty while discovery badges and metadata are retained.
	compact := toCompact(projected)
	assert.Empty(t, compact.CreatorName)
	assert.Empty(t, compact.Message)
	assert.Equal(t, projected.Harness, compact.Harness)
	assert.Equal(t, projected.HarnessVendor, compact.HarnessVendor)
	assert.Equal(t, projected.ModelSize, compact.ModelSize)
	assert.Equal(t, projected.HarnessConfig, compact.HarnessConfig)
	assert.Equal(t, projected.Ancestry, compact.Ancestry)
	assert.Equal(t, projected.Labels, compact.Labels)
}

type stubPeerProjectionAgentIdentity struct {
	id        string
	projectID string
	ancestry  []string
}

func (s *stubPeerProjectionAgentIdentity) ID() string        { return s.id }
func (s *stubPeerProjectionAgentIdentity) Type() string      { return "agent" }
func (s *stubPeerProjectionAgentIdentity) ProjectID() string { return s.projectID }
func (s *stubPeerProjectionAgentIdentity) Scopes() []AgentTokenScope {
	return []AgentTokenScope{ScopeProjectRead}
}
func (s *stubPeerProjectionAgentIdentity) HasScope(sc AgentTokenScope) bool {
	return sc == ScopeProjectRead
}
func (s *stubPeerProjectionAgentIdentity) Ancestry() []string   { return s.ancestry }
func (s *stubPeerProjectionAgentIdentity) OriginUserID() string { return "user-1" }
func (s *stubPeerProjectionAgentIdentity) TokenID() string      { return "tok-1" }

func TestAgentCanReadFullListRow_Boundaries(t *testing.T) {
	caller := &stubPeerProjectionAgentIdentity{
		id:        "agent-self",
		projectID: "proj-1",
		ancestry:  []string{"user-1", "agent-parent"},
	}

	t.Run("nil inputs fail closed", func(t *testing.T) {
		assert.False(t, agentCanReadFullListRow(nil, &store.Agent{ID: "agent-self", ProjectID: "proj-1"}))
		assert.False(t, agentCanReadFullListRow(caller, nil))
	})

	t.Run("hub delivery identity fails closed", func(t *testing.T) {
		var hd *authz.HubDeliveryIdentity
		assert.False(t, agentCanReadFullListRow(hd, &store.Agent{ID: "agent-self", ProjectID: "proj-1"}))
	})

	t.Run("empty caller ID or project ID fails closed", func(t *testing.T) {
		assert.False(t, agentCanReadFullListRow(&stubPeerProjectionAgentIdentity{id: "", projectID: "proj-1"}, &store.Agent{ID: "", ProjectID: "proj-1"}))
		assert.False(t, agentCanReadFullListRow(&stubPeerProjectionAgentIdentity{id: "agent-self", projectID: ""}, &store.Agent{ID: "agent-self", ProjectID: ""}))
	})

	t.Run("self in same project is full", func(t *testing.T) {
		assert.True(t, agentCanReadFullListRow(caller, &store.Agent{ID: "agent-self", ProjectID: "proj-1"}))
	})

	t.Run("self in different project is projected", func(t *testing.T) {
		assert.False(t, agentCanReadFullListRow(caller, &store.Agent{ID: "agent-self", ProjectID: "proj-2"}))
	})

	t.Run("direct child and grandchild in same project are full", func(t *testing.T) {
		assert.True(t, agentCanReadFullListRow(caller, &store.Agent{
			ID:        "agent-child",
			ProjectID: "proj-1",
			Ancestry:  []string{"user-1", "agent-self"},
		}))
		assert.True(t, agentCanReadFullListRow(caller, &store.Agent{
			ID:        "agent-grandchild",
			ProjectID: "proj-1",
			Ancestry:  []string{"user-1", "agent-self", "agent-child"},
		}))
	})

	t.Run("child in different project is projected", func(t *testing.T) {
		assert.False(t, agentCanReadFullListRow(caller, &store.Agent{
			ID:        "agent-other-child",
			ProjectID: "proj-2",
			Ancestry:  []string{"user-1", "agent-self"},
		}))
	})

	t.Run("unrelated peer and ancestor in same project are projected", func(t *testing.T) {
		assert.False(t, agentCanReadFullListRow(caller, &store.Agent{
			ID:        "agent-peer",
			ProjectID: "proj-1",
			Ancestry:  []string{"user-2"},
		}))
		assert.False(t, agentCanReadFullListRow(caller, &store.Agent{
			ID:        "agent-parent",
			ProjectID: "proj-1",
			Ancestry:  []string{"user-1"},
		}))
	})
}
