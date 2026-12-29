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
	"testing"

	"github.com/stretchr/testify/require"
)

// TestUpdateAgent_NeverWritesRuntimeStatusColumns pins the ptone/scion#9919
// column-ownership boundary: UpdateAgent and buildAgentUpdate must never
// invoke Ent setters or clearers for runtime status columns or launch_*
// columns, which are owned by UpdateAgentStatus and launch store methods.
func TestUpdateAgent_NeverWritesRuntimeStatusColumns(t *testing.T) {
	forbidden := []string{
		"SetPhase", "ClearPhase",
		"SetActivity", "ClearActivity",
		"SetToolName", "ClearToolName",
		"SetConnectionState", "ClearConnectionState",
		"SetContainerStatus", "ClearContainerStatus",
		"SetRuntimeState", "ClearRuntimeState",
		"SetStalledFromActivity", "ClearStalledFromActivity",
		"SetStallReason", "ClearStallReason",
		"SetSessionConfirmedAt", "ClearSessionConfirmedAt",
		"SetExitCode", "ClearExitCode",
		"SetExitReason", "ClearExitReason",
		"SetMessage", "ClearMessage",
		"SetLastActivityEvent", "ClearLastActivityEvent",
		"SetActivitySince", "ClearActivitySince",
		"stampActivitySince",
		"SetLaunchState", "ClearLaunchState",
		"SetLaunchEndReason", "ClearLaunchEndReason",
		"SetLaunchError", "ClearLaunchError",
		"SetLaunchCause", "ClearLaunchCause",
		"SetSuspendReason", "ClearSuspendReason",
		"SetLastSeen", "ClearLastSeen",
		"SetReportedRuntime", "ClearReportedRuntime",
		"SetReportedImageDigest", "ClearReportedImageDigest",
		"SetStartupWarnings", "ClearStartupWarnings",
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "agent_store.go", nil, 0)
	require.NoError(t, err)

	targets := map[string]bool{
		"UpdateAgent":         true,
		"updateAgentObserved": true,
		"buildAgentUpdate":    true,
	}
	found := map[string]bool{}

	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || !targets[fn.Name.Name] {
			continue
		}
		found[fn.Name.Name] = true
		calls := funcCalls(fn)
		for _, bad := range forbidden {
			if calls[bad] {
				t.Errorf("%s calls forbidden runtime-status/launch setter %s (ptone/scion#9919)", fn.Name.Name, bad)
			}
		}
	}

	for name := range targets {
		require.True(t, found[name], "expected function %s in agent_store.go", name)
	}
}
