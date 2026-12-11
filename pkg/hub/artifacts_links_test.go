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
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// TestArtifactsShareLinkOnRoutes: through the real hub, a project member
// creates a share link on its artifact; a request with no credentials at
// all is sent to the view route and served there with the view policy;
// revoking the link ends it; the routes stay closed while the experiment
// or the settings switch is off; the token never appears in the hub's
// request log.
func TestArtifactsShareLinkOnRoutes(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	require.NotEmpty(t, fixedKeyBytes(srv.artifactViewKeys))
	ctx := context.Background()
	p1 := artifactProject(t, s, "share-p1")
	createTestUserWithProjectRole(t, s, tid("share-owner"), "share-owner@test.com", p1.ID, store.ProjectRoleMember)
	createTestUserWithProjectRole(t, s, tid("share-member"), "share-member@test.com", p1.ID, store.ProjectRoleMember)
	owner, err := s.GetUser(ctx, tid("share-owner"))
	require.NoError(t, err)
	member, err := s.GetUser(ctx, tid("share-member"))
	require.NoError(t, err)
	_, agentTok := artifactAgent(t, srv, s, p1.ID, "share-agent", AgentRoleBaseline)

	rec := userArtifactRequest(t, srv, owner, http.MethodPost, "/api/v1/artifacts?name=report.md&scope="+p1.ID, []byte("# Shared report\n"))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	id := decodeArtifactID(t, rec)
	links := "/api/v1/artifacts/" + id + "/links"

	// Only the owner (a user) manages links: a reading member and the
	// project's agent get 403, an agent never mints.
	assert.Equal(t, http.StatusForbidden, userArtifactRequest(t, srv, member, http.MethodPost, links, nil).Code)
	assert.Equal(t, http.StatusForbidden, doRawAgentRequest(t, srv, http.MethodPost, links, nil, agentTok).Code)

	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	rec = userArtifactRequest(t, srv, owner, http.MethodPost, links, []byte(`{"ttlHours": 2}`))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created artifacts.CreateLinkResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	token := strings.TrimPrefix(created.URL, artifacts.RouteShared)
	require.Len(t, token, 43)
	assert.WithinDuration(t, time.Now().Add(2*time.Hour), created.Link.ExpiresAt, time.Minute)

	shared := anonymous(srv, http.MethodGet, created.URL)
	require.Equal(t, http.StatusSeeOther, shared.Code, shared.Body.String())
	assert.Equal(t, "no-referrer", shared.Header().Get("Referrer-Policy"))
	loc := shared.Header().Get("Location")
	require.True(t, strings.HasPrefix(loc, artifacts.RouteView), loc)
	view := anonymous(srv, http.MethodGet, loc)
	require.Equal(t, http.StatusOK, view.Code, view.Body.String())
	assert.Equal(t, "text/html; charset=utf-8", view.Header().Get("Content-Type"))
	assert.Contains(t, view.Body.String(), `<h1 id="shared-report">Shared report</h1>`)
	csp := view.Header().Get("Content-Security-Policy")
	assert.Contains(t, csp, "sandbox allow-scripts;")
	assert.NotContains(t, csp, "allow-same-origin")
	assert.Contains(t, csp, "default-src 'none'")
	assert.Contains(t, csp, "connect-src 'none'")
	assert.Contains(t, csp, "script-src 'nonce-")

	rawView := anonymous(srv, http.MethodGet, loc+"?raw=1")
	require.Equal(t, http.StatusOK, rawView.Code, rawView.Body.String())
	assert.Equal(t, "# Shared report\n", rawView.Body.String())

	// An unknown token answers like a revoked one, below.
	unknown := anonymous(srv, http.MethodGet, artifacts.RouteShared+strings.Repeat("A", 43))
	assert.Equal(t, http.StatusNotFound, unknown.Code)
	// Only reads pass without credentials, and only on the unescaped route.
	assert.Equal(t, http.StatusUnauthorized, anonymous(srv, http.MethodPost, created.URL).Code)
	assert.Equal(t, http.StatusUnauthorized, anonymous(srv, http.MethodGet, strings.Replace(created.URL, "/shared/", "/shared%2F", 1)).Code)
	assert.Equal(t, http.StatusUnauthorized, anonymous(srv, http.MethodGet, links).Code)

	assert.NotContains(t, logs.String(), token, "the share token reached the hub log")
	assert.Contains(t, logs.String(), logging.RedactedArtifactPath)

	// The list shows the link without its token.
	rec = userArtifactRequest(t, srv, owner, http.MethodGet, links, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), token)
	assert.Contains(t, rec.Body.String(), created.Link.ID)

	// Revoking ends the link and the view it opened.
	rec = userArtifactRequest(t, srv, owner, http.MethodDelete, links+"/"+created.Link.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	revoked := anonymous(srv, http.MethodGet, created.URL)
	assert.Equal(t, http.StatusNotFound, revoked.Code)
	assert.Equal(t, unknown.Body.String(), revoked.Body.String())
	assert.Equal(t, http.StatusNotFound, anonymous(srv, http.MethodGet, loc).Code)

	// Settings off, then experiment off: 404 before anything else.
	rec = userArtifactRequest(t, srv, owner, http.MethodPost, links, nil)
	require.Equal(t, http.StatusCreated, rec.Code)
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	srv.SetOperationalSettings(artifactsOps(t, `{"enabled":false}`))
	assert.Equal(t, http.StatusNotFound, anonymous(srv, http.MethodGet, created.URL).Code, "settings off")
	srv.SetOperationalSettings(artifactsOps(t, ""))
	setServerExperimentDefault(t, srv, experiments.Artifacts, false)
	assert.Equal(t, http.StatusNotFound, anonymous(srv, http.MethodGet, created.URL).Code, "experiment off")
}

