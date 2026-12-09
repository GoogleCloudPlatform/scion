//go:build !no_sqlite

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

package hub

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha1" //nolint:gosec // git blob object IDs are SHA-1
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/gitlabfetch/gitlabfake"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/projecttransfer"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildTestBundleFiles generates a valid project template bundle via
// projectbundle.Write and returns its unpacked files (relative to bundle root),
// its canonical digest, and the raw .scion-project.tgz bytes.
func buildTestBundleFiles(t *testing.T, name, tmplSlug string) (map[string][]byte, string, []byte) {
	t.Helper()
	agentYAML := []byte("default_harness_config: claude\n")
	sysPrompt := []byte("You are a helpful coding assistant.\n")
	files := []projectbundle.FileContent{
		{Path: "templates/" + tmplSlug + "/scion-agent.yaml", Mode: 0o644, Data: agentYAML},
		{Path: "templates/" + tmplSlug + "/system-prompt.md", Mode: 0o644, Data: sysPrompt},
	}
	manifest := &projectbundle.Manifest{
		APIVersion: projectbundle.APIVersionV1Alpha1,
		Kind:       projectbundle.KindProjectTemplateBundle,
		Metadata: projectbundle.Metadata{
			Name:        name,
			DisplayName: "Remote " + name,
			Version:     "1.0.0",
			Description: "Remote test bundle",
		},
		Templates: []projectbundle.TemplateEntry{
			{
				Slug: tmplSlug,
				Name: tmplSlug,
				Path: "templates/" + tmplSlug,
			},
		},
	}

	var tgz bytes.Buffer
	digest, err := projectbundle.Write(&tgz, manifest, files, projectbundle.WorkstationLimits())
	require.NoError(t, err)

	// Unpack the generated archive (stripping the single top-level dir) to get
	// the exact manifest + file tree that would live in a Git folder.
	gzr, err := gzip.NewReader(bytes.NewReader(tgz.Bytes()))
	require.NoError(t, err)
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	out := make(map[string][]byte)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		_, rel, ok := strings.Cut(hdr.Name, "/")
		require.True(t, ok, "expected top-level dir in %q", hdr.Name)
		data, err := io.ReadAll(tr)
		require.NoError(t, err)
		out[rel] = data
	}
	return out, digest, tgz.Bytes()
}

type fakeRemoteBundleGitHub struct {
	mu           sync.Mutex
	refs         map[string]string
	filesByPath  map[string]map[string][]byte
	forceStatus  int
	forceHeaders map[string]string
	forceBody    string
	requests     int
}

type fakeRemoteBundleGHDoer struct {
	client *http.Client
}

func (d *fakeRemoteBundleGHDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL, nil)
	if err != nil {
		return nil, err
	}
	if r.Authorization != "" {
		req.Header.Set("Authorization", r.Authorization)
	}
	for k, vals := range r.Header {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	return &githubfetch.Response{Status: resp.StatusCode, Header: resp.Header, Body: resp.Body}, nil
}

