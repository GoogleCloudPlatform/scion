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
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractPromptPaths(t *testing.T) {
	tests := []struct {
		name   string
		prompt string
		want   []string
	}{
		{
			name:   "empty prompt",
			prompt: "",
			want:   nil,
		},
		{
			name:   "plain prose without paths",
			prompt: "Fix the failing unit tests and report back.",
			want:   nil,
		},
		{
			name:   "relative path with separator and extension",
			prompt: "Fix the bug in cmd/start.go and update docs/spec.md.",
			want:   []string{"cmd/start.go", "docs/spec.md"},
		},
		{
			name:   "relative path with line and column numbers",
			prompt: "Inspect cmd/start.go:42 and pkg/hub/server.go:100:12 for details.",
			want:   []string{"cmd/start.go", "pkg/hub/server.go"},
		},
		{
			name:   "read your brief at absolute shared volume path",
			prompt: "Read your brief at /scion-volumes/scratchpad/projects/p/brief.md and follow it.",
			want:   []string{"/scion-volumes/scratchpad/projects/p/brief.md"},
		},
		{
			name:   "read your brief at extensionless path",
			prompt: "Read your brief at /scion-volumes/scratchpad/projects/p/BRIEF and follow it.",
			want:   []string{"/scion-volumes/scratchpad/projects/p/BRIEF"},
		},
		{
			name:   "read your brief at bare filename with extension",
			prompt: "Read your brief at brief.md and follow it.",
			want:   []string{"brief.md"},
		},
		{
			name:   "bare filename without separator or brief cue is ignored",
			prompt: "Fix the bug in start.go and update README.md.",
			want:   nil,
		},
		{
			name:   "known extensionless filename with separator",
			prompt: "Check build/Makefile and deploy/Dockerfile.",
			want:   []string{"build/Makefile", "deploy/Dockerfile"},
		},
		{
			name:   "backtick wrapped path",
			prompt: "Read `/workspace/docs/plan.md` before starting.",
			want:   []string{"/workspace/docs/plan.md"},
		},
		{
			name:   "markdown link path",
			prompt: "See [the spec](docs/spec.md) and [site](https://example.com/a.md).",
			want:   []string{"docs/spec.md"},
		},
		{
			name:   "urls are ignored",
			prompt: "Compare https://github.com/org/repo/blob/main/cmd/start.go http://localhost:8080/a.json file:///tmp/a.md gs://bucket/obj.txt scion://artifact/123 www.example.com/index.html git@github.com:org/repo.git",
			want:   nil,
		},
		{
			name:   "domain-prefixed go import paths are ignored",
			prompt: "Import github.com/GoogleCloudPlatform/scion/cmd/start.go and golang.org/x/sync/errgroup.go",
			want:   nil,
		},
		{
			name:   "flags are ignored",
			prompt: "Run with --config=docs/cfg.yaml -f --out=/tmp/out.json --type=developer",
			want:   nil,
		},
		{
			name:   "globs templates and ellipsis are ignored",
			prompt: "Update cmd/*.go pkg/hub/... /scion-volumes/... docs/<name>.md ${HOME}/a.md dir/{a,b}.go",
			want:   nil,
		},
		{
			name:   "mentions emails and github refs are ignored",
			prompt: "Ping @scope/pkg.js and user@example.com/a.html for ptone/scion#10831",
			want:   nil,
		},
		{
			name:   "mime types prose alternatives and dates are ignored",
			prompt: "Use application/json or text/plain, answer yes/no on 2026/12/03 for v1/v2.0",
			want:   nil,
		},
		{
			name:   "quoted examples are ignored",
			prompt: `The pattern "foo/bar.md" is illustrative, e.g. 'baz/qux.go' or for example docs/sample.txt.`,
			want:   nil,
		},
		{
			name:   "quoted path after read cue is extracted",
			prompt: `Read your brief at '/scion-volumes/scratchpad/brief.md' and check "docs/plan.md".`,
			want:   []string{"/scion-volumes/scratchpad/brief.md", "docs/plan.md"},
		},
		{
			name:   "creation and output cues are ignored",
			prompt: "Create cmd/new_feature.go, write your report to docs/report.md, and read docs/spec.md.",
			want:   []string{"docs/spec.md"},
		},
		{
			name:   "fenced code blocks are ignored",
			prompt: "Read docs/real.md.\n```bash\ncat /missing/in/fence.md\ncat fake/example.go\n```\n~~~sh\ncat also/ignored.txt\n~~~",
			want:   []string{"docs/real.md"},
		},
		{
			name:   "windows-style paths are extracted",
			prompt: `Read docs\brief.md, .\src\main.go, C:\Users\alice\notes.md, and C:/Users/alice/plan.txt.`,
			want:   []string{`docs\brief.md`, `.\src\main.go`, `C:\Users\alice\notes.md`, `C:/Users/alice/plan.txt`},
		},
		{
			name:   "duplicates are deduplicated preserving order",
			prompt: "Read docs/a.md, then docs/b.md, and re-read docs/a.md.",
			want:   []string{"docs/a.md", "docs/b.md"},
		},
		{
			name:   "tilde home-relative paths are ignored",
			prompt: "Inspect ~/.scion/settings.yaml and ~alice/notes.md.",
			want:   nil,
		},
		{
			name:   "unmatched backticks from backticked commands are trimmed",
			prompt: "Run `hack/hubshard/hubshard.sh -locate TestName` and `cat docs/spec.md`.",
			want:   []string{"hack/hubshard/hubshard.sh", "docs/spec.md"},
		},
		{
			name:   "unmatched quotes and wrapper punctuation are trimmed",
			prompt: "Run \"docs/spec.md -v\", 'docs/plan.md --check', (`docs/a.md`, and `(see docs/b.md)`.",
			want:   []string{"docs/spec.md", "docs/plan.md", "docs/a.md", "docs/b.md"},
		},
		{
			name:   "slash-separated inline code spans are ignored",
			prompt: "Check `go.mod`/`go.sum` and `Dockerfile`/`cloudbuild.yaml`.",
			want:   nil,
		},
		{
			name:   "over-long path token is skipped",
			prompt: "Read docs/" + strings.Repeat("a", 1100) + ".md",
			want:   nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := extractPromptPaths(tc.prompt)
			assert.Equal(t, tc.want, got)
		})
	}

	t.Run("candidate count is capped", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("Read")
		for i := 0; i < 150; i++ {
			_, _ = fmt.Fprintf(&b, " docs/f%03d.md", i)
		}
		got := extractPromptPaths(b.String())
		assert.Len(t, got, 100)
	})
}

