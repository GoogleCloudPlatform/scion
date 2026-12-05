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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const reimportTestSource = "https://github.com/acme/repo/tree/main/templates"

func TestResolveTemplateReimportSource(t *testing.T) {
	tests := []struct {
		name     string
		stored   string
		override string
		want     string
		wantCode string
	}{
		{name: "stored github folder", stored: reimportTestSource, want: reimportTestSource},
		{name: "override replaces stored", stored: reimportTestSource, override: "https://github.com/acme/other/tree/dev/t", want: "https://github.com/acme/other/tree/dev/t"},
		{name: "override without scheme is normalized", override: "github.com/acme/repo", want: "https://github.com/acme/repo/tree/main/.scion/templates"},
		{name: "git+https override", override: "git+https://github.com/acme/repo/tree/main/t", want: "https://github.com/acme/repo/tree/main/t"},
		{name: "no stored source", wantCode: "no_source_url"},
		{name: "whitespace stored source", stored: "   ", wantCode: "no_source_url"},
		{name: "builtin source", stored: "builtin://scion/1.0/template/default", wantCode: "unsupported_source"},
		{name: "http stored source", stored: "http://github.com/acme/repo/tree/main/t", wantCode: "unsupported_source"},
		{name: "rclone stored source", stored: ":local:/etc", wantCode: "unsupported_source"},
		{name: "file stored source", stored: "file:///etc/passwd", wantCode: "unsupported_source"},
		{name: "host not allowed", stored: "https://example.com/acme/repo/tree/main/t", wantCode: "unsupported_source"},
		{name: "github subdomain not allowed", stored: "https://other.github.com/acme/repo/tree/main/t", wantCode: "unsupported_source"},
		{name: "lookalike host not allowed", stored: "https://github.com.example.com/acme/repo/tree/main/t", wantCode: "unsupported_source"},
		{name: "loopback host", stored: "https://127.0.0.1/acme/repo/tree/main/t", wantCode: "unsupported_source"},
		{name: "metadata host", stored: "https://169.254.169.254/acme/repo", wantCode: "unsupported_source"},
		{name: "non-default port", stored: "https://github.com:8443/acme/repo/tree/main/t", wantCode: "unsupported_source"},
		{name: "archive url", stored: "https://github.com/acme/repo/archive/refs/heads/main.tar.gz", wantCode: "unsupported_source"},
		{name: "query string", stored: reimportTestSource + "?x=1", wantCode: "unsupported_source"},
		{name: "dot-dot path", stored: "https://github.com/acme/repo/tree/main/../../x", wantCode: "unsupported_source"},
		{name: "owner only", stored: "https://github.com/acme", wantCode: "unsupported_source"},
		{name: "http override", stored: reimportTestSource, override: "http://github.com/acme/repo", wantCode: "unsupported_source"},
		{name: "builtin override", stored: reimportTestSource, override: "builtin://scion/1.0/template/default", wantCode: "unsupported_source"},
		{name: "rclone override", stored: reimportTestSource, override: ":local:/etc", wantCode: "unsupported_source"},
		{name: "other host override", stored: reimportTestSource, override: "https://example.com/t.tgz", wantCode: "unsupported_source"},
		{name: "credentials in stored source", stored: "https://user:secret@github.com/acme/repo/tree/main/t", wantCode: "unsupported_source"},
		{name: "credentials in override", override: "https://user:secret@github.com/acme/repo/tree/main/t", wantCode: "unsupported_source"},
		{name: "token only in override", override: "https://secret@github.com/acme/repo/tree/main/t", wantCode: "unsupported_source"},
	}
	reg := scmfetch.NewRegistry(nil)
	reg.Register(githubfetch.NewFetcher(nil))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, src, got, err := resolveTemplateReimportSourceWithRegistry(reg, false, tt.stored, tt.override)
			if tt.wantCode != "" {
				require.NotNil(t, err, "expected refusal, got %q", got)
				assert.Equal(t, tt.wantCode, err.code)
				assert.NotContains(t, err.message, "secret")
				assert.NotContains(t, err.message, "example.com")
				return
			}
			require.Nil(t, err)
			assert.NotEmpty(t, src.Repo.Path)
			assert.Equal(t, tt.want, got)
		})
	}
}

type tarEntry struct {
	name     string
	body     string
	typeflag byte
	linkname string
	mode     int64 // tar header mode; 0 means 0644
}

// buildTarGz builds a gzip tarball from entries, in order.
func buildTarGz(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		if tf == tar.TypeXGlobalHeader {
			comment := e.body
			if comment == "" {
				comment = "abc123"
			}
			require.NoError(t, tw.WriteHeader(&tar.Header{
				Typeflag: tf, Name: e.name, PAXRecords: map[string]string{"comment": comment},
			}))
			continue
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{Name: e.name, Mode: mode, Typeflag: tf, Linkname: e.linkname}
		if tf == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}
		require.NoError(t, tw.WriteHeader(hdr))
		if tf == tar.TypeReg {
			_, err := tw.Write([]byte(e.body))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gzw.Close())
	return buf.Bytes()
}

// twoTemplateArchive is a GitHub-style archive with two templates under
// templates/: my-template and other-template.
func twoTemplateArchive(t *testing.T, readme string) []byte {
	return buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: defaultFakeReimportSHA},
		{name: "repo-main/", typeflag: tar.TypeDir},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: readme},
		{name: "repo-main/templates/other-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
	})
}

func newReimportAdmin(t *testing.T, s store.Store) *store.User {
	t.Helper()
	ctx := context.Background()
	admin := &store.User{ID: tid("user-reimport-admin"), Email: "reimport-admin@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin}
	require.NoError(t, s.CreateUser(ctx, admin))
	ensureHubMembership(ctx, s, admin.ID)
	ensureAdminRoleBinding(t, s, admin.ID)
	return admin
}

func createReimportTemplate(t *testing.T, s store.Store, id, name, scope, scopeID, sourceURL string) *store.Template {
	t.Helper()
	return createReimportTemplateWithSlug(t, s, id, name, name, scope, scopeID, sourceURL)
}

func createReimportTemplateWithSlug(t *testing.T, s store.Store, id, name, slug, scope, scopeID, sourceURL string) *store.Template {
	t.Helper()
	tmpl := &store.Template{
		ID:        tid(id),
		Name:      name,
		Slug:      slug,
		Harness:   "claude",
		Scope:     scope,
		ScopeID:   scopeID,
		ProjectID: scopeID,
		Status:    store.TemplateStatusActive,
		SourceURL: sourceURL,
	}
	require.NoError(t, s.CreateTemplate(context.Background(), tmpl))
	return tmpl
}

func TestTemplateReimport_RefreshesOnlyTargetTemplate(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-reimport-ok", "my-template", store.TemplateScopeGlobal, "", reimportTestSource)

	fetcher := &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")}
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp ImportTemplatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, []string{"my-template"}, resp.Templates)
	assert.Equal(t, 1, resp.Count)
	assert.Empty(t, fetcher.recordedTarballURLs(), "small folder must use raw strategy without tarball")
	assert.NotEmpty(t, fetcher.recordedRawURLs())
	for _, u := range fetcher.recordedRawURLs() {
		assert.True(t, strings.HasPrefix(u, "https://raw.githubusercontent.com/acme/repo/"+defaultFakeReimportSHA+"/templates/"), "raw URL = %q", u)
	}

	got, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.NotEmpty(t, got.ContentHash, "files should be refreshed")
	assert.Len(t, got.Files, 2)
	assert.Equal(t, store.TemplateStatusActive, got.Status)

	// The other template in the same source is not created by a reimport.
	_, err = s.GetTemplateBySlug(ctx, "other-template", store.TemplateScopeGlobal, "")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestTemplateReimport_OverrideURLIsStored(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-reimport-override", "my-template", store.TemplateScopeGlobal, "", "https://github.com/acme/old/tree/main/templates/my-template")

	fetcher := &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")}
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)

	override := "https://github.com/acme/repo/tree/main/templates"
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport",
		ReimportTemplateRequest{SourceURL: override})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, fetcher.recordedTarballURLs(), "small folder must use raw strategy without tarball")
	assert.NotEmpty(t, fetcher.recordedRawURLs())
	for _, u := range fetcher.recordedRawURLs() {
		assert.True(t, strings.HasPrefix(u, "https://raw.githubusercontent.com/acme/repo/"+defaultFakeReimportSHA+"/templates/"), "raw URL = %q", u)
	}

	got, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, override+"/my-template", got.SourceURL)
}

func TestTemplateReimport_RefusesUnsupportedSources(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)

	// Refused sources must not be fetched at all.
	fetcher := &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")}
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)

	tests := []struct {
		name     string
		stored   string
		override string
		wantCode string
	}{
		{name: "empty", wantCode: "no_source_url"},
		{name: "builtin", stored: "builtin://scion/1.0/template/default", wantCode: "unsupported_source"},
		{name: "http", stored: "http://github.com/acme/repo/tree/main/templates", wantCode: "unsupported_source"},
		{name: "rclone", stored: ":local:/etc", wantCode: "unsupported_source"},
		{name: "host not allowed", stored: "https://example.com/acme/repo/tree/main/templates", wantCode: "unsupported_source"},
		{name: "loopback", stored: "https://127.0.0.1/acme/repo/tree/main/templates", wantCode: "unsupported_source"},
		{name: "credentials in stored", stored: "https://user:secret@github.com/acme/repo/tree/main/templates", wantCode: "unsupported_source"},
		{name: "credentials in override", stored: reimportTestSource, override: "https://user:secret@github.com/acme/repo/tree/main/templates", wantCode: "unsupported_source"},
		{name: "host not allowed in override", stored: reimportTestSource, override: "https://example.com/t.tgz", wantCode: "unsupported_source"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl := createReimportTemplate(t, s, "tmpl-refuse-"+tt.name, "refuse-"+string(rune('a'+i)), store.TemplateScopeGlobal, "", tt.stored)
			var body any
			if tt.override != "" {
				body = ReimportTemplateRequest{SourceURL: tt.override}
			}
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", body)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tt.wantCode)
			assert.NotContains(t, rec.Body.String(), "secret")

			got, err := s.GetTemplate(ctx, tmpl.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.stored, got.SourceURL, "stored source must be unchanged")
		})
	}
	assert.Empty(t, fetcher.recordedURLs(), "refused sources must not be fetched")
}

