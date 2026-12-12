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
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestRevokeSuspendedCredentialsCallersAreAClosedSet pins the callers of
// Server.revokeSuspendedCredentials across the root module (ptone/scion#7648).
//
// revokeSuspendedCredentials records its agent_credential_revoke audit with
// the system actor when ctx carries no principal. That fallback is deliberate
// for hub-internal suspend paths (scheduler auto-suspend and token-budget
// breach suspend) while suspendAgent carries the HTTP request principal, but a
// future request-path caller without a principal would silently be attributed
// to system. Any new caller (or string-literal reference) fails here so its
// audit actor is reviewed explicitly.
func TestRevokeSuspendedCredentialsCallersAreAClosedSet(t *testing.T) {
	// authzop/catalog.go names "revokeSuspendedCredentials" as a string literal
	// in its mutation classification table (not a caller).
	catalogEntries := map[string]bool{
		"pkg/hub/authzop/catalog.go MutationClassifications": true,
	}

	var callers, catalogRefs []string
	for _, ref := range moduleReferences(t, map[string]bool{"revokeSuspendedCredentials": true}) {
		if catalogEntries[ref] {
			catalogRefs = append(catalogRefs, ref)
			continue
		}
		callers = append(callers, ref)
	}

	assert.Equal(t, []string{
		"pkg/hub/deps_substratesnapshots.go substrateSnapshotsDeps.FinalizeSuspendedAfterSnapshotOp",
		"pkg/hub/handlers_agent_lifecycle.go Server.suspendAgent",
		"pkg/hub/server.go Server.autoSuspendAgent",
		"pkg/hub/server.go Server.completeAutoSuspendRecord",
		"pkg/hub/token_budget_breach.go Server.budgetSuspendAgent",
	}, callers)

	assert.Equal(t, []string{
		"pkg/hub/authzop/catalog.go MutationClassifications",
	}, catalogRefs)
}
