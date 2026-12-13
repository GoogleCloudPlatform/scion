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

package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resetListTreeGlobals(t *testing.T) {
	t.Helper()
	origFormat := outputFormat
	origJSON := outputJSONFlag
	origAll := listAll
	origDeleted := listDeleted
	origRunning := listRunning
	origSortTime := sortByTime
	origSortField := sortField
	origSortReverse := sortReverse
	origPhase := filterPhase
	origActivity := filterActivity
	origTemplate := filterTemplate
	origLabels := filterLabels
	origCount := listCount
	origOwner := filterOwner
	origBroker := filterBroker
	origHarness := filterHarness
	origDesc := filterDescendants
	origAnc := filterAncestors
	origLin := filterLineage

	t.Cleanup(func() {
		outputFormat = origFormat
		outputJSONFlag = origJSON
		listAll = origAll
		listDeleted = origDeleted
		listRunning = origRunning
		sortByTime = origSortTime
		sortField = origSortField
		sortReverse = origSortReverse
		filterPhase = origPhase
		filterActivity = origActivity
		filterTemplate = origTemplate
		filterLabels = origLabels
		listCount = origCount
		filterOwner = origOwner
		filterBroker = origBroker
		filterHarness = origHarness
		filterDescendants = origDesc
		filterAncestors = origAnc
		filterLineage = origLin
	})

	outputFormat = ""
	outputJSONFlag = false
	listAll = false
	listDeleted = false
	listRunning = false
	sortByTime = false
	sortField = ""
	sortReverse = false
	filterPhase = ""
	filterActivity = ""
	filterTemplate = ""
	filterLabels = nil
	listCount = 0
	filterOwner = ""
	filterBroker = ""
	filterHarness = ""
	filterDescendants = ""
	filterAncestors = ""
	filterLineage = ""
}

func captureTreeOutput(t *testing.T, fn func() error) (string, string, error) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	require.NoError(t, err)
	errR, errW, err := os.Pipe()
	require.NoError(t, err)

	os.Stdout = outW
	os.Stderr = errW
	runErr := fn()
	_ = outW.Close()
	_ = errW.Close()
	os.Stdout = oldOut
	os.Stderr = oldErr

	var outBuf, errBuf bytes.Buffer
	_, _ = outBuf.ReadFrom(outR)
	_, _ = errBuf.ReadFrom(errR)
	_ = outR.Close()
	_ = errR.Close()
	return outBuf.String(), errBuf.String(), runErr
}

func collectTreeIDs(roots []*agentTreeNode) []string {
	var ids []string
	var walk func([]*agentTreeNode)
	walk = func(nodes []*agentTreeNode) {
		for _, n := range nodes {
			ids = append(ids, n.ID)
			walk(n.Children)
		}
	}
	walk(roots)
	return ids
}

func TestHubAgentToAgentInfo_CopiesAncestry(t *testing.T) {
	anc := []string{"user-1", "agent-root", "agent-mid"}
	info := hubAgentToAgentInfo(hubclient.Agent{
		ID:       "agent-leaf",
		Slug:     "leaf",
		Name:     "Leaf",
		Ancestry: anc,
	})
	assert.Equal(t, anc, info.Ancestry)
}

