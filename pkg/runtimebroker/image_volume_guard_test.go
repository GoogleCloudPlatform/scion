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

// Goal: Exercise the broker's image volume refusals across launch paths.
// Why: Operator defaults may introduce errors after request validation.
// Invariants: Never relay raw configuration, runtime internals or wrapper text.
package runtimebroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokercontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Goal: Distinguish invalid OCI configuration from unsupported runtimes.
// Why: A 400 control_path_mount on a malformed reference misleads operators.
// Invariants: Include neither the image reference nor untrusted field values.
func TestImageVolumeRequestRefusal(t *testing.T) {
	for _, tc := range []struct {
		kind  string
		vol   api.VolumeMount
		cause error
		code  string
	}{
		{"kubernetes", api.VolumeMount{Type: " Image ", Source: "private.example/cli:v1", Target: "/workspace", ReadOnly: true}, runtime.ErrInvalidVolumeConfig, ErrCodeValidationError},
		{"k8s", api.VolumeMount{Type: "image", Source: "private.example/cli:v1", Target: "/tools", ReadOnly: true, PullPolicy: "private-policy"}, runtime.ErrInvalidVolumeConfig, ErrCodeValidationError},
		{"cloudrun", api.VolumeMount{Type: "gcs", Bucket: "private-bucket", Target: "/data", PullPolicy: "Always"}, runtime.ErrInvalidVolumeConfig, ErrCodeValidationError},
		{"substrate", api.VolumeMount{Type: "image", Source: "private.example/cli:v1", Target: "/tools", ReadOnly: true}, runtime.ErrUnsupportedVolumeType, api.LaunchCodeUnsupportedVolumeType},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			err := checkRequestVolumes(tc.kind, nil, []api.VolumeMount{tc.vol})
			if !errors.Is(err, tc.cause) || volumeRefusalCode(err) != tc.code {
				t.Fatalf("checkRequestVolumes = %v, want %v classified as %s", err, tc.cause, tc.code)
			}
			w := httptest.NewRecorder()
			writeControlPathRefusal(w, fmt.Errorf("private context: %w", err))
			if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), "private") || decodeErrorCode(t, w.Body) != tc.code {
				t.Fatalf("response = %d %s, want safe HTTP 400 %s", w.Code, w.Body, tc.code)
			}
		})
	}
}

// Goal: Keep the Pod creation step on a volume collision.
// Why: The generic configuration refusal must not override a typed launch failure.
// Invariants: Only fixed client-facing text can accompany the failure.
func TestImageVolumePodFailureStep(t *testing.T) {
	failure := &runtime.LaunchFailure{
		Code: api.LaunchCodeContainerConfig, Step: api.LaunchStepPodCreate,
		Err: fmt.Errorf("private mount: %w", runtime.ErrInvalidVolumeConfig),
	}
	code, step, msg := classifyStartError(t.Context(), failure, "", api.LaunchStepLaunching, store.LaunchKindCreate)
	if code != api.LaunchCodeContainerConfig || step != api.LaunchStepPodCreate || msg != launchFailureText[code] {
		t.Fatalf("pod collision: got %q %q %q", code, step, msg)
	}
}

// Goal: Preserve safe typed responses when merged volumes fail inside Start.
// Why: Create, start, restart and asynchronous launch have separate handlers.
// Invariants: Keep start-attempt metadata and the experiment identifier.
func TestImageVolumeStartRefusal(t *testing.T) {
	for _, tc := range []struct {
		cause                  error
		status                 int
		code, launchCode, text string
	}{
		{runtime.ErrInvalidVolumeConfig, http.StatusBadRequest, ErrCodeValidationError, api.LaunchCodeContainerConfig, "pull_policy"},
		{runtime.ErrUnsupportedVolumeType, http.StatusBadRequest, api.LaunchCodeUnsupportedVolumeType, api.LaunchCodeUnsupportedVolumeType, "not supported"},
		{agent.ErrOCIImageVolumesDisabled, http.StatusPreconditionFailed, "experiment_disabled", api.LaunchCodeContainerConfig, experiments.K8sOCIImageVolumes},
	} {
		t.Run(tc.code, func(t *testing.T) {
			err := fmt.Errorf("private image at /private/host/path: %w", tc.cause)
			code, _, msg := classifyStartError(context.Background(), err, "", "", store.LaunchKindCreate)
			if code != tc.launchCode || !strings.Contains(msg, tc.text) || strings.Contains(msg, "private") {
				t.Fatalf("async = %s %q, want safe %s mentioning %q", code, msg, tc.launchCode, tc.text)
			}
			for _, op := range []struct{ path, body string }{
				{"/api/v1/agents", `{"name":"v1","id":"id-v1","slug":"v1","requestId":"req-v1","config":{"template":"none"}}`},
				{"/api/v1/agents/v2/start", `{"runId":"run-v2"}`},
				{"/api/v1/agents/v3/restart", `{"runId":"run-v3"}`},
			} {
				srv, _, _ := dispatchTestEnv(t, true)
				srv.manager = &unusableManager{at: "start", err: err}
				status, body := postJSON(t, srv, op.path, op.body)
				var resp ErrorResponse
				if json.Unmarshal([]byte(body), &resp) != nil || status != tc.status || resp.Error.Code != tc.code || !strings.Contains(resp.Error.Message, tc.text) || strings.Contains(body, "private") {
					t.Fatalf("%s: got %d %s, want safe %d %s mentioning %q", op.path, status, body, tc.status, tc.code, tc.text)
				}
				if op.path != "/api/v1/agents" && resp.Error.Details[api.BrokerErrorDetailStartAttempted] != true {
					t.Errorf("%s: missing start-attempt metadata: %s", op.path, body)
				}
				if tc.cause == agent.ErrOCIImageVolumesDisabled && resp.Error.Details["experiment"] != experiments.K8sOCIImageVolumes {
					t.Errorf("%s: missing experiment: %s", op.path, body)
				}
			}
		})
	}
}

