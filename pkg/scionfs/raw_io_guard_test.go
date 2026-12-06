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

package scionfs_test

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// rawOSOps are the raw os file/directory operations guarded against
// regression on .scion paths in hardened packages.
var rawOSOps = map[string]bool{
	"ReadFile":  true,
	"WriteFile": true,
	"MkdirAll":  true,
	"RemoveAll": true,
	"Stat":      true,
	"Open":      true,
	"OpenFile":  true,
	"Create":    true,
	"Remove":    true,
}

// guardedTargets are the production directories and files hardened in
// Children 1–7 of ptone/scion#11035.
var guardedTargets = []string{
	"pkg/brokerlayout",
	"pkg/config",
	"pkg/agentcache",
	"pkg/plugin",
	"pkg/agent",
	"pkg/runtimebroker",
	"pkg/harness",
	"pkg/hub",
	"pkg/sciontool/hooks",
	"cmd/clean.go",
	"cmd/sciontool/commands/doctor.go",
}

// siblingBoundaryFiles are files owned by sibling issues (explicitly out of
// scope for ptone/scion#11035) that are exempt from this guard.
var siblingBoundaryFiles = map[string]string{
	// ptone/scion#2097: private-file helpers (the legacy layout migration file
	// in pkg/config is matched by isSiblingBoundaryFile below).
	"pkg/config/privatefile_unix.go":    "sibling issue #2097 (private-file helpers)",
	"pkg/config/privatefile_windows.go": "sibling issue #2097 (private-file helpers)",
	"pkg/config/privatefile_other.go":   "sibling issue #2097 (private-file helpers)",
	// ptone/scion#7238: shared-layout identity/relink.
	"pkg/agent/project_identity.go":                "sibling issue #7238 (shared-layout identity/relink)",
	"pkg/runtimebroker/project_identity.go":        "sibling issue #7238 (shared-layout identity/relink)",
	"pkg/runtimebroker/workspace_config_record.go": "sibling issue #7238 (shared-layout workspace config record)",
	// ptone/scion#1853: broker delete authorization and ownership repair.
	"pkg/agent/delete_ownership_repair.go": "sibling issue #1853 (delete ownership repair)",
	"pkg/runtimebroker/delete_target.go":   "sibling issue #1853 (broker delete authorization)",
}

func isSiblingBoundaryFile(relSlash string) bool {
	if _, exempt := siblingBoundaryFiles[relSlash]; exempt {
		return true
	}
	// ptone/scion#2097: legacy project layout migration file.
	return strings.HasPrefix(relSlash, "pkg/config/legacy_") && strings.HasSuffix(relSlash, "_migration.go")
}

// scionStringIndicators are string literal substrings indicating a .scion path.
var scionStringIndicators = []string{
	".scion",
	"scion-agent.json",
	"scion-agent.yaml",
	"scion-agent.yml",
	"launch-markers",
	"harness-configs",
	"project-configs",
	"broker-workspaces",
}

// scionIdentIndicators are identifier names (exact or selector name) that
// indicate a .scion path or directory.
var scionIdentIndicators = map[string]bool{
	"DotScion":                    true,
	"GetGlobalDir":                true,
	"GetProjectDir":               true,
	"GetResolvedProjectDir":       true,
	"GetAgentDir":                 true,
	"ResolveAgentDir":             true,
	"GetAgentHomePath":            true,
	"GetProjectTemplatesDir":      true,
	"GetGlobalTemplatesDir":       true,
	"GetProjectHarnessConfigsDir": true,
	"GetGlobalHarnessConfigsDir":  true,
	"SelectAgentsRoot":            true,
	"GlobalDir":                   true,
}

// scionVarSubstrings are case-insensitive substrings of variable/parameter
// names that indicate a .scion-anchored path.
var scionVarSubstrings = []string{
	"sciondir",
	"scionpath",
	"dotscion",
	"scionagent",
	"scionconfig",
	"launchmarker",
	"harnessconfigdir",
	"templatesdir",
	"templatedir",
	"projectconfigdir",
	"agentconfigpath",
}

