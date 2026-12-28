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

package experiments

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// valid returns a minimally valid Experiment with every required field set,
// so individual invariant tests can zero out exactly the field under test.
func valid(name string, layers ...Layer) Experiment {
	return Experiment{
		Name:        name,
		Title:       "Title",
		Description: "Description.",
		Layers:      layers,
		Stage:       StageBeta,
		Issue:       "ptone/scion#1",
		Owner:       "team",
		ReviewBy:    "2026-12-31",
	}
}

func TestNewRegistry_Valid(t *testing.T) {
	r, err := NewRegistry([]Experiment{valid("hub.foo", LayerServer)}, nil)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	e, ok := r.Lookup("hub.foo")
	if !ok || e.Name != "hub.foo" {
		t.Fatalf("Lookup(hub.foo) = %+v, %v", e, ok)
	}
	if _, ok := r.Lookup("web.unknown"); ok {
		t.Error("Lookup of an unregistered name must return false")
	}
}

func TestNewRegistry_InvariantViolations(t *testing.T) {
	tests := []struct {
		name    string
		active  []Experiment
		retired []string
	}{
		{name: "invalid name: no dot", active: []Experiment{valid("webterminal", LayerWeb)}},
		{name: "invalid name: uppercase", active: []Experiment{valid("web.Terminal", LayerWeb)}},
		{name: "duplicate name", active: []Experiment{valid("web.a", LayerWeb), valid("web.a", LayerWeb)}},
		{name: "active name also retired", active: []Experiment{valid("web.a", LayerWeb)}, retired: []string{"web.a"}},
		{name: "missing title", active: []Experiment{mutate(valid("web.a", LayerWeb), func(e *Experiment) { e.Title = "" })}},
		{name: "missing description", active: []Experiment{mutate(valid("web.a", LayerWeb), func(e *Experiment) { e.Description = "" })}},
		{name: "missing issue", active: []Experiment{mutate(valid("web.a", LayerWeb), func(e *Experiment) { e.Issue = "" })}},
		{name: "missing owner", active: []Experiment{mutate(valid("web.a", LayerWeb), func(e *Experiment) { e.Owner = "" })}},
		{name: "missing review_by", active: []Experiment{mutate(valid("web.a", LayerWeb), func(e *Experiment) { e.ReviewBy = "" })}},
		{name: "malformed review_by: bad month", active: []Experiment{mutate(valid("web.a", LayerWeb), func(e *Experiment) { e.ReviewBy = "2026-13-01" })}},
		{name: "malformed review_by: wrong format", active: []Experiment{mutate(valid("web.a", LayerWeb), func(e *Experiment) { e.ReviewBy = "31/12/2026" })}},
		{name: "invalid stage", active: []Experiment{mutate(valid("web.a", LayerWeb), func(e *Experiment) { e.Stage = "betta" })}},
		{name: "no layers", active: []Experiment{valid("web.a")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewRegistry(tt.active, tt.retired); err == nil {
				t.Fatalf("NewRegistry(%q): expected an error, got nil", tt.name)
			}
		})
	}
}

func mutate(e Experiment, f func(*Experiment)) Experiment {
	f(&e)
	return e
}

func TestDefault_PassesInvariantsAndHasNoTestOnlyEntries(t *testing.T) {
	// Default() must not panic, and re-running NewRegistry against the exact
	// compiled lists must succeed independently of the sync.OnceValue cache.
	r := Default()
	if _, err := NewRegistry(compiled, compiledRetired); err != nil {
		t.Fatalf("compiled registry fails its own invariants: %v", err)
	}
	for _, e := range r.All() {
		if e.Name == "hub.test_gate" {
			t.Fatal("production registry must not contain test-only entries")
		}
	}
}

func TestIsRetired(t *testing.T) {
	r, err := NewRegistry(nil, []string{"web.gone"})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if !r.IsRetired("web.gone") {
		t.Error("IsRetired(web.gone) = false, want true")
	}
	if r.IsRetired("web.never_existed") {
		t.Error("IsRetired(web.never_existed) = true, want false")
	}
}

func TestRetired_SortedCopy(t *testing.T) {
	r, err := NewRegistry(nil, []string{"web.zeta", "web.alpha"})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	got := r.Retired()
	if want := []string{"web.alpha", "web.zeta"}; !slices.Equal(got, want) {
		t.Fatalf("Retired() = %v, want %v", got, want)
	}
	got[0] = "web.mutated"
	if r.Retired()[0] != "web.alpha" || r.IsRetired("web.mutated") {
		t.Error("mutating the Retired() result must not affect the Registry")
	}
}

func TestHasLayerAndStableOrder(t *testing.T) {
	e := valid("hub.both", LayerServer, LayerWeb)
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("HasLayer: %+v should have both layers", e)
	}
	if (Experiment{}).HasLayer(LayerWeb) {
		t.Error("zero-value Experiment must not report any layer")
	}

	r, err := NewRegistry([]Experiment{valid("web.b", LayerWeb), valid("web.a", LayerWeb)}, nil)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	all := r.All()
	if len(all) != 2 || all[0].Name != "web.a" || all[1].Name != "web.b" {
		t.Fatalf("All() = %v, want [web.a, web.b] (stable order by name)", all)
	}
}

// TestReviewOverdue asserts the boundary explicitly (ptone/scion#2217): the
// tab shows "review overdue" starting the day after ReviewBy, not during
// ReviewBy itself.
func TestReviewOverdue(t *testing.T) {
	e := valid("web.reviewed", LayerWeb)
	e.ReviewBy = "2026-06-15"

	tests := []struct {
		name string
		now  time.Time
		want bool
	}{
		{"before ReviewBy", time.Date(2026, 6, 14, 23, 59, 0, 0, time.UTC), false},
		{"during ReviewBy (start of day)", time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC), false},
		{"during ReviewBy (end of day)", time.Date(2026, 6, 15, 23, 59, 59, 0, time.UTC), false},
		{"the day after ReviewBy", time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC), true},
		{"well after ReviewBy", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := e.ReviewOverdue(tt.now); got != tt.want {
				t.Errorf("ReviewOverdue(%v) = %v, want %v", tt.now, got, tt.want)
			}
		})
	}

	if (Experiment{ReviewBy: "not-a-date"}).ReviewOverdue(time.Now()) {
		t.Error("an unparsable ReviewBy must resolve to not-overdue, not panic")
	}
}