func TestTemplateReimport_DownloadFailuresAreReported(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-reimport-fail", "my-template", store.TemplateScopeGlobal, "", reimportTestSource)

	for name, tc := range map[string]struct {
		err        error
		wantStatus int
		wantCode   string
		wantSub    string
	}{
		"oversize download":  {&remotefetch.Error{Reason: remotefetch.ReasonTooLarge, Detail: "body over 1 bytes"}, http.StatusBadRequest, "reimport_failed", "size or file count limit"},
		"too many redirects": {&remotefetch.Error{Reason: remotefetch.ReasonRedirects, Detail: "more than 3 redirects"}, http.StatusBadRequest, "reimport_failed", "could not download"},
		"internal address":   {&remotefetch.Error{Reason: remotefetch.ReasonDeniedAddress, Detail: "codeload.github.com resolves to denied address 10.0.0.5"}, http.StatusBadRequest, "reimport_failed", "could not download"},
		"host off the list":  {&remotefetch.Error{Reason: remotefetch.ReasonHostNotAllowed, Detail: `host "other.test" is not allowed`}, http.StatusBadRequest, "reimport_failed", "could not download"},
		"not found":          {&remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusNotFound, Detail: "status 404"}, http.StatusBadRequest, "reimport_failed", "not found"},
		"auth rejected":      {&remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusUnauthorized, Detail: "status 401"}, http.StatusBadRequest, "reimport_failed", "rejected"},
		"forbidden SSO":      {&remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusForbidden, Header: http.Header{"X-Github-Sso": {"required"}}, Detail: "status 403"}, http.StatusBadRequest, "reimport_failed", "SAML SSO"},
		"rate limited 429":   {&remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"45"}}, Detail: "status 429"}, http.StatusTooManyRequests, "rate_limited", "rate limit"},
		"upstream 502":       {&remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusBadGateway, Detail: "status 502"}, http.StatusBadRequest, "reimport_failed", "invalid or inconsistent response"},
	} {
		t.Run(name, func(t *testing.T) {
			srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{err: tc.err})
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
			require.Equal(t, tc.wantStatus, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tc.wantCode)
			assert.Contains(t, rec.Body.String(), tc.wantSub)
			if tc.wantStatus == http.StatusTooManyRequests {
				assert.Equal(t, "45", rec.Header().Get("Retry-After"))
			}
			// Fetch details (hosts, addresses) stay in the server log.
			assert.NotContains(t, rec.Body.String(), "10.0.0.5")
			assert.NotContains(t, rec.Body.String(), "other.test")
		})
	}
}

func TestTemplateReimport_OversizeExtractRefused(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-reimport-bigextract", "my-template", store.TemplateScopeGlobal, "", reimportTestSource)

	big := strings.Repeat("x", int(githubfetch.ImportHostedLimits().MaxFileBytes)+1)
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: buildTarGz(t, []tarEntry{
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "default_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/big.bin", body: big},
	})})
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "size or file count limit")

	got, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Files, "a refused source must not change the template")
}

// TestTemplateGitHubClient_DefaultIsGuarded checks the server's network-mode
// wiring (hosted -> NetworkVetted, workstation -> NetworkSystem) and that the
// hosted Doer refuses http, non-allowlisted hosts, userinfo, and denylisted
// loopback addresses before making any connection.
func TestTemplateGitHubClient_DefaultIsGuarded(t *testing.T) {
	hostedSrv := &Server{workstation: false}
	workstationSrv := &Server{workstation: true}
	assert.Equal(t, remotefetch.NetworkVetted, hostedSrv.templateReimportNetworkMode(), "hosted Hub must select NetworkVetted")
	assert.Equal(t, remotefetch.NetworkSystem, workstationSrv.templateReimportNetworkMode(), "workstation Hub must select NetworkSystem")

	doer := hostedSrv.newTemplateGitHubDoer(githubfetch.DefaultEndpoint(), githubfetch.ImportHostedLimits())
	_ = hostedSrv.getTemplateGitHubClient(githubfetch.ImportHostedLimits())

	for name, tc := range map[string]struct {
		url  string
		want remotefetch.Reason
	}{
		"http":             {"http://github.com/acme/repo/archive/refs/heads/main.tar.gz", remotefetch.ReasonScheme},
		"other host":       {"https://example.com/archive.tar.gz", remotefetch.ReasonHostNotAllowed},
		"github subdomain": {"https://other.github.com/archive.tar.gz", remotefetch.ReasonHostNotAllowed},
		"loopback":         {"https://127.0.0.1/archive.tar.gz", remotefetch.ReasonHostNotAllowed},
		"localhost":        {"https://localhost/archive.tar.gz", remotefetch.ReasonHostNotAllowed},
		"private":          {"https://10.0.0.5/archive.tar.gz", remotefetch.ReasonHostNotAllowed},
		"metadata":         {"https://169.254.169.254/latest/meta-data/", remotefetch.ReasonHostNotAllowed},
		"ipv6 loopback":    {"https://[::1]/archive.tar.gz", remotefetch.ReasonHostNotAllowed},
		"userinfo":         {"https://u:p@github.com/acme/repo/archive/refs/heads/main.tar.gz", remotefetch.ReasonUserinfo},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := doer.Open(context.Background(), githubfetch.Request{URL: tc.url})
			var fe *remotefetch.Error
			require.ErrorAs(t, err, &fe)
			assert.Equal(t, tc.want, fe.Reason)
		})
	}

	t.Run("network mode wiring refuses loopback only on hosted", func(t *testing.T) {
		for _, k := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
			t.Setenv(k, "")
		}
		loopbackEp := githubfetch.Endpoint{
			APIBase:  "https://127.0.0.1",
			RawBase:  "https://127.0.0.1",
			WebHost:  "127.0.0.1",
			Codeload: "127.0.0.1",
		}
		lim := githubfetch.ImportHostedLimits()
		lim.RequestTimeout = 2 * time.Second

		hostedDoer := hostedSrv.newTemplateGitHubDoer(loopbackEp, lim)
		_, err := hostedDoer.Open(context.Background(), githubfetch.Request{URL: "https://127.0.0.1/repos/acme/repo"})
		var fe *remotefetch.Error
		require.ErrorAs(t, err, &fe)
		assert.Equal(t, remotefetch.ReasonDeniedAddress, fe.Reason, "hosted Doer must run in NetworkVetted and refuse loopback with ReasonDeniedAddress")

		workstationDoer := workstationSrv.newTemplateGitHubDoer(loopbackEp, lim)
		resp, err := workstationDoer.Open(context.Background(), githubfetch.Request{URL: "https://127.0.0.1/repos/acme/repo"})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		var wfe *remotefetch.Error
		if errors.As(err, &wfe) {
			assert.NotEqual(t, remotefetch.ReasonDeniedAddress, wfe.Reason, "workstation Doer must run in NetworkSystem and not refuse loopback with ReasonDeniedAddress")
		}
	})
}

func TestTemplateReimport_NotFoundAndMethod(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	admin := newReimportAdmin(t, s)

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tid("missing")+"/reimport", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	tmpl := createReimportTemplate(t, s, "tmpl-reimport-method", "my-template", store.TemplateScopeGlobal, "", reimportTestSource)
	rec = doRequestAsUser(t, srv, admin, http.MethodGet, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
}

func TestTemplateReimport_GlobalRequiresCreatePermission(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	member := &store.User{ID: tid("user-reimport-member"), Email: "reimport-member@test.com", DisplayName: "Member", Role: store.UserRoleMember}
	require.NoError(t, s.CreateUser(ctx, member))
	ensureHubMembership(ctx, s, member.ID)

	tmpl := createReimportTemplate(t, s, "tmpl-reimport-global-authz", "my-template", store.TemplateScopeGlobal, "", reimportTestSource)

	fetcher := &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")}
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)
	rec := doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Empty(t, fetcher.recordedURLs())
}