func TestFindMissingPromptPaths(t *testing.T) {
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "docs"), 0o755))
	existingRel := filepath.Join(ws, "docs", "existing.md")
	require.NoError(t, os.WriteFile(existingRel, []byte("ok"), 0o644))

	otherDir := t.TempDir()
	existingAbs := filepath.Join(otherDir, "present.md")
	require.NoError(t, os.WriteFile(existingAbs, []byte("ok"), 0o644))
	missingAbs := filepath.Join(otherDir, "absent.md")

	localScope := promptCheckScope{workspaceRoot: ws, checkLocalAbs: true}
	linkedRemoteScope := promptCheckScope{workspaceRoot: ws, checkLocalAbs: false}
	remoteScope := promptCheckScope{}

	tests := []struct {
		name   string
		prompt string
		scope  promptCheckScope
		want   []string
	}{
		{
			name:   "existing relative path produces no warning",
			prompt: "Read docs/existing.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "missing relative path warns",
			prompt: "Read docs/missing.md",
			scope:  localScope,
			want:   []string{"docs/missing.md"},
		},
		{
			name:   "existing /workspace path resolves against workspaceRoot",
			prompt: "Read /workspace/docs/existing.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "missing /workspace path warns",
			prompt: "Read /workspace/docs/missing.md",
			scope:  localScope,
			want:   []string{"/workspace/docs/missing.md"},
		},
		{
			name:   "existing windows-style relative path produces no warning",
			prompt: `Read docs\existing.md`,
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "missing windows-style relative path warns",
			prompt: `Read docs\missing.md`,
			scope:  localScope,
			want:   []string{`docs\missing.md`},
		},
		{
			name:   "existing absolute path produces no warning",
			prompt: "Read " + existingAbs,
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "missing absolute path warns on local scope",
			prompt: "Read " + missingAbs,
			scope:  localScope,
			want:   []string{missingAbs},
		},
		{
			name:   "missing absolute path skipped on linked remote hub",
			prompt: "Read " + missingAbs,
			scope:  linkedRemoteScope,
			want:   nil,
		},
		{
			name:   "missing relative path still checked on linked remote hub",
			prompt: "Read docs/missing.md",
			scope:  linkedRemoteScope,
			want:   []string{"docs/missing.md"},
		},
		{
			name:   "remote workspace skips all checks",
			prompt: "Read docs/missing.md and /workspace/docs/missing.md and " + missingAbs,
			scope:  remoteScope,
			want:   nil,
		},
		{
			name:   "system absolute path is not warned",
			prompt: "Inspect /etc/scion-nonexistent-test-only.conf",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "unmounted scion-volumes path is not warned",
			prompt: "Read your brief at /scion-volumes/nonexistent-volume-xyz/brief.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "urls and flags produce no warning",
			prompt: "Check https://example.com/missing.md with --config=docs/missing.yaml",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "tilde home-relative path produces no warning",
			prompt: "Read ~/.gemini/antigravity-cli/settings.json and ~alice/notes.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "existing file with stray backtick produces no warning",
			prompt: "Run `docs/existing.md -v`",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "relative traversal escaping workspace is not checked",
			prompt: "Read ../outside/missing.md and ../../../../net/attacker.example/x/brief.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "relative traversal escaping workspace is not checked on linked remote hub",
			prompt: "Read ../../../../net/attacker.example/x/brief.md",
			scope:  linkedRemoteScope,
			want:   nil,
		},
		{
			name:   "/workspace traversal escaping workspace is not checked",
			prompt: "Read /workspace/../../outside/missing.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "internal .. staying within workspace is still checked",
			prompt: "Read docs/../docs/missing.md",
			scope:  localScope,
			want:   []string{"docs/../docs/missing.md"},
		},
		{
			name:   "automount and network absolute prefixes are not checked",
			prompt: "Check /net/attacker.example/x/a.md /Network/Servers/host/a.md /afs/cell/a.md /Volumes/disk/a.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "absolute path traversing into automount prefix is not checked",
			prompt: "Check /tmp/../net/attacker.example/x/a.md",
			scope:  localScope,
			want:   nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := findMissingPromptPaths(tc.prompt, tc.scope)
			assert.Equal(t, tc.want, got)
		})
	}

	if runtime.GOOS != "windows" {
		t.Run("symlink escaping workspace is not checked", func(t *testing.T) {
			outsideLink := filepath.Join(ws, "escape-link")
			require.NoError(t, os.Symlink(otherDir, outsideLink))
			got := findMissingPromptPaths("Read escape-link/absent.md", localScope)
			assert.Nil(t, got)
		})

		t.Run("windows drive-letter path skipped on non-windows", func(t *testing.T) {
			got := findMissingPromptPaths(`Read C:\Users\alice\missing.md`, localScope)
			assert.Nil(t, got)
		})
	}
}

