/*
Copyright 2026 The Scion Authors.
*/

package commands

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func writeManifest(t *testing.T, dir string, m containerProvisionManifest) string {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	path := filepath.Join(dir, "manifest.json")
	writeTestFile(t, path, string(data))
	return path
}

func baseManifest(t *testing.T, home, scriptPath string) containerProvisionManifest {
	t.Helper()
	bundle := filepath.Join(home, ".scion", "harness")
	return containerProvisionManifest{
		SchemaVersion:    1,
		Command:          "provision",
		AgentName:        "agent",
		AgentHome:        home,
		AgentWorkspace:   filepath.Join(home, "workspace"),
		HarnessBundleDir: bundle,
		HarnessConfig: containerHarnessCfg{
			Harness: "test",
			Provisioner: &containerProvisioner{
				Type:             "container-script",
				InterfaceVersion: 1,
				Command:          []string{scriptPath},
				Timeout:          "5s",
			},
		},
		Inputs: map[string]string{},
		Outputs: containerOutputs{
			Env:          filepath.Join(bundle, "outputs", "env.json"),
			ResolvedAuth: filepath.Join(bundle, "outputs", "resolved-auth.json"),
		},
		Platform: map[string]string{"goos": "linux"},
	}
}

func TestRunHarnessProvision_Success(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(filepath.Join(bundle, "outputs"), 0755); err != nil {
		t.Fatal(err)
	}
	envOut := filepath.Join(bundle, "outputs", "env.json")
	authOut := filepath.Join(bundle, "outputs", "resolved-auth.json")

	scriptPath := filepath.Join(bundle, "provision.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nprintf '{\"ANTHROPIC_API_KEY\":{\"from_file\":\"/tmp/x\"}}\\n' > \""+envOut+"\"\nprintf '{\"method\":\"api-key\"}\\n' > \""+authOut+"\"\nexit 0\n")
	if err := os.Chmod(scriptPath, 0755); err != nil {
		t.Fatal(err)
	}

	manifest := baseManifest(t, home, scriptPath)
	manifestPath := writeManifest(t, bundle, manifest)

	if err := runHarnessProvision(context.Background(), manifestPath); err != nil {
		t.Fatalf("runHarnessProvision: %v", err)
	}

	for _, want := range []string{envOut, authOut} {
		if _, err := os.Stat(want); err != nil {
			t.Errorf("missing output %s: %v", want, err)
		}
	}
}

func TestRunHarnessProvision_RejectsManifestWithEscapingPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(bundle, 0755); err != nil {
		t.Fatal(err)
	}

	scriptPath := filepath.Join(bundle, "noop.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nexit 0\n")
	_ = os.Chmod(scriptPath, 0755)

	manifest := baseManifest(t, home, scriptPath)
	manifest.Outputs.Env = "/etc/passwd" // escapes allowed roots
	manifestPath := writeManifest(t, bundle, manifest)

	err := runHarnessProvision(context.Background(), manifestPath)
	if err == nil {
		t.Fatal("expected error for path escape")
	}
	if !strings.Contains(err.Error(), "escapes allowed roots") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestValidateManifestPaths_SeparatorBoundary(t *testing.T) {
	home := "/home/agent"
	bundleRoot := "/home/agent/.scion/harness"
	extraRoot := "/run/scion/mem/outputs"

	tests := []struct {
		name    string
		mutate  func(m *containerProvisionManifest)
		extra   []string // extra roots; nil means {extraRoot}
		wantErr bool
	}{
		{
			name: "sibling home directory prefix escape",
			mutate: func(m *containerProvisionManifest) {
				m.Inputs["auth_candidates"] = "/home/agent_victim/confidential.json"
			},
			wantErr: true,
		},
		{
			name: "sibling bundle directory prefix escape",
			mutate: func(m *containerProvisionManifest) {
				m.HarnessBundleDir = "/home/agent_victim/.scion/harness"
			},
			wantErr: true,
		},
		{
			name: "sibling extraRoot prefix escape",
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = "/run/scion/mem/outputs_other/env.json"
			},
			wantErr: true,
		},
		{
			name: "valid nested paths",
			mutate: func(m *containerProvisionManifest) {
				m.Inputs["auth_candidates"] = "/home/agent/auth.json"
				m.Outputs.Env = "/run/scion/mem/outputs/env.json"
				m.Outputs.ResolvedAuth = "/home/agent/.scion/harness/outputs/auth.json"
			},
			wantErr: false,
		},
		{
			name: "exact home and extra roots",
			mutate: func(m *containerProvisionManifest) {
				m.Inputs["auth_candidates"] = home
				m.Outputs.Env = extraRoot
			},
			wantErr: false,
		},
		{
			name: "dot-dot-prefixed name directly under root is inside",
			mutate: func(m *containerProvisionManifest) {
				m.Inputs["auth_candidates"] = "/home/agent/..foo/auth.json"
			},
			wantErr: false,
		},
		{
			name: "empty extra root does not accept outside paths",
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = "/etc/outside/env.json"
			},
			extra:   []string{""},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &containerProvisionManifest{
				HarnessBundleDir: bundleRoot,
				Inputs:           map[string]string{},
				Outputs: containerOutputs{
					Env:          filepath.Join(bundleRoot, "outputs", "env.json"),
					ResolvedAuth: filepath.Join(bundleRoot, "outputs", "resolved-auth.json"),
				},
			}
			tt.mutate(m)
			extra := tt.extra
			if extra == nil {
				extra = []string{extraRoot}
			}
			err := validateManifestPaths(m, bundleRoot, home, extra...)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateManifestPaths() error = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(err.Error(), "escapes allowed roots") {
				t.Errorf("expected 'escapes allowed roots' in error, got: %v", err)
			}
		})
	}
}

