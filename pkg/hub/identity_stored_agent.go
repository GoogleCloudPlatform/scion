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

import "github.com/GoogleCloudPlatform/scion/pkg/store"

// ---------------------------------------------------------------------------
// storedAgentIdentity adapts a persisted store.Agent record to the
// AgentIdentity interface. Used by the Message Broker retry path (D5) where
// the original JWT is not available. The identity is reconstructed from
// trusted stored data — the persisted ancestry built by the Hub.
// ---------------------------------------------------------------------------

// Compile-time interface assertion.
var _ AgentIdentity = (*storedAgentIdentity)(nil)

type storedAgentIdentity struct {
	agent *store.Agent
}

func (s *storedAgentIdentity) ID() string                      { return s.agent.ID }
func (s *storedAgentIdentity) Type() string                    { return "agent" }
func (s *storedAgentIdentity) ProjectID() string               { return s.agent.ProjectID }
func (s *storedAgentIdentity) Scopes() []AgentTokenScope       { return nil }
func (s *storedAgentIdentity) HasScope(_ AgentTokenScope) bool { return false }
func (s *storedAgentIdentity) Ancestry() []string              { return s.agent.Ancestry }
func (s *storedAgentIdentity) TokenID() string                 { return "" }

// localAncestryProvenance reports that this ancestry chain was read back
// from a hub-persisted store.Agent record, not from the request's JWT.
func (s *storedAgentIdentity) localAncestryProvenance() ancestryProvenance {
	return ancestryProvenanceStoreAgent
}

func (s *storedAgentIdentity) OriginUserID() string {
	if len(s.agent.Ancestry) > 0 {
		return s.agent.Ancestry[0]
	}
	return ""
}
