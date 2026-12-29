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
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// fixtureCensusRepoRoot returns the repository root (two levels above
// pkg/hub, where go test runs this package).
func fixtureCensusRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repository root not found at %s: %v", root, err)
	}
	return root
}

// fixtureCensusMatch is one source line matching a census pattern.
type fixtureCensusMatch struct {
	file string // repository-relative, slash-separated
	line int
	text string
	src  string // whole file
	off  int    // byte offset of the line in src
}

// fixtureCensusScan returns every line of every non-test, non-generated Go
// file in the repository that matches re. pkg/ent (generated code,
// including the schema package, which has no create calls), vendored and
// web trees are skipped.
func fixtureCensusScan(t *testing.T, re *regexp.Regexp) []fixtureCensusMatch {
	t.Helper()
	root := fixtureCensusRepoRoot(t)
	var out []fixtureCensusMatch
	// pkgmove:scan-covers ./...
	// recursive walk of the repo root; skips only .git, pkg/ent, web, docs-site, dot dirs, node_modules, vendor and testdata.
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			switch {
			case rel == ".git", rel == "pkg/ent", rel == "web", rel == "docs-site",
				strings.HasPrefix(d.Name(), ".") && rel != ".",
				d.Name() == "node_modules", d.Name() == "vendor", d.Name() == "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		src := string(data)
		off := 0
		for i, line := range strings.Split(src, "\n") {
			if re.MatchString(line) {
				out = append(out, fixtureCensusMatch{file: rel, line: i + 1, text: line, src: src, off: off})
			}
			off += len(line) + 1
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// enclosingFunc returns the source of the top-level function containing m.
func (m fixtureCensusMatch) enclosingFunc() string {
	start := strings.LastIndex(m.src[:m.off], "\nfunc ")
	if start < 0 {
		start = 0
	}
	end := strings.Index(m.src[m.off:], "\nfunc ")
	if end < 0 {
		return m.src[start:]
	}
	return m.src[start : m.off+end]
}

// TestFixtureProvenanceCensus_RawCreateBuilders: the only raw ent create
// builders for agents, projects, schedules, triggers, webhook endpoints and
// groups are the store create methods, which write the stamp the model carries
// (and nothing else can write it: the columns are Immutable). There is no
// CreateBulk or MapCreateBulk for them anywhere.
func TestFixtureProvenanceCensus_RawCreateBuilders(t *testing.T) {
	re := regexp.MustCompile(`\.(Agent|Project|Schedule|Trigger|WebhookEndpoint|Group)\.(Create|CreateBulk|MapCreateBulk)\(`)
	allowed := map[string][]string{
		"pkg/store/entadapter/agent_store.go":    {"s.client.Agent.Create()"},
		"pkg/store/entadapter/project_store.go":  {"s.client.Project.Create()"},
		"pkg/store/entadapter/schedule_store.go": {"s.client.Schedule.Create()"},
		"pkg/store/entadapter/trigger_store.go":  {"s.client.WebhookEndpoint.Create()", "s.client.Trigger.Create()"},
		"pkg/store/entadapter/group_store.go":    {"s.client.Group.Create()"},
	}
	seen := map[string]int{}
	for _, m := range fixtureCensusScan(t, re) {
		matched := ""
		for _, want := range allowed[m.file] {
			if strings.Contains(m.text, want) {
				matched = want
				break
			}
		}
		if matched == "" {
			t.Errorf("unclassified raw create builder at %s:%d: %s\n"+
				"An agent/project/schedule/trigger/webhook_endpoint/group row must be created through the store's create method, "+
				"which writes the fixture provenance stamp; see pkg/hub/fixture_provenance.go.",
				m.file, m.line, strings.TrimSpace(m.text))
			continue
		}
		seen[m.file+":"+matched]++
	}
	for f, wants := range allowed {
		for _, want := range wants {
			if got := seen[f+":"+want]; got != 1 {
				t.Errorf("%s (%s): want exactly one raw create builder, found %d", f, want, got)
			}
		}
	}
}

// fixtureCreateSite classifies one call of a store create method (or a
// same-named client method) outside tests.
type fixtureCreateSite struct {
	file       string
	lineSubstr string
	// stamped: the enclosing function must call a stamp helper from
	// fixture_provenance.go before the create.
	stamped bool
	why     string
}

// fixtureCreateSites is the census of every non-test call of CreateAgent,
// CreateProject, CreateGroup and CreateSchedule in the repository. It is
// the create-path list of ptone/scion#4240 Phase 3a: each entry says how
// the row is stamped, or why it cannot be rooted at a test identity.
var fixtureCreateSites = []fixtureCreateSite{
	// ── Stamped hub create paths ──────────────────────────────────────
	{"pkg/hub/agent_create_tx.go", "tx.CreateAgent(ctx, agent)", true,
		"commitAgentCreate: every agent row (both HTTP create routes and the scheduled dispatch_agent fire); stampAgent from the edge delegator, in the create transaction"},
	{"pkg/hub/agent_create_tx.go", "tx.CreateAgent(ctx, agent)", true,
		"commitAgentCreate: default-off operational-quotas branch calling tx.CreateAgent after stampAgent in the create transaction"},
	{"pkg/store/entadapter/agent_store.go", "txStore.CreateAgent(ctx, a)", false,
		"CreateAgentWithQuotaOrigin: store wrapper delegating to txStore.CreateAgent inside the origin-binding transaction; every non-test caller is classified in fixtureCreateSites and stamps a"},
	{"pkg/hub/handlers_projects_core.go", "tx.CreateProject(ctx, project)", true,
		"createProjectWithOwner: project create, register and clone; stampProject from the request principal, in the create transaction"},
	{"pkg/hub/handlers_projects_core.go", "s.store.CreateGroup(ctx, projectGroup)", true,
		"createProjectGroup: the project's implicit agents group; stampProjectGroup copies the project's stamp"},
	{"pkg/hub/handlers_projects_core.go", "s.store.CreateGroup(ctx, membersGroup)", true,
		"createProjectMembersGroup: the project's members group; stampProjectGroup copies the project's stamp"},
	{"pkg/hub/handlers_groups.go", "tx.CreateGroup(ctx, group)", true,
		"group API create; stampGroup from the request principal, before the create transaction"},
	{"pkg/hub/scheduler/handlers_schedules.go", "st.CreateScheduleChecked(r.Context(), &schedule, 1", true,
		"schedule API create (quota-checked for the per-project active schedule cap); stampSchedule from the request principal"},
	{"pkg/hub/scheduler/handlers_scheduled_exec.go", "st.CreateScheduleChecked(r.Context(), &schedule", true,
		"exec schedule API create; stampSchedule from the request principal"},
	{"pkg/store/entadapter/scheduled_exec_run_store.go", "return tx.CreateSchedule(ctx, sc)", false,
		"CreateScheduleChecked: store quota-checked wrapper delegating to tx.CreateSchedule; every non-test caller is classified in fixtureCreateSites and stamps sc"},
	{"pkg/store/entadapter/composite.go", "return tx.CreateProject(ctx, p)", false,
		"CompositeStore.CreateProject: transaction wrapper delegating to tx.CreateProject; every non-test caller is classified in fixtureCreateSites and stamps p"},
	{"pkg/store/entadapter/composite.go", "c.ProjectStore.CreateProject(ctx, p)", false,
		"CompositeStore.CreateProject: store wrapper delegating to ProjectStore.CreateProject before pruning leftover decision_retention overrides; every non-test caller is classified in fixtureCreateSites and stamps p"},
	{"pkg/hub/triggerhandlers/handlers_triggers.go", "tx.CreateTrigger(ctx, &tr)", true,
		"trigger API create; stampTrigger from the request principal, in the create transaction"},
	{"pkg/hub/handlers_webhook_endpoints.go", "tx.CreateWebhookEndpoint(ctx, &ep)", true,
		"webhook endpoint API create; stampWebhookEndpoint from the request principal, in the create transaction"},
	{"pkg/hub/handlers_webhook_endpoints.go", "tx.CreateTrigger(ctx, defaultTr)", true,
		"webhook endpoint API one-call defaultTrigger create; stampTrigger from the request principal, in the create transaction"},

	// ── System paths: no principal, so never fixture-rooted ───────────
	{"pkg/hub/flat_runtime_brokers.go", "s.store.CreateProject(ctx, p)", false,
		"ensure the global project at startup/broker registration; system-created, no principal"},
	{"pkg/hub/seed.go", "s.CreateGroup(ctx, group)", false,
		"hub seeding of built-in groups at startup; system-created, no principal"},
	{"pkg/hub/scimserver/groups.go", "tx.CreateGroup(ctx, g)", false,
		"SCIM 2.0 IdP group provisioning (AuthTypeSCIM bearer token, never a test identity fixture)"},
	{"cmd/server_broker.go", "s.CreateProject(ctx, globalProject)", false,
		"combo-server bootstrap of the global project; system-created, no principal"},
	{"perf/bench/seed/main.go", "s.CreateProject(ctx, project)", false,
		"benchmark seeding tool writing a store directly; no hub principal exists"},
	{"perf/bench/seed/main.go", "s.CreateAgent(ctx, agent)", false,
		"benchmark seeding tool writing a store directly; no hub principal exists"},
	{"hack/e2e/desktop-hub/main.go", "st.CreateProject(ctx, eligibleProj)", false,
		"Desktops component-test hub harness seeding an in-process store directly; no hub principal exists"},
	{"hack/e2e/desktop-hub/main.go", "st.CreateProject(ctx, ineligibleProj)", false,
		"Desktops component-test hub harness seeding an in-process store directly; no hub principal exists"},

	// ── Test support outside _test.go files ───────────────────────────
	{"pkg/hub/internal/hubtestutil/authz_sqlite.go", "s.CreateProject(ctx, &store.Project{", false,
		"CreateDelegateTestProject: test fixture helper writing a store directly; hubtestutil is imported only by _test.go files (TestOnlyTestCodeImportsHubtestutil)"},
	{"pkg/hub/internal/hubstorefakes/hook_store.go", "return h.Store.CreateAgent(ctx, agent)", false,
		"HookStore.CreateAgent: test-only store.Store pass-through wrapper; hubstorefakes is declared testsupport in hack/areadag/dag.txt and never imported by production code"},
	{"pkg/hub/internal/hubstorefakes/hook_store.go", "return h.Store.CreateTrigger(ctx, trigger)", false,
		"HookStore.CreateTrigger: test-only store.Store pass-through wrapper; hubstorefakes is declared testsupport in hack/areadag/dag.txt and never imported by production code"},

	// ── Not store creates (broker / hub client RPCs of the same name) ─
	{"pkg/hub/brokerclient.go", "c.transport.CreateAgent(", false, "broker RPC: starts an agent already created by commitAgentCreate"},
	{"pkg/hub/httpdispatcher.go", "c.transport.CreateAgent(", false, "broker RPC"},
	{"pkg/hub/dispatch_metadata_seal.go", "d.client.CreateAgent(", false, "broker RPC (sealed send wrapper; the dispatcher's create and its retry both call it)"},
	{"pkg/hub/controlchannel_client.go", "c.controlChannel.CreateAgent(", false, "broker RPC over the control channel"},
	{"pkg/hub/controlchannel_client.go", "c.httpClient.CreateAgent(", false, "broker RPC (HTTP fallback)"},
	{"pkg/hub/controlchannel_client.go", "c.httpClient.CreateAgent(", false, "broker RPC (HTTP)"},
	{"pkg/managedagent/google/backend.go", "b.client.CreateAgent(", false, "managed-agent backend API, not a hub row"},
	{"extras/scion-discord/internal/discord/commands.go", "h.hubClient.CreateAgent(", false, "hub API client; the hub stamps the row"},
	{"extras/scion-telegram/internal/telegram/create_agent.go", "creator.CreateAgent(", false, "hub API client; the hub stamps the row"},
	{"pkg/hub/scheduler/handlers_schedules.go", "svc.CreateSchedule(w, r, projectID)", false, "HTTP handler dispatch to (Service).CreateSchedule, which stamps and calls st.CreateScheduleChecked"},
	{"pkg/hub/triggerhandlers/handlers_triggers.go", "svc.CreateTrigger(w, r, projectID)", false, "HTTP handler dispatch to (Service).CreateTrigger, which stamps and calls tx.CreateTrigger"},
}

// TestFixtureProvenanceCensus_CreateCallSites: every non-test call of a
// store create method for agents, projects, schedules and groups is in
// fixtureCreateSites, and every hub path classified as stamped calls a
// stamp helper. A new create path fails here until it is stamped or
// classified. pkg/store/storetest is the store conformance suite (test
// support code writing a raw store) and is not a hub path.
func TestFixtureProvenanceCensus_CreateCallSites(t *testing.T) {
	re := regexp.MustCompile(`\.(CreateAgent|CreateProject|CreateGroup|CreateSchedule|CreateScheduleChecked|CreateTrigger|CreateWebhookEndpoint)\(`)
	stampCall := regexp.MustCompile(`(\bstamp(Agent|Project|Group|ProjectGroup|Schedule|Trigger|WebhookEndpoint)|\.Stamp(Schedule|Trigger))\(`)
	used := make([]bool, len(fixtureCreateSites))
	for _, m := range fixtureCensusScan(t, re) {
		if strings.HasPrefix(m.file, "pkg/store/storetest/") {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(m.text), "//") || strings.Contains(m.text, "func (") {
			continue
		}
		found := -1
		for i, site := range fixtureCreateSites {
			if !used[i] && site.file == m.file && strings.Contains(m.text, site.lineSubstr) {
				found = i
				break
			}
		}
		if found < 0 {
			t.Errorf("unclassified create call at %s:%d: %s\n"+
				"Stamp the row through a helper in pkg/hub/fixture_provenance.go, or classify the site in fixtureCreateSites.",
				m.file, m.line, strings.TrimSpace(m.text))
			continue
		}
		used[found] = true
		if fixtureCreateSites[found].stamped && !stampCall.MatchString(m.enclosingFunc()) {
			t.Errorf("%s:%d is classified as stamped but its function calls no stamp helper: %s",
				m.file, m.line, strings.TrimSpace(m.text))
		}
	}
	for i, site := range fixtureCreateSites {
		if !used[i] {
			t.Errorf("stale census entry (no matching call): %s %q", site.file, site.lineSubstr)
		}
	}
}

// TestFixtureProvenanceCensus_StampWriters: outside tests, only
// pkg/hub/fixture_provenance.go assigns a model's Fixture stamp. The store
// adapters read it back from the columns.
func TestFixtureProvenanceCensus_StampWriters(t *testing.T) {
	re := regexp.MustCompile(`\.Fixture\s*=[^=]|\bFixture:\s`)
	allowed := map[string]bool{
		"pkg/hub/fixture_provenance.go":          true,
		"pkg/store/entadapter/agent_store.go":    true, // read mapping
		"pkg/store/entadapter/project_store.go":  true, // read mapping
		"pkg/store/entadapter/schedule_store.go": true, // read mapping
		"pkg/store/entadapter/trigger_store.go":  true, // read mapping
		"pkg/store/entadapter/group_store.go":    true, // read mapping
	}
	for _, m := range fixtureCensusScan(t, re) {
		if strings.HasPrefix(strings.TrimSpace(m.text), "//") {
			continue
		}
		if allowed[m.file] {
			if m.file != "pkg/hub/fixture_provenance.go" && !strings.Contains(m.text, "fixtureProvenanceFromColumns(") {
				t.Errorf("%s:%d: the store may only read the stamp back from its columns: %s", m.file, m.line, strings.TrimSpace(m.text))
			}
			continue
		}
		t.Errorf("fixture provenance stamp written outside pkg/hub/fixture_provenance.go at %s:%d: %s",
			m.file, m.line, strings.TrimSpace(m.text))
	}
}