func TestTemplateReimport_ProjectUsesTemplateCreateAuthorization(t *testing.T) {
	srv, s, project, _ := setupWorkspaceProject(t, "template-reimport-authz")
	ctx := context.Background()

	user := &store.User{
		ID:          tid("user-template-reimport-authz"),
		Email:       "template-reimport-authz@test.com",
		DisplayName: "Template Reimport Authz",
		Role:        store.UserRoleMember,
	}
	require.NoError(t, s.CreateUser(ctx, user))
	ensureHubMembership(ctx, s, user.ID)

	tmpl := createReimportTemplate(t, s, "tmpl-reimport-project-authz", "my-template", store.TemplateScopeProject, project.ID, reimportTestSource)
	path := "/api/v1/templates/" + tmpl.ID + "/reimport"

	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")})

	// No read access: the template reads as not found.
	rec := doRequestAsUser(t, srv, user, http.MethodPost, path, nil)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// Read access alone does not allow a reimport.
	grantUserActionOnResource(t, s, user.ID, "template", project.ID, ActionRead)
	rec = doRequestAsUser(t, srv, user, http.MethodPost, path, nil)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	// template.create on the project allows it.
	grantUserActionOnResource(t, s, user.ID, "template", project.ID, ActionCreate)
	rec = doRequestAsUser(t, srv, user, http.MethodPost, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// countTemplates returns the number of templates in a scope.
func countTemplates(t *testing.T, s store.Store, scope, scopeID string) int {
	t.Helper()
	res, err := s.ListTemplates(context.Background(), store.TemplateFilter{Scope: scope, ScopeID: scopeID}, store.ListOptions{Limit: 1000})
	require.NoError(t, err)
	return len(res.Items)
}

// TestTemplateReimport_NameDiffersFromSlug: a template whose name and slug
// differ is refreshed in place, a bystander whose slug equals the target's
// name is left untouched, and no new template is created.
func TestTemplateReimport_NameDiffersFromSlug(t *testing.T) {
	for _, withBystander := range []bool{true, false} {
		name := "without bystander"
		if withBystander {
			name = "with bystander"
		}
		t.Run(name, func(t *testing.T) {
			srv, s, _ := testTemplateBootstrapServer(t)
			ctx := context.Background()
			admin := newReimportAdmin(t, s)

			target := createReimportTemplateWithSlug(t, s, "tmpl-slug-target", "my-template", "renamed-slug",
				store.TemplateScopeGlobal, "", reimportTestSource)
			var bystander *store.Template
			if withBystander {
				bystander = createReimportTemplate(t, s, "tmpl-slug-bystander", "my-template-other", store.TemplateScopeGlobal, "", "")
				bystander.Slug = "my-template"
				require.NoError(t, s.UpdateTemplate(ctx, bystander))
			}
			before := countTemplates(t, s, store.TemplateScopeGlobal, "")

			srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")})
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+target.ID+"/reimport", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			got, err := s.GetTemplate(ctx, target.ID)
			require.NoError(t, err)
			assert.Len(t, got.Files, 2, "target must be refreshed")
			assert.NotEmpty(t, got.ContentHash)
			assert.Equal(t, "renamed-slug", got.Slug)
			assert.Equal(t, "my-template", got.Name)
			assert.Equal(t, reimportTestSource+"/my-template", got.SourceURL)

			if withBystander {
				other, err := s.GetTemplate(ctx, bystander.ID)
				require.NoError(t, err)
				assert.Empty(t, other.Files, "bystander must be untouched")
				assert.Empty(t, other.ContentHash)
				assert.Empty(t, other.SourceURL)
			}
			assert.Equal(t, before, countTemplates(t, s, store.TemplateScopeGlobal, ""), "no template may be created")
		})
	}
}

// TestTemplateReimport_FolderMatchedBySlug: a folder named after the
// template's slug (not its name) refreshes the template.
func TestTemplateReimport_FolderMatchedBySlug(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	target := createReimportTemplateWithSlug(t, s, "tmpl-slug-folder", "My Template", "my-template",
		store.TemplateScopeGlobal, "", reimportTestSource)

	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")})
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+target.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got, err := s.GetTemplate(ctx, target.ID)
	require.NoError(t, err)
	assert.Len(t, got.Files, 2)
	assert.Equal(t, 1, countTemplates(t, s, store.TemplateScopeGlobal, ""))
}

// TestTemplateReimport_NoMatchingFolder: a source without a folder for the
// template is refused and nothing is written.
func TestTemplateReimport_NoMatchingFolder(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	target := createReimportTemplate(t, s, "tmpl-no-folder", "absent-template", store.TemplateScopeGlobal, "", reimportTestSource)

	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")})
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+target.ID+"/reimport", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "does not contain this template")
	assert.Equal(t, 1, countTemplates(t, s, store.TemplateScopeGlobal, ""))
	got, err := s.GetTemplate(ctx, target.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Files)
}

func TestTargetTemplatePersistence_NeverCreates(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	tmpl := createReimportTemplate(t, s, "tmpl-pinned", "pinned", store.TemplateScopeGlobal, "", reimportTestSource)

	p := srv.targetTemplateStore(tmpl.ID).pers
	rec, err := p.GetBySlug(ctx, "some-other-slug", store.TemplateScopeGlobal, "")
	require.NoError(t, err)
	assert.Equal(t, tmpl.ID, rec.ID, "lookup is by ID, not slug")

	_, err = p.GetBySlug(ctx, "pinned", store.TemplateScopeProject, "p1")
	assert.Error(t, err, "a scope mismatch is refused")

	assert.Error(t, p.Create(ctx, &ResourceRecord{}, nil))

	missing := srv.targetTemplateStore(tid("missing")).pers
	_, err = missing.GetBySlug(ctx, "pinned", store.TemplateScopeGlobal, "")
	assert.Error(t, err, "a missing target is an error, not a create")
}

func TestTemplateReimport_UserScopeAuthorization(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	owner := &store.User{ID: tid("user-reimport-owner"), Email: "reimport-owner@test.com", DisplayName: "Owner", Role: store.UserRoleMember}
	other := &store.User{ID: tid("user-reimport-other"), Email: "reimport-other@test.com", DisplayName: "Other", Role: store.UserRoleMember}
	for _, u := range []*store.User{owner, other} {
		require.NoError(t, s.CreateUser(ctx, u))
		ensureHubMembership(ctx, s, u.ID)
	}
	admin := newReimportAdmin(t, s)

	tmpl := createReimportTemplate(t, s, "tmpl-reimport-user", "my-template", store.TemplateScopeUser, owner.ID, reimportTestSource)
	tmpl.OwnerID = owner.ID
	require.NoError(t, s.UpdateTemplate(ctx, tmpl))
	path := "/api/v1/templates/" + tmpl.ID + "/reimport"

	fetcher := &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")}
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)

	// Another user cannot read the template: it reads as not found.
	rec := doRequestAsUser(t, srv, other, http.MethodPost, path, nil)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// A caller who can read it but is not the owner is refused.
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, path, nil)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Empty(t, fetcher.recordedURLs(), "refused callers must not trigger a fetch")

	// The owner may refresh it.
	rec = doRequestAsUser(t, srv, owner, http.MethodPost, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, fetcher.recordedTarballURLs())
	assert.NotEmpty(t, fetcher.recordedRawURLs())
	got, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Len(t, got.Files, 2)
}

func TestSelectTemplateSourceDir(t *testing.T) {
	tmpl := &store.Template{Name: "My Template", Slug: "my-template"}
	dir := func(name string) resourceDir { return resourceDir{name: name, path: "/x/" + name} }

	got, err := selectTemplateSourceDir([]resourceDir{dir("other"), dir("My Template")}, tmpl)
	require.NoError(t, err)
	assert.Equal(t, "My Template", got.name, "folder named after the template's name")

	got, err = selectTemplateSourceDir([]resourceDir{dir("other"), dir("my-template")}, tmpl)
	require.NoError(t, err)
	assert.Equal(t, "my-template", got.name, "folder named after the template's slug")

	got, err = selectTemplateSourceDir([]resourceDir{dir("My_Template!")}, tmpl)
	require.NoError(t, err)
	assert.Equal(t, "My_Template!", got.name, "folder whose name slugifies to the slug")

	_, err = selectTemplateSourceDir([]resourceDir{dir("other")}, tmpl)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not contain this template")

	_, err = selectTemplateSourceDir([]resourceDir{dir("my-template"), dir("other"), dir("My Template")}, tmpl)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "more than one folder matching this template")
}

// TestTemplateReimport_SeveralMatchingFolders: a source with two folders
// that both match the template is refused and nothing is written.
func TestTemplateReimport_SeveralMatchingFolders(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	target := createReimportTemplateWithSlug(t, s, "tmpl-several", "My Template", "my-template",
		store.TemplateScopeGlobal, "", reimportTestSource)

	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: buildTarGz(t, []tarEntry{
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "default_harness_config: claude\n"},
		{name: "repo-main/templates/My Template/scion-agent.yaml", body: "default_harness_config: claude\n"},
	})})
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+target.ID+"/reimport", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "more than one folder matching this template")

	got, err := s.GetTemplate(ctx, target.ID)
	require.NoError(t, err)
	assert.Empty(t, got.Files, "nothing is written")
	assert.Equal(t, 1, countTemplates(t, s, store.TemplateScopeGlobal, ""))
}

// TestTemplateReimport_LeavesHarnessConfigsUnchanged: a source template folder
// that bundles harness-configs/ is refreshed without creating or updating any
// harness-config record, in every template scope.
func TestTemplateReimport_LeavesHarnessConfigsUnchanged(t *testing.T) {
	for _, scope := range []string{store.TemplateScopeGlobal, store.TemplateScopeUser, store.TemplateScopeProject} {
		t.Run(scope, func(t *testing.T) {
			srv, s, project, _ := setupWorkspaceProject(t, "reimport-hc-"+scope)
			ctx := context.Background()
			admin := newReimportAdmin(t, s)

			scopeID := ""
			hcScope, hcScopeID := store.HarnessConfigScopeGlobal, ""
			switch scope {
			case store.TemplateScopeUser:
				scopeID = admin.ID
			case store.TemplateScopeProject:
				scopeID = project.ID
				hcScope, hcScopeID = store.HarnessConfigScopeProject, project.ID
			}
			tmpl := createReimportTemplate(t, s, "tmpl-hc-"+scope, "my-template", scope, scopeID, reimportTestSource)
			if scope == store.TemplateScopeUser {
				tmpl.OwnerID = admin.ID
				require.NoError(t, s.UpdateTemplate(ctx, tmpl))
			}

			// An existing harness-config whose slug matches a bundled one.
			existing := &store.HarnessConfig{
				ID:          tid("hc-existing-" + scope),
				Name:        "probe-hc",
				Slug:        "probe-hc",
				Harness:     "claude",
				Scope:       hcScope,
				ScopeID:     hcScopeID,
				Status:      store.HarnessConfigStatusActive,
				ContentHash: "sha256:original",
			}
			require.NoError(t, s.CreateHarnessConfig(ctx, existing))
			countHC := func() int {
				res, err := s.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{Limit: 1000})
				require.NoError(t, err)
				return len(res.Items)
			}
			before := countHC()

			srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{body: buildTarGz(t, []tarEntry{
				{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
				{name: "repo-main/templates/my-template/harness-configs/probe-hc/config.yaml", body: "harness: claude\nimage: example/probe:latest\n"},
				{name: "repo-main/templates/my-template/harness-configs/new-hc/config.yaml", body: "harness: claude\nimage: example/new:latest\n"},
			})})
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			got, err := s.GetTemplate(ctx, tmpl.ID)
			require.NoError(t, err)
			assert.NotEmpty(t, got.Files, "the template itself is refreshed")

			assert.Equal(t, before, countHC(), "no harness-config may be created")
			after, err := s.GetHarnessConfig(ctx, existing.ID)
			require.NoError(t, err)
			assert.Equal(t, "sha256:original", after.ContentHash, "existing harness-config must be unchanged")
			assert.Empty(t, after.Files)
		})
	}
}

// TestTargetTemplatePersistence_HashMatchWritesNothing: the unchanged-content
// path of the refresh persistence writes nothing, neither the template nor any
// harness-config bundled in the source folder.
func TestTargetTemplatePersistence_HashMatchWritesNothing(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	tmpl := createReimportTemplate(t, s, "tmpl-hashmatch", "hashmatch", store.TemplateScopeGlobal, "", reimportTestSource)

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "scion-agent.yaml"),
		[]byte("schema_version: \"1\"\nharness_config: probe-hc\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "harness-configs", "probe-hc"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "harness-configs", "probe-hc", "config.yaml"),
		[]byte("harness: claude\n"), 0o644))

	p := srv.targetTemplateStore(tmpl.ID).pers
	rec, err := p.GetBySlug(ctx, "hashmatch", store.TemplateScopeGlobal, "")
	require.NoError(t, err)
	cd := collectTestDir(t, dir)
	changed, err := p.OnHashMatch(ctx, rec, cd)
	require.NoError(t, err)
	assert.False(t, changed)
	p.PostFinalize(ctx, rec, cd)

	got, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Empty(t, got.DefaultHarnessConfig, "template must not be updated")
	res, err := s.ListHarnessConfigs(ctx, store.HarnessConfigFilter{}, store.ListOptions{Limit: 1000})
	require.NoError(t, err)
	assert.Empty(t, res.Items, "no harness-config may be created")
}