// rawIOSite identifies a single raw os.<Op> call site without line numbers.
type rawIOSite struct {
	File string
	Func string
	Op   string
	Call string
	Nth  int
}

func (s rawIOSite) String() string {
	out := fmt.Sprintf("%s: %s: %s", s.File, s.Func, s.Call)
	if s.Nth > 0 {
		out += fmt.Sprintf(" (occurrence %d)", s.Nth)
	}
	return out
}

const (
	reasonGlobalDotfileCompat = "dotfile-symlinked global ~/.scion settings/hub-id compatibility path"
	reasonNonScionWorkspace   = "non-.scion workspace, git worktree, NFS host base, or staging cache path"
	reasonExistenceProbe      = "read-only existence probe (no content read/write/delete)"
	reasonDirBootstrap        = "top-level directory bootstrap before anchored scionfs open"
	reasonAgentHomeProvision  = "agent home/workspace provisioning path (move-bundle / gitconfig)"
	reasonTemplateImportSrc   = "external import source directory inspection (outside .scion)"
	reasonBrokerProjectDelete = "broker hub-managed project directory deletion (path-containment checked)"
	reasonWorkspaceMigrate    = "workspace migration staging/rollback (out-of-scope migration subsystem, #6738)"
)

// rawIOAllowlist lists intentional, reviewed raw os.<Op> call sites flagged by
// the static .scion taint scan. Every entry carries a concise justification.
// New raw os.<Op> calls on .scion paths must route through pkg/scionfs rather
// than expanding this table.
var rawIOAllowlist = map[rawIOSite]string{
	// --- Dotfile-symlinked global ~/.scion compatibility paths ---
	{File: "pkg/config/agent_policy.go", Func: "checkAgentPolicyKnownKeys", Op: "ReadFile", Call: `os.ReadFile(path)`}:                                        reasonGlobalDotfileCompat,
	{File: "pkg/config/hub_config.go", Func: "LoadServerMode", Op: "ReadFile", Call: `os.ReadFile(settingsPath)`}:                                             reasonGlobalDotfileCompat,
	{File: "pkg/config/hub_config.go", Func: "PersistentHubID", Op: "ReadFile", Call: `os.ReadFile(filePath)`}:                                                reasonGlobalDotfileCompat,
	{File: "pkg/config/hub_config.go", Func: "ReadPersistedHubID", Op: "ReadFile", Call: `os.ReadFile(filepath.Join(globalDir, hubIDFileName))`}:              reasonGlobalDotfileCompat,
	{File: "pkg/config/hub_config.go", Func: "ResolveHubIDFromEnvReadOnly", Op: "ReadFile", Call: `os.ReadFile(filepath.Join(globalDir, hubIDFileName))`}:     reasonGlobalDotfileCompat,
	{File: "pkg/config/integration_config.go", Func: "AddPluginToMessageBrokerTypes", Op: "ReadFile", Call: `os.ReadFile(settingsPath)`}:                      reasonGlobalDotfileCompat,
	{File: "pkg/config/integration_config.go", Func: "AddPluginToSettings", Op: "ReadFile", Call: `os.ReadFile(settingsPath)`}:                                reasonGlobalDotfileCompat,
	{File: "pkg/config/integration_config.go", Func: "AddSelfManagedPluginWithBrokerType", Op: "ReadFile", Call: `os.ReadFile(settingsPath)`}:                 reasonGlobalDotfileCompat,
	{File: "pkg/config/placement_preflight_settings.go", Func: "SettingsPlacementReport.AddGlobalSettingsFileRaw", Op: "ReadFile", Call: `os.ReadFile(path)`}: reasonGlobalDotfileCompat,
	{File: "pkg/config/placement_settings.go", Func: "GlobalSettingsMentionPlacementKeys", Op: "ReadFile", Call: `os.ReadFile(path)`}:                         reasonGlobalDotfileCompat,
	{File: "pkg/config/project_storage.go", Func: "readGlobalSettingsFile", Op: "ReadFile", Call: `os.ReadFile(path)`}:                                        reasonGlobalDotfileCompat,
	{File: "pkg/config/settings_v1.go", Func: "GlobalSettingsMentions", Op: "ReadFile", Call: `os.ReadFile(path)`}:                                            reasonGlobalDotfileCompat,
	{File: "pkg/hub/admin_settings.go", Func: "Server.handlePutServerConfig", Op: "ReadFile", Call: `os.ReadFile(settingsPath)`}:                              reasonGlobalDotfileCompat,
	{File: "pkg/hub/admin_settings.go", Func: "buildServerConfigFileResponse", Op: "ReadFile", Call: `os.ReadFile(settingsPath)`}:                             reasonGlobalDotfileCompat,
	{File: "pkg/hub/admin_settings_db.go", Func: "Server.buildServerConfigDBResponse", Op: "ReadFile", Call: `os.ReadFile(settingsPath)`}:                     reasonGlobalDotfileCompat,
	{File: "pkg/hub/admin_settings_mask.go", Func: "readSettingsFileServer", Op: "ReadFile", Call: `os.ReadFile(filepath.Join(globalDir, "settings.yaml"))`}:  reasonGlobalDotfileCompat,
	{File: "pkg/hub/admin_settings_workstation.go", Func: "currentSettingsFileServer", Op: "ReadFile", Call: `os.ReadFile(p)`}:                                reasonGlobalDotfileCompat,
	{File: "pkg/hub/admin_settings_workstation.go", Func: "prepareSettingsFileTxn", Op: "ReadFile", Call: `os.ReadFile(p)`}:                                   reasonGlobalDotfileCompat,
	{File: "pkg/hub/handlers_github_app.go", Func: "Server.persistGitHubAppConfig", Op: "ReadFile", Call: `os.ReadFile(settingsPath)`}:                        reasonGlobalDotfileCompat,
	{File: "pkg/hub/handlers_jira.go", Func: "Server.persistJiraConfigToYAML", Op: "ReadFile", Call: `os.ReadFile(settingsPath)`}:                             reasonGlobalDotfileCompat,
	{File: "pkg/runtimebroker/conversion_plan.go", Func: "conversionPlanCache.readRaw", Op: "ReadFile", Call: `os.ReadFile(path)`}:                            reasonGlobalDotfileCompat,

	// --- Non-.scion workspace, git worktree, NFS host base, or staging cache paths ---
	{File: "pkg/agent/move_workspace_absent.go", Func: "AgentManager.moveNFSOwnAgentDir", Op: "Stat", Call: `os.Stat(resolved.HostBase)`}:  reasonNonScionWorkspace,
	{File: "pkg/agent/nfs_worktree.go", Func: "nfsExportWorkspaceOnAnyRuntimeCtx", Op: "Stat", Call: `os.Stat(resolved.HostBase)`}:         reasonNonScionWorkspace,
	{File: "pkg/agent/provision.go", Func: "AgentManager.Reprovision", Op: "Stat", Call: `os.Stat(filepath.Join(agentWorkspace, ".git"))`}: reasonNonScionWorkspace,
	{File: "pkg/agent/provision.go", Func: "GetAgent", Op: "MkdirAll", Call: `os.MkdirAll(agentWorkspace, 0755)`}:                          reasonNonScionWorkspace,
	{File: "pkg/agent/provision.go", Func: "GetAgent", Op: "MkdirAll", Call: `os.MkdirAll(agentWorkspace, 0755)`, Nth: 1}:                  reasonNonScionWorkspace,
	{File: "pkg/agent/provision.go", Func: "GetAgent", Op: "Stat", Call: `os.Stat(agentWorkspace)`}:                                        reasonNonScionWorkspace,
	{File: "pkg/agent/provision.go", Func: "deleteAgentFiles", Op: "Stat", Call: `os.Stat(filepath.Join(worktreeDir, ".git"))`}:            reasonNonScionWorkspace,
	{File: "pkg/agent/provision.go", Func: "deleteAgentFiles", Op: "Stat", Call: `os.Stat(globalWorkspaceDir)`}:                            reasonNonScionWorkspace,
	{File: "pkg/agent/provision.go", Func: "deleteAgentFiles", Op: "Stat", Call: `os.Stat(wtPath)`}:                                        reasonNonScionWorkspace,
	{File: "pkg/agent/run.go", Func: "AgentManager.Start", Op: "Stat", Call: `os.Stat(filepath.Join(repoRoot, ".git"))`}:                   reasonNonScionWorkspace,

	// --- Read-only existence probes ---
	{File: "pkg/agent/files_presence.go", Func: "AgentFilesPresence", Op: "Stat", Call: `os.Stat(projectDir)`}:                                                                    reasonExistenceProbe,
	{File: "pkg/agent/hoststate_owner.go", Func: "HostStateRootFor", Op: "Stat", Call: `os.Stat(filepath.Join(ext, config.DotScion, "agents", t.AgentName, "scion-agent.json"))`}: reasonExistenceProbe,
	{File: "pkg/agent/image_provenance.go", Func: "ProvisionedProfile", Op: "Stat", Call: `os.Stat(agentDir)`}:                                                                    reasonExistenceProbe,
	{File: "pkg/agent/provision.go", Func: "AgentManager.Preflight", Op: "Stat", Call: `os.Stat(filepath.Join(agentDir, "scion-agent.json"))`}:                                    reasonExistenceProbe,
	{File: "pkg/agent/provision.go", Func: "AgentManager.Reprovision", Op: "Stat", Call: `os.Stat(dir)`}:                                                                          reasonExistenceProbe,
	{File: "pkg/agent/provision.go", Func: "AgentManager.Reprovision", Op: "Stat", Call: `os.Stat(resolved)`}:                                                                     reasonExistenceProbe,
	{File: "pkg/agent/provision.go", Func: "deleteAgentFiles", Op: "Stat", Call: `os.Stat(pd)`}:                                                                                   reasonExistenceProbe,
	{File: "pkg/agent/provision.go", Func: "effectiveSharedWorkspace", Op: "Stat", Call: `os.Stat(filepath.Join(ext, "scion-agent.json"))`}:                                       reasonExistenceProbe,
	{File: "pkg/agent/provision.go", Func: "updateSavedAgentInfo", Op: "Stat", Call: `os.Stat(filepath.Join(agentDir, "scion-agent.json"))`}:                                      reasonExistenceProbe,
	{File: "pkg/config/init.go", Func: "GetEnclosingProjectPath", Op: "Stat", Call: `os.Stat(p)`}:                                                                                 reasonExistenceProbe,
	{File: "pkg/config/project_marker.go", Func: "ResolveAgentDir", Op: "Stat", Call: `os.Stat(filepath.Join(ext, "scion-agent.json"))`}:                                          reasonExistenceProbe,
	{File: "pkg/config/settings_unset.go", Func: "UnsetSetting", Op: "Stat", Call: `os.Stat(dir)`}:                                                                                reasonExistenceProbe,
	{File: "pkg/hub/template_bootstrap.go", Func: "Server.BootstrapTemplatesFromDir", Op: "Stat", Call: `os.Stat(templatesDir)`}:                                                  reasonExistenceProbe,
	{File: "pkg/runtimebroker/handlers.go", Func: "hubManagedProjectHasAgent", Op: "Stat", Call: `os.Stat(filepath.Join(extDir, agentName))`}:                                     reasonExistenceProbe,
	{File: "pkg/runtimebroker/handlers.go", Func: "hubManagedProjectHasAgent", Op: "Stat", Call: `os.Stat(filepath.Join(scionDir, "agents", agentName))`}:                         reasonExistenceProbe,
	{File: "pkg/runtimebroker/linked_checkout.go", Func: "isHubManagedProjectPath", Op: "Stat", Call: `os.Stat(projectsDir)`}:                                                     reasonExistenceProbe,
	{File: "pkg/runtimebroker/server.go", Func: "Server.discoverAuxiliaryRuntimes", Op: "Stat", Call: `os.Stat(scionDir)`}:                                                        reasonExistenceProbe,

	// --- Top-level directory bootstrapping ---
	{File: "pkg/config/scionfs_helpers.go", Func: "openCreatePrivateStateDir", Op: "MkdirAll", Call: `os.MkdirAll(trustedBase, 0o755)`}: reasonDirBootstrap,
	{File: "pkg/config/templates.go", Func: "openTemplatesDirForWrite", Op: "MkdirAll", Call: `os.MkdirAll(parent, 0o755)`}:             reasonDirBootstrap,

	// --- Agent home provisioning / move-bundle (#11012 boundary) ---
	{File: "pkg/agent/provision.go", Func: "ProvisionAgent", Op: "MkdirAll", Call: `os.MkdirAll(agentHome, 0755)`}:                                          reasonAgentHomeProvision,
	{File: "pkg/agent/provision.go", Func: "ProvisionAgent", Op: "MkdirAll", Call: `os.MkdirAll(targetPath, 0755)`}:                                         reasonAgentHomeProvision,
	{File: "pkg/agent/provision.go", Func: "ProvisionAgent", Op: "OpenFile", Call: `os.OpenFile(gitconfigPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)`}: reasonAgentHomeProvision,
	{File: "pkg/agent/provision.go", Func: "ProvisionAgent", Op: "Remove", Call: `os.Remove(filepath.Join(homeParent, MoveMarkerFile))`}:                    reasonAgentHomeProvision,
	{File: "pkg/agent/provision.go", Func: "ProvisionAgent", Op: "Remove", Call: `os.Remove(filepath.Join(homeParent, MoveMarkerFile))`, Nth: 1}:            reasonAgentHomeProvision,
	{File: "pkg/agent/provision.go", Func: "ProvisionAgent", Op: "Remove", Call: `os.Remove(homeParent)`}:                                                   reasonAgentHomeProvision,
	{File: "pkg/agent/provision.go", Func: "ProvisionAgent", Op: "Remove", Call: `os.Remove(homeParent)`, Nth: 1}:                                           reasonAgentHomeProvision,
	{File: "pkg/agent/provision.go", Func: "ProvisionAgent", Op: "Stat", Call: `os.Stat(targetPath)`}:                                                       reasonAgentHomeProvision,
	{File: "pkg/agent/provision.go", Func: "ProvisionAgent", Op: "WriteFile", Call: `os.WriteFile(targetPath, data, 0644)`}:                                 reasonAgentHomeProvision,

	// --- External import source inspection ---
	{File: "pkg/config/templateimport/scion.go", Func: "IsScionTemplate", Op: "Stat", Call: `os.Stat(filepath.Join(dir, scionConfigFile))`}: reasonTemplateImportSrc,
	{File: "pkg/config/templateimport/scion.go", Func: "parseScionTemplate", Op: "ReadFile", Call: `os.ReadFile(configPath)`}:               reasonTemplateImportSrc,

	// --- Broker project delete ---
	{File: "pkg/runtimebroker/handlers.go", Func: "Server.deleteProject", Op: "RemoveAll", Call: `os.RemoveAll(projectPath)`}: reasonBrokerProjectDelete,
	{File: "pkg/runtimebroker/handlers.go", Func: "Server.deleteProject", Op: "Stat", Call: `os.Stat(projectPath)`}:           reasonBrokerProjectDelete,

	// --- Workspace migration subsystem (#6738) ---
	{File: "pkg/hub/workspacemigrate/mover_unix.go", Func: "OSMover.Rollback", Op: "RemoveAll", Call: `os.RemoveAll(sourceScion)`}:       reasonWorkspaceMigrate,
	{File: "pkg/hub/workspacemigrate/mover_unix.go", Func: "ensureLocalSourceWithMarker", Op: "RemoveAll", Call: `os.RemoveAll(tmpDir)`}: reasonWorkspaceMigrate,
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	// thisFile is <repo>/pkg/scionfs/raw_io_guard_test.go
	return filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))
}

