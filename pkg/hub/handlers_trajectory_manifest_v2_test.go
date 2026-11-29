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
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

func manifestV2EnableTrajectoryCapture(t *testing.T, srv *Server) {
	t.Helper()
	cur := srv.experimentRegistry()
	var active []experiments.Experiment
	for _, e := range cur.All() {
		if e.Name == experiments.TokenomicsTrajectoryCapture {
			e.Default = true
		}
		active = append(active, e)
	}
	reg, err := experiments.NewRegistry(active, cur.Retired())
	require.NoError(t, err)
	srv.setExperimentRegistry(reg)
}

func manifestV2GzipAndHash(t *testing.T, raw []byte) (compressed []byte, rawSHA, compSHA string) {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.ModTime = time.Time{}
	_, err := zw.Write(raw)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	compressed = buf.Bytes()
	rSum := sha256.Sum256(raw)
	cSum := sha256.Sum256(compressed)
	return compressed, hex.EncodeToString(rSum[:]), hex.EncodeToString(cSum[:])
}

func manifestV2AgentJSON(t *testing.T, srv *Server, method, path, tok string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Scion-Agent-Token", tok)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func manifestV2AgentPut(t *testing.T, srv *Server, rawURL, tok string, payload []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, u.RequestURI(), bytes.NewReader(payload))
	req.Header.Set("X-Scion-Agent-Token", tok)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func manifestV2BrokerPut(t *testing.T, srv *Server, brokerID string, secret []byte, rawURL string, payload []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, u.RequestURI(), bytes.NewReader(payload))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	signer := &apiclient.HMACAuth{BrokerID: brokerID, SecretKey: secret}
	require.NoError(t, signer.ApplyAuth(req))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func manifestV2ErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env), rec.Body.String())
	return env.Error.Code
}

func manifestV2AssertDigest(t *testing.T, m telemetrycontract.TrajectorySegmentManifest) {
	t.Helper()
	got := m.ManifestDigest
	require.Len(t, got, 64)
	m.ManifestDigest = ""
	canonical, err := json.Marshal(m)
	require.NoError(t, err)
	sum := sha256.Sum256(canonical)
	assert.Equal(t, hex.EncodeToString(sum[:]), got)
}

func manifestV2SignAgentToken(t *testing.T, ctx context.Context, srv *Server, s store.Store, agentID, projectID, runID string) string {
	t.Helper()
	tok, cred, err := srv.agentTokenService.SignAgentToken(AgentTokenGrant{
		AgentID:   agentID,
		ProjectID: projectID,
		Scopes:    []AgentTokenScope{ScopeAgentStatusUpdate},
	}, runID)
	require.NoError(t, err)
	require.NoError(t, s.CreateAgentCredential(ctx, cred))
	return tok
}

