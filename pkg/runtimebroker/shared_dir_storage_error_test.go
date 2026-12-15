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

func sharedDirUnresolvedErr() error {
	lf := &runtime.LaunchFailure{
		Code: api.LaunchCodeSharedDirStorageUnconfigured,
		Step: api.LaunchStepLaunching,
		Err: fmt.Errorf("shared dir \"scratchpad\": claim ns-secret/scion-shared-secret-scratchpad does not exist: %w",
			runtime.ErrSharedDirClaimUnresolved),
	}
	return fmt.Errorf("failed to launch container: %w", fmt.Errorf("failed to create shared dir PVCs: %w", lf))
}

// Every synchronous dispatch path answers ErrSharedDirClaimUnresolved with
// 422 shared_dir_storage_unconfigured and fixed actionable text naming
// shared_dir_storage_class and default_scratchpad, without leaking namespace
// or claim names.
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
			srv.manager = &unusableManager{at: "start", err: sharedDirUnresolvedErr()}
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
			if !strings.Contains(resp.Error.Message, "shared_dir_storage_class") || !strings.Contains(resp.Error.Message, "default_scratchpad") {
				t.Errorf("message should name shared_dir_storage_class and default_scratchpad: %q", resp.Error.Message)
			}
			if strings.Contains(body, "ns-secret") || strings.Contains(body, "scion-shared-secret") {
				t.Errorf("response leaked internal namespace or claim name: %s", body)
			}
			if tc.startAttempted && resp.Error.Details[api.BrokerErrorDetailStartAttempted] != true {
				t.Errorf("expected %s=true in details, got %v", api.BrokerErrorDetailStartAttempted, resp.Error.Details)
			}
		})
	}
}

func TestClassifyStartError_SharedDirStorageUnconfigured(t *testing.T) {
	err := sharedDirUnresolvedErr()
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
		if strings.Contains(msg, "ns-secret") || strings.Contains(msg, "scion-shared-secret") {
			t.Errorf("%s: message leaked namespace or claim name: %q", kind, msg)
		}
	}
}