// TestReviewOverdue_LocationIndependent asserts that ReviewOverdue gives the
// same answer for the same instant regardless of now's Location. Uses
// time.FixedZone instead of a real IANA zone so it has no tzdata dependency.
func TestReviewOverdue_LocationIndependent(t *testing.T) {
	e := valid("web.reviewed", LayerWeb)
	e.ReviewBy = "2026-06-15"
	boundary := time.Date(2026, 6, 16, 0, 0, 0, 0, time.UTC) // ReviewBy + 1 day, UTC midnight

	farPositive := time.FixedZone("UTC+14", 14*60*60)  // e.g. Pacific/Kiritimati
	farNegative := time.FixedZone("UTC-12", -12*60*60) // e.g. Etc/GMT+12
	locations := []*time.Location{time.UTC, farPositive, farNegative}

	tests := []struct {
		name    string
		instant time.Time
		want    bool
	}{
		{"1s before the boundary", boundary.Add(-time.Second), false},
		{"exactly at the boundary", boundary, true},
		{"1s after the boundary", boundary.Add(time.Second), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, loc := range locations {
				// .In(loc) re-expresses the same instant in a different
				// Location; it does not change what instant tt.instant is.
				now := tt.instant.In(loc)
				if got := e.ReviewOverdue(now); got != tt.want {
					t.Errorf("ReviewOverdue(%v) = %v, want %v (same instant, different Location must not change the answer)", now, got, tt.want)
				}
			}
		})
	}
}

// TestAll_ReturnsIndependentCopies proves that mutating a slice returned by
// All(), or a Layers slice passed into NewRegistry, cannot reach the
// Registry's internal state: the Registry is immutable and shares no
// mutable state with its callers (ptone/scion#2217).
func TestAll_ReturnsIndependentCopies(t *testing.T) {
	layers := []Layer{LayerWeb}
	r, err := NewRegistry([]Experiment{valid("web.a", layers...)}, nil)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	// Mutating the caller's original Layers slice after construction must
	// not affect the stored entry.
	layers[0] = LayerServer
	if e, _ := r.Lookup("web.a"); !e.HasLayer(LayerWeb) || e.HasLayer(LayerServer) {
		t.Fatalf("Lookup after mutating caller's Layers slice: %+v, want unaffected (LayerWeb only)", e)
	}

	// Mutating a slice returned by All() must not affect a later All() call.
	first := r.All()
	first[0].Name = "corrupted"
	second := r.All()
	if second[0].Name != "web.a" {
		t.Fatalf("All() after mutating a previous All() result: got %q, want %q", second[0].Name, "web.a")
	}

	// Mutating the Layers backing array through an All() result must not
	// reach the Registry: a later Lookup must still report LayerWeb only.
	first[0].Layers[0] = LayerServer
	if e, _ := r.Lookup("web.a"); !e.HasLayer(LayerWeb) || e.HasLayer(LayerServer) {
		t.Fatalf("Lookup after mutating All()[0].Layers[0]: %+v, want unaffected (LayerWeb only)", e)
	}

	// Mutating the Layers backing array through a Lookup() result must not
	// reach the Registry either: a later Lookup must still report LayerWeb
	// only.
	looked, _ := r.Lookup("web.a")
	looked.Layers[0] = LayerServer
	if e, _ := r.Lookup("web.a"); !e.HasLayer(LayerWeb) || e.HasLayer(LayerServer) {
		t.Fatalf("Lookup after mutating a previous Lookup()'s Layers[0]: %+v, want unaffected (LayerWeb only)", e)
	}
}

// --- DEFAULT_ON_FLAGS consistency (ptone/scion#2217) ---

var (
	defaultOnFlagsLiteral = regexp.MustCompile(`DEFAULT_ON_FLAGS\s*=\s*new Set\(\[([^\]]*)\]\)`)
	flagStringLiteral     = regexp.MustCompile(`'([^']+)'`)
	// nativeChatAllowlist names are explicitly allowed in DEFAULT_ON_FLAGS even
	// though they are not registered experiments (ptone/scion#2217).
	nativeChatAllowlist = []string{"web.native_chat"}
)

// defaultOnFlagsFromTS extracts the string literals inside the
// DEFAULT_ON_FLAGS Set literal in feature-flags.ts. The regex only sees
// literals, which is why DEFAULT_ON_FLAGS entries must stay string literals
// (not exported constants) in that file.
func defaultOnFlagsFromTS(src string) ([]string, error) {
	m := defaultOnFlagsLiteral.FindStringSubmatch(src)
	if m == nil {
		return nil, fmt.Errorf("DEFAULT_ON_FLAGS literal not found")
	}
	var flags []string
	for _, mm := range flagStringLiteral.FindAllStringSubmatch(m[1], -1) {
		flags = append(flags, mm[1])
	}
	return flags, nil
}