func TestTrajectoryManifestV2_AgentAndBrokerCommits(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	manifestV2EnableTrajectoryCapture(t, srv)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "manifest-v2-proj",
		Slug: "manifest-v2-proj",
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	broker, brokerKey := newOnboardingSigningBroker(t, s, "manifest-v2-broker")

	parentAgentID := api.NewUUID()
	runID := "run-" + api.NewUUID()
	launchID := "launch-" + api.NewUUID()
	cfgDigest := "sha256:hcfg-1234"
	tmplDigest := "sha256:tmpl-5678"
	billingUser := DevUserID

	agent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "manifest-v2-worker",
		Name:            "manifest-v2-worker",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		RunID:           runID,
		OwnerID:         DevUserID,
		CreatedBy:       parentAgentID,
		Ancestry:        []string{DevUserID, parentAgentID},
		AppliedConfig: &store.AgentAppliedConfig{
			Harness:       "claude",
			HarnessConfig: "claude-default",
		},
		Template: "developer",
	}
	require.NoError(t, s.CreateAgent(ctx, agent))

	_, err = s.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:               runID,
		LaunchID:            launchID,
		HubID:               srv.usageLedgerHubID(),
		ProjectID:           proj.ID,
		AgentID:             agent.ID,
		AgentSlug:           agent.Slug,
		BillingUserID:       &billingUser,
		Harness:             "claude",
		HarnessConfig:       "claude-default",
		Template:            "developer",
		HarnessConfigDigest: &cfgDigest,
		TemplateDigest:      &tmplDigest,
		LabelsAtLaunch:      map[string]string{"area": "tokenomics", "env": "test"},
	})
	require.NoError(t, err)

	agentTok := manifestV2SignAgentToken(t, ctx, srv, s, agent.ID, proj.ID, runID)

	// 1. Agent-route commit with harness_version -> manifest v2 stamped with all fields.
	raw1 := []byte("{\"type\":\"turn\",\"seq\":1}\n")
	comp1, rawSHA1, compSHA1 := manifestV2GzipAndHash(t, raw1)
	prepReq1 := telemetrycontract.TrajectorySegmentPrepareRequest{
		HarnessVersion:     "2.1.280",
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/sess-v2.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            int64(len(raw1)),
		RawSHA256:          rawSHA1,
		CompressedSize:     int64(len(comp1)),
		CompressedSHA256:   compSHA1,
		ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
		SessionID:          "sess-v2",
	}

	prepRec1 := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsPrepareAgentPath(agent.ID), agentTok, prepReq1)
	require.Equal(t, http.StatusOK, prepRec1.Code, prepRec1.Body.String())
	var prepResp1 telemetrycontract.TrajectorySegmentPrepareResponse
	require.NoError(t, json.Unmarshal(prepRec1.Body.Bytes(), &prepResp1))
	require.NotNil(t, prepResp1.Upload)

	putRec1 := manifestV2AgentPut(t, srv, prepResp1.Upload.URL, agentTok, comp1, prepResp1.Upload.Headers)
	require.Equal(t, http.StatusOK, putRec1.Code, putRec1.Body.String())

	commitRec1 := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsCommitAgentPath(agent.ID), agentTok,
		telemetrycontract.TrajectorySegmentCommitRequest{SegmentID: prepResp1.SegmentID})
	require.Equal(t, http.StatusOK, commitRec1.Code, commitRec1.Body.String())
	var commitResp1 telemetrycontract.TrajectorySegmentCommitResponse
	require.NoError(t, json.Unmarshal(commitRec1.Body.Bytes(), &commitResp1))

	rc1, _, err := loc.Download(ctx, commitResp1.ManifestPath)
	require.NoError(t, err)
	mBytes1, err := io.ReadAll(rc1)
	require.NoError(t, rc1.Close())
	require.NoError(t, err)

	var m1 telemetrycontract.TrajectorySegmentManifest
	require.NoError(t, json.Unmarshal(mBytes1, &m1))
	assert.Equal(t, "2", m1.SchemaVersion)
	assert.Equal(t, telemetrycontract.TrajectoryUploadSourceAgent, m1.UploadSource)
	assert.Equal(t, launchID, m1.LaunchID)
	assert.Equal(t, "manifest-v2-worker", m1.AgentSlug)
	assert.Equal(t, parentAgentID, m1.ParentAgentID)
	assert.Equal(t, cfgDigest, m1.HarnessConfigDigest)
	assert.Equal(t, tmplDigest, m1.TemplateDigest)
	assert.Equal(t, map[string]string{"area": "tokenomics", "env": "test"}, m1.LabelsAtLaunch)
	assert.Equal(t, "2.1.280", m1.HarnessVersion)
	require.NotNil(t, m1.BillingUserID)
	assert.Equal(t, billingUser, *m1.BillingUserID)
	manifestV2AssertDigest(t, m1)

	// 2. Broker-harvest commit for the next segment: shares builder, gets v2 + upload_source=broker_harvest,
	//    and keeps first-writer-wins harness_version ("2.1.280") even if broker sends another.
	raw2 := []byte("{\"type\":\"turn\",\"seq\":2}\n")
	comp2, rawSHA2, compSHA2 := manifestV2GzipAndHash(t, raw2)
	prepReq2 := telemetrycontract.TrajectorySegmentPrepareRequest{
		RunID:              runID,
		HarnessVersion:     "2.1.999",
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/sess-v2.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          int64(len(raw1)),
		ByteEnd:            int64(len(raw1) + len(raw2)),
		RawSHA256:          rawSHA2,
		CompressedSize:     int64(len(comp2)),
		CompressedSHA256:   compSHA2,
		ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
		IncompleteTail:     true,
		SessionID:          "sess-v2",
	}

	prepRec2 := doBrokerSignedRequest(t, srv, broker.ID, brokerKey, "", http.MethodPost,
		telemetrycontract.TrajectorySegmentsPrepareBrokerPath(broker.ID, agent.ID), prepReq2)
	require.Equal(t, http.StatusOK, prepRec2.Code, prepRec2.Body.String())
	var prepResp2 telemetrycontract.TrajectorySegmentPrepareResponse
	require.NoError(t, json.Unmarshal(prepRec2.Body.Bytes(), &prepResp2))
	require.NotNil(t, prepResp2.Upload)

	putRec2 := manifestV2BrokerPut(t, srv, broker.ID, brokerKey, prepResp2.Upload.URL, comp2, prepResp2.Upload.Headers)
	require.Equal(t, http.StatusOK, putRec2.Code, putRec2.Body.String())

	commitRec2 := doBrokerSignedRequest(t, srv, broker.ID, brokerKey, "", http.MethodPost,
		telemetrycontract.TrajectorySegmentsCommitBrokerPath(broker.ID, agent.ID),
		telemetrycontract.TrajectorySegmentCommitRequest{SegmentID: prepResp2.SegmentID})
	require.Equal(t, http.StatusOK, commitRec2.Code, commitRec2.Body.String())
	var commitResp2 telemetrycontract.TrajectorySegmentCommitResponse
	require.NoError(t, json.Unmarshal(commitRec2.Body.Bytes(), &commitResp2))

	rc2, _, err := loc.Download(ctx, commitResp2.ManifestPath)
	require.NoError(t, err)
	mBytes2, err := io.ReadAll(rc2)
	require.NoError(t, rc2.Close())
	require.NoError(t, err)

	var m2 telemetrycontract.TrajectorySegmentManifest
	require.NoError(t, json.Unmarshal(mBytes2, &m2))
	assert.Equal(t, "2", m2.SchemaVersion)
	assert.Equal(t, telemetrycontract.TrajectoryUploadSourceBrokerHarvest, m2.UploadSource)
	assert.Equal(t, launchID, m2.LaunchID)
	assert.Equal(t, "manifest-v2-worker", m2.AgentSlug)
	assert.Equal(t, parentAgentID, m2.ParentAgentID)
	assert.Equal(t, cfgDigest, m2.HarnessConfigDigest)
	assert.Equal(t, tmplDigest, m2.TemplateDigest)
	assert.Equal(t, map[string]string{"area": "tokenomics", "env": "test"}, m2.LabelsAtLaunch)
	assert.Equal(t, "2.1.280", m2.HarnessVersion)
	manifestV2AssertDigest(t, m2)

	// 3. Omitted unknown fields: a root agent with minimal run_attribution omits empty v2 keys.
	minRunID := "run-" + api.NewUUID()
	minAgent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "minimal-agent",
		Name:            "minimal-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		RunID:           minRunID,
		OwnerID:         DevUserID,
		CreatedBy:       DevUserID,
		Ancestry:        []string{DevUserID},
	}
	require.NoError(t, s.CreateAgent(ctx, minAgent))
	_, err = s.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     minRunID,
		HubID:     srv.usageLedgerHubID(),
		ProjectID: proj.ID,
		AgentID:   minAgent.ID,
		Harness:   "claude",
	})
	require.NoError(t, err)
	minTok := manifestV2SignAgentToken(t, ctx, srv, s, minAgent.ID, proj.ID, minRunID)

	prepMin := prepReq1
	prepMin.HarnessVersion = ""
	prepRecMin := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsPrepareAgentPath(minAgent.ID), minTok, prepMin)
	require.Equal(t, http.StatusOK, prepRecMin.Code, prepRecMin.Body.String())
	var prepRespMin telemetrycontract.TrajectorySegmentPrepareResponse
	require.NoError(t, json.Unmarshal(prepRecMin.Body.Bytes(), &prepRespMin))
	require.Equal(t, http.StatusOK, manifestV2AgentPut(t, srv, prepRespMin.Upload.URL, minTok, comp1, prepRespMin.Upload.Headers).Code)
	commitRecMin := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsCommitAgentPath(minAgent.ID), minTok,
		telemetrycontract.TrajectorySegmentCommitRequest{SegmentID: prepRespMin.SegmentID})
	require.Equal(t, http.StatusOK, commitRecMin.Code, commitRecMin.Body.String())
	var commitRespMin telemetrycontract.TrajectorySegmentCommitResponse
	require.NoError(t, json.Unmarshal(commitRecMin.Body.Bytes(), &commitRespMin))

	rcMin, _, err := loc.Download(ctx, commitRespMin.ManifestPath)
	require.NoError(t, err)
	mBytesMin, err := io.ReadAll(rcMin)
	require.NoError(t, rcMin.Close())
	require.NoError(t, err)

	var rawMap map[string]any
	require.NoError(t, json.Unmarshal(mBytesMin, &rawMap))
	assert.Equal(t, "2", rawMap["schema_version"])
	assert.Equal(t, "minimal-agent", rawMap["agent_slug"], "falls back to agent.Slug when attr.AgentSlug is empty")
	for _, omitted := range []string{"launch_id", "parent_agent_id", "harness_config_digest", "template_digest", "labels_at_launch", "harness_version"} {
		_, exists := rawMap[omitted]
		assert.False(t, exists, "expected %q to be omitted when unknown", omitted)
	}
}

