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
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
)

// agentTreeNode represents an agent in the parent-child lineage forest.
// Used for both text tree rendering and nested JSON (--format tree --json).
type agentTreeNode struct {
	api.AgentInfo
	Children []*agentTreeNode `json:"children"`
}

// parentIDOf returns the direct parent ID from an agent's ancestry chain
// ([root, ..., direct_parent]), or "" if ancestry is empty.
func parentIDOf(a api.AgentInfo) string {
	if len(a.Ancestry) == 0 {
		return ""
	}
	return a.Ancestry[len(a.Ancestry)-1]
}

// agentActivityTime returns the agent's most recent activity timestamp,
// preferring LastActivityEvent over LastSeen.
func agentActivityTime(a api.AgentInfo) time.Time {
	if !a.LastActivityEvent.IsZero() {
		return a.LastActivityEvent
	}
	return a.LastSeen
}

// compareAgentByNameID orders agents by Name ascending (case-insensitive, then
// exact Name) with an ID tie-breaker for deterministic ordering.
func compareAgentByNameID(a, b api.AgentInfo) bool {
	if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
		return c < 0
	}
	if c := strings.Compare(a.Name, b.Name); c != 0 {
		return c < 0
	}
	return a.ID < b.ID
}

// listTreeComparator builds a sibling/root comparator for tree mode from the
// active --sort, --reverse, and --time flags, always breaking ties on Name/ID.
func listTreeComparator() func(a, b api.AgentInfo) bool {
	field := sortField
	reverse := sortReverse
	byTime := sortByTime

	return func(a, b api.AgentInfo) bool {
		if field != "" {
			var cmp int
			switch field {
			case "name":
				cmp = strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
				if cmp == 0 {
					cmp = strings.Compare(a.Name, b.Name)
				}
			case "phase":
				cmp = strings.Compare(a.Phase, b.Phase)
			case "created":
				cmp = a.Created.Compare(b.Created)
			case "updated":
				cmp = a.Updated.Compare(b.Updated)
			case "last-seen":
				cmp = agentActivityTime(a).Compare(agentActivityTime(b))
			}
			if cmp != 0 {
				descByDefault := field == "created" || field == "updated" || field == "last-seen"
				if descByDefault != reverse {
					return cmp > 0
				}
				return cmp < 0
			}
			return compareAgentByNameID(a, b)
		}

		if byTime {
			if cmp := agentActivityTime(a).Compare(agentActivityTime(b)); cmp != 0 {
				if reverse {
					return cmp < 0
				}
				return cmp > 0
			}
			return compareAgentByNameID(a, b)
		}

		if reverse {
			if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
				return c > 0
			}
			if c := strings.Compare(a.Name, b.Name); c != 0 {
				return c > 0
			}
			return a.ID > b.ID
		}

		return compareAgentByNameID(a, b)
	}
}

