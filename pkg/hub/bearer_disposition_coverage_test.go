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
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
)

// bearerEntryKey identifies an entry point by method, normalized pattern
// and variant. Kind is left out so an SSE or WebSocket entry and an HTTP
// entry on the same method and pattern count as the same entry point.
type bearerEntryKey struct {
	Method  string
	Pattern string
	Variant string
}

// nonUserExemptionKinds are the entry-point exemption kinds that record a
// route as having no user bearer surface. An exemption of any other kind
// (authentication_only, hub_admin, ...) is a user surface, so its route
// needs a catalog entry point or a pending entry as well.
var nonUserExemptionKinds = map[authzop.ExemptionKind]bool{
	authzop.ExemptionPublicEndpoint: true,
	authzop.ExemptionInternalOnly:   true,
}

type bearerCoverage struct {
	catalog      map[bearerEntryKey]authzop.OperationID
	catalogPaths map[string]bool
	exemptPaths  map[string]bool
	pending      map[bearerEntryKey]bool
	pendingPaths map[string]bool
}

func newBearerCoverage() bearerCoverage {
	c := bearerCoverage{
		catalog:      map[bearerEntryKey]authzop.OperationID{},
		catalogPaths: map[string]bool{},
		exemptPaths:  map[string]bool{},
		pending:      map[bearerEntryKey]bool{},
		pendingPaths: map[string]bool{},
	}
	for _, spec := range authzop.Catalog {
		for _, ep := range spec.EntryPoints {
			n := normalizeBearerPattern(ep.Pattern)
			c.catalog[bearerEntryKey{ep.Method, n, ep.Variant}] = spec.ID
			c.catalogPaths[n] = true
		}
	}
	for _, ex := range authzop.EntryPointExemptions {
		if !nonUserExemptionKinds[ex.Kind] {
			continue
		}
		_, path := splitRouteKey(ex.Pattern)
		c.exemptPaths[normalizeBearerPattern(path)] = true
	}
	for _, pe := range authzop.PendingBearerDispositions {
		n := normalizeBearerPattern(pe.Pattern)
		c.pending[bearerEntryKey{pe.Method, n, pe.Variant}] = true
		c.pendingPaths[n] = true
	}
	return c
}

// hasPath reports whether a catalog entry point, an exemption or a pending
// entry has exactly the normalized path.
func (c bearerCoverage) hasPath(n string) bool {
	return c.catalogPaths[n] || c.exemptPaths[n] || c.pendingPaths[n]
}

// hasMethodPath reports whether a catalog entry point, a pending entry or a
// non-user exemption covers (method, normalizedPath).
func (c bearerCoverage) hasMethodPath(method, n string) bool {
	if c.exemptCovers(n) {
		return true
	}
	for k := range c.catalog {
		if k.Method == method && k.Pattern == n {
			return true
		}
	}
	for k := range c.pending {
		if k.Method == method && k.Pattern == n {
			return true
		}
	}
	return false
}

// hasPrefix reports whether a catalog entry point, an exemption or a
// pending entry has a normalized path equal to prefix or below it.
func (c bearerCoverage) hasPrefix(prefix string) bool {
	for _, set := range []map[string]bool{c.catalogPaths, c.exemptPaths, c.pendingPaths} {
		for p := range set {
			if p == prefix || strings.HasPrefix(p, prefix+"/") || (strings.HasSuffix(prefix, "/") && strings.HasPrefix(p, prefix)) {
				return true
			}
		}
	}
	return false
}

// bearerRouteOwner returns the most-specific normalized routeMetadataTable
// path that owns candidate under Go's longest-prefix ServeMux rules.
func bearerRouteOwner(candidate string, exactRoutes map[string]bool, sortedPrefixes []string) string {
	if exactRoutes[candidate] {
		return candidate
	}
	for _, p := range sortedPrefixes {
		if strings.HasPrefix(candidate, p) {
			return p
		}
	}
	return ""
}

// hasOwnedPrefix reports whether a catalog entry point, exemption or pending
// entry covers (method, prefix) without being shadowed by a more-specific
// routeMetadataTable entry (ptone/scion#4883). When method is non-empty, a
// catalog or pending entry must also match method.
func (c bearerCoverage) hasOwnedPrefix(method, prefix string, exactRoutes map[string]bool, sortedPrefixes []string) bool {
	if c.exemptPaths[prefix] {
		return true
	}
	if method != "" {
		for k := range c.catalog {
			if k.Method == method && strings.HasPrefix(k.Pattern, prefix) && bearerRouteOwner(k.Pattern, exactRoutes, sortedPrefixes) == prefix {
				return true
			}
		}
		for k := range c.pending {
			if k.Method == method && strings.HasPrefix(k.Pattern, prefix) && bearerRouteOwner(k.Pattern, exactRoutes, sortedPrefixes) == prefix {
				return true
			}
		}
		return false
	}
	for _, set := range []map[string]bool{c.catalogPaths, c.exemptPaths, c.pendingPaths} {
		for p := range set {
			if p == prefix || (strings.HasPrefix(p, prefix) && bearerRouteOwner(p, exactRoutes, sortedPrefixes) == prefix) {
				return true
			}
		}
	}
	return false
}