func TestTrajectoryManifestV2_V1ManifestReadableOnCommitRetryAndDownload(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	manifestV2EnableTrajectoryCapture(t, srv)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "v1-compat-proj",
		Slug: "v1-compat-proj",
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "v1-compat-agent",
		Name:      "v1-compat-agent",
		ProjectID: proj.ID,
		RunID:     runID,
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	_, err = s.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     runID,
		HubID:     srv.usageLedgerHubID(),
		ProjectID: proj.ID,
		AgentID:   agent.ID,
		Harness:   "claude",
	})
	require.NoError(t, err)

	agentTok := manifestV2SignAgentToken(t, ctx, srv, s, agent.ID, proj.ID, runID)

	raw := []byte("{\"msg\":\"p5-v1\"}\n")
	comp, rawSHA, compSHA := manifestV2GzipAndHash(t, raw)
	prepReq := telemetrycontract.TrajectorySegmentPrepareRequest{
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/sess-v1.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            int64(len(raw)),
		RawSHA256:          rawSHA,
		CompressedSize:     int64(len(comp)),
		CompressedSHA256:   compSHA,
		ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
	}

	prepRec := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsPrepareAgentPath(agent.ID), agentTok, prepReq)
	require.Equal(t, http.StatusOK, prepRec.Code, prepRec.Body.String())
	var prepResp telemetrycontract.TrajectorySegmentPrepareResponse
	require.NoError(t, json.Unmarshal(prepRec.Body.Bytes(), &prepResp))
	require.Equal(t, http.StatusOK, manifestV2AgentPut(t, srv, prepResp.Upload.URL, agentTok, comp, prepResp.Upload.Headers).Code)

	// Pre-populate a P5-era v1 manifest (no v2 fields) at manifestPath to verify
	// commit retry verification and P5.2c read-side download accept v1 manifests.
	manifestPath := telemetrycontract.TrajectoryRawManifestPath(prepResp.ObjectPath)
	v1CommittedAt := "2026-11-28T10:00:00Z"
	v1Payload, err := json.Marshal(map[string]any{
		"schema_version":       "1",
		"hub_id":               srv.usageLedgerHubID(),
		"project_id":           proj.ID,
		"agent_id":             agent.ID,
		"run_id":               runID,
		"harness":              "claude",
		"native_relative_path": prepReq.NativeRelativePath,
		"artifact_kind":        prepReq.ArtifactKind,
		"generation":           0,
		"byte_start":           0,
		"byte_end":             len(raw),
		"raw_sha256":           rawSHA,
		"compressed_size":      len(comp),
		"compressed_sha256":    compSHA,
		"content_encoding":     "gzip",
		"incomplete_tail":      false,
		"object_path":          prepResp.ObjectPath,
		"committed_at":         v1CommittedAt,
		"manifest_digest":      strings.Repeat("a", 64),
	})
	require.NoError(t, err)
	zero := int64(0)
	_, err = loc.Upload(ctx, manifestPath, bytes.NewReader(v1Payload), storage.UploadOptions{
		ContentType:       "application/json",
		IfGenerationMatch: &zero,
	})
	require.NoError(t, err)

	// Commit sees ErrPreconditionFailed on manifestPath and verifies existing v1 manifest -> 200 committed.
	commitRec := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsCommitAgentPath(agent.ID), agentTok,
		telemetrycontract.TrajectorySegmentCommitRequest{SegmentID: prepResp.SegmentID})
	require.Equal(t, http.StatusOK, commitRec.Code, commitRec.Body.String())

	// P5.2c download returns the v1 manifest and it unmarshals cleanly into TrajectorySegmentManifest.
	admin := &store.User{
		ID:          api.NewUUID(),
		Email:       "v1-reader@example.com",
		DisplayName: "V1 Reader",
		Role:        store.UserRoleMember,
		Status:      "active",
	}
	require.NoError(t, s.CreateUser(ctx, admin))
	roleDef, err := s.GetRoleDefinitionByName(ctx, store.ProjectRoleAdmin, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = s.CreateRoleBinding(ctx, &store.RoleBinding{
		ID:               api.NewUUID(),
		RoleDefinitionID: roleDef.ID,
		PrincipalType:    "user",
		PrincipalID:      admin.ID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          proj.ID,
	})
	require.NoError(t, err)
	adminTok, _, _, err := srv.userTokenService.GenerateTokenPair(
		admin.ID, admin.Email, admin.DisplayName, admin.Role, ClientTypeWeb,
	)
	require.NoError(t, err)

	dlReq := httptest.NewRequest(http.MethodGet,
		telemetrycontract.TrajectorySegmentDownloadAgentPath(agent.ID, prepResp.SegmentID)+"?include_manifest=true", nil)
	dlReq.Header.Set("Authorization", "Bearer "+adminTok)
	dlRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dlRec, dlReq)
	require.Equal(t, http.StatusOK, dlRec.Code, dlRec.Body.String())
	var dlResp telemetrycontract.TrajectorySegmentDownloadResponse
	require.NoError(t, json.Unmarshal(dlRec.Body.Bytes(), &dlResp))
	require.NotNil(t, dlResp.Manifest)

	manURL, err := url.Parse(dlResp.Manifest.URL)
	require.NoError(t, err)
	manReq := httptest.NewRequest(http.MethodGet, manURL.RequestURI(), nil)
	manRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(manRec, manReq)
	require.Equal(t, http.StatusOK, manRec.Code, manRec.Body.String())

	var got telemetrycontract.TrajectorySegmentManifest
	require.NoError(t, json.Unmarshal(manRec.Body.Bytes(), &got))
	assert.Equal(t, telemetrycontract.TrajectoryManifestSchemaVersionV1, got.SchemaVersion)
	assert.Equal(t, agent.ID, got.AgentID)
	assert.Equal(t, rawSHA, got.RawSHA256)
	assert.Empty(t, got.HarnessVersion)
	assert.Empty(t, got.LaunchID)
}

