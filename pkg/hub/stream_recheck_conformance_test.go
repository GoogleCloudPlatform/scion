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
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// streamRecheckMode names how a long-lived stream re-checks the credential
// that opened it.
type streamRecheckMode string

const (
	// streamRecheckToken: the stream re-checks a user access token
	// (streamTokenRecheck for SSE, ptyTokenCredentialCheck for PTY).
	streamRecheckToken streamRecheckMode = "token"
	// streamRecheckEvery: the stream re-checks every admitted credential on
	// each tick, backed by a per-entry behavioral verifier in
	// streamRecheckEveryVerifiers.
	streamRecheckEvery streamRecheckMode = "every"
)

// streamRecheckOperations lists every catalog operation that admits a
// token on an SSE or WebSocket entry point, with the re-check its streams
// run. The agent operations cover both PTY paths (broker and agent), which
// share the one WebSocket entry point.
var streamRecheckOperations = map[authzop.OperationID]streamRecheckMode{
	"agent.logs.read":                 streamRecheckToken,
	"agent.messages.read":             streamRecheckToken,
	"project.messagelogs.read":        streamRecheckToken,
	"agent.attach":                    streamRecheckToken,
	"hub.diagnostics.read":            streamRecheckEvery,
	"inbox.messages.stream":           streamRecheckToken,
	"artifact.htmldiscussion.changes": streamRecheckEvery,
	"artifact.changes":                streamRecheckEvery,
}

// streamRecheckExemptCredentials lists the catalog credential kinds a
// token-re-checked stream admits without the token re-check, each with
// the rule that applies to it instead.
var streamRecheckExemptCredentials = map[authzop.CredentialKind]string{
	authzop.CredentialSessionJWT: "a session is not re-checked on a stream: it is decided when the stream opens, and its own expiry and revocation end the session",
	authzop.CredentialAgentJWT:   "an agent credential is bound to its running agent and project and is not a user access token; an agent caller is decided when the stream opens",
}

// streamRecheckExemptPerOperation names credential kinds exempt from the
// token re-check on one operation only.
var streamRecheckExemptPerOperation = map[authzop.OperationID]map[authzop.CredentialKind]string{
	"agent.attach": {
		authzop.CredentialDelegatedAgent: "an agent delegated credential is authorized at the PTY handshake and at reconnect only; an established session outlives the credential's expiry and revocation by design (.design/agent-delegation.md §16.6)",
	},
}

// streamRecheckEveryVerifiers maps each streamRecheckEvery operation to a
// behavioral/wiring check proving that the live stream handler re-checks every
// admitted credential kind on each tick.
var streamRecheckEveryVerifiers = map[authzop.OperationID]func(*testing.T){
	"hub.diagnostics.read":            verifyHubDiagnosticsReadStreamRecheck,
	"artifact.htmldiscussion.changes": verifyArtifactHTMLDiscussionChangesStreamRecheck,
	"artifact.changes":                verifyArtifactChangesStreamRecheck,
}

// streamRecheckViolations returns, for each operation in ops, every
// problem with its streams' credential coverage: an operation that admits
// a token on an SSE or WebSocket entry point but is not in modes, a
// streamRecheckEvery operation without a registered per-entry behavioral
// verifier, and, for a token-re-checked operation, an admitted credential kind
// that is neither the token kind nor exempt, globally (exempt) or for that
// operation (perOp).
func streamRecheckViolations(specs []authzop.OperationSpec, modes map[authzop.OperationID]streamRecheckMode, everyVerifiers map[authzop.OperationID]func(*testing.T), exempt map[authzop.CredentialKind]string, perOp map[authzop.OperationID]map[authzop.CredentialKind]string) []string {
	var problems []string
	for _, spec := range specs {
		streaming := false
		for _, ep := range spec.EntryPoints {
			if ep.Kind == authzop.EntryPointSSE || ep.Kind == authzop.EntryPointWebSocket {
				streaming = true
				break
			}
		}
		if !streaming || !spec.Bearer.Kind.AdmitsToken() {
			continue
		}
		mode, ok := modes[spec.ID]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: admits a token on a stream entry point and names no re-check", spec.ID))
			continue
		}
		switch mode {
		case streamRecheckEvery:
			if everyVerifiers[spec.ID] == nil {
				problems = append(problems, fmt.Sprintf("%s: declares %s re-check without a per-entry behavioral verifier", spec.ID, streamRecheckEvery))
			}
			continue
		case streamRecheckToken:
			// Checked below against exempt / perOp.
		default:
			problems = append(problems, fmt.Sprintf("%s: unknown stream re-check mode %q", spec.ID, mode))
			continue
		}
		for _, ck := range spec.Credentials {
			if ck == authzop.CredentialScopedUAT {
				continue
			}
			if exempt[ck] == "" && perOp[spec.ID][ck] == "" {
				problems = append(problems, fmt.Sprintf("%s: admits credential %s, which the token re-check does not cover and no exemption names", spec.ID, ck))
			}
		}
	}
	sort.Strings(problems)
	return problems
}

