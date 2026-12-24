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

package agent

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

func TestStageAndAggregateContexts_TextAndMount(t *testing.T) {
	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatalf("OpenCreate: %v", err)
	}
	defer func() { _ = home.Close() }()

	mode := uint32(0o644)
	inline := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "standards", Type: api.ContextTypeText, Text: "Use Go idioms.\n"},
			{Name: "meta", Type: api.ContextTypeRuntime},
			{Name: "notes", Type: api.ContextTypeText, Text: "mounted note", MountPath: "notes/extra.md", FileMode: &mode},
		},
	}

	got, err := stageAndAggregateContexts(context.Background(), home, nil, inline, contextRuntimeMetadata{
		AgentName:         "worker-1",
		TemplateName:      "default",
		HarnessConfigName: "claude",
		ProjectDir:        "/workspace",
	})
	if err != nil {
		t.Fatalf("stageAndAggregateContexts: %v", err)
	}

	text := string(got)
	if !strings.Contains(text, `<context name="standards">`) || !strings.Contains(text, "Use Go idioms.") {
		t.Fatalf("missing standards context block: %q", text)
	}
	if !strings.Contains(text, `<context name="meta">`) || !strings.Contains(text, "- agent: worker-1") {
		t.Fatalf("missing runtime context block: %q", text)
	}
	if strings.Contains(text, "mounted note") {
		t.Fatalf("mounted context must not be aggregated into instructions: %q", text)
	}

	data, err := os.ReadFile(filepath.Join(homeDir, "notes", "extra.md"))
	if err != nil {
		t.Fatalf("expected mounted file: %v", err)
	}
	if string(data) != "mounted note" {
		t.Fatalf("unexpected mounted file content: %q", string(data))
	}
}

func TestStageAndAggregateContexts_DisabledAndManifestCleanup(t *testing.T) {
	homeDir := t.TempDir()
	// Unmanaged user file must never be pruned.
	userFile := filepath.Join(homeDir, "user-keep.txt")
	if err := os.WriteFile(userFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}

	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	// First render mounts two files.
	first := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "a", Type: api.ContextTypeText, Text: "aaa", MountPath: "ctx/a.md"},
			{Name: "b", Type: api.ContextTypeText, Text: "bbb", MountPath: "ctx/b.md"},
		},
	}
	if _, err := stageAndAggregateContexts(context.Background(), home, nil, first, contextRuntimeMetadata{}); err != nil {
		t.Fatalf("first render: %v", err)
	}

	// Second render disables "a" and keeps "b"; manifest must prune ctx/a.md only.
	second := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "a", Disabled: true},
			{Name: "b", Type: api.ContextTypeText, Text: "bbb-updated", MountPath: "ctx/b.md"},
		},
	}
	if _, err := stageAndAggregateContexts(context.Background(), home, nil, second, contextRuntimeMetadata{}); err != nil {
		t.Fatalf("second render: %v", err)
	}

	if _, err := os.Stat(filepath.Join(homeDir, "ctx", "a.md")); !os.IsNotExist(err) {
		t.Fatalf("expected ctx/a.md pruned, stat err=%v", err)
	}
	gotB, err := os.ReadFile(filepath.Join(homeDir, "ctx", "b.md"))
	if err != nil || string(gotB) != "bbb-updated" {
		t.Fatalf("expected ctx/b.md updated, got=%q err=%v", string(gotB), err)
	}
	if _, err := os.Stat(userFile); err != nil {
		t.Fatalf("unmanaged user file must be preserved: %v", err)
	}
}