func TestValidateManifestPaths_SymlinkContainment(t *testing.T) {
	base := t.TempDir()
	realHome := filepath.Join(base, "real-home")
	bundleRoot := filepath.Join(realHome, ".scion", "harness")
	extraRoot := filepath.Join(base, "mem", "outputs")
	outside := filepath.Join(base, "outside")

	for _, dir := range []string{
		filepath.Join(bundleRoot, "inputs"),
		filepath.Join(bundleRoot, "outputs"),
		extraRoot,
		outside,
	} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}

	// Symlinked home root pointing to realHome (valid layout).
	homeLink := filepath.Join(base, "home-link")
	if err := os.Symlink(realHome, homeLink); err != nil {
		t.Fatal(err)
	}
	bundleViaHomeLink := filepath.Join(homeLink, ".scion", "harness")

	// Symlink inside outputs pointing to another directory inside home (valid).
	internalTarget := filepath.Join(realHome, "internal-out")
	if err := os.MkdirAll(internalTarget, 0755); err != nil {
		t.Fatal(err)
	}
	internalLink := filepath.Join(bundleRoot, "outputs", "internal")
	if err := os.Symlink(internalTarget, internalLink); err != nil {
		t.Fatal(err)
	}

	// Symlink inside outputs pointing outside all allowed roots (rejected).
	outsideDirLink := filepath.Join(bundleRoot, "outputs", "escape-dir")
	if err := os.Symlink(outside, outsideDirLink); err != nil {
		t.Fatal(err)
	}

	// Symlinked file inside inputs pointing outside (rejected).
	outsideFile := filepath.Join(outside, "data.json")
	writeTestFile(t, outsideFile, `{}`)
	outsideFileLink := filepath.Join(bundleRoot, "inputs", "escape.json")
	if err := os.Symlink(outsideFile, outsideFileLink); err != nil {
		t.Fatal(err)
	}

	// Symlinked bundle dir pointing outside (rejected).
	outsideBundleLink := filepath.Join(realHome, ".scion", "escape-bundle")
	if err := os.Symlink(outside, outsideBundleLink); err != nil {
		t.Fatal(err)
	}

	// Dangling symlink inside outputs pointing to a non-existent outside path (rejected).
	danglingLink := filepath.Join(bundleRoot, "outputs", "dangling.json")
	if err := os.Symlink(filepath.Join(outside, "missing.json"), danglingLink); err != nil {
		t.Fatal(err)
	}

	// Dangling directory symlink inside outputs pointing to a missing outside dir (rejected).
	danglingDirLink := filepath.Join(bundleRoot, "outputs", "dangling-dir")
	if err := os.Symlink(filepath.Join(outside, "missing-dir"), danglingDirLink); err != nil {
		t.Fatal(err)
	}

	// Relative symlink inside outputs resolving outside allowed roots (rejected).
	relOutsideLink := filepath.Join(bundleRoot, "outputs", "rel-outside")
	if err := os.Symlink(filepath.Join("..", "..", "..", "..", "outside"), relOutsideLink); err != nil {
		t.Fatal(err)
	}

	// Symlink loop inside outputs (rejected).
	loopA := filepath.Join(bundleRoot, "outputs", "loop-a")
	loopB := filepath.Join(bundleRoot, "outputs", "loop-b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		bundleRoot string
		home       string
		extraRoots []string
		chdir      string
		mutate     func(m *containerProvisionManifest)
		wantErr    bool
		wantSubstr string
	}{
		{
			name:       "standard existing and non-existent paths under bundle and extra root",
			bundleRoot: bundleRoot,
			home:       realHome,
			extraRoots: []string{extraRoot},
			mutate: func(m *containerProvisionManifest) {
				m.Inputs["auth_candidates"] = filepath.Join(bundleRoot, "inputs", "auth-candidates.json")
				m.Outputs.Env = filepath.Join(extraRoot, "env.json")
				m.Outputs.ResolvedAuth = filepath.Join(bundleRoot, "outputs", "resolved-auth.json")
				m.Outputs.Status = filepath.Join(bundleRoot, "outputs", "status.json")
			},
		},
		{
			name:       "symlinked home root preserves identical paths",
			bundleRoot: bundleViaHomeLink,
			home:       homeLink,
			extraRoots: []string{extraRoot},
			mutate: func(m *containerProvisionManifest) {
				m.HarnessBundleDir = bundleViaHomeLink
				m.AgentHome = homeLink
				m.Inputs["auth_candidates"] = filepath.Join(bundleViaHomeLink, "inputs", "auth-candidates.json")
				m.Outputs.Env = filepath.Join(bundleViaHomeLink, "outputs", "env.json")
			},
		},
		{
			name:       "symlink inside bundle resolving within home is accepted",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = filepath.Join(internalLink, "env.json")
			},
		},
		{
			name:       "symlinked directory pointing outside is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = filepath.Join(outsideDirLink, "env.json")
			},
			wantErr:    true,
			wantSubstr: "escapes allowed roots",
		},
		{
			name:       "symlinked input file pointing outside is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Inputs["auth_candidates"] = outsideFileLink
			},
			wantErr:    true,
			wantSubstr: "escapes allowed roots",
		},
		{
			name:       "symlinked bundle dir pointing outside is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.HarnessBundleDir = outsideBundleLink
			},
			wantErr:    true,
			wantSubstr: "escapes allowed roots",
		},
		{
			name:       "dangling symlink under outputs is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = danglingLink
			},
			wantErr:    true,
			wantSubstr: "escapes allowed roots",
		},
		{
			name:       "dangling symlink with missing tail is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = filepath.Join(danglingDirLink, "sub", "env.json")
			},
			wantErr:    true,
			wantSubstr: "escapes allowed roots",
		},
		{
			name:       "relative symlink pointing outside is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = filepath.Join(relOutsideLink, "env.json")
			},
			wantErr:    true,
			wantSubstr: "escapes allowed roots",
		},
		{
			name:       "symlink loop under outputs is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = filepath.Join(loopA, "env.json")
			},
			wantErr:    true,
			wantSubstr: "escapes allowed roots",
		},
		{
			name:       "dot-dot component escape is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = filepath.Join(bundleRoot, "..", "..", "..", "outside", "env.json")
			},
			wantErr:    true,
			wantSubstr: "escapes allowed roots",
		},
		{
			name:       "symlink followed by dot-dot in output path is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = outsideDirLink + "/../target.json"
			},
			wantErr:    true,
			wantSubstr: "contains '..'",
		},
		{
			name:       "dangling symlink followed by dot-dot in output path is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = danglingDirLink + "/../env.json"
			},
			wantErr:    true,
			wantSubstr: "contains '..'",
		},
		{
			name:       "symlink followed by dot-dot in input path is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Inputs["auth_candidates"] = outsideDirLink + "/../target.json"
			},
			wantErr:    true,
			wantSubstr: "contains '..'",
		},
		{
			name:       "raw dot-dot component in bundle dir is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.HarnessBundleDir = bundleRoot + "/outputs/.."
			},
			wantErr:    true,
			wantSubstr: "contains '..'",
		},
		{
			name:       "dot-dot substring inside output filename is accepted",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = filepath.Join(bundleRoot, "outputs", "env..v2.json")
			},
		},
		{
			name:       "absolute path outside roots is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Status = filepath.Join(outside, "status.json")
			},
			wantErr:    true,
			wantSubstr: "escapes allowed roots",
		},
		{
			name:       "relative path is rejected even when cwd is bundleRoot",
			bundleRoot: bundleRoot,
			home:       realHome,
			chdir:      bundleRoot,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = "outputs/env.json"
			},
			wantErr:    true,
			wantSubstr: "must be absolute",
		},
		{
			name:       "NUL byte in output path is rejected",
			bundleRoot: bundleRoot,
			home:       realHome,
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = filepath.Join(bundleRoot, "outputs", "env\x00.json")
			},
			wantErr:    true,
			wantSubstr: "invalid",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.chdir != "" {
				t.Chdir(tt.chdir)
			}
			m := &containerProvisionManifest{
				HarnessBundleDir: tt.bundleRoot,
				AgentHome:        tt.home,
				AgentWorkspace:   "/workspace",
				Inputs:           map[string]string{},
				Outputs: containerOutputs{
					Env:          filepath.Join(tt.bundleRoot, "outputs", "env.json"),
					ResolvedAuth: filepath.Join(tt.bundleRoot, "outputs", "resolved-auth.json"),
				},
			}
			tt.mutate(m)
			beforeBundle := m.HarnessBundleDir
			beforeEnv := m.Outputs.Env
			beforeHome := m.AgentHome
			beforeWorkspace := m.AgentWorkspace

			err := validateManifestPaths(m, tt.bundleRoot, tt.home, tt.extraRoots...)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateManifestPaths() error = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.wantErr && tt.wantSubstr != "" && !strings.Contains(err.Error(), tt.wantSubstr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tt.wantSubstr)
			}
			// Validation must not alter manifest paths.
			if m.HarnessBundleDir != beforeBundle || m.Outputs.Env != beforeEnv ||
				m.AgentHome != beforeHome || m.AgentWorkspace != beforeWorkspace {
				t.Errorf("validateManifestPaths mutated manifest paths")
			}
		})
	}
}