// checkDefaultOnFlagsConsistency reports a diff between the TS
// DEFAULT_ON_FLAGS set and {web-layer experiments with Default=true} ∪
// nativeChatAllowlist.
func checkDefaultOnFlagsConsistency(tsFlags []string, reg *Registry) error {
	want := map[string]bool{}
	for _, name := range nativeChatAllowlist {
		want[name] = true
	}
	for _, e := range reg.All() {
		if e.Default && e.HasLayer(LayerWeb) {
			want[e.Name] = true
		}
	}
	got := map[string]bool{}
	for _, f := range tsFlags {
		got[f] = true
	}

	var missing, extra []string
	for name := range want {
		if !got[name] {
			missing = append(missing, name)
		}
	}
	for name := range got {
		if !want[name] {
			extra = append(extra, name)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return nil
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return fmt.Errorf("DEFAULT_ON_FLAGS drifted from the registry: missing %v, extra %v", missing, extra)
}

func TestDefaultOnFlagsConsistency(t *testing.T) {
	content, err := os.ReadFile("../../web/src/utils/feature-flags.ts")
	if err != nil {
		t.Fatalf("read feature-flags.ts: %v", err)
	}
	tsFlags, err := defaultOnFlagsFromTS(string(content))
	if err != nil {
		t.Fatalf("extract DEFAULT_ON_FLAGS: %v", err)
	}
	if err := checkDefaultOnFlagsConsistency(tsFlags, Default()); err != nil {
		t.Fatal(err)
	}
}

// TestDefaultOnFlagsConsistency_DetectsMissingEntry proves the consistency
// check actually fails when a default-on web experiment is missing from the
// TS set (ptone/scion#2217), without touching the real TS file.
func TestDefaultOnFlagsConsistency_DetectsMissingEntry(t *testing.T) {
	e := valid("web.new_default_on_thing", LayerWeb)
	e.Default = true
	reg, err := NewRegistry([]Experiment{e}, nil)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	tsFlags := append([]string{}, nativeChatAllowlist...) // missing e.Name
	if err := checkDefaultOnFlagsConsistency(tsFlags, reg); err == nil {
		t.Fatal("expected consistency check to fail when a default-on web experiment is missing from DEFAULT_ON_FLAGS")
	}
}

func TestFlatRuntimeBrokersExperiment_Retired(t *testing.T) {
	reg := Default()
	const name = "hub.flat_runtime_brokers"
	if _, ok := reg.Lookup(name); ok {
		t.Fatalf("%s should no longer be in active registry", name)
	}
	if !reg.IsRetired(name) {
		t.Fatalf("%s should be in retired registry", name)
	}
	// Existing hub_settings rows carrying a persisted override for the retired
	// name must resolve safely without erroring.
	if got := reg.Resolve(name, map[string]bool{name: true}, false); got {
		t.Fatalf("Resolve(%q, {true}) = true, want false", name)
	}
	valid, unknown, err := ValidateSeedOverrides(reg, map[string]bool{
		name:               true,
		FlatCloudRunTarget: true,
	})
	if err != nil {
		t.Fatalf("ValidateSeedOverrides with persisted retired key failed: %v", err)
	}
	if len(valid) != 1 || !valid[FlatCloudRunTarget] {
		t.Fatalf("valid = %v, want only %s", valid, FlatCloudRunTarget)
	}
	if len(unknown) != 1 || unknown[0] != name {
		t.Fatalf("unknown = %v, want [%s]", unknown, name)
	}
}

// TestFlatCloudRunTargetExperimentRegistered pins the hub.flat_cloudrun_target
// entry: a server-only alpha experiment that ships off, whose description
// names its GA gate.
func TestFlatCloudRunTargetExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(FlatCloudRunTarget)
	if !ok {
		t.Fatalf("%s is not registered", FlatCloudRunTarget)
	}
	if FlatCloudRunTarget != "hub.flat_cloudrun_target" {
		t.Fatalf("frozen name changed: %q", FlatCloudRunTarget)
	}
	if e.Default {
		t.Fatal("the flat Cloud Run target must default to off")
	}
	if e.Stage != StageAlpha {
		t.Fatalf("must stay alpha until its GA gate is met, got %q", e.Stage)
	}
	if len(e.Layers) != 1 || !e.HasLayer(LayerServer) {
		t.Fatalf("must be a server-only experiment, got %v", e.Layers)
	}
	if !strings.Contains(e.Description, "ptone/scion#7309") {
		t.Fatalf("description must name the GA gate issue: %q", e.Description)
	}
	if e.Title == "" || e.Issue != "ptone/scion#7308" || e.Owner != "runtime-broker" {
		t.Fatalf("incomplete registration: %+v", e)
	}
}

// TestConduitExperimentRegistered pins the hub.conduit entry: a server-only
// alpha experiment, compiled default on (hosted HA defaults it on when HA
// prerequisites are met and off via SetConduitDeploymentDefault when a
// prerequisite is missing), with an accurate description of the paths it
// changes.
func TestConduitExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup("hub.conduit")
	if !ok {
		t.Fatal("hub.conduit is not registered")
	}
	if !e.Default {
		t.Fatal("hub.conduit compiled default must be on")
	}
	if e.Stage != StageAlpha {
		t.Fatalf("must remain alpha, got %q", e.Stage)
	}
	if len(e.Layers) != 1 || !e.HasLayer(LayerServer) {
		t.Fatalf("must be a server-only experiment, got %v", e.Layers)
	}
	if strings.Contains(e.Description, "No existing connection path changes") {
		t.Fatalf("description still carries stale text: %q", e.Description)
	}
	if strings.Contains(e.Description, "in hosted HA it defaults off") {
		t.Fatalf("description still carries stage-1 hosted-HA default-off text: %q", e.Description)
	}
	for _, want := range []string{
		"port proxy",
		"PTY",
		"tunnel",
		"SSH",
		"broker dual-dial",
		"hub.conduit_deliver",
		"hub.exec_schedules",
		"hub.command_requests",
		"hosted HA",
		"HA prerequisites",
		"internal listener",
		"internal TLS",
	} {
		if !strings.Contains(e.Description, want) {
			t.Fatalf("description must mention %q: %q", want, e.Description)
		}
	}
}

// TestConduitDeliverExperimentRegistered pins the hub.conduit_deliver entry:
// a server-only alpha experiment, on by default, that names its dependency
// on hub.conduit.
func TestConduitDeliverExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(ConduitDeliver)
	if !ok {
		t.Fatalf("%s is not registered", ConduitDeliver)
	}
	if ConduitDeliver != "hub.conduit_deliver" {
		t.Fatalf("frozen name changed: %q", ConduitDeliver)
	}
	if !e.Default {
		t.Fatal("hub.conduit_deliver must default to on")
	}
	if e.Stage != StageAlpha {
		t.Fatalf("must be alpha, got %q", e.Stage)
	}
	if len(e.Layers) != 1 || !e.HasLayer(LayerServer) {
		t.Fatalf("must be a server-only experiment, got %v", e.Layers)
	}
	if !strings.Contains(e.Description, "Requires hub.conduit") {
		t.Fatalf("description must name the hub.conduit dependency: %q", e.Description)
	}
	if !strings.Contains(e.Description, "server.broker.conduit_deliver_runtimes") {
		t.Fatalf("description must name server.broker.conduit_deliver_runtimes: %q", e.Description)
	}
	if !strings.Contains(e.Description, "several hubs") {
		t.Fatalf("description must note that brokers connected to several hubs use exec: %q", e.Description)
	}
	if strings.Contains(e.Description, "Docker and Kubernetes agents keep using exec") {
		t.Fatalf("description still carries stale Phase A text: %q", e.Description)
	}
	if _, ok := Default().Lookup("hub.conduit"); !ok {
		t.Fatal("hub.conduit, its dependency, is not registered")
	}
	if e.Title == "" || e.Issue != "ptone/scion#7353" || e.Owner != "conduit" {
		t.Fatalf("incomplete registration: %+v", e)
	}
}

// TestArtifactsExperiments_Retired pins that hub.artifacts and
// hub.artifact_sponsor_review_grant have graduated and are retired.
func TestArtifactsExperiments_Retired(t *testing.T) {
	reg := Default()
	for _, name := range []string{"hub.artifacts", "hub.artifact_sponsor_review_grant"} {
		if _, ok := reg.Lookup(name); ok {
			t.Errorf("%s should no longer be in active registry", name)
		}
		if !reg.IsRetired(name) {
			t.Errorf("%s should be in retired registry", name)
		}
	}
}

// TestAgentDelegation_RegisteredDefaultOn pins hub.agent_delegation as a
// server-layer experiment that ships on by default.
func TestAgentDelegation_RegisteredDefaultOn(t *testing.T) {
	entry, ok := Default().Lookup(AgentDelegation)
	if !ok {
		t.Fatalf("compiled registry entry %q absent", AgentDelegation)
	}
	if entry.Name != "hub.agent_delegation" || !entry.Default || len(entry.Layers) != 1 || entry.Layers[0] != LayerServer || entry.Stage != StageAlpha {
		t.Errorf("agent delegation experiment metadata mismatch: %+v", entry)
	}
}