// TestStreamRecheck_CoversEveryAdmittedCredentialKind requires every
// catalog operation that admits a token on an SSE or WebSocket entry point
// to name the re-check its streams run, and every credential kind a
// token-re-checked operation admits to be the user access token kind or an
// exempt kind with a stated rule. It also requires the re-check helpers to
// select exactly the user access token kind, and the rule to reject an
// unclassified stream operation and an uncovered credential kind.
func TestStreamRecheck_CoversEveryAdmittedCredentialKind(t *testing.T) {
	assert.Empty(t, streamRecheckViolations(authzop.Catalog, streamRecheckOperations, streamRecheckEveryVerifiers, streamRecheckExemptCredentials, streamRecheckExemptPerOperation))

	byID := map[authzop.OperationID]authzop.OperationSpec{}
	for _, spec := range authzop.Catalog {
		byID[spec.ID] = spec
	}
	for id, verify := range streamRecheckEveryVerifiers {
		assert.Equal(t, streamRecheckEvery, streamRecheckOperations[id], "%s verifier matches a streamRecheckEvery operation", id)
		assert.NotNil(t, verify, "%s verifier is non-nil", id)
	}
	var everyIDs []authzop.OperationID
	for id, mode := range streamRecheckOperations {
		spec, ok := byID[id]
		require.True(t, ok, "%s is a catalog operation", id)
		assert.True(t, spec.Bearer.Kind.AdmitsToken(), "%s admits a token", id)
		assert.Contains(t, spec.Credentials, authzop.CredentialScopedUAT, "%s lists the user access token credential", id)
		streaming := false
		for _, ep := range spec.EntryPoints {
			if ep.Kind == authzop.EntryPointSSE || ep.Kind == authzop.EntryPointWebSocket {
				streaming = true
			}
		}
		assert.True(t, streaming, "%s has a stream entry point", id)
		if mode == streamRecheckEvery {
			everyIDs = append(everyIDs, id)
		}
	}
	sort.Slice(everyIDs, func(i, j int) bool { return everyIDs[i] < everyIDs[j] })
	for _, id := range everyIDs {
		verify := streamRecheckEveryVerifiers[id]
		require.NotNil(t, verify, "%s has a per-entry verifier", id)
		t.Run("every/"+string(id), verify)
	}
	for ck, reason := range streamRecheckExemptCredentials {
		assert.NotEqual(t, authzop.CredentialScopedUAT, ck, "the token kind is re-checked, never exempt")
		assert.NotEmpty(t, reason, "exemption %s states its rule", ck)
	}
	for id, kinds := range streamRecheckExemptPerOperation {
		spec, ok := byID[id]
		require.True(t, ok, "%s is a catalog operation", id)
		_, recheck := streamRecheckOperations[id]
		assert.True(t, recheck, "%s names its re-check", id)
		for ck, reason := range kinds {
			assert.NotEqual(t, authzop.CredentialScopedUAT, ck, "the token kind is re-checked, never exempt")
			assert.NotEmpty(t, reason, "exemption %s on %s states its rule", ck, id)
			assert.Contains(t, spec.Credentials, ck, "%s admits the exempt credential %s", id, ck)
		}
	}

	// The helpers select the user access token kind and nothing else.
	user := NewAuthenticatedUser(tid("recheck-kinds"), "kinds@test.com", "Kinds", store.UserRoleMember, "web")
	agent := &store.Agent{ID: tid("recheck-kinds-agent"), ProjectID: tid("recheck-kinds-project")}
	srv := &Server{}
	with := func(kind CredentialKind) context.Context {
		return contextWithCredentialContext(contextWithIdentity(context.Background(), user), CredentialContext{Kind: kind, ID: "tok"})
	}
	token := with(CredentialKindUAT)
	ch, stop := streamTokenRecheck(token)
	assert.NotNil(t, ch, "a token stream is re-checked")
	stop()
	assert.NotNil(t, srv.ptyTokenCredentialCheck(token, agent), "a token PTY session is re-checked")
	for _, kind := range []CredentialKind{
		CredentialKindInteractive, CredentialKindAgentJWT, CredentialKindFederation, CredentialKindBroker,
		CredentialKindDev, CredentialKindDelegatedAgent, CredentialKindSCIM, CredentialKindHubDelivery,
	} {
		ctx := with(kind)
		ch, stop := streamTokenRecheck(ctx)
		assert.Nil(t, ch, "%s: no token re-check", kind)
		stop()
		assert.Nil(t, srv.ptyTokenCredentialCheck(ctx, agent), "%s: no token re-check", kind)
	}

	// The rule rejects an unclassified stream operation and an uncovered
	// credential kind.
	unclassified := authzop.OperationSpec{
		ID:          "proof.stream.unclassified",
		EntryPoints: []authzop.EntryPoint{{Kind: authzop.EntryPointSSE, Pattern: "/proof/stream", Method: "GET"}},
		Credentials: []authzop.CredentialKind{authzop.CredentialScopedUAT},
		Bearer:      authzop.AdmitOn(authzop.BearerTargetAgentRecord, authzop.BearerBoundaryProject),
	}
	assert.Len(t, streamRecheckViolations([]authzop.OperationSpec{unclassified}, streamRecheckOperations, streamRecheckEveryVerifiers, streamRecheckExemptCredentials, streamRecheckExemptPerOperation), 1)
	uncovered := unclassified
	uncovered.ID = "agent.logs.read"
	uncovered.Credentials = []authzop.CredentialKind{authzop.CredentialScopedUAT, authzop.CredentialDelegatedAgent}
	assert.Len(t, streamRecheckViolations([]authzop.OperationSpec{uncovered}, streamRecheckOperations, streamRecheckEveryVerifiers, streamRecheckExemptCredentials, streamRecheckExemptPerOperation), 1)
	selfAdmitted := unclassified
	selfAdmitted.ID = "proof.stream.self"
	selfAdmitted.Bearer = authzop.BearerDisposition{Kind: authzop.BearerAdmitSelf}
	assert.Len(t, streamRecheckViolations([]authzop.OperationSpec{selfAdmitted}, streamRecheckOperations, streamRecheckEveryVerifiers, streamRecheckExemptCredentials, streamRecheckExemptPerOperation), 1,
		"an admit_self stream operation also names its re-check")
	unverifiedEvery := unclassified
	unverifiedEvery.ID = "proof.stream.every_unverified"
	everyModes := map[authzop.OperationID]streamRecheckMode{unverifiedEvery.ID: streamRecheckEvery}
	assert.Len(t, streamRecheckViolations([]authzop.OperationSpec{unverifiedEvery}, everyModes, map[authzop.OperationID]func(*testing.T){}, streamRecheckExemptCredentials, streamRecheckExemptPerOperation), 1,
		"a streamRecheckEvery operation without a per-entry verifier is rejected")
}

