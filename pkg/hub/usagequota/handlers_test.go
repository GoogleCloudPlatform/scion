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

package usagequota

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

type auditRecord struct {
	actor  CallerIdentity
	before *store.QuotaWeightRevision
	after  *store.QuotaWeightRevision
}

type testDeps struct {
	st          store.Store
	expEnabled  bool
	allowUpdate bool
	actor       CallerIdentity
	audits      []auditRecord
}

func (d *testDeps) Store() store.Store { return d.st }

func (d *testDeps) ExperimentEnabled(name string) bool {
	if !d.expEnabled {
		return false
	}
	return name == experiments.TokenomicsUsageLedger ||
		name == experiments.TokenomicsTokenBudgets ||
		name == experiments.TokenomicsOperationalQuotas
}

func (d *testDeps) RequireQuotaUpdate(w http.ResponseWriter, _ *http.Request) (CallerIdentity, bool) {
	if !d.allowUpdate {
		apierr.Forbidden(w)
		return CallerIdentity{}, false
	}
	return d.actor, true
}

func (d *testDeps) RecordWeightAudit(_ context.Context, actor CallerIdentity, before, after *store.QuotaWeightRevision) {
	d.audits = append(d.audits, auditRecord{actor: actor, before: before, after: after})
}

func newTestHandlers(t *testing.T) (*Handlers, *testDeps) {
	t.Helper()
	client := enttest.NewClient(t)
	st := entadapter.NewCompositeStore(client)
	d := &testDeps{
		st:          st,
		expEnabled:  true,
		allowUpdate: true,
		actor:       CallerIdentity{UserID: "admin-1", Email: "admin@example.com"},
	}
	return NewHandlers(d), d
}

func doQuotaReq(h *Handlers, method string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/v1/admin/quota-weights", bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.HandleQuotaWeights(rec, req)
	return rec
}