func normalizeRelPath(p string) string {
	return strings.ReplaceAll(filepath.ToSlash(p), "\\", "/")
}

func scanRawScionIOInSource(relFile string, src []byte) ([]rawIOSite, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relFile, src, 0)
	if err != nil {
		return nil, err
	}

	osAlias := findOSImportAlias(file)
	if osAlias == "" {
		return nil, nil
	}

	var sites []rawIOSite
	seenInFunc := map[string]map[string]int{}

	record := func(funcName, op string, call *ast.CallExpr) {
		callText := formatNode(fset, call)
		if seenInFunc[funcName] == nil {
			seenInFunc[funcName] = map[string]int{}
		}
		nth := seenInFunc[funcName][callText]
		seenInFunc[funcName][callText] = nth + 1
		sites = append(sites, rawIOSite{
			File: normalizeRelPath(relFile),
			Func: funcName,
			Op:   op,
			Call: callText,
			Nth:  nth,
		})
	}

	for _, decl := range file.Decls {
		d, ok := decl.(*ast.FuncDecl)
		if !ok || d.Body == nil {
			continue
		}
		funcName := funcDeclName(d)
		tainted := collectTaintedVars(d)
		ast.Inspect(d.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			op, ok := matchRawOSCall(call, osAlias)
			if !ok {
				return true
			}
			if len(call.Args) > 0 && exprTouchesScion(call.Args[0], tainted) {
				record(funcName, op, call)
			}
			return true
		})
	}

	return sites, nil
}

