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

package entadapter

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// workspaceMigrationSafetyClass records how a writer of agents.applied_config
// is safe against racing with CommitProjectWorkspaceMigration.
type workspaceMigrationSafetyClass int

const (
	// migrationSafetyRowLockedTx holds row locks in its own transaction and
	// either checks the workspace migration claim, is the commit itself, or
	// edits only non-workspace keys on a FOR UPDATE-locked row.
	migrationSafetyRowLockedTx workspaceMigrationSafetyClass = iota
	// migrationSafetyStartDoubleCheck runs under the start/reincarnate
	// double-check protocol.
	migrationSafetyStartDoubleCheck
	// migrationSafetyStateVersionCAS relies on state_version compare-and-set
	// (incremented by CommitProjectWorkspaceMigration) so stale snapshots
	// fail with ErrVersionConflict.
	migrationSafetyStateVersionCAS
	// migrationSafetyPreservesMigratedFields preserves migrated workspace
	// fields (Workspace, GitClone, Branch) from the freshly read row.
	migrationSafetyPreservesMigratedFields
	// migrationSafetyNotReachable cannot race with a live migration commit
	// (e.g., new-row insert guarded by caller, soft-deleted rows only, or
	// pre-serving startup backfill).
	migrationSafetyNotReachable
)

func (c workspaceMigrationSafetyClass) String() string {
	switch c {
	case migrationSafetyRowLockedTx:
		return "row_locked_tx"
	case migrationSafetyStartDoubleCheck:
		return "start_double_check"
	case migrationSafetyStateVersionCAS:
		return "state_version_cas"
	case migrationSafetyPreservesMigratedFields:
		return "preserves_migrated_fields"
	case migrationSafetyNotReachable:
		return "not_reachable"
	default:
		return "unknown"
	}
}

// entAppliedConfigMigrationSafety lists every function in pkg/store/entadapter
// that calls SetAppliedConfig, SetNillableAppliedConfig, or ClearAppliedConfig,
// together with its workspace-migration safety class. Any new writer fails
// TestAppliedConfigWritersWorkspaceMigrationSafety until classified here.
//
// Cross-reference: when adding a new store.Store method here that persists
// agents.applied_config from pkg/hub, also add that method name to
// hubAppliedConfigStoreMethods in pkg/hub/workspace_migration_writers_test.go.
var entAppliedConfigMigrationSafety = map[string]workspaceMigrationSafetyClass{
	"CreateAgent":                         migrationSafetyNotReachable,
	"buildAgentUpdate":                    migrationSafetyStateVersionCAS,
	"UpdateAgentConfig":                   migrationSafetyStateVersionCAS,
	"UpdateAgentAppliedConfigMaintenance": migrationSafetyStateVersionCAS,
	"FailSoftDeletedAgentReincarnation":   migrationSafetyNotReachable,
	"clearRuntimeTargetOnce":              migrationSafetyRowLockedTx,
	"SetAgentRuntimeTarget":               migrationSafetyRowLockedTx,
	"setAgentNativeCloudRunOnce":          migrationSafetyRowLockedTx,
	"applySucceededAgentInfo":             migrationSafetyRowLockedTx,
	"backfillAgentRole":                   migrationSafetyNotReachable,
	"CommitProjectWorkspaceMigration":     migrationSafetyRowLockedTx,
}

func scanEntAppliedConfigWriters(fset *token.FileSet, files []*ast.File) map[string]*ast.FuncDecl {
	found := map[string]*ast.FuncDecl{}
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			calls := funcCalls(fn)
			if calls["SetAppliedConfig"] || calls["SetNillableAppliedConfig"] || calls["ClearAppliedConfig"] {
				found[fn.Name.Name] = fn
			}
		}
	}
	return found
}

// TestAppliedConfigWritersWorkspaceMigrationSafety pins the store-layer
// invariant that every function writing agents.applied_config in
// pkg/store/entadapter is classified for workspace-migration safety and
// satisfies the structural contract of its class.
func TestAppliedConfigWritersWorkspaceMigrationSafety(t *testing.T) {
	names, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		f, err := parser.ParseFile(fset, name, src, 0)
		require.NoError(t, err)
		files = append(files, f)
	}

	found := scanEntAppliedConfigWriters(fset, files)

	var unlisted []string
	for name := range found {
		if _, ok := entAppliedConfigMigrationSafety[name]; !ok {
			unlisted = append(unlisted, name)
		}
	}
	sort.Strings(unlisted)
	assert.Empty(t, unlisted, "new applied_config writer(s) in pkg/store/entadapter must be classified in entAppliedConfigMigrationSafety")

	for name, class := range entAppliedConfigMigrationSafety {
		assert.Contains(t, found, name, "listed writer %s no longer writes applied_config; remove it from entAppliedConfigMigrationSafety", name)
		assert.NotEqual(t, "unknown", class.String(), "writer %s has unknown migration-safety class", name)
	}

	// Verify key structural invariants on the store writers.
	if fn, ok := found["CommitProjectWorkspaceMigration"]; ok {
		calls := funcCalls(fn)
		assert.True(t, calls["AddStateVersion"], "CommitProjectWorkspaceMigration must bump state_version via AddStateVersion")
		assert.True(t, calls["ForUpdate"], "CommitProjectWorkspaceMigration must lock rows with ForUpdate")
	}
	for _, casName := range []string{"buildAgentUpdate", "UpdateAgentConfig", "UpdateAgentAppliedConfigMaintenance", "FailSoftDeletedAgentReincarnation"} {
		fn, ok := found[casName]
		require.True(t, ok, "expected CAS writer %s to be present in entadapter", casName)
		calls := funcCalls(fn)
		assert.True(t, calls["StateVersionEQ"], "%s must enforce state_version CAS (StateVersionEQ)", casName)
	}

	// Planted negative check: an unlisted writer must be caught by the scanner.
	planted := `package entadapter
func sneakyAppliedConfigWriter(c *ent.Client) {
	_ = c.Agent.UpdateOneID(uuid.Nil).SetAppliedConfig("{}")
}
`
	pf, err := parser.ParseFile(fset, "planted_migration_writer.go", planted, 0)
	require.NoError(t, err)
	plantedFound := scanEntAppliedConfigWriters(fset, []*ast.File{pf})
	require.Contains(t, plantedFound, "sneakyAppliedConfigWriter")
	_, listed := entAppliedConfigMigrationSafety["sneakyAppliedConfigWriter"]
	assert.False(t, listed, "unlisted planted writer must not be in entAppliedConfigMigrationSafety")
}