// TestFederationProjectVisitors_RegisteredDefaultOn pins
// federation.project_visitors as an experiment that ships on by default. It
// gates the web Visitors tab and admin switch and the hub routes, so it needs
// both layers: GET /api/v1/experiments carries only web-layer experiments.
func TestFederationProjectVisitors_RegisteredDefaultOn(t *testing.T) {
	entry, ok := Default().Lookup(FederationProjectVisitors)
	if !ok {
		t.Fatalf("compiled registry entry %q absent", FederationProjectVisitors)
	}
	if entry.Name != "federation.project_visitors" || !entry.Default || entry.Stage != StageAlpha || entry.Issue != "ptone/scion#4603" {
		t.Errorf("project visitors experiment metadata mismatch: %+v", entry)
	}
	if len(entry.Layers) != 2 || !entry.HasLayer(LayerWeb) || !entry.HasLayer(LayerServer) {
		t.Errorf("Layers = %v, want exactly LayerWeb and LayerServer", entry.Layers)
	}
}

// TestTerminalKeyBar_RegisteredDefaultOn pins web.terminal_key_bar
// (ptone/scion#9338): a presentation-only web gate, so it has only the web
// layer, and it ships on.
func TestTerminalKeyBar_RegisteredDefaultOn(t *testing.T) {
	entry, ok := Default().Lookup(TerminalKeyBar)
	if !ok {
		t.Fatalf("compiled registry entry %q absent", TerminalKeyBar)
	}
	if entry.Name != "web.terminal_key_bar" {
		t.Errorf("Name = %q, want web.terminal_key_bar", entry.Name)
	}
	if !entry.Default {
		t.Error("Default = false, want true")
	}
	if len(entry.Layers) != 1 || entry.Layers[0] != LayerWeb {
		t.Errorf("Layers = %v, want exactly LayerWeb", entry.Layers)
	}
	if entry.Stage != StageAlpha || entry.Issue != "ptone/scion#9338" || entry.Owner != "web" || entry.ReviewBy != "2027-02-26" {
		t.Errorf("terminal key bar experiment metadata mismatch: %+v", entry)
	}
}

// TestAttachmentArtifacts_RegisteredDefaultOn pins hub.attachment_artifacts
// (ptone/scion#4595): it gates the hub's attachment upload path and the web
// surfaces of later phases, so it has both layers, and it ships on.
func TestAttachmentArtifacts_RegisteredDefaultOn(t *testing.T) {
	entry, ok := Default().Lookup(AttachmentArtifacts)
	if !ok {
		t.Fatalf("compiled registry entry %q absent", AttachmentArtifacts)
	}
	if entry.Name != "hub.attachment_artifacts" {
		t.Errorf("Name = %q, want hub.attachment_artifacts", entry.Name)
	}
	if !entry.Default {
		t.Error("Default = false, want true")
	}
	if len(entry.Layers) != 2 || !entry.HasLayer(LayerWeb) || !entry.HasLayer(LayerServer) {
		t.Errorf("Layers = %v, want exactly LayerWeb and LayerServer", entry.Layers)
	}
	if entry.Stage != StageAlpha || entry.Issue != "ptone/scion#4594" || entry.Owner != "artifacts" {
		t.Errorf("attachment artifacts experiment metadata mismatch: %+v", entry)
	}
}

// TestDecisions_RegisteredDefaultOn pins web.decisions (ptone/scion#7514,
// ptone/scion#8223): the hub enforces it on sends, routes, history and the
// bell, the web toggles cards, pages and settings, it ships on, and the two
// retired names are in Retired().
func TestDecisions_RegisteredDefaultOn(t *testing.T) {
	reg := Default()
	entry, ok := reg.Lookup(Decisions)
	if !ok {
		t.Fatalf("compiled registry entry %q absent", Decisions)
	}
	if entry.Name != "web.decisions" {
		t.Errorf("Name = %q, want web.decisions", entry.Name)
	}
	if !entry.Default {
		t.Error("Default = false, want true")
	}
	if len(entry.Layers) != 2 || !entry.HasLayer(LayerWeb) || !entry.HasLayer(LayerServer) {
		t.Errorf("Layers = %v, want exactly LayerWeb and LayerServer", entry.Layers)
	}
	if entry.Stage != StageAlpha || entry.Owner != "native-chat" || entry.Issue != "ptone/scion#7514" || entry.ReviewBy != "2027-02-13" {
		t.Errorf("decisions experiment metadata mismatch: %+v", entry)
	}
	for _, retired := range []string{"web.chat_choices", "web.project_decisions"} {
		if _, found := reg.Lookup(retired); found {
			t.Errorf("retired experiment %q still active in Default()", retired)
		}
		if !reg.IsRetired(retired) {
			t.Errorf("retired experiment %q missing from Default().IsRetired", retired)
		}
	}
}

// TestAsyncAgentExperimentsGraduatedRetired pins that hub.async_agent_launch
// and hub.async_agent_start are retired after graduation (ptone/scion#11436).
func TestAsyncAgentExperimentsGraduatedRetired(t *testing.T) {
	reg := Default()
	for _, retired := range []string{"hub.async_agent_launch", "hub.async_agent_start"} {
		if _, ok := reg.Lookup(retired); ok {
			t.Errorf("graduated experiment %q still active in Default()", retired)
		}
		if !reg.IsRetired(retired) {
			t.Errorf("graduated experiment %q missing from Default().IsRetired", retired)
		}
	}
}

// TestVoiceReplyRendererExperiment_Retired pins that hub.voice_reply_renderer
// is retired and consolidated into hub.voice_mode (ptone/scion#12668).
func TestVoiceReplyRendererExperiment_Retired(t *testing.T) {
	reg := Default()
	const name = "hub.voice_reply_renderer"
	if _, ok := reg.Lookup(name); ok {
		t.Errorf("retired experiment %q still active in Default()", name)
	}
	if !reg.IsRetired(name) {
		t.Errorf("retired experiment %q missing from Default().IsRetired", name)
	}
}

// TestVoiceMemoryExperiment_Retired pins that hub.voice_memory is retired and
// consolidated into hub.voice_mode (ptone/scion#12668, ptone/scion#12551).
func TestVoiceMemoryExperiment_Retired(t *testing.T) {
	reg := Default()
	const name = "hub.voice_memory"
	if _, ok := reg.Lookup(name); ok {
		t.Errorf("retired experiment %q still active in Default()", name)
	}
	if !reg.IsRetired(name) {
		t.Errorf("retired experiment %q missing from Default().IsRetired", name)
	}
}

