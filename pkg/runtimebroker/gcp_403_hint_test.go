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

package runtimebroker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/api/googleapi"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/gcp/gcperrors"
)

func TestRuntimeFailureCause_GCPPermissionDenied(t *testing.T) {
	const sentinelBucket = "gs://secret-exchange-bucket/workspaces/a1"
	const sentinelSA = "broker-sa@secret-proj.iam.gserviceaccount.com"

	g403 := &googleapi.Error{
		Code:    http.StatusForbidden,
		Message: sentinelSA + " does not have storage.objects.get access to " + sentinelBucket,
	}
	rclone403 := fmt.Errorf("rclone sync failed: googleapi: Error 403: %s does not have storage.objects.list access to %s, forbidden", sentinelSA, sentinelBucket)
	g404 := &googleapi.Error{Code: http.StatusNotFound, Message: "not found"}

	_, code, _ := runtimeFailureCause(fmt.Errorf("failed to download workspace from GCS: %w", g403))
	if code != api.BrokerRuntimeCauseGCPPermissionDenied {
		t.Errorf("googleapi 403 cause = %q, want %q", code, api.BrokerRuntimeCauseGCPPermissionDenied)
	}

	_, code, _ = runtimeFailureCause(rclone403)
	if code != api.BrokerRuntimeCauseGCPPermissionDenied {
		t.Errorf("rclone 403 cause = %q, want %q", code, api.BrokerRuntimeCauseGCPPermissionDenied)
	}

	_, code, _ = runtimeFailureCause(g404)
	if code != "" {
		t.Errorf("googleapi 404 cause = %q, want empty", code)
	}

	if got := launchFailureCause(ErrCodeRuntimeError, rclone403); got != api.BrokerRuntimeCauseGCPPermissionDenied {
		t.Errorf("launchFailureCause(rclone403) = %q, want %q", got, api.BrokerRuntimeCauseGCPPermissionDenied)
	}
	if got := launchFailureCause(ErrCodeRuntimeError, errors.New("unrelated error")); got != "" {
		t.Errorf("launchFailureCause(unrelated) = %q, want empty", got)
	}
}

func TestWriteRuntimeOpError_GCP403RedactsBodyAndLogsHint(t *testing.T) {
	const sentinelBucket = "secret-exchange-bucket-9f2a"
	const sentinelSA = "broker-sa@secret-proj-77.iam.gserviceaccount.com"

	var logBuf bytes.Buffer
	srv := &Server{
		agentLifecycleLog: slog.New(slog.NewJSONHandler(&logBuf, nil)),
	}

	err403 := &googleapi.Error{
		Code:    http.StatusForbidden,
		Message: sentinelSA + " does not have storage.objects.get access to " + sentinelBucket,
	}

	w := httptest.NewRecorder()
	srv.writeRuntimeOpError(w, context.Background(), opDownloadWorkspace, err403, "agent_slug", "a1")

	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500: %s", w.Code, w.Body.String())
	}
	bodyStr := w.Body.String()
	if strings.Contains(bodyStr, sentinelBucket) || strings.Contains(bodyStr, sentinelSA) {
		t.Fatalf("response body leaked GCS/SA details: %s", bodyStr)
	}

	var resp ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Error.Code != ErrCodeRuntimeError {
		t.Errorf("code = %q, want %q", resp.Error.Code, ErrCodeRuntimeError)
	}
	if resp.Error.Message != failedOpText(opDownloadWorkspace) {
		t.Errorf("message = %q, want %q", resp.Error.Message, failedOpText(opDownloadWorkspace))
	}
	if got := resp.Error.Details["cause"]; got != api.BrokerRuntimeCauseGCPPermissionDenied || len(resp.Error.Details) != 1 {
		t.Errorf("details = %v, want only cause=%q", resp.Error.Details, api.BrokerRuntimeCauseGCPPermissionDenied)
	}

	var logRec map[string]any
	if err := json.Unmarshal(logBuf.Bytes(), &logRec); err != nil {
		t.Fatalf("decode log record: %v (%s)", err, logBuf.String())
	}
	if logRec["cause_code"] != api.BrokerRuntimeCauseGCPPermissionDenied {
		t.Errorf("log cause_code = %v, want %q", logRec["cause_code"], api.BrokerRuntimeCauseGCPPermissionDenied)
	}
	if logRec["gcp_403_hint"] != gcperrors.BrokerPermissionDeniedHint() {
		t.Errorf("log gcp_403_hint = %v, want %q", logRec["gcp_403_hint"], gcperrors.BrokerPermissionDeniedHint())
	}
}