// exemptCovers reports whether a non-user exemption covers the normalized
// path n: an exemption on exactly n, or one on a prefix ending in "/" that
// n is below.
func (c bearerCoverage) exemptCovers(n string) bool {
	for p := range c.exemptPaths {
		if p == n || (strings.HasSuffix(p, "/") && strings.HasPrefix(n, p)) {
			return true
		}
	}
	return false
}

// TestBearerDisposition_EveryRoutePatternCovered requires every live route
// to have a bearer record: a catalog entry point, an entry-point exemption
// of a non-user kind (nonUserExemptionKinds) or a pending entry.
//
//   - Every routeMetadataTable pattern. An exact pattern needs a record on
//     the same path (and the same method when the key names one). A prefix
//     pattern needs a record owned by that prefix (not shadowed by a
//     more-specific routeMetadataTable pattern, and matching the method when
//     the key names one).
//   - Every agentSubRouteTable row, by its catalog pattern and per declared
//     HTTP method in row.ops (the agent prefix "/api/v1/agents/" is covered
//     row by row and method by method, not by prefix).
//   - Every projectSubRouteTable segment (the project prefix
//     "/api/v1/projects/" is covered segment by segment, plus the project
//     resource itself).
//   - Every prefixSubRouteTable row, by its normalized pattern and per
//     declared HTTP method (all 44 active trailing-slash prefix dispatchers
//     outside agents/, projects/, and artifacts/ are covered row by row and
//     method by method, not by prefix).
//
// Limitations:
//   - For route metadata keys without a method and project sub-routes,
//     coverage is checked per path/segment rather than per method.
//   - Artifact sub-routes under /api/v1/artifacts/ are additionally checked
//     per-method by TestEntryPointsCoverRouteMetadata in pkg/hub/authzop.
//   - Project sub-routes are enumerated by first segment only. A new
//     second-level branch inside a listed project segment (for example
//     settings/<name> or metrics/<name>) is caught only when its pattern is
//     added to route metadata or the catalog.
func TestBearerDisposition_EveryRoutePatternCovered(t *testing.T) {
	c := newBearerCoverage()
	uncovered := findUncoveredBearerRoutes(c, routeMetadataTable, agentSubRouteTable, projectSubRouteTable, prefixSubRouteTable)
	if len(uncovered) > 0 {
		t.Errorf("live routes with no catalog entry point, exemption or pending entry (%d):\n  %s",
			len(uncovered), strings.Join(uncovered, "\n  "))
	}
}