func TestValidateManifestPaths_AgentHomeAndWorkspace(t *testing.T) {
	home := "/home/scion"
	bundleRoot := "/home/scion/.scion/harness"

	tests := []struct {
		name       string
		agentHome  string
		workspace  string
		wantErr    bool
		wantSubstr string
	}{
		{
			name:      "empty fields are allowed",
			agentHome: "",
			workspace: "",
		},
		{
			name:      "standard container home and workspace",
			agentHome: "/home/scion",
			workspace: "/workspace",
		},
		{
			name:      "worktree workspace under repo-root",
			agentHome: "/home/scion",
			workspace: "/repo-root/.scion/agents/dev/workspace",
		},
		{
			name:      "nfs worktree workspace under repo-root",
			agentHome: "/home/scion",
			workspace: "/repo-root/worktrees/agent-1",
		},
		{
			name:      "host-side agent_home from Provision",
			agentHome: "/Users/alice/.scion/projects/p/agents/dev/home",
			workspace: "/workspace",
		},
		{
			name:      "dot-dot substring inside component name is allowed",
			agentHome: "/home/user..1",
			workspace: "/repo-root/worktrees/agent..1",
		},
		{
			name:       "relative agent_home is rejected",
			agentHome:  "home/scion",
			workspace:  "/workspace",
			wantErr:    true,
			wantSubstr: "agent_home",
		},
		{
			name:       "agent_home with dot-dot component is rejected",
			agentHome:  "/home/scion/../other",
			workspace:  "/workspace",
			wantErr:    true,
			wantSubstr: "agent_home",
		},
		{
			name:       "agent_home with trailing dot-dot component is rejected",
			agentHome:  "/home/scion/..",
			workspace:  "/workspace",
			wantErr:    true,
			wantSubstr: "agent_home",
		},
		{
			name:       "agent_home with NUL byte is rejected",
			agentHome:  "/home/scion\x00",
			workspace:  "/workspace",
			wantErr:    true,
			wantSubstr: "agent_home",
		},
		{
			name:       "relative agent_workspace is rejected",
			agentHome:  "/home/scion",
			workspace:  "workspace",
			wantErr:    true,
			wantSubstr: "agent_workspace",
		},
		{
			name:       "agent_workspace with dot-dot component is rejected",
			agentHome:  "/home/scion",
			workspace:  "/workspace/../etc",
			wantErr:    true,
			wantSubstr: "agent_workspace",
		},
		{
			name:       "agent_workspace with leading dot-dot is rejected",
			agentHome:  "/home/scion",
			workspace:  "../workspace",
			wantErr:    true,
			wantSubstr: "agent_workspace",
		},
		{
			name:       "agent_workspace with NUL byte is rejected",
			agentHome:  "/home/scion",
			workspace:  "/workspace/\x00sub",
			wantErr:    true,
			wantSubstr: "agent_workspace",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &containerProvisionManifest{
				HarnessBundleDir: bundleRoot,
				AgentHome:        tt.agentHome,
				AgentWorkspace:   tt.workspace,
				Inputs:           map[string]string{},
				Outputs: containerOutputs{
					Env: filepath.Join(bundleRoot, "outputs", "env.json"),
				},
			}
			err := validateManifestPaths(m, bundleRoot, home)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateManifestPaths() error = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.wantErr && tt.wantSubstr != "" && !strings.Contains(err.Error(), tt.wantSubstr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tt.wantSubstr)
			}
		})
	}
}

