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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	scionruntime "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
)

const agentGitConfigPreflightName = "agent-git-config-preflight"

const agentGitConfigPreflightRemedy = "Fix the refused git config keys listed above in each named config layer before upgrading or restarting those agents, then run scion doctor again"

// agentGitConfigFinding records one existing agent checkout that agent start
// would refuse under the repository git config rules. It never carries config
// values.
type agentGitConfigFinding struct {
	Agent string
	Err   error
}

// checkDoctorAgentGitConfigPreflightHere runs the read-only agent git config
// pre-upgrade check across existing agent checkouts in the active project
// and/or global scope.
func checkDoctorAgentGitConfigPreflightHere() scionruntime.CheckResult {
	paths, unreadable := doctorAgentGitConfigProjectPaths()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res := checkDoctorAgentGitConfigPreflight(ctx, paths, "docker")
	if unreadable && res.Status == "pass" {
		res.Status = "warn"
		res.Message += " (some project directories could not be read; coverage incomplete)"
		res.Remediation = "Check permissions on local .scion directories, then run scion doctor again"
	}
	return res
}

// doctorAgentGitConfigProjectPaths returns the project paths to scan for
// existing agent checkouts, honouring --project and --global when set.
func doctorAgentGitConfigProjectPaths() (paths []string, unreadable bool) {
	if projectPath != "" {
		return []string{projectPath}, false
	}
	paths = []string{"global"}
	if globalDir, err := config.GetGlobalDir(); err != nil {
		unreadable = true
	} else {
		entries, err := os.ReadDir(filepath.Join(globalDir, "projects"))
		switch {
		case err == nil:
			for _, e := range entries {
				if e.IsDir() {
					paths = append(paths, filepath.Join(globalDir, "projects", e.Name()))
				}
			}
		case !errors.Is(err, fs.ErrNotExist):
			unreadable = true
		}
	}
	if !globalMode {
		if root, ok := config.FindProjectRoot(); ok {
			paths = append(paths, root)
		}
	}
	return paths, unreadable
}

// checkDoctorAgentGitConfigPreflight scans existing agent checkouts across
// projectPaths. Rule evaluation uses the shared util.CheckAgentStartGitConfig
// validator that agent start runs; workspace and repository-root discovery are
// read-only local approximations (for example, explicit-workspace agents are
// skipped). Agents with only allowed, valid carried, or ignored/left-out keys
// are not listed. Config values are never included in the output.
func checkDoctorAgentGitConfigPreflight(ctx context.Context, projectPaths []string, fallbackRuntime string) scionruntime.CheckResult {
	if fallbackRuntime == "" {
		fallbackRuntime = "docker"
	}
	seenProject := map[string]bool{}
	var findings []agentGitConfigFinding
	scanned := 0
	recordsUnreadable := false

	for _, p := range projectPaths {
		projectDir, err := config.GetResolvedProjectDir(p)
		if err != nil {
			recordsUnreadable = true
			continue
		}
		if seenProject[projectDir] {
			continue
		}
		seenProject[projectDir] = true

		var projectSettings *config.VersionedSettings
		if vs, _, sErr := config.LoadEffectiveSettings(projectDir); sErr == nil {
			projectSettings = vs
		}
		projectDefaultRuntime := fallbackRuntime
		if projectSettings != nil {
			if _, rtName, rtErr := projectSettings.ResolveRuntime(profile); rtErr == nil && rtName != "" {
				projectDefaultRuntime = rtName
			}
		}

		projectRoot := gitProjectRootForDir(projectDir)
		seenAgent := map[string]bool{}
		for _, shared := range []bool{false, true} {
			root := config.SelectAgentsRoot(projectDir, shared)
			names, err := doctorAgentDirNames(root)
			if err != nil {
				recordsUnreadable = true
				continue
			}
			for _, name := range names {
				if seenAgent[name] {
					continue
				}
				seenAgent[name] = true
				agentDir := filepath.Join(root, name)
				checked, f := checkAgentCheckoutGitConfig(ctx, projectDir, name, agentDir, projectRoot, shared, projectSettings, projectDefaultRuntime)
				if checked {
					scanned++
				}
				if f != nil {
					findings = append(findings, *f)
				}
			}
		}
	}

	if len(findings) == 0 {
		if recordsUnreadable {
			return scionruntime.CheckResult{
				Name:        agentGitConfigPreflightName,
				Status:      "warn",
				Message:     "Some agent directories could not be read to check git config; coverage incomplete",
				Remediation: "Check permissions on local .scion agent directories, then run scion doctor again",
			}
		}
		if scanned == 0 {
			return scionruntime.CheckResult{
				Name:    agentGitConfigPreflightName,
				Status:  "pass",
				Message: "No existing git-backed agent checkouts found",
			}
		}
		return scionruntime.CheckResult{
			Name:    agentGitConfigPreflightName,
			Status:  "pass",
			Message: fmt.Sprintf("All %d scanned agent checkout(s) pass the agent-start git config rules", scanned),
		}
	}

	lines := make([]string, 0, len(findings))
	for _, f := range findings {
		lines = append(lines, formatAgentGitConfigFinding(f))
	}
	suffix := ""
	if recordsUnreadable {
		suffix = " (some agent directories could not be read)"
	}
	return scionruntime.CheckResult{
		Name:   agentGitConfigPreflightName,
		Status: "warn",
		Message: fmt.Sprintf("%d of %d scanned agent checkout(s) would be refused at agent start%s:\n    %s",
			len(findings), scanned, suffix, strings.Join(lines, "\n    ")),
		Remediation: agentGitConfigPreflightRemedy,
	}
}