type recheckBlockingLogQuerier struct{ fakeLogQuerier }

func (b *recheckBlockingLogQuerier) Tail(ctx context.Context, _ LogQueryOptions) (<-chan CloudLogEntry, func(), error) {
	return make(chan CloudLogEntry), func() {}, nil
}

// verifyHubDiagnosticsReadStreamRecheck verifies that hub.diagnostics.read's
// live SSE stream re-checks both admitted credential kinds (scoped UAT and
// session JWT) on each tick and terminates with streamCredentialEndedEvent
// once authorization ends.
func verifyHubDiagnosticsReadStreamRecheck(t *testing.T) {
	prev := streamCredentialRecheckInterval
	streamCredentialRecheckInterval = 15 * time.Millisecond
	t.Cleanup(func() { streamCredentialRecheckInterval = prev })

	srv, s := testServer(t)
	srv.logQueryService = &recheckBlockingLogQuerier{}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	ctx := context.Background()
	const streamPath = "/api/v1/admin/diagnostics/logs/stream"

	t.Run("scoped_uat_revoked", func(t *testing.T) {
		userID := tid("recheck-diag-uat")
		createTestUserWithRole(t, s, userID, userID+"@test.com", "member", store.SystemRoleSuperAdmin)
		ensureHubMembership(ctx, s, userID)
		key, tok, err := srv.uatService.CreateTokenWithParams(rs4MintContext(userID), CreateTokenParams{
			UserID:   userID,
			Name:     "recheck-" + tid("diag-uat"),
			Boundary: hubBoundary(),
			Scopes:   []string{"hub_diagnostics:read"},
		})
		require.NoError(t, err)

		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(sctx, http.MethodGet, ts.URL+streamPath, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		require.NoError(t, srv.uatService.RevokeToken(rs4MintContext(userID), userID, tok.ID))
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, sctx.Err(), "diagnostics UAT stream should close before timeout")
		assert.Contains(t, string(body), streamCredentialEndedEvent)
	})

	t.Run("session_jwt_role_removed", func(t *testing.T) {
		userID := tid("recheck-diag-sess")
		createTestUserWithRole(t, s, userID, userID+"@test.com", "member", store.SystemRoleSuperAdmin)
		ensureHubMembership(ctx, s, userID)
		u, err := s.GetUser(ctx, userID)
		require.NoError(t, err)
		sessionTok, _, _, err := srv.userTokenService.GenerateTokenPair(u.ID, u.Email, u.DisplayName, u.Role, ClientTypeWeb)
		require.NoError(t, err)

		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(sctx, http.MethodGet, ts.URL+streamPath, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+sessionTok)
		resp, err := ts.Client().Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		bindings, err := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
		require.NoError(t, err)
		require.NotEmpty(t, bindings)
		for _, b := range bindings {
			require.NoError(t, s.DeleteRoleBinding(ctx, b.ID))
		}
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, sctx.Err(), "diagnostics session stream should close before timeout")
		assert.Contains(t, string(body), streamCredentialEndedEvent)
	})
}