// TestTemplateReimport_OverrideNotStoredOnFailure: a valid sourceUrl override
// is stored only after a successful refresh. When the download fails, or the
// source has no folder for the template, the stored source URL, files and
// content hash are unchanged.
func TestTemplateReimport_OverrideNotStoredOnFailure(t *testing.T) {
	const stored = "https://github.com/acme/old/tree/main/templates/my-template"
	const override = "https://github.com/acme/repo/tree/main/templates"

	for name, fetcher := range map[string]*fakeReimportGitHub{
		"download fails": {err: &remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusNotFound, Detail: "status 404"}},
		"no matching folder": {body: buildTarGz(t, []tarEntry{
			{name: "repo-main/templates/unrelated/scion-agent.yaml", body: "default_harness_config: claude\n"},
		})},
	} {
		t.Run(name, func(t *testing.T) {
			srv, s, _ := testTemplateBootstrapServer(t)
			ctx := context.Background()
			admin := newReimportAdmin(t, s)
			tmpl := createReimportTemplate(t, s, "tmpl-override-fail", "my-template", store.TemplateScopeGlobal, "", stored)
			tmpl.Files = []store.TemplateFile{{Path: "scion-agent.yaml", Size: 5, Hash: "sha256:old"}}
			tmpl.ContentHash = "sha256:oldhash"
			require.NoError(t, setTemplateContentForTest(ctx, s, tmpl))

			srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport",
				ReimportTemplateRequest{SourceURL: override})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "reimport_failed")
			assert.NotEmpty(t, fetcher.recordedURLs(), "the override passed validation and was fetched")

			got, err := s.GetTemplate(ctx, tmpl.ID)
			require.NoError(t, err)
			assert.Equal(t, stored, got.SourceURL, "override must not be stored after a failed refresh")
			assert.Equal(t, "sha256:oldhash", got.ContentHash)
			require.Len(t, got.Files, 1)
			assert.Equal(t, "sha256:old", got.Files[0].Hash)
		})
	}
}

// TestTemplateReimport_UnchangedSourceKeepsHash: refreshing twice from the same
// source, which includes an executable file, stores the executable mode and
// leaves the content hash unchanged on the second refresh without redownloading
// the tarball or rewriting storage.
func TestTemplateReimport_UnchangedSourceKeepsHash(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-modes", "my-template", store.TemplateScopeGlobal, "", reimportTestSource)

	fetcher := &fakeReimportGitHub{body: buildTarGz(t, []tarEntry{
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/hooks/start.sh", body: "#!/bin/sh\necho hi\n", mode: 0o755},
	})}
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)
	path := "/api/v1/templates/" + tmpl.ID + "/reimport"

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	first, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	modes := map[string]string{}
	for _, f := range first.Files {
		modes[f.Path] = f.Mode
	}
	assert.Equal(t, "0755", modes["hooks/start.sh"])
	assert.Equal(t, "0644", modes["scion-agent.yaml"])
	assert.Empty(t, fetcher.recordedTarballURLs())
	assert.Len(t, fetcher.recordedRawURLs(), 2)

	// Second reimport at the same commit/tree SHA must be a no-op (no second download).
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, path, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	second, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, first.ContentHash, second.ContentHash, "an unchanged source must keep the content hash")
	assert.Empty(t, fetcher.recordedTarballURLs())
	assert.Len(t, fetcher.recordedRawURLs(), 2, "unchanged tree SHA must skip download and storage write")
}

func TestTemplateReimport_RecordsAndAdvancesSourceCommit(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-commit", "my-template", store.TemplateScopeGlobal, "", reimportTestSource+"/my-template")

	const commit1 = "1111111111111111111111111111111111111111"
	const commit2 = "2222222222222222222222222222222222222222"

	fetcher := &fakeReimportGitHub{}
	fetcher.setCommitBody(commit1, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commit1},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: "v1"},
	}))
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)
	reimportPath := "/api/v1/templates/" + tmpl.ID + "/reimport"

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, commit1, got.SourceCommit)
	firstHash := got.ContentHash
	assert.Empty(t, fetcher.recordedTarballURLs())
	assert.Len(t, fetcher.recordedRawURLs(), 2)

	// Refresh again with identical files (same tree SHA) at a newer commit:
	// download and storage write are skipped, hash stays, commit advances.
	fetcher.setCommitBody(commit2, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commit2},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: "v1"},
	}))
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got, err = s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, firstHash, got.ContentHash)
	assert.Equal(t, commit2, got.SourceCommit)
	assert.Empty(t, fetcher.recordedTarballURLs())
	assert.Len(t, fetcher.recordedRawURLs(), 2, "unchanged tree SHA must skip download and storage write")
}

func TestTemplateReimport_ChangedTreeAtNewCommitReimports(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-commit-changed", "my-template", store.TemplateScopeGlobal, "", reimportTestSource+"/my-template")

	const commit1 = "1111111111111111111111111111111111111111"
	const commit2 = "2222222222222222222222222222222222222222"

	fetcher := &fakeReimportGitHub{}
	fetcher.setCommitBody(commit1, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commit1},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: "v1"},
	}))
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)
	reimportPath := "/api/v1/templates/" + tmpl.ID + "/reimport"

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	first, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, commit1, first.SourceCommit)
	assert.Empty(t, fetcher.recordedTarballURLs())
	assert.Len(t, fetcher.recordedRawURLs(), 2)

	// Advance to commit2 with a modified file (different tree SHA):
	// new commit files MUST be downloaded, ContentHash must change, and SourceCommit must advance.
	fetcher.setCommitBody(commit2, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commit2},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: "v2-updated-content"},
	}))
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	second, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, commit2, second.SourceCommit)
	assert.NotEqual(t, first.ContentHash, second.ContentHash, "changed tree must rewrite storage and update ContentHash")
	assert.Empty(t, fetcher.recordedTarballURLs())
	assert.Len(t, fetcher.recordedRawURLs(), 4, "changed tree SHA must download the new commit files")
}

func TestTemplateReimport_TagsSHAsAndSlashedBranches(t *testing.T) {
	const sha = "abcdef0123456789abcdef0123456789abcdef01"
	cases := []struct {
		name      string
		sourceURL string
		branches  []string
		tags      []string
	}{
		{
			name:      "tag ref",
			sourceURL: "https://github.com/acme/repo/tree/v1.2.3/templates/my-template",
			branches:  []string{"main"},
			tags:      []string{"v1.2.3"},
		},
		{
			name:      "40-hex commit SHA",
			sourceURL: "https://github.com/acme/repo/tree/" + sha + "/templates/my-template",
		},
		{
			name:      "slashed branch feat/x/y",
			sourceURL: "https://github.com/acme/repo/tree/feat/x/y/templates/my-template",
			branches:  []string{"feat/x", "feat/x/y"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, _ := testTemplateBootstrapServer(t)
			ctx := context.Background()
			admin := newReimportAdmin(t, s)
			tmpl := createReimportTemplate(t, s, "tmpl-ref-"+tc.name, "my-template", store.TemplateScopeGlobal, "", tc.sourceURL)

			fetcher := &fakeReimportGitHub{
				commitSHA: sha,
				branches:  tc.branches,
				tags:      tc.tags,
				body: buildTarGz(t, []tarEntry{
					{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: sha},
					{name: "repo-sha/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
				}),
			}
			srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)

			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			got, err := s.GetTemplate(ctx, tmpl.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.sourceURL, got.SourceURL, "original ref must round-trip in sourceURL")
			assert.Equal(t, sha, got.SourceCommit, "source_commit must record the resolved SHA")
		})
	}
}

func TestTemplateReimport_BarePathSourceURL(t *testing.T) {
	const sha = "fedcba9876543210fedcba9876543210fedcba98"
	const bareURL = "https://github.com/acme/repo/templates/my-template"

	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-bare-path", "my-template", store.TemplateScopeGlobal, "", bareURL)

	fetcher := &fakeReimportGitHub{
		commitSHA: sha,
		body: buildTarGz(t, []tarEntry{
			{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: sha},
			{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
			{name: "repo-main/templates/my-template/README.md", body: "bare-path-ok"},
		}),
	}
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, bareURL, got.SourceURL)
	assert.Equal(t, sha, got.SourceCommit)
	assert.Len(t, got.Files, 2)
}

func TestTemplateReimport_OverrideFolderAtSameCommitDownloads(t *testing.T) {
	const (
		commitC = "3333333333333333333333333333333333333333"
		folderA = "https://github.com/acme/repo/tree/main/templates-a/my-template"
		folderB = "https://github.com/acme/repo/tree/main/templates-b/my-template"
	)

	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-same-commit-folder-override", "my-template", store.TemplateScopeGlobal, "", folderA)

	fetcher := &fakeReimportGitHub{}
	fetcher.setCommitBody(commitC, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitC},
		{name: "repo-main/templates-a/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates-a/my-template/README.md", body: "folder-a-content"},
		{name: "repo-main/templates-b/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates-b/my-template/README.md", body: "folder-b-content"},
	}))
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)
	reimportPath := "/api/v1/templates/" + tmpl.ID + "/reimport"

	// First import from folder A at commit C.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	first, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, folderA, first.SourceURL)
	assert.Equal(t, commitC, first.SourceCommit)
	assert.Empty(t, fetcher.recordedTarballURLs())
	assert.Len(t, fetcher.recordedRawURLs(), 2)

	// Reimport with sourceUrl override pointing to folder B in the same repo at the same commit C:
	// must NOT take the no-op shortcut; must download folder B's files and store its content and URL.
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, ReimportTemplateRequest{SourceURL: folderB})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	second, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Empty(t, fetcher.recordedTarballURLs())
	assert.Len(t, fetcher.recordedRawURLs(), 4, "override to a different folder at the same commit must download folder B")
	assert.Equal(t, folderB, second.SourceURL, "folder B's URL must be stored")
	assert.Equal(t, commitC, second.SourceCommit)
	assert.NotEqual(t, first.ContentHash, second.ContentHash, "folder B's content must replace folder A's content")
}