func TestTrajectoryPrepare_HarnessVersionConcurrentFirstWriterWins(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	manifestV2EnableTrajectoryCapture(t, srv)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "hv-race-proj",
		Slug: "hv-race-proj",
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "hv-race-agent",
		Name:      "hv-race-agent",
		ProjectID: proj.ID,
		RunID:     runID,
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	_, err = s.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     runID,
		HubID:     srv.usageLedgerHubID(),
		ProjectID: proj.ID,
		AgentID:   agent.ID,
		Harness:   "claude",
	})
	require.NoError(t, err)

	agentTok := manifestV2SignAgentToken(t, ctx, srv, s, agent.ID, proj.ID, runID)

	rawA := []byte("{\"msg\":\"a\"}\n")
	compA, rawSHAA, compSHAA := manifestV2GzipAndHash(t, rawA)
	rawB := []byte("{\"msg\":\"b\"}\n")
	compB, rawSHAB, compSHAB := manifestV2GzipAndHash(t, rawB)

	reqA := telemetrycontract.TrajectorySegmentPrepareRequest{
		HarnessVersion:     "2.1.280",
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/sess-a.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            int64(len(rawA)),
		RawSHA256:          rawSHAA,
		CompressedSize:     int64(len(compA)),
		CompressedSHA256:   compSHAA,
		ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
	}
	reqB := telemetrycontract.TrajectorySegmentPrepareRequest{
		HarnessVersion:     "2.1.281",
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/sess-b.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            int64(len(rawB)),
		RawSHA256:          rawSHAB,
		CompressedSize:     int64(len(compB)),
		CompressedSHA256:   compSHAB,
		ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
	}

	start := make(chan struct{})
	recs := make([]*httptest.ResponseRecorder, 2)
	reqs := []telemetrycontract.TrajectorySegmentPrepareRequest{reqA, reqB}
	var wg sync.WaitGroup
	for i := range reqs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			recs[idx] = manifestV2AgentJSON(t, srv, http.MethodPost,
				telemetrycontract.TrajectorySegmentsPrepareAgentPath(agent.ID), agentTok, reqs[idx])
		}(i)
	}
	close(start)
	wg.Wait()

	require.Equal(t, http.StatusOK, recs[0].Code, recs[0].Body.String())
	require.Equal(t, http.StatusOK, recs[1].Code, recs[1].Body.String())

	attr, err := s.GetRunAttribution(ctx, runID)
	require.NoError(t, err)
	require.NotNil(t, attr.HarnessBuild)
	winner := *attr.HarnessBuild
	assert.Contains(t, []string{"2.1.280", "2.1.281"}, winner)

	// A later prepare with a third version must not overwrite the winner.
	reqC := reqA
	reqC.NativeRelativePath = ".claude/projects/-workspace/sess-c.jsonl"
	reqC.HarnessVersion = "2.2.0"
	recC := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsPrepareAgentPath(agent.ID), agentTok, reqC)
	require.Equal(t, http.StatusOK, recC.Code, recC.Body.String())

	attrAfter, err := s.GetRunAttribution(ctx, runID)
	require.NoError(t, err)
	require.NotNil(t, attrAfter.HarnessBuild)
	assert.Equal(t, winner, *attrAfter.HarnessBuild)

	// Committing segment A stamps the winning harness_version into the manifest.
	var prepRespA telemetrycontract.TrajectorySegmentPrepareResponse
	require.NoError(t, json.Unmarshal(recs[0].Body.Bytes(), &prepRespA))
	require.Equal(t, http.StatusOK, manifestV2AgentPut(t, srv, prepRespA.Upload.URL, agentTok, compA, prepRespA.Upload.Headers).Code)
	commitRec := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsCommitAgentPath(agent.ID), agentTok,
		telemetrycontract.TrajectorySegmentCommitRequest{SegmentID: prepRespA.SegmentID})
	require.Equal(t, http.StatusOK, commitRec.Code, commitRec.Body.String())
	var commitResp telemetrycontract.TrajectorySegmentCommitResponse
	require.NoError(t, json.Unmarshal(commitRec.Body.Bytes(), &commitResp))

	rc, _, err := loc.Download(ctx, commitResp.ManifestPath)
	require.NoError(t, err)
	mBytes, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)

	var m telemetrycontract.TrajectorySegmentManifest
	require.NoError(t, json.Unmarshal(mBytes, &m))
	assert.Equal(t, winner, m.HarnessVersion)
}