func TestValidateManifestPaths_ProvisionerCommand(t *testing.T) {
	home := "/home/scion"
	bundleRoot := "/home/scion/.scion/harness"

	tests := []struct {
		name    string
		cmd0    string
		wantErr bool
	}{
		{name: "bare binary name", cmd0: "python3"},
		{name: "absolute binary path", cmd0: "/usr/bin/python3"},
		{name: "script in bundle", cmd0: "/home/scion/.scion/harness/provision.py"},
		{name: "double dot inside bare name", cmd0: "foo..bar"},
		{name: "short double dot name", cmd0: "a..b"},
		{name: "double dot inside path component", cmd0: "/usr/local/bin/my..tool"},
		{name: "leading double dot in component name", cmd0: "/opt/..hidden/run.sh"},
		{name: "trailing double dot in component name", cmd0: "tool.."},
		{name: "bare dot-dot rejected", cmd0: "..", wantErr: true},
		{name: "leading dot-dot component rejected", cmd0: "../provision.py", wantErr: true},
		{name: "middle dot-dot component rejected", cmd0: "/usr/bin/../sbin/tool", wantErr: true},
		{name: "relative middle dot-dot rejected", cmd0: "a/../b", wantErr: true},
		{name: "trailing dot-dot component rejected", cmd0: "/home/scion/..", wantErr: true},
		{name: "NUL byte rejected", cmd0: "/usr/bin/python3\x00", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &containerProvisionManifest{
				HarnessBundleDir: bundleRoot,
				HarnessConfig: containerHarnessCfg{
					Harness: "test",
					Provisioner: &containerProvisioner{
						Command: []string{tt.cmd0},
					},
				},
				Inputs: map[string]string{},
				Outputs: containerOutputs{
					Env: filepath.Join(bundleRoot, "outputs", "env.json"),
				},
			}
			err := validateManifestPaths(m, bundleRoot, home)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateManifestPaths(cmd0=%q) error = %v, wantErr = %v", tt.cmd0, err, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(err.Error(), "provisioner.command[0]") {
				t.Errorf("error = %q, want provisioner.command[0]", err.Error())
			}
		})
	}
}

func TestRunHarnessProvision_SymlinkedHomeRootWritesIdenticalPath(t *testing.T) {
	base := t.TempDir()
	realHome := filepath.Join(base, "real-home")
	if err := os.MkdirAll(filepath.Join(realHome, ".scion", "harness", "outputs"), 0755); err != nil {
		t.Fatal(err)
	}
	homeLink := filepath.Join(base, "home-link")
	if err := os.Symlink(realHome, homeLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeLink)

	bundle := filepath.Join(homeLink, ".scion", "harness")
	envOut := filepath.Join(bundle, "outputs", "env.json")
	scriptPath := filepath.Join(bundle, "provision.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nprintf '{\"K\":\"v\"}\\n' > \""+envOut+"\"\nexit 0\n")
	if err := os.Chmod(scriptPath, 0755); err != nil {
		t.Fatal(err)
	}

	manifest := baseManifest(t, homeLink, scriptPath)
	manifest.AgentWorkspace = "/workspace"
	manifestPath := writeManifest(t, bundle, manifest)

	if err := runHarnessProvision(context.Background(), manifestPath); err != nil {
		t.Fatalf("runHarnessProvision with symlinked home: %v", err)
	}
	if _, err := os.Stat(envOut); err != nil {
		t.Errorf("expected output at %s: %v", envOut, err)
	}
}

func TestRunHarnessProvision_TimesOut(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(bundle, 0755); err != nil {
		t.Fatal(err)
	}

	scriptPath := filepath.Join(bundle, "sleep.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nsleep 5\nexit 0\n")
	_ = os.Chmod(scriptPath, 0755)

	manifest := baseManifest(t, home, scriptPath)
	manifest.HarnessConfig.Provisioner.Timeout = "100ms"
	manifestPath := writeManifest(t, bundle, manifest)

	err := runHarnessProvision(context.Background(), manifestPath)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "timed out") && !strings.Contains(err.Error(), "signal") {
		t.Errorf("unexpected error (want timed out/signal): %v", err)
	}
}

