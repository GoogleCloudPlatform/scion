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

//go:build !no_sqlite

package hub

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// multiRepoFakeGitHub serves multiple owner/repo repositories over a local
// httptest.Server for testing templates[].uri resolution, private-repo auth,
// floating ref upgrades, and zero-network rollback.
type multiRepoFakeGitHub struct {
	mu           sync.Mutex
	repos        map[string]*fakeRepoState // key: "lower(owner)/lower(repo)"
	requestCount atomic.Int32
	blockAll     atomic.Bool
}

type fakeRepoState struct {
	requireToken string                       // if non-empty, requires "Bearer " + requireToken
	refs         map[string]string            // "heads/<ref>" or "tags/<ref>" -> 40-hex sha
	filesBySHA   map[string]map[string][]byte // sha -> repo-relative path -> data
}

func (f *multiRepoFakeGitHub) client(t *testing.T) *githubfetch.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requestCount.Add(1)
		if f.blockAll.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		p := r.URL.Path
		var owner, repo string
		switch {
		case strings.HasPrefix(p, "/repos/"):
			parts := strings.Split(strings.TrimPrefix(p, "/repos/"), "/")
			if len(parts) >= 2 {
				owner, repo = parts[0], parts[1]
			}
		case strings.HasPrefix(p, "/raw/"):
			parts := strings.Split(strings.TrimPrefix(p, "/raw/"), "/")
			if len(parts) >= 2 {
				owner, repo = parts[0], parts[1]
			}
		default:
			// Smart-HTTP info/refs fallback -> 404 forces REST.
			w.WriteHeader(http.StatusNotFound)
			return
		}

		repoKey := strings.ToLower(owner) + "/" + strings.ToLower(repo)
		f.mu.Lock()
		rs := f.repos[repoKey]
		var reqToken string
		var refs map[string]string
		var filesBySHA map[string]map[string][]byte
		if rs != nil {
			reqToken = rs.requireToken
			refs = make(map[string]string, len(rs.refs))
			for k, v := range rs.refs {
				refs[k] = v
			}
			filesBySHA = make(map[string]map[string][]byte, len(rs.filesBySHA))
			for sha, fm := range rs.filesBySHA {
				cp := make(map[string][]byte, len(fm))
				for fp, data := range fm {
					cp[fp] = data
				}
				filesBySHA[sha] = cp
			}
		}
		f.mu.Unlock()

		if rs == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if reqToken != "" && r.Header.Get("Authorization") != "Bearer "+reqToken {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		switch {
		case strings.HasPrefix(p, "/repos/") && strings.Count(strings.TrimPrefix(p, "/repos/"), "/") == 1:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"default_branch": "main"})
			return

		case strings.Contains(p, "/git/matching-refs/"):
			_, rest, _ := strings.Cut(p, "/git/matching-refs/")
			var out []map[string]any
			for refName, sha := range refs {
				if refName == rest || strings.HasPrefix(refName, rest+"/") {
					out = append(out, map[string]any{
						"ref":    "refs/" + refName,
						"object": map[string]string{"sha": sha, "type": "commit"},
					})
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
			return

		case strings.Contains(p, "/commits/"):
			_, refEsc, _ := strings.Cut(p, "/commits/")
			ref, _ := url.PathUnescape(refEsc)
			sha := refs["heads/"+ref]
			if sha == "" {
				sha = refs["tags/"+ref]
			}
			if sha == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(sha))
			return

		case strings.Contains(p, "/git/trees/"):
			_, treeish, _ := strings.Cut(p, "/git/trees/")
			sha, subPath, _ := strings.Cut(treeish, ":")
			subPath = strings.Trim(subPath, "/")
			files := filesBySHA[sha]
			if files == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			type treeEntry struct {
				Path string `json:"path"`
				Mode string `json:"mode"`
				Type string `json:"type"`
				SHA  string `json:"sha"`
				Size int64  `json:"size"`
			}
			var entries []treeEntry
			for rel, data := range files {
				entryPath := rel
				if subPath != "" {
					if !strings.HasPrefix(rel, subPath+"/") {
						continue
					}
					entryPath = strings.TrimPrefix(rel, subPath+"/")
				}
				hdr := fmt.Sprintf("blob %d\x00", len(data))
				h := sha1.New() //nolint:gosec
				_, _ = h.Write([]byte(hdr))
				_, _ = h.Write(data)
				entries = append(entries, treeEntry{
					Path: entryPath,
					Mode: "100644",
					Type: "blob",
					SHA:  hex.EncodeToString(h.Sum(nil)),
					Size: int64(len(data)),
				})
			}
			if len(entries) == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":       sha,
				"tree":      entries,
				"truncated": false,
			})
			return

		case strings.HasPrefix(p, "/raw/"):
			parts := strings.SplitN(strings.TrimPrefix(p, "/raw/"), "/", 4)
			if len(parts) < 4 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			sha := parts[2]
			rel := parts[3]
			data, ok := filesBySHA[sha][rel]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	return githubfetch.New(githubfetch.Options{
		Endpoint: githubfetch.Endpoint{
			WebHost:  srv.URL,
			APIBase:  srv.URL,
			RawBase:  srv.URL + "/raw",
			Codeload: srv.URL,
		},
		Doer:       &fakeRemoteBundleGHDoer{client: srv.Client()},
		Cooldown:   githubfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
}

func setupURITemplateHubServer(t *testing.T, gh *multiRepoFakeGitHub) (*Server, store.Store) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	srv, st := testServer(t)
	srv.workstation = false
	stor, err := storage.NewLocal(storage.Config{LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	srv.SetStorage(stor)
	srv.SetSecretBackend(secret.NewLocalBackend(st, srv.HubID(), "test-secret"))
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: true,
		experiments.ProjectApplications:    true,
	})
	srv.templateGitHubClient = gh.client(t)
	return srv, st
}