func findUncoveredBearerRoutes(
	c bearerCoverage,
	routes map[string]RouteMetadata,
	agentRows []agentSubRouteRow,
	projectSegs map[string]projectSubRouteKind,
	prefixRows []prefixSubRouteRow,
) []string {
	var uncovered []string

	prefixRowOwners := make(map[string]bool)
	for _, row := range prefixRows {
		prefixRowOwners[row.prefix] = true
	}

	exactRoutes := make(map[string]bool)
	prefixSet := make(map[string]bool)
	keys := make([]string, 0, len(routes))
	for k := range routes {
		keys = append(keys, k)
		_, p := splitRouteKey(k)
		n := normalizeBearerPattern(p)
		if strings.HasSuffix(n, "/") && len(n) > 1 {
			prefixSet[n] = true
		} else {
			exactRoutes[n] = true
		}
	}
	sortedPrefixes := make([]string, 0, len(prefixSet))
	for p := range prefixSet {
		sortedPrefixes = append(sortedPrefixes, p)
	}
	sort.Slice(sortedPrefixes, func(i, j int) bool {
		if len(sortedPrefixes[i]) != len(sortedPrefixes[j]) {
			return len(sortedPrefixes[i]) > len(sortedPrefixes[j])
		}
		return sortedPrefixes[i] < sortedPrefixes[j]
	})
	sort.Strings(keys)

	for _, key := range keys {
		method, path := splitRouteKey(key)
		n := normalizeBearerPattern(path)
		switch {
		case path == "/api/v1/agents/" || path == "/api/v1/projects/" || prefixRowOwners[key]:
			continue // covered row by row below
		case strings.HasSuffix(path, "/"):
			if !c.hasOwnedPrefix(method, n, exactRoutes, sortedPrefixes) {
				uncovered = append(uncovered, "route prefix "+key)
			}
		case method != "":
			if !c.hasMethodPath(method, n) {
				uncovered = append(uncovered, "route "+key)
			}
		default:
			if !c.hasPath(n) {
				uncovered = append(uncovered, "route "+key)
			}
		}
	}

	for _, row := range agentRows {
		n := normalizeBearerPattern(row.catalogPattern(false))
		if len(row.ops) > 0 {
			for method := range row.ops {
				if !c.hasMethodPath(method, n) && !(row.opaque && c.hasMethodPath(method, n+"/{}")) {
					uncovered = append(uncovered, fmt.Sprintf("agent sub-route %s (%s %s)", row.id, method, n))
				}
			}
			continue
		}
		if !c.hasPath(n) && !c.hasPath(n+"/{}") {
			uncovered = append(uncovered, fmt.Sprintf("agent sub-route %s (%s)", row.id, n))
		}
	}

	if !c.hasPath("/api/v1/projects/{}") {
		uncovered = append(uncovered, "project resource /api/v1/projects/{}")
	}
	for seg := range projectSegs {
		prefix := "/api/v1/projects/{}/" + seg
		if !c.hasPrefix(prefix) {
			uncovered = append(uncovered, "project sub-route segment "+seg)
		}
	}

	for _, row := range prefixRows {
		n := normalizeBearerPattern(row.pattern)
		for _, method := range row.methods {
			if !c.hasMethodPath(method, n) {
				uncovered = append(uncovered, fmt.Sprintf("prefix sub-route %s (%s %s)", row.prefix, method, n))
			}
		}
	}

	sort.Strings(uncovered)
	return uncovered
}

// TestBearerDisposition_PrefixMaskingRejected proves that a more-specific
// route or a different HTTP method does not mask an uncovered prefix or agent
// sub-route method (ptone/scion#4883).
func TestBearerDisposition_PrefixMaskingRejected(t *testing.T) {
	t.Run("more-specific child prefix does not cover parent prefix", func(t *testing.T) {
		c := bearerCoverage{
			catalog:      map[bearerEntryKey]authzop.OperationID{},
			catalogPaths: map[string]bool{},
			exemptPaths:  map[string]bool{"/api/v1/artifacts/shared/": true},
			pending:      map[bearerEntryKey]bool{},
			pendingPaths: map[string]bool{},
		}
		routes := map[string]RouteMetadata{
			"/api/v1/artifacts/":        {Pattern: "/api/v1/artifacts/"},
			"/api/v1/artifacts/shared/": {Pattern: "/api/v1/artifacts/shared/"},
		}
		got := findUncoveredBearerRoutes(c, routes, nil, nil, nil)
		found := false
		for _, u := range got {
			if u == "route prefix /api/v1/artifacts/" {
				found = true
			}
		}
		if !found {
			t.Errorf("expected /api/v1/artifacts/ to be reported uncovered, got %v", got)
		}
	})

	t.Run("GET on prefix does not cover PUT on same prefix", func(t *testing.T) {
		c := bearerCoverage{
			catalog:      map[bearerEntryKey]authzop.OperationID{{Method: "GET", Pattern: "/api/v1/github-app/installations/{}"}: "hub.githubapp.read"},
			catalogPaths: map[string]bool{"/api/v1/github-app/installations/{}": true},
			exemptPaths:  map[string]bool{},
			pending:      map[bearerEntryKey]bool{},
			pendingPaths: map[string]bool{},
		}
		routes := map[string]RouteMetadata{
			"GET /api/v1/github-app/installations/": {Pattern: "GET /api/v1/github-app/installations/"},
			"PUT /api/v1/github-app/installations/": {Pattern: "PUT /api/v1/github-app/installations/"},
		}
		got := findUncoveredBearerRoutes(c, routes, nil, nil, nil)
		found := false
		for _, u := range got {
			if u == "route prefix PUT /api/v1/github-app/installations/" {
				found = true
			}
		}
		if !found {
			t.Errorf("expected PUT /api/v1/github-app/installations/ to be reported uncovered, got %v", got)
		}
	})

	t.Run("missing method on agent sub-route is caught", func(t *testing.T) {
		c := bearerCoverage{
			catalog:      map[bearerEntryKey]authzop.OperationID{{Method: "GET", Pattern: "/api/v1/agents/{}"}: "agent.read"},
			catalogPaths: map[string]bool{"/api/v1/agents/{}": true},
			exemptPaths:  map[string]bool{},
			pending:      map[bearerEntryKey]bool{},
			pendingPaths: map[string]bool{},
		}
		rows := []agentSubRouteRow{
			{id: AgentRouteRoot, form: agentFormByID, ops: map[string]authzop.OperationID{
				http.MethodGet:   "agent.read",
				http.MethodPatch: "agent.update",
			}},
		}
		got := findUncoveredBearerRoutes(c, nil, rows, nil, nil)
		found := false
		for _, u := range got {
			if strings.Contains(u, "PATCH /api/v1/agents/{}") {
				found = true
			}
		}
		if !found {
			t.Errorf("expected PATCH /api/v1/agents/{} to be reported uncovered, got %v", got)
		}
	})

	t.Run("missing sibling operation on prefixSubRouteTable row is caught", func(t *testing.T) {
		c := bearerCoverage{
			catalog:      map[bearerEntryKey]authzop.OperationID{{Method: "GET", Pattern: "/api/v1/groups/{}"}: "group.read"},
			catalogPaths: map[string]bool{"/api/v1/groups/{}": true},
			exemptPaths:  map[string]bool{},
			pending:      map[bearerEntryKey]bool{},
			pendingPaths: map[string]bool{},
		}
		routes := map[string]RouteMetadata{
			"/api/v1/groups/": {Pattern: "/api/v1/groups/"},
		}
		prefixRows := []prefixSubRouteRow{
			{prefix: "/api/v1/groups/", pattern: "/api/v1/groups/{id}", methods: []string{http.MethodGet}},
			{prefix: "/api/v1/groups/", pattern: "/api/v1/groups/{id}/members/{memberType}/{memberId}", methods: []string{http.MethodDelete}},
		}
		got := findUncoveredBearerRoutes(c, routes, nil, nil, prefixRows)
		found := false
		for _, u := range got {
			if strings.Contains(u, "DELETE /api/v1/groups/{}/members/{}/{}") {
				found = true
			}
		}
		if !found {
			t.Errorf("expected DELETE /api/v1/groups/{}/members/{}/{} to be reported uncovered, got %v", got)
		}
	})
}