func TestRunHarnessProvision_RejectsUnknownSchemaVersion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(bundle, 0755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(bundle, "noop.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nexit 0\n")
	_ = os.Chmod(scriptPath, 0755)

	manifest := baseManifest(t, home, scriptPath)
	manifest.SchemaVersion = 99
	manifestPath := writeManifest(t, bundle, manifest)

	err := runHarnessProvision(context.Background(), manifestPath)
	if err == nil || !strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("expected schema_version error, got %v", err)
	}
}

func TestRunHarnessProvision_RejectsMissingProvisioner(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(bundle, 0755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(bundle, "noop.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nexit 0\n")
	_ = os.Chmod(scriptPath, 0755)

	manifest := baseManifest(t, home, scriptPath)
	manifest.HarnessConfig.Provisioner = nil
	manifestPath := writeManifest(t, bundle, manifest)

	err := runHarnessProvision(context.Background(), manifestPath)
	if err == nil || !strings.Contains(err.Error(), "provisioner block") {
		t.Fatalf("expected missing provisioner error, got %v", err)
	}
}

func TestRunHarnessProvision_InvalidEnvJSONFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(filepath.Join(bundle, "outputs"), 0755); err != nil {
		t.Fatal(err)
	}
	envOut := filepath.Join(bundle, "outputs", "env.json")
	scriptPath := filepath.Join(bundle, "writebad.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nprintf 'not-json' > \""+envOut+"\"\nexit 0\n")
	_ = os.Chmod(scriptPath, 0755)

	manifest := baseManifest(t, home, scriptPath)
	manifestPath := writeManifest(t, bundle, manifest)

	err := runHarnessProvision(context.Background(), manifestPath)
	if err == nil || !strings.Contains(err.Error(), "invalid env output") {
		t.Fatalf("expected env validation error, got %v", err)
	}
}

func TestRunHarnessProvision_PropagatesScriptStderr(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(bundle, 0755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(bundle, "fail.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\necho boom >&2\nexit 1\n")
	_ = os.Chmod(scriptPath, 0755)

	manifest := baseManifest(t, home, scriptPath)
	manifestPath := writeManifest(t, bundle, manifest)

	err := runHarnessProvision(context.Background(), manifestPath)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected stderr in error, got %v", err)
	}
}

func TestRunHarnessProvision_ExitCodeTwoIsUnsupported(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(bundle, 0755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(bundle, "unsupported.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nexit 2\n")
	_ = os.Chmod(scriptPath, 0755)

	manifest := baseManifest(t, home, scriptPath)
	manifestPath := writeManifest(t, bundle, manifest)

	err := runHarnessProvision(context.Background(), manifestPath)
	if err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("expected unsupported command error, got %v", err)
	}
}

func TestRunHarnessProvision_ResolvesHomePrefixInManifestPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(filepath.Join(bundle, "outputs"), 0755); err != nil {
		t.Fatal(err)
	}
	envOut := filepath.Join(bundle, "outputs", "env.json")
	authOut := filepath.Join(bundle, "outputs", "resolved-auth.json")

	scriptPath := filepath.Join(bundle, "provision.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nprintf '{\"ANTHROPIC_API_KEY\":{\"from_file\":\"/tmp/x\"}}\\n' > \""+envOut+"\"\nprintf '{\"method\":\"api-key\"}\\n' > \""+authOut+"\"\nexit 0\n")
	if err := os.Chmod(scriptPath, 0755); err != nil {
		t.Fatal(err)
	}

	// Build manifest with literal $HOME paths, matching what the host-side
	// containerBundlePath() produces for container portability.
	manifest := containerProvisionManifest{
		SchemaVersion:    1,
		Command:          "provision",
		AgentName:        "agent",
		AgentHome:        "$HOME",
		AgentWorkspace:   "$HOME/workspace",
		HarnessBundleDir: "$HOME/.scion/harness",
		HarnessConfig: containerHarnessCfg{
			Harness: "test",
			Provisioner: &containerProvisioner{
				Type:             "container-script",
				InterfaceVersion: 1,
				Command:          []string{scriptPath},
				Timeout:          "5s",
			},
		},
		Inputs: map[string]string{},
		Outputs: containerOutputs{
			Env:          "$HOME/.scion/harness/outputs/env.json",
			ResolvedAuth: "$HOME/.scion/harness/outputs/resolved-auth.json",
		},
		Platform: map[string]string{"goos": "linux"},
	}
	manifestPath := writeManifest(t, bundle, manifest)

	if err := runHarnessProvision(context.Background(), manifestPath); err != nil {
		t.Fatalf("runHarnessProvision with $HOME paths: %v", err)
	}

	for _, want := range []string{envOut, authOut} {
		if _, err := os.Stat(want); err != nil {
			t.Errorf("missing output %s: %v", want, err)
		}
	}
}

func TestResolveManifestHomePaths(t *testing.T) {
	m := &containerProvisionManifest{
		HarnessBundleDir: "$HOME/.scion/harness",
		AgentHome:        "$HOME",
		AgentWorkspace:   "$HOME/workspace",
		Outputs: containerOutputs{
			Env:          "$HOME/.scion/harness/outputs/env.json",
			ResolvedAuth: "$HOME/.scion/harness/outputs/resolved-auth.json",
			Status:       "$HOME/.scion/harness/outputs/status.json",
		},
		Inputs: map[string]string{
			"auth_candidates": "$HOME/.scion/harness/inputs/auth-candidates.json",
		},
	}

	t.Setenv("HOME", "/home/scion")
	resolveManifestHomePaths(m, "/home/scion")

	if m.HarnessBundleDir != "/home/scion/.scion/harness" {
		t.Errorf("HarnessBundleDir = %q, want /home/scion/.scion/harness", m.HarnessBundleDir)
	}
	if m.AgentHome != "/home/scion" {
		t.Errorf("AgentHome = %q, want /home/scion", m.AgentHome)
	}
	if m.Outputs.Env != "/home/scion/.scion/harness/outputs/env.json" {
		t.Errorf("Outputs.Env = %q", m.Outputs.Env)
	}
	if m.Inputs["auth_candidates"] != "/home/scion/.scion/harness/inputs/auth-candidates.json" {
		t.Errorf("Inputs[auth_candidates] = %q", m.Inputs["auth_candidates"])
	}
}

