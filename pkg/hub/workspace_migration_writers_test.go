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
	"fmt"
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

// hubMigrationSafetyClass records how a pkg/hub caller of a store method that
// persists agents.applied_config is safe against racing with
// CommitProjectWorkspaceMigration.
type hubMigrationSafetyClass int

const (
	// hubSafetyRowLockedTx acquires a row lock on the project inside its own
	// write transaction and checks for an active workspace migration claim.
	hubSafetyRowLockedTx hubMigrationSafetyClass = iota
	// hubSafetyStartDoubleCheck runs under the start or reincarnation
	// double-check protocol (beginStartDispatch / commitReincarnateClaim).
	hubSafetyStartDoubleCheck
	// hubSafetyStateVersionCAS relies on state_version compare-and-set
	// (incremented by CommitProjectWorkspaceMigration) with either no retry
	// or a retry that re-reads the row and edits only non-workspace fields.
	hubSafetyStateVersionCAS
	// hubSafetyPreservesMigratedFields merges a dispatch snapshot onto a
	// freshly read row via mergeDispatchedAppliedConfig, which never carries
	// Workspace, GitClone, or Branch from the stale snapshot.
	hubSafetyPreservesMigratedFields
	// hubSafetyNotReachable cannot write agents.applied_config for a live
	// non-deleted agent on a claimed project (e.g., soft-deleted rows only,
	// or broker RPC client methods named CreateAgent rather than store calls).
	hubSafetyNotReachable
)

// hubAppliedConfigWriters classifies every non-test function in pkg/hub that
// calls CreateAgent, UpdateAgent, UpdateAgentConfig,
// UpdateAgentAppliedConfigMaintenance, or FailSoftDeletedAgentReincarnation.
// Keys are "filename:FuncName" so broker-client methods sharing a name with
// store methods remain unambiguous.
var hubAppliedConfigWriters = map[string]hubMigrationSafetyClass{
	// Guarded in its own row-locked transaction:
	"agent_create_tx.go:commitAgentCreate":     hubSafetyRowLockedTx,
	"handlers_agents_core.go:applyAgentUpdate": hubSafetyRowLockedTx,

	// Preserves migrated Workspace / GitClone / Branch fields via mergeDispatchedAppliedConfig:
	"handlers_agents_core.go:persistDispatchedConfig": hubSafetyPreservesMigratedFields,
	"launch_dispatch.go:persistAcceptedLaunch":        hubSafetyPreservesMigratedFields,

	// Guarded by start / reincarnate double-check:
	"agent_pending_config.go:clearPendingConfigExperimentOff": hubSafetyStartDoubleCheck,
	"agent_pending_config.go:foldPendingConfigAtStart":        hubSafetyStartDoubleCheck,
	"reincarnate_worker.go:writeReincarnationStep":            hubSafetyStartDoubleCheck,

	// Protected by state_version CAS (single write or re-read preserving migrated fields):
	"agent_pending_config.go:discardAgentPendingConfig":                  hubSafetyStateVersionCAS,
	"agent_scope_reissue.go:commitScopeReissue":                          hubSafetyStateVersionCAS,
	"app_dispatch.go:resolveAppSnapshotForDispatch":                      hubSafetyStateVersionCAS,
	"applied_config_auto_expose_normalize.go:normalizeWithRetry":         hubSafetyStateVersionCAS,
	"applied_config_env_cleanup.go:stripKeysWithRetry":                   hubSafetyStateVersionCAS,
	"applied_config_tz_cleanup.go:adoptWithRetry":                        hubSafetyStateVersionCAS,
	"handlers_agent_create_helpers.go:persistExistingAgentStartMetadata": hubSafetyStateVersionCAS,
	"handlers_agent_labels.go:applyAgentLabelsMerge":                     hubSafetyStateVersionCAS,
	"handlers_agent_message_mode.go:cascadeMessageMode":                  hubSafetyStateVersionCAS,
	"handlers_agent_message_mode.go:handleSetMessageMode":                hubSafetyStateVersionCAS,
	"handlers_agents_core.go:updateManagedAgentAfterCreate":              hubSafetyStateVersionCAS,
	"handlers_managed_agents.go:managedAgentMessage":                     hubSafetyStateVersionCAS,
	"handlers_runtime_brokers.go:handleBrokerHeartbeat":                  hubSafetyStateVersionCAS,
	"home_files.go:clearAgentHomeFilesPending":                           hubSafetyStateVersionCAS,
	"passthrough_translation_review.go:blockTranslatedAgent":             hubSafetyStateVersionCAS,
	"start_claim.go:setAgentProvisionFailed":                             hubSafetyStateVersionCAS,
	"workspace_handlers.go:handleWorkspaceSyncToFinalize":                hubSafetyStateVersionCAS,

	// Not reachable for a live non-deleted agent write (soft-deleted only, or broker RPC dispatchers):
	"reincarnate_worker.go:restoreFailedReincarnationOnSoftDeletedAgent": hubSafetyNotReachable,
	"brokerclient.go:CreateAgent":                                        hubSafetyNotReachable,
	"controlchannel_client.go:CreateAgent":                               hubSafetyNotReachable,
	"dispatch_metadata_seal.go:sendCreate":                               hubSafetyNotReachable,
	"httpdispatcher.go:CreateAgent":                                      hubSafetyNotReachable,
}

// Cross-reference: keep this list in sync with entAppliedConfigMigrationSafety
// in pkg/store/entadapter/workspace_migration_writers_test.go — whenever a new
// store.Store method in pkg/store/entadapter writes agents.applied_config for
// pkg/hub callers, add it here so every hub call site is classified.
var hubAppliedConfigStoreMethods = map[string]bool{
	"CreateAgent":                         true,
	"UpdateAgent":                         true,
	"UpdateAgentConfig":                   true,
	"UpdateAgentAppliedConfigMaintenance": true,
	"FailSoftDeletedAgentReincarnation":   true,
}

