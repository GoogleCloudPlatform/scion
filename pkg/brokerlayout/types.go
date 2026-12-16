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

// Package brokerlayout audits and repairs Runtime Broker on-disk layout state
// under <globalDir>: private-state directory permissions (ptone/scion#11152)
// and retired regular-file .scion project markers (ptone/scion#11151).
//
// It intentionally does not import pkg/hub or pkg/store so preflight, doctor,
// and the Runtime Broker can share one scanner.
package brokerlayout

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
)

// FindingKind identifies the category of a layout finding.
type FindingKind string

const (
	KindRetiredMarker    FindingKind = "retired_marker"
	KindPrivateStateMode FindingKind = "private_state_mode"
	KindBareRootDebris   FindingKind = "bare_root_debris"
)

// Disposition describes how a finding is handled.
type Disposition string

const (
	// Repairable means Apply can fix the finding when broker.layout_repair is on.
	Repairable Disposition = "repairable"
	// Unrepairable means operator action is required before affected launches proceed.
	Unrepairable Disposition = "unrepairable"
	// Advisory is informational only and never blocks or triggers mutation.
	Advisory Disposition = "advisory"
)

// Fixed finding reason codes.
const (
	// Private-state permission reasons (§4.2, §4.4).
	ReasonNotDirectory        = "not_directory"
	ReasonForeignOwner        = "foreign_owner"
	ReasonUnreadable          = "unreadable"
	ReasonWorldWritable       = "world_writable"
	ReasonGroupWritableUPG    = "group_writable_upg"
	ReasonGroupWritableShared = "group_writable_shared"
	ReasonChangedDuringRepair = "changed_during_repair"
	ReasonRepairFailed        = "repair_failed"

	// Retired-marker reasons (§5.1, §5.2).
	ReasonMarkerSymlink      = "marker_symlink"
	ReasonMarkerType         = "marker_type"
	ReasonMarkerUnparseable  = "marker_unparseable"
	ReasonMarkerInvalidID    = "marker_invalid_id"
	ReasonMarkerSlugMismatch = "marker_slug_mismatch"
	ReasonMarkerNoncanonical = "marker_noncanonical"
	ReasonMarkerOrphan       = "marker_orphan"
	ReasonRecordConflict     = "record_conflict"
	ReasonMarkerRedundant    = "marker_redundant"
	ReasonMarkerMigratable   = "marker_migratable"
	ReasonMarkerChanged      = "marker_changed"

	// Advisory debris reason (§7.3).
	ReasonBareRootDebris = "bare_root_debris"
)

// Scope identifies whether a finding affects the whole broker host, a single
// hub-managed project, or a single global-project agent.
type Scope struct {
	Slug  string
	Agent string
}

// ScopeHost is the host-wide scope (affects every launch on this broker).
var ScopeHost = Scope{}

// ScopeProject returns a project-scoped Scope for slug.
func ScopeProject(slug string) Scope {
	return Scope{Slug: slug}
}

// ScopeAgent returns an agent-scoped Scope for a global-project agent.
func ScopeAgent(name string) Scope {
	return Scope{Agent: name}
}

// IsHost reports whether s is host-wide.
func (s Scope) IsHost() bool {
	return s.Slug == "" && s.Agent == ""
}

// String returns a human-readable scope label.
func (s Scope) String() string {
	if s.Slug != "" {
		return "project:" + s.Slug
	}
	if s.Agent != "" {
		return "agent:" + s.Agent
	}
	return "host"
}

// Finding represents one classified on-disk layout observation.
type Finding struct {
	Kind        FindingKind
	Disposition Disposition
	Reason      string
	Path        string // Host path; log locally, never send to the hub in launch errors.
	Root        string // Relative root under <globalDir>, e.g. ".", "project-configs", "projects".
	Scope       Scope
	Remediation string

	// Internal fields captured during Scan and re-verified by Apply.
	uid           uint32
	gid           uint32
	mode          uint32
	projectID     string
	projectSlug   string
	markerDirName string
	markerBytes   []byte
}