func TestResolveManifestHomePaths_PreservesDotDotForValidation(t *testing.T) {
	home := t.TempDir()
	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(filepath.Join(bundle, "outputs"), 0755); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		mutate     func(m *containerProvisionManifest)
		wantErr    bool
		wantSubstr string
	}{
		{
			name: "agent_home with $HOME dot-dot is rejected",
			mutate: func(m *containerProvisionManifest) {
				m.AgentHome = "$HOME/../../etc"
			},
			wantErr:    true,
			wantSubstr: "agent_home",
		},
		{
			name: "agent_workspace with $HOME dot-dot is rejected",
			mutate: func(m *containerProvisionManifest) {
				m.AgentWorkspace = "$HOME/../../etc"
			},
			wantErr:    true,
			wantSubstr: "agent_workspace",
		},
		{
			name: "outputs.env with $HOME dot-dot is rejected",
			mutate: func(m *containerProvisionManifest) {
				m.Outputs.Env = "$HOME/.scion/harness/outputs/sub/../env.json"
			},
			wantErr:    true,
			wantSubstr: "contains '..'",
		},
		{
			name: "dot-dot substring under $HOME is accepted",
			mutate: func(m *containerProvisionManifest) {
				m.AgentWorkspace = "$HOME/work..dir"
				m.Outputs.Env = "$HOME/.scion/harness/outputs/env..v2.json"
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &containerProvisionManifest{
				HarnessBundleDir: "$HOME/.scion/harness",
				AgentHome:        "$HOME",
				AgentWorkspace:   "/workspace",
				Inputs:           map[string]string{},
				Outputs: containerOutputs{
					Env: "$HOME/.scion/harness/outputs/env.json",
				},
			}
			tt.mutate(m)
			resolveManifestHomePaths(m, home)
			err := validateManifestPaths(m, bundle, home)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateManifestPaths() error = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.wantErr && tt.wantSubstr != "" && !strings.Contains(err.Error(), tt.wantSubstr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tt.wantSubstr)
			}
		})
	}
}

func TestScrubSecrets_RedactsAuthCandidateValues(t *testing.T) {
	home := t.TempDir()
	bundle := filepath.Join(home, ".scion", "harness")
	if err := os.MkdirAll(filepath.Join(bundle, "inputs"), 0755); err != nil {
		t.Fatal(err)
	}
	candidatesPath := filepath.Join(bundle, "inputs", "auth-candidates.json")
	writeTestFile(t, candidatesPath, `{"env_vars":["sk-secret-value-here"]}`)

	m := &containerProvisionManifest{
		Inputs: map[string]string{"auth_candidates": candidatesPath},
	}
	scrubbed := scrubSecrets("the value sk-secret-value-here was leaked", m)
	if strings.Contains(scrubbed, "sk-secret-value-here") {
		t.Errorf("secret not redacted: %q", scrubbed)
	}
	if !strings.Contains(scrubbed, "[REDACTED]") {
		t.Errorf("missing redaction marker: %q", scrubbed)
	}
}

// TestRunHarnessProvision_HarnessOutputsDirEnv checks that with
// SCION_HARNESS_OUTPUTS_DIR set the provisioner sees the variable and its
// outputs are validated there, and the bundle's outputs/ is not used.
func TestRunHarnessProvision_HarnessOutputsDirEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		wantErr string
	}{{"valid", `{"K":"v"}`, ""}, {"invalid", "not-json", "invalid env output"}} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			memRoot := t.TempDir()
			t.Cleanup(hooks.SetHarnessDirsRootForTest(memRoot))
			outDir := filepath.Join(memRoot, "outputs")
			t.Setenv("SCION_HARNESS_OUTPUTS_DIR", outDir)
			t.Setenv("SCION_HARNESS_SECRETS_DIR", "")

			bundle := filepath.Join(home, ".scion", "harness")
			scriptPath := filepath.Join(bundle, "provision.sh")
			writeTestFile(t, scriptPath, "#!/bin/sh\nmkdir -p \"$SCION_HARNESS_OUTPUTS_DIR\"\nprintf '"+tc.content+"' > \"$SCION_HARNESS_OUTPUTS_DIR/env.json\"\nexit 0\n")
			if err := os.Chmod(scriptPath, 0755); err != nil {
				t.Fatal(err)
			}
			manifestPath := writeManifest(t, bundle, baseManifest(t, home, scriptPath))

			err := runHarnessProvision(context.Background(), manifestPath)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("runHarnessProvision: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if _, err := os.Stat(filepath.Join(outDir, "env.json")); err != nil {
				t.Errorf("output not in SCION_HARNESS_OUTPUTS_DIR: %v", err)
			}
			if _, err := os.Stat(filepath.Join(bundle, "outputs")); err == nil {
				t.Error("bundle outputs/ was used")
			}
		})
	}
}