// TestTemplateReimport_ForcedTarballStrategySucceeds exercises the tarball
// branch end-to-end through template reimport (PAX commit SHA + tree blob
// verification) when the raw strategy is disabled.
func TestTemplateReimport_ForcedTarballStrategySucceeds(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-reimport-tarball", "my-template", store.TemplateScopeGlobal, "", reimportTestSource)

	fetcher := &fakeReimportGitHub{body: twoTemplateArchive(t, "v2")}
	srv.templateGitHubClient = githubfetch.New(githubfetch.Options{
		Endpoint:    githubfetch.DefaultEndpoint(),
		Doer:        fetcher,
		Cooldown:    githubfetch.NewCooldown(nil),
		MaxRetries:  0,
		RawMaxFiles: -1, // force tarball strategy
	})

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Empty(t, fetcher.recordedRawURLs(), "forced tarball strategy must not make raw requests")
	assert.Equal(t, []string{"https://github.com/acme/repo/archive/" + defaultFakeReimportSHA + ".tar.gz"}, fetcher.recordedTarballURLs())

	got, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, defaultFakeReimportSHA, got.SourceCommit)
	assert.Len(t, got.Files, 2)
}

func doNDJSONRequestAsUser(t *testing.T, srv *Server, user *store.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	token, _, _, err := srv.userTokenService.GenerateTokenPair(
		user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb,
	)
	require.NoError(t, err)
	var reqBody []byte
	if body != nil {
		reqBody, err = json.Marshal(body)
		require.NoError(t, err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(reqBody))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/x-ndjson")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestTemplateReimport_RateLimitedKeepsPriorCommit(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-rate-limit-keep", "my-template", store.TemplateScopeGlobal, "", reimportTestSource+"/my-template")

	const commit1 = "1111111111111111111111111111111111111111"
	fetcher := &fakeReimportGitHub{}
	fetcher.setCommitBody(commit1, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commit1},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: "v1"},
	}))
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	cd := githubfetch.NewCooldown(func() time.Time { return now })
	srv.templateGitHubClient = githubfetch.New(githubfetch.Options{
		Endpoint:   githubfetch.DefaultEndpoint(),
		Doer:       fetcher,
		Cooldown:   cd,
		Clock:      func() time.Time { return now },
		MaxRetries: 0,
	})
	reimportPath := "/api/v1/templates/" + tmpl.ID + "/reimport"

	// Initial successful reimport populates SourceCommit and ContentHash.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	before, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	require.Equal(t, commit1, before.SourceCommit)
	require.NotEmpty(t, before.ContentHash)

	// Next reimport hits HTTP 429: must return HTTP 200 with transient
	// "not_refreshed" status, keep stored commit/hash untouched, and not fail.
	fetcher.err = &remotefetch.Error{
		Reason: remotefetch.ReasonStatus,
		Status: http.StatusTooManyRequests,
		Header: http.Header{"Retry-After": {"45"}},
		Detail: "status 429",
	}
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var resp ImportTemplatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, ReimportStatusNotRefreshed, resp.Status)
	assert.Contains(t, resp.Reason, "not refreshed, keeping 1111111")
	assert.Equal(t, commit1, resp.KeptCommit)
	assert.Equal(t, int64(45), resp.RetryAfterSeconds)
	assert.Equal(t, 0, resp.Count)
	assert.Empty(t, resp.Templates)
	assert.Empty(t, resp.Failed)

	after, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, before.SourceCommit, after.SourceCommit, "SourceCommit must not change")
	assert.Equal(t, before.ContentHash, after.ContentHash, "ContentHash must not change")

	// Immediate follow-up hits active githubfetch.Cooldown (zero new upstream
	// REST calls; anonymous smart-HTTP info/refs is intentionally not gated by
	// REST cooldown) and also returns HTTP 200 "not_refreshed" keeping commit1.
	urlsBefore := len(fetcher.recordedURLs())
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, u := range fetcher.recordedURLs()[urlsBefore:] {
		assert.Contains(t, u, "/info/refs?service=git-upload-pack",
			"active REST cooldown must short-circuit non-smart-HTTP upstream fetches; got %s", u)
	}

	var cdResp ImportTemplatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cdResp))
	assert.Equal(t, ReimportStatusNotRefreshed, cdResp.Status)
	assert.Contains(t, cdResp.Reason, "not refreshed, keeping 1111111")
	assert.Equal(t, commit1, cdResp.KeptCommit)
	assert.Greater(t, cdResp.RetryAfterSeconds, int64(0))
}

func TestTemplateReimport_RateLimitedNDJSONKeepsPriorCommit(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	admin := newReimportAdmin(t, s)
	tmpl := createReimportTemplate(t, s, "tmpl-rate-limit-ndjson", "my-template", store.TemplateScopeGlobal, "", reimportTestSource+"/my-template")

	const commit1 = "abcdef0123456789abcdef0123456789abcdef01"
	fetcher := &fakeReimportGitHub{}
	fetcher.setCommitBody(commit1, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commit1},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
	}))
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)
	reimportPath := "/api/v1/templates/" + tmpl.ID + "/reimport"

	// Populate prior commit + content hash.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Rate-limited NDJSON reimport must emit a non-error done event with
	// status=not_refreshed and never emit an error event.
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{
		err: &remotefetch.Error{
			Reason: remotefetch.ReasonStatus,
			Status: http.StatusTooManyRequests,
			Header: http.Header{"Retry-After": {"30"}},
			Detail: "status 429",
		},
	})
	rec = doNDJSONRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Header().Get("Content-Type"), "application/x-ndjson")

	var events []ResourceImportEvent
	for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev ResourceImportEvent
		require.NoError(t, json.Unmarshal([]byte(line), &ev), "line: %s", line)
		events = append(events, ev)
	}
	require.NotEmpty(t, events)
	for _, ev := range events {
		assert.NotEqual(t, ImportEventError, ev.Type, "kept rate limit must not emit an error event")
	}
	last := events[len(events)-1]
	assert.Equal(t, ImportEventDone, last.Type)
	assert.Equal(t, ReimportStatusNotRefreshed, last.Status)
	assert.Contains(t, last.Reason, "not refreshed, keeping abcdef0")
	assert.Equal(t, commit1, last.KeptCommit)
	assert.Equal(t, int64(30), last.RetryAfterSeconds)

	// Without a prior SourceCommit, NDJSON must still emit an error event with code=rate_limited.
	// Reset the in-memory batch memo from the earlier acme/repo@main reimport so
	// this sub-scenario exercises the rate-limited upstream call.
	srv.templateBatch.resetForTest()
	noCommitTmpl := createReimportTemplate(t, s, "tmpl-rate-limit-ndjson-nocommit", "no-commit", store.TemplateScopeGlobal, "", reimportTestSource+"/no-commit")
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{
		err: &remotefetch.Error{
			Reason: remotefetch.ReasonStatus,
			Status: http.StatusTooManyRequests,
			Header: http.Header{"Retry-After": {"30"}},
			Detail: "status 429",
		},
	})
	rec = doNDJSONRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+noCommitTmpl.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var errEvents []ResourceImportEvent
	for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev ResourceImportEvent
		require.NoError(t, json.Unmarshal([]byte(line), &ev), "line: %s", line)
		errEvents = append(errEvents, ev)
	}
	require.Len(t, errEvents, 1)
	assert.Equal(t, ImportEventError, errEvents[0].Type)
	assert.Equal(t, "rate_limited", errEvents[0].Code)
}

func TestTemplateReimport_RateLimitedGuardRails(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	admin := newReimportAdmin(t, s)

	const commit1 = "2222222222222222222222222222222222222222"
	rateLimitErr := &remotefetch.Error{
		Reason: remotefetch.ReasonStatus,
		Status: http.StatusTooManyRequests,
		Header: http.Header{"Retry-After": {"60"}},
		Detail: "status 429",
	}

	// Create a template and populate SourceCommit + ContentHash via a real reimport.
	populated := createReimportTemplate(t, s, "tmpl-guard-populated", "my-template", store.TemplateScopeGlobal, "", reimportTestSource+"/my-template")
	fetcher := &fakeReimportGitHub{}
	fetcher.setCommitBody(commit1, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commit1},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
	}))
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+populated.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	t.Run("empty SourceCommit still returns 429", func(t *testing.T) {
		tmpl := &store.Template{
			ID:          tid("tmpl-guard-nocommit"),
			Name:        "my-template-nocommit",
			Slug:        "my-template-nocommit",
			Harness:     "claude",
			Scope:       store.TemplateScopeGlobal,
			Status:      store.TemplateStatusActive,
			SourceURL:   reimportTestSource + "/my-template",
			ContentHash: "sha256:abc",
		}
		require.NoError(t, s.CreateTemplate(ctx, tmpl))
		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		require.Equal(t, "sha256:abc", stored.ContentHash)
		require.Empty(t, stored.SourceCommit)

		srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{err: rateLimitErr})
		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "rate_limited")
	})

	t.Run("empty ContentHash still returns 429", func(t *testing.T) {
		tmpl := &store.Template{
			ID:           tid("tmpl-guard-nohash"),
			Name:         "my-template-nohash",
			Slug:         "my-template-nohash",
			Harness:      "claude",
			Scope:        store.TemplateScopeGlobal,
			Status:       store.TemplateStatusActive,
			SourceURL:    reimportTestSource + "/my-template",
			SourceCommit: commit1,
		}
		require.NoError(t, s.CreateTemplate(ctx, tmpl))
		stored, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		require.Equal(t, commit1, stored.SourceCommit)
		require.Empty(t, stored.ContentHash)

		srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{err: rateLimitErr})
		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "rate_limited")
	})

	t.Run("sourceUrl override to different URL still returns 429", func(t *testing.T) {
		srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{err: rateLimitErr})
		override := "https://github.com/acme/other/tree/main/templates/my-template"
		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+populated.ID+"/reimport",
			ReimportTemplateRequest{SourceURL: override})
		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "rate_limited")
	})

	for name, fetchErr := range map[string]error{
		"auth rejected 401": &remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusUnauthorized, Detail: "status 401"},
		"forbidden SSO 403": &remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusForbidden, Header: http.Header{"X-Github-Sso": {"required"}}, Detail: "status 403"},
		"not found 404":     &remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusNotFound, Detail: "status 404"},
	} {
		t.Run(name+" is never downgraded to kept", func(t *testing.T) {
			srv.templateGitHubClient = newFakeReimportGitHubClient(t, &fakeReimportGitHub{err: fetchErr})
			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+populated.ID+"/reimport", nil)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "reimport_failed")
			assert.NotContains(t, rec.Body.String(), ReimportStatusNotRefreshed)
		})
	}
}

