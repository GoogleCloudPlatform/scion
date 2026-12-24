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
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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