func TestStageAndAggregateContexts_URLContext(t *testing.T) {
	origClient := contextHTTPClient
	defer func() { contextHTTPClient = origClient }()

	contextHTTPClient = func(timeout time.Duration) *http.Client {
		return &http.Client{
			Timeout: timeout,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != "https://example.com/spec.yaml" {
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Body:       io.NopCloser(strings.NewReader("missing")),
						Header:     make(http.Header),
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("openapi: 3.1.0")),
					Header:     make(http.Header),
				}, nil
			}),
		}
	}

	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	cfg := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "spec", Type: api.ContextTypeURL, MountPath: "specs/api.yaml", URL: &api.ContextURL{Source: "https://example.com/spec.yaml"}},
		},
	}
	if _, err := stageAndAggregateContexts(context.Background(), home, nil, cfg, contextRuntimeMetadata{}); err != nil {
		t.Fatalf("stageAndAggregateContexts url: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(homeDir, "specs", "api.yaml"))
	if err != nil || string(got) != "openapi: 3.1.0" {
		t.Fatalf("unexpected url content: %q err=%v", string(got), err)
	}
}

func TestStageAndAggregateContexts_GitContext(t *testing.T) {
	origRunner := contextGitRunner
	defer func() { contextGitRunner = origRunner }()

	var gotArgs []string
	var gotEnv []string
	contextGitRunner = func(_ context.Context, args []string, env []string) ([]byte, error) {
		gotArgs = slices.Clone(args)
		gotEnv = slices.Clone(env)
		target := args[len(args)-1]
		docs := filepath.Join(target, "docs")
		if err := os.MkdirAll(docs, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(docs, "README.md"), []byte("git docs"), 0o644); err != nil {
			return nil, err
		}
		return nil, nil
	}

	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	cfg := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{
				Name:      "docs",
				Type:      api.ContextTypeGit,
				MountPath: "repos/docs",
				Git: &api.ContextGit{
					Repository: "https://github.com/org/repo.git",
					Ref:        "main",
					Subpath:    "docs",
					Depth:      2,
				},
			},
		},
	}
	if _, err := stageAndAggregateContexts(context.Background(), home, nil, cfg, contextRuntimeMetadata{}); err != nil {
		t.Fatalf("stageAndAggregateContexts git: %v", err)
	}

	if !slices.Contains(gotEnv, "GIT_TERMINAL_PROMPT=0") {
		t.Fatalf("expected GIT_TERMINAL_PROMPT=0 in env, got %v", gotEnv)
	}
	wantPrefix := []string{"clone", "--depth", "2", "--branch", "main", "--", "https://github.com/org/repo.git"}
	if len(gotArgs) != len(wantPrefix)+1 || !slices.Equal(gotArgs[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("unexpected git args: %v", gotArgs)
	}
	data, err := os.ReadFile(filepath.Join(homeDir, "repos", "docs", "README.md"))
	if err != nil || string(data) != "git docs" {
		t.Fatalf("unexpected cloned subpath content: %q err=%v", string(data), err)
	}
}