func TestBuildAgentForest_HierarchyAndConnectors(t *testing.T) {
	resetListTreeGlobals(t)
	now := time.Now()
	agents := []api.AgentInfo{
		{
			ID:       "id-root",
			Name:     "owner",
			Template: "coordinator",
			Phase:    "running",
			Activity: "thinking",
			LastSeen: now.Add(-2 * time.Minute),
			Labels:   map[string]string{"issue": "ptone/scion#613"},
			Ancestry: []string{"user-1"},
		},
		{
			ID:            "id-child-a",
			Name:          "alpha",
			Template:      "investigator",
			Phase:         "suspended",
			SuspendReason: "idle",
			LastSeen:      now.Add(-15 * time.Minute),
			Labels:        map[string]string{"issue": "ptone/scion#613"},
			Ancestry:      []string{"user-1", "id-root"},
		},
		{
			ID:       "id-grandchild-1",
			Name:     "gc-1",
			Template: "developer",
			Phase:    "running",
			LastSeen: now.Add(-1 * time.Minute),
			Ancestry: []string{"user-1", "id-root", "id-child-a"},
		},
		{
			ID:       "id-grandchild-2",
			Name:     "gc-2",
			Template: "developer",
			Phase:    "running",
			LastSeen: now.Add(-1 * time.Minute),
			Ancestry: []string{"user-1", "id-root", "id-child-a"},
		},
		{
			ID:       "id-child-b",
			Name:     "beta",
			Template: "architect",
			Phase:    "running",
			LastSeen: now.Add(-30 * time.Second),
			Ancestry: []string{"user-1", "id-root"},
		},
		{
			ID:       "id-grandchild-b1",
			Name:     "gc-b1",
			Template: "reviewer",
			Phase:    "stopped",
			LastSeen: now.Add(-5 * time.Minute),
			Ancestry: []string{"user-1", "id-root", "id-child-b"},
		},
	}

	outputFormat = "tree"
	stdout, stderr, err := captureTreeOutput(t, func() error {
		return displayAgents(agents, false)
	})
	require.NoError(t, err)
	assert.Empty(t, stderr)

	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	require.Len(t, lines, 7, "expected header + 6 rows:\n%s", stdout)

	assert.Contains(t, lines[0], "NAME")
	assert.Contains(t, lines[0], "TEMPLATE")
	assert.Contains(t, lines[0], "PHASE")
	assert.Contains(t, lines[0], "LAST ACTIVITY")
	assert.Contains(t, lines[0], "LABELS")
	assert.NotContains(t, lines[0], "PROJECT")

	assert.True(t, strings.HasPrefix(lines[1], "owner "))
	assert.Contains(t, lines[1], "coordinator")
	assert.Contains(t, lines[1], "issue=ptone/scion#613")

	assert.True(t, strings.HasPrefix(lines[2], "├── alpha "))
	assert.Contains(t, lines[2], "suspended (idle)")

	assert.True(t, strings.HasPrefix(lines[3], "│   ├── gc-1 "))
	assert.True(t, strings.HasPrefix(lines[4], "│   └── gc-2 "))
	assert.True(t, strings.HasPrefix(lines[5], "└── beta "))
	assert.True(t, strings.HasPrefix(lines[6], "    └── gc-b1 "))
}

func TestDisplayAgents_TreeAllCrossProject(t *testing.T) {
	resetListTreeGlobals(t)
	agents := []api.AgentInfo{
		{
			ID:       "p1",
			Name:     "lead",
			Template: "coordinator",
			Project:  "proj-alpha",
			Phase:    "running",
			Ancestry: []string{"user-1"},
		},
		{
			ID:       "c1",
			Name:     "worker",
			Template: "developer",
			Project:  "proj-beta",
			Phase:    "running",
			Ancestry: []string{"user-1", "p1"},
		},
	}

	outputFormat = "tree"
	stdout, _, err := captureTreeOutput(t, func() error {
		return displayAgents(agents, true)
	})
	require.NoError(t, err)

	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	require.Len(t, lines, 3, "expected header + 2 rows:\n%s", stdout)
	assert.Contains(t, lines[0], "PROJECT")
	assert.True(t, strings.HasPrefix(lines[1], "lead "))
	assert.Contains(t, lines[1], "proj-alpha")
	assert.True(t, strings.HasPrefix(lines[2], "└── worker "))
	assert.Contains(t, lines[2], "proj-beta")
}