// formatAgentGitConfigFinding renders one affected agent line: agent name,
// config layer, refused key(s) with reasons, and the exact per-layer remedy
// text agent start shows. Config values are never included.
func formatAgentGitConfigFinding(f agentGitConfigFinding) string {
	layers, gitChecksPending, ok := util.DescribeSeedRefusal(f.Err)
	if !ok {
		return fmt.Sprintf("%s: %s", f.Agent, f.Err.Error())
	}
	parts := make([]string, 0, len(layers))
	for _, l := range layers {
		keyParts := make([]string, 0, len(l.Keys))
		for _, k := range l.Keys {
			keyParts = append(keyParts, fmt.Sprintf("%s (%s)", k.Key, k.Reason))
		}
		parts = append(parts, fmt.Sprintf("%s: %s; %s", l.Layer, strings.Join(keyParts, ", "), l.Remedy))
	}
	line := fmt.Sprintf("%s: %s", f.Agent, strings.Join(parts, "; "))
	if gitChecksPending {
		line += " (git-based checks pending; more keys may be reported after fixing these)"
	}
	return line
}

// checkAgentCheckoutGitConfig evaluates one existing agent directory against
// the exact agent-start git config rules. checked is false when the agent does
// not have a git-backed checkout on a bind-mount runtime (e.g. non-git,
// explicit workspace, or Kubernetes).
func checkAgentCheckoutGitConfig(ctx context.Context, projectDir, agentName, agentDir, projectRoot string, shared bool, projectSettings *config.VersionedSettings, projectDefaultRuntime string) (checked bool, finding *agentGitConfigFinding) {
	runtimeName := resolveDoctorAgentRuntime(projectDir, agentName, agentDir, projectSettings, projectDefaultRuntime)
	if !isBindMountGitConfigRuntime(runtimeName) {
		return false, nil
	}

	var volWorkspace string
	if cfg, ok := readDoctorScionConfig(agentDir); ok {
		if cfg.ExplicitWorkspace {
			return false, nil
		}
		for _, v := range cfg.Volumes {
			if v.Target == "/workspace" && v.Source != "" {
				volWorkspace = v.Source
				break
			}
		}
	}

	workspace := resolveDoctorAgentWorkspace(agentDir, volWorkspace, projectRoot, shared)
	if workspace == "" {
		return false, nil
	}

	gitEntry := filepath.Join(workspace, ".git")
	fi, err := os.Lstat(gitEntry)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, &agentGitConfigFinding{
			Agent: agentName,
			Err:   fmt.Errorf("cannot inspect workspace .git: %w", err),
		}
	}

	var repoRoot string
	if fi.IsDir() {
		repoRoot = workspace
	} else {
		repoRoot = resolveWorktreeRepoRoot(workspace, projectRoot, fi)
	}
	if repoRoot == "" {
		return true, &agentGitConfigFinding{
			Agent: agentName,
			Err:   fmt.Errorf("cannot resolve repository root for workspace .git (refusing)"),
		}
	}

	stripNeverCarry := util.RuntimeBindsPrivateGitConfig(runtimeName)
	if err := util.CheckAgentStartGitConfig(ctx, repoRoot, workspace, stripNeverCarry); err != nil {
		return true, &agentGitConfigFinding{Agent: agentName, Err: err}
	}
	return true, nil
}

// isBindMountGitConfigRuntime matches the runtimes for which agent start runs
// seedCheckedPrivateGitConfigStrip (pkg/agent/run.go).
func isBindMountGitConfigRuntime(runtimeName string) bool {
	switch runtimeName {
	case "docker", "podman", "container", "apple-container":
		return true
	}
	return false
}

