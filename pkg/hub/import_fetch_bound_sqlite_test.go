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
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNew_ImportFetchMaxConcurrentDefaultAndOverride(t *testing.T) {
	s, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	srvDefault, err := newTestHubServer(t, ServerConfig{}, s)
	require.NoError(t, err)
	assert.Equal(t, DefaultImportFetchMaxConcurrent, srvDefault.config.ImportFetchMaxConcurrent)
	assert.Equal(t, DefaultImportFetchMaxConcurrent, cap(srvDefault.importFetchGateFor().slots))

	srvNegative, err := newTestHubServer(t, ServerConfig{ImportFetchMaxConcurrent: -3}, s)
	require.NoError(t, err)
	assert.Equal(t, DefaultImportFetchMaxConcurrent, srvNegative.config.ImportFetchMaxConcurrent)
	assert.Equal(t, DefaultImportFetchMaxConcurrent, cap(srvNegative.importFetchGateFor().slots))

	srvOverride, err := newTestHubServer(t, ServerConfig{ImportFetchMaxConcurrent: 3}, s)
	require.NoError(t, err)
	assert.Equal(t, 3, srvOverride.config.ImportFetchMaxConcurrent)
	assert.Equal(t, 3, cap(srvOverride.importFetchGateFor().slots))

	srvClamped, err := newTestHubServer(t, ServerConfig{ImportFetchMaxConcurrent: 1_000_000_000}, s)
	require.NoError(t, err)
	assert.Equal(t, MaxImportFetchMaxConcurrent, srvClamped.config.ImportFetchMaxConcurrent)
	assert.Equal(t, MaxImportFetchMaxConcurrent, cap(srvClamped.importFetchGateFor().slots))
}