// buildAgentForest reconstructs the parent-child lineage forest from a flat
// list of agents using each agent's Ancestry chain. Mirrors web/src/shared/lineage.ts:
//   - An agent attaches under its direct parent iff that parent is present in
//     agents (by ID) and is not itself; otherwise it becomes a forest root.
//   - Roots and each node's children are ordered by less (defaulting to
//     Name ascending with ID tie-breaker).
//   - Malformed cyclic ancestry is broken deterministically via DFS, promoting
//     the lexicographically lowest-ID member of each unreachable cycle to a root.
func buildAgentForest(agents []api.AgentInfo, less func(a, b api.AgentInfo) bool) []*agentTreeNode {
	if less == nil {
		less = compareAgentByNameID
	}

	nodes := make([]*agentTreeNode, len(agents))
	byID := make(map[string]*agentTreeNode, len(agents))
	for i, a := range agents {
		n := &agentTreeNode{
			AgentInfo: a,
			Children:  []*agentTreeNode{},
		}
		nodes[i] = n
		if a.ID != "" {
			byID[a.ID] = n
		}
	}

	roots := make([]*agentTreeNode, 0)
	for _, n := range nodes {
		pid := parentIDOf(n.AgentInfo)
		var parent *agentTreeNode
		if pid != "" {
			parent = byID[pid]
		}
		if parent != nil && parent != n {
			parent.Children = append(parent.Children, n)
		} else {
			roots = append(roots, n)
		}
	}

	sortNodes := func(s []*agentTreeNode) {
		sort.SliceStable(s, func(i, j int) bool {
			return less(s[i].AgentInfo, s[j].AgentInfo)
		})
	}
	for _, n := range nodes {
		if len(n.Children) > 1 {
			sortNodes(n.Children)
		}
	}
	sortNodes(roots)

	// Walk the forest with a visited guard so cyclic ancestry cannot cause
	// infinite recursion or duplicate output.
	visited := make(map[*agentTreeNode]bool, len(nodes))
	var visit func(n *agentTreeNode)
	visit = func(n *agentTreeNode) {
		if visited[n] {
			return
		}
		visited[n] = true
		filtered := n.Children[:0]
		for _, c := range n.Children {
			if !visited[c] {
				filtered = append(filtered, c)
			}
		}
		n.Children = filtered
		for _, c := range n.Children {
			visit(c)
		}
	}
	for _, r := range roots {
		visit(r)
	}

	// Any remaining unvisited node belongs to (or hangs off) a parent cycle
	// with no external root. Process in ascending ID order and promote each
	// cycle's lowest-ID member to a root.
	var unvisited []*agentTreeNode
	for _, n := range nodes {
		if !visited[n] {
			unvisited = append(unvisited, n)
		}
	}
	sort.Slice(unvisited, func(i, j int) bool {
		return unvisited[i].ID < unvisited[j].ID
	})
	for _, n := range unvisited {
		if visited[n] {
			continue
		}
		path := make([]*agentTreeNode, 0)
		pathIndex := make(map[*agentTreeNode]int)
		cur := n
		for {
			if _, ok := pathIndex[cur]; ok {
				break
			}
			pathIndex[cur] = len(path)
			path = append(path, cur)
			parent := byID[parentIDOf(cur.AgentInfo)]
			if parent == nil {
				break
			}
			cur = parent
		}
		cycleStart := pathIndex[cur]
		cycle := path[cycleStart:]
		cycleRoot := cycle[0]
		for _, member := range cycle[1:] {
			if member.ID < cycleRoot.ID {
				cycleRoot = member
			}
		}
		if !visited[cycleRoot] {
			roots = append(roots, cycleRoot)
			visit(cycleRoot)
		}
	}

	return roots
}

// renderAgentTree writes the agent forest as an aligned compact table with
// Unicode box-drawing connectors in the NAME column.
func renderAgentTree(out io.Writer, roots []*agentTreeNode, all bool) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if all {
		_, _ = fmt.Fprintln(w, "NAME\tTEMPLATE\tPROJECT\tPHASE\tLAST ACTIVITY\tLABELS")
	} else {
		_, _ = fmt.Fprintln(w, "NAME\tTEMPLATE\tPHASE\tLAST ACTIVITY\tLABELS")
	}

	writeRow := func(nameCell string, a api.AgentInfo) {
		row := formatAgentListRow(a)
		if all {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", nameCell, a.Template, a.Project, row.phase, row.lastActivity, row.labels)
		} else {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", nameCell, a.Template, row.phase, row.lastActivity, row.labels)
		}
	}

	var walkChildren func(children []*agentTreeNode, indent string)
	walkChildren = func(children []*agentTreeNode, indent string) {
		for i, child := range children {
			isLast := i == len(children)-1
			connector := "├── "
			nextIndent := indent + "│   "
			if isLast {
				connector = "└── "
				nextIndent = indent + "    "
			}
			writeRow(indent+connector+child.Name, child.AgentInfo)
			if len(child.Children) > 0 {
				walkChildren(child.Children, nextIndent)
			}
		}
	}

	for _, root := range roots {
		writeRow(root.Name, root.AgentInfo)
		if len(root.Children) > 0 {
			walkChildren(root.Children, "")
		}
	}

	return w.Flush()
}