func TestRunHarnessProvision_RelativeHarnessDirRejected(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SCION_HARNESS_OUTPUTS_DIR", "outputs")
	bundle := filepath.Join(home, ".scion", "harness")
	scriptPath := filepath.Join(bundle, "noop.sh")
	writeTestFile(t, scriptPath, "#!/bin/sh\nexit 0\n")
	_ = os.Chmod(scriptPath, 0755)
	err := runHarnessProvision(context.Background(), writeManifest(t, bundle, baseManifest(t, home, scriptPath)))
	if err == nil || !strings.Contains(err.Error(), "SCION_HARNESS_OUTPUTS_DIR must be an absolute path") {
		t.Fatalf("err = %v", err)
	}
}

// TestRunHarnessProvision_HarnessDirOutsideMemDirRejected checks that a
// directory override outside the in-memory directory stops provisioning
// before the provisioner runs.
func TestRunHarnessProvision_HarnessDirOutsideMemDirRejected(t *testing.T) {
	for _, tc := range []struct{ env, value string }{
		{"SCION_HARNESS_OUTPUTS_DIR", "/"},
		{"SCION_HARNESS_OUTPUTS_DIR", "/etc"},
		{"SCION_HARNESS_SECRETS_DIR", "/run/scion/mem/../agent-secrets"},
		{"SCION_HARNESS_SECRETS_DIR", "/run/scion/memx"},
	} {
		t.Run(tc.env+"="+tc.value, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("SCION_HARNESS_OUTPUTS_DIR", "")
			t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
			t.Setenv(tc.env, tc.value)
			bundle := filepath.Join(home, ".scion", "harness")
			ran := filepath.Join(home, "ran")
			scriptPath := filepath.Join(bundle, "touch.sh")
			writeTestFile(t, scriptPath, "#!/bin/sh\ntouch '"+ran+"'\nexit 0\n")
			_ = os.Chmod(scriptPath, 0755)
			err := runHarnessProvision(context.Background(), writeManifest(t, bundle, baseManifest(t, home, scriptPath)))
			if err == nil || !strings.Contains(err.Error(), tc.env+" must be a directory below /run/scion/mem") {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Stat(ran); err == nil {
				t.Error("provisioner ran")
			}
		})
	}
}

// TestScrubSecrets_HarnessSecretsDir checks that staged secret values are
// read from the bundle's secrets/ always, and also from
// SCION_HARNESS_SECRETS_DIR when it is set.
func TestScrubSecrets_HarnessSecretsDir(t *testing.T) {
	home := t.TempDir()
	bundle := filepath.Join(home, ".scion", "harness")
	memRoot := t.TempDir()
	t.Cleanup(hooks.SetHarnessDirsRootForTest(memRoot))
	memDir := filepath.Join(memRoot, "harness-secrets")
	writeTestFile(t, filepath.Join(bundle, "secrets", "A"), "bundle-secret-value\n")
	writeTestFile(t, filepath.Join(memDir, "A"), "memory-secret-value\n")
	m := &containerProvisionManifest{HarnessBundleDir: bundle}
	const line = "bundle-secret-value memory-secret-value"

	t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
	if got := scrubSecrets(line, m); got != "[REDACTED] memory-secret-value" {
		t.Errorf("unset: %q", got)
	}
	t.Setenv("SCION_HARNESS_SECRETS_DIR", memDir)
	if got := scrubSecrets(line, m); got != "[REDACTED] [REDACTED]" {
		t.Errorf("set: %q", got)
	}
	t.Setenv("SCION_HARNESS_SECRETS_DIR", "/etc")
	if got := scrubSecrets(line, m); got != "[REDACTED] memory-secret-value" {
		t.Errorf("rejected override: %q", got)
	}
}

// A multi-line staged file is masked as a whole and line by line, so a
// single line of it in the output is masked too.
func TestScrubSecrets_MultiLineStagedFileMasksEachLine(t *testing.T) {
	t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
	bundle := filepath.Join(t.TempDir(), ".scion", "harness")
	writeTestFile(t, filepath.Join(bundle, "secrets", "A"),
		"placeholder-line-one-value\n  placeholder-line-two-value \r\n\n")
	m := &containerProvisionManifest{HarnessBundleDir: bundle}

	if got := scrubSecrets("found placeholder-line-two-value in config", m); got != "found [REDACTED] in config" {
		t.Errorf("single line: %q", got)
	}
	whole := "placeholder-line-one-value\n  placeholder-line-two-value"
	if got := scrubSecrets("dump: "+whole+" end", m); got != "dump: [REDACTED] end" {
		t.Errorf("whole value: %q", got)
	}
}

// A staged value shorter than minMaskLen cannot be masked in place, so the
// output is omitted when it occurs there, and left alone when it does not.
func TestScrubSecrets_ShortStagedValueOmitsOutput(t *testing.T) {
	t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
	bundle := filepath.Join(t.TempDir(), ".scion", "harness")
	writeTestFile(t, filepath.Join(bundle, "secrets", "SHORT"), "plv-1x\n")
	writeTestFile(t, filepath.Join(bundle, "secrets", "LONG"), "placeholder-value-1")
	m := &containerProvisionManifest{HarnessBundleDir: bundle}

	if got := scrubSecrets("auth failed for plv-1x", m); got != provisionerOutputOmitted {
		t.Errorf("short value present: %q", got)
	}
	if got := scrubSecrets("auth failed: placeholder-value-1", m); got != "auth failed: [REDACTED]" {
		t.Errorf("short value absent: %q", got)
	}
}