// verifyArtifactHTMLDiscussionChangesStreamRecheck verifies that
// artifact.htmldiscussion.changes wires SetHTMLChangesHandler with live
// reauthorization for all three admitted credential kinds (scoped UAT,
// session JWT, and agent JWT) and closes with a revoked event when
// authorization ends.
func verifyArtifactHTMLDiscussionChangesStreamRecheck(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.ArtifactsHTMLReviews {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.True(t, srv.experimentEnabled(experiments.ArtifactsHTMLReviews))

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "recheck-html-stream.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(context.Background()))
	srv.SetArtifactStore(artStore)

	srv.mu.RLock()
	coord := srv.artifactHTMLCoord
	srv.mu.RUnlock()
	require.NotNil(t, coord, "artifactsHandler must wire artifactHTMLCoord")
	coord.SetIntervals(20*time.Millisecond, 20*time.Millisecond)

	ctx := context.Background()
	proj := artifactProject(t, s, "recheck-html-proj")
	_, ownerTok := artifactAgent(t, srv, s, proj.ID, "recheck-html-owner", AgentRoleBaseline)

	const htmlBody = `<html><body><section data-review-id="hero">Hero</section></body></html>`
	htmlSum := sha256.Sum256([]byte(htmlBody))
	manifestBytes, err := json.Marshal(artifacts.CreateVersionRequest{
		Key:   "recheck-html-demo",
		Entry: "index.html",
		Files: []artifacts.ManifestFile{{
			Path:   "index.html",
			Size:   int64(len(htmlBody)),
			SHA256: hex.EncodeToString(htmlSum[:]),
		}},
	})
	require.NoError(t, err)
	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts", manifestBytes, ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pend artifacts.PendingVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pend))
	artID := pend.Artifact.ID
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/index.html", []byte(htmlBody), ownerTok).Code)
	require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions/1/finalize", nil, ownerTok).Code)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	openStream := func(t *testing.T, reqCtx context.Context, bearer string) *http.Response {
		t.Helper()
		req, rErr := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/v1/artifacts/"+artID+"/html-discussion/changes?after=0", nil)
		require.NoError(t, rErr)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, dErr := ts.Client().Do(req)
		require.NoError(t, dErr)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return resp
	}
	readUntilEvent := func(sc *bufio.Scanner, want string) string {
		for sc.Scan() {
			line := sc.Text()
			if strings.TrimSpace(line) == "event: "+want {
				return line
			}
		}
		return ""
	}

	t.Run("scoped_uat_revoked", func(t *testing.T) {
		userID := tid("recheck-html-uat")
		createTestUserWithProjectRole(t, s, userID, userID+"@test.com", proj.ID, store.ProjectRoleMember)
		bearer, tok, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(userID), CreateTokenParams{
			UserID:   userID,
			Name:     "recheck-" + tid("html-uat"),
			Boundary: projectBoundary(proj.ID),
			Scopes:   []string{"artifact:read"},
		})
		require.NoError(t, mErr)

		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp := openStream(t, sctx, bearer)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)

		require.NotEmpty(t, readUntilEvent(sc, "init"))
		require.NoError(t, s.RevokeUserAccessToken(ctx, tok.ID))
		require.NotEmpty(t, readUntilEvent(sc, "revoked"))
		for sc.Scan() {
		}
		require.NoError(t, sctx.Err())
	})

	t.Run("session_jwt_role_removed", func(t *testing.T) {
		userID := tid("recheck-html-sess")
		createTestUserWithProjectRole(t, s, userID, userID+"@test.com", proj.ID, store.ProjectRoleMember)
		u, gErr := s.GetUser(ctx, userID)
		require.NoError(t, gErr)
		sessionTok, _, _, tErr := srv.userTokenService.GenerateTokenPair(u.ID, u.Email, u.DisplayName, u.Role, ClientTypeWeb)
		require.NoError(t, tErr)

		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp := openStream(t, sctx, sessionTok)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)

		require.NotEmpty(t, readUntilEvent(sc, "init"))
		bindings, bErr := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
		require.NoError(t, bErr)
		require.NotEmpty(t, bindings)
		for _, b := range bindings {
			require.NoError(t, s.DeleteRoleBinding(ctx, b.ID))
		}
		require.NotEmpty(t, readUntilEvent(sc, "revoked"))
		for sc.Scan() {
		}
		require.NoError(t, sctx.Err())
	})

	t.Run("agent_jwt_artifact_deleted", func(t *testing.T) {
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp := openStream(t, sctx, ownerTok)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)

		require.NotEmpty(t, readUntilEvent(sc, "init"))
		_, delErr := artStore.DeleteArtifact(ctx, artID, artifacts.DeleteOptions{
			Actor: &artifacts.Actor{Kind: "user", Ref: "recheck-test", Authority: "project_admin"},
			Now:   time.Now().UTC(),
		})
		require.NoError(t, delErr)
		require.NotEmpty(t, readUntilEvent(sc, "revoked"))
		for sc.Scan() {
		}
		require.NoError(t, sctx.Err())
	})
}

