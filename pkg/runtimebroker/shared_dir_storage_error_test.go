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
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

func sharedDirClaimUnresolvedTestErr() error {
	return fmt.Errorf("create shared-dir PVCs: shared dir %q: claim secret-ns/scion-shared-secretproj-scratchpad does not exist: %w",
		"scratchpad", runtime.ErrSharedDirClaimUnresolved)
}

// Every synchronous dispatch path maps ErrSharedDirClaimUnresolved to HTTP 422
// shared_dir_storage_unconfigured with fixed actionable text that never leaks
// Kubernetes namespaces or PVC names.
func TestSharedDirStorageUnconfigured_DispatchPathsAnswer422(t *testing.T) {
	cases := []struct {
		name, path, body string
		startAttempted   bool
	}{
		{"create sync start", "/api/v1/agents", `{"name": "sd1", "id": "id-sd1", "slug": "sd1", "requestId": "req-sd1", "config": {"template": "none"}}`, false},
		{"start", "/api/v1/agents/sd2/start", `{"runId": "run-sd2"}`, true},
		{"restart", "/api/v1/agents/sd3/restart", `{"runId": "run-sd3"}`, true},
	}
	wantMsg := launchFailureText[api.LaunchCodeSharedDirStorageUnconfigured]
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := dispatchTestEnv(t, true)
			srv.manager = &unusableManager{at: "start", err: sharedDirClaimUnresolvedTestErr()}
			code, body := postJSON(t, srv, tc.path, tc.body)
			if code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422, got %d: %s", code, body)
			}
			var resp ErrorResponse
			if err := json.Unmarshal([]byte(body), &resp); err != nil {
				t.Fatalf("not an ErrorResponse: %v: %s", err, body)
			}
			if resp.Error.Code != api.LaunchCodeSharedDirStorageUnconfigured {
				t.Errorf("code = %q, want %q", resp.Error.Code, api.LaunchCodeSharedDirStorageUnconfigured)
			}
			if resp.Error.Message != wantMsg {
				t.Errorf("message = %q, want %q", resp.Error.Message, wantMsg)
			}
			for _, token := range []string{"server.project_storage", "shared_dir_storage_class", "project_defaults.default_scratchpad"} {
				if !strings.Contains(resp.Error.Message, token) {
					t.Errorf("message %q missing actionable token %q", resp.Error.Message, token)
				}
			}
			if strings.Contains(body, "secret-ns") || strings.Contains(body, "scion-shared-secretproj") {
				t.Errorf("response leaked namespace or claim name: %s", body)
			}
			if tc.startAttempted && resp.Error.Details[api.BrokerErrorDetailStartAttempted] != true {
				t.Errorf("expected %s=true in details, got %v", api.BrokerErrorDetailStartAttempted, resp.Error.Details)
			}
		})
	}
}

// Async launches classify ErrSharedDirClaimUnresolved with
// shared_dir_storage_unconfigured and fixed actionable text without leaking
// namespaces or PVC names.
func TestClassifyStartError_SharedDirStorageUnconfigured(t *testing.T) {
	err := sharedDirClaimUnresolvedTestErr()
	wantMsg := launchFailureText[api.LaunchCodeSharedDirStorageUnconfigured]
	for _, kind := range []string{store.LaunchKindCreate, store.LaunchKindStart} {
		code, step, msg := classifyStartError(context.Background(), err, "", api.LaunchStepLaunching, kind)
		if code != api.LaunchCodeSharedDirStorageUnconfigured {
			t.Errorf("%s: code = %q, want %q", kind, code, api.LaunchCodeSharedDirStorageUnconfigured)
		}
		if step != api.LaunchStepLaunching {
			t.Errorf("%s: step = %q, want %q", kind, step, api.LaunchStepLaunching)
		}
		if msg != wantMsg {
			t.Errorf("%s: message = %q, want %q", kind, msg, wantMsg)
		}
		if strings.Contains(msg, "secret-ns") || strings.Contains(msg, "scion-shared-secretproj") {
			t.Errorf("%s: async message leaked namespace or claim name: %q", kind, msg)
		}
	}
}