// TestPrefixSubRoutes_TableConsistency verifies that prefixSubRouteTable is
// internally consistent, matches live routeMetadataTable ownership, and covers
// every catalog and pending HTTP entry point owned by an enumerated prefix.
func TestPrefixSubRoutes_TableConsistency(t *testing.T) {
	exactRoutes := make(map[string]bool)
	prefixSet := make(map[string]bool)
	for k := range routeMetadataTable {
		_, p := splitRouteKey(k)
		n := normalizeBearerPattern(p)
		if strings.HasSuffix(n, "/") && len(n) > 1 {
			prefixSet[n] = true
		} else {
			exactRoutes[n] = true
		}
	}
	sortedPrefixes := make([]string, 0, len(prefixSet))
	for p := range prefixSet {
		sortedPrefixes = append(sortedPrefixes, p)
	}
	sort.Slice(sortedPrefixes, func(i, j int) bool {
		if len(sortedPrefixes[i]) != len(sortedPrefixes[j]) {
			return len(sortedPrefixes[i]) > len(sortedPrefixes[j])
		}
		return sortedPrefixes[i] < sortedPrefixes[j]
	})

	type methodPath struct {
		method  string
		pattern string
	}
	listed := make(map[methodPath]bool)
	for _, row := range prefixSubRouteTable {
		if _, ok := routeMetadataTable[row.prefix]; !ok {
			t.Errorf("prefixSubRouteTable row prefix %q is not in routeMetadataTable", row.prefix)
		}
		norm := normalizeBearerPattern(row.pattern)
		if owner := bearerRouteOwner(norm, exactRoutes, sortedPrefixes); owner != row.prefix && !(exactRoutes[norm] && strings.HasPrefix(norm, row.prefix)) {
			t.Errorf("prefixSubRouteTable row %q declares prefix %q, but routeMetadataTable owner is %q", row.pattern, row.prefix, owner)
		}
		for _, m := range row.methods {
			mp := methodPath{method: m, pattern: norm}
			if listed[mp] {
				t.Errorf("duplicate prefixSubRouteTable entry: %s %s", m, norm)
			}
			listed[mp] = true
		}
	}

	// Reverse check: every HTTP-like catalog or pending entry whose owning
	// routeMetadataTable prefix is in enumeratedPrefixSet() must be listed in
	// prefixSubRouteTable.
	enumPrefixes := enumeratedPrefixSet()
	checkEntry := func(source, method, pattern string) {
		norm := normalizeBearerPattern(pattern)
		owner := bearerRouteOwner(norm, exactRoutes, sortedPrefixes)
		if !enumPrefixes[owner] {
			return
		}
		if !listed[methodPath{method: method, pattern: norm}] {
			t.Errorf("%s entry %s %s (owned by %s) is missing from prefixSubRouteTable", source, method, pattern, owner)
		}
	}
	for _, spec := range authzop.Catalog {
		for _, ep := range spec.EntryPoints {
			if !bearerHTTPLikeKinds[ep.Kind] {
				continue
			}
			checkEntry("catalog "+string(spec.ID), ep.Method, ep.Pattern)
		}
	}
	for _, pe := range authzop.PendingBearerDispositions {
		if !bearerHTTPLikeKinds[pe.Kind] {
			continue
		}
		checkEntry("pending", pe.Method, pe.Pattern)
	}
}