// TestAgentEditHeld_RegisteredDefaultOn pins hub.agent_edit_held
// (ptone/scion#3976): it changes what the hub does with config edits of a
// running agent, so it has LayerServer, and the web UI mirrors it, so it has
// LayerWeb; it ships on.
func TestAgentEditHeld_RegisteredDefaultOn(t *testing.T) {
	entry, ok := Default().Lookup(AgentEditHeld)
	if !ok {
		t.Fatalf("compiled registry entry %q absent", AgentEditHeld)
	}
	if entry.Name != "hub.agent_edit_held" {
		t.Errorf("Name = %q, want hub.agent_edit_held", entry.Name)
	}
	if !entry.Default {
		t.Error("Default = false, want true")
	}
	if len(entry.Layers) != 2 || !entry.HasLayer(LayerWeb) || !entry.HasLayer(LayerServer) {
		t.Errorf("Layers = %v, want exactly LayerWeb and LayerServer", entry.Layers)
	}
	if entry.Stage != StageAlpha || entry.Issue != "ptone/scion#3952" {
		t.Errorf("held edits experiment metadata mismatch: %+v", entry)
	}
	if !strings.Contains(entry.Description, "secrets") || !strings.Contains(entry.Description, "all but secrets") {
		t.Errorf("description must state that secrets edits stay pending even when the Runtime Broker re-renders at start (changedFields): %q", entry.Description)
	}
}