func findOSImportAlias(file *ast.File) string {
	for _, imp := range file.Imports {
		pathVal, err := strconv.Unquote(imp.Path.Value)
		if err != nil || pathVal != "os" {
			continue
		}
		if imp.Name != nil {
			if imp.Name.Name == "_" || imp.Name.Name == "." {
				return ""
			}
			return imp.Name.Name
		}
		return "os"
	}
	return ""
}

func funcDeclName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	recv := d.Recv.List[0].Type
	if star, ok := recv.(*ast.StarExpr); ok {
		recv = star.X
	}
	if ident, ok := recv.(*ast.Ident); ok {
		return ident.Name + "." + d.Name.Name
	}
	return d.Name.Name
}

func matchRawOSCall(call *ast.CallExpr, osAlias string) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	if !ok || pkgIdent.Name != osAlias {
		return "", false
	}
	if !rawOSOps[sel.Sel.Name] {
		return "", false
	}
	return sel.Sel.Name, true
}

func collectTaintedVars(d *ast.FuncDecl) map[string]bool {
	tainted := map[string]bool{}
	if d.Type.Params != nil {
		for _, field := range d.Type.Params.List {
			for _, name := range field.Names {
				if isScionVarName(name.Name) {
					tainted[name.Name] = true
				}
			}
		}
	}

	for pass := 0; pass < 4; pass++ {
		changed := false
		ast.Inspect(d.Body, func(n ast.Node) bool {
			switch stmt := n.(type) {
			case *ast.AssignStmt:
				if len(stmt.Lhs) == len(stmt.Rhs) {
					for i, lhs := range stmt.Lhs {
						ident, ok := lhs.(*ast.Ident)
						if !ok || ident.Name == "_" || tainted[ident.Name] {
							continue
						}
						if isScionVarName(ident.Name) || exprTouchesScion(stmt.Rhs[i], tainted) {
							tainted[ident.Name] = true
							changed = true
						}
					}
				} else if len(stmt.Rhs) == 1 {
					if exprTouchesScion(stmt.Rhs[0], tainted) {
						if ident, ok := stmt.Lhs[0].(*ast.Ident); ok && ident.Name != "_" && !tainted[ident.Name] {
							tainted[ident.Name] = true
							changed = true
						}
					}
				}
			case *ast.ValueSpec:
				for i, name := range stmt.Names {
					if name.Name == "_" || tainted[name.Name] {
						continue
					}
					if isScionVarName(name.Name) {
						tainted[name.Name] = true
						changed = true
						continue
					}
					if i < len(stmt.Values) && exprTouchesScion(stmt.Values[i], tainted) {
						tainted[name.Name] = true
						changed = true
					}
				}
			}
			return true
		})
		if !changed {
			break
		}
	}
	return tainted
}