// verifyArtifactChangesStreamRecheck verifies that artifact.changes wires
// SetArtifactChangesHandler with live reauthorization for all three admitted
// credential kinds (scoped UAT, session JWT, and agent JWT) and closes with a
// revoked event when authorization ends.
func verifyArtifactChangesStreamRecheck(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)
	var active []experiments.Experiment
	for _, e := range srv.experimentRegistry().All() {
		if e.Name == experiments.ArtifactsLiveRefresh {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, nil)
	require.NoError(t, err)
	srv.experiments = reg
	require.True(t, srv.experimentEnabled(experiments.ArtifactsLiveRefresh))

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "recheck-changes-stream.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(context.Background()))
	srv.SetArtifactStore(artStore)

	srv.mu.RLock()
	coord := srv.artifactHTMLCoord
	srv.mu.RUnlock()
	require.NotNil(t, coord, "artifactsHandler must wire shared SSE hub")
	coord.SetIntervals(20*time.Millisecond, 20*time.Millisecond)

	ctx := context.Background()
	proj := artifactProject(t, s, "recheck-changes-proj")
	_, ownerTok := artifactAgent(t, srv, s, proj.ID, "recheck-changes-owner", AgentRoleBaseline)

	const mdBody = "# Live Refresh Demo\n"
	mdSum := sha256.Sum256([]byte(mdBody))
	manifestBytes, err := json.Marshal(artifacts.CreateVersionRequest{
		Key:   "recheck-changes-demo",
		Entry: "README.md",
		Files: []artifacts.ManifestFile{{
			Path:   "README.md",
			Size:   int64(len(mdBody)),
			SHA256: hex.EncodeToString(mdSum[:]),
		}},
	})
	require.NoError(t, err)
	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts", manifestBytes, ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pend artifacts.PendingVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pend))
	artID := pend.Artifact.ID
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/README.md", []byte(mdBody), ownerTok).Code)
	require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions/1/finalize", nil, ownerTok).Code)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	openStream := func(t *testing.T, reqCtx context.Context, bearer string) *http.Response {
		t.Helper()
		req, rErr := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/v1/artifacts/"+artID+"/changes?afterSeq=1", nil)
		require.NoError(t, rErr)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, dErr := ts.Client().Do(req)
		require.NoError(t, dErr)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return resp
	}
	readUntilEvent := func(sc *bufio.Scanner, want string) string {
		for sc.Scan() {
			line := sc.Text()
			if strings.TrimSpace(line) == "event: "+want {
				return line
			}
		}
		return ""
	}

	t.Run("scoped_uat_revoked", func(t *testing.T) {
		userID := tid("recheck-chg-uat")
		createTestUserWithProjectRole(t, s, userID, userID+"@test.com", proj.ID, store.ProjectRoleMember)
		bearer, tok, mErr := srv.uatService.CreateTokenWithParams(rs4MintContext(userID), CreateTokenParams{
			UserID:   userID,
			Name:     "recheck-" + tid("chg-uat"),
			Boundary: projectBoundary(proj.ID),
			Scopes:   []string{"artifact:read"},
		})
		require.NoError(t, mErr)

		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp := openStream(t, sctx, bearer)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)

		require.NotEmpty(t, readUntilEvent(sc, "init"))
		require.NoError(t, s.RevokeUserAccessToken(ctx, tok.ID))
		require.NotEmpty(t, readUntilEvent(sc, "revoked"))
		for sc.Scan() {
		}
		require.NoError(t, sctx.Err())
	})

	t.Run("session_jwt_role_removed", func(t *testing.T) {
		userID := tid("recheck-chg-sess")
		createTestUserWithProjectRole(t, s, userID, userID+"@test.com", proj.ID, store.ProjectRoleMember)
		u, gErr := s.GetUser(ctx, userID)
		require.NoError(t, gErr)
		sessionTok, _, _, tErr := srv.userTokenService.GenerateTokenPair(u.ID, u.Email, u.DisplayName, u.Role, ClientTypeWeb)
		require.NoError(t, tErr)

		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp := openStream(t, sctx, sessionTok)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)

		require.NotEmpty(t, readUntilEvent(sc, "init"))
		bindings, bErr := s.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
		require.NoError(t, bErr)
		require.NotEmpty(t, bindings)
		for _, b := range bindings {
			require.NoError(t, s.DeleteRoleBinding(ctx, b.ID))
		}
		require.NotEmpty(t, readUntilEvent(sc, "revoked"))
		for sc.Scan() {
		}
		require.NoError(t, sctx.Err())
	})

	t.Run("agent_jwt_artifact_deleted", func(t *testing.T) {
		sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		resp := openStream(t, sctx, ownerTok)
		defer func() { _ = resp.Body.Close() }()
		sc := bufio.NewScanner(resp.Body)

		require.NotEmpty(t, readUntilEvent(sc, "init"))
		_, delErr := artStore.DeleteArtifact(ctx, artID, artifacts.DeleteOptions{
			Actor: &artifacts.Actor{Kind: "user", Ref: "recheck-test", Authority: "project_admin"},
			Now:   time.Now().UTC(),
		})
		require.NoError(t, delErr)
		require.NotEmpty(t, readUntilEvent(sc, "revoked"))
		for sc.Scan() {
		}
		require.NoError(t, sctx.Err())
	})
}