// Goal: Preserve the original control-path diagnostic for configured volumes.
// Why: Unwrapping directly to the cause loses the volume index and target.
// Invariants: Retain the safe context, but never expose unrelated wrappers.
func TestImageVolumeGuard_LegacyControlPathMessage(t *testing.T) {
	global, _ := controlPathTestHome(t)
	for _, target := range []string{"/data", "/workspace"} {
		err := checkRequestVolumes("docker", []api.VolumeMount{{Type: "gcs", Bucket: "tools", Target: "/tools"}, {Source: global, Target: target}})
		if !errors.Is(err, brokercontrol.ErrControlPathMount) {
			t.Fatalf("checkRequestVolumes(%s) = %v, want a control-path refusal", target, err)
		}
		w := httptest.NewRecorder()
		writeControlPathRefusal(w, fmt.Errorf("private wrapper: %w", err))
		var resp ErrorResponse
		if decodeErr := json.Unmarshal(w.Body.Bytes(), &resp); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		prefix := "volumes[1] (target " + target + "): "
		if w.Code != http.StatusBadRequest || resp.Error.Code != brokercontrol.ErrorCode || !strings.HasPrefix(resp.Error.Message, prefix) || resp.Error.Message != err.Error() {
			t.Errorf("%s: got %d %s, want original 400 refusal %q", target, w.Code, w.Body, err)
		}
	}
}

// Goal: Preserve actionable image-volume failures on synchronous and async launches.
// Why: A generic container or NFS failure must not get OCI-specific guidance.
// Invariants: Unknown pairs do not match and never expose backend error text.
func TestImageVolumeKubernetesFailure(t *testing.T) {
	for _, tc := range []struct {
		code, step, reason string
		image              bool
	}{
		{api.LaunchCodeContainerConfig, api.LaunchStepPodCreate, api.ImageVolumeRejected, true},
		{api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, api.ImageVolumeMountFailed, true},
		{api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, api.ImageVolumePullFailed, true},
		{api.LaunchCodeContainerConfig, api.LaunchStepPodCreate, api.ImageVolumeMountFailed, false},
		{api.LaunchCodeVolumeMountFailed, api.LaunchStepContainerCreate, "FailedMount", false},
	} {
		t.Run(tc.code+"/"+tc.reason, func(t *testing.T) {
			failure := &runtime.LaunchFailure{Code: tc.code, Step: tc.step, Reason: tc.reason, Err: errors.New("private.example.org/cli:v1")}
			err := fmt.Errorf("private context: %w", failure)
			code, step, message := classifyStartError(t.Context(), err, "", api.LaunchStepLaunching, store.LaunchKindStart)
			label := launchFailureText[tc.code] + " (" + tc.reason + ")"
			if code != tc.code || step != tc.step || !strings.HasPrefix(message, label) || strings.Contains(message, "private") {
				t.Fatalf("async = %q %q %q, want %q %q and safe message starting with %q", code, step, message, tc.code, tc.step, label)
			}
			w := httptest.NewRecorder()
			written := writeVolumeStartRefusal(w, err, map[string]any{api.BrokerErrorDetailStartAttempted: true})
			if !tc.image {
				if written || w.Body.Len() != 0 || message != label {
					t.Fatalf("unexpected image-specific handling: HTTP %s, async %q", w.Body, message)
				}
				return
			}
			var resp ErrorResponse
			if !written || w.Code != http.StatusUnprocessableEntity || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Error.Code != tc.code || strings.Contains(w.Body.String(), "private") {
				t.Fatalf("HTTP %d %s, want safe 422 %q", w.Code, w.Body, tc.code)
			}
			if resp.Error.Message == "" || resp.Error.Message != api.ImageVolumeFailureHint(tc.code, tc.reason) || !strings.Contains(message, resp.Error.Message) || resp.Error.Details[api.BrokerErrDetailReason] != tc.reason || resp.Error.Details[api.BrokerErrorDetailStartAttempted] != true {
				t.Errorf("missing shared hint or failure metadata: HTTP %s, async %q", w.Body, message)
			}
		})
	}
}