func TestTrajectoryPrepare_HarnessVersionValidationAndAbsent(t *testing.T) {
	ctx := context.Background()
	srv, s := testServer(t)
	manifestV2EnableTrajectoryCapture(t, srv)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "hv-val-proj",
		Slug: "hv-val-proj",
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	broker, brokerKey := newOnboardingSigningBroker(t, s, "hv-val-broker")
	runID := "run-" + api.NewUUID()
	agent := &store.Agent{
		ID:              api.NewUUID(),
		Slug:            "hv-val-agent",
		Name:            "hv-val-agent",
		ProjectID:       proj.ID,
		RuntimeBrokerID: broker.ID,
		RunID:           runID,
		OwnerID:         DevUserID,
		CreatedBy:       DevUserID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	_, err = s.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     runID,
		HubID:     srv.usageLedgerHubID(),
		ProjectID: proj.ID,
		AgentID:   agent.ID,
		Harness:   "claude",
	})
	require.NoError(t, err)

	agentTok := manifestV2SignAgentToken(t, ctx, srv, s, agent.ID, proj.ID, runID)

	raw := []byte("{\"msg\":\"val\"}\n")
	comp, rawSHA, compSHA := manifestV2GzipAndHash(t, raw)
	baseReq := telemetrycontract.TrajectorySegmentPrepareRequest{
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/sess-val.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            int64(len(raw)),
		RawSHA256:          rawSHA,
		CompressedSize:     int64(len(comp)),
		CompressedSHA256:   compSHA,
		ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
	}

	// 1. Invalid harness_version -> 400 invalid_segment on both agent and broker routes.
	badVersions := []struct {
		name string
		val  string
	}{
		{"over_64_chars", strings.Repeat("a", 65)},
		{"contains_space", "2.1.0 (abc)"},
		{"contains_slash", "2.1.0/beta"},
		{"contains_colon", "claude:2.1.0"},
		{"contains_newline", "2.1.0\n"},
		{"non_ascii", "2.1.0-é"},
	}
	for _, tc := range badVersions {
		t.Run("agent_"+tc.name, func(t *testing.T) {
			req := baseReq
			req.HarnessVersion = tc.val
			rec := manifestV2AgentJSON(t, srv, http.MethodPost,
				telemetrycontract.TrajectorySegmentsPrepareAgentPath(agent.ID), agentTok, req)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, telemetrycontract.TrajectoryErrInvalidSegment, manifestV2ErrorCode(t, rec))
		})
		t.Run("broker_"+tc.name, func(t *testing.T) {
			req := baseReq
			req.RunID = runID
			req.HarnessVersion = tc.val
			rec := doBrokerSignedRequest(t, srv, broker.ID, brokerKey, "", http.MethodPost,
				telemetrycontract.TrajectorySegmentsPrepareBrokerPath(broker.ID, agent.ID), req)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, telemetrycontract.TrajectoryErrInvalidSegment, manifestV2ErrorCode(t, rec))
		})
	}

	// 2. Absent harness_version -> 200 OK, run_attribution.harness_build remains nil.
	recAbsent := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsPrepareAgentPath(agent.ID), agentTok, baseReq)
	require.Equal(t, http.StatusOK, recAbsent.Code, recAbsent.Body.String())
	attr, err := s.GetRunAttribution(ctx, runID)
	require.NoError(t, err)
	assert.Nil(t, attr.HarnessBuild)

	// 3. Set harness_version on a second segment, then send an absent harness_version on a third:
	//    harness_build stays set and unchanged.
	reqSet := baseReq
	reqSet.NativeRelativePath = ".claude/projects/-workspace/sess-val-2.jsonl"
	reqSet.HarnessVersion = "2.1.280+build_1"
	recSet := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsPrepareAgentPath(agent.ID), agentTok, reqSet)
	require.Equal(t, http.StatusOK, recSet.Code, recSet.Body.String())
	attr, err = s.GetRunAttribution(ctx, runID)
	require.NoError(t, err)
	require.NotNil(t, attr.HarnessBuild)
	assert.Equal(t, "2.1.280+build_1", *attr.HarnessBuild)

	reqAbsentAgain := baseReq
	reqAbsentAgain.NativeRelativePath = ".claude/projects/-workspace/sess-val-3.jsonl"
	recAbsentAgain := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsPrepareAgentPath(agent.ID), agentTok, reqAbsentAgain)
	require.Equal(t, http.StatusOK, recAbsentAgain.Code, recAbsentAgain.Body.String())
	attr, err = s.GetRunAttribution(ctx, runID)
	require.NoError(t, err)
	require.NotNil(t, attr.HarnessBuild)
	assert.Equal(t, "2.1.280+build_1", *attr.HarnessBuild)
}