func TestWarnMissingPromptPaths_MessageFormat(t *testing.T) {
	ws := t.TempDir()
	scope := promptCheckScope{workspaceRoot: ws, checkLocalAbs: true}

	t.Run("single missing path exact format", func(t *testing.T) {
		var buf bytes.Buffer
		warnMissingPromptPaths(&buf, "Read docs/missing.md", scope)
		assert.Equal(t, "Warning: prompt references a file path that does not exist: docs/missing.md\n", buf.String())
	})

	t.Run("caps output at five paths with summary", func(t *testing.T) {
		var buf bytes.Buffer
		prompt := "Read docs/1.md docs/2.md docs/3.md docs/4.md docs/5.md docs/6.md docs/7.md"
		warnMissingPromptPaths(&buf, prompt, scope)
		out := buf.String()
		assert.Contains(t, out, "Warning: prompt references a file path that does not exist: docs/1.md\n")
		assert.Contains(t, out, "Warning: prompt references a file path that does not exist: docs/5.md\n")
		assert.NotContains(t, out, "docs/6.md")
		assert.Contains(t, out, "Warning: ... and 2 more missing file path(s) referenced in prompt\n")
	})

	t.Run("no output when nothing missing", func(t *testing.T) {
		var buf bytes.Buffer
		warnMissingPromptPaths(&buf, "Just fix the tests.", scope)
		assert.Empty(t, buf.String())
	})

	t.Run("strips ESC c terminal reset from warning output", func(t *testing.T) {
		var buf bytes.Buffer
		warnMissingPromptPaths(&buf, "Read docs/\x1bc.md now", scope)
		out := buf.String()
		assert.Equal(t, "Warning: prompt references a file path that does not exist: docs/c.md\n", out)
		assert.NotContains(t, out, "\x1b")
	})

	t.Run("strips U+009B 8-bit CSI from warning output", func(t *testing.T) {
		var buf bytes.Buffer
		warnMissingPromptPaths(&buf, "Read docs/\u009b2J.md", scope)
		out := buf.String()
		assert.Equal(t, "Warning: prompt references a file path that does not exist: docs/2J.md\n", out)
		assert.NotContains(t, out, "\u009b")
	})

	t.Run("strips U+202E bidi override from warning output", func(t *testing.T) {
		var buf bytes.Buffer
		warnMissingPromptPaths(&buf, "Read docs/\u202egnp.md", scope)
		out := buf.String()
		assert.Equal(t, "Warning: prompt references a file path that does not exist: docs/gnp.md\n", out)
		assert.NotContains(t, out, "\u202e")
	})
}