func TestLogWorkspaceBootstrapFailure_LogsGCP403HintOnlyOn403(t *testing.T) {
	req := CreateAgentRequest{ID: "agent-1", ProjectID: "proj-1", RunID: "run-1"}

	t.Run("403 logs hint", func(t *testing.T) {
		var logBuf bytes.Buffer
		srv := &Server{agentLifecycleLog: slog.New(slog.NewJSONHandler(&logBuf, nil))}
		srv.logWorkspaceBootstrapFailure(req, opDownloadWorkspace, &googleapi.Error{
			Code:    http.StatusForbidden,
			Message: "Permission 'storage.objects.get' denied",
			Errors:  []googleapi.ErrorItem{{Reason: "forbidden"}},
		})

		var rec map[string]any
		if err := json.Unmarshal(logBuf.Bytes(), &rec); err != nil {
			t.Fatalf("decode log: %v", err)
		}
		if rec["gcp_403_hint"] != gcperrors.BrokerPermissionDeniedHint() {
			t.Errorf("gcp_403_hint = %v, want %q", rec["gcp_403_hint"], gcperrors.BrokerPermissionDeniedHint())
		}
		if rec["cause_code"] != api.BrokerRuntimeCauseGCPPermissionDenied {
			t.Errorf("cause_code = %v, want %q", rec["cause_code"], api.BrokerRuntimeCauseGCPPermissionDenied)
		}
	})

	t.Run("non-403 omits hint", func(t *testing.T) {
		var logBuf bytes.Buffer
		srv := &Server{agentLifecycleLog: slog.New(slog.NewJSONHandler(&logBuf, nil))}
		srv.logWorkspaceBootstrapFailure(req, opDownloadWorkspace, errors.New("connection reset"))

		var rec map[string]any
		if err := json.Unmarshal(logBuf.Bytes(), &rec); err != nil {
			t.Fatalf("decode log: %v", err)
		}
		if _, ok := rec["gcp_403_hint"]; ok {
			t.Errorf("unexpected gcp_403_hint on non-403 failure: %v", rec["gcp_403_hint"])
		}
	})
}

func TestWriteRuntimeOpError_K8sForbiddenTakesPrecedenceInLogAndResponse(t *testing.T) {
	var logBuf bytes.Buffer
	srv := &Server{
		agentLifecycleLog: slog.New(slog.NewJSONHandler(&logBuf, nil)),
	}

	// A Kubernetes Forbidden error whose message also contains PERMISSION_DENIED:
	// runtimeFailureCause classifies it as runtime_forbidden, so both the HTTP
	// response and the server log must agree on runtime_forbidden (never logging
	// gcp_permission_denied or gcp_403_hint).
	k8sErr := k8serrors.NewForbidden(
		schema.GroupResource{Resource: "pods"},
		"agent-1",
		errors.New("admission webhook denied: PERMISSION_DENIED"),
	)

	w := httptest.NewRecorder()
	srv.writeRuntimeOpError(w, context.Background(), opDownloadWorkspace, k8sErr, "agent_slug", "a1")

	var resp ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := resp.Error.Details["cause"]; got != api.BrokerRuntimeCauseForbidden {
		t.Errorf("response details.cause = %v, want %q", got, api.BrokerRuntimeCauseForbidden)
	}

	var logRec map[string]any
	if err := json.Unmarshal(logBuf.Bytes(), &logRec); err != nil {
		t.Fatalf("decode log record: %v (%s)", err, logBuf.String())
	}
	if logRec["cause_code"] != api.BrokerRuntimeCauseForbidden {
		t.Errorf("log cause_code = %v, want %q", logRec["cause_code"], api.BrokerRuntimeCauseForbidden)
	}
	if _, ok := logRec["gcp_403_hint"]; ok {
		t.Errorf("log unexpectedly included gcp_403_hint for K8s Forbidden: %v", logRec["gcp_403_hint"])
	}
}