// TestBearerDisposition_AgentSubRoutesNameAnOperation requires every
// agentSubRouteTable row to name a catalog operation (ops or allMethodsOp),
// to have its catalog pattern declared as a catalog entry point (an opaque
// row also by its "/{key}" form), or to have its catalog pattern listed in
// PendingBearerDispositions. Every operation a row names must be a catalog
// operation.
func TestBearerDisposition_AgentSubRoutesNameAnOperation(t *testing.T) {
	c := newBearerCoverage()
	ids := authzop.CatalogOperationIDs()
	for _, row := range agentSubRouteTable {
		var ops []authzop.OperationID
		for _, op := range row.ops {
			ops = append(ops, op)
		}
		if row.allMethodsOp != "" {
			ops = append(ops, row.allMethodsOp)
		}
		n := normalizeBearerPattern(row.catalogPattern(false))
		catalogued := c.catalogPaths[n] || (row.opaque && c.catalogPaths[n+"/{}"])
		if len(ops) == 0 && !catalogued && !c.pendingPaths[n] && !c.pendingPaths[n+"/{}"] {
			t.Errorf("agent sub-route %s (%s) names no operation, is not a catalog entry point and is not in PendingBearerDispositions", row.id, n)
		}
		for _, op := range ops {
			if !ids[op] {
				t.Errorf("agent sub-route %s names %q, which is not a catalog operation", row.id, op)
			}
		}
	}
}

var bearerHTTPMethods = map[string]bool{
	"GET": true, "HEAD": true, "OPTIONS": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true,
	"MKCOL": true, "COPY": true, "MOVE": true, "PROPFIND": true, "PROPPATCH": true, "LOCK": true, "UNLOCK": true,
}

var bearerHTTPLikeKinds = map[authzop.EntryPointKind]bool{
	authzop.EntryPointHTTPRoute: true,
	authzop.EntryPointSSE:       true,
	authzop.EntryPointWebSocket: true,
}

// livePendingPath reports whether a sample path built from an HTTP-like
// pending pattern reaches a live dispatcher.
func livePendingPath(method, pattern string) bool {
	i := 0
	path := bearerPlaceholder.ReplaceAllStringFunc(pattern, func(string) string {
		i++
		return fmt.Sprintf("live-%d", i)
	})
	if isAgentSubRoutePath(path) {
		_, ok := ResolveAgentSubRoute(method, path)
		return ok
	}
	if rest, ok := strings.CutPrefix(path, "/api/v1/projects/"); ok && rest != "register" {
		_, sub, _ := strings.Cut(rest, "/")
		return projectSubRouteListed(sub)
	}
	if _, ok := routeMetadataTable[path]; ok {
		return true
	}
	if _, ok := routeMetadataTable[method+" "+path]; ok {
		return true
	}
	if _, ok := routeMetadataTable[pattern]; ok {
		return true
	}
	if _, ok := routeMetadataTable[method+" "+pattern]; ok {
		return true
	}
	for key := range routeMetadataTable {
		_, kp := splitRouteKey(key)
		if strings.HasSuffix(kp, "/") && strings.HasPrefix(path, kp) && len(path) > len(kp) {
			return true
		}
	}
	return false
}

// hubFunctionDeclared reports whether a function or method named name is
// declared in a non-test Go file of this package.
func hubFunctionDeclared(t *testing.T, name string) bool {
	t.Helper()
	return hubDeclarationMatches(t, regexp.MustCompile(`(?m)^func (\([^)]*\) )?`+regexp.QuoteMeta(name)+`\(`))
}

