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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/artifacthtml"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func TestArtifactChangesStream_EndToEnd(t *testing.T) {
	srv, s := testServer(t)
	enableArtifactsForTest(t, srv)

	setFlags := func(liveRefresh, htmlReviews bool) {
		cur := srv.experimentRegistry()
		var active []experiments.Experiment
		for _, e := range cur.All() {
			switch e.Name {
			case experiments.ArtifactsLiveRefresh:
				e.Default = liveRefresh
			case experiments.ArtifactsHTMLReviews:
				e.Default = htmlReviews
			}
			active = append(active, e)
		}
		reg, err := experiments.NewRegistry(active, cur.Retired())
		require.NoError(t, err)
		srv.setExperimentRegistry(reg)
	}
	setFlags(false, true)

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "artifact-changes-stream.db")+"?_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	artStore := artifacts.NewStore(db, "sqlite")
	require.NoError(t, artStore.Init(context.Background()))
	srv.SetArtifactStore(artStore)

	srv.mu.RLock()
	coord := srv.artifactHTMLCoord
	srv.mu.RUnlock()
	require.NotNil(t, coord)
	coord.SetIntervals(25*time.Millisecond, 25*time.Millisecond)

	ctx := context.Background()
	proj := artifactProject(t, s, "changes-stream-proj")
	_, ownerTok := artifactAgent(t, srv, s, proj.ID, "changes-stream-owner", AgentRoleBaseline)

	userID := tid("changes-stream-user")
	createTestUserWithProjectRole(t, s, userID, userID+"@test.com", proj.ID, store.ProjectRoleMember)
	uatBearer, _, err := srv.uatService.CreateTokenWithParams(
		rs4MintContext(userID),
		CreateTokenParams{
			UserID:   userID,
			Name:     "changes-" + tid("uat"),
			Boundary: projectBoundary(proj.ID),
			Scopes:   []string{"artifact:read"},
		},
	)
	require.NoError(t, err)

	// Publish HTML v1 so we can also exercise the shared cap pool with /html-discussion/changes.
	const htmlBodyV1 = `<html><body><section data-review-id="hero">v1</section></body></html>`
	sum1 := sha256.Sum256([]byte(htmlBodyV1))
	manifestBytes, err := json.Marshal(artifacts.CreateVersionRequest{
		Key:   "changes-stream-demo",
		Entry: "index.html",
		Files: []artifacts.ManifestFile{{
			Path:   "index.html",
			Size:   int64(len(htmlBodyV1)),
			SHA256: hex.EncodeToString(sum1[:]),
		}},
	})
	require.NoError(t, err)
	rec := doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts", manifestBytes, ownerTok)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var pend artifacts.PendingVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pend))
	artID := pend.Artifact.ID
	require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/1/files/index.html", []byte(htmlBodyV1), ownerTok).Code)
	require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions/1/finalize", nil, ownerTok).Code)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// 1. Experiment off -> 404 experiment_disabled.
	reqOff, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/artifacts/"+artID+"/changes?afterSeq=0", nil)
	require.NoError(t, err)
	reqOff.Header.Set("Authorization", "Bearer "+uatBearer)
	respOff, err := ts.Client().Do(reqOff)
	require.NoError(t, err)
	_ = respOff.Body.Close()
	require.Equal(t, http.StatusNotFound, respOff.StatusCode)

	// Enable hub.artifacts_live_refresh.
	setFlags(true, true)

	// 2. Connect with ?afterSeq=0: expect init (1), gap-closing version (1),
	//    then local-signal version (2) on v2 finalize, with minimized payload,
	//    then revoked on experiment disablement.
	t.Run("live_version_delivery_minimal_payload_and_feature_disablement", func(t *testing.T) {
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		req, rErr := http.NewRequestWithContext(sctx, http.MethodGet, ts.URL+"/api/v1/artifacts/"+artID+"/changes?afterSeq=0", nil)
		require.NoError(t, rErr)
		req.Header.Set("Authorization", "Bearer "+uatBearer)
		resp, dErr := ts.Client().Do(req)
		require.NoError(t, dErr)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "private, no-store", resp.Header.Get("Cache-Control"))

		sc := bufio.NewScanner(resp.Body)
		readFrame := func() (id, event, data string) {
			for sc.Scan() {
				line := sc.Text()
				if line == "" {
					if event != "" || data != "" {
						return id, event, data
					}
					continue
				}
				switch {
				case strings.HasPrefix(line, "id: "):
					id = strings.TrimPrefix(line, "id: ")
				case strings.HasPrefix(line, "event: "):
					event = strings.TrimPrefix(line, "event: ")
				case strings.HasPrefix(line, "data: "):
					data = strings.TrimPrefix(line, "data: ")
				}
			}
			return id, event, data
		}

		id1, ev1, data1 := readFrame()
		require.Equal(t, "1", id1)
		require.Equal(t, "init", ev1)
		var m1 map[string]any
		require.NoError(t, json.Unmarshal([]byte(data1), &m1))
		require.Equal(t, map[string]any{"currentSeq": float64(1)}, m1)

		idGap, evGap, dataGap := readFrame()
		require.Equal(t, "1", idGap)
		require.Equal(t, "version", evGap)
		var mGap map[string]any
		require.NoError(t, json.Unmarshal([]byte(dataGap), &mGap))
		require.Equal(t, map[string]any{"currentSeq": float64(1)}, mGap)

		// Publish v2 through the Hub HTTP API.
		const htmlBodyV2 = `<html><body><section data-review-id="hero">v2</section></body></html>`
		sum2 := sha256.Sum256([]byte(htmlBodyV2))
		v2Manifest, mErr := json.Marshal(artifacts.CreateVersionRequest{
			Entry: "index.html",
			Files: []artifacts.ManifestFile{{
				Path:   "index.html",
				Size:   int64(len(htmlBodyV2)),
				SHA256: hex.EncodeToString(sum2[:]),
			}},
		})
		require.NoError(t, mErr)
		require.Equal(t, http.StatusCreated, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions", v2Manifest, ownerTok).Code)
		require.Equal(t, http.StatusNoContent, doRawAgentRequest(t, srv, http.MethodPut, "/api/v1/artifacts/"+artID+"/versions/2/files/index.html", []byte(htmlBodyV2), ownerTok).Code)
		require.Equal(t, http.StatusOK, doRawAgentRequest(t, srv, http.MethodPost, "/api/v1/artifacts/"+artID+"/versions/2/finalize", nil, ownerTok).Code)

		id2, ev2, data2 := readFrame()
		require.Equal(t, "2", id2)
		require.Equal(t, "version", ev2)
		var m2 map[string]any
		require.NoError(t, json.Unmarshal([]byte(data2), &m2))
		require.Equal(t, map[string]any{"currentSeq": float64(2)}, m2)

		// Disable experiment -> open stream must close with revoked.
		setFlags(false, true)
		_, evRev, _ := readFrame()
		require.Equal(t, "revoked", evRev)
		for sc.Scan() {
		}
		require.NoError(t, sctx.Err())
		setFlags(true, true)
	})

	// 3. Shared per-principal connection cap across /changes and /html-discussion/changes.
	t.Run("shared_per_principal_cap_with_html_discussion_stream", func(t *testing.T) {
		var cancels []context.CancelFunc
		var resps []*http.Response
		defer func() {
			for _, c := range cancels {
				c()
			}
			for _, r := range resps {
				_ = r.Body.Close()
			}
		}()

		openAndAwaitInit := func(path string) {
			sctx, cancel := context.WithCancel(ctx)
			cancels = append(cancels, cancel)
			req, rErr := http.NewRequestWithContext(sctx, http.MethodGet, ts.URL+path, nil)
			require.NoError(t, rErr)
			req.Header.Set("Authorization", "Bearer "+uatBearer)
			resp, dErr := ts.Client().Do(req)
			require.NoError(t, dErr)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			resps = append(resps, resp)

			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				if strings.TrimSpace(sc.Text()) == "event: init" {
					return
				}
			}
			t.Fatalf("stream %s closed before init", path)
		}

		half := artifacthtml.MaxStreamsPerPrincipal / 2
		for i := 0; i < half; i++ {
			openAndAwaitInit("/api/v1/artifacts/" + artID + "/changes?afterSeq=2")
		}
		for i := half; i < artifacthtml.MaxStreamsPerPrincipal; i++ {
			openAndAwaitInit("/api/v1/artifacts/" + artID + "/html-discussion/changes?after=0")
		}

		// 7th stream on /changes must be rejected with 429 rate_limited.
		req7, rErr := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/artifacts/"+artID+"/changes?afterSeq=2", nil)
		require.NoError(t, rErr)
		req7.Header.Set("Authorization", "Bearer "+uatBearer)
		resp7, dErr := ts.Client().Do(req7)
		require.NoError(t, dErr)
		_ = resp7.Body.Close()
		require.Equal(t, http.StatusTooManyRequests, resp7.StatusCode)
		require.Equal(t, "private, no-store", resp7.Header.Get("Cache-Control"))
	})

	// 4. Max connection age emits reconnect (max_age) and closes.
	t.Run("max_connection_age_reconnect", func(t *testing.T) {
		coord.SetMaxConnectionAge(func() time.Duration { return 60 * time.Millisecond })
		defer coord.SetMaxConnectionAge(nil)

		sctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		req, rErr := http.NewRequestWithContext(sctx, http.MethodGet, ts.URL+"/api/v1/artifacts/"+artID+"/changes?afterSeq=2", nil)
		require.NoError(t, rErr)
		req.Header.Set("Authorization", "Bearer "+uatBearer)
		resp, dErr := ts.Client().Do(req)
		require.NoError(t, dErr)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)

		sc := bufio.NewScanner(resp.Body)
		seenInit := false
		seenReconnect := false
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "event: init" {
				seenInit = true
			}
			if line == "event: reconnect" {
				seenReconnect = true
			}
		}
		require.True(t, seenInit, "expected init event")
		require.True(t, seenReconnect, "expected reconnect event on max_age")
	})
}