func TestResolvePromptCheckScope(t *testing.T) {
	// Ensure we test workstation logic without container env vars leaking in.
	t.Setenv("SCION_HUB_ENDPOINT", "")
	t.Setenv("SCION_HUB_URL", "")
	t.Setenv("SCION_PROJECT_ID", "")

	projDir := t.TempDir()
	dotScion := filepath.Join(projDir, ".scion")
	require.NoError(t, os.MkdirAll(dotScion, 0o755))
	subDir := filepath.Join(projDir, "sub")
	require.NoError(t, os.MkdirAll(subDir, 0o755))

	t.Run("nil hubCtx returns empty scope", func(t *testing.T) {
		assert.Equal(t, promptCheckScope{}, resolvePromptCheckScope(nil, "", "", ""))
	})

	t.Run("target-hub profile skips check", func(t *testing.T) {
		hctx := &HubContext{Endpoint: "https://hub.example.com", ProjectPath: dotScion, TargetProfile: "prod"}
		assert.Equal(t, promptCheckScope{}, resolvePromptCheckScope(hctx, projDir, "", ""))
	})

	t.Run("remote hub with explicit broker skips check", func(t *testing.T) {
		hctx := &HubContext{Endpoint: "https://hub.example.com", ProjectPath: dotScion}
		assert.Equal(t, promptCheckScope{}, resolvePromptCheckScope(hctx, projDir, "", "remote-broker"))
	})

	t.Run("global hub-native project skips check", func(t *testing.T) {
		hctx := &HubContext{Endpoint: "http://127.0.0.1:8080", ProjectPath: dotScion, IsGlobal: true}
		assert.Equal(t, promptCheckScope{}, resolvePromptCheckScope(hctx, projDir, "", ""))
	})

	t.Run("local workstation linked project checks workspace and local abs", func(t *testing.T) {
		hctx := &HubContext{Endpoint: "http://127.0.0.1:8080", ProjectPath: dotScion}
		scope := resolvePromptCheckScope(hctx, projDir, "", "")
		assert.Equal(t, projDir, scope.workspaceRoot)
		assert.True(t, scope.checkLocalAbs)
	})

	t.Run("remote hub linked project checks workspace only", func(t *testing.T) {
		hctx := &HubContext{Endpoint: "https://hub.example.com", ProjectPath: dotScion}
		scope := resolvePromptCheckScope(hctx, projDir, "", "")
		assert.Equal(t, projDir, scope.workspaceRoot)
		assert.False(t, scope.checkLocalAbs)
	})

	t.Run("workspace flag overrides workspaceRoot", func(t *testing.T) {
		hctx := &HubContext{Endpoint: "http://127.0.0.1:8080", ProjectPath: dotScion}
		scope := resolvePromptCheckScope(hctx, projDir, "sub", "")
		assert.Equal(t, subDir, scope.workspaceRoot)
		assert.True(t, scope.checkLocalAbs)
	})

	t.Run("nonexistent workspace flag disables check", func(t *testing.T) {
		hctx := &HubContext{Endpoint: "http://127.0.0.1:8080", ProjectPath: dotScion}
		scope := resolvePromptCheckScope(hctx, projDir, "does-not-exist", "")
		assert.Equal(t, promptCheckScope{}, scope)
	})

	t.Run("in-container agent targeting different project skips check", func(t *testing.T) {
		t.Setenv("SCION_PROJECT_ID", "proj-1")
		hctx := &HubContext{Endpoint: "https://hub.example.com"}
		assert.Equal(t, promptCheckScope{}, resolvePromptCheckScope(hctx, "other-project", "", ""))
	})
}