func (f *fakeRemoteBundleGitHub) client(t *testing.T) *githubfetch.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests++
		forceStatus := f.forceStatus
		forceHeaders := f.forceHeaders
		forceBody := f.forceBody
		refs := make(map[string]string, len(f.refs))
		for k, v := range f.refs {
			refs[k] = v
		}
		filesByPath := make(map[string]map[string][]byte, len(f.filesByPath))
		for sub, m := range f.filesByPath {
			cp := make(map[string][]byte, len(m))
			for k, v := range m {
				cp[k] = v
			}
			filesByPath[sub] = cp
		}
		f.mu.Unlock()

		if forceStatus != 0 {
			for k, v := range forceHeaders {
				w.Header().Set(k, v)
			}
			w.WriteHeader(forceStatus)
			_, _ = w.Write([]byte(forceBody))
			return
		}

		p := r.URL.Path
		switch {
		case strings.Contains(p, "/git/matching-refs/heads/"):
			var entries []map[string]any
			for refName, sha := range refs {
				if strings.HasPrefix(refName, "refs/heads/") {
					entries = append(entries, map[string]any{
						"ref":    refName,
						"object": map[string]any{"type": "commit", "sha": sha},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(entries)
		case strings.Contains(p, "/git/matching-refs/tags/"):
			var entries []map[string]any
			for refName, sha := range refs {
				if strings.HasPrefix(refName, "refs/tags/") {
					entries = append(entries, map[string]any{
						"ref":    refName,
						"object": map[string]any{"type": "commit", "sha": sha},
					})
				}
			}
			_ = json.NewEncoder(w).Encode(entries)
		case strings.Contains(p, "/commits/"):
			idx := strings.Index(p, "/commits/")
			ref := p[idx+len("/commits/"):]
			sha, ok := refs[ref]
			if !ok {
				sha, ok = refs["refs/heads/"+ref]
			}
			if !ok {
				sha, ok = refs["refs/tags/"+ref]
			}
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(sha))
		case strings.Contains(p, "/git/trees/"):
			idx := strings.Index(p, "/git/trees/")
			treeish := p[idx+len("/git/trees/"):]
			subPath := ""
			if _, after, ok := strings.Cut(treeish, ":"); ok {
				subPath = strings.Trim(after, "/")
			}
			files, ok := filesByPath[subPath]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var treeEntries []map[string]any
			for rel, body := range files {
				h := sha1.New() //nolint:gosec // git blob object IDs are SHA-1
				_, _ = fmt.Fprintf(h, "blob %d\x00", len(body))
				_, _ = h.Write(body)
				treeEntries = append(treeEntries, map[string]any{
					"path": rel,
					"mode": "100644",
					"type": "blob",
					"sha":  hex.EncodeToString(h.Sum(nil)),
					"size": len(body),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sha":       "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
				"truncated": false,
				"tree":      treeEntries,
			})
		case strings.Contains(p, "/tarball/") || strings.Contains(p, "/archive/"):
			var sha string
			if idx := strings.Index(p, "/tarball/"); idx >= 0 {
				sha = p[idx+len("/tarball/"):]
			} else if idx := strings.Index(p, "/archive/"); idx >= 0 {
				sha = strings.TrimSuffix(p[idx+len("/archive/"):], ".tar.gz")
			}
			var buf bytes.Buffer
			gzw := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gzw)
			_ = tw.WriteHeader(&tar.Header{
				Typeflag:   tar.TypeXGlobalHeader,
				Name:       "pax_global_header",
				PAXRecords: map[string]string{"comment": sha},
			})
			for subPath, files := range filesByPath {
				prefix := "repo-" + sha + "/"
				if subPath != "" {
					prefix += subPath + "/"
				}
				for rel, body := range files {
					_ = tw.WriteHeader(&tar.Header{
						Typeflag: tar.TypeReg,
						Name:     prefix + rel,
						Mode:     0o644,
						Size:     int64(len(body)),
					})
					_, _ = tw.Write(body)
				}
			}
			_ = tw.Close()
			_ = gzw.Close()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(buf.Bytes())
		default:
			parts := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 4)
			if len(parts) == 4 {
				fullPath := strings.Trim(parts[3], "/")
				for subPath, files := range filesByPath {
					for rel, body := range files {
						cand := strings.Trim(rel, "/")
						if subPath != "" {
							cand = strings.Trim(subPath, "/") + "/" + cand
						}
						if cand == fullPath {
							w.WriteHeader(http.StatusOK)
							_, _ = w.Write(body)
							return
						}
					}
				}
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	ep := githubfetch.Endpoint{APIBase: srv.URL, RawBase: srv.URL, WebHost: srv.URL, Codeload: srv.URL}
	return githubfetch.New(githubfetch.Options{
		Endpoint:   ep,
		Doer:       &fakeRemoteBundleGHDoer{client: srv.Client()},
		Cooldown:   githubfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
}

func setupRemoteBundleTestServer(t *testing.T, enableBundles, enableMultiProvider bool) (*Server, store.Store) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	srv, s := testServer(t)
	stor, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "test",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(stor)
	setExperimentOverrides(t, srv, map[string]bool{
		experiments.ProjectTemplateBundles: enableBundles,
		experiments.SCMMultiProvider:       enableMultiProvider,
	})
	return srv, s
}

func doMultipartBundleImport(t *testing.T, srv *Server, req projecttransfer.ImportRequest, tgzBytes []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	reqRaw, err := json.Marshal(req)
	require.NoError(t, err)
	reqPart, err := mw.CreateFormField("request")
	require.NoError(t, err)
	_, err = reqPart.Write(reqRaw)
	require.NoError(t, err)

	if tgzBytes != nil {
		filePart, err := mw.CreateFormFile("bundle", "bundle.scion-project.tgz")
		require.NoError(t, err)
		_, err = filePart.Write(tgzBytes)
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())

	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/import", &body)
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())
	httpReq.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httpReq)
	return rec
}

func TestProjectBundle_RemoteImportGitHub_DryRunApplyAndPinning(t *testing.T) {
	srv, s := setupRemoteBundleTestServer(t, true, false)

	const (
		sha1      = "1111111111111111111111111111111111111111"
		sha2      = "2222222222222222222222222222222222222222"
		sourceURL = "https://github.com/acme/bundles/tree/main/web-team"
	)

	bundleFiles, wantDigest, tgzBytes := buildTestBundleFiles(t, "web-team", "coder")
	fakeGH := &fakeRemoteBundleGitHub{
		refs: map[string]string{"refs/heads/main": sha1},
		filesByPath: map[string]map[string][]byte{
			"web-team": bundleFiles,
		},
	}
	srv.templateGitHubClient = fakeGH.client(t)

	// 1. Dry-run returns digest and sourceCommit, writing nothing to store.
	rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:    true,
		SourceURL: sourceURL,
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var plan projecttransfer.ImportPlan
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &plan))
	assert.Equal(t, wantDigest, plan.Digest)
	assert.Equal(t, sha1, plan.SourceCommit)
	assert.Equal(t, "remote-web-team", plan.Slug)

	projs, err := s.ListProjects(context.Background(), store.ProjectFilter{}, store.ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, projs.Items, "dry-run must not create any project")

	// 2. Real apply without expectedSourceCommit is refused with 422.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:                       false,
		SourceURL:                    sourceURL,
		ExpectedDigest:               plan.Digest,
		AcknowledgeExecutableContent: true,
	})
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "expectedSourceCommit")

	// 3. Real apply with mismatched expectedSourceCommit (TOCTOU: branch advanced
	// from sha1 to sha2 between dry-run and apply) is refused with 409.
	fakeGH.mu.Lock()
	fakeGH.refs["refs/heads/main"] = sha2
	fakeGH.mu.Unlock()

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:                       false,
		SourceURL:                    sourceURL,
		ExpectedDigest:               plan.Digest,
		ExpectedSourceCommit:         sha1,
		AcknowledgeExecutableContent: true,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), projectbundle.ErrCodeIntegrityMismatch)
	assert.Contains(t, rec.Body.String(), sha2)

	// Control chars in mismatched expectedSourceCommit must be escaped.
	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:                       false,
		SourceURL:                    sourceURL,
		ExpectedDigest:               plan.Digest,
		ExpectedSourceCommit:         "bad\x1b[31mcommit",
		AcknowledgeExecutableContent: true,
	})
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "\x1b")
	assert.Contains(t, rec.Body.String(), `\x1b`)

	// Restore branch to sha1 and verify real apply succeeds with both pins.
	fakeGH.mu.Lock()
	fakeGH.refs["refs/heads/main"] = sha1
	fakeGH.mu.Unlock()

	rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
		DryRun:                       false,
		SourceURL:                    sourceURL,
		ExpectedDigest:               plan.Digest,
		ExpectedSourceCommit:         plan.SourceCommit,
		AcknowledgeExecutableContent: true,
	})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var impResp ProjectImportResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &impResp))
	require.NotNil(t, impResp.Project)
	assert.Equal(t, wantDigest, impResp.Digest)
	assert.Equal(t, sha1, impResp.SourceCommit)
	assert.Equal(t, sourceURL+"@"+sha1, impResp.Project.Annotations[AnnotationBundleSource])
	assert.Equal(t, wantDigest, impResp.Project.Annotations[AnnotationBundleDigest])

	// Verify template was imported into the new project.
	tmpls, err := s.ListTemplates(context.Background(), store.TemplateFilter{
		Scope:   store.TemplateScopeProject,
		ScopeID: impResp.Project.ID,
	}, store.ListOptions{})
	require.NoError(t, err)
	require.Len(t, tmpls.Items, 1)
	assert.Equal(t, "coder", tmpls.Items[0].Slug)

	// 4. Passing expectedSourceCommit on a multipart upload (no commit) fails closed with 409.
	rec = doMultipartBundleImport(t, srv, projecttransfer.ImportRequest{
		DryRun:                       false,
		ExpectedDigest:               wantDigest,
		ExpectedSourceCommit:         sha1,
		AcknowledgeExecutableContent: true,
	}, tgzBytes)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), projectbundle.ErrCodeIntegrityMismatch)
}