func TestProjectApp_URITemplates_ImportUpgradeForkRollback(t *testing.T) {
	const (
		appSHA1  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		tmplSHA1 = "1111111111111111111111111111111111111111"
		tmplSHA2 = "2222222222222222222222222222222222222222"
		appSHA2  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		srcURL   = "https://github.com/acme/apps/tree/main/demo-app"
	)

	manifestURI := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: uri-demo
  version: 1.0.0
application:
  mountName: uri-demo
harnessConfigs:
  - slug: app-hc
    path: harness-configs/app-hc
templates:
  - slug: local-worker
    path: templates/local-worker
  - slug: ext-reviewer
    uri: gh://acme/shared/roles/reviewer@main
`
	manifestForkedLocal := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: uri-demo
  version: 1.1.0
application:
  mountName: uri-demo
harnessConfigs:
  - slug: app-hc
    path: harness-configs/app-hc
templates:
  - slug: local-worker
    path: templates/local-worker
  - slug: ext-reviewer
    path: templates/ext-reviewer
`

	gh := &multiRepoFakeGitHub{
		repos: map[string]*fakeRepoState{
			"acme/apps": {
				refs: map[string]string{"heads/main": appSHA1},
				filesBySHA: map[string]map[string][]byte{
					appSHA1: {
						"demo-app/scion-project.yaml":                      []byte(manifestURI),
						"demo-app/harness-configs/app-hc/config.yaml":      []byte("harness: claude\n"),
						"demo-app/templates/local-worker/scion-agent.yaml": []byte("default_harness_config: app-hc\n"),
					},
					appSHA2: {
						"demo-app/scion-project.yaml":                      []byte(manifestForkedLocal),
						"demo-app/harness-configs/app-hc/config.yaml":      []byte("harness: claude\n"),
						"demo-app/templates/local-worker/scion-agent.yaml": []byte("default_harness_config: app-hc\n"),
						"demo-app/templates/ext-reviewer/scion-agent.yaml": []byte("default_harness_config: app-hc\n"),
						"demo-app/templates/ext-reviewer/system-prompt.md": []byte("Forked local reviewer prompt\n"),
					},
				},
			},
			"acme/shared": {
				refs: map[string]string{"heads/main": tmplSHA1},
				filesBySHA: map[string]map[string][]byte{
					tmplSHA1: {
						"roles/reviewer/scion-agent.yaml": []byte("default_harness_config: app-hc\n"),
						"roles/reviewer/system-prompt.md": []byte("External reviewer v1\n"),
					},
					tmplSHA2: {
						"roles/reviewer/scion-agent.yaml": []byte("default_harness_config: app-hc\n"),
						"roles/reviewer/system-prompt.md": []byte("External reviewer v2\n"),
					},
				},
			},
		},
	}

	srv, st := setupURITemplateHubServer(t, gh)
	ctx := context.Background()

	// 1. Dry-run import --bind-app
	dryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:   srcURL,
		DryRun:      true,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dry-run import = %d (%s)", dryRec.Code, dryRec.Body.String())
	}
	var dryPlan projecttransfer.ImportPlan
	if err := json.Unmarshal(dryRec.Body.Bytes(), &dryPlan); err != nil {
		t.Fatalf("decode dryPlan: %v", err)
	}
	if dryPlan.SnapshotDigest == "" || len(dryPlan.ResolvedTemplates) != 1 {
		t.Fatalf("expected SnapshotDigest and 1 ResolvedTemplate, got digest=%q resolved=%+v", dryPlan.SnapshotDigest, dryPlan.ResolvedTemplates)
	}
	if dryPlan.ResolvedTemplates[0].Commit != tmplSHA1 || dryPlan.ResolvedTemplates[0].URI != "gh://acme/shared/roles/reviewer@main" {
		t.Fatalf("unexpected dry-run ResolvedTemplate: %+v", dryPlan.ResolvedTemplates[0])
	}

	// 2. TOCTOU check: if floating ref advances between dry-run and apply, apply rejects with 409!
	gh.mu.Lock()
	gh.repos["acme/shared"].refs["heads/main"] = tmplSHA2
	gh.mu.Unlock()
	toctouRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:                    srcURL,
		ExpectedDigest:               dryPlan.SnapshotDigest,
		ExpectedSourceCommit:         appSHA1,
		AcknowledgeExecutableContent: true,
		Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if toctouRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 TOCTOU digest mismatch when floating URI moved, got %d (%s)", toctouRec.Code, toctouRec.Body.String())
	}

	// Reset floating ref back to tmplSHA1 and apply import cleanly.
	gh.mu.Lock()
	gh.repos["acme/shared"].refs["heads/main"] = tmplSHA1
	gh.mu.Unlock()
	applyRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:                    srcURL,
		ExpectedDigest:               dryPlan.SnapshotDigest,
		ExpectedSourceCommit:         appSHA1,
		AcknowledgeExecutableContent: true,
		Application:                  &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if applyRec.Code != http.StatusCreated {
		t.Fatalf("apply import = %d (%s)", applyRec.Code, applyRec.Body.String())
	}
	var importResp ProjectImportResponse
	if err := json.Unmarshal(applyRec.Body.Bytes(), &importResp); err != nil {
		t.Fatalf("decode importResp: %v", err)
	}
	projID := importResp.Project.ID

	// Verify Write Site #1 (importProjectTemplates): SourceURL & SourceCommit recorded for uri:, empty for path:.
	extTmpl, err := st.GetTemplateBySlug(ctx, "ext-reviewer", store.TemplateScopeProject, projID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug(ext-reviewer): %v", err)
	}
	if extTmpl.SourceURL != "gh://acme/shared/roles/reviewer@main" || extTmpl.SourceCommit != tmplSHA1 {
		t.Fatalf("import write site #1 provenance mismatch: url=%q commit=%q", extTmpl.SourceURL, extTmpl.SourceCommit)
	}
	localTmpl, err := st.GetTemplateBySlug(ctx, "local-worker", store.TemplateScopeProject, projID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug(local-worker): %v", err)
	}
	if localTmpl.SourceURL != "" || localTmpl.SourceCommit != "" {
		t.Fatalf("local path: template must have empty provenance, got url=%q commit=%q", localTmpl.SourceURL, localTmpl.SourceCommit)
	}

	// 3. Upgrade on floating ref (appSHA1 UNCHANGED, acme/shared main moves tmplSHA1 -> tmplSHA2).
	gh.mu.Lock()
	gh.repos["acme/shared"].refs["heads/main"] = tmplSHA2
	gh.mu.Unlock()

	upDryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projID+"/app/upgrade", ProjectAppUpgradeRequest{DryRun: true})
	if upDryRec.Code != http.StatusOK {
		t.Fatalf("upgrade dry-run = %d (%s)", upDryRec.Code, upDryRec.Body.String())
	}
	var upDryResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(upDryRec.Body.Bytes(), &upDryResp); err != nil {
		t.Fatalf("decode upDryResp: %v", err)
	}
	if upDryResp.SnapshotDigest == dryPlan.SnapshotDigest {
		t.Fatalf("expected new SnapshotDigest when floating URI template changed")
	}

	upApplyRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projID+"/app/upgrade", ProjectAppUpgradeRequest{
		ExpectedRevision:             importResp.AppBinding.Revision,
		ExpectedDigest:               upDryResp.SnapshotDigest,
		AcknowledgeExecutableContent: true,
	})
	if upApplyRec.Code != http.StatusOK {
		t.Fatalf("upgrade apply = %d (%s)", upApplyRec.Code, upApplyRec.Body.String())
	}
	var upApplyResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(upApplyRec.Body.Bytes(), &upApplyResp); err != nil {
		t.Fatalf("decode upApplyResp: %v", err)
	}

	extTmpl2, err := st.GetTemplateBySlug(ctx, "ext-reviewer", store.TemplateScopeProject, projID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug after floating upgrade: %v", err)
	}
	if extTmpl2.SourceCommit != tmplSHA2 || extTmpl2.SourceURL != "gh://acme/shared/roles/reviewer@main" {
		t.Fatalf("upgrade write site #5 floating ref mismatch: url=%q commit=%q", extTmpl2.SourceURL, extTmpl2.SourceCommit)
	}

	// 4. Fork switch: uri: -> path: (app repo moves appSHA1 -> appSHA2).
	gh.mu.Lock()
	gh.repos["acme/apps"].refs["heads/main"] = appSHA2
	gh.mu.Unlock()

	forkDryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projID+"/app/upgrade", ProjectAppUpgradeRequest{DryRun: true})
	if forkDryRec.Code != http.StatusOK {
		t.Fatalf("fork upgrade dry-run = %d (%s)", forkDryRec.Code, forkDryRec.Body.String())
	}
	var forkDryResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(forkDryRec.Body.Bytes(), &forkDryResp); err != nil {
		t.Fatalf("decode forkDryResp: %v", err)
	}
	forkApplyRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projID+"/app/upgrade", ProjectAppUpgradeRequest{
		ExpectedRevision:             upApplyResp.Binding.Revision,
		ExpectedDigest:               forkDryResp.SnapshotDigest,
		AcknowledgeExecutableContent: true,
	})
	if forkApplyRec.Code != http.StatusOK {
		t.Fatalf("fork upgrade apply = %d (%s)", forkApplyRec.Code, forkApplyRec.Body.String())
	}
	var forkApplyResp ProjectAppUpgradeResponse
	if err := json.Unmarshal(forkApplyRec.Body.Bytes(), &forkApplyResp); err != nil {
		t.Fatalf("decode forkApplyResp: %v", err)
	}

	// Verify SourceURL and SourceCommit are explicitly cleared to "" on uri: -> path:.
	forkedTmpl, err := st.GetTemplateBySlug(ctx, "ext-reviewer", store.TemplateScopeProject, projID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug after fork switch: %v", err)
	}
	if forkedTmpl.SourceURL != "" || forkedTmpl.SourceCommit != "" {
		t.Fatalf("expected SourceURL and SourceCommit cleared on uri:->path: fork switch, got url=%q commit=%q", forkedTmpl.SourceURL, forkedTmpl.SourceCommit)
	}

	// 5. Offline zero-network rollback back to tmplSHA2 revision!
	gh.blockAll.Store(true)
	reqsBeforeRollback := gh.requestCount.Load()

	rbApplyRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+projID+"/app/rollback", ProjectAppRollbackRequest{
		ExpectedRevision:             forkApplyResp.Binding.Revision,
		AcknowledgeExecutableContent: true,
	})
	if rbApplyRec.Code != http.StatusOK {
		t.Fatalf("offline rollback = %d (%s)", rbApplyRec.Code, rbApplyRec.Body.String())
	}
	if got := gh.requestCount.Load(); got != reqsBeforeRollback {
		t.Fatalf("rollback must make ZERO outbound network calls, got %d new requests", got-reqsBeforeRollback)
	}

	rolledTmpl, err := st.GetTemplateBySlug(ctx, "ext-reviewer", store.TemplateScopeProject, projID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug after rollback: %v", err)
	}
	if rolledTmpl.SourceURL != "gh://acme/shared/roles/reviewer@main" || rolledTmpl.SourceCommit != tmplSHA2 {
		t.Fatalf("rollback must restore prior SourceURL/SourceCommit: got url=%q commit=%q", rolledTmpl.SourceURL, rolledTmpl.SourceCommit)
	}
}