// TestSecretRotationExperimentRegistered pins server.secret_rotation
// (ptone/scion#1530): it gates hub startup with a keyring file only, so it
// is server-layer only, and it ships on.
func TestSecretRotationExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(SecretRotation)
	if !ok {
		t.Fatalf("%s is not registered", SecretRotation)
	}
	if SecretRotation != "server.secret_rotation" {
		t.Fatalf("frozen name changed: %q", SecretRotation)
	}
	if !e.Default {
		t.Fatal("secret rotation must default to on")
	}
	if !e.HasLayer(LayerServer) || e.HasLayer(LayerWeb) {
		t.Fatalf("must be a server-layer (only) experiment, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#1530" || e.Stage != StageAlpha {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestLifecycleEventsExperimentRegistered pins hub.lifecycle_events (WP1
// slice 2): it gates hub behaviour only, so it is server-layer only, and
// it ships off.
func TestLifecycleEventsExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(LifecycleEvents)
	if !ok {
		t.Fatalf("%s is not registered", LifecycleEvents)
	}
	if LifecycleEvents != "hub.lifecycle_events" {
		t.Fatalf("frozen name changed: %q", LifecycleEvents)
	}
	if e.Default {
		t.Fatal("lifecycle events must default to off")
	}
	if !e.HasLayer(LayerServer) || e.HasLayer(LayerWeb) {
		t.Fatalf("must be a server-layer (only) experiment, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#5900" || e.Stage != StageAlpha || e.Owner != "telemetry" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestImageTagVersionDefaultExperimentRegistered pins
// hub.image_tag_version_default (ptone/scion#6625): server-layer only, and
// it ships on, so a release build pulls its own version's images.
func TestImageTagVersionDefaultExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(ImageTagVersionDefault)
	if !ok {
		t.Fatalf("%s is not registered", ImageTagVersionDefault)
	}
	if ImageTagVersionDefault != "hub.image_tag_version_default" {
		t.Fatalf("frozen name changed: %q", ImageTagVersionDefault)
	}
	if !e.Default {
		t.Fatal("the image tag version default must default to on")
	}
	if !e.HasLayer(LayerServer) || e.HasLayer(LayerWeb) {
		t.Fatalf("must be a server-layer (only) experiment, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#6625" || e.Stage != StageAlpha || e.Owner != "hub" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestImageTagSettingExperimentRegistered pins hub.image_tag_setting
// (ptone/scion#6625): the hub decides whether image_tag applies, so it is
// server-layer only, and it ships on.
func TestImageTagSettingExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(ImageTagSetting)
	if !ok {
		t.Fatalf("%s is not registered", ImageTagSetting)
	}
	if ImageTagSetting != "hub.image_tag_setting" {
		t.Fatalf("frozen name changed: %q", ImageTagSetting)
	}
	if !e.Default {
		t.Fatal("the image tag setting must default to on")
	}
	if !e.HasLayer(LayerServer) || e.HasLayer(LayerWeb) {
		t.Fatalf("must be a server-layer (only) experiment, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#6625" || e.Stage != StageAlpha || e.Owner != "hub" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestImageDigestPinningExperimentRegistered pins hub.image_digest_pinning
// (ptone/scion#6858 Phase 4): server-layer only, alpha, and off by default.
func TestImageDigestPinningExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(ImageDigestPinning)
	if !ok {
		t.Fatalf("%s is not registered", ImageDigestPinning)
	}
	if ImageDigestPinning != "hub.image_digest_pinning" {
		t.Fatalf("frozen name changed: %q", ImageDigestPinning)
	}
	if e.Default {
		t.Fatal("hub.image_digest_pinning must default to off")
	}
	if !e.HasLayer(LayerServer) || e.HasLayer(LayerWeb) {
		t.Fatalf("must be a server-layer (only) experiment, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#6858" || e.Stage != StageAlpha || e.Owner != "hub" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestReincarnateHarnessSwitchExperimentRegistered pins
// hub.reincarnate_harness_switch (ptone/scion#7757): the hub handler is the
// only gate, so it is server-layer only, and it ships on.
func TestReincarnateHarnessSwitchExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(ReincarnateHarnessSwitch)
	if !ok {
		t.Fatalf("%s is not registered", ReincarnateHarnessSwitch)
	}
	if ReincarnateHarnessSwitch != "hub.reincarnate_harness_switch" {
		t.Fatalf("frozen name changed: %q", ReincarnateHarnessSwitch)
	}
	if !e.Default {
		t.Fatal("the reincarnate harness switch must default to on")
	}
	if !e.HasLayer(LayerServer) || e.HasLayer(LayerWeb) {
		t.Fatalf("must be a server-layer (only) experiment, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#7757" || e.Stage != StageAlpha {
		t.Fatalf("unexpected registration: %+v", e)
	}
	if strings.Contains(e.Description, "docker, podman") {
		t.Fatalf("Description still hard-codes the Phase 1 local runtime list: %q", e.Description)
	}
	if !strings.Contains(e.Description, "Runtime Broker advertises") {
		t.Fatalf("Description should refer to the runtimes the Runtime Broker advertises: %q", e.Description)
	}
}

// TestExecSchedulesExperimentRegistered pins the hub.exec_schedules entry
// (design D8): an alpha experiment, off by default, with both server and web
// layers (so GET /api/v1/experiments carries it to the web authoring gate),
// that names its dependency on hub.conduit and covers one-shot and recurring
// exec schedules.
func TestExecSchedulesExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(ExecSchedules)
	if !ok {
		t.Fatalf("%s is not registered", ExecSchedules)
	}
	if ExecSchedules != "hub.exec_schedules" {
		t.Fatalf("frozen name changed: %q", ExecSchedules)
	}
	if !e.Default {
		t.Fatal("hub.exec_schedules must default to on")
	}
	if e.Stage != StageAlpha {
		t.Fatalf("must be alpha, got %q", e.Stage)
	}
	if len(e.Layers) != 2 || !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must gate both server and web layers, got %v", e.Layers)
	}
	if !strings.Contains(e.Description, "Requires hub.conduit") {
		t.Fatalf("description must name the hub.conduit dependency: %q", e.Description)
	}
	if strings.Contains(e.Description, "One-shot exec events only") {
		t.Fatalf("description must cover one-shot and recurring exec, got: %q", e.Description)
	}
}

// TestCommandRequestsExperimentRegistered pins the hub.command_requests entry
// (ptone/scion#9278, design §7): alpha, off by default, server and web layers,
// owned by @ptone, review by 2027-03-31, documenting its dependencies on
// hub.exec_containers and hub.conduit.
func TestCommandRequestsExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(CommandRequests)
	if !ok {
		t.Fatalf("%s is not registered", CommandRequests)
	}
	if CommandRequests != "hub.command_requests" {
		t.Fatalf("frozen name changed: %q", CommandRequests)
	}
	if e.Default {
		t.Fatal("hub.command_requests must default to off")
	}
	if e.Stage != StageAlpha {
		t.Fatalf("must be alpha, got %q", e.Stage)
	}
	if len(e.Layers) != 2 || !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must gate both server and web layers, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#9278" {
		t.Fatalf("issue = %q, want ptone/scion#9278", e.Issue)
	}
	if e.Owner != "@ptone" {
		t.Fatalf("owner = %q, want @ptone", e.Owner)
	}
	if e.ReviewBy != "2027-03-31" {
		t.Fatalf("review_by = %q, want 2027-03-31", e.ReviewBy)
	}
	if !strings.Contains(e.Description, "hub.exec_containers") || !strings.Contains(e.Description, "hub.conduit") {
		t.Fatalf("description must name hub.exec_containers and hub.conduit dependencies: %q", e.Description)
	}
}

// TestSystemOneExperimentRegistered pins hub.system_one (ptone/scion#8044):
// server+web layers and ships on by default.
func TestSystemOneExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(SystemOne)
	if !ok {
		t.Fatalf("%s is not registered", SystemOne)
	}
	if SystemOne != "hub.system_one" {
		t.Fatalf("frozen name changed: %q", SystemOne)
	}
	if !e.Default {
		t.Fatal("hub.system_one must default to on")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#8044" || e.Stage != StageAlpha || e.Owner != "system-one" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestSystemOneEvaluateExperimentRegistered pins hub.system_one_evaluate
// (ptone/scion#10138): server-only layer, alpha, default off, requiring
// hub.system_one.
func TestSystemOneEvaluateExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(SystemOneEvaluate)
	if !ok {
		t.Fatalf("%s is not registered", SystemOneEvaluate)
	}
	if SystemOneEvaluate != "hub.system_one_evaluate" {
		t.Fatalf("frozen name changed: %q", SystemOneEvaluate)
	}
	if e.Default {
		t.Fatal("hub.system_one_evaluate must default to off")
	}
	if !e.HasLayer(LayerServer) || e.HasLayer(LayerWeb) {
		t.Fatalf("must have only LayerServer, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#10138" || e.Stage != StageAlpha || e.Owner != "system-one" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestGitHubTriggersExperimentRegistered pins hub.github_triggers
// (ptone/scion#836, Stage 3 §8.2): server+web layers, alpha, default off,
// naming its requirement on hub.triggers.
func TestGitHubTriggersExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(GitHubTriggers)
	if !ok {
		t.Fatalf("%s is not registered", GitHubTriggers)
	}
	if GitHubTriggers != "hub.github_triggers" {
		t.Fatalf("frozen name changed: %q", GitHubTriggers)
	}
	if e.Default {
		t.Fatal("hub.github_triggers must default to off")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Title != "GitHub App events as triggers" || e.Issue != "ptone/scion#836" || e.Stage != StageAlpha || e.Owner != "triggers" || e.ReviewBy != "2027-05-31" {
		t.Fatalf("unexpected registration: %+v", e)
	}
	if !strings.Contains(e.Description, "hub.triggers") {
		t.Fatalf("description must name the requirement on hub.triggers: %q", e.Description)
	}
}

// TestJiraIntegrationExperimentRegistered pins hub.jira_integration
// (ptone/scion#10054): server+web layers, alpha, default off.
func TestJiraIntegrationExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(JiraIntegration)
	if !ok {
		t.Fatalf("%s is not registered", JiraIntegration)
	}
	if JiraIntegration != "hub.jira_integration" {
		t.Fatalf("frozen name changed: %q", JiraIntegration)
	}
	if e.Default {
		t.Fatal("hub.jira_integration must default to off")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Title != "Jira Cloud integration" || e.Issue != "ptone/scion#10054" || e.Stage != StageAlpha || e.Owner != "integrations" || e.ReviewBy != "2027-05-31" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestJiraTriggersExperimentRegistered pins hub.jira_triggers
// (ptone/scion#10055): server+web layers, alpha, default off, names hub.triggers
// and hub.jira_integration requirements.
func TestJiraTriggersExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(JiraTriggers)
	if !ok {
		t.Fatalf("%s is not registered", JiraTriggers)
	}
	if JiraTriggers != "hub.jira_triggers" {
		t.Fatalf("frozen name changed: %q", JiraTriggers)
	}
	if e.Default {
		t.Fatal("hub.jira_triggers must default to off")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Title != "Jira Cloud events as triggers" || e.Issue != "ptone/scion#10055" || e.Stage != StageAlpha || e.Owner != "integrations" || e.ReviewBy != "2027-05-31" {
		t.Fatalf("unexpected registration: %+v", e)
	}
	if !strings.Contains(e.Description, "hub.triggers") || !strings.Contains(e.Description, "hub.jira_integration") {
		t.Fatalf("description must name requirements on hub.triggers and hub.jira_integration: %q", e.Description)
	}
}

// TestSCIMProvisioningExperimentRegistered pins hub.scim_provisioning
// (GoogleCloudPlatform/scion#6159): server+web layers, alpha, default off.
func TestSCIMProvisioningExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(SCIMProvisioning)
	if !ok {
		t.Fatalf("%s is not registered", SCIMProvisioning)
	}
	if SCIMProvisioning != "hub.scim_provisioning" {
		t.Fatalf("frozen name changed: %q", SCIMProvisioning)
	}
	if e.Default {
		t.Fatal("hub.scim_provisioning must default to off")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Title != "SCIM 2.0 provisioning" || e.Issue != "GoogleCloudPlatform/scion#6159" || e.Stage != StageAlpha || e.Owner != "identity" || e.ReviewBy != "2027-06-01" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestTriggersExperimentRegistered pins hub.triggers (ptone/scion#7961):
// default-off alpha experiment gating both server routes/workers and web UI.
func TestTriggersExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(Triggers)
	if !ok {
		t.Fatalf("%s is not registered", Triggers)
	}
	if Triggers != "hub.triggers" {
		t.Fatalf("frozen name changed: %q", Triggers)
	}
	if e.Default {
		t.Fatal("hub.triggers must default to off")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#7961" || e.Stage != StageAlpha || e.Owner != "triggers" || e.ReviewBy != "2027-05-31" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestTriggerAutoPauseExperimentRegistered pins hub.trigger_auto_pause (ptone/scion#8587):
// server-layer only, alpha, default off, and names its requirement on hub.triggers.
func TestTriggerAutoPauseExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(TriggerAutoPause)
	if !ok {
		t.Fatalf("%s is not registered", TriggerAutoPause)
	}
	if e.Default {
		t.Fatalf("%s must default to off", TriggerAutoPause)
	}
	if len(e.Layers) != 1 || e.Layers[0] != LayerServer {
		t.Fatalf("%s must be server-layer only, got %v", TriggerAutoPause, e.Layers)
	}
	if !strings.Contains(e.Description, "hub.triggers") {
		t.Fatalf("description must name hub.triggers: %q", e.Description)
	}
	const wantSentence = "Per-event refusals (bot sender, stale replay) and Hub-reaped fires do not count."
	if !strings.Contains(e.Description, wantSentence) {
		t.Fatalf("%s description missing %q; got %q", TriggerAutoPause, wantSentence, e.Description)
	}
}

// TestTriggerFireReclaimExperimentRegistered pins hub.trigger_fire_reclaim (ptone/scion#10607):
// server-layer only, alpha, default off, and names its requirement on hub.triggers.
func TestTriggerFireReclaimExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup("hub.trigger_fire_reclaim")
	if !ok {
		t.Fatal("hub.trigger_fire_reclaim is not registered")
	}
	if e.Default {
		t.Fatal("hub.trigger_fire_reclaim must default to off")
	}
	if len(e.Layers) != 1 || e.Layers[0] != LayerServer {
		t.Fatalf("hub.trigger_fire_reclaim must be server-layer only, got %v", e.Layers)
	}
	if !strings.Contains(e.Description, "hub.triggers") {
		t.Fatalf("description must name hub.triggers: %q", e.Description)
	}
}

// TestTriggerNoMatchTraceExperimentRegistered pins hub.trigger_no_match_trace
// (ptone/scion#9780): server-layer only, alpha, default off, and requires hub.triggers.
func TestTriggerNoMatchTraceExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(TriggerNoMatchTrace)
	if !ok {
		t.Fatalf("%s is not registered", TriggerNoMatchTrace)
	}
	if e.Default {
		t.Fatalf("%s must default to off", TriggerNoMatchTrace)
	}
	if e.Stage != StageAlpha {
		t.Fatalf("%s must be alpha, got %q", TriggerNoMatchTrace, e.Stage)
	}
	if len(e.Layers) != 1 || e.Layers[0] != LayerServer {
		t.Fatalf("%s must be server-layer only, got %v", TriggerNoMatchTrace, e.Layers)
	}
	if !strings.Contains(e.Description, "hub.triggers") {
		t.Fatalf("description must name hub.triggers: %q", e.Description)
	}
}

// TestMessagePoliciesExperimentRegistered pins hub.message_policies
// (ptone/scion#8047): server+web layers and ships off by default.
func TestMessagePoliciesExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(MessagePolicies)
	if !ok {
		t.Fatalf("%s is not registered", MessagePolicies)
	}
	if MessagePolicies != "hub.message_policies" {
		t.Fatalf("frozen name changed: %q", MessagePolicies)
	}
	if e.Default {
		t.Fatal("hub.message_policies must default to off")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#8047" || e.Stage != StageAlpha || e.Owner != "system-one" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestEffectivePermissionsExperimentRegistered pins hub.effective_permissions
// (ptone/scion#8439, D6): server+web layers, alpha, default on, owned by authz.
func TestEffectivePermissionsExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(EffectivePermissions)
	if !ok {
		t.Fatalf("%s is not registered", EffectivePermissions)
	}
	if EffectivePermissions != "hub.effective_permissions" {
		t.Fatalf("frozen name changed: %q", EffectivePermissions)
	}
	if !e.Default {
		t.Fatal("hub.effective_permissions must default to on")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#8439" || e.Stage != StageAlpha || e.Owner != "authz" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestCustomDefaultUserRoleExperimentRegistered pins hub.custom_default_user_role
// (ptone/scion#8288): server+web layers, alpha, default off, owned by auth.
func TestCustomDefaultUserRoleExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(CustomDefaultUserRole)
	if !ok {
		t.Fatalf("%s is not registered", CustomDefaultUserRole)
	}
	if CustomDefaultUserRole != "hub.custom_default_user_role" {
		t.Fatalf("frozen name changed: %q", CustomDefaultUserRole)
	}
	if e.Default {
		t.Fatal("hub.custom_default_user_role must default to off")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#8288" || e.Stage != StageAlpha || e.Owner != "auth" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestAgentSecretsExperimentRegistered pins hub.agent_secrets
// (ptone/scion#8742): server+web layers, alpha, default on, owned by auth.
func TestAgentSecretsExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(AgentSecrets)
	if !ok {
		t.Fatalf("%s is not registered", AgentSecrets)
	}
	if AgentSecrets != "hub.agent_secrets" {
		t.Fatalf("frozen name changed: %q", AgentSecrets)
	}
	if !e.Default {
		t.Fatal("hub.agent_secrets must default to on")
	}
	if !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must have both LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#8742" || e.Stage != StageAlpha || e.Owner != "auth" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestTemplateDriftWarningExperimentRegistered pins hub.template_drift_warning
// (ptone/scion#8495): server-only layer, alpha, default on, owned by templates.
func TestTemplateDriftWarningExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(TemplateDriftWarning)
	if !ok {
		t.Fatalf("%s is not registered", TemplateDriftWarning)
	}
	if TemplateDriftWarning != "hub.template_drift_warning" {
		t.Fatalf("frozen name changed: %q", TemplateDriftWarning)
	}
	if !e.Default {
		t.Fatal("hub.template_drift_warning must default to on")
	}
	if len(e.Layers) != 1 || !e.HasLayer(LayerServer) {
		t.Fatalf("must be a server-only experiment, got %v", e.Layers)
	}
	if e.Issue != "ptone/scion#8495" || e.Stage != StageAlpha || e.Owner != "templates" {
		t.Fatalf("unexpected registration: %+v", e)
	}
}

// TestTokenomicsExperimentsRegistered pins the three tokenomics experiments
// (ptone/scion#9141, ptone/scion#9230): server+web layers, alpha, default off,
// owned by tokenomics.
func TestTokenomicsExperimentsRegistered(t *testing.T) {
	tests := []struct {
		constant string
		wantName string
	}{
		{TokenomicsUsageLedger, "tokenomics.usage_ledger"},
		{TokenomicsTokenBudgets, "tokenomics.token_budgets"},
		{TokenomicsTrajectoryCapture, "tokenomics.trajectory_capture"},
	}
	for _, tt := range tests {
		t.Run(tt.wantName, func(t *testing.T) {
			if tt.constant != tt.wantName {
				t.Fatalf("frozen name changed: got %q, want %q", tt.constant, tt.wantName)
			}
			e, ok := Default().Lookup(tt.constant)
			if !ok {
				t.Fatalf("%s is not registered", tt.constant)
			}
			if e.Default {
				t.Fatalf("%s must default to off", tt.constant)
			}
			if len(e.Layers) != 2 || !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
				t.Fatalf("%s must have both LayerServer and LayerWeb, got %v", tt.constant, e.Layers)
			}
			if e.Stage != StageAlpha || e.Issue != "ptone/scion#9141" || e.Owner != "tokenomics" {
				t.Fatalf("unexpected registration for %s: %+v", tt.constant, e)
			}
		})
	}
}

// TestTokenomicsAnalyticsExportExperimentRegistered pins tokenomics.analytics_export
// (ptone/scion#9262): server-only, alpha, default off, owned by tokenomics.
func TestTokenomicsAnalyticsExportExperimentRegistered(t *testing.T) {
	if TokenomicsAnalyticsExport != "tokenomics.analytics_export" {
		t.Fatalf("frozen name changed: got %q, want %q", TokenomicsAnalyticsExport, "tokenomics.analytics_export")
	}
	e, ok := Default().Lookup(TokenomicsAnalyticsExport)
	if !ok {
		t.Fatalf("%s is not registered", TokenomicsAnalyticsExport)
	}
	if e.Default {
		t.Fatalf("%s must default to off", TokenomicsAnalyticsExport)
	}
	if len(e.Layers) != 1 || !e.HasLayer(LayerServer) {
		t.Fatalf("%s must be server-only, got %v", TokenomicsAnalyticsExport, e.Layers)
	}
	if e.Stage != StageAlpha || e.Issue != "ptone/scion#9262" || e.Owner != "tokenomics" {
		t.Fatalf("unexpected registration for %s: %+v", TokenomicsAnalyticsExport, e)
	}
}

// TestTokenomicsCloudLoggingUsageForwarderExperimentRegistered pins
// tokenomics.cloud_logging_usage_forwarder (ptone/scion#9262): server-only,
// alpha, default off, owned by tokenomics.
func TestTokenomicsCloudLoggingUsageForwarderExperimentRegistered(t *testing.T) {
	if TokenomicsCloudLoggingUsageForwarder != "tokenomics.cloud_logging_usage_forwarder" {
		t.Fatalf("frozen name changed: got %q, want %q", TokenomicsCloudLoggingUsageForwarder, "tokenomics.cloud_logging_usage_forwarder")
	}
	e, ok := Default().Lookup(TokenomicsCloudLoggingUsageForwarder)
	if !ok {
		t.Fatalf("%s is not registered", TokenomicsCloudLoggingUsageForwarder)
	}
	if e.Default {
		t.Fatalf("%s must default to off", TokenomicsCloudLoggingUsageForwarder)
	}
	if len(e.Layers) != 1 || !e.HasLayer(LayerServer) {
		t.Fatalf("%s must be server-only, got %v", TokenomicsCloudLoggingUsageForwarder, e.Layers)
	}
	if e.Stage != StageAlpha || e.Issue != "ptone/scion#9262" || e.Owner != "tokenomics" {
		t.Fatalf("unexpected registration for %s: %+v", TokenomicsCloudLoggingUsageForwarder, e)
	}
}

// TestTokenomicsPricingExperimentRegistered pins tokenomics.pricing
// (ptone/scion#9266): server+web layers, alpha, default off, owned by tokenomics.
func TestTokenomicsPricingExperimentRegistered(t *testing.T) {
	if TokenomicsPricing != "tokenomics.pricing" {
		t.Fatalf("frozen name changed: got %q, want %q", TokenomicsPricing, "tokenomics.pricing")
	}
	e, ok := Default().Lookup(TokenomicsPricing)
	if !ok {
		t.Fatalf("%s is not registered", TokenomicsPricing)
	}
	if e.Default {
		t.Fatalf("%s must default to off", TokenomicsPricing)
	}
	if len(e.Layers) != 2 || !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("%s must have both LayerServer and LayerWeb, got %v", TokenomicsPricing, e.Layers)
	}
	if e.Stage != StageAlpha || e.Issue != "ptone/scion#9266" || e.Owner != "tokenomics" {
		t.Fatalf("unexpected registration for %s: %+v", TokenomicsPricing, e)
	}
}

// TestTokenomicsOperationalQuotasExperimentRegistered pins
// tokenomics.operational_quotas (ptone/scion#13114): server+web layers, alpha,
// default off, owned by tokenomics.
func TestTokenomicsOperationalQuotasExperimentRegistered(t *testing.T) {
	if TokenomicsOperationalQuotas != "tokenomics.operational_quotas" {
		t.Fatalf("frozen name changed: got %q, want %q", TokenomicsOperationalQuotas, "tokenomics.operational_quotas")
	}
	e, ok := Default().Lookup(TokenomicsOperationalQuotas)
	if !ok {
		t.Fatalf("%s is not registered", TokenomicsOperationalQuotas)
	}
	if e.Default {
		t.Fatalf("%s must default to off", TokenomicsOperationalQuotas)
	}
	if len(e.Layers) != 2 || !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("%s must have both LayerServer and LayerWeb, got %v", TokenomicsOperationalQuotas, e.Layers)
	}
	if e.Stage != StageAlpha || e.Issue != "ptone/scion#13114" || e.Owner != "tokenomics" {
		t.Fatalf("unexpected registration for %s: %+v", TokenomicsOperationalQuotas, e)
	}
}