func TestProjectBundle_RemoteImportGitLab_MultiProvider(t *testing.T) {
	const (
		glSHA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		gitlabURL = "https://gitlab.com/acme/bundles/-/tree/main/web-team"
	)

	bundleFiles, wantDigest, _ := buildTestBundleFiles(t, "gl-team", "reviewer")
	prefixedFiles := make(map[string][]byte, len(bundleFiles))
	for rel, data := range bundleFiles {
		prefixedFiles["web-team/"+rel] = data
	}

	fakeGL := gitlabfake.New()
	defer fakeGL.Close()
	repo := gitlabfake.NewRepo("acme/bundles")
	repo.Private = false
	repo.Branches["main"] = glSHA
	repo.AddCommit(glSHA, prefixedFiles)
	fakeGL.AddRepo(repo)

	newGLClient := func() *gitlabfetch.Client {
		ep := gitlabfetch.DefaultEndpoint()
		return gitlabfetch.New(gitlabfetch.Options{
			Endpoint:   ep,
			Doer:       fakeGL.Doer(),
			Cooldown:   scmfetch.NewCooldown(nil),
			MaxRetries: 0,
		})
	}

	t.Run("refused when scm.multi_provider is off", func(t *testing.T) {
		srv, _ := setupRemoteBundleTestServer(t, true, false)
		srv.templateGitLabClient = newGLClient()
		fakeGL.ResetRequests()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:    true,
			SourceURL: gitlabURL,
		})
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), ErrCodeInvalidRequest)
		assert.Empty(t, fakeGL.Requests(), "must not contact GitLab when scm.multi_provider is off")
	})

	t.Run("succeeds when scm.multi_provider is on", func(t *testing.T) {
		srv, _ := setupRemoteBundleTestServer(t, true, true)
		srv.templateGitLabClient = newGLClient()
		fakeGL.ResetRequests()

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:    true,
			SourceURL: gitlabURL,
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var plan projecttransfer.ImportPlan
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &plan))
		assert.Equal(t, wantDigest, plan.Digest)
		assert.Equal(t, glSHA, plan.SourceCommit)

		rec = doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:                       false,
			SourceURL:                    gitlabURL,
			ExpectedDigest:               plan.Digest,
			ExpectedSourceCommit:         plan.SourceCommit,
			AcknowledgeExecutableContent: true,
		})
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

		var impResp ProjectImportResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &impResp))
		require.NotNil(t, impResp.Project)
		assert.Equal(t, glSHA, impResp.SourceCommit)
		assert.Equal(t, gitlabURL+"@"+glSHA, impResp.Project.Annotations[AnnotationBundleSource])
	})
}