// TestArtifactsShareLinkTTLFromSettings: the settings section's link
// lifetimes reach the service.
func TestArtifactsShareLinkTTLFromSettings(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	srv.SetOperationalSettings(artifactsOps(t, `{"link_default_ttl_hours": 3, "link_max_ttl_hours": 4}`))
	ctx := context.Background()
	p1 := artifactProject(t, s, "share-ttl")
	createTestUserWithProjectRole(t, s, tid("share-ttl-owner"), "share-ttl-owner@test.com", p1.ID, store.ProjectRoleMember)
	owner, err := s.GetUser(ctx, tid("share-ttl-owner"))
	require.NoError(t, err)
	rec := userArtifactRequest(t, srv, owner, http.MethodPost, "/api/v1/artifacts?name=r.md&scope="+p1.ID, []byte("r"))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	links := "/api/v1/artifacts/" + decodeArtifactID(t, rec) + "/links"

	rec = userArtifactRequest(t, srv, owner, http.MethodPost, links, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created artifacts.CreateLinkResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	assert.WithinDuration(t, time.Now().Add(3*time.Hour), created.Link.ExpiresAt, time.Minute)
	assert.Equal(t, http.StatusBadRequest, userArtifactRequest(t, srv, owner, http.MethodPost, links, []byte(`{"ttlHours": 5}`)).Code)
}

// TestIsArtifactSharedRequest: the share-link pass admits the same shapes
// as the view pass, under its own route.
func TestIsArtifactSharedRequest(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		want           bool
	}{
		{http.MethodGet, "/api/v1/artifacts/shared/tok", true},
		{http.MethodHead, "/api/v1/artifacts/shared/tok", true},
		{http.MethodGet, "/api/v1/artifacts/shared/tok/files/a.png", true},
		{http.MethodPost, "/api/v1/artifacts/shared/tok", false},
		{http.MethodDelete, "/api/v1/artifacts/shared/tok", false},
		{http.MethodGet, "/api/v1/artifacts/shared/", false},
		{http.MethodGet, "/api/v1/artifacts/shared/tok/../../x", false},
		{http.MethodGet, "/api/v1/artifacts/shared%2Ftok", false},
		{http.MethodGet, "/api/v1/artifacts/shared/t%6Fk", false},
		{http.MethodGet, "/api/v1/artifacts/shared/tok/files/a%2Fb", false},
		{http.MethodGet, "/api/v1/artifacts/view/cap/index.html", false},
		{http.MethodGet, "/api/v1/artifacts/abc", false},
	} {
		r := httptest.NewRequest(tc.method, tc.target, nil)
		assert.Equal(t, tc.want, isArtifactSharedRequest(r), "%s %s", tc.method, tc.target)
	}
}