// hubMethodDeclared reports whether a method named name with receiver type
// recv (value or pointer) is declared in a non-test Go file of this package.
func hubMethodDeclared(t *testing.T, recv, name string) bool {
	t.Helper()
	return hubDeclarationMatches(t, regexp.MustCompile(`(?m)^func \(\w+ \*?`+regexp.QuoteMeta(recv)+`\) `+regexp.QuoteMeta(name)+`\(`))
}

// hubDeclarationMatches reports whether re matches a non-test Go file of
// this package.
func hubDeclarationMatches(t *testing.T, re *regexp.Regexp) bool {
	t.Helper()
	// pkgmove:scan-covers guardScanSubdirs
	// scanned through guardScanSubdirs; checks hub function and method declarations.
	files, err := globGuardScanDirs(".", "*.go")
	if err != nil {
		t.Fatalf("listing package files: %v", err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("reading %s: %v", f, err)
		}
		if re.Match(src) {
			return true
		}
	}
	return false
}

// pendingEntryProblems returns every reason a pending entry is not
// acceptable: an invalid kind, method or area, a duplicate, an entry point
// that is already catalogued, one that a public or internal-only exemption
// covers (that exemption is its bearer record), or one that does not name
// a live entry point.
func pendingEntryProblems(t *testing.T, entries []authzop.PendingEntry) []string {
	t.Helper()
	c := newBearerCoverage()
	seen := map[bearerEntryKey]bool{}
	var problems []string
	for _, pe := range entries {
		label := fmt.Sprintf("%s %s %s", pe.Kind, pe.Method, pe.Pattern)
		if pe.Variant != "" {
			label += " [" + pe.Variant + "]"
		}
		if !authzop.ValidAreas[pe.Area] {
			problems = append(problems, label+": unknown area "+string(pe.Area))
		}
		if pe.Pattern == "" {
			problems = append(problems, label+": pattern is required")
			continue
		}
		key := bearerEntryKey{pe.Method, normalizeBearerPattern(pe.Pattern), pe.Variant}
		if seen[key] {
			problems = append(problems, label+": listed twice")
		}
		seen[key] = true
		if op, ok := c.catalog[key]; ok {
			problems = append(problems, label+": already catalogued by "+string(op))
		}
		if bearerHTTPLikeKinds[pe.Kind] && c.exemptCovers(key.Pattern) {
			problems = append(problems, label+": a public or internal-only exemption covers it; the exemption is its bearer record")
		}

		if bearerHTTPLikeKinds[pe.Kind] {
			if !bearerHTTPMethods[pe.Method] {
				problems = append(problems, label+": unknown HTTP method")
				continue
			}
			if !livePendingPath(pe.Method, pe.Pattern) {
				problems = append(problems, label+": does not reach a live route")
			}
			continue
		}
		switch pe.Kind {
		case authzop.EntryPointSchedulerJob, authzop.EntryPointBrokerCall, authzop.EntryPointBackgroundJob, authzop.EntryPointInternalDispatch:
		default:
			problems = append(problems, label+": unknown kind")
			continue
		}
		if pe.Method != "" {
			problems = append(problems, label+": method must be empty for a non-HTTP entry point")
		}
		fn, _, ok := strings.Cut(pe.Pattern, ":")
		if !ok || !hubFunctionDeclared(t, fn) {
			problems = append(problems, label+": pattern must be <function>:<detail> naming a function declared in pkg/hub")
		}
	}
	return problems
}