func isScionVarName(name string) bool {
	lower := strings.ToLower(name)
	for _, sub := range scionVarSubstrings {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return false
}

func exprTouchesScion(expr ast.Expr, tainted map[string]bool) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.BasicLit:
			if x.Kind == token.STRING {
				if val, err := strconv.Unquote(x.Value); err == nil {
					lower := strings.ToLower(val)
					for _, ind := range scionStringIndicators {
						if strings.Contains(lower, ind) {
							found = true
							return false
						}
					}
				}
			}
		case *ast.Ident:
			if tainted[x.Name] || scionIdentIndicators[x.Name] || isScionVarName(x.Name) {
				found = true
				return false
			}
		case *ast.SelectorExpr:
			if scionIdentIndicators[x.Sel.Name] || isScionVarName(x.Sel.Name) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func formatNode(fset *token.FileSet, n ast.Node) string {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, n); err != nil {
		return ""
	}
	return strings.Join(strings.Fields(buf.String()), " ")
}

func checkRawScionIOSites(sites []rawIOSite, allowlist map[rawIOSite]string) (violations, stale []rawIOSite) {
	seen := map[rawIOSite]bool{}
	for _, s := range sites {
		seen[s] = true
		if _, ok := allowlist[s]; !ok {
			violations = append(violations, s)
		}
	}
	for entry := range allowlist {
		if !seen[entry] {
			stale = append(stale, entry)
		}
	}
	sort.Slice(stale, func(i, j int) bool { return stale[i].String() < stale[j].String() })
	return violations, stale
}