func TestStageAndAggregateContexts_TemplateFileAndDedupe(t *testing.T) {
	tplDir := t.TempDir()
	ctxDir := filepath.Join(tplDir, "context")
	if err := os.MkdirAll(ctxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ctxDir, "guide.md"), []byte("from template file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tplDir, "scion-agent.yaml"), []byte(`
contexts:
  - name: guide
    type: file
    path: context/guide.md
  - name: shared
    type: text
    text: from template
`), 0o644); err != nil {
		t.Fatal(err)
	}
	tpl, err := config.TemplateFromDir(tplDir)
	if err != nil {
		t.Fatalf("TemplateFromDir: %v", err)
	}

	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	inline := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "shared", Type: api.ContextTypeText, Text: "from inline"},
		},
	}

	got, err := stageAndAggregateContexts(context.Background(), home, []*config.Template{tpl}, inline, contextRuntimeMetadata{})
	if err != nil {
		t.Fatalf("stageAndAggregateContexts: %v", err)
	}
	text := string(got)
	if !strings.Contains(text, "from template file") {
		t.Fatalf("expected template file context: %q", text)
	}
	if strings.Contains(text, "from template\n") || !strings.Contains(text, "from inline") {
		t.Fatalf("expected inline override to win for shared: %q", text)
	}
}

func TestStageAndAggregateContexts_RefusesReservedMountPath(t *testing.T) {
	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	inline := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "bad", Type: api.ContextTypeText, Text: "nope", MountPath: ".scion/hooks/pre-start.d/evil.sh"},
		},
	}

	_, err = stageAndAggregateContexts(context.Background(), home, nil, inline, contextRuntimeMetadata{})
	if err == nil {
		t.Fatal("expected error for reserved mount_path, got nil")
	}
	if !strings.Contains(err.Error(), "reserved path") {
		t.Fatalf("expected reserved path error, got %v", err)
	}
}

func TestStageAndAggregateContexts_OptionalSkipsError(t *testing.T) {
	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	inline := &api.ScionConfig{
		Contexts: []api.ContextItem{
			{Name: "missing-file", Type: api.ContextTypeFile, Path: "nope.md", Optional: true},
			{Name: "kept", Type: api.ContextTypeText, Text: "still here"},
		},
	}

	got, err := stageAndAggregateContexts(context.Background(), home, nil, inline, contextRuntimeMetadata{})
	if err != nil {
		t.Fatalf("expected optional error to be skipped, got: %v", err)
	}
	if !strings.Contains(string(got), "still here") {
		t.Fatalf("expected kept context block, got %q", string(got))
	}
}

func TestAppendAggregatedContext(t *testing.T) {
	if got := string(appendAggregatedContext(nil, []byte("ctx"))); got != "ctx" {
		t.Fatalf("got %q, want %q", got, "ctx")
	}
	if got := string(appendAggregatedContext([]byte("instr"), nil)); got != "instr" {
		t.Fatalf("got %q, want %q", got, "instr")
	}
	if got := string(appendAggregatedContext([]byte("instr"), []byte("ctx"))); got != "instr\n\nctx" {
		t.Fatalf("got %q, want %q", got, "instr\n\nctx")
	}
}

func TestStageAndAggregateContexts_RemovesStaleMountsWhenNoSources(t *testing.T) {
	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	cfg := &api.ScionConfig{Contexts: []api.ContextItem{
		{Name: "stale", Type: api.ContextTypeText, Text: "old", MountPath: "ctx/stale.md"},
	}}
	if _, err := stageAndAggregateContexts(context.Background(), home, nil, cfg, contextRuntimeMetadata{}); err != nil {
		t.Fatalf("first render: %v", err)
	}
	if _, err := os.Stat(filepath.Join(homeDir, "ctx", "stale.md")); err != nil {
		t.Fatalf("expected staged file: %v", err)
	}

	if _, err := stageAndAggregateContexts(context.Background(), home, nil, nil, contextRuntimeMetadata{}); err != nil {
		t.Fatalf("cleanup render: %v", err)
	}
	if _, err := os.Stat(filepath.Join(homeDir, "ctx", "stale.md")); !os.IsNotExist(err) {
		t.Fatalf("expected stale mount pruned with no contexts, stat err=%v", err)
	}
}

func TestPruneRemovedContextMounts_RejectsUnsafeManifestPaths(t *testing.T) {
	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	keep := filepath.Join(homeDir, "keep.txt")
	if err := os.WriteFile(keep, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(homeDir, ".scion", "scion-token")
	if err := os.MkdirAll(filepath.Dir(token), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}

	unsafe := []string{".", "..", "", "../outside", "/etc/passwd", `C:evil`, ".scion/scion-token"}
	if err := pruneRemovedContextMounts(home, unsafe, nil); err != nil {
		t.Fatalf("unsafe manifest entries should be skipped, got: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("unmanaged file must be preserved: %v", err)
	}
	if _, err := os.Stat(token); err != nil {
		t.Fatalf("reserved control-plane file must be preserved: %v", err)
	}
}

func TestPruneRemovedContextMounts_KeepsAncestorOfNewMount(t *testing.T) {
	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	if err := os.MkdirAll(filepath.Join(homeDir, "ctx"), 0o755); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(homeDir, "ctx", "a.md")
	if err := os.WriteFile(newFile, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := pruneRemovedContextMounts(home, []string{"ctx"}, []string{"ctx/a.md"}); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("new mount below an old directory mount was deleted: %v", err)
	}
}

func TestPruneRemovedContextMounts_KeepsDescendantOfNewMount(t *testing.T) {
	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	if err := os.MkdirAll(filepath.Join(homeDir, "ctx"), 0o755); err != nil {
		t.Fatal(err)
	}
	newFile := filepath.Join(homeDir, "ctx", "a.md")
	if err := os.WriteFile(newFile, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := pruneRemovedContextMounts(home, []string{"ctx/a.md"}, []string{"ctx"}); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("new parent mount content was deleted: %v", err)
	}
}

func TestContextTreeBytes_CountsHomeRoot(t *testing.T) {
	homeDir := t.TempDir()
	home, err := agenthome.OpenCreate(homeDir, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = home.Close() }()

	if err := os.MkdirAll(filepath.Join(homeDir, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "root.txt"), []byte("root"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "dir", "nested.txt"), []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}
	n, err := contextTreeBytes(home, ".", 1024)
	if err != nil {
		t.Fatalf("contextTreeBytes: %v", err)
	}
	if n != int64(len("root")+len("nested")) {
		t.Fatalf("got %d bytes, want %d", n, len("root")+len("nested"))
	}
}

func TestContextGitEnvReplacesInheritedOverrides(t *testing.T) {
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("GIT_PROTOCOL_FROM_USER", "1")
	var terminal, protocol int
	for _, entry := range contextGitEnv() {
		switch entry {
		case "GIT_TERMINAL_PROMPT=0":
			terminal++
		case "GIT_PROTOCOL_FROM_USER=0":
			protocol++
		case "GIT_TERMINAL_PROMPT=1", "GIT_PROTOCOL_FROM_USER=1":
			t.Fatalf("inherited override survived: %q", entry)
		}
	}
	if terminal != 1 || protocol != 1 {
		t.Fatalf("expected one override each, got terminal=%d protocol=%d", terminal, protocol)
	}
}

func TestIsPublicContextIP(t *testing.T) {
	for _, tc := range []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"127.0.0.1", false},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"169.254.169.254", false},
		{"100.64.0.1", false},
		{"198.18.0.1", false},
		{"0.0.0.0", false},
		{"224.0.0.1", false},
		{"::1", false},
		{"fe80::1", false},
		{"fc00::1", false},
		{"64:ff9b::7f00:1", false},
		{"2002:7f00:1::", false},
		{"2001:0000:4136:e378::1", false},
		{"2001:4860:4860::8888", true},
	} {
		t.Run(tc.ip, func(t *testing.T) {
			if got := isPublicContextIP(net.ParseIP(tc.ip)); got != tc.want {
				t.Fatalf("isPublicContextIP(%s) = %v, want %v", tc.ip, got, tc.want)
			}
		})
	}
}

func TestFetchContextURL_RejectsNonPublicAddress(t *testing.T) {
	for _, source := range []string{"https://127.0.0.1/", "https://169.254.169.254/latest/meta-data/"} {
		if _, err := fetchContextURL(context.Background(), &api.ContextURL{Source: source, Timeout: "1s"}); err == nil {
			t.Fatalf("fetchContextURL(%s) succeeded, want non-public refusal", source)
		} else if !strings.Contains(err.Error(), "non-public") {
			t.Fatalf("fetchContextURL(%s) error = %v, want non-public refusal", source, err)
		}
	}
}

func TestRerender_ContextsRefreshAggregatedInstructions(t *testing.T) {
	f := newRerenderFixture(t)
	h := &harness.Generic{}
	inline := &api.ScionConfig{Contexts: []api.ContextItem{
		{Name: "rules", Type: api.ContextTypeText, Text: "old rule"},
	}}
	cfg := &api.ScionConfig{Contexts: inline.Contexts}
	in := f.inputs(h, []string{"contexts"}, cfg, inline, nil)
	in.ExperimentOn = func(id string) bool { return id == experiments.ContextSystem }

	if _, err := rerenderProvisionedFiles(context.Background(), in); err != nil {
		t.Fatalf("context rerender: %v", err)
	}
	instructions := filepath.Join(f.agentHome, "agents.md")
	if got := readFileString(t, instructions); !strings.Contains(got, "old rule") {
		t.Fatalf("agents.md lacks rendered context: %q", got)
	}

	inline.Contexts = []api.ContextItem{{Name: "rules", Type: api.ContextTypeText, Text: "new rule"}}
	cfg.Contexts = inline.Contexts
	if _, err := rerenderProvisionedFiles(context.Background(), in); err != nil {
		t.Fatalf("context rerender after change: %v", err)
	}
	got := readFileString(t, instructions)
	if !strings.Contains(got, "new rule") || strings.Contains(got, "old rule") {
		t.Fatalf("agents.md did not refresh aggregated context: %q", got)
	}

	// A prompt-only rerender must keep the aggregated context rather than
	// replacing the instructions with the prompt alone.
	cfg.AgentInstructions = "new instructions"
	promptOnly := f.inputs(h, []string{"agent_instructions"}, cfg, &api.ScionConfig{AgentInstructions: "new instructions"}, nil)
	promptOnly.ExperimentOn = in.ExperimentOn
	if _, err := rerenderProvisionedFiles(context.Background(), promptOnly); err != nil {
		t.Fatalf("prompt-only rerender: %v", err)
	}
	got = readFileString(t, instructions)
	if !strings.Contains(got, "new instructions") || !strings.Contains(got, "new rule") {
		t.Fatalf("prompt-only rerender dropped instructions or context: %q", got)
	}
}