func TestProjectBundle_RemoteImportSecurity_DisallowedHostsAndValidation(t *testing.T) {
	srv, _ := setupRemoteBundleTestServer(t, true, false)

	// AC-S7: Hosted Hub refuses disallowed/private/SSRF hosts via refuseImportSource
	// without echoing the raw URL or credentials.
	disallowedURLs := []string{
		"http://127.0.0.1:8080/bundle.scion-project.tgz",
		"http://[::1]/bundle.scion-project.tgz",
		"http://169.254.169.254/latest/meta-data/",
		"https://evil.example.com/bundle.scion-project.tgz",
		"file:///etc/passwd",
		"/etc/passwd",
		"https://user:supersecret@github.com/acme/bundles/tree/main/web-team",
	}
	for _, rawURL := range disallowedURLs {
		t.Run("hosted_refuses_"+rawURL, func(t *testing.T) {
			rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
				DryRun:    true,
				SourceURL: rawURL,
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "supersecret")
			assert.NotContains(t, rec.Body.String(), "169.254.169.254")
			assert.NotContains(t, rec.Body.String(), "evil.example.com")
		})
	}

	t.Run("workstation_refuses_local_path_sourceUrl", func(t *testing.T) {
		wsSrv, _ := setupRemoteBundleTestServer(t, true, false)
		wsSrv.workstation = true
		for _, local := range []string{"/etc/passwd", "file:///etc/passwd", "./relative.tgz"} {
			rec := doRequest(t, wsSrv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
				DryRun:    true,
				SourceURL: local,
			})
			assert.Equal(t, http.StatusBadRequest, rec.Code, local+": "+rec.Body.String())
		}
	})

	t.Run("control_chars_in_sourceUrl_rejected", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:    true,
			SourceURL: "https://github.com/acme/bundles\x1b[31m",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.NotContains(t, rec.Body.String(), "\x1b")
	})

	t.Run("empty_sourceUrl_in_json_rejected", func(t *testing.T) {
		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun: true,
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "sourceUrl")
	})

	t.Run("unknown_json_field_rejected", func(t *testing.T) {
		httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/import",
			strings.NewReader(`{"dryRun":true,"sourceUrl":"https://github.com/acme/bundles","unknownField":1}`))
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httpReq)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("multipart_combined_with_sourceUrl_rejected", func(t *testing.T) {
		_, _, tgzBytes := buildTestBundleFiles(t, "combo", "coder")
		rec := doMultipartBundleImport(t, srv, projecttransfer.ImportRequest{
			DryRun:    true,
			SourceURL: "https://github.com/acme/bundles/tree/main/combo",
		}, tgzBytes)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "sourceUrl")
	})

	t.Run("unsupported_content_type_rejected", func(t *testing.T) {
		httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/projects/import", strings.NewReader("hello"))
		httpReq.Header.Set("Content-Type", "text/plain")
		httpReq.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httpReq)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	})

	t.Run("remote_folder_missing_manifest_returns_422", func(t *testing.T) {
		fakeGH := &fakeRemoteBundleGitHub{
			refs: map[string]string{"refs/heads/main": "3333333333333333333333333333333333333333"},
			filesByPath: map[string]map[string][]byte{
				"no-manifest": {"README.md": []byte("not a bundle")},
			},
		}
		srv.templateGitHubClient = fakeGH.client(t)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:    true,
			SourceURL: "https://github.com/acme/bundles/tree/main/no-manifest",
		})
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), projectbundle.ErrCodeInvalidBundle)
	})

	t.Run("remote_folder_tampered_file_returns_422_integrity_mismatch", func(t *testing.T) {
		files, _, _ := buildTestBundleFiles(t, "tampered", "coder")
		files["templates/coder/system-prompt.md"] = []byte("TAMPERED CONTENT")
		fakeGH := &fakeRemoteBundleGitHub{
			refs: map[string]string{"refs/heads/main": "4444444444444444444444444444444444444444"},
			filesByPath: map[string]map[string][]byte{
				"tampered": files,
			},
		}
		srv.templateGitHubClient = fakeGH.client(t)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:    true,
			SourceURL: "https://github.com/acme/bundles/tree/main/tampered",
		})
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), projectbundle.ErrCodeIntegrityMismatch)
	})

	t.Run("remote_rate_limit_returns_429_with_retry_after", func(t *testing.T) {
		fakeGH := &fakeRemoteBundleGitHub{
			forceStatus:  http.StatusTooManyRequests,
			forceHeaders: map[string]string{"Retry-After": "42"},
			forceBody:    `{"message":"API rate limit exceeded"}`,
		}
		srv.templateGitHubClient = fakeGH.client(t)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:    true,
			SourceURL: "https://github.com/acme/bundles/tree/main/ratelimited",
		})
		assert.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.NotEmpty(t, rec.Header().Get("Retry-After"))
	})

	t.Run("remote_not_found_returns_400_caller_safe", func(t *testing.T) {
		fakeGH := &fakeRemoteBundleGitHub{
			refs: map[string]string{},
		}
		srv.templateGitHubClient = fakeGH.client(t)

		rec := doRequest(t, srv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:    true,
			SourceURL: "https://github.com/acme/missing/tree/main/web-team",
		})
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "import_failed")
	})

	t.Run("experiment_off_returns_404", func(t *testing.T) {
		offSrv, _ := setupRemoteBundleTestServer(t, false, false)
		rec := doRequest(t, offSrv, http.MethodPost, "/api/v1/projects/import", projecttransfer.ImportRequest{
			DryRun:    true,
			SourceURL: "https://github.com/acme/bundles/tree/main/web-team",
		})
		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	})
}