// TestBearerDisposition_PendingEntriesAreLiveAndUncatalogued requires every
// PendingBearerDispositions entry to name a live entry point that is not
// catalogued and that no public or internal-only exemption covers. A stale
// entry fails, and so does one that is also catalogued or exempted.
func TestBearerDisposition_PendingEntriesAreLiveAndUncatalogued(t *testing.T) {
	if len(authzop.PendingBearerDispositions) == 0 {
		t.Log("PendingBearerDispositions is empty")
	}
	for _, p := range pendingEntryProblems(t, authzop.PendingBearerDispositions) {
		t.Error(p)
	}

	// The same rule rejects each kind of bad entry.
	bad := []struct {
		name  string
		entry authzop.PendingEntry
	}{
		{"stale project sub-route", authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "GET", Pattern: "/api/v1/projects/{id}/not-a-route", Area: authzop.AreaProjects}},
		{"stale agent sub-route", authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "GET", Pattern: "/api/v1/agents/{id}/not-a-route", Area: authzop.AreaAgents}},
		{"stale top-level route", authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "GET", Pattern: "/api/v1/not-a-route", Area: authzop.AreaHub}},
		{"stale scheduler job", authzop.PendingEntry{Kind: authzop.EntryPointSchedulerJob, Pattern: "noSuchSchedulerFunction:message", Area: authzop.AreaProjects}},
		{"catalogued entry", authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "GET", Pattern: "/api/v1/agents/{agentId}", Area: authzop.AreaAgents}},
		{"unknown area", authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "GET", Pattern: "/api/v1/agents/{id}/logs", Area: "elsewhere"}},
		{"unknown method", authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "FETCH", Pattern: "/api/v1/agents/{id}/logs", Area: authzop.AreaAgents}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if p := pendingEntryProblems(t, []authzop.PendingEntry{tc.entry}); len(p) == 0 {
				t.Errorf("entry %+v must be rejected", tc.entry)
			}
		})
	}
	// An entry that a non-user exemption covers is rejected by that rule.
	covered := []struct {
		name  string
		entry authzop.PendingEntry
	}{
		{"covered by a public exemption", authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "GET", Pattern: "/metrics", Area: authzop.AreaHub}},
		{"covered by a prefix exemption", authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "GET", Pattern: "/api/v1/artifacts/shared/{token}", Area: authzop.AreaProjects}},
	}
	for _, tc := range covered {
		t.Run(tc.name, func(t *testing.T) {
			p := pendingEntryProblems(t, []authzop.PendingEntry{tc.entry})
			if len(p) != 1 || !strings.Contains(p[0], "exemption covers it") {
				t.Errorf("entry %+v must be rejected by the exemption rule alone, got %v", tc.entry, p)
			}
		})
	}
	t.Run("uncovered entry passes", func(t *testing.T) {
		e := authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "GET", Pattern: "/api/v1/agents/{id}/groups", Area: authzop.AreaAgents}
		if p := pendingEntryProblems(t, []authzop.PendingEntry{e}); len(p) != 0 {
			t.Errorf("entry %+v must pass: %v", e, p)
		}
	})
	t.Run("duplicate", func(t *testing.T) {
		e := authzop.PendingEntry{Kind: authzop.EntryPointHTTPRoute, Method: "GET", Pattern: "/api/v1/agents/{id}/logs", Area: authzop.AreaAgents}
		if p := pendingEntryProblems(t, []authzop.PendingEntry{e, e}); len(p) == 0 {
			t.Error("a duplicate entry must be rejected")
		}
	})
}

// TestProjectSubRoutes_UnlistedSegmentIsNotFound requires handleProjectRoutes
// to answer 404 for a first segment after the project ID that is not in
// projectSubRouteTable, and to dispatch every listed segment. "dav" pins the
// removal of the WebDAV endpoint (ptone/scion#5547).
func TestProjectSubRoutes_UnlistedSegmentIsNotFound(t *testing.T) {
	srv, _ := testServer(t)
	const unlisted = "Project route not found"

	for _, sub := range []string{"bogus", "envX", "membersX", "dav", "dav/report.txt", "davX", "secretsX", "settingsX", "metricsX/summary", "sync-status"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			path := "/api/v1/projects/proj-unlisted/" + sub
			rec := doRequest(t, srv, method, path, nil)
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), unlisted) {
				t.Errorf("%s %s: got %d %s, want 404 %q", method, path, rec.Code, rec.Body.String(), unlisted)
			}
		}
	}

	for seg := range projectSubRouteTable {
		path := "/api/v1/projects/proj-unlisted/" + seg
		rec := doRequest(t, srv, http.MethodGet, path, nil)
		if strings.Contains(rec.Body.String(), unlisted) {
			t.Errorf("GET %s: listed segment answered as unlisted", path)
		}
	}
}

// projectRecordedPaths returns every HTTP-like catalog and pending entry
// point under /api/v1/projects/{id}/, as method and pattern pairs.
func projectRecordedPaths() [][2]string {
	var out [][2]string
	add := func(kind authzop.EntryPointKind, method, pattern string) {
		if !bearerHTTPLikeKinds[kind] {
			return
		}
		rest, ok := strings.CutPrefix(pattern, "/api/v1/projects/{")
		if !ok {
			return
		}
		if _, sub, ok := strings.Cut(rest, "}/"); !ok || sub == "" {
			return
		}
		out = append(out, [2]string{method, pattern})
	}
	for _, spec := range authzop.Catalog {
		for _, ep := range spec.EntryPoints {
			add(ep.Kind, ep.Method, ep.Pattern)
		}
	}
	for _, pe := range authzop.PendingBearerDispositions {
		add(pe.Kind, pe.Method, pe.Pattern)
	}
	return out
}