func TestDisplayAgents_TreeJSONAndFlatJSON(t *testing.T) {
	resetListTreeGlobals(t)
	agents := []api.AgentInfo{
		{
			ID:       "id-parent",
			Name:     "parent",
			Template: "coordinator",
			Phase:    "running",
			Ancestry: []string{"user-1"},
		},
		{
			ID:       "id-child",
			Name:     "child",
			Template: "developer",
			Phase:    "running",
			Ancestry: []string{"user-1", "id-parent"},
		},
	}

	t.Run("--format tree --json emits nested JSON with non-null children", func(t *testing.T) {
		resetListTreeGlobals(t)
		outputFormat = "tree"
		outputJSONFlag = true

		stdout, stderr, err := captureTreeOutput(t, func() error {
			return displayAgents(agents, false)
		})
		require.NoError(t, err)
		assert.Empty(t, stderr)
		assert.Contains(t, stdout, `"children": []`)

		var roots []*agentTreeNode
		require.NoError(t, json.Unmarshal([]byte(stdout), &roots))
		require.Len(t, roots, 1)
		assert.Equal(t, "id-parent", roots[0].ID)
		assert.Equal(t, []string{"user-1"}, roots[0].Ancestry)
		require.Len(t, roots[0].Children, 1)
		assert.Equal(t, "id-child", roots[0].Children[0].ID)
		assert.Equal(t, []string{"user-1", "id-parent"}, roots[0].Children[0].Ancestry)
		assert.NotNil(t, roots[0].Children[0].Children)
		assert.Empty(t, roots[0].Children[0].Children)
	})

	t.Run("--format json stays flat and includes ancestry", func(t *testing.T) {
		resetListTreeGlobals(t)
		outputFormat = "json"

		stdout, _, err := captureTreeOutput(t, func() error {
			return displayAgents(agents, false)
		})
		require.NoError(t, err)
		assert.NotContains(t, stdout, `"children"`)

		var flat []api.AgentInfo
		require.NoError(t, json.Unmarshal([]byte(stdout), &flat))
		require.Len(t, flat, 2)
		assert.Equal(t, []string{"user-1"}, flat[0].Ancestry)
		assert.Equal(t, []string{"user-1", "id-parent"}, flat[1].Ancestry)
	})
}

func TestDisplayAgents_TreeEmptyAndProvisionedHint(t *testing.T) {
	t.Run("empty text mode single project", func(t *testing.T) {
		resetListTreeGlobals(t)
		outputFormat = "tree"
		stdout, stderr, err := captureTreeOutput(t, func() error {
			return displayAgents(nil, false)
		})
		require.NoError(t, err)
		assert.Equal(t, "No active agents found in the current project.\n", stdout)
		assert.Empty(t, stderr)
	})

	t.Run("empty text mode --all", func(t *testing.T) {
		resetListTreeGlobals(t)
		outputFormat = "tree"
		stdout, stderr, err := captureTreeOutput(t, func() error {
			return displayAgents(nil, true)
		})
		require.NoError(t, err)
		assert.Equal(t, "No active agents found across any projects.\n", stdout)
		assert.Empty(t, stderr)
	})

	t.Run("empty --format tree --json emits []", func(t *testing.T) {
		resetListTreeGlobals(t)
		outputFormat = "tree"
		outputJSONFlag = true
		stdout, stderr, err := captureTreeOutput(t, func() error {
			return displayAgents(nil, false)
		})
		require.NoError(t, err)
		assert.Equal(t, "[]\n", stdout)
		assert.Empty(t, stderr)
	})

	t.Run("provisioned-only hint shown in text tree and omitted in JSON tree", func(t *testing.T) {
		agents := []api.AgentInfo{
			{
				ID:              "p-1",
				Name:            "pending-agent",
				Phase:           "created",
				ProvisionedOnly: true,
			},
		}

		resetListTreeGlobals(t)
		outputFormat = "tree"
		stdout, stderr, err := captureTreeOutput(t, func() error {
			return displayAgents(agents, false)
		})
		require.NoError(t, err)
		assert.Contains(t, stdout, "created (not started)")
		assert.Contains(t, stderr, "pending-agent")

		resetListTreeGlobals(t)
		outputFormat = "tree"
		outputJSONFlag = true
		_, stderr, err = captureTreeOutput(t, func() error {
			return displayAgents(agents, false)
		})
		require.NoError(t, err)
		assert.Empty(t, stderr)
	})
}

