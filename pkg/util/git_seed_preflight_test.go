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

//go:build unix

package util

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckAgentStartGitConfig_RefusedKeysAndLayers(t *testing.T) {
	t.Run("refused key in .git/config and worktree config.worktree", func(t *testing.T) {
		commonDir, worktree, adminName := seedLayersRepo(t)
		repoRoot := filepath.Dir(commonDir)

		const secretMain = "secret-val-main-98765"
		const secretWT = "secret-val-wt-54321"

		f, err := os.OpenFile(filepath.Join(commonDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("\n[mytool]\n\tsetting = " + secretMain + "\n"); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()

		writeLayer(t, filepath.Join(commonDir, "worktrees", adminName, "config.worktree"),
			"[core]\n\teditor = "+secretWT+"\n")

		err = CheckAgentStartGitConfig(context.Background(), repoRoot, worktree, true)
		if err == nil {
			t.Fatal("expected refusal, got nil")
		}

		layers, pending, ok := DescribeSeedRefusal(err)
		if !ok {
			t.Fatalf("DescribeSeedRefusal returned ok=false for %v", err)
		}
		if !pending {
			t.Error("expected gitChecksPending=true for multi-layer refusal")
		}
		if len(layers) != 2 {
			t.Fatalf("got %d layers, want 2: %+v", len(layers), layers)
		}

		if layers[0].Layer != ".git/config" {
			t.Errorf("layer[0] = %q, want .git/config", layers[0].Layer)
		}
		if len(layers[0].Keys) != 1 || layers[0].Keys[0].Key != "mytool.setting" {
			t.Errorf("layer[0].Keys = %+v, want [mytool.setting]", layers[0].Keys)
		}
		if layers[0].Remedy != "remove it from the repository's .git/config" {
			t.Errorf("layer[0].Remedy = %q, want exact .git/config remedy", layers[0].Remedy)
		}

		if layers[1].Layer != seedLayerOwnWorktree {
			t.Errorf("layer[1] = %q, want %q", layers[1].Layer, seedLayerOwnWorktree)
		}
		if len(layers[1].Keys) != 1 || layers[1].Keys[0].Key != "core.editor" {
			t.Errorf("layer[1].Keys = %+v, want [core.editor]", layers[1].Keys)
		}
		if layers[1].Remedy != "remove it from the git config file that sets it" {
			t.Errorf("layer[1].Remedy = %q, want exact worktree layer remedy", layers[1].Remedy)
		}

		// No config values in error text or structured description.
		text, hasText := StartRefusalText(err)
		if !hasText {
			t.Fatal("StartRefusalText returned ok=false")
		}
		for _, secret := range []string{secretMain, secretWT} {
			if strings.Contains(text, secret) || strings.Contains(err.Error(), secret) {
				t.Errorf("refusal text leaked config value %q", secret)
			}
			for _, l := range layers {
				if strings.Contains(l.Layer, secret) || strings.Contains(l.Remedy, secret) {
					t.Errorf("layer leaked config value %q", secret)
				}
				for _, k := range l.Keys {
					if strings.Contains(k.Key, secret) || strings.Contains(k.Reason, secret) {
						t.Errorf("key/reason leaked config value %q", secret)
					}
				}
			}
		}
	})

	t.Run("include directive refused", func(t *testing.T) {
		commonDir, worktree, _ := seedLayersRepo(t)
		repoRoot := filepath.Dir(commonDir)

		const secretPath = "/tmp/secret-include-target.cfg"
		f, err := os.OpenFile(filepath.Join(commonDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("\n[include]\n\tpath = " + secretPath + "\n"); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()

		err = CheckAgentStartGitConfig(context.Background(), repoRoot, worktree, true)
		if err == nil {
			t.Fatal("expected refusal for include directive, got nil")
		}
		layers, _, ok := DescribeSeedRefusal(err)
		if !ok || len(layers) != 1 || len(layers[0].Keys) != 1 {
			t.Fatalf("unexpected DescribeSeedRefusal: layers=%+v ok=%v", layers, ok)
		}
		if layers[0].Keys[0].Key != "include.path" || layers[0].Keys[0].Reason != "an include directive" {
			t.Errorf("got key=%q reason=%q, want include.path / an include directive", layers[0].Keys[0].Key, layers[0].Keys[0].Reason)
		}
		if strings.Contains(err.Error(), secretPath) {
			t.Errorf("error leaked include path %q", secretPath)
		}
	})

	t.Run("root .git/commondir refused with .git layer", func(t *testing.T) {
		commonDir, worktree, _ := seedLayersRepo(t)
		repoRoot := filepath.Dir(commonDir)

		if err := os.WriteFile(filepath.Join(commonDir, "commondir"), []byte("../other\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		err := CheckAgentStartGitConfig(context.Background(), repoRoot, worktree, true)
		if err == nil {
			t.Fatal("expected refusal for root .git/commondir, got nil")
		}
		layers, _, ok := DescribeSeedRefusal(err)
		if !ok || len(layers) != 1 {
			t.Fatalf("unexpected DescribeSeedRefusal: layers=%+v ok=%v", layers, ok)
		}
		if layers[0].Layer != ".git" {
			t.Errorf("layer = %q, want .git", layers[0].Layer)
		}
		if layers[0].Keys[0].Key != ".git/commondir" {
			t.Errorf("key = %q, want .git/commondir", layers[0].Keys[0].Key)
		}
		if layers[0].Remedy != "remove that file from the repository's .git directory" {
			t.Errorf("remedy = %q, want .git file remedy", layers[0].Remedy)
		}
	})
}

func TestCheckAgentStartGitConfig_CarriedKeysValidAndInvalid(t *testing.T) {
	t.Run("valid carried keys pass", func(t *testing.T) {
		commonDir, worktree, _ := seedLayersRepo(t)
		repoRoot := filepath.Dir(commonDir)

		validCarried := `
[grep]
	threads = 4
[branch "feature"]
	vscode-merge-base = origin/main
[remote "origin"]
	url = https://github.com/example/repo.git
	promisor = true
	partialCloneFilter = blob:none
`
		f, err := os.OpenFile(filepath.Join(commonDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(validCarried); err != nil {
			_ = f.Close()
			t.Fatal(err)
		}
		_ = f.Close()

		if err := CheckAgentStartGitConfig(context.Background(), repoRoot, worktree, true); err != nil {
			t.Fatalf("expected valid carried keys to pass, got %v", err)
		}
	})

	t.Run("invalid carried keys refused without leaking values", func(t *testing.T) {
		cases := []struct {
			name    string
			snippet string
			wantKey string
			secret  string
		}{
			{
				name:    "invalid grep.threads",
				snippet: "\n[grep]\n\tthreads = bad-threads-secret\n",
				wantKey: "grep.threads",
				secret:  "bad-threads-secret",
			},
			{
				name:    "invalid branch vscode-merge-base",
				snippet: "\n[branch \"feat\"]\n\tvscode-merge-base = ../escape-secret\n",
				wantKey: "branch.feat.vscode-merge-base",
				secret:  "escape-secret",
			},
			{
				name:    "invalid remote promisor",
				snippet: "\n[remote \"origin\"]\n\tpromisor = maybe-secret\n",
				wantKey: "remote.origin.promisor",
				secret:  "maybe-secret",
			},
			{
				name:    "invalid remote partialclonefilter",
				snippet: "\n[remote \"origin\"]\n\tpartialCloneFilter = bogus:filter-secret\n",
				wantKey: "remote.origin.partialclonefilter",
				secret:  "bogus:filter-secret",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				commonDir, worktree, _ := seedLayersRepo(t)
				repoRoot := filepath.Dir(commonDir)

				f, err := os.OpenFile(filepath.Join(commonDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString(tc.snippet); err != nil {
					_ = f.Close()
					t.Fatal(err)
				}
				_ = f.Close()

				err = CheckAgentStartGitConfig(context.Background(), repoRoot, worktree, true)
				if err == nil {
					t.Fatalf("expected refusal for %s, got nil", tc.name)
				}
				layers, _, ok := DescribeSeedRefusal(err)
				if !ok || len(layers) != 1 || len(layers[0].Keys) != 1 {
					t.Fatalf("unexpected DescribeSeedRefusal: %+v ok=%v", layers, ok)
				}
				if layers[0].Keys[0].Key != tc.wantKey {
					t.Errorf("key = %q, want %q", layers[0].Keys[0].Key, tc.wantKey)
				}
				if strings.Contains(err.Error(), tc.secret) {
					t.Errorf("error leaked secret value %q: %v", tc.secret, err)
				}
			})
		}
	})
}

func TestCheckAgentStartGitConfig_IgnoredAndLeftOutKeys(t *testing.T) {
	commonDir, worktree, _ := seedLayersRepo(t)
	repoRoot := filepath.Dir(commonDir)

	const secretEditor = "editor-secret-value-xyz"
	const secretHooks = "/tmp/hooks-secret-dir"

	f, err := os.OpenFile(filepath.Join(commonDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n[credential]\n\thelper = store\n[core]\n\teditor = " + secretEditor + "\n\thooksPath = " + secretHooks + "\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	// Docker/podman (stripNeverCarry=true): dropped credential and left-out
	// command/hook keys in .git/config pass.
	if err := CheckAgentStartGitConfig(context.Background(), repoRoot, worktree, true); err != nil {
		t.Fatalf("stripNeverCarry=true: expected pass for left-out keys in .git/config, got %v", err)
	}

	// Apple container runtime (stripNeverCarry=false): command/hook keys in
	// .git/config are refused, while credential.helper remains exempt.
	err = CheckAgentStartGitConfig(context.Background(), repoRoot, worktree, false)
	if err == nil {
		t.Fatal("stripNeverCarry=false: expected refusal for core.editor / core.hooksPath, got nil")
	}
	layers, _, ok := DescribeSeedRefusal(err)
	if !ok || len(layers) != 1 || len(layers[0].Keys) != 2 {
		t.Fatalf("stripNeverCarry=false: unexpected DescribeSeedRefusal: %+v ok=%v", layers, ok)
	}
	if layers[0].Remedy != "remove each from the repository's .git/config" {
		t.Errorf("remedy = %q, want plural .git/config remedy", layers[0].Remedy)
	}
	if strings.Contains(err.Error(), secretEditor) || strings.Contains(err.Error(), secretHooks) {
		t.Errorf("refusal leaked secret value: %v", err)
	}
}

func TestCheckAgentStartGitConfig_UntrustedDotGitRefuses(t *testing.T) {
	dir := t.TempDir()
	// Non-git directory has no .git -> CheckAgentStartGitConfig refuses because
	// .git must be a real directory.
	if err := CheckAgentStartGitConfig(context.Background(), dir, dir, true); err == nil {
		t.Fatal("expected error when .git is missing")
	}

	// Symlinked .git pointing at a real clean repo's .git -> must still be
	// refused (os.Lstat, never os.Stat).
	commonDir, _, _ := seedLayersRepo(t)
	if err := os.Symlink(commonDir, filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	err := CheckAgentStartGitConfig(context.Background(), dir, dir, true)
	if err == nil {
		t.Fatal("expected error when .git is a symlink to a valid repo")
	}
	if !strings.Contains(err.Error(), "must be a real directory") {
		t.Errorf("error = %q, want 'must be a real directory'", err.Error())
	}
}

func TestDescribeSeedRefusal_NonRefusalAndUserinfoRedaction(t *testing.T) {
	if _, _, ok := DescribeSeedRefusal(errors.New("plain error")); ok {
		t.Error("expected ok=false for non-refusal error")
	}
	// Host-side local error with Dir set must not be treated as a seed refusal.
	localErr := newRepoConfigRefusedError("/host/secret/path", "", "mytool.k", "secret-val", "not allowed", false, AudienceLocal)
	if _, _, ok := DescribeSeedRefusal(localErr); ok {
		t.Error("expected ok=false for AudienceLocal error with Dir set")
	}

	// Subsection userinfo must be redacted in DescribeSeedRefusal output.
	const secretPass = "s3cr3t-pass-token"
	seededErr := newRepoConfigRefusedError("", "config.worktree", "http.https://alice:"+secretPass+"@example.com.proxy", "val-secret", "not allowed", true, AudienceRemote)
	layers, pending, ok := DescribeSeedRefusal(seededErr)
	if !ok || pending || len(layers) != 1 || len(layers[0].Keys) != 1 {
		t.Fatalf("unexpected DescribeSeedRefusal: layers=%+v pending=%v ok=%v", layers, pending, ok)
	}
	if strings.Contains(layers[0].Keys[0].Key, secretPass) {
		t.Errorf("key leaked subsection userinfo secret: %q", layers[0].Keys[0].Key)
	}
	if strings.Contains(layers[0].Keys[0].Key, "val-secret") || strings.Contains(layers[0].Remedy, "val-secret") {
		t.Errorf("description leaked config value")
	}
}