// TestProjectSubRoutes_EveryRecordedPathReachesItsBranch requires every
// catalog and pending entry point under /api/v1/projects/{id}/ to reach a
// dispatch branch in handleProjectRoutes: sent through the server with
// its own method, the response is neither the unlisted-segment 404 nor
// the project resource 404 that a sub-path with no dispatch branch gets.
// Together with TestBearerDisposition_EveryRoutePatternCovered this keeps
// projectSubRouteTable and the dispatcher equal.
func TestProjectSubRoutes_EveryRecordedPathReachesItsBranch(t *testing.T) {
	srv, _ := testServer(t)
	notDispatched := []string{"Project route not found", "Project resource not found"}

	paths := projectRecordedPaths()
	if len(paths) == 0 {
		t.Fatal("no catalog or pending entry point under /api/v1/projects/{id}/")
	}
	for _, mp := range paths {
		method, pattern := mp[0], mp[1]
		i := 0
		path := bearerPlaceholder.ReplaceAllStringFunc(pattern, func(string) string {
			i++
			return fmt.Sprintf("live-%d", i)
		})
		// Streaming handlers hold the request open; the deadline ends them.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		req := httptest.NewRequest(method, path, nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		cancel()
		body := rec.Body.String()
		for _, msg := range notDispatched {
			if rec.Code == http.StatusNotFound && strings.Contains(body, msg) {
				t.Errorf("%s %s: got 404 %q; the pattern reaches no dispatch branch in handleProjectRoutes", method, pattern, msg)
			}
		}
	}
}

// nonHTTPDetailReceivers maps a "<function>:<detail>" detail to the
// receiver type that must declare the function.
var nonHTTPDetailReceivers = map[string]string{
	"controlchannel":   "ControlChannelManager",
	"brokerconnection": "BrokerConnection",
}

// catalogNonHTTPEntryProblem returns why a non-HTTP catalog entry point
// does not name a live entry point, or "" when it does. The pattern is
// either "<function>:<detail>", naming a function declared in pkg/hub (a
// method of the receiver type nonHTTPDetailReceivers gives for the detail,
// when it gives one), or a route metadata RouteID.
func catalogNonHTTPEntryProblem(t *testing.T, ep authzop.EntryPoint) string {
	t.Helper()
	if fn, detail, ok := strings.Cut(ep.Pattern, ":"); ok {
		if recv, scoped := nonHTTPDetailReceivers[detail]; scoped {
			if hubMethodDeclared(t, recv, fn) {
				return ""
			}
			return fmt.Sprintf("%s %s: no method %s.%s declared in pkg/hub", ep.Kind, ep.Pattern, recv, fn)
		}
		if hubFunctionDeclared(t, fn) {
			return ""
		}
		return fmt.Sprintf("%s %s: no function %s declared in pkg/hub", ep.Kind, ep.Pattern, fn)
	}
	for _, meta := range routeMetadataTable {
		if meta.RouteID == ep.Pattern {
			return ""
		}
	}
	return fmt.Sprintf("%s %s: pattern must be <function>:<detail> or a route metadata RouteID", ep.Kind, ep.Pattern)
}

// TestBearerDisposition_CatalogNonHTTPEntriesAreLive requires every
// non-HTTP catalog entry point (other than CLI commands, which live outside
// pkg/hub) to name a function declared in pkg/hub or a route metadata
// RouteID.
func TestBearerDisposition_CatalogNonHTTPEntriesAreLive(t *testing.T) {
	checked := 0
	for _, spec := range authzop.Catalog {
		for _, ep := range spec.EntryPoints {
			if bearerHTTPLikeKinds[ep.Kind] || ep.Kind == authzop.EntryPointCLICommand {
				continue
			}
			checked++
			if p := catalogNonHTTPEntryProblem(t, ep); p != "" {
				t.Errorf("%s: %s", spec.ID, p)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no non-HTTP catalog entry point was checked")
	}

	for _, ep := range []authzop.EntryPoint{
		{Kind: authzop.EntryPointBrokerCall, Pattern: "noSuchHubFunction:controlchannel"},
		{Kind: authzop.EntryPointBrokerCall, Pattern: "ConstraintsToRestrictions:controlchannel"},
		{Kind: authzop.EntryPointBrokerCall, Pattern: "controlchannel.NoSuchCall"},
	} {
		if catalogNonHTTPEntryProblem(t, ep) == "" {
			t.Errorf("entry point %+v must be rejected", ep)
		}
	}
}