func TestProjectApp_URITemplates_PrivateRepoAuthCascadeAndAttachWriteSites(t *testing.T) {
	const (
		appSHA  = "cccccccccccccccccccccccccccccccccccccccc"
		tmplSHA = "3333333333333333333333333333333333333333"
		userPAT = "ghp_user_secret_pat_for_private_repo_123"
		hubPAT  = "ghp_hub_secret_pat_for_private_repo_456"
		projPAT = "ghp_proj_secret_pat_for_private_repo_789"
		srcURL  = "https://github.com/acme/priv-app/tree/v1/app"
	)

	manifestYAML := `apiVersion: scion.dev/v1alpha2
kind: ProjectTemplateBundle
metadata:
  name: priv-demo
  version: 1.0.0
application:
  mountName: priv-demo
templates:
  - slug: priv-new
    uri: gh://acme/priv-shared/roles/rev@v1
  - slug: priv-rev
    uri: gh://acme/priv-shared/roles/rev@v1
  - slug: priv-adopt
    uri: https://github.com/acme/priv-shared/tree/v1/roles/adopt
`
	adoptAgentYAML := []byte("default_harness_config: claude\n")

	gh := &multiRepoFakeGitHub{
		repos: map[string]*fakeRepoState{
			"acme/priv-app": {
				requireToken: userPAT,
				refs:         map[string]string{"tags/v1": appSHA},
				filesBySHA: map[string]map[string][]byte{
					appSHA: {
						"app/scion-project.yaml": []byte(manifestYAML),
					},
				},
			},
			"acme/priv-shared": {
				requireToken: userPAT,
				refs:         map[string]string{"tags/v1": tmplSHA},
				filesBySHA: map[string]map[string][]byte{
					tmplSHA: {
						"roles/rev/scion-agent.yaml":   []byte("default_harness_config: claude\n"),
						"roles/adopt/scion-agent.yaml": adoptAgentYAML,
					},
				},
			},
		},
	}

	srv, st := setupURITemplateHubServer(t, gh)
	ctx := context.Background()

	// 1. Unauthenticated pre-project import fails cleanly without leaking any secret.
	unauthRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:   srcURL,
		DryRun:      true,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if unauthRec.Code == http.StatusOK {
		t.Fatalf("expected unauthenticated private repo import to fail, got 200")
	}

	// 2. D2 User-then-Hub cascade: Hub secret works as fallback when user has no secret.
	gh.mu.Lock()
	gh.repos["acme/priv-app"].requireToken = hubPAT
	gh.repos["acme/priv-shared"].requireToken = hubPAT
	gh.mu.Unlock()
	if _, _, err := srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:       "GITHUB_TOKEN",
		Value:      hubPAT,
		SecretType: store.SecretTypeEnvironment,
		Scope:      secret.ScopeHub,
		ScopeID:    srv.HubID(),
	}); err != nil {
		t.Fatalf("set hub secret: %v", err)
	}
	hubRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:   srcURL,
		DryRun:      true,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if hubRec.Code != http.StatusOK {
		t.Fatalf("expected hub secret fallback to succeed, got %d (%s)", hubRec.Code, hubRec.Body.String())
	}

	// 3. D2 User secret takes precedence over Hub secret!
	gh.mu.Lock()
	gh.repos["acme/priv-app"].requireToken = userPAT
	gh.repos["acme/priv-shared"].requireToken = userPAT
	gh.mu.Unlock()
	if _, _, err := srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:       "GITHUB_TOKEN",
		Value:      userPAT,
		SecretType: store.SecretTypeEnvironment,
		Scope:      secret.ScopeUser,
		ScopeID:    DevUserID,
	}); err != nil {
		t.Fatalf("set user secret: %v", err)
	}
	userRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		SourceURL:   srcURL,
		DryRun:      true,
		Application: &projecttransfer.ApplicationImportOptions{Bind: true},
	})
	if userRec.Code != http.StatusOK {
		t.Fatalf("expected user secret to take precedence over hub secret, got %d (%s)", userRec.Code, userRec.Body.String())
	}

	// 4. Existing-project attach: project convention secret (GH_ACME__PRIV_SHARED)
	// + Write sites #2 (create), #3 (replace), #4 (adopt)!
	gh.mu.Lock()
	gh.repos["acme/priv-app"].requireToken = projPAT
	gh.repos["acme/priv-shared"].requireToken = projPAT
	gh.mu.Unlock()

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "attach-uri-proj",
		Slug: "attach-uri-proj",
	}
	if err := st.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if _, _, err := srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:       "GH_ACME",
		Value:      projPAT,
		SecretType: store.SecretTypeEnvironment,
		Scope:      secret.ScopeProject,
		ScopeID:    proj.ID,
	}); err != nil {
		t.Fatalf("set project secret: %v", err)
	}

	// Pre-create two user-owned templates:
	// - "priv-rev" with different content -> will be replaced (Pass B, write site #3)
	// - "priv-adopt" with identical content -> will be adopted (Pass C, write site #4)
	stor := srv.GetStorage()
	seedUserTemplate := func(slug string, agentYAML []byte) {
		t.Helper()
		tmpl := &store.Template{
			ID:        api.NewUUID(),
			Name:      slug,
			Slug:      slug,
			Scope:     store.TemplateScopeProject,
			ScopeID:   proj.ID,
			Status:    store.TemplateStatusActive,
			CreatedBy: DevUserID,
			Layout:    store.TemplateLayoutBlobs,
		}
		sp := srv.templateBlobStoragePath(tmpl)
		tmpl.StoragePath = sp
		tmpl.StorageBucket = stor.Bucket()
		tmpl.StorageURI = storage.StorageURIForPath(storageProviderOf(stor), stor.Bucket(), sp)
		sum := sha256.Sum256(agentYAML)
		h := hex.EncodeToString(sum[:])
		bp := templateBlobPath(sp, h)
		if _, err := stor.Upload(ctx, bp, bytes.NewReader(agentYAML), storage.UploadOptions{}); err != nil {
			t.Fatalf("upload seed blob: %v", err)
		}
		if err := srv.commitTemplateFiles(ctx, tmpl, []store.TemplateFile{
			{Path: "scion-agent.yaml", Size: int64(len(agentYAML)), Hash: "sha256:" + h, Mode: "0644"},
		}, commitOpts{create: true, written: map[string]bool{bp: true}}); err != nil {
			t.Fatalf("commit seed template %q: %v", slug, err)
		}
	}
	seedUserTemplate("priv-rev", []byte("default_harness_config: gemini\n"))
	seedUserTemplate("priv-adopt", adoptAgentYAML)

	resolutions := map[string]string{
		"template/priv-rev":   "replace",
		"template/priv-adopt": "adopt",
	}
	attachDryRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
		SourceURL:   srcURL,
		DryRun:      true,
		Resolutions: resolutions,
	})
	if attachDryRec.Code != http.StatusOK {
		t.Fatalf("attach dry-run = %d (%s)", attachDryRec.Code, attachDryRec.Body.String())
	}
	var attachDry ProjectAppUpgradeResponse
	if err := json.Unmarshal(attachDryRec.Body.Bytes(), &attachDry); err != nil {
		t.Fatalf("decode attachDry: %v", err)
	}

	attachApplyRec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/"+proj.ID+"/app/attach", ProjectAppAttachRequest{
		SourceURL:                    srcURL,
		ExpectedDigest:               attachDry.SnapshotDigest,
		ExpectedSourceCommit:         appSHA,
		AcknowledgeExecutableContent: true,
		Resolutions:                  resolutions,
	})
	if attachApplyRec.Code != http.StatusOK {
		t.Fatalf("attach apply = %d (%s)", attachApplyRec.Code, attachApplyRec.Body.String())
	}

	// Verify Write site #2 (attach Pass A create) recorded SourceURL & SourceCommit.
	created, err := st.GetTemplateBySlug(ctx, "priv-new", store.TemplateScopeProject, proj.ID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug(priv-new): %v", err)
	}
	if created.SourceURL != "gh://acme/priv-shared/roles/rev@v1" || created.SourceCommit != tmplSHA {
		t.Fatalf("attach create write site #2 mismatch: url=%q commit=%q", created.SourceURL, created.SourceCommit)
	}

	// Verify Write site #3 (replace) recorded SourceURL & SourceCommit.
	replaced, err := st.GetTemplateBySlug(ctx, "priv-rev", store.TemplateScopeProject, proj.ID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug(priv-rev): %v", err)
	}
	if replaced.SourceURL != "gh://acme/priv-shared/roles/rev@v1" || replaced.SourceCommit != tmplSHA {
		t.Fatalf("attach replace write site #3 mismatch: url=%q commit=%q", replaced.SourceURL, replaced.SourceCommit)
	}

	// Verify Write site #4 (adopt) recorded SourceURL & SourceCommit.
	adopted, err := st.GetTemplateBySlug(ctx, "priv-adopt", store.TemplateScopeProject, proj.ID)
	if err != nil {
		t.Fatalf("GetTemplateBySlug(priv-adopt): %v", err)
	}
	if adopted.SourceURL != "https://github.com/acme/priv-shared/tree/v1/roles/adopt" || adopted.SourceCommit != tmplSHA {
		t.Fatalf("attach adopt write site #4 mismatch: url=%q commit=%q", adopted.SourceURL, adopted.SourceCommit)
	}
}

