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
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// TestHubClientTag_RequestAndAuditLogs verifies design §4.5 and §9 C step 5:
// a Hub request carrying X-Scion-Client (such as "mcp") records a sanitised,
// length-capped client tag in both the Hub request log and the scion.audit
// decision audit event, and hostile header values are sanitised rather than
// logged raw or allowed to break audit envelope validation.
func TestHubClientTag_RequestAndAuditLogs(t *testing.T) {
	auditCapture := &decisionLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(auditCapture))
	s := newBareTestStore(t)
	srv := newTestServerFromStore(t, s, nil)
	slog.SetDefault(prev)

	reqCapture := &capturingHandler{}
	srv.SetRequestLogger(slog.New(reqCapture))

	adminID := tid("client-tag-admin")
	createTestUserWithRole(t, s, adminID, "client-tag-admin@example.com", "admin", store.SystemRoleSuperAdmin)
	ensureHubMembership(context.Background(), s, adminID)
	admin, err := s.GetUser(context.Background(), adminID)
	require.NoError(t, err)

	token, _, _, err := srv.userTokenService.GenerateTokenPair(
		admin.ID, admin.Email, admin.DisplayName, admin.Role, ClientTypeWeb,
	)
	require.NoError(t, err)

	doStopAll := func(clientHeader string, setHeader bool) string {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agents/stop-all", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if setHeader {
			req.Header.Set(logging.HeaderScionClient, clientHeader)
		}
		rr := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rr, req)
		require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
		reqID := rr.Header().Get("X-Request-ID")
		require.NotEmpty(t, reqID)
		return reqID
	}

	mcpReqID := doStopAll("mcp", true)
	hostileRaw := "mcp\r\n{\"injected\":true}\x00\x1b[31m " + strings.Repeat("x", logging.MaxClientTagBytes+40)
	hostileReqID := doStopAll(hostileRaw, true)
	allHostileReqID := doStopAll("\r\n\t\x00 \"'{}", true)
	absentReqID := doStopAll("", false)

	// Drain the async decision audit writer before inspecting captured lines.
	require.NoError(t, srv.CloseAuditWriter(context.Background()))

	findReqLog := func(reqID string) map[string]any {
		t.Helper()
		for _, rec := range reqCapture.all() {
			attrs := recordAttrs(rec)
			if attrs[logging.AttrRequestID] == reqID {
				return attrs
			}
		}
		t.Fatalf("request log line for request_id=%s not found", reqID)
		return nil
	}

	findAuditLine := func(reqID string) map[string]any {
		t.Helper()
		for _, line := range auditCapture.auditLines() {
			if line["correlation_id"] == reqID {
				return line
			}
		}
		t.Fatalf("scion.audit line for correlation_id=%s not found", reqID)
		return nil
	}

	// 1. Clean "mcp" header appears in both request log and audit event.
	mcpReqLog := findReqLog(mcpReqID)
	require.Equal(t, "mcp", mcpReqLog[logging.AttrClient])

	mcpAudit := findAuditLine(mcpReqID)
	mcpAuditReq, ok := mcpAudit["request"].(map[string]any)
	require.True(t, ok, "expected request group in audit event: %v", mcpAudit)
	require.Equal(t, "mcp", mcpAuditReq["client"])

	// 2. Hostile header is sanitised and length-capped in both logs.
	wantSanitised := logging.SanitizeClientTag(hostileRaw)
	require.NotEmpty(t, wantSanitised)
	require.LessOrEqual(t, len(wantSanitised), logging.MaxClientTagBytes)

	hostileReqLog := findReqLog(hostileReqID)
	gotReqClient, ok := hostileReqLog[logging.AttrClient].(string)
	require.True(t, ok, "expected sanitised client in request log: %v", hostileReqLog)
	require.Equal(t, wantSanitised, gotReqClient)
	require.True(t, utf8.ValidString(gotReqClient))
	require.Equal(t, -1, strings.IndexFunc(gotReqClient, unicode.IsControl))
	require.NotContains(t, gotReqClient, "\r")
	require.NotContains(t, gotReqClient, "\n")
	require.NotContains(t, gotReqClient, "\"")

	hostileAudit := findAuditLine(hostileReqID)
	hostileAuditReq, ok := hostileAudit["request"].(map[string]any)
	require.True(t, ok, "expected request group in audit event: %v", hostileAudit)
	require.Equal(t, wantSanitised, hostileAuditReq["client"])

	// 3. All-hostile or absent header omits client from both logs.
	for _, tc := range []struct {
		name  string
		reqID string
	}{
		{"all_hostile", allHostileReqID},
		{"absent", absentReqID},
	} {
		reqLog := findReqLog(tc.reqID)
		_, hasReqClient := reqLog[logging.AttrClient]
		require.False(t, hasReqClient, "%s: expected client omitted from request log, got %v", tc.name, reqLog[logging.AttrClient])

		auditLine := findAuditLine(tc.reqID)
		if auditReq, ok := auditLine["request"].(map[string]any); ok {
			_, hasAuditClient := auditReq["client"]
			require.False(t, hasAuditClient, "%s: expected request.client omitted from audit event, got %v", tc.name, auditReq["client"])
		}
	}
}
