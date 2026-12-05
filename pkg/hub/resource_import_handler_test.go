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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// mockTemplateTarball installs a mock HTTP transport that serves a gzip tarball
// containing a single template under templates/my-template, and returns a
// cleanup func that restores the previous transport. It must not be used with
// t.Parallel() (it mutates http.DefaultClient.Transport globally).
func mockTemplateTarball(t *testing.T) func() {
	t.Helper()
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = &mockRoundTripper{
		roundTrip: func(req *http.Request) (*http.Response, error) {
			var buf bytes.Buffer
			gzw := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gzw)
			files := map[string]string{
				"repo-main/templates/my-template/scion-agent.yaml": "schema_version: \"1\"\ndefault_harness_config: claude\n",
				"repo-main/templates/my-template/README.md":        "hello",
			}
			for name, body := range files {
				if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(body))}); err != nil {
					return nil, err
				}
				if _, err := tw.Write([]byte(body)); err != nil {
					return nil, err
				}
			}
			if err := tw.Close(); err != nil {
				return nil, err
			}
			if err := gzw.Close(); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(buf.Bytes()))}, nil
		},
	}
	return func() { http.DefaultClient.Transport = old }
}

// TestHandleResourcesImport_GlobalAsAdmin verifies an admin can import a
// global-scoped template via the unified endpoint and that it lands in the
// store with global scope.
func TestHandleResourcesImport_GlobalAsAdmin(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	admin := &store.User{ID: tid("user-admin"), Email: "admin@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin}
	if err := s.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	ensureHubMembership(ctx, s, admin.ID)
	ensureAdminRoleBinding(t, s, admin.ID)

	defer mockTemplateTarball(t)()

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:      "template",
		Scope:     "global",
		SourceURL: "https://github.com/acme/repo/tree/main/templates",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp ImportResourcesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Count != 1 || len(resp.Imported) != 1 || resp.Imported[0] != "my-template" {
		t.Fatalf("expected [my-template], got %+v", resp)
	}

	result, err := s.ListTemplates(ctx, store.TemplateFilter{Scope: store.TemplateScopeGlobal}, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalCount != 1 {
		t.Fatalf("expected 1 global template, got %d", result.TotalCount)
	}
	if result.Items[0].Scope != store.TemplateScopeGlobal {
		t.Errorf("expected global scope, got %q", result.Items[0].Scope)
	}
}

// doStreamRequestAsUser issues a request as user with Accept:
// application/x-ndjson so the import endpoint streams progress events, and
// returns the recorder for parsing.
func doStreamRequestAsUser(t *testing.T, srv *Server, user *store.User, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()

	token, _, _, err := srv.userTokenService.GenerateTokenPair(
		user.ID, user.Email, user.DisplayName, user.Role, ClientTypeWeb,
	)
	if err != nil {
		t.Fatal(err)
	}
	return doStreamRequestWithToken(t, srv, token, method, path, body)
}

// doStreamRequestWithToken issues a request authenticated with token and
// Accept: application/x-ndjson so the import endpoint streams progress events.
func doStreamRequestWithToken(t *testing.T, srv *Server, token, method, path string, body interface{}) *httptest.ResponseRecorder {
	t.Helper()

	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}

	req := httptest.NewRequest(method, path, bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-ndjson")
	req.Header.Set("Authorization", "Bearer "+token)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// parseImportEvents splits an NDJSON body into ResourceImportEvents.
func parseImportEvents(t *testing.T, body string) []ResourceImportEvent {
	t.Helper()
	var events []ResourceImportEvent
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev ResourceImportEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("failed to parse event line %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

// TestHandleResourcesImport_StreamsProgress verifies the unified endpoint emits
// NDJSON progress events (discovered → started → completed → done) when the
// client opts in via Accept: application/x-ndjson.
func TestHandleResourcesImport_StreamsProgress(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	admin := &store.User{ID: tid("user-admin"), Email: "admin@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin}
	if err := s.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	ensureHubMembership(ctx, s, admin.ID)
	ensureAdminRoleBinding(t, s, admin.ID)

	defer mockTemplateTarball(t)()

	rec := doStreamRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:      "template",
		Scope:     "global",
		SourceURL: "https://github.com/acme/repo/tree/main/templates",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/x-ndjson") {
		t.Fatalf("expected NDJSON content type, got %q", ct)
	}

	events := parseImportEvents(t, rec.Body.String())
	if len(events) == 0 {
		t.Fatal("expected progress events, got none")
	}

	var discovered, done *ResourceImportEvent
	var completedNames []string
	for i := range events {
		switch events[i].Type {
		case ImportEventDiscovered:
			discovered = &events[i]
		case ImportEventCompleted:
			completedNames = append(completedNames, events[i].Name)
		case ImportEventError:
			t.Fatalf("unexpected error event: %s", events[i].Reason)
		case ImportEventDone:
			done = &events[i]
		}
	}

	if discovered == nil {
		t.Fatal("missing discovered event")
	}
	if discovered.Total != 1 || len(discovered.Names) != 1 || discovered.Names[0] != "my-template" {
		t.Fatalf("unexpected discovered event: %+v", discovered)
	}
	if len(completedNames) != 1 || completedNames[0] != "my-template" {
		t.Fatalf("expected my-template completed, got %v", completedNames)
	}
	if done == nil {
		t.Fatal("missing done event")
	}
	if len(done.Imported) != 1 || done.Imported[0] != "my-template" {
		t.Fatalf("unexpected done summary: %+v", done)
	}

	// The import still lands in the store.
	result, err := s.ListTemplates(ctx, store.TemplateFilter{Scope: store.TemplateScopeGlobal}, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalCount != 1 {
		t.Fatalf("expected 1 global template, got %d", result.TotalCount)
	}
}

// TestHandleResourcesImport_StreamErrorEvent verifies that a failure reached
// after the stream has started (here: nothing found at the URL) is reported as
// an in-band error event rather than an HTTP error status.
func TestHandleResourcesImport_StreamErrorEvent(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	admin := &store.User{ID: tid("user-admin"), Email: "admin@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin}
	if err := s.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	ensureHubMembership(ctx, s, admin.ID)
	ensureAdminRoleBinding(t, s, admin.ID)

	// Serve an empty tarball: no resource dirs are discovered.
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = &mockRoundTripper{
		roundTrip: func(req *http.Request) (*http.Response, error) {
			var buf bytes.Buffer
			gzw := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gzw)
			_ = tw.WriteHeader(&tar.Header{Name: "repo-main/", Mode: 0700, Typeflag: tar.TypeDir})
			_ = tw.Close()
			_ = gzw.Close()
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(buf.Bytes()))}, nil
		},
	}
	defer func() { http.DefaultClient.Transport = old }()

	rec := doStreamRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:      "template",
		Scope:     "global",
		SourceURL: "https://github.com/acme/repo/tree/main/templates",
	})
	// Stream already committed a 200; the failure surfaces as an error event.
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 (stream started), got %d: %s", rec.Code, rec.Body.String())
	}

	events := parseImportEvents(t, rec.Body.String())
	var sawError bool
	for _, ev := range events {
		if ev.Type == ImportEventError {
			sawError = true
		}
	}
	if !sawError {
		t.Fatalf("expected an error event, got events: %+v", events)
	}
}

// TestHandleResourcesImport_GlobalForbiddenForMember verifies a non-admin user
// cannot import global resources.
func TestHandleResourcesImport_GlobalForbiddenForMember(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	member := &store.User{ID: tid("user-member"), Email: "member@test.com", DisplayName: "Member", Role: store.UserRoleMember}
	if err := s.CreateUser(ctx, member); err != nil {
		t.Fatal(err)
	}
	ensureHubMembership(ctx, s, member.ID)

	rec := doRequestAsUser(t, srv, member, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:      "template",
		Scope:     "global",
		SourceURL: "https://github.com/acme/repo/tree/main/templates",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	result, err := s.ListTemplates(ctx, store.TemplateFilter{Scope: store.TemplateScopeGlobal}, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalCount != 0 {
		t.Fatalf("expected no templates imported, got %d", result.TotalCount)
	}
}

func TestHandleResources_ProjectUsesKindSpecificAuthorization(t *testing.T) {
	kinds := []struct {
		kind         string
		resourceType string
		sourceURL    string
		mockSource   func(*testing.T) func()
	}{
		{
			kind:         "template",
			resourceType: "template",
			sourceURL:    "https://github.com/acme/repo/tree/main/templates",
			mockSource:   mockTemplateTarball,
		},
		{
			kind:         "harness-config",
			resourceType: "harness_config",
			sourceURL:    "https://github.com/acme/repo/tree/main/harness-configs",
			mockSource:   mockHarnessConfigTarball,
		},
	}

	for _, operation := range []string{"import", "discover"} {
		for _, kind := range kinds {
			t.Run(operation+" "+kind.kind, func(t *testing.T) {
				slug := operation + "-" + kind.kind
				srv, s, project, _ := setupWorkspaceProject(t, "unified-"+slug)
				ctx := context.Background()
				user := &store.User{
					ID: tid("user-unified-" + slug), Email: slug + "@test.com",
					DisplayName: slug, Role: store.UserRoleMember,
				}
				require.NoError(t, s.CreateUser(ctx, user))
				ensureHubMembership(ctx, s, user.ID)
				grantUserActionOnResource(t, s, user.ID, kind.resourceType, project.ID, ActionCreate)

				cleanup := kind.mockSource(t)
				defer cleanup()
				rec := doRequestAsUser(t, srv, user, http.MethodPost, "/api/v1/resources/"+operation, map[string]string{
					"kind": kind.kind, "scope": "project", "scopeId": project.ID, "sourceUrl": kind.sourceURL,
				})
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			})
		}
	}
}

// TestHandleResourcesImport_InvalidKind verifies an unknown kind is rejected.
func TestHandleResourcesImport_InvalidKind(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	admin := &store.User{ID: tid("user-admin"), Email: "admin@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin}
	if err := s.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	ensureHubMembership(ctx, s, admin.ID)
	ensureAdminRoleBinding(t, s, admin.ID)

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:      "not-a-kind",
		Scope:     "global",
		SourceURL: "https://github.com/acme/repo/tree/main/templates",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

// mockHarnessConfigTarball installs a mock HTTP transport that serves a gzip
// tarball containing a single harness-config directory, and returns a cleanup
// func. It must not be used with t.Parallel().
func mockHarnessConfigTarball(t *testing.T) func() {
	t.Helper()
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = &mockRoundTripper{
		roundTrip: func(req *http.Request) (*http.Response, error) {
			var buf bytes.Buffer
			gzw := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gzw)
			files := map[string]string{
				"repo-main/harness-configs/my-config/config.yaml": "harness: claude\n",
				"repo-main/harness-configs/my-config/README.md":   "hello",
			}
			for name, body := range files {
				if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(body))}); err != nil {
					return nil, err
				}
				if _, err := tw.Write([]byte(body)); err != nil {
					return nil, err
				}
			}
			if err := tw.Close(); err != nil {
				return nil, err
			}
			if err := gzw.Close(); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(buf.Bytes()))}, nil
		},
	}
	return func() { http.DefaultClient.Transport = old }
}