// LogAttrs returns structured slog attributes for local broker logging.
func (f Finding) LogAttrs() []any {
	attrs := []any{
		slog.String("kind", string(f.Kind)),
		slog.String("disposition", string(f.Disposition)),
		slog.String("reason", f.Reason),
		slog.String("scope", f.Scope.String()),
		slog.String("root", f.Root),
		slog.String("path", f.Path),
	}
	if f.Remediation != "" {
		attrs = append(attrs, slog.String("remediation", f.Remediation))
	}
	return attrs
}

// Report holds the findings from a Scan or ScanScope call.
type Report struct {
	Findings []Finding
}

// RepairableMarkerDir returns the external directory name verified during
// the scan for this exact marker and project. The shortened ID in the
// directory name alone cannot establish which project owns the settings.
func (r *Report) RepairableMarkerDir(markerPath, projectID string) (string, bool) {
	for _, f := range r.Repairable() {
		if f.Kind == KindRetiredMarker && f.Path == markerPath && f.projectID == projectID && f.markerDirName != "" {
			return f.markerDirName, true
		}
	}
	return "", false
}

// HasRepairable reports whether any finding is Repairable.
func (r *Report) HasRepairable() bool {
	if r == nil {
		return false
	}
	for _, f := range r.Findings {
		if f.Disposition == Repairable {
			return true
		}
	}
	return false
}

// HasUnrepairable reports whether any finding is Unrepairable.
func (r *Report) HasUnrepairable() bool {
	if r == nil {
		return false
	}
	for _, f := range r.Findings {
		if f.Disposition == Unrepairable {
			return true
		}
	}
	return false
}

// HasUnrepairableHost reports whether any host-wide finding is Unrepairable.
func (r *Report) HasUnrepairableHost() bool {
	if r == nil {
		return false
	}
	for _, f := range r.Findings {
		if f.Disposition == Unrepairable && f.Scope.IsHost() {
			return true
		}
	}
	return false
}

// Repairable returns all Repairable findings.
func (r *Report) Repairable() []Finding {
	if r == nil {
		return nil
	}
	var out []Finding
	for _, f := range r.Findings {
		if f.Disposition == Repairable {
			out = append(out, f)
		}
	}
	return out
}

// UnrepairableHost returns all host-wide Unrepairable findings.
func (r *Report) UnrepairableHost() []Finding {
	if r == nil {
		return nil
	}
	var out []Finding
	for _, f := range r.Findings {
		if f.Disposition == Unrepairable && f.Scope.IsHost() {
			out = append(out, f)
		}
	}
	return out
}

// UnrepairableProject returns all project-scoped Unrepairable findings.
// If slug is non-empty, only findings for that slug are returned.
func (r *Report) UnrepairableProject(slug string) []Finding {
	if r == nil {
		return nil
	}
	var out []Finding
	for _, f := range r.Findings {
		if f.Disposition != Unrepairable || f.Scope.IsHost() {
			continue
		}
		if slug == "" || f.Scope.Slug == slug {
			out = append(out, f)
		}
	}
	return out
}

// UnrepairableForLaunch returns Unrepairable findings that block a launch for
// projectSlug/agentName: all host-wide findings, any findings scoped to
// projectSlug (for named-project launches), and any ScopeAgent findings for
// agentName (or all ScopeAgent findings when agentName is empty) on
// global-project launches (projectSlug == "").
func (r *Report) UnrepairableForLaunch(projectSlug, agentName string) []Finding {
	if r == nil {
		return nil
	}
	var out []Finding
	for _, f := range r.Findings {
		if f.Disposition != Unrepairable {
			continue
		}
		if findingMatchesLaunch(f.Scope, projectSlug, agentName) {
			out = append(out, f)
		}
	}
	return out
}

