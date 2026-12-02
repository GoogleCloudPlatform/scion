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
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
)

// agentDeletionStateEntSetters are the ent mutation/builder methods that write
// agents.deletion_state. Only pkg/store/entadapter/agent_deletion_store.go
// (applyAgentDeletionFields, behind EnforceDeletionHoldSurvival) may call them.
var agentDeletionStateEntSetters = map[string]bool{
	"SetDeletionState":         true,
	"SetNillableDeletionState": true,
	"ClearDeletionState":       true,
	"UpdateDeletionState":      true,
}

// TestAgentDeletionStateStoreWritersAreAClosedSet asserts across the entire
// module that every non-generated, non-test write to agents.deletion_state
// goes through the single store-layer choke point
// (pkg/store/entadapter/agent_deletion_store.go applyAgentDeletionFields,
// which runs store.EnforceDeletionHoldSurvival first).
func TestAgentDeletionStateStoreWritersAreAClosedSet(t *testing.T) {
	got := moduleReferences(t, agentDeletionStateEntSetters, filepath.Join("pkg", "ent"))
	sort.Strings(got)
	want := []string{
		"pkg/store/entadapter/agent_deletion_store.go applyAgentDeletionFields",
	}
	assert.Equal(t, want, got,
		"a new writer of agents.deletion_state bypassed the H3a choke point in applyAgentDeletionFields / EnforceDeletionHoldSurvival")
}

// agentDeletionHoldExitFields are the unique field and constant names that
// authorize exiting a P6.2 trajectory capture custody hold (H3a).
var agentDeletionHoldExitNames = map[string]bool{
	"HoldExit":                  true,
	"DeletionHoldExitCompleted": true,
	"DeletionHoldExitForce":     true,
	"DeletionHoldExitLoss":      true,
}

// wantAgentDeletionHoldExitWriters is the closed set of non-store functions
// permitted to authorize exiting a trajectory capture custody hold. Adding a
// new exit path requires an explicit review against the H3a invariant (only:
// confirmed teardown after harvest, authorized force delete with audit+gap,
// or explicit loss path with audit+gap).
var wantAgentDeletionHoldExitWriters = map[string]string{
	"pkg/hub/agent_delete_engine.go deletionEngine.run": "deleting -> finalizing after confirmed teardown (completed) or authorized force delete (force)",
}

// TestAgentDeletionHoldExitWritersAreAClosedSet fails if any code outside
// pkg/store sets DeletionFields.HoldExit or references a DeletionHoldExit*
// authorization constant without being in wantAgentDeletionHoldExitWriters.
func TestAgentDeletionHoldExitWritersAreAClosedSet(t *testing.T) {
	refs := moduleFieldUses(t, agentDeletionHoldExitNames, filepath.Join("pkg", "store"), filepath.Join("pkg", "ent"))
	selRefs := moduleReferences(t, agentDeletionHoldExitNames, filepath.Join("pkg", "store"), filepath.Join("pkg", "ent"))
	seen := make(map[string]bool, len(refs)+len(selRefs))
	for _, r := range refs {
		seen[r] = true
	}
	for _, r := range selRefs {
		seen[r] = true
	}
	var got []string
	for r := range seen {
		got = append(got, r)
	}
	sort.Strings(got)

	var want []string
	for k := range wantAgentDeletionHoldExitWriters {
		want = append(want, k)
	}
	sort.Strings(want)

	assert.Equal(t, want, got,
		"unexpected writer of DeletionFields.HoldExit / DeletionHoldExit* — every exit from trajectory capture hold must satisfy P6.2 H3a")
}