// resolveDoctorAgentWorkspace locates the agent's checkout directory on disk.
func resolveDoctorAgentWorkspace(agentDir, volWorkspace, projectRoot string, shared bool) string {
	wsDir := filepath.Join(agentDir, "workspace")
	if fi, err := os.Lstat(wsDir); err == nil && fi.IsDir() {
		return wsDir
	}
	if volWorkspace != "" {
		if fi, err := os.Lstat(volWorkspace); err == nil && fi.IsDir() {
			return volWorkspace
		}
	}
	if shared && projectRoot != "" {
		if fi, err := os.Lstat(projectRoot); err == nil && fi.IsDir() {
			return projectRoot
		}
	}
	return ""
}

// gitProjectRootForDir returns the enclosing repository root if projectDir is
// a project's .scion directory inside a git repository.
func gitProjectRootForDir(projectDir string) string {
	if filepath.Base(projectDir) != ".scion" {
		return ""
	}
	parent := filepath.Dir(projectDir)
	if fi, err := os.Lstat(filepath.Join(parent, ".git")); err == nil && fi.IsDir() {
		return parent
	}
	return ""
}

// resolveWorktreeRepoRoot resolves the repository root for a linked worktree
// workspace without running git. Prefers projectRoot if it has a real .git
// directory; otherwise reads a regular .git gitfile and its commondir file.
func resolveWorktreeRepoRoot(workspace, projectRoot string, gitFileInfo fs.FileInfo) string {
	if projectRoot != "" {
		if fi, err := os.Lstat(filepath.Join(projectRoot, ".git")); err == nil && fi.IsDir() {
			return projectRoot
		}
	}
	if !gitFileInfo.Mode().IsRegular() {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(workspace, ".git"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	target, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return ""
	}
	gitDir := strings.TrimSpace(target)
	if gitDir == "" {
		return ""
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(workspace, gitDir)
	}
	gitDir = filepath.Clean(gitDir)

	commonDir := gitDir
	if cdBytes, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		rel := strings.TrimSpace(string(cdBytes))
		if rel != "" {
			if !filepath.IsAbs(rel) {
				commonDir = filepath.Join(gitDir, rel)
			} else {
				commonDir = rel
			}
			commonDir = filepath.Clean(commonDir)
		}
	}
	if filepath.Base(commonDir) == ".git" {
		return filepath.Dir(commonDir)
	}
	return ""
}

// resolveDoctorAgentRuntime resolves the runtime that agent start/restart will
// use for an existing agent checkout:
//  1. Broker-side image provenance in agentDir (agent.ProvisionedProfileInDir)
//     resolved against the agent's own project settings (vs.ResolveRuntime).
//     When image provenance exists, home/agent-info.json (which is writable by
//     the agent) is never consulted.
//  2. For legacy agents with no image provenance record, agent-info.json in
//     config.GetAgentHomePath(projectDir, agentName) (read confined to the
//     agent home via agenthome.ReadAgentInfo).
//  3. The project's default runtime (projectDefaultRuntime).
func resolveDoctorAgentRuntime(projectDir, agentName, agentDir string, vs *config.VersionedSettings, projectDefaultRuntime string) string {
	if provProfile, ok, err := agent.ProvisionedProfileInDir(agentDir); err != nil {
		return projectDefaultRuntime
	} else if ok {
		if provProfile != "" && vs != nil {
			if _, rtName, rtErr := vs.ResolveRuntime(provProfile); rtErr == nil && rtName != "" {
				return rtName
			}
		}
		return projectDefaultRuntime
	}

	if info, ok := readDoctorHomeAgentInfo(projectDir, agentName); ok {
		if info.Profile != "" && vs != nil {
			if _, rtName, rtErr := vs.ResolveRuntime(info.Profile); rtErr == nil && rtName != "" {
				return rtName
			}
		}
		if info.Runtime != "" {
			return info.Runtime
		}
	}
	return projectDefaultRuntime
}

func readDoctorHomeAgentInfo(projectDir, agentName string) (*api.AgentInfo, bool) {
	agentHome := config.GetAgentHomePath(projectDir, agentName)
	data, err := agenthome.ReadAgentInfo(agentHome)
	if err != nil {
		return nil, false
	}
	var info api.AgentInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, false
	}
	return &info, true
}

func readDoctorScionConfig(agentDir string) (*api.ScionConfig, bool) {
	data, err := os.ReadFile(filepath.Join(agentDir, "scion-agent.json"))
	if err != nil {
		return nil, false
	}
	var cfg api.ScionConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, false
	}
	return &cfg, true
}

func doctorAgentDirNames(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}
