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

// Aliases for symbols moved to
// github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
)

type (
	AgentRole = agentrole.AgentRole
)

const (
	AgentRoleBaseline = agentrole.AgentRoleBaseline
	AgentRoleFull     = agentrole.AgentRoleFull
	AgentRoleNone     = agentrole.AgentRoleNone
	AgentRoleReadOnly = agentrole.AgentRoleReadOnly
)

var (
	CompareRoles       = agentrole.CompareRoles
	ScopesForRole      = agentrole.ScopesForRole
	ValidAgentRole     = agentrole.ValidAgentRole
	agentRoleAndScopes = agentrole.AgentRoleAndScopes
)

func minRole(p0 ...agentrole.AgentRole) agentrole.AgentRole {
	return agentrole.MinRole(p0...)
}

func roleOrdinal(p0 agentrole.AgentRole) int {
	return agentrole.RoleOrdinal(p0)
}