// TestCredentialPathsAreNotTraced: artifact requests, in any spelling,
// are left out of tracing; others are traced.
func TestCredentialPathsAreNotTraced(t *testing.T) {
	for target, want := range map[string]bool{
		"/api/v1/artifacts/shared/tok":                           false,
		"/api/v1/artifacts/%73hared/tok":                         false,
		"/api/v1/artifacts/view/cap/index.html":                  false,
		"/api/v1/artifacts/a%2Fb/../shared/tok":                  false,
		"/api/v1/artifacts/%2e%2e/../shared/tok":                 false,
		"/api/v1/artifacts/00000000-0000-4000-8000-000000000001": false,
		"/api/v1/agents":                                         true,
	} {
		assert.Equal(t, want, traceableRequest(httptest.NewRequest(http.MethodGet, target, nil)), target)
	}
}

// TestHubHandlerDoesNotTraceCredentialPaths: the hub's handler records a
// span for an ordinary request and none for a share-link or view request.
func TestHubHandlerDoesNotTraceCredentialPaths(t *testing.T) {
	rec := tracetest.NewSpanRecorder()
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(old) })
	srv, _ := testServer(t)
	h := srv.Handler()
	for _, target := range []string{"/api/v1/artifacts/shared/" + strings.Repeat("A", 43), "/api/v1/artifacts/view/cap/index.html"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
	}
	assert.Empty(t, rec.Ended(), "credential paths were traced")
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/agents", nil))
	assert.Len(t, rec.Ended(), 1, "an ordinary request is traced")
}

// TestShareLinkClientKey: IPv6 clients are keyed on their /64 prefix,
// IPv4 clients on their address, both read through trusted proxies only.
func TestShareLinkClientKey(t *testing.T) {
	trusted := parseTrustedProxies([]string{"10.0.0.0/8"})
	for _, tc := range []struct{ remote, xff, want string }{
		{"203.0.113.7:1000", "", "203.0.113.7"},
		{"[2001:db8:1:2:aaaa::1]:1000", "", "2001:db8:1:2::/64"},
		{"[2001:db8:1:2:bbbb::9]:1000", "", "2001:db8:1:2::/64"},
		{"[2001:db8:1:3::1]:1000", "", "2001:db8:1:3::/64"},
		{"10.1.2.3:1000", "2001:db8:5:6:7::8", "2001:db8:5:6::/64"},
		{"10.1.2.3:1000", "198.51.100.4", "198.51.100.4"},
		{"203.0.113.7:1000", "198.51.100.4", "203.0.113.7"}, // untrusted peer: header ignored
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/artifacts/shared/x", nil)
		r.RemoteAddr = tc.remote
		if tc.xff != "" {
			r.Header.Set("X-Forwarded-For", tc.xff)
		}
		assert.Equal(t, tc.want, shareLinkClientKey(r, trusted), "%s xff=%q", tc.remote, tc.xff)
	}
}