// A short line of a multi-line staged file is handled like a short value.
func TestScrubSecrets_ShortLineOfMultiLineFileOmitsOutput(t *testing.T) {
	t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
	bundle := filepath.Join(t.TempDir(), ".scion", "harness")
	writeTestFile(t, filepath.Join(bundle, "secrets", "A"), "placeholder-user-value\nplv-2y\n")
	m := &containerProvisionManifest{HarnessBundleDir: bundle}

	if got := scrubSecrets("password plv-2y rejected", m); got != provisionerOutputOmitted {
		t.Errorf("short line present: %q", got)
	}
}

// Punctuation-only lines of a pretty-printed JSON staged file are skipped:
// a brace in the output does not omit it, and the lines holding the secret
// are still masked.
func TestScrubSecrets_JSONStagedFileSkipsPunctuationLines(t *testing.T) {
	t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
	bundle := filepath.Join(t.TempDir(), ".scion", "harness")
	writeTestFile(t, filepath.Join(bundle, "secrets", "AUTH"),
		"{\n  \"tokens\": {\n    \"access_token\": \"placeholder-token-value-1\"\n  },\n  \"items\": [\n    \"placeholder-item-value-2\"\n  ]\n}\n")
	m := &containerProvisionManifest{HarnessBundleDir: bundle}

	in := `parsed {"mode": 1} and [] then saw "access_token": "placeholder-token-value-1" and "placeholder-item-value-2"`
	want := `parsed {"mode": 1} and [] then saw [REDACTED] and [REDACTED]`
	if got := scrubSecrets(in, m); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// When one staged value contains another, the longer one is masked whole
// rather than leaving the rest of it behind.
func TestScrubSecrets_LongerStagedValueMaskedFirst(t *testing.T) {
	t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
	bundle := filepath.Join(t.TempDir(), ".scion", "harness")
	writeTestFile(t, filepath.Join(bundle, "secrets", "A"), "placeholder-value-1")
	writeTestFile(t, filepath.Join(bundle, "secrets", "B"), "placeholder-value-1-extended")
	m := &containerProvisionManifest{HarnessBundleDir: bundle}

	if got := scrubSecrets("saw placeholder-value-1-extended here", m); got != "saw [REDACTED] here" {
		t.Errorf("got %q", got)
	}
}

// Staged values are trimmed like lines; a whitespace-only value is ignored
// rather than omitting any output that contains a space.
func TestScrubSecrets_StagedValuesAreTrimmed(t *testing.T) {
	t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
	bundle := filepath.Join(t.TempDir(), ".scion", "harness")
	writeTestFile(t, filepath.Join(bundle, "secrets", "A"), "  placeholder-value-1 \n")
	writeTestFile(t, filepath.Join(bundle, "secrets", "B"), "   \n")
	m := &containerProvisionManifest{HarnessBundleDir: bundle}

	if got := scrubSecrets("saw placeholder-value-1.", m); got != "saw [REDACTED]." {
		t.Errorf("got %q", got)
	}
}

// A staged file whose lines are separated by lone CRs is masked line by
// line too.
func TestScrubSecrets_CROnlyStagedFileMasksEachLine(t *testing.T) {
	t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
	bundle := filepath.Join(t.TempDir(), ".scion", "harness")
	writeTestFile(t, filepath.Join(bundle, "secrets", "A"), "placeholder-line-one-value\rplaceholder-line-two-value\r")
	m := &containerProvisionManifest{HarnessBundleDir: bundle}

	if got := scrubSecrets("saw placeholder-line-one-value and placeholder-line-two-value", m); got != "saw [REDACTED] and [REDACTED]" {
		t.Errorf("got %q", got)
	}
}

// A staged value that mixes CRLF, lone CR and LF, including the \r\r\n and
// \n\r edges, is split into each of its lines, none lost or merged, and is
// also masked whole.
func TestScrubSecrets_MixedLineEndingsStagedFileMasksEachLine(t *testing.T) {
	t.Setenv("SCION_HARNESS_SECRETS_DIR", "")
	bundle := filepath.Join(t.TempDir(), ".scion", "harness")
	lines := []string{
		"placeholder-line-one-value",
		"placeholder-line-two-value",
		"placeholder-line-three-value",
		"placeholder-line-four-value",
		"placeholder-line-five-value",
		"placeholder-line-six-value",
	}
	value := lines[0] + "\r\n" + lines[1] + "\r" + lines[2] + "\n" + lines[3] + "\r\r\n" +
		lines[4] + "\n\r" + "  },\r\n" + lines[5] + "\n"
	writeTestFile(t, filepath.Join(bundle, "secrets", "A"), value)
	m := &containerProvisionManifest{HarnessBundleDir: bundle}

	in := "saw " + strings.Join(lines, " | ") + " | },"
	want := "saw " + strings.TrimSuffix(strings.Repeat("[REDACTED] | ", len(lines)), " | ") + " | },"
	if got := scrubSecrets(in, m); got != want {
		t.Errorf("lines: got %q, want %q", got, want)
	}
	if got := scrubSecrets("dump: "+strings.TrimSpace(value)+" end", m); got != "dump: [REDACTED] end" {
		t.Errorf("whole value: %q", got)
	}
}

func TestMinimalEnv_PythonHardening(t *testing.T) {
	home := t.TempDir()
	m := &containerProvisionManifest{
		AgentName:        "test-agent",
		AgentHome:        home,
		AgentWorkspace:   "/workspace",
		HarnessBundleDir: filepath.Join(home, ".scion", "harness"),
	}
	m.HarnessConfig.Harness = "claude"
	env := minimalEnv(home, m)
	for _, want := range []string{"PYTHONNOUSERSITE=1", "PYTHONDONTWRITEBYTECODE=1"} {
		found := false
		for _, entry := range env {
			if entry == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("minimalEnv missing %q", want)
		}
	}
}
