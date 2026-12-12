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
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const imageDigestTestMessage = `the runtime requires an agent image pinned by sha256 digest: bare image "scion-gemini-cli:latest" has no registry host; configure image_registry or pass a registry-qualified image reference (e.g. registry/repo:tag or registry/repo@sha256:...)`

func imageDigestErr(status int, reason, publicMsg string) error {
	ie := runtime.NewImageDigestError(reason, status, publicMsg, errors.New("internal raw detail with /secret/path and bearer-tok-123"))
	lf := &runtime.LaunchFailure{
		Code:   api.LaunchCodeImageDigestRequired,
		Step:   api.LaunchStepLaunching,
		Reason: reason,
		Err:    ie,
	}
	return fmt.Errorf("start: %w", fmt.Errorf("run: %w", lf))
}

// Every synchronous dispatch path answers a deterministic image-digest refusal
// with 422 image_digest_required and "Failed to <op>: " plus the curated
// public message, which the hub relays verbatim.
func TestImageDigestError_DispatchPathsAnswer422(t *testing.T) {
	cases := []struct {
		name, path, body, op string
		startAttempted       bool
	}{
		{"create sync start", "/api/v1/agents", `{"name": "d1", "id": "id-d1", "slug": "d1", "requestId": "req-d1", "config": {"template": "none"}}`, "create agent", false},
		{"start", "/api/v1/agents/d2/start", `{"runId": "run-d2"}`, "start agent", true},
		{"restart", "/api/v1/agents/d3/restart", `{"runId": "run-d3"}`, "restart agent", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := dispatchTestEnv(t, true)
			srv.manager = &unusableManager{at: "start", err: imageDigestErr(http.StatusUnprocessableEntity, "BareImageName", imageDigestTestMessage)}
			code, body := postJSON(t, srv, tc.path, tc.body)
			if code != http.StatusUnprocessableEntity {
				t.Fatalf("expected 422, got %d: %s", code, body)
			}
			var resp ErrorResponse
			if err := json.Unmarshal([]byte(body), &resp); err != nil {
				t.Fatalf("not an ErrorResponse: %v: %s", err, body)
			}
			if resp.Error.Code != api.LaunchCodeImageDigestRequired {
				t.Errorf("code = %q, want %q", resp.Error.Code, api.LaunchCodeImageDigestRequired)
			}
			if want := "Failed to " + tc.op + ": " + imageDigestTestMessage; resp.Error.Message != want {
				t.Errorf("message = %q, want %q", resp.Error.Message, want)
			}
			if strings.Contains(body, "/secret/path") || strings.Contains(body, "bearer-tok-123") {
				t.Errorf("response leaked internal error details: %s", body)
			}
			if tc.startAttempted && resp.Error.Details[api.BrokerErrorDetailStartAttempted] != true {
				t.Errorf("expected %s=true in details, got %v", api.BrokerErrorDetailStartAttempted, resp.Error.Details)
			}
			if tc.op == "create agent" {
				srv.dispatchAttemptsMu.Lock()
				var marked bool
				for _, a := range srv.dispatchAttempts {
					if a.Status == dispatchAttemptFailed && a.HTTPStatus == http.StatusUnprocessableEntity && a.Error == imageDigestTestMessage {
						marked = true
					}
				}
				n := len(srv.dispatchAttempts)
				srv.dispatchAttemptsMu.Unlock()
				if !marked {
					t.Errorf("dispatch attempt (%d recorded) was not marked failed with 422 and the public message", n)
				}
			}
		})
	}
}

// A transient upstream registry error returns 502 image_digest_required so
// callers/hub treat it as an upstream failure rather than a 4xx client error.
func TestImageDigestError_TransientRegistryAnswers502(t *testing.T) {
	const msg = `the runtime requires an agent image pinned by sha256 digest: failed to contact the image registry while resolving "us-docker.pkg.dev/proj/img:v1"; retry or pass a digest-pinned image reference`
	srv, _, _ := dispatchTestEnv(t, true)
	srv.manager = &unusableManager{at: "start", err: imageDigestErr(http.StatusBadGateway, "RegistryUnavailable", msg)}
	code, body := postJSON(t, srv, "/api/v1/agents", `{"name": "d4", "id": "id-d4", "slug": "d4", "requestId": "req-d4", "config": {"template": "none"}}`)
	if code != http.StatusBadGateway {
		t.Fatalf("expected 502, got %d: %s", code, body)
	}
	var resp ErrorResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("not an ErrorResponse: %v: %s", err, body)
	}
	if resp.Error.Code != api.LaunchCodeImageDigestRequired {
		t.Errorf("code = %q, want %q", resp.Error.Code, api.LaunchCodeImageDigestRequired)
	}
	if want := "Failed to create agent: " + msg; resp.Error.Message != want {
		t.Errorf("message = %q, want %q", resp.Error.Message, want)
	}
}

// An async launch classifies an image digest failure via *runtime.LaunchFailure
// with only the fixed launchFailureText plus the ASCII reason enum — never the
// image reference or raw error details.
func TestClassifyStartError_ImageDigestRequired(t *testing.T) {
	err := imageDigestErr(http.StatusUnprocessableEntity, "TagNotFound", `the runtime requires an agent image pinned by sha256 digest: image or tag "gcr.io/secret-proj/secret-img:v1" was not found`)
	for _, kind := range []string{store.LaunchKindCreate, store.LaunchKindStart} {
		code, step, msg := classifyStartError(context.Background(), err, "", api.LaunchStepLaunching, kind)
		if code != api.LaunchCodeImageDigestRequired {
			t.Errorf("%s: code = %q, want %q", kind, code, api.LaunchCodeImageDigestRequired)
		}
		if step != api.LaunchStepLaunching {
			t.Errorf("%s: step = %q, want %q", kind, step, api.LaunchStepLaunching)
		}
		want := "the runtime requires an agent image pinned by sha256 digest (TagNotFound)"
		if msg != want {
			t.Errorf("%s: message = %q, want %q", kind, msg, want)
		}
		if strings.Contains(msg, "secret-proj") || strings.Contains(msg, "bearer-tok-123") {
			t.Errorf("%s: async message leaked image/secret: %q", kind, msg)
		}
	}
}