func TestSanitizeBundleSourceProvenance(t *testing.T) {
	const sha = "1111111111111111111111111111111111111111"
	cases := []struct {
		name      string
		rawURL    string
		commit    string
		want      string
		forbidden []string
	}{
		{
			name:   "empty_input",
			rawURL: "",
			want:   "upload",
		},
		{
			name:   "whitespace_only_input",
			rawURL: "   \t\n ",
			want:   "upload",
		},
		{
			name:   "legitimate_url_with_commit",
			rawURL: "https://github.com/acme/bundles/tree/main/web-team",
			commit: sha,
			want:   "https://github.com/acme/bundles/tree/main/web-team@" + sha,
		},
		{
			name:      "userinfo_query_and_fragment_stripped",
			rawURL:    "https://user:FAKE_PASS_99@github.com/acme/bundles/tree/main/web-team?token=FAKE_TOK_99#frag_tok",
			commit:    sha,
			want:      "https://github.com/acme/bundles/tree/main/web-team@" + sha,
			forbidden: []string{"user", "FAKE_PASS_99", "FAKE_TOK_99", "frag_tok"},
		},
		{
			name:      "bare_token_userinfo_stripped",
			rawURL:    "https://ghp_FAKE_TOKEN_99@github.com/acme/bundles/archive/v1.0.tar.gz?sig=FAKE_SIG_99",
			want:      "https://github.com/acme/bundles/archive/v1.0.tar.gz",
			forbidden: []string{"ghp_FAKE_TOKEN_99", "FAKE_SIG_99"},
		},
		{
			name:   "bare_trailing_question_stripped",
			rawURL: "https://github.com/acme/bundles/archive/v1.0.tar.gz?",
			want:   "https://github.com/acme/bundles/archive/v1.0.tar.gz",
		},
		{
			name:      "ipv6_host_and_port_with_userinfo_and_query",
			rawURL:    "https://alice:FAKE_PASS_99@[2001:db8::1]:8443/acme/bundles?token=FAKE_TOK_99#frag",
			commit:    sha,
			want:      "https://[2001:db8::1]:8443/acme/bundles@" + sha,
			forbidden: []string{"alice", "FAKE_PASS_99", "FAKE_TOK_99", "frag"},
		},
		{
			name:   "ipv6_host_and_port_legitimate",
			rawURL: "https://[2001:db8::1]:8443/acme/bundles",
			want:   "https://[2001:db8::1]:8443/acme/bundles",
		},
		{
			name:      "userinfo_with_question_delimiter",
			rawURL:    "https://alice:FAKE?PASS_99@github.com/org/repo",
			want:      "<redacted>",
			forbidden: []string{"alice", "FAKE", "PASS_99"},
		},
		{
			name:      "userinfo_with_hash_delimiter",
			rawURL:    "https://alice:FAKE#PASS_99@github.com/org/repo",
			want:      "<redacted>",
			forbidden: []string{"alice", "FAKE", "PASS_99"},
		},
		{
			name:      "userinfo_with_slash_delimiter",
			rawURL:    "https://alice:FAKE/PASS_99@github.com/org/repo",
			want:      "<redacted>",
			forbidden: []string{"alice", "FAKE", "PASS_99"},
		},
		{
			name:      "userinfo_with_at_and_slash_delimiter",
			rawURL:    "https://alice:FAKE@ss/PASS_99@github.com/org/repo",
			want:      "<redacted>",
			forbidden: []string{"alice", "FAKE", "PASS_99"},
		},
		{
			name:      "path_segment_before_at",
			rawURL:    "https://user:8443/FAKE_SECRET_99@github.com/org/repo",
			want:      "<redacted>",
			forbidden: []string{"FAKE_SECRET_99"},
		},
		{
			name:      "malformed_port_with_query_token",
			rawURL:    "https://github.com:badport/org/repo?access_token=FAKE_TOKEN_99",
			want:      "<redacted>",
			forbidden: []string{"FAKE_TOKEN_99"},
		},
		{
			name:      "leading_colon_input",
			rawURL:    ":https://alice:FAKE_PASS_99@github.com/org/repo?token=FAKE_TOK",
			want:      "<redacted>",
			forbidden: []string{"alice", "FAKE_PASS_99", "FAKE_TOK"},
		},
		{
			name:      "leading_colon_rclone_input",
			rawURL:    ":s3,secret_access_key=FAKE_KEY_99:bucket/path",
			commit:    sha,
			want:      "<redacted>@" + sha,
			forbidden: []string{"FAKE_KEY_99"},
		},
		{
			name:      "schemeless_input",
			rawURL:    "github.com/org/repo?token=FAKE_TOK_99",
			want:      "<redacted>",
			forbidden: []string{"FAKE_TOK_99"},
		},
		{
			name:      "unparseable_input",
			rawURL:    "://invalid url?token=FAKE_TOK_99",
			want:      "<redacted>",
			forbidden: []string{"FAKE_TOK_99"},
		},
		{
			name:      "control_chars_in_url_and_commit",
			rawURL:    "https://github.com/acme/bundles\x1b[31m",
			commit:    "abc\x1bdef",
			want:      `<redacted>@abc\x1bdef`,
			forbidden: []string{"\x1b"},
		},
		{
			name:      "control_chars_in_commit_with_valid_url",
			rawURL:    "https://github.com/acme/bundles",
			commit:    "abc\x1bdef",
			want:      `https://github.com/acme/bundles@abc\x1bdef`,
			forbidden: []string{"\x1b"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeBundleSourceProvenance(tc.rawURL, tc.commit)
			assert.Equal(t, tc.want, got)
			for _, f := range tc.forbidden {
				assert.NotContains(t, got, f)
			}
		})
	}

	t.Run("truncates_long_url_to_512_bytes_before_commit", func(t *testing.T) {
		longURL := "https://github.com/acme/" + strings.Repeat("a", 600)
		got := sanitizeBundleSourceProvenance(longURL, "deadbeef")
		assert.Equal(t, longURL[:512]+"@deadbeef", got)
	})
}