// etagReimportDoer wraps fakeReimportGitHub to add HTTP ETag / If-None-Match
// 304 handling, status overrides (e.g. 412/404/403), and per-endpoint call
// recording for PR2a ETag/ref caching tests.
type etagReimportDoer struct {
	mu          sync.Mutex
	inner       *fakeReimportGitHub
	etag        string
	forceStatus int // if non-zero, returned on matching-refs/commits when If-None-Match matches or unconditionally
	forceOnINM  bool
	inmHeaders  []string
	treeURLs    []string
	refCalls    int
	treeCalls   int
	status304s  int
}

func (d *etagReimportDoer) Open(ctx context.Context, r githubfetch.Request) (*githubfetch.Response, error) {
	isRef := strings.Contains(r.URL, "/git/matching-refs/") || strings.Contains(r.URL, "/commits/")
	isTree := strings.Contains(r.URL, "/git/trees/")

	d.mu.Lock()
	etag := d.etag
	forceStatus := d.forceStatus
	forceOnINM := d.forceOnINM
	if isRef {
		d.refCalls++
		d.inmHeaders = append(d.inmHeaders, r.Header.Get("If-None-Match"))
	}
	if isTree {
		d.treeCalls++
		d.treeURLs = append(d.treeURLs, r.URL)
	}
	d.mu.Unlock()

	if isRef {
		inm := ""
		if r.Header != nil {
			inm = r.Header.Get("If-None-Match")
		}
		if forceStatus != 0 && (!forceOnINM || inm != "") {
			return &githubfetch.Response{
				Status: forceStatus,
				Header: http.Header{},
				Body:   io.NopCloser(strings.NewReader("forced status")),
			}, nil
		}
		if etag != "" && inm == etag {
			d.mu.Lock()
			d.status304s++
			d.mu.Unlock()
			return &githubfetch.Response{
				Status: http.StatusNotModified,
				Header: http.Header{"Etag": {etag}},
				Body:   io.NopCloser(strings.NewReader("")),
			}, nil
		}
	}

	resp, err := d.inner.Open(ctx, r)
	if err != nil {
		return nil, err
	}
	if isRef && etag != "" && resp.Status == http.StatusOK {
		if resp.Header == nil {
			resp.Header = http.Header{}
		}
		resp.Header.Set("ETag", etag)
	}
	return resp, nil
}

func (d *etagReimportDoer) setETag(etag string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.etag = etag
}

func (d *etagReimportDoer) setForceStatus(status int, onlyOnINM bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.forceStatus = status
	d.forceOnINM = onlyOnINM
}

func (d *etagReimportDoer) stats() (refCalls, treeCalls, status304s int, inms []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.inmHeaders))
	copy(out, d.inmHeaders)
	return d.refCalls, d.treeCalls, d.status304s, out
}

func (d *etagReimportDoer) recordedTreeURLs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, len(d.treeURLs))
	copy(out, d.treeURLs)
	return out
}

func newETagReimportClient(d githubfetch.Doer) *githubfetch.Client {
	return githubfetch.New(githubfetch.Options{
		Endpoint:   githubfetch.DefaultEndpoint(),
		Doer:       d,
		Cooldown:   githubfetch.NewCooldown(nil),
		MaxRetries: 0,
	})
}

func TestTemplateReimport_ETag304SkipsListTreeAndExtendsTTL(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	srv.ghNow = func() time.Time { return now }
	srv.ghRandFloat64 = func() float64 { return 0.5 }

	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	sourceURL := reimportTestSource + "/my-template"
	tmpl := createReimportTemplate(t, s, "tmpl-etag-304", "my-template", store.TemplateScopeGlobal, "", sourceURL)

	const commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	inner := &fakeReimportGitHub{}
	inner.setCommitBody(commitA, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitA},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: "v1"},
	}))
	doer := &etagReimportDoer{inner: inner, etag: `"abc"`}
	srv.templateGitHubClient = newETagReimportClient(doer)
	reimportPath := "/api/v1/templates/" + tmpl.ID + "/reimport"

	// First reimport: 200 with ETag "abc" + commitA.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got1, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, commitA, got1.SourceCommit)

	refKey := githubfetch.RefCacheKey(githubfetch.DefaultEndpoint().APIHost(), "acme", "repo", "ambig:main/templates/my-template", githubfetch.AnonScope)
	row1, err := srv.ghResolutionStore.load(ctx, refKey)
	require.NoError(t, err)
	require.NotNil(t, row1, "first reimport must populate github_resolution_cache")
	assert.Equal(t, commitA, row1.CommitSHA)
	assert.Equal(t, `"abc"`, row1.ETag)
	firstExpiry := row1.ExpiresAt

	refCalls1, treeCalls1, s304_1, inms1 := doer.stats()
	assert.Equal(t, 1, refCalls1)
	assert.Equal(t, 1, treeCalls1)
	assert.Equal(t, 0, s304_1)
	assert.Equal(t, []string{""}, inms1)

	// Advance clock and reimport again: sends If-None-Match: "abc", gets 304,
	// retains commitA, extends TTL, and skips ListTree.
	now = now.Add(2 * time.Minute)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	got2, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, commitA, got2.SourceCommit)
	assert.Equal(t, got1.ContentHash, got2.ContentHash)

	refCalls2, treeCalls2, s304_2, inms2 := doer.stats()
	assert.Equal(t, 2, refCalls2)
	assert.Equal(t, 1, treeCalls2, "ListTree must be skipped when 304 retains prevCommit")
	assert.Equal(t, 1, s304_2, "second reimport must hit 304 Not Modified")
	assert.Equal(t, []string{"", `"abc"`}, inms2)
	assert.Len(t, inner.recordedRawURLs(), 2, "no second download on 304")

	row2, err := srv.ghResolutionStore.load(ctx, refKey)
	require.NoError(t, err)
	require.NotNil(t, row2)
	assert.Equal(t, commitA, row2.CommitSHA)
	assert.Equal(t, `"abc"`, row2.ETag)
	assert.True(t, row2.ExpiresAt.After(firstExpiry), "304 must extend cached TTL")
}

func TestTemplateReimport_ETag200AdvancesRefAndRefreshes(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	sourceURL := reimportTestSource + "/my-template"
	tmpl := createReimportTemplate(t, s, "tmpl-etag-200", "my-template", store.TemplateScopeGlobal, "", sourceURL)

	const commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const commitB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	inner := &fakeReimportGitHub{}
	inner.setCommitBody(commitA, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitA},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: "v1"},
	}))
	doer := &etagReimportDoer{inner: inner, etag: `"abc"`}
	srv.templateGitHubClient = newETagReimportClient(doer)
	reimportPath := "/api/v1/templates/" + tmpl.ID + "/reimport"

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	first, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, commitA, first.SourceCommit)

	// Ref advances to commitB with new ETag "def" and modified content.
	inner.setCommitBody(commitB, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitB},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: "v2"},
	}))
	doer.setETag(`"def"`)

	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	second, err := s.GetTemplate(ctx, tmpl.ID)
	require.NoError(t, err)
	assert.Equal(t, commitB, second.SourceCommit)
	assert.NotEqual(t, first.ContentHash, second.ContentHash)

	_, _, s304, inms := doer.stats()
	assert.Equal(t, 0, s304)
	assert.Equal(t, []string{"", `"abc"`}, inms)

	refKey := githubfetch.RefCacheKey(githubfetch.DefaultEndpoint().APIHost(), "acme", "repo", "ambig:main/templates/my-template", githubfetch.AnonScope)
	row, err := srv.ghResolutionStore.load(ctx, refKey)
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Equal(t, commitB, row.CommitSHA)
	assert.Equal(t, `"def"`, row.ETag)
}

func TestTemplateReimport_SlashedBranchETag304PreservesDisambiguation(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	ctx := context.Background()
	admin := newReimportAdmin(t, s)

	const commitV1 = "1111111111111111111111111111111111111111"
	const commitV2 = "2222222222222222222222222222222222222222"
	urlV1 := "https://github.com/acme/repo/tree/release/v1/templates/my-template"
	urlV2 := "https://github.com/acme/repo/tree/release/v2/templates/other-template"
	tmplV1 := createReimportTemplate(t, s, "tmpl-slash-v1", "my-template", store.TemplateScopeGlobal, "", urlV1)
	tmplV2 := createReimportTemplate(t, s, "tmpl-slash-v2", "other-template", store.TemplateScopeGlobal, "", urlV2)

	inner := &fakeReimportGitHub{branches: []string{"release/v1"}}
	inner.setCommitBody(commitV1, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitV1},
		{name: "repo-release/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-release/templates/my-template/README.md", body: "v1"},
	}))
	doer := &etagReimportDoer{inner: inner, etag: `"rel-v1"`}
	srv.templateGitHubClient = newETagReimportClient(doer)

	// First reimport on release/v1 disambiguates and caches.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplV1.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got1, err := s.GetTemplate(ctx, tmplV1.ID)
	require.NoError(t, err)
	assert.Equal(t, commitV1, got1.SourceCommit)

	// Second reimport on release/v1 hits 304 and skips ListTree.
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplV1.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	_, treeCalls, s304, _ := doer.stats()
	assert.Equal(t, 1, s304)
	assert.Equal(t, 1, treeCalls)

	// Separate slashed branch release/v2 must NOT collide with release/v1's cache key.
	inner.mu.Lock()
	inner.branches = []string{"release/v2"}
	inner.mu.Unlock()
	inner.setCommitBody(commitV2, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitV2},
		{name: "repo-release/templates/other-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-release/templates/other-template/README.md", body: "v2"},
	}))
	doer.setETag(`"rel-v2"`)

	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplV2.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got2, err := s.GetTemplate(ctx, tmplV2.ID)
	require.NoError(t, err)
	assert.Equal(t, commitV2, got2.SourceCommit)
}