func TestHandleProjectDiscoverResources(t *testing.T) {
	tests := []struct {
		name         string
		path         string
		mockSource   func(*testing.T) func()
		sourceURL    string
		wantResource string
	}{
		{
			name:         "template",
			path:         "discover-templates",
			mockSource:   mockTemplateTarball,
			sourceURL:    "https://github.com/acme/repo/tree/main/templates",
			wantResource: "my-template",
		},
		{
			name:         "harness config",
			path:         "discover-harness-configs",
			mockSource:   mockHarnessConfigTarball,
			sourceURL:    "https://github.com/acme/repo/tree/main/harness-configs",
			wantResource: "my-config",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, s, _ := testTemplateBootstrapServer(t)
			ctx := context.Background()
			slug := strings.ReplaceAll(tt.name, " ", "-")

			admin := &store.User{
				ID: tid("discover-admin-" + slug), Email: slug + "@test.com",
				DisplayName: "Admin", Role: store.UserRoleAdmin,
			}
			if err := s.CreateUser(ctx, admin); err != nil {
				t.Fatal(err)
			}
			ensureHubMembership(ctx, s, admin.ID)
			ensureAdminRoleBinding(t, s, admin.ID)

			project := &store.Project{
				ID: tid("discover-project-" + slug), Name: "Discover Project",
				Slug: "discover-project-" + slug, OwnerID: admin.ID,
			}
			if err := s.CreateProject(ctx, project); err != nil {
				t.Fatal(err)
			}

			defer tt.mockSource(t)()
			rec := doRequestAsUser(t, srv, admin, http.MethodPost,
				"/api/v1/projects/"+project.ID+"/"+tt.path,
				DiscoverResourcesRequest{SourceURL: tt.sourceURL})
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}

			var resp DiscoverResourcesResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Count != 1 || len(resp.Resources) != 1 || resp.Resources[0] != tt.wantResource {
				t.Fatalf("expected [%s], got %+v", tt.wantResource, resp)
			}
		})
	}
}