func TestStartAgentViaHub_WarnsMissingPromptPathWithoutBlocking(t *testing.T) {
	resetHubStartGlobals(t)
	t.Setenv("SCION_HUB_ENDPOINT", "")
	t.Setenv("SCION_HUB_URL", "")
	t.Setenv("SCION_PROJECT_ID", "")

	projDir := t.TempDir()
	dotScion := filepath.Join(projDir, ".scion")
	require.NoError(t, os.MkdirAll(dotScion, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(projDir, "docs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(projDir, "docs", "present.md"), []byte("hi"), 0o644))

	origProjectPath := projectPath
	t.Cleanup(func() { projectPath = origProjectPath })
	projectPath = projDir

	t.Run("warns on stderr and still creates agent", func(t *testing.T) {
		stub := newHubStartStub(t, "proj-1", "worker-1", "")
		client, err := hubclient.New(stub.server.URL)
		require.NoError(t, err)

		hctx := &HubContext{
			Client:      client,
			Endpoint:    stub.server.URL,
			ProjectID:   "proj-1",
			ProjectPath: dotScion,
		}
		var errBuf bytes.Buffer
		c := &cobra.Command{}
		c.SetErr(&errBuf)

		prompt := "Read your brief at docs/missing-brief.md and follow it."
		err = startAgentViaHub(c, hctx, "worker-1", prompt, false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, stub.createCalls)
		assert.Equal(t, prompt, stub.createBody["task"])
		assert.Contains(t, errBuf.String(), "Warning: prompt references a file path that does not exist: docs/missing-brief.md\n")
	})

	t.Run("no warning when referenced path exists", func(t *testing.T) {
		stub := newHubStartStub(t, "proj-1", "worker-2", "")
		client, err := hubclient.New(stub.server.URL)
		require.NoError(t, err)

		hctx := &HubContext{
			Client:      client,
			Endpoint:    stub.server.URL,
			ProjectID:   "proj-1",
			ProjectPath: dotScion,
		}
		var errBuf bytes.Buffer
		c := &cobra.Command{}
		c.SetErr(&errBuf)

		err = startAgentViaHub(c, hctx, "worker-2", "Read your brief at docs/present.md", false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, stub.createCalls)
		assert.NotContains(t, errBuf.String(), "Warning: prompt references")
	})

	t.Run("no warning for remote target-hub profile", func(t *testing.T) {
		stub := newHubStartStub(t, "proj-1", "worker-3", "")
		client, err := hubclient.New(stub.server.URL)
		require.NoError(t, err)

		hctx := &HubContext{
			Client:        client,
			Endpoint:      stub.server.URL,
			ProjectID:     "proj-1",
			ProjectPath:   dotScion,
			TargetProfile: "remote-prod",
		}
		var errBuf bytes.Buffer
		c := &cobra.Command{}
		c.SetErr(&errBuf)

		err = startAgentViaHub(c, hctx, "worker-3", "Read your brief at docs/missing-brief.md", false, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, stub.createCalls)
		assert.NotContains(t, errBuf.String(), "Warning: prompt references")
	})

	t.Run("resume does not warn", func(t *testing.T) {
		stub := newHubStartStub(t, "proj-1", "worker-4", "stopped")
		client, err := hubclient.New(stub.server.URL)
		require.NoError(t, err)

		hctx := &HubContext{
			Client:      client,
			Endpoint:    stub.server.URL,
			ProjectID:   "proj-1",
			ProjectPath: dotScion,
		}
		var errBuf bytes.Buffer
		c := &cobra.Command{}
		c.SetErr(&errBuf)

		err = startAgentViaHub(c, hctx, "worker-4", "Read docs/missing-brief.md", true, nil)
		require.NoError(t, err)
		assert.NotContains(t, errBuf.String(), "Warning: prompt references")
	})
}