func hubFuncSelectorCalls(fn *ast.FuncDecl) map[string]bool {
	calls := map[string]bool{}
	ast.Inspect(fn, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch f := call.Fun.(type) {
		case *ast.Ident:
			calls[f.Name] = true
		case *ast.SelectorExpr:
			calls[f.Sel.Name] = true
		}
		return true
	})
	return calls
}

func scanHubAppliedConfigWriters(files map[string]*ast.File) map[string]*ast.FuncDecl {
	found := map[string]*ast.FuncDecl{}
	for base, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			calls := hubFuncSelectorCalls(fn)
			for m := range hubAppliedConfigStoreMethods {
				if calls[m] {
					found[fmt.Sprintf("%s:%s", base, fn.Name.Name)] = fn
					break
				}
			}
		}
	}
	return found
}

// TestHubAppliedConfigWritersWorkspaceMigrationSafety pins the hub-layer
// invariant that every function calling a store method that writes
// agents.applied_config is classified for workspace-migration safety, that
// row-locked writers call GetProjectForUpdate + checkWorkspaceMigrationClaimInStore,
// and that dispatch-merge callers route through mergeDispatchedAppliedConfig
// which explicitly preserves Workspace, Branch, and GitClone from dst.
func TestHubAppliedConfigWritersWorkspaceMigrationSafety(t *testing.T) {
	// pkgmove:scan-covers guardScanSubdirs
	// Scans pkg/hub and every guardScanSubdirs area package so applied_config
	// writers moved out of package hub remain classified for workspace migration safety.
	names, err := globGuardScanDirs(".", "*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	files := map[string]*ast.File{}
	for _, name := range names {
		slash := filepath.ToSlash(name)
		if strings.HasSuffix(slash, "_test.go") ||
			strings.HasPrefix(slash, "internal/hubstorefakes/") ||
			strings.HasPrefix(slash, "internal/hubtest/") ||
			strings.HasPrefix(slash, "internal/hubtestutil/") {
			continue
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		f, err := parser.ParseFile(fset, name, src, 0)
		require.NoError(t, err)
		files[slash] = f
	}

	found := scanHubAppliedConfigWriters(files)

	var unlisted []string
	for key := range found {
		if _, ok := hubAppliedConfigWriters[key]; !ok {
			unlisted = append(unlisted, key)
		}
	}
	sort.Strings(unlisted)
	assert.Empty(t, unlisted, "new applied_config writer(s) in pkg/hub must be classified in hubAppliedConfigWriters")

	for key := range hubAppliedConfigWriters {
		assert.Contains(t, found, key, "listed hub writer %s no longer calls an applied_config store writer; remove it from hubAppliedConfigWriters", key)
	}

	// Verify structural invariants for row-locked and dispatch-merge classes.
	for key, fn := range found {
		class, ok := hubAppliedConfigWriters[key]
		if !ok {
			continue
		}
		calls := hubFuncSelectorCalls(fn)
		switch class {
		case hubSafetyRowLockedTx:
			assert.True(t, calls["GetProjectForUpdate"], "%s must lock the project row with GetProjectForUpdate", key)
			assert.True(t, calls["checkWorkspaceMigrationClaimInStore"], "%s must check the workspace migration claim via checkWorkspaceMigrationClaimInStore", key)
		case hubSafetyPreservesMigratedFields:
			assert.True(t, calls["mergeDispatchedAgent"] || calls["mergeDispatchedAgentConfig"] || calls["mergeDispatchedConfig"] || calls["mergeDispatchedAppliedConfig"],
				"%s must merge dispatch state through mergeDispatchedAppliedConfig", key)
		}
	}

	// Verify mergeDispatchedAppliedConfig itself assigns Workspace, Branch,
	// and GitClone on copiedCfg so stale dispatch snapshots can never overwrite them.
	homeFile, ok := files["home_files.go"]
	require.True(t, ok, "home_files.go must be present")
	var mergeFn *ast.FuncDecl
	for _, decl := range homeFile.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "mergeDispatchedAppliedConfig" {
			mergeFn = fn
			break
		}
	}
	require.NotNil(t, mergeFn, "mergeDispatchedAppliedConfig must exist in home_files.go")
	assignedFields := map[string]bool{}
	ast.Inspect(mergeFn.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range assign.Lhs {
			if sel, ok := lhs.(*ast.SelectorExpr); ok {
				assignedFields[sel.Sel.Name] = true
			}
		}
		return true
	})
	for _, field := range []string{"Workspace", "Branch", "GitClone"} {
		assert.True(t, assignedFields[field], "mergeDispatchedAppliedConfig must explicitly preserve %s from dst", field)
	}

	// Planted negative check: an unlisted UpdateAgent caller must fail the census.
	planted := `package hub
func (s *Server) sneakyHubAgentWriter(ctx context.Context, a *store.Agent) error {
	return s.store.UpdateAgent(ctx, a)
}
`
	pf, err := parser.ParseFile(fset, "planted_hub_writer.go", planted, 0)
	require.NoError(t, err)
	plantedFound := scanHubAppliedConfigWriters(map[string]*ast.File{"planted_hub_writer.go": pf})
	require.Contains(t, plantedFound, "planted_hub_writer.go:sneakyHubAgentWriter")
	_, listed := hubAppliedConfigWriters["planted_hub_writer.go:sneakyHubAgentWriter"]
	assert.False(t, listed, "unlisted planted hub writer must not be in hubAppliedConfigWriters")
}