// mockSingleHarnessConfigTarball serves a tarball where the pointed-to path IS
// the harness-config (leaf), not a parent of configs.
func mockSingleHarnessConfigTarball(t *testing.T) func() {
	t.Helper()
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = &mockRoundTripper{
		roundTrip: func(req *http.Request) (*http.Response, error) {
			var buf bytes.Buffer
			gzw := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gzw)
			files := map[string]string{
				"repo-main/harnesses/antigravity/config.yaml": "harness: claude\n",
				"repo-main/harnesses/antigravity/README.md":   "hello",
			}
			for name, body := range files {
				if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(body))}); err != nil {
					return nil, err
				}
				if _, err := tw.Write([]byte(body)); err != nil {
					return nil, err
				}
			}
			if err := tw.Close(); err != nil {
				return nil, err
			}
			if err := gzw.Close(); err != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(buf.Bytes()))}, nil
		},
	}
	return func() { http.DefaultClient.Transport = old }
}

// TestHandleResourcesImport_HarnessConfigGlobal verifies importing harness-configs
// via the unified endpoint with global scope.
func TestHandleResourcesImport_HarnessConfigGlobal(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	admin := &store.User{ID: tid("user-admin-hc"), Email: "admin-hc@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin}
	if err := s.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	ensureHubMembership(ctx, s, admin.ID)
	ensureAdminRoleBinding(t, s, admin.ID)

	defer mockHarnessConfigTarball(t)()

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:      "harness-config",
		Scope:     "global",
		SourceURL: "https://github.com/acme/repo/tree/main/harness-configs",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp ImportResourcesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Count != 1 || len(resp.Imported) != 1 || resp.Imported[0] != "my-config" {
		t.Fatalf("expected [my-config], got %+v", resp)
	}

	result, err := s.ListHarnessConfigs(ctx, store.HarnessConfigFilter{Scope: store.HarnessConfigScopeGlobal}, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalCount != 1 {
		t.Fatalf("expected 1 global harness-config, got %d", result.TotalCount)
	}
	if result.Items[0].Scope != store.HarnessConfigScopeGlobal {
		t.Errorf("expected global scope, got %q", result.Items[0].Scope)
	}
}

// TestHandleResourcesImport_SingleHarnessConfig verifies importing a single
// harness-config directory (not a directory-of-directories) works correctly.
func TestHandleResourcesImport_SingleHarnessConfig(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	admin := &store.User{ID: tid("user-admin-single-hc"), Email: "admin-single-hc@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin}
	if err := s.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	ensureHubMembership(ctx, s, admin.ID)
	ensureAdminRoleBinding(t, s, admin.ID)

	defer mockSingleHarnessConfigTarball(t)()

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:      "harness-config",
		Scope:     "global",
		SourceURL: "https://github.com/acme/repo/tree/main/harnesses/antigravity",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp ImportResourcesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Count != 1 || len(resp.Imported) != 1 || resp.Imported[0] != "antigravity" {
		t.Fatalf("expected [antigravity], got %+v", resp)
	}

	result, err := s.ListHarnessConfigs(ctx, store.HarnessConfigFilter{Scope: store.HarnessConfigScopeGlobal}, store.ListOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalCount != 1 {
		t.Fatalf("expected 1 global harness-config, got %d", result.TotalCount)
	}
}

// TestHandleProjectImportResources verifies both legacy per-project endpoints
// retain their resource-specific response shapes and project-scoped storage.
func TestHandleProjectImportResources(t *testing.T) {
	tests := []struct {
		name               string
		path               string
		request            any
		mockSource         func(*testing.T) func()
		responseField      string
		otherResponseField string
		wantResource       string
		storedCount        func(context.Context, store.Store, string) (int, error)
	}{
		{
			name:               "templates",
			path:               "import-templates",
			request:            ImportTemplatesRequest{SourceURL: "https://github.com/acme/repo/tree/main/templates"},
			mockSource:         mockTemplateTarball,
			responseField:      "templates",
			otherResponseField: "harnessConfigs",
			wantResource:       "my-template",
			storedCount: func(ctx context.Context, s store.Store, projectID string) (int, error) {
				result, err := s.ListTemplates(ctx, store.TemplateFilter{
					Scope:     store.TemplateScopeProject,
					ProjectID: projectID,
				}, store.ListOptions{Limit: 10})
				if err != nil {
					return 0, err
				}
				return result.TotalCount, nil
			},
		},
		{
			name:               "harness configs",
			path:               "import-harness-configs",
			request:            ImportHarnessConfigsRequest{SourceURL: "https://github.com/acme/repo/tree/main/harness-configs"},
			mockSource:         mockHarnessConfigTarball,
			responseField:      "harnessConfigs",
			otherResponseField: "templates",
			wantResource:       "my-config",
			storedCount: func(ctx context.Context, s store.Store, projectID string) (int, error) {
				result, err := s.ListHarnessConfigs(ctx, store.HarnessConfigFilter{
					Scope:     store.HarnessConfigScopeProject,
					ProjectID: projectID,
				}, store.ListOptions{Limit: 10})
				if err != nil {
					return 0, err
				}
				return result.TotalCount, nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, s, project, _ := setupWorkspaceProject(t, "project-import-"+strings.ReplaceAll(tt.name, " ", "-"))
			ctx := context.Background()

			admin := &store.User{
				ID:          tid("user-admin-project-import-" + tt.name),
				Email:       strings.ReplaceAll(tt.name, " ", "-") + "@test.com",
				DisplayName: "Admin",
				Role:        store.UserRoleAdmin,
			}
			if err := s.CreateUser(ctx, admin); err != nil {
				t.Fatal(err)
			}
			ensureHubMembership(ctx, s, admin.ID)
			ensureAdminRoleBinding(t, s, admin.ID)
			defer tt.mockSource(t)()

			rec := doRequestAsUser(t, srv, admin, http.MethodPost,
				"/api/v1/projects/"+project.ID+"/"+tt.path, tt.request)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}

			var response map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			var imported []string
			if err := json.Unmarshal(response[tt.responseField], &imported); err != nil {
				t.Fatalf("decode %s response: %v", tt.responseField, err)
			}
			if len(imported) != 1 || imported[0] != tt.wantResource {
				t.Fatalf("expected [%s], got %v", tt.wantResource, imported)
			}
			if _, exists := response[tt.otherResponseField]; exists {
				t.Fatalf("unexpected response field %q", tt.otherResponseField)
			}

			var count int
			if err := json.Unmarshal(response["count"], &count); err != nil {
				t.Fatalf("decode count response: %v", err)
			}
			if count != 1 {
				t.Fatalf("expected response count 1, got %d", count)
			}

			count, err := tt.storedCount(ctx, s, project.ID)
			if err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("expected 1 project-scoped %s, got %d", tt.name, count)
			}
		})
	}
}

func TestHandleProjectImportResources_UsesKindSpecificAuthorization(t *testing.T) {
	srv, s, project, _ := setupWorkspaceProject(t, "project-import-authz")
	ctx := context.Background()

	user := &store.User{
		ID:          tid("user-project-import-authz"),
		Email:       "project-import-authz@test.com",
		DisplayName: "Project Import Authz",
		Role:        store.UserRoleMember,
	}
	require.NoError(t, s.CreateUser(ctx, user))
	ensureHubMembership(ctx, s, user.ID)
	grantUserActionOnResource(t, s, user.ID, "agent", project.ID, ActionCreate)

	doImport := func(path string, body any, mockSource func(*testing.T) func()) *httptest.ResponseRecorder {
		cleanup := mockSource(t)
		defer cleanup()
		return doRequestAsUser(t, srv, user, http.MethodPost, "/api/v1/projects/"+project.ID+"/"+path, body)
	}

	// agent.create does not authorize a template import: the import
	// creates templates, so it needs template.create.
	rec := doImport("import-templates", ImportTemplatesRequest{
		SourceURL: "https://github.com/acme/repo/tree/main/templates",
	}, mockTemplateTarball)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	grantUserActionOnResource(t, s, user.ID, "template", project.ID, ActionCreate)
	rec = doImport("import-templates", ImportTemplatesRequest{
		SourceURL: "https://github.com/acme/repo/tree/main/templates",
	}, mockTemplateTarball)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = doImport("import-harness-configs", ImportHarnessConfigsRequest{
		SourceURL: "https://github.com/acme/repo/tree/main/harness-configs",
	}, mockHarnessConfigTarball)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())

	grantUserActionOnResource(t, s, user.ID, "harness_config", project.ID, ActionCreate)
	rec = doImport("import-harness-configs", ImportHarnessConfigsRequest{
		SourceURL: "https://github.com/acme/repo/tree/main/harness-configs",
	}, mockHarnessConfigTarball)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func TestHarnessConfigReimport_ProjectUsesHarnessConfigAuthorization(t *testing.T) {
	srv, s, project, _ := setupWorkspaceProject(t, "harness-config-reimport-authz")
	ctx := context.Background()

	user := &store.User{
		ID:          tid("user-harness-config-reimport-authz"),
		Email:       "harness-config-reimport-authz@test.com",
		DisplayName: "Harness Config Reimport Authz",
		Role:        store.UserRoleMember,
	}
	require.NoError(t, s.CreateUser(ctx, user))
	ensureHubMembership(ctx, s, user.ID)
	grantUserActionOnResource(t, s, user.ID, "harness_config", project.ID, ActionCreate)
	// The dispatcher's baseline gate for /reimport is ActionRead on the
	// harness config itself (harnessConfigRouteAction, harness_config_handlers.go),
	// evaluated before this test's ActionCreate grant is ever reached. Before
	// ptone/scion#1916, the hub-member role's system-scope harness_config.read
	// grant satisfied that baseline for any hub member regardless of scope;
	// now that grant is correctly narrowed to global-scope configs
	// (filterHubWideHarnessConfigGrants), so a caller who is not a project
	// member needs read granted explicitly, same as they always needed create
	// granted explicitly.
	grantUserActionOnResource(t, s, user.ID, "harness_config", project.ID, ActionRead)

	harnessConfig := &store.HarnessConfig{
		ID:      tid("harness-config-reimport-authz"),
		Name:    "my-config",
		Slug:    "my-config",
		Harness: "claude",
		Scope:   store.HarnessConfigScopeProject,
		ScopeID: project.ID,
		Status:  store.HarnessConfigStatusActive,
	}
	require.NoError(t, s.CreateHarnessConfig(ctx, harnessConfig))

	cleanup := mockHarnessConfigTarball(t)
	defer cleanup()
	rec := doRequestAsUser(t, srv, user, http.MethodPost,
		"/api/v1/harness-configs/"+harnessConfig.ID+"/reimport",
		ReimportHarnessConfigRequest{SourceURL: "https://github.com/acme/repo/tree/main/harness-configs"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

// TestHandleResourcesImport_MissingSourceURL verifies sourceUrl is required.
func TestHandleResourcesImport_MissingSourceURL(t *testing.T) {
	srv, s, _ := testTemplateBootstrapServer(t)
	ctx := context.Background()

	admin := &store.User{ID: tid("user-admin"), Email: "admin@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin}
	if err := s.CreateUser(ctx, admin); err != nil {
		t.Fatal(err)
	}
	ensureHubMembership(ctx, s, admin.ID)
	ensureAdminRoleBinding(t, s, admin.ID)

	rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
		Kind:  "template",
		Scope: "global",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
	}
}

// TestHandleResourcesImport_TemplateAgentConfigValidation verifies unified and
// project template imports (both JSON and NDJSON) with valid and invalid
// sibling templates, with hub.template_config_validation on and off.
func TestHandleResourcesImport_TemplateAgentConfigValidation(t *testing.T) {
	mockTarball := func(t *testing.T, files map[string]string) func() {
		t.Helper()
		old := http.DefaultClient.Transport
		http.DefaultClient.Transport = &mockRoundTripper{
			roundTrip: func(req *http.Request) (*http.Response, error) {
				var buf bytes.Buffer
				gzw := gzip.NewWriter(&buf)
				tw := tar.NewWriter(gzw)
				for name, body := range files {
					if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(body))}); err != nil {
						return nil, err
					}
					if _, err := tw.Write([]byte(body)); err != nil {
						return nil, err
					}
				}
				if err := tw.Close(); err != nil {
					return nil, err
				}
				if err := gzw.Close(); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(buf.Bytes()))}, nil
			},
		}
		return func() { http.DefaultClient.Transport = old }
	}

	mixedFiles := map[string]string{
		"repo-main/templates/valid-tpl/scion-agent.yaml":   "schema_version: \"1\"\ndefault_harness_config: claude\nmax_duration: 2h\n",
		"repo-main/templates/invalid-tpl/scion-agent.yaml": "schema_version: \"1\"\ndefault_harness_config: claude\nmax_duration: \"2 hours\"\n",
	}
	allInvalidFiles := map[string]string{
		"repo-main/templates/bad-only/scion-agent.yaml": "schema_version: \"1\"\nauth-selectedType: none\n",
	}

	setupAdmin := func(t *testing.T, on bool) (*Server, store.Store, *store.User) {
		t.Helper()
		srv, s, _ := testTemplateBootstrapServer(t)
		setTemplateValidationExperiment(t, srv, on)
		admin := &store.User{ID: tid("user-admin-val"), Email: "admin-val@test.com", DisplayName: "Admin", Role: store.UserRoleAdmin}
		require.NoError(t, s.CreateUser(context.Background(), admin))
		ensureHubMembership(context.Background(), s, admin.ID)
		ensureAdminRoleBinding(t, s, admin.ID)
		return srv, s, admin
	}

	t.Run("unified_json_mixed_flag_on", func(t *testing.T) {
		srv, _, admin := setupAdmin(t, true)
		defer mockTarball(t, mixedFiles)()

		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
			Kind:      "template",
			Scope:     "global",
			SourceURL: "https://github.com/acme/repo/tree/main/templates",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ImportResourcesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Equal(t, []string{"valid-tpl"}, resp.Imported)
		require.Len(t, resp.Failed, 1)
		require.Equal(t, "invalid-tpl", resp.Failed[0].Name)
		require.Equal(t, ErrCodeInvalidAgentConfig, resp.Failed[0].Code)
		require.Contains(t, resp.Failed[0].Reason, "max_duration")
	})

	t.Run("unified_ndjson_mixed_flag_on", func(t *testing.T) {
		srv, _, admin := setupAdmin(t, true)
		defer mockTarball(t, mixedFiles)()

		rec := doStreamRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
			Kind:      "template",
			Scope:     "global",
			SourceURL: "https://github.com/acme/repo/tree/main/templates",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var failedEv *ResourceImportEvent
		for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
			var ev ResourceImportEvent
			require.NoError(t, json.Unmarshal([]byte(line), &ev))
			if ev.Type == ImportEventFailed {
				cp := ev
				failedEv = &cp
			}
		}
		require.NotNil(t, failedEv, "expected ImportEventFailed in NDJSON stream")
		require.Equal(t, "invalid-tpl", failedEv.Name)
		require.Equal(t, ErrCodeInvalidAgentConfig, failedEv.Code)
		require.Contains(t, failedEv.Reason, "max_duration")
	})

	t.Run("project_json_all_invalid_flag_on_returns_422", func(t *testing.T) {
		srv, s, admin := setupAdmin(t, true)
		proj := &store.Project{ID: tid("proj-imp-val"), Name: "Imp Val", Slug: "imp-val", OwnerID: admin.ID, CreatedBy: admin.ID}
		require.NoError(t, s.CreateProject(context.Background(), proj))
		defer mockTarball(t, allInvalidFiles)()

		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/projects/"+proj.ID+"/import-templates", ImportTemplatesRequest{
			SourceURL: "https://github.com/acme/repo/tree/main/templates",
		})
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), ErrCodeInvalidAgentConfig)
		require.Contains(t, rec.Body.String(), "auth_selectedType")
	})

	t.Run("unified_json_mixed_flag_off_accepts_and_warns", func(t *testing.T) {
		srv, _, admin := setupAdmin(t, false)
		logs := captureSlogDefault(t)
		defer mockTarball(t, mixedFiles)()

		rec := doRequestAsUser(t, srv, admin, http.MethodPost, "/api/v1/resources/import", ImportResourcesRequest{
			Kind:      "template",
			Scope:     "global",
			SourceURL: "https://github.com/acme/repo/tree/main/templates",
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ImportResourcesResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		require.Len(t, resp.Imported, 2)
		require.Empty(t, resp.Failed)
		require.Contains(t, logs.String(), "agent config failed schema validation")
	})
}
