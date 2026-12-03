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
			name:   "relative path without strong cue is ignored",
			prompt: "Fix the bug in cmd/start.go and update docs/spec.md.",
			want:   nil,
		},
		{
			name:   "relative path after bare read is ignored",
			prompt: "Read reviews/p4-rev-round1.md and read skills/retrospective/SKILL.md.",
			want:   nil,
		},
		{
			name:   "relative path after strong cue is extracted",
			prompt: "Read your brief at docs/brief.md, open cmd/start.go, edit pkg/hub/server.go, see file docs/spec.md, and read the file docs/plan.md.",
			want:   []string{"docs/brief.md", "cmd/start.go", "pkg/hub/server.go", "docs/spec.md", "docs/plan.md"},
		},
		{
			name:   "absolute path with line and column numbers",
			prompt: "Inspect /workspace/cmd/start.go:42 and /workspace/pkg/hub/server.go:100:12 for details.",
			want:   []string{"/workspace/cmd/start.go", "/workspace/pkg/hub/server.go"},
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
			name:   "known extensionless filename with separator requires strong cue when relative",
			prompt: "Check build/Makefile and open deploy/Dockerfile.",
			want:   []string{"deploy/Dockerfile"},
		},
		{
			name:   "known extensionless filename under absolute path",
			prompt: "Check /workspace/build/Makefile and /workspace/deploy/Dockerfile.",
			want:   []string{"/workspace/build/Makefile", "/workspace/deploy/Dockerfile"},
		},
		{
			name:   "backtick wrapped path",
			prompt: "Read `/workspace/docs/plan.md` before starting.",
			want:   []string{"/workspace/docs/plan.md"},
		},
		{
			name:   "markdown link path",
			prompt: "See file [spec](docs/spec.md), check [the abs](/workspace/docs/abs.md), and [site](https://example.com/a.md).",
			want:   []string{"docs/spec.md", "/workspace/docs/abs.md"},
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
			name:   "example absolute paths are ignored",
			prompt: `The layout is illustrative, e.g. /workspace/docs/missing.md or for example /workspace/docs/sample.txt or such as /workspace/docs/other.md.`,
			want:   nil,
		},
		{
			name:   "quoted absolute paths without read cue are ignored",
			prompt: `The pattern "/workspace/docs/missing.md" is illustrative, and '/workspace/docs/other.md' is a placeholder.`,
			want:   nil,
		},
		{
			name:   "quoted path after strong cue or absolute read cue is extracted",
			prompt: `Read your brief at '/scion-volumes/scratchpad/brief.md', open "docs/plan.md", and check "/workspace/docs/spec.md".`,
			want:   []string{"/scion-volumes/scratchpad/brief.md", "docs/plan.md", "/workspace/docs/spec.md"},
		},
		{
			name:   "creation and output cues are ignored including widened window and dropped review noun",
			prompt: "Create /workspace/cmd/new_feature.go, write the upstream PR summary to /workspace/docs/pr-summary.md, save as /workspace/docs/saved.md, report at /workspace/docs/report.md, Output review record: /workspace/docs/audit.md, Verdict file /workspace/docs/review-1.md, Record the disposition in /workspace/docs/disp.md, written to /workspace/docs/out.md. Read the file docs/spec.md.",
			want:   []string{"docs/spec.md"},
		},
		{
			name:   "deliverables heading suppresses following output path",
			prompt: "Deliverables\n- /scion-volumes/scratchpad/review-1.md, containing verdict.",
			want:   nil,
		},
		{
			name:   "read before report noun still extracts path",
			prompt: "Read the report at /workspace/docs/report.md.",
			want:   []string{"/workspace/docs/report.md"},
		},
		{
			name:   "fenced code blocks are ignored",
			prompt: "Read your brief at docs/real.md.\n```bash\ncat /missing/in/fence.md\ncat fake/example.go\n```\n~~~sh\ncat also/ignored.txt\n~~~",
			want:   []string{"docs/real.md"},
		},
		{
			name:   "windows-style paths are extracted",
			prompt: `Open docs\brief.md, edit .\src\main.go, check C:\Users\alice\notes.md, and C:/Users/alice/plan.txt.`,
			want:   []string{`docs\brief.md`, `.\src\main.go`, `C:\Users\alice\notes.md`, `C:/Users/alice/plan.txt`},
		},
		{
			name:   "duplicates are deduplicated preserving order",
			prompt: "Read /workspace/docs/a.md, then /workspace/docs/b.md, and re-read /workspace/docs/a.md.",
			want:   []string{"/workspace/docs/a.md", "/workspace/docs/b.md"},
		},
		{
			name:   "tilde home-relative paths are ignored",
			prompt: "Open ~/.scion/settings.yaml and read your brief at ~alice/notes.md.",
			want:   nil,
		},
		{
			name:   "unmatched backticks from backticked commands are trimmed",
			prompt: "Run `/workspace/hack/hubshard/hubshard.sh -locate TestName` and open `docs/spec.md`.",
			want:   []string{"/workspace/hack/hubshard/hubshard.sh", "docs/spec.md"},
		},
		{
			name:   "unmatched quotes and wrapper punctuation are trimmed",
			prompt: "Run \"/workspace/docs/spec.md -v\", '/workspace/docs/plan.md --check', (`/workspace/docs/a.md`, and `(see /workspace/docs/b.md)`.",
			want:   []string{"/workspace/docs/spec.md", "/workspace/docs/plan.md", "/workspace/docs/a.md", "/workspace/docs/b.md"},
		},
		{
			name:   "slash-separated inline code spans are ignored",
			prompt: "Open `go.mod`/`go.sum` and check `/workspace/a.md`/`/workspace/b.md`.",
			want:   nil,
		},
		{
			name:   "over-long path token is skipped",
			prompt: "Read your brief at docs/" + strings.Repeat("a", 1100) + ".md",
			want:   nil,
		},
		{
			name:   "control characters, bidi overrides, and invalid utf-8 are skipped",
			prompt: "Read /workspace/docs/\x1bc.md /workspace/docs/\u009b2J.md /workspace/docs/\x9b2J.md /workspace/docs/a\u202e.md /workspace/docs/\u2066iso.md /workspace/docs/\x07bell.md",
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
			_, _ = fmt.Fprintf(&b, " /workspace/docs/f%03d.md", i)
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
			name:   "existing relative path after strong cue produces no warning",
			prompt: "Read your brief at docs/existing.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "missing relative path after strong cue warns",
			prompt: "Read your brief at docs/missing.md",
			scope:  localScope,
			want:   []string{"docs/missing.md"},
		},
		{
			name:   "missing relative path without strong cue does not warn",
			prompt: "Read docs/missing.md",
			scope:  localScope,
			want:   nil,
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
			name:   "existing windows-style relative path after strong cue produces no warning",
			prompt: `Open docs\existing.md`,
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "missing windows-style relative path after strong cue warns",
			prompt: `Open docs\missing.md`,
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
			name:   "missing absolute path in example does not warn",
			prompt: "The layout is illustrative, e.g. " + missingAbs,
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "quoted missing absolute path without read cue does not warn",
			prompt: `The pattern "` + missingAbs + `" is illustrative`,
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "quoted missing absolute path in read context warns",
			prompt: `Read "` + missingAbs + `"`,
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
			name:   "missing relative path after strong cue still checked on linked remote hub",
			prompt: "Read your brief at docs/missing.md",
			scope:  linkedRemoteScope,
			want:   []string{"docs/missing.md"},
		},
		{
			name:   "remote workspace skips all checks",
			prompt: "Read your brief at docs/missing.md and /workspace/docs/missing.md and " + missingAbs,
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
			prompt: "Run `/workspace/docs/existing.md -v`",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "relative traversal escaping workspace is not checked",
			prompt: "Open ../outside/missing.md and open ../../../../net/attacker.example/x/brief.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "relative traversal escaping workspace is not checked on linked remote hub",
			prompt: "Open ../../../../net/attacker.example/x/brief.md",
			scope:  linkedRemoteScope,
			want:   nil,
		},
		{
			name:   "relative lexical escape re-entering workspace by basename is rejected (kills m13)",
			prompt: "Open ../" + filepath.Base(ws) + "/missing.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "/workspace traversal escaping workspace is not checked",
			prompt: "Read /workspace/../../outside/missing.md",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "/workspace backslash traversal is rejected",
			prompt: `Read /workspace/..\..\outside\missing.md and /workspace/..\` + filepath.Base(ws) + `\missing.md`,
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "internal .. staying within workspace is still checked",
			prompt: "Open docs/../docs/missing.md",
			scope:  localScope,
			want:   []string{"docs/../docs/missing.md"},
		},
		{
			name:   "automount and network absolute prefixes are not checked (case-insensitive)",
			prompt: "Check /net/attacker.example/x/a.md /NET/attacker.example/x/a.md /Network/Servers/host/a.md /network/Servers/host/a.md /afs/cell/a.md /AFS/cell/a.md /Volumes/disk/a.md /VOLUMES/disk/a.md /ETC/missing.conf",
			scope:  localScope,
			want:   nil,
		},
		{
			name:   "absolute path traversing into automount prefix is not checked",
			prompt: "Check /tmp/../net/attacker.example/x/a.md /tmp/../NET/attacker.example/x/a.md",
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

	t.Run("tilde paths rejected directly by resolver (kills m11a)", func(t *testing.T) {
		for _, raw := range []string{"~/.scion/settings.yaml", "~alice/notes.md", "~"} {
			got, ok := resolvePromptCandidatePath(raw, localScope)
			assert.False(t, ok, "expected %q to be rejected, got %q", raw, got)
		}
	})

	t.Run("scion-volumes parent traversal volName '..' is rejected (kills m21)", func(t *testing.T) {
		for _, raw := range []string{
			"/scion-volumes/../net/x.md",
			"/scion-volumes/../tmp/missing.md",
			`/scion-volumes/..\net\x.md`,
		} {
			got, ok := resolvePromptCandidatePath(raw, localScope)
			assert.False(t, ok, "expected %q to be rejected, got %q", raw, got)
		}
	})

	if runtime.GOOS != "windows" {
		t.Run("symlink escaping workspace is not checked", func(t *testing.T) {
			outsideLink := filepath.Join(ws, "escape-link")
			require.NoError(t, os.Symlink(otherDir, outsideLink))
			got := findMissingPromptPaths("Open escape-link/absent.md", localScope)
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

	t.Run("single missing path exact quoted format", func(t *testing.T) {
		var buf bytes.Buffer
		warnMissingPromptPaths(&buf, "Read your brief at docs/missing.md", scope)
		assert.Equal(t, "Warning: prompt references a file path that does not exist: \"docs/missing.md\"\n", buf.String())
	})

	t.Run("caps output at five paths with summary", func(t *testing.T) {
		var buf bytes.Buffer
		prompt := "Read /workspace/docs/1.md /workspace/docs/2.md /workspace/docs/3.md /workspace/docs/4.md /workspace/docs/5.md /workspace/docs/6.md /workspace/docs/7.md"
		warnMissingPromptPaths(&buf, prompt, scope)
		out := buf.String()
		assert.Contains(t, out, "Warning: prompt references a file path that does not exist: \"/workspace/docs/1.md\"\n")
		assert.Contains(t, out, "Warning: prompt references a file path that does not exist: \"/workspace/docs/5.md\"\n")
		assert.NotContains(t, out, "docs/6.md")
		assert.Contains(t, out, "Warning: ... and 2 more missing file path(s) referenced in prompt\n")
	})

	t.Run("no output when nothing missing", func(t *testing.T) {
		var buf bytes.Buffer
		warnMissingPromptPaths(&buf, "Just fix the tests.", scope)
		assert.Empty(t, buf.String())
	})

	t.Run("skips candidates with ESC c, U+009B, raw 0x9b invalid UTF-8, or U+202E bidi override", func(t *testing.T) {
		for _, prompt := range []string{
			"Read /workspace/docs/\x1bc.md now",
			"Read /workspace/docs/\u009b2J.md",
			"Read /workspace/docs/\x9b2J.md",
			"Read /workspace/docs/\u202egnp.md",
			"Read /workspace/docs/a\u202e.md",
		} {
			var buf bytes.Buffer
			warnMissingPromptPaths(&buf, prompt, scope)
			assert.Empty(t, buf.String(), "expected no warning for %q", prompt)
		}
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
		assert.Contains(t, errBuf.String(), "Warning: prompt references a file path that does not exist: \"docs/missing-brief.md\"\n")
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

		err = startAgentViaHub(c, hctx, "worker-4", "Read your brief at docs/missing-brief.md", true, nil)
		require.NoError(t, err)
		assert.NotContains(t, errBuf.String(), "Warning: prompt references")
	})
}