func TestBuildAgentForest_EdgeCases(t *testing.T) {
	t.Run("orphans, user parents, empty ancestry, and empty ID become roots", func(t *testing.T) {
		agents := []api.AgentInfo{
			{ID: "a-user-root", Name: "user-root", Ancestry: []string{"user-42"}},
			{ID: "b-orphan", Name: "orphan", Ancestry: []string{"user-42", "deleted-parent"}},
			{ID: "c-legacy", Name: "legacy", Ancestry: nil},
			{ID: "", Name: "no-id", Ancestry: []string{"user-42"}},
		}
		roots := buildAgentForest(agents, nil)
		require.Len(t, roots, 4)
		names := []string{roots[0].Name, roots[1].Name, roots[2].Name, roots[3].Name}
		assert.Equal(t, []string{"legacy", "no-id", "orphan", "user-root"}, names)
	})

	t.Run("self-parent becomes root without cycle", func(t *testing.T) {
		agents := []api.AgentInfo{
			{ID: "self-1", Name: "self-ref", Ancestry: []string{"self-1"}},
			{ID: "child-1", Name: "child", Ancestry: []string{"self-1"}},
		}
		roots := buildAgentForest(agents, nil)
		require.Len(t, roots, 1)
		assert.Equal(t, "self-1", roots[0].ID)
		require.Len(t, roots[0].Children, 1)
		assert.Equal(t, "child-1", roots[0].Children[0].ID)
	})

	t.Run("multi-node cycle with tail promotes lowest-ID cycle member deterministically", func(t *testing.T) {
		// Cycle: id-b -> id-c -> id-d -> id-b, plus tail id-a hanging off id-c.
		// Even though id-a has the smallest ID overall, it is not in the cycle,
		// so id-b (lowest ID in the cycle) must be promoted to root:
		// id-b -> id-c -> {id-a, id-d} (back-edge id-d -> id-b pruned).
		forward := []api.AgentInfo{
			{ID: "id-a", Name: "tail", Ancestry: []string{"id-c"}},
			{ID: "id-b", Name: "node-b", Ancestry: []string{"id-d"}},
			{ID: "id-c", Name: "node-c", Ancestry: []string{"id-b"}},
			{ID: "id-d", Name: "node-d", Ancestry: []string{"id-c"}},
		}
		reversed := []api.AgentInfo{forward[3], forward[2], forward[1], forward[0]}

		for _, input := range [][]api.AgentInfo{forward, reversed} {
			roots := buildAgentForest(input, nil)
			require.Len(t, roots, 1)
			assert.Equal(t, "id-b", roots[0].ID)
			require.Len(t, roots[0].Children, 1)
			assert.Equal(t, "id-c", roots[0].Children[0].ID)
			require.Len(t, roots[0].Children[0].Children, 2)
			assert.Equal(t, "id-d", roots[0].Children[0].Children[0].ID) // "node-d" < "tail"
			assert.Empty(t, roots[0].Children[0].Children[0].Children)
			assert.Equal(t, "id-a", roots[0].Children[0].Children[1].ID)
			assert.Len(t, collectTreeIDs(roots), 4)
		}
	})
}

func TestDisplayAgents_TreeFiltersPromoteOrphans(t *testing.T) {
	resetListTreeGlobals(t)
	agents := []api.AgentInfo{
		{ID: "p1", Name: "stopped-parent", Template: "coordinator", Phase: "stopped", Ancestry: []string{"user-1"}},
		{ID: "c1", Name: "running-child", Template: "developer", Phase: "running", Ancestry: []string{"user-1", "p1"}},
		{ID: "g1", Name: "running-grandchild", Template: "developer", Phase: "running", Ancestry: []string{"user-1", "p1", "c1"}},
	}

	outputFormat = "tree"
	listRunning = true

	stdout, _, err := captureTreeOutput(t, func() error {
		return displayAgents(agents, false)
	})
	require.NoError(t, err)

	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	require.Len(t, lines, 3, "expected header + 2 running agents:\n%s", stdout)
	assert.True(t, strings.HasPrefix(lines[1], "running-child "))
	assert.True(t, strings.HasPrefix(lines[2], "└── running-grandchild "))
}