func TestTemplateReimport_SlashedBranchETag304WhenCachedCommitAdvanced(t *testing.T) {
	const (
		commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		commitB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	cases := []struct {
		name        string
		branch      string
		sourceURL   string
		ambigRefKey string
	}{
		{
			name:        "main branch with subfolder",
			branch:      "main",
			sourceURL:   "https://github.com/acme/repo/tree/main/templates/my-template",
			ambigRefKey: "ambig:main/templates/my-template",
		},
		{
			name:        "slashed branch with subfolder",
			branch:      "release/v1",
			sourceURL:   "https://github.com/acme/repo/tree/release/v1/templates/my-template",
			ambigRefKey: "ambig:release/v1/templates/my-template",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, s, _ := testTemplateBootstrapServer(t)
			srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
			ctx := context.Background()
			admin := newReimportAdmin(t, s)
			tmpl := createReimportTemplate(t, s, "tmpl-304-adv-"+tc.branch, "my-template", store.TemplateScopeGlobal, "", tc.sourceURL)

			// Initial import at commitA populates template content and SourceCommit=commitA.
			inner := &fakeReimportGitHub{branches: []string{tc.branch}}
			inner.setCommitBody(commitA, buildTarGz(t, []tarEntry{
				{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitA},
				{name: "repo-head/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
				{name: "repo-head/templates/my-template/README.md", body: "v1"},
			}))
			initDoer := &etagReimportDoer{inner: inner, etag: `"etag-a"`}
			srv.templateGitHubClient = newETagReimportClient(initDoer)

			rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			afterA, err := s.GetTemplate(ctx, tmpl.ID)
			require.NoError(t, err)
			require.Equal(t, commitA, afterA.SourceCommit)
			require.NotEmpty(t, afterA.ContentHash)

			// Simulate a drift check or sibling caller advancing the shared cache row
			// to commitB while the template itself is still at commitA.
			refKey := githubfetch.RefCacheKey(githubfetch.DefaultEndpoint().APIHost(), "acme", "repo", tc.ambigRefKey, githubfetch.AnonScope)
			require.NoError(t, srv.ghResolutionStore.Put(ctx, refKey, GitHubCacheEntry{
				CommitSHA:   commitB,
				BundleHash:  "ref:" + tc.branch,
				TokenScope:  githubfetch.AnonScope,
				ETag:        `"etag-b"`,
				ExpiresAt:   time.Now().Add(5 * time.Minute),
				OriginalURI: tc.sourceURL,
			}))

			// Upstream now holds commitB and answers 304 to If-None-Match: "etag-b".
			inner.setCommitBody(commitB, buildTarGz(t, []tarEntry{
				{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitB},
				{name: "repo-head/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
				{name: "repo-head/templates/my-template/README.md", body: "v2-from-b"},
			}))
			doerB := &etagReimportDoer{inner: inner, etag: `"etag-b"`}
			srv.templateGitHubClient = newETagReimportClient(doerB)

			rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			_, treeCalls, s304, inms := doerB.stats()
			assert.Equal(t, 1, s304, "reimport must hit 304 for cached commitB ETag")
			assert.Equal(t, []string{`"etag-b"`}, inms)
			assert.GreaterOrEqual(t, treeCalls, 1, "ListTree must run when cached commitB != tmpl.SourceCommit")

			treeURLs := doerB.recordedTreeURLs()
			wantRootTree := "https://api.github.com/repos/acme/repo/git/trees/" + commitB + "?recursive=1"
			assert.Contains(t, treeURLs, wantRootTree,
				"reimport after 304 must fetch root tree for commitB via batch memo, got %v", treeURLs)
			rawURLs := inner.recordedRawURLs()
			assert.Contains(t, rawURLs, "https://raw.githubusercontent.com/acme/repo/"+commitB+"/templates/my-template/scion-agent.yaml",
				"raw fetch after 304 on RefAmbiguous URL must use restored disambiguated path, got %v", rawURLs)

			gotB, err := s.GetTemplate(ctx, tmpl.ID)
			require.NoError(t, err)
			assert.Equal(t, commitB, gotB.SourceCommit)
			assert.NotEqual(t, afterA.ContentHash, gotB.ContentHash)
		})
	}
}

func TestTemplateReimport_StaleOrCorruptedCacheFallback(t *testing.T) {
	const commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sourceURL := reimportTestSource + "/my-template"
	refKey := githubfetch.RefCacheKey(githubfetch.DefaultEndpoint().APIHost(), "acme", "repo", "ambig:main/templates/my-template", githubfetch.AnonScope)

	t.Run("corrupted cached SHA falls back to unconditional resolve", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
		ctx := context.Background()
		admin := newReimportAdmin(t, s)
		tmpl := createReimportTemplate(t, s, "tmpl-corrupt-sha", "my-template", store.TemplateScopeGlobal, "", sourceURL)

		// Pre-seed cache with non-SHA CommitSHA and an ETag.
		require.NoError(t, srv.ghResolutionStore.Put(ctx, refKey, GitHubCacheEntry{
			CommitSHA:   "not-a-valid-sha",
			BundleHash:  "ref:main",
			TokenScope:  githubfetch.AnonScope,
			ETag:        `"stale"`,
			ExpiresAt:   time.Now().Add(5 * time.Minute),
			OriginalURI: sourceURL,
		}))

		inner := &fakeReimportGitHub{}
		inner.setCommitBody(commitA, buildTarGz(t, []tarEntry{
			{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitA},
			{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		}))
		doer := &etagReimportDoer{inner: inner, etag: `"fresh"`}
		srv.templateGitHubClient = newETagReimportClient(doer)

		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, commitA, got.SourceCommit)

		_, _, s304, inms := doer.stats()
		assert.Equal(t, 0, s304)
		assert.Equal(t, []string{""}, inms, "corrupted cache entry must not send stale ETag")

		row, err := srv.ghResolutionStore.load(ctx, refKey)
		require.NoError(t, err)
		require.NotNil(t, row)
		assert.Equal(t, commitA, row.CommitSHA)
		assert.Equal(t, `"fresh"`, row.ETag)
	})

	t.Run("upstream 412 on stale ETag falls back to unconditional resolve", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
		ctx := context.Background()
		admin := newReimportAdmin(t, s)
		tmpl := createReimportTemplate(t, s, "tmpl-412-etag", "my-template", store.TemplateScopeGlobal, "", sourceURL)

		require.NoError(t, srv.ghResolutionStore.Put(ctx, refKey, GitHubCacheEntry{
			CommitSHA:   commitA,
			BundleHash:  "ref:main",
			TokenScope:  githubfetch.AnonScope,
			ETag:        `"rejected"`,
			ExpiresAt:   time.Now().Add(5 * time.Minute),
			OriginalURI: sourceURL,
		}))

		inner := &fakeReimportGitHub{}
		inner.setCommitBody(commitA, buildTarGz(t, []tarEntry{
			{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitA},
			{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		}))
		doer := &etagReimportDoer{inner: inner, etag: `"recovered"`}
		doer.setForceStatus(http.StatusPreconditionFailed, true)
		srv.templateGitHubClient = newETagReimportClient(doer)

		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		got, err := s.GetTemplate(ctx, tmpl.ID)
		require.NoError(t, err)
		assert.Equal(t, commitA, got.SourceCommit)

		_, _, _, inms := doer.stats()
		assert.Equal(t, []string{`"rejected"`, ""}, inms, "412 must fall back to unconditional resolve")

		row, err := srv.ghResolutionStore.load(ctx, refKey)
		require.NoError(t, err)
		require.NotNil(t, row)
		assert.Equal(t, `"recovered"`, row.ETag)
	})

	t.Run("non-prefix cached disambiguation ref falls back to unconditional resolve", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
		ctx := context.Background()
		admin := newReimportAdmin(t, s)
		tmpl := createReimportTemplate(t, s, "tmpl-bad-prefix-disambig", "my-template", store.TemplateScopeGlobal, "", sourceURL)

		// Pre-seed cache with valid CommitSHA and ETag, but a BundleHash ref that
		// is NOT a segment prefix of ["main", "templates", "my-template"].
		require.NoError(t, srv.ghResolutionStore.Put(ctx, refKey, GitHubCacheEntry{
			CommitSHA:   commitA,
			BundleHash:  "ref:other",
			TokenScope:  githubfetch.AnonScope,
			ETag:        `"stale"`,
			ExpiresAt:   time.Now().Add(5 * time.Minute),
			OriginalURI: sourceURL,
		}))

		inner := &fakeReimportGitHub{}
		inner.setCommitBody(commitA, buildTarGz(t, []tarEntry{
			{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitA},
			{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		}))
		// If the non-prefix cached entry were accepted, sending "stale" would hit 304.
		doer := &etagReimportDoer{inner: inner, etag: `"stale"`}
		srv.templateGitHubClient = newETagReimportClient(doer)

		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		refCalls, _, s304, inms := doer.stats()
		assert.Equal(t, 1, refCalls)
		assert.Equal(t, 0, s304, "non-prefix cached disambiguation must not hit 304")
		assert.Equal(t, []string{""}, inms, "non-prefix cached disambiguation must not send cached ETag")

		row, err := srv.ghResolutionStore.load(ctx, refKey)
		require.NoError(t, err)
		require.NotNil(t, row)
		assert.Equal(t, "ref:main", row.BundleHash)
	})

	t.Run("missing cached disambiguation does not send ETag", func(t *testing.T) {
		srv, s, _ := testTemplateBootstrapServer(t)
		srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
		ctx := context.Background()
		admin := newReimportAdmin(t, s)
		tmpl := createReimportTemplate(t, s, "tmpl-missing-disambig", "my-template", store.TemplateScopeGlobal, "", sourceURL)

		require.NoError(t, srv.ghResolutionStore.Put(ctx, refKey, GitHubCacheEntry{
			CommitSHA:   commitA,
			BundleHash:  "sha256:not-a-ref",
			TokenScope:  githubfetch.AnonScope,
			ETag:        `"stale"`,
			ExpiresAt:   time.Now().Add(5 * time.Minute),
			OriginalURI: sourceURL,
		}))

		inner := &fakeReimportGitHub{}
		inner.setCommitBody(commitA, buildTarGz(t, []tarEntry{
			{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitA},
			{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		}))
		doer := &etagReimportDoer{inner: inner, etag: `"stale"`}
		srv.templateGitHubClient = newETagReimportClient(doer)

		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		refCalls, _, s304, inms := doer.stats()
		assert.Equal(t, 1, refCalls, "missing cached disambiguation must resolve in a single unconditional call")
		assert.Equal(t, 0, s304)
		assert.Equal(t, []string{""}, inms)

		row, err := srv.ghResolutionStore.load(ctx, refKey)
		require.NoError(t, err)
		require.NotNil(t, row)
		assert.Equal(t, "ref:main", row.BundleHash)
	})
}

func TestTemplateReimport_PrincipalIsolationAndDenialPurge(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	ctx := context.Background()
	admin := newReimportAdmin(t, s)

	proj := &store.Project{ID: tid("proj-etag-iso"), Name: "proj-etag-iso", Slug: "proj-etag-iso"}
	require.NoError(t, s.CreateProject(ctx, proj))
	srv.SetSecretBackend(&importCredSecretBackend{
		scope:     secret.ScopeProject,
		projectID: proj.ID,
		values:    map[string]string{"GITHUB_TOKEN": "ghp_secret_scope_a_token"},
	})

	sourceURL := reimportTestSource + "/my-template"
	tmplScopeA := createReimportTemplate(t, s, "tmpl-scope-a", "my-template", store.TemplateScopeProject, proj.ID, sourceURL)
	tmplScopeB := createReimportTemplate(t, s, "tmpl-scope-b", "my-template", store.TemplateScopeGlobal, "", sourceURL)

	const commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	inner := &fakeReimportGitHub{}
	inner.setCommitBody(commitA, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitA},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
	}))
	doer := &etagReimportDoer{inner: inner, etag: `"etag-a"`}
	srv.templateGitHubClient = newETagReimportClient(doer)

	// Scope A (project secret) populates its scoped cache row.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplScopeA.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Scope B (global / anon) must NOT receive Scope A's ETag.
	doer.setETag(`"etag-b"`)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplScopeB.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	_, _, s304, inms := doer.stats()
	assert.Equal(t, 0, s304, "Scope B must not hit Scope A's ETag")
	assert.Equal(t, []string{"", ""}, inms, "Scope B must not send Scope A's ETag")

	// Also seed a second anon ref entry for the same repo to verify anon 404 isolation.
	otherAnonKey := githubfetch.RefCacheKey(githubfetch.DefaultEndpoint().APIHost(), "acme", "repo", "ambig:other/templates/my-template", githubfetch.AnonScope)
	require.NoError(t, srv.ghResolutionStore.Put(ctx, otherAnonKey, GitHubCacheEntry{
		CommitSHA:   commitA,
		BundleHash:  "ref:other",
		TokenScope:  githubfetch.AnonScope,
		ETag:        `"other-anon"`,
		ExpiresAt:   time.Now().Add(5 * time.Minute),
		OriginalURI: "https://github.com/acme/repo/tree/other/templates/my-template",
	}))

	// Authoritative denial (403) on Scope A purges Scope A's entries without purging Scope B.
	doer.setForceStatus(http.StatusForbidden, false)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplScopeA.ID+"/reimport", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	scopeACred := srv.githubCredential(ctx, ghCredRequest{Scope: store.TemplateScopeProject, ScopeID: proj.ID, Owner: "acme", Repo: "repo"})
	scopeAKey := githubfetch.RefCacheKey(githubfetch.DefaultEndpoint().APIHost(), "acme", "repo", "ambig:main/templates/my-template", scopeACred.EffectiveScope())
	scopeBKey := githubfetch.RefCacheKey(githubfetch.DefaultEndpoint().APIHost(), "acme", "repo", "ambig:main/templates/my-template", githubfetch.AnonScope)

	rowA, err := srv.ghResolutionStore.load(ctx, scopeAKey)
	require.NoError(t, err)
	assert.Nil(t, rowA, "403 on Scope A must purge Scope A cache entry")

	rowB, err := srv.ghResolutionStore.load(ctx, scopeBKey)
	require.NoError(t, err)
	assert.NotNil(t, rowB, "403 on Scope A must NOT purge Scope B cache entry")

	// Anon 404 on Scope B's ref purges ONLY that ref key, keeping otherAnonKey intact.
	doer.setForceStatus(http.StatusNotFound, false)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmplScopeB.ID+"/reimport", nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	rowB, err = srv.ghResolutionStore.load(ctx, scopeBKey)
	require.NoError(t, err)
	assert.Nil(t, rowB, "anon 404 must purge the failing anon ref key")

	rowOtherAnon, err := srv.ghResolutionStore.load(ctx, otherAnonKey)
	require.NoError(t, err)
	assert.NotNil(t, rowOtherAnon, "anon 404 must NOT purge unrelated anon rows for the same repo")
}