type failingHarnessBuildStore struct {
	store.Store
	fault *storeFaultSwitch
	calls atomic.Int32
}

func (f *failingHarnessBuildStore) SetRunAttributionHarnessBuildIfUnset(ctx context.Context, runID, harnessBuild string) error {
	if !f.fault.Active() {
		return f.Store.SetRunAttributionHarnessBuildIfUnset(ctx, runID, harnessBuild)
	}
	f.calls.Add(1)
	return errors.New("injected harness_build store error")
}

func TestTrajectoryPrepare_HarnessVersionStoreErrorDoesNotBlockPrepare(t *testing.T) {
	ctx := context.Background()
	srv, s, failing, fault := testServerWithStoreFault(t, func(inner store.Store, f *storeFaultSwitch) *failingHarnessBuildStore {
		return &failingHarnessBuildStore{Store: inner, fault: f}
	})
	manifestV2EnableTrajectoryCapture(t, srv)

	loc, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		Bucket:    "local",
		LocalPath: t.TempDir(),
	})
	require.NoError(t, err)
	srv.SetStorage(loc)

	proj := &store.Project{
		ID:   api.NewUUID(),
		Name: "hv-fault-proj",
		Slug: "hv-fault-proj",
	}
	require.NoError(t, s.CreateProject(ctx, proj))

	runID := "run-" + api.NewUUID()
	agent := &store.Agent{
		ID:        api.NewUUID(),
		Slug:      "hv-fault-agent",
		Name:      "hv-fault-agent",
		ProjectID: proj.ID,
		RunID:     runID,
		OwnerID:   DevUserID,
		CreatedBy: DevUserID,
	}
	require.NoError(t, s.CreateAgent(ctx, agent))
	_, err = s.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:     runID,
		HubID:     srv.usageLedgerHubID(),
		ProjectID: proj.ID,
		AgentID:   agent.ID,
		Harness:   "claude",
	})
	require.NoError(t, err)

	agentTok := manifestV2SignAgentToken(t, ctx, srv, s, agent.ID, proj.ID, runID)

	raw := []byte("{\"msg\":\"fault-ok\"}\n")
	comp, rawSHA, compSHA := manifestV2GzipAndHash(t, raw)
	prepReq := telemetrycontract.TrajectorySegmentPrepareRequest{
		HarnessVersion:     "2.1.280",
		Harness:            "claude",
		NativeRelativePath: ".claude/projects/-workspace/sess-fault.jsonl",
		ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
		Generation:         0,
		ByteStart:          0,
		ByteEnd:            int64(len(raw)),
		RawSHA256:          rawSHA,
		CompressedSize:     int64(len(comp)),
		CompressedSHA256:   compSHA,
		ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
	}

	fault.Arm()
	prepRec := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsPrepareAgentPath(agent.ID), agentTok, prepReq)
	require.Equal(t, http.StatusOK, prepRec.Code, prepRec.Body.String())
	assert.Equal(t, int32(1), failing.calls.Load(), "expected injected harness_build store error to fire")

	var prepResp telemetrycontract.TrajectorySegmentPrepareResponse
	require.NoError(t, json.Unmarshal(prepRec.Body.Bytes(), &prepResp))
	assert.Equal(t, telemetrycontract.TrajectorySegmentStateUploadRequired, prepResp.State)
	require.NotNil(t, prepResp.Upload)
	assert.NotEmpty(t, prepResp.Upload.URL)

	attr, err := s.GetRunAttribution(ctx, runID)
	require.NoError(t, err)
	assert.Nil(t, attr.HarnessBuild, "harness_build should remain unset after best-effort failure")

	// Upload and commit still succeed end to end with harness_version omitted.
	require.Equal(t, http.StatusOK, manifestV2AgentPut(t, srv, prepResp.Upload.URL, agentTok, comp, prepResp.Upload.Headers).Code)
	commitRec := manifestV2AgentJSON(t, srv, http.MethodPost,
		telemetrycontract.TrajectorySegmentsCommitAgentPath(agent.ID), agentTok,
		telemetrycontract.TrajectorySegmentCommitRequest{SegmentID: prepResp.SegmentID})
	require.Equal(t, http.StatusOK, commitRec.Code, commitRec.Body.String())
	var commitResp telemetrycontract.TrajectorySegmentCommitResponse
	require.NoError(t, json.Unmarshal(commitRec.Body.Bytes(), &commitResp))

	rc, _, err := loc.Download(ctx, commitResp.ManifestPath)
	require.NoError(t, err)
	mBytes, err := io.ReadAll(rc)
	require.NoError(t, rc.Close())
	require.NoError(t, err)
	var m telemetrycontract.TrajectorySegmentManifest
	require.NoError(t, json.Unmarshal(mBytes, &m))
	assert.Equal(t, "2", m.SchemaVersion)
	assert.Empty(t, m.HarnessVersion)
	manifestV2AssertDigest(t, m)
}