func TestResourcesDiscoverAndImport_HTTPBusyResponseWhenGateFull(t *testing.T) {
	srv, _ := testInstallSourceServer(t)
	allow, err := config.NormalizeAllowedImportSources([]string{"https://artifacts.example.com/"})
	require.NoError(t, err)
	srv.config.AllowedImportSources = allow
	srv.config.ImportFetchMaxConcurrent = 1

	archive := validImportFetchTarGz(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})

	prev := importDownloadOverride
	importDownloadOverride = func(ctx context.Context, rawURL, authorization string) ([]byte, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return archive, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	t.Cleanup(func() { importDownloadOverride = prev })

	// Start one in-flight remote discover request that holds the single slot.
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		body := `{"kind":"template","scope":"global","sourceUrl":"https://artifacts.example.com/bundle.tar.gz"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/resources/discover", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		firstDone <- rec
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first discover to acquire fetch slot")
	}

	// Second concurrent JSON request gets 429 import_fetch_busy + Retry-After.
	{
		body := `{"kind":"template","scope":"global","sourceUrl":"https://artifacts.example.com/other.tar.gz"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/resources/discover", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
		assert.Equal(t, "5", rec.Header().Get("Retry-After"))
		var resp struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeImportFetchBusy, resp.Error.Code)
		assert.Contains(t, resp.Error.Message, "retry later")
		assert.NotContains(t, resp.Error.Message, "artifacts.example.com")
	}

	// Second concurrent NDJSON streaming import gets an in-band import_fetch_busy error event.
	{
		body := `{"kind":"template","scope":"global","sourceUrl":"https://artifacts.example.com/stream.tar.gz"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/resources/import", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/x-ndjson")
		req.Header.Set("Authorization", "Bearer "+testDevToken)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var ev ResourceImportEvent
		require.NoError(t, json.Unmarshal(bytes.TrimSpace(rec.Body.Bytes()), &ev), rec.Body.String())
		assert.Equal(t, ImportEventError, ev.Type)
		assert.Equal(t, ErrCodeImportFetchBusy, ev.Code)
		assert.Equal(t, int64(5), ev.RetryAfterSeconds)
		assert.Contains(t, ev.Reason, "retry later")
	}

	// Release the first fetch and confirm both it and a subsequent request succeed.
	close(release)
	firstRec := <-firstDone
	require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())

	body := `{"kind":"template","scope":"global","sourceUrl":"https://artifacts.example.com/after.tar.gz"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/resources/discover", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testDevToken)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func testTemplateReimportArchive(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Typeflag:   tar.TypeXGlobalHeader,
		Name:       "pax_global_header",
		PAXRecords: map[string]string{"comment": defaultFakeReimportSHA},
	}))
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeDir,
		Name:     "repo-main/",
		Mode:     0o755,
	}))
	agentYAML := "schema_version: \"1\"\ndefault_harness_config: claude\n"
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "repo-main/templates/my-template/scion-agent.yaml",
		Mode:     0o644,
		Size:     int64(len(agentYAML)),
	}))
	_, err := tw.Write([]byte(agentYAML))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func TestTemplateReimport_HTTPBusyResponseWhenGateFull(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()
	allow, err := config.NormalizeAllowedImportSources([]string{"https://artifacts.example.com/"})
	require.NoError(t, err)
	srv.config.AllowedImportSources = allow
	srv.config.ImportFetchMaxConcurrent = 1

	admin := &store.User{
		ID:          tid("user-reimport-gate-admin"),
		Email:       "reimport-gate-admin@test.com",
		DisplayName: "Admin",
		Role:        store.UserRoleAdmin,
	}
	require.NoError(t, s.CreateUser(ctx, admin))
	ensureHubMembership(ctx, s, admin.ID)
	ensureAdminRoleBinding(t, s, admin.ID)

	sourceURL := "https://github.com/acme/repo/tree/main/templates/my-template"
	tmpl := &store.Template{
		ID:        tid("tmpl-reimport-gate"),
		Name:      "my-template",
		Slug:      "my-template",
		Harness:   "claude",
		Scope:     store.TemplateScopeGlobal,
		Status:    store.TemplateStatusActive,
		SourceURL: sourceURL,
	}
	require.NoError(t, s.CreateTemplate(ctx, tmpl))

	fetcher := &fakeReimportGitHub{body: testTemplateReimportArchive(t)}
	srv.templateGitHubClient = newFakeReimportGitHubClient(t, fetcher)

	// Hold the single Hub-wide gate slot via an in-flight fetchRemoteForImport
	// to prove template reimport shares the same gate as other import paths.
	archive := validImportFetchTarGz(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	prev := importDownloadOverride
	importDownloadOverride = func(ctx context.Context, rawURL, authorization string) ([]byte, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return archive, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	t.Cleanup(func() { importDownloadOverride = prev })

	holderDone := make(chan error, 1)
	go func() {
		p, ferr := srv.fetchRemoteForImport(ctx, store.TemplateScopeGlobal, "", "https://artifacts.example.com/hold.tar.gz")
		if p != "" {
			_ = os.RemoveAll(p)
		}
		holderDone <- ferr
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for holder fetch to enter downloader")
	}

	// 1. JSON reimport while gate is full returns 429 import_fetch_busy and does not download.
	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	require.Equal(t, http.StatusTooManyRequests, rec.Code, rec.Body.String())
	assert.Equal(t, "5", rec.Header().Get("Retry-After"))
	var errResp struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &errResp))
	assert.Equal(t, ErrCodeImportFetchBusy, errResp.Error.Code)
	assert.Contains(t, errResp.Error.Message, "retry later")
	assert.NotContains(t, errResp.Error.Message, "acme/repo")
	assert.Empty(t, fetcher.recordedTarballURLs(), "busy reimport must not download tarball")
	assert.Empty(t, fetcher.recordedRawURLs(), "busy reimport must not download raw files")

	// 2. NDJSON reimport while gate is full emits an import_fetch_busy error event.
	adminToken, _, _, err := srv.userTokenService.GenerateTokenPair(
		admin.ID, admin.Email, admin.DisplayName, admin.Role, ClientTypeWeb,
	)
	require.NoError(t, err)
	ndjsonReq := httptest.NewRequest(http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	ndjsonReq.Header.Set("Accept", "application/x-ndjson")
	ndjsonReq.Header.Set("Authorization", "Bearer "+adminToken)
	ndjsonRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(ndjsonRec, ndjsonReq)
	require.Equal(t, http.StatusOK, ndjsonRec.Code, ndjsonRec.Body.String())
	var ev ResourceImportEvent
	require.NoError(t, json.Unmarshal(bytes.TrimSpace(ndjsonRec.Body.Bytes()), &ev), ndjsonRec.Body.String())
	assert.Equal(t, ImportEventError, ev.Type)
	assert.Equal(t, ErrCodeImportFetchBusy, ev.Code)
	assert.Equal(t, int64(5), ev.RetryAfterSeconds)
	assert.Contains(t, ev.Reason, "retry later")
	assert.Empty(t, fetcher.recordedTarballURLs(), "busy NDJSON reimport must not download tarball")
	assert.Empty(t, fetcher.recordedRawURLs(), "busy NDJSON reimport must not download raw files")

	// 3. Release the slot and confirm reimport succeeds.
	close(release)
	require.NoError(t, <-holderDone)

	okRec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())
	assert.NotEmpty(t, fetcher.recordedRawURLs(), "unblocked reimport must download template files")
	rawCountAfterRefresh := len(fetcher.recordedRawURLs())

	// 4. Hold the slot again: an unchanged-commit reimport short-circuits without needing a slot.
	relSlot, err := srv.importFetchGateFor().tryAcquire(ctx)
	require.NoError(t, err)
	defer relSlot()

	noopRec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/templates/"+tmpl.ID+"/reimport", nil)
	require.Equal(t, http.StatusOK, noopRec.Code, noopRec.Body.String())
	assert.Len(t, fetcher.recordedRawURLs(), rawCountAfterRefresh, "unchanged-commit reimport must not download again")
}