func TestBuildAgentForest_SortFlagsPreserveNesting(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	agents := []api.AgentInfo{
		{ID: "r1", Name: "root-a", Phase: "stopped", Created: t0.Add(1 * time.Minute), LastSeen: t0.Add(1 * time.Minute), Ancestry: []string{"u1"}},
		{ID: "r2", Name: "root-b", Phase: "running", Created: t0.Add(5 * time.Minute), LastSeen: t0.Add(5 * time.Minute), Ancestry: []string{"u1"}},
		{ID: "c1", Name: "child-a", Phase: "stopped", Created: t0.Add(2 * time.Minute), LastSeen: t0.Add(2 * time.Minute), Ancestry: []string{"u1", "r1"}},
		{ID: "c2", Name: "child-b", Phase: "running", Created: t0.Add(6 * time.Minute), LastSeen: t0.Add(6 * time.Minute), Ancestry: []string{"u1", "r1"}},
	}

	t.Run("--sort created defaults newest first within roots and siblings", func(t *testing.T) {
		resetListTreeGlobals(t)
		sortField = "created"
		roots := buildAgentForest(agents, listTreeComparator())
		require.Len(t, roots, 2)
		assert.Equal(t, "root-b", roots[0].Name)
		assert.Equal(t, "root-a", roots[1].Name)
		require.Len(t, roots[1].Children, 2)
		assert.Equal(t, "child-b", roots[1].Children[0].Name)
		assert.Equal(t, "child-a", roots[1].Children[1].Name)
	})

	t.Run("--sort created --reverse orders oldest first", func(t *testing.T) {
		resetListTreeGlobals(t)
		sortField = "created"
		sortReverse = true
		roots := buildAgentForest(agents, listTreeComparator())
		require.Len(t, roots, 2)
		assert.Equal(t, "root-a", roots[0].Name)
		assert.Equal(t, "root-b", roots[1].Name)
		assert.Equal(t, "child-a", roots[0].Children[0].Name)
		assert.Equal(t, "child-b", roots[0].Children[1].Name)
	})

	t.Run("--time orders by most recent activity within roots and siblings", func(t *testing.T) {
		resetListTreeGlobals(t)
		sortByTime = true
		roots := buildAgentForest(agents, listTreeComparator())
		require.Len(t, roots, 2)
		assert.Equal(t, "root-b", roots[0].Name)
		assert.Equal(t, "root-a", roots[1].Name)
		assert.Equal(t, "child-b", roots[1].Children[0].Name)
		assert.Equal(t, "child-a", roots[1].Children[1].Name)
	})

	t.Run("--reverse alone reverses default name ordering", func(t *testing.T) {
		resetListTreeGlobals(t)
		sortReverse = true
		roots := buildAgentForest(agents, listTreeComparator())
		require.Len(t, roots, 2)
		assert.Equal(t, "root-b", roots[0].Name)
		assert.Equal(t, "root-a", roots[1].Name)
		assert.Equal(t, "child-b", roots[1].Children[0].Name)
		assert.Equal(t, "child-a", roots[1].Children[1].Name)
	})
}