// TestTemplateReimport_ETagCacheRateLimitedReturnsNotRefreshedAndPreservesCache
// verifies the interaction between PR2a's ETag/ref cache and PR3's transient
// not_refreshed rate-limit status:
//  1. A rate limit (429) on a conditional If-None-Match reimport returns HTTP 200
//     status=not_refreshed keeping the prior commit and preserves the cached ETag.
//  2. An immediate follow-up during active cooldown also returns not_refreshed
//     without making a new upstream call.
//  3. Once cooldown expires and the rate limit lifts, the preserved ETag still
//     yields a 304 Not Modified normal refresh (status="", count=1) without
//     calling ListTree.
func TestTemplateReimport_ETagCacheRateLimitedReturnsNotRefreshedAndPreservesCache(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	srv.ghResolutionStore = NewGitHubResolutionStore(enttest.NewClient(t))
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	srv.ghNow = func() time.Time { return now }
	srv.ghRandFloat64 = func() float64 { return 0.5 }

	ctx := context.Background()
	admin := newReimportAdmin(t, s)
	sourceURL := reimportTestSource + "/my-template"
	tmpl := createReimportTemplate(t, s, "tmpl-etag-rate-limit", "my-template", store.TemplateScopeGlobal, "", sourceURL)

	const commitA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	inner := &fakeReimportGitHub{}
	inner.setCommitBody(commitA, buildTarGz(t, []tarEntry{
		{name: "pax_global_header", typeflag: tar.TypeXGlobalHeader, body: commitA},
		{name: "repo-main/templates/my-template/scion-agent.yaml", body: "schema_version: \"1\"\ndefault_harness_config: claude\n"},
		{name: "repo-main/templates/my-template/README.md", body: "v1"},
	}))
	doer := &etagReimportDoer{inner: inner, etag: `"etag-rl"`}
	cd := githubfetch.NewCooldown(func() time.Time { return now })
	srv.templateGitHubClient = githubfetch.New(githubfetch.Options{
		Endpoint:   githubfetch.DefaultEndpoint(),
		Doer:       doer,
		Cooldown:   cd,
		Clock:      func() time.Time { return now },
		MaxRetries: 0,
	})
	reimportPath := "/api/v1/templates/" + tmpl.ID + "/reimport"

	// 1. Initial reimport populates SourceCommit, ContentHash, and ETag cache.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	refKey := githubfetch.RefCacheKey(githubfetch.DefaultEndpoint().APIHost(), "acme", "repo", "ambig:main/templates/my-template", githubfetch.AnonScope)
	row1, err := srv.ghResolutionStore.load(ctx, refKey)
	require.NoError(t, err)
	require.NotNil(t, row1)
	assert.Equal(t, `"etag-rl"`, row1.ETag)

	// 2. Conditional If-None-Match request hits HTTP 429: must return
	// status=not_refreshed keeping commitA and preserve the ETag cache row.
	doer.setForceStatus(http.StatusTooManyRequests, true)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var rlResp ImportTemplatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rlResp))
	assert.Equal(t, ReimportStatusNotRefreshed, rlResp.Status)
	assert.Equal(t, commitA, rlResp.KeptCommit)
	assert.Greater(t, rlResp.RetryAfterSeconds, int64(0))
	assert.Equal(t, 0, rlResp.Count)
	assert.Empty(t, rlResp.Templates)

	refCallsAfter429, treeCallsAfter429, _, inmsAfter429 := doer.stats()
	assert.Equal(t, 2, refCallsAfter429)
	assert.Equal(t, 1, treeCallsAfter429)
	assert.Equal(t, []string{"", `"etag-rl"`}, inmsAfter429)

	rowAfter429, err := srv.ghResolutionStore.load(ctx, refKey)
	require.NoError(t, err)
	require.NotNil(t, rowAfter429, "rate limit must NOT purge ETag cache row")
	assert.Equal(t, `"etag-rl"`, rowAfter429.ETag)
	assert.Equal(t, commitA, rowAfter429.CommitSHA)

	// 3. Immediate follow-up during active cooldown short-circuits upstream and
	// still returns status=not_refreshed.
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var cdResp ImportTemplatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &cdResp))
	assert.Equal(t, ReimportStatusNotRefreshed, cdResp.Status)
	assert.Equal(t, commitA, cdResp.KeptCommit)
	assert.Greater(t, cdResp.RetryAfterSeconds, int64(0))

	refCallsDuringCD, _, _, _ := doer.stats()
	assert.Equal(t, refCallsAfter429, refCallsDuringCD, "active cooldown must not make upstream calls")

	// 4. After cooldown expires and rate limit lifts, preserved ETag yields 304
	// Not Modified and a normal up-to-date refresh (status="", count=1, no ListTree).
	now = now.Add(2 * time.Minute)
	doer.setForceStatus(0, false)
	rec = doRequestAsUser(t, srv, admin, http.MethodPost, reimportPath, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var okResp ImportTemplatesResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &okResp))
	assert.Empty(t, okResp.Status)
	assert.Equal(t, 1, okResp.Count)
	assert.Equal(t, []string{"my-template"}, okResp.Templates)

	refCallsAfter304, treeCallsAfter304, s304, inmsAfter304 := doer.stats()
	assert.Equal(t, 3, refCallsAfter304)
	assert.Equal(t, 1, treeCallsAfter304, "ListTree must be skipped on 304 after rate limit lifts")
	assert.Equal(t, 1, s304)
	assert.Equal(t, []string{"", `"etag-rl"`, `"etag-rl"`}, inmsAfter304)
}