// TestAgentMessageLogParticipant_NonUserWithoutFullHistoryRefused requires
// the message-log participant filter to refuse, with 403, a caller that is
// not a user and has no full history, so such a caller never gets an
// unfiltered query; with the full history no filter applies, and a user
// without it is filtered to its own ID.
func TestAgentMessageLogParticipant_NonUserWithoutFullHistoryRefused(t *testing.T) {
	agentCtx := contextWithIdentity(context.Background(), agentIdentityFor(tid("mlp-agent"), tid("mlp-project"), ScopeProjectRead))

	rec := httptest.NewRecorder()
	id, ok := agentMessageLogParticipant(agentCtx, rec, false)
	assert.False(t, ok)
	assert.Equal(t, "", id)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = httptest.NewRecorder()
	id, ok = agentMessageLogParticipant(agentCtx, rec, true)
	assert.True(t, ok)
	assert.Equal(t, "", id, "the full history has no participant filter")

	user := NewAuthenticatedUser(tid("mlp-user"), "mlp@test.com", "MLP", store.UserRoleMember, "web")
	rec = httptest.NewRecorder()
	id, ok = agentMessageLogParticipant(contextWithIdentity(context.Background(), user), rec, false)
	assert.True(t, ok)
	assert.Equal(t, user.ID(), id)
}