func TestListAgentsViaHub_SubtreeFlagsWithTreeFormats(t *testing.T) {
	allAgents := []hubclient.Agent{
		{ID: "id-root", Slug: "root", Name: "root", ProjectID: "proj-1", Phase: "running", Ancestry: []string{"user-1"}},
		{ID: "id-lead", Slug: "lead", Name: "lead", ProjectID: "proj-1", Phase: "running", Ancestry: []string{"user-1", "id-root"}},
		{ID: "id-dev", Slug: "dev", Name: "dev", ProjectID: "proj-1", Phase: "running", Ancestry: []string{"user-1", "id-root", "id-lead"}},
		{ID: "id-sub", Slug: "sub", Name: "sub", ProjectID: "proj-1", Phase: "running", Ancestry: []string{"user-1", "id-root", "id-lead", "id-dev"}},
	}

	var sawIncludeCapabilities bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/projects/proj-1/agents/lead" {
			_ = json.NewEncoder(w).Encode(allAgents[1])
			return
		}
		if r.URL.Path == "/api/v1/projects/proj-1/agents/id-root" {
			_ = json.NewEncoder(w).Encode(allAgents[0])
			return
		}
		if r.URL.Path == "/api/v1/projects/proj-1/agents" {
			q := r.URL.Query()
			if strings.Contains(q.Get("include"), "capabilities") {
				sawIncludeCapabilities = true
			}
			var matched []hubclient.Agent
			switch {
			case q.Get("ancestorId") != "":
				ancID := q.Get("ancestorId")
				for _, a := range allAgents {
					for _, id := range a.Ancestry {
						if id == ancID {
							matched = append(matched, a)
							break
						}
					}
				}
			case len(q["id"]) > 0:
				want := map[string]bool{}
				for _, id := range q["id"] {
					want[id] = true
				}
				for _, a := range allAgents {
					if want[a.ID] {
						matched = append(matched, a)
					}
				}
			case q.Get("lineageRootId") != "":
				rootID := q.Get("lineageRootId")
				for _, a := range allAgents {
					if a.ID == rootID {
						matched = append(matched, a)
						continue
					}
					for _, id := range a.Ancestry {
						if id == rootID {
							matched = append(matched, a)
							break
						}
					}
				}
			default:
				matched = allAgents
			}
			_ = json.NewEncoder(w).Encode(hubclient.ListAgentsResponse{Agents: matched})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{
		Client:    client,
		Endpoint:  srv.URL,
		ProjectID: "proj-1",
	}

	t.Run("--descendants=lead --format tree keeps strict descendants", func(t *testing.T) {
		resetListTreeGlobals(t)
		outputFormat = "tree"
		filterDescendants = "lead"

		stdout, _, err := captureTreeOutput(t, func() error {
			return listAgentsViaHub(hubCtx)
		})
		require.NoError(t, err)
		lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
		require.Len(t, lines, 3, "expected header + dev + sub:\n%s", stdout)
		assert.True(t, strings.HasPrefix(lines[1], "dev "))
		assert.True(t, strings.HasPrefix(lines[2], "└── sub "))
		assert.NotContains(t, stdout, "lead")
	})

	t.Run("--descendants=lead --format tree --json nests dev -> sub and requests capabilities", func(t *testing.T) {
		resetListTreeGlobals(t)
		sawIncludeCapabilities = false
		outputFormat = "tree"
		outputJSONFlag = true
		filterDescendants = "lead"

		stdout, _, err := captureTreeOutput(t, func() error {
			return listAgentsViaHub(hubCtx)
		})
		require.NoError(t, err)
		assert.True(t, sawIncludeCapabilities, "--format tree --json should request capabilities like --format json")

		var roots []*agentTreeNode
		require.NoError(t, json.Unmarshal([]byte(stdout), &roots))
		require.Len(t, roots, 1)
		assert.Equal(t, "dev", roots[0].Name)
		require.Len(t, roots[0].Children, 1)
		assert.Equal(t, "sub", roots[0].Children[0].Name)
	})

	t.Run("--ancestors=lead --format tree renders ancestor chain", func(t *testing.T) {
		resetListTreeGlobals(t)
		outputFormat = "tree"
		filterAncestors = "lead"

		stdout, _, err := captureTreeOutput(t, func() error {
			return listAgentsViaHub(hubCtx)
		})
		require.NoError(t, err)
		lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
		require.Len(t, lines, 2, "expected header + root:\n%s", stdout)
		assert.True(t, strings.HasPrefix(lines[1], "root "))
	})

	t.Run("--lineage=lead --format tree renders full lineage from parent", func(t *testing.T) {
		resetListTreeGlobals(t)
		outputFormat = "tree"
		filterLineage = "lead"

		stdout, _, err := captureTreeOutput(t, func() error {
			return listAgentsViaHub(hubCtx)
		})
		require.NoError(t, err)
		lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
		require.Len(t, lines, 5, "expected header + root -> lead -> dev -> sub:\n%s", stdout)
		assert.True(t, strings.HasPrefix(lines[1], "root "))
		assert.True(t, strings.HasPrefix(lines[2], "└── lead "))
		assert.True(t, strings.HasPrefix(lines[3], "    └── dev "))
		assert.True(t, strings.HasPrefix(lines[4], "        └── sub "))
	})
}