func scanHardenedPackages(t *testing.T, root string) []rawIOSite {
	t.Helper()
	var all []rawIOSite

	for _, target := range guardedTargets {
		absTarget := filepath.Join(root, filepath.FromSlash(target))
		info, err := os.Stat(absTarget)
		if err != nil {
			t.Fatalf("guarded target %q not found: %v", target, err)
		}

		visitFile := func(absPath string) error {
			if !strings.HasSuffix(absPath, ".go") || strings.HasSuffix(absPath, "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, absPath)
			if err != nil {
				return err
			}
			relSlash := filepath.ToSlash(rel)
			if isSiblingBoundaryFile(relSlash) {
				return nil
			}
			src, err := os.ReadFile(absPath)
			if err != nil {
				return err
			}
			sites, err := scanRawScionIOInSource(relSlash, src)
			if err != nil {
				return fmt.Errorf("parse %s: %w", relSlash, err)
			}
			all = append(all, sites...)
			return nil
		}

		if !info.IsDir() {
			if err := visitFile(absTarget); err != nil {
				t.Fatal(err)
			}
			continue
		}

		err = filepath.WalkDir(absTarget, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				if d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") {
					return fs.SkipDir
				}
				return nil
			}
			return visitFile(p)
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	sort.Slice(all, func(i, j int) bool {
		if all[i].File != all[j].File {
			return all[i].File < all[j].File
		}
		if all[i].Func != all[j].Func {
			return all[i].Func < all[j].Func
		}
		if all[i].Call != all[j].Call {
			return all[i].Call < all[j].Call
		}
		return all[i].Nth < all[j].Nth
	})
	return all
}

func TestScionRawIORegressionGuard(t *testing.T) {
	root := repoRoot(t)
	sites := scanHardenedPackages(t, root)
	violations, stale := checkRawScionIOSites(sites, rawIOAllowlist)

	if len(violations) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "found %d unallowlisted raw os.* call(s) on .scion paths (route through pkg/scionfs instead):\n", len(violations))
		for _, v := range violations {
			fmt.Fprintf(&b, "  - %s\n", v)
		}
		t.Fatal(b.String())
	}

	if len(stale) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "found %d stale rawIOAllowlist entry/entries (remove them):\n", len(stale))
		for _, s := range stale {
			fmt.Fprintf(&b, "  - %s\n", s)
		}
		t.Fatal(b.String())
	}
}