// TestArtifactsShareLinkClientsBehindProxy: through the real hub, behind a
// trusted proxy, distinct forwarded clients are charged to separate
// buckets, and addresses in one IPv6 /64 to the same one.
func TestArtifactsShareLinkClientsBehindProxy(t *testing.T) {
	s, err := newTestStore(t, ":memory:")
	require.NoError(t, err)
	cfg := testServerConfig()
	cfg.TrustedProxies = []string{"192.0.2.0/24"} // httptest's RemoteAddr
	srv, _ := testServerWithStoreConfig(t, s, cfg)
	enableArtifactsForTest(t, srv)
	h := srv.Handler()
	get := func(xff string) int {
		r := httptest.NewRequest(http.MethodGet, artifacts.RouteShared+strings.Repeat("A", 43), nil)
		r.Header.Set("X-Forwarded-For", xff)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	for i := range artifacts.SharedClientBurst {
		require.Equal(t, http.StatusNotFound, get("2001:db8:7:7::"+strconv.Itoa(i+1)), "request %d", i)
	}
	assert.Equal(t, http.StatusTooManyRequests, get("2001:db8:7:7::ffff"), "same /64, budget spent")
	assert.Equal(t, http.StatusNotFound, get("2001:db8:7:8::1"), "another /64")
	assert.Equal(t, http.StatusNotFound, get("198.51.100.9"), "another IPv4 client")
}

// TestCredentialPathWithEscapedSlashNotLogged: a request whose escaped and
// decoded paths clean to different places keeps its token out of the
// hub's request log.
func TestCredentialPathWithEscapedSlashNotLogged(t *testing.T) {
	srv, _ := testServer(t)
	enableArtifactsForTest(t, srv)
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	token := strings.Repeat("B", 43)
	for _, target := range []string{"/api/v1/artifacts/a%2Fb/../shared/" + token, "/api/v1/artifacts/a%2Fb/../view/" + token + "/x",
		"/api/v1/artifacts/%2e%2e/../shared/" + token, "/api/v1/artifacts/.%2e/../shared/" + token, "/api/v1/%61rtifacts/shared/" + token} {
		srv.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
	}
	require.NotEmpty(t, logs.String())
	assert.NotContains(t, logs.String(), token)
}

// TestAgentTokenShareLinkRequestNotLogged: an agent that sends its token
// with a share-link or view read goes through agent-token authentication,
// whose run-scope check logs the request; the credential in the path never
// reaches that log.
func TestAgentTokenShareLinkRequestNotLogged(t *testing.T) {
	srv, s, _, project := setupCredentialTestServer(t)
	agent := runScopeAgent(t, s, project.ID, "share-log", "run-current")
	tok := signRunToken(t, srv, s, agent, "run-old", recordRun("run-old"))
	var logs bytes.Buffer
	srv.authConfig.AgentRunScope = newAgentRunScopeChecker(AgentRunScope{mode: agentRunScopeObserve}, s,
		slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	token := strings.Repeat("C", 43)
	for _, target := range []string{artifacts.RouteShared + token, artifacts.RouteView + token + "/index.html"} {
		agentRequest(t, srv.Handler(), http.MethodGet, target, tok, "")
	}
	require.Contains(t, logs.String(), "agent_token_run_superseded", "the run-scope check did not log the request")
	assert.NotContains(t, logs.String(), token)
	assert.Contains(t, logs.String(), logging.RedactedArtifactPath)
}

// TestArtifactsShareLinkAfterProjectDeletion: deleting an artifact's home
// project keeps the artifact and does not revoke its share links. A link
// created before the deletion still opens the current version without
// credentials, and the owner can still list and revoke the links and set
// the artifact's expiry; a revoked link then answers 404.
func TestArtifactsShareLinkAfterProjectDeletion(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	ctx := context.Background()
	p := artifactProject(t, s, "share-deleted-p")
	createTestUserWithProjectRole(t, s, tid("share-deleted-owner"), "share-deleted-owner@test.com", p.ID, store.ProjectRoleMember)
	owner, err := s.GetUser(ctx, tid("share-deleted-owner"))
	require.NoError(t, err)

	rec := userArtifactRequest(t, srv, owner, http.MethodPost, "/api/v1/artifacts?name=r.md&scope="+p.ID, []byte("# Kept\n"))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	id := decodeArtifactID(t, rec)
	links := "/api/v1/artifacts/" + id + "/links"
	rec = userArtifactRequest(t, srv, owner, http.MethodPost, links, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created artifacts.CreateLinkResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))

	require.NoError(t, s.DeleteProject(ctx, p.ID))

	// The link still opens the artifact's current version.
	shared := anonymous(srv, http.MethodGet, created.URL)
	require.Equal(t, http.StatusSeeOther, shared.Code, shared.Body.String())
	view := anonymous(srv, http.MethodGet, shared.Header().Get("Location"))
	require.Equal(t, http.StatusOK, view.Code, view.Body.String())
	assert.Equal(t, "text/html; charset=utf-8", view.Header().Get("Content-Type"))
	assert.Contains(t, view.Body.String(), `<h1 id="kept">Kept</h1>`)

	// The owner still sees and manages the links and the expiry.
	rec = userArtifactRequest(t, srv, owner, http.MethodGet, links, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), created.Link.ID)
	expires := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	rec = userArtifactRequest(t, srv, owner, http.MethodPatch, "/api/v1/artifacts/"+id, []byte(`{"expiresAt":"`+expires+`"}`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = userArtifactRequest(t, srv, owner, http.MethodDelete, links+"/"+created.Link.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Equal(t, http.StatusNotFound, anonymous(srv, http.MethodGet, created.URL).Code)
}