func TestHandleQuotaWeights_GetPutCASAndAudit(t *testing.T) {
	h, deps := newTestHandlers(t)

	// Disabled experiment -> 404.
	deps.expEnabled = false
	rec := doQuotaReq(h, http.MethodGet, nil, nil)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	deps.expEnabled = true

	// GET seeds starter revision 1 with strong ETag "1".
	rec = doQuotaReq(h, http.MethodGet, nil, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, `"1"`, rec.Header().Get("ETag"))

	var getResp QuotaWeightsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &getResp))
	assert.Equal(t, int64(1), getResp.Revision)
	assert.Equal(t, "1.000", getResp.Input)
	assert.Equal(t, "5.000", getResp.Output)
	assert.Equal(t, "0.050", getResp.CacheRead)
	assert.Equal(t, "1.250", getResp.CacheWrite)

	// Unauthorized PUT -> 403 before If-Match/body validation.
	deps.allowUpdate = false
	rec = doQuotaReq(h, http.MethodPut, []byte(`{}`), nil)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	deps.allowUpdate = true

	validBody := []byte(`{"input":"2.000","output":"6.500","cache_read":"0.100","cache_write":"1.500"}`)

	// Missing If-Match -> 428.
	rec = doQuotaReq(h, http.MethodPut, validBody, nil)
	assert.Equal(t, http.StatusPreconditionRequired, rec.Code)

	// Weak ETag -> 400.
	rec = doQuotaReq(h, http.MethodPut, validBody, map[string]string{"If-Match": `W/"1"`})
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	// Stale revision ETag -> 412.
	rec = doQuotaReq(h, http.MethodPut, validBody, map[string]string{"If-Match": `"99"`})
	assert.Equal(t, http.StatusPreconditionFailed, rec.Code)

	// Strict JSON validation errors -> 400.
	badBodies := []string{
		`{"input":"1.000","output":"5.000","cache_read":"0.050"}`,                                       // missing cache_write
		`{"input":"1.000","output":"5.000","cache_read":"0.050","cache_write":"1.250","extra":"1.000"}`, // unknown field
		`{"input":"0","output":"5.000","cache_read":"0.050","cache_write":"1.250"}`,                     // zero
		`{"input":"-1.000","output":"5.000","cache_read":"0.050","cache_write":"1.250"}`,                // negative
		`{"input":"1e2","output":"5.000","cache_read":"0.050","cache_write":"1.250"}`,                   // exponent
		`{"input":"1.0001","output":"5.000","cache_read":"0.050","cache_write":"1.250"}`,                // extra precision
		`{"input":" 1.000","output":"5.000","cache_read":"0.050","cache_write":"1.250"}`,                // whitespace
		`{"input":"1000.001","output":"5.000","cache_read":"0.050","cache_write":"1.250"}`,              // above max
	}
	for _, bad := range badBodies {
		rec = doQuotaReq(h, http.MethodPut, []byte(bad), map[string]string{"If-Match": `"1"`})
		assert.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", bad)
	}

	// Valid PUT with matching If-Match -> 200, revision 2, strong ETag "2", audit recorded.
	rec = doQuotaReq(h, http.MethodPut, validBody, map[string]string{"If-Match": `"1"`})
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, `"2"`, rec.Header().Get("ETag"))

	var putResp QuotaWeightsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &putResp))
	assert.Equal(t, int64(2), putResp.Revision)
	assert.Equal(t, "2.000", putResp.Input)
	assert.Equal(t, "6.500", putResp.Output)
	assert.Equal(t, "0.100", putResp.CacheRead)
	assert.Equal(t, "1.500", putResp.CacheWrite)

	require.Len(t, deps.audits, 1)
	assert.Equal(t, "admin-1", deps.audits[0].actor.UserID)
	assert.Equal(t, int64(1), deps.audits[0].before.Revision)
	assert.Equal(t, int64(2), deps.audits[0].after.Revision)
	assert.Equal(t, int64(1000), deps.audits[0].before.InputWeightMillis)
	assert.Equal(t, int64(2000), deps.audits[0].after.InputWeightMillis)

	// Re-using old ETag "1" now fails with 412.
	rec = doQuotaReq(h, http.MethodPut, validBody, map[string]string{"If-Match": `"1"`})
	assert.Equal(t, http.StatusPreconditionFailed, rec.Code)

	// Unsupported method -> 405.
	rec = doQuotaReq(h, http.MethodDelete, nil, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestSweepQuotaUsageDaily_PreservesOpenWeekAcrossMonthBoundary(t *testing.T) {
	ctx := context.Background()
	_, deps := newTestHandlers(t)

	// Seed an old closed day (60 days ago) and a day inside the open week crossing a month boundary.
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC) // Tuesday Dec 1 -> open week starts Mon Nov 30
	oldDay := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	openWeekDay := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	userID := uuid.NewString()
	projectID := uuid.NewString()
	agentID := uuid.NewString()
	runID := "run-sweep-1"
	_, err := deps.st.EnsureRunAttribution(ctx, &store.RunAttribution{
		RunID:         runID,
		Generation:    1,
		HubID:         "hub-1",
		ProjectID:     projectID,
		AgentID:       agentID,
		AgentSlug:     "agent-sweep-1",
		BrokerID:      "broker-1",
		BillingUserID: &userID,
		Harness:       "claude",
		HarnessConfig: "claude",
		Template:      "default",
		CreatedAt:     oldDay,
	})
	require.NoError(t, err)

	in := int64(100)
	res, err := deps.st.IngestUsageBatch(ctx, &store.UsageIngestBatchInput{
		AgentID:                  agentID,
		OperationalQuotasEnabled: true,
		Events: []*store.UsageEvent{
			{
				HubID:          "hub-1",
				EventID:        "ev-old",
				EventTS:        oldDay,
				ReceivedAt:     oldDay,
				ProjectID:      projectID,
				AgentID:        agentID,
				RunID:          runID,
				BillingUserID:  &userID,
				BrokerID:       "broker-1",
				Harness:        "claude",
				Model:          "claude-sonnet-4-6",
				ModelSource:    telemetrycontract.ModelSourceEvent,
				UsageSource:    store.UsageSourceNative,
				SourceKind:     "claude.api_request",
				SourceIdentity: telemetrycontract.SourceIdentityRequestID,
				Status:         telemetrycontract.StatusSuccess,
				TokenStatus:    telemetrycontract.TokenStatusReported,
				ProducerEpoch:  "ep-1",
				ProducerSeq:    1,
				Calls:          1,
				Input:          &in,
			},
			{
				HubID:          "hub-1",
				EventID:        "ev-open-week",
				EventTS:        openWeekDay,
				ReceivedAt:     openWeekDay,
				ProjectID:      projectID,
				AgentID:        agentID,
				RunID:          runID,
				BillingUserID:  &userID,
				BrokerID:       "broker-1",
				Harness:        "claude",
				Model:          "claude-sonnet-4-6",
				ModelSource:    telemetrycontract.ModelSourceEvent,
				UsageSource:    store.UsageSourceNative,
				SourceKind:     "claude.api_request",
				SourceIdentity: telemetrycontract.SourceIdentityRequestID,
				Status:         telemetrycontract.StatusSuccess,
				TokenStatus:    telemetrycontract.TokenStatusReported,
				ProducerEpoch:  "ep-1",
				ProducerSeq:    2,
				Calls:          1,
				Input:          &in,
			},
		},
	})
	require.NoError(t, err)
	require.Equal(t, 2, res.Accepted)

	cutoff := QuotaUsageRetentionCutoff(now, 7) // floored to 35 days = 2026-10-27
	deleted, err := deps.st.SweepQuotaUsageDaily(ctx, cutoff, 100)
	require.NoError(t, err)
	// Old day fanned out across 4 scopes (agent, project, user, user_project).
	assert.Equal(t, int64(4), deleted)

	// Old day was swept.
	oldSum, err := deps.st.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, userID, "", oldDay, oldDay.AddDate(0, 0, 1))
	require.NoError(t, err)
	assert.Equal(t, int64(0), oldSum.TotalWeightedMillis)

	// Open week day (Nov 30) was preserved.
	weekStart, weekEnd := store.UTCWeekWindow(now)
	openSum, err := deps.st.SumQuotaUsageWindow(ctx, store.UsageScopeKindUser, userID, "", weekStart, weekEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(100_000), openSum.TotalWeightedMillis)
}