func TestPreProjectSCMCredential_FailClosedOnMissingOrMismatchedPrincipal(t *testing.T) {
	gh := &multiRepoFakeGitHub{}
	srv, _ := setupURITemplateHubServer(t, gh)
	ctx := context.Background()

	const hubPAT = "ghp_hub_secret_must_not_leak_to_unauthenticated_callers"
	if _, _, err := srv.secretBackend.Set(ctx, &secret.SetSecretInput{
		Name:       "GITHUB_TOKEN",
		Value:      hubPAT,
		SecretType: store.SecretTypeEnvironment,
		Scope:      secret.ScopeHub,
		ScopeID:    srv.HubID(),
	}); err != nil {
		t.Fatalf("set hub secret: %v", err)
	}

	repo := scm.Repo{
		Provider: scm.GitHub,
		Host:     githubfetch.DefaultEndpoint().WebHost,
		Path:     scm.RepoPath{"acme", "shared"},
	}

	// Nil user (no Requester and no user identity on context) must fail closed
	// to CredAnonymous and NOT fall through to Hub secrets.
	credNilUser := srv.scmCredential(ctx, scmCredRequest{
		Repo:    repo,
		Scope:   scmScopeUserThenHub,
		ScopeID: DevUserID,
	})
	if credNilUser.Kind != scmfetch.CredAnonymous || credNilUser.Token != "" {
		t.Fatalf("expected CredAnonymous when user is nil, got kind=%v token_set=%v", credNilUser.Kind, credNilUser.Token != "")
	}

	// Mismatched requester vs ScopeID must fail closed to CredAnonymous and NOT
	// fall through to Hub secrets.
	otherUser := NewAuthenticatedUser(api.NewUUID(), "other@example.com", "Other", "member", "dev")
	credMismatch := srv.scmCredential(ctx, scmCredRequest{
		Repo:      repo,
		Scope:     scmScopeUserThenHub,
		ScopeID:   DevUserID,
		Requester: otherUser,
	})
	if credMismatch.Kind != scmfetch.CredAnonymous || credMismatch.Token != "" {
		t.Fatalf("expected CredAnonymous when requester != ScopeID, got kind=%v token_set=%v", credMismatch.Kind, credMismatch.Token != "")
	}

	// Matching authenticated user with no user secret falls through cleanly to Hub secret.
	devUser := NewAuthenticatedUser(DevUserID, "dev@example.com", "Dev", "admin", "dev")
	credValid := srv.scmCredential(ctx, scmCredRequest{
		Repo:      repo,
		Scope:     scmScopeUserThenHub,
		ScopeID:   DevUserID,
		Requester: devUser,
	})
	if credValid.Kind != scmfetch.CredSecret || credValid.Token != hubPAT {
		t.Fatalf("expected Hub secret fallback for valid matching user, got kind=%v", credValid.Kind)
	}
}