// RepairableForLaunch returns Repairable findings that affect a launch for
// projectSlug/agentName: all host-wide findings, any findings scoped to
// projectSlug (for named-project launches), and any ScopeAgent findings for
// agentName (or all ScopeAgent findings when agentName is empty) on
// global-project launches (projectSlug == "").
func (r *Report) RepairableForLaunch(projectSlug, agentName string) []Finding {
	if r == nil {
		return nil
	}
	var out []Finding
	for _, f := range r.Findings {
		if f.Disposition != Repairable {
			continue
		}
		if findingMatchesLaunch(f.Scope, projectSlug, agentName) {
			out = append(out, f)
		}
	}
	return out
}

func findingMatchesLaunch(scope Scope, projectSlug, agentName string) bool {
	if scope.IsHost() {
		return true
	}
	if projectSlug != "" {
		return scope.Slug == projectSlug
	}
	return scope.Agent != "" && (agentName == "" || scope.Agent == agentName)
}

// HealthSummary returns a path-free /healthz component value for the layout
// check: "ok" when no host-wide unrepairable findings exist, or
// "degraded: <reason>=<count>, ..." sorted by reason code.
func (r *Report) HealthSummary() string {
	host := r.UnrepairableHost()
	if len(host) == 0 {
		return "ok"
	}
	counts := make(map[string]int)
	for _, f := range host {
		counts[f.Reason]++
	}
	reasons := make([]string, 0, len(counts))
	for reason := range counts {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	parts := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		parts = append(parts, fmt.Sprintf("%s=%d", reason, counts[reason]))
	}
	return "degraded: " + strings.Join(parts, ", ")
}

// ModeRepairLogName is the durable 0600 JSONL audit log written under
// <globalDir> immediately before Apply tightens any private-state directory
// mode (g-w), so operators can inspect or manually reverse mode changes.
const ModeRepairLogName = "layout-repair-modes.jsonl"

// ModeRepairRecord is one JSONL entry in <globalDir>/layout-repair-modes.jsonl.
type ModeRepairRecord struct {
	Timestamp string `json:"timestamp"`
	Path      string `json:"path"`
	OldMode   string `json:"old_mode"`
	NewMode   string `json:"new_mode"`
}

// MigratedProject identifies a project whose retired .scion marker was
// migrated to broker-workspaces/<Slug> and removed by Apply.
type MigratedProject struct {
	Slug      string
	ProjectID string
}

// ApplyResult summarizes mutations and any findings that became unrepairable
// during Apply.
type ApplyResult struct {
	DirsTightened    int
	MarkersMigrated  int
	MigratedProjects []MigratedProject
	Unrepairable     []Finding
}

// privateStateRootSpec describes one audited private-state root under
// <globalDir>, re-derived from all PolicyPrivateState call sites in Phase 0
// (ptone/scion#11164).
//
// Pruning invariant: the scanner NEVER descends into agent "home", "workspace",
// "worktrees", or individual shared-dir host paths ("shared-dirs/*").
type privateStateRootSpec struct {
	// Root is the path relative to <globalDir> ("." for <globalDir> itself).
	Root string
	// MaxDepth is the max depth hint used in operator remediation commands.
	MaxDepth int
}

// privateStateRoots is the single source of truth for the audited
// private-state roots under <globalDir> (phase0-audit-11164.md §2.2).
var privateStateRoots = []privateStateRootSpec{
	{Root: ".", MaxDepth: 0},
	{Root: "project-configs", MaxDepth: 5},
	{Root: "broker-workspaces", MaxDepth: 0},
	{Root: "projects", MaxDepth: 1},
	{Root: "agents", MaxDepth: 2},
	{Root: "launch-markers", MaxDepth: 0},
	{Root: "harness-configs", MaxDepth: 0},
	{Root: "plugins", MaxDepth: 1},
	{Root: "cache", MaxDepth: 1},
}

// PrivateStateRoots returns the relative root names audited under <globalDir>.
func PrivateStateRoots() []string {
	out := make([]string, len(privateStateRoots))
	for i, r := range privateStateRoots {
		out[i] = r.Root
	}
	return out
}

// shellQuote single-quotes s for safe paste into a POSIX shell command.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