func TestScionRawIOGuard_FlagsNewRawCalls(t *testing.T) {
	src := []byte(`package sample

import (
	"os"
	"path/filepath"
)

func badRead(root string) ([]byte, error) {
	p := filepath.Join(root, ".scion", "settings.yaml")
	return os.ReadFile(p)
}

func badWrite(agentDir string) error {
	return os.WriteFile(filepath.Join(agentDir, "scion-agent.json"), []byte("{}"), 0o600)
}

func badRemove(scionDir string) error {
	return os.RemoveAll(scionDir)
}
`)
	sites, err := scanRawScionIOInSource("pkg/example/bad.go", src)
	if err != nil {
		t.Fatalf("scanRawScionIOInSource: %v", err)
	}
	if len(sites) != 3 {
		t.Fatalf("got %d flagged sites (%v), want 3", len(sites), sites)
	}
	wantOps := map[string]bool{"ReadFile": true, "WriteFile": true, "RemoveAll": true}
	for _, s := range sites {
		if !wantOps[s.Op] {
			t.Errorf("unexpected op %q in %v", s.Op, s)
		}
		delete(wantOps, s.Op)
	}
	if len(wantOps) != 0 {
		t.Errorf("missed expected ops: %v", wantOps)
	}
}

func TestScionRawIOGuard_AllowsScionFSAndAllowlisted(t *testing.T) {
	src := []byte(`package sample

import (
	"os"
	"path/filepath"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func safeScionFS(root string) error {
	d, err := scionfs.OpenBelow(root, ".scion", scionfs.Options{Policy: scionfs.PolicyProjectReadOnly})
	if err != nil {
		return err
	}
	defer d.Close()
	_, _ = d.ReadFile("settings.yaml")
	_ = d.WriteFileAtomic("settings.yaml", []byte("ok"), 0o644)
	return d.RemoveAll("tmp")
}

func safeNonScion(workDir string) ([]byte, error) {
	return os.ReadFile(filepath.Join(workDir, "README.md"))
}

func allowlistedRead(scionDir string) ([]byte, error) {
	return os.ReadFile(filepath.Join(scionDir, "settings.yaml"))
}
`)
	// Also test backslash normalization as seen on Windows.
	sites, err := scanRawScionIOInSource(`pkg\example\ok.go`, src)
	if err != nil {
		t.Fatalf("scanRawScionIOInSource: %v", err)
	}
	if len(sites) != 1 {
		t.Fatalf("got %d flagged sites (%v), want 1 (only allowlistedRead)", len(sites), sites)
	}
	if sites[0].File != "pkg/example/ok.go" {
		t.Fatalf("site.File = %q, want slash-normalized %q", sites[0].File, "pkg/example/ok.go")
	}

	allowlist := map[rawIOSite]string{
		{
			File: "pkg/example/ok.go",
			Func: "allowlistedRead",
			Op:   "ReadFile",
			Call: `os.ReadFile(filepath.Join(scionDir, "settings.yaml"))`,
		}: "intentional test allowlist entry",
	}
	violations, stale := checkRawScionIOSites(sites, allowlist)
	if len(violations) != 0 || len(stale) != 0 {
		t.Fatalf("checkRawScionIOSites: violations=%v stale=%v, want both empty", violations, stale)
	}
}
