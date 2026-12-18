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

package cmd

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

// hubRelayedBrokerMessage is the message the Hub sends (as a 502
// runtime_error) when the runtime broker rejects a create or start: the
// broker's raw body, with the trailing newline its JSON encoder writes.
func hubRelayedBrokerMessage(status int, body string) string {
	return fmt.Sprintf("Failed to dispatch to runtime broker: runtime broker returned error %d: %s\n", status, body)
}

const missingFileBrokerBody = `{"error":{"code":"template_error","message":"Failed to create agent: a template or harness-config file is missing on this broker. Re-sync the template or harness-config to the Hub; if the Hub uses local storage, make sure it serves those files over HTTP rather than as local file paths.","details":{"cause":"file_not_found","file":"settings.json"}}}`

// TestWrapHubError_BrokerFailureCategories covers ptone/scion#3323: a broker
// failure relayed by the Hub is shown as a short category, never with the
// broker's raw body or the hub-check hint.
func TestWrapHubError_BrokerFailureCategories(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		want       []string
		notContain []string
	}{
		{
			name:   "missing template file",
			status: 422,
			body:   missingFileBrokerBody,
			want: []string{
				`a template or harness-config file is missing on the runtime broker (file "settings.json")`,
				"re-sync the template or harness-config to the Hub",
				"broker code: template_error", "broker status: 422", "request: req-123",
			},
			notContain: []string{"local file paths", `"details"`},
		},
		{
			name:       "container create failure",
			status:     500,
			body:       `{"error":{"code":"runtime_error","message":"Failed to create agent: secret internal detail"}}`,
			want:       []string{"container runtime operation failed", "broker code: runtime_error"},
			notContain: []string{"secret internal detail", "Failed to create agent"},
		},
		{
			name:   "runtime unavailable",
			status: 503,
			body:   `{"error":{"code":"runtime_unavailable","message":"x"}}`,
			want:   []string{"container runtime is not available on the runtime broker"},
		},
		{
			name:       "reload unconfirmed",
			status:     502,
			body:       `{"error":{"code":"reload_unconfirmed","message":"raw broker text"}}`,
			want:       []string{"the running agent did not confirm the reload", "broker code: reload_unconfirmed"},
			notContain: []string{"raw broker text"},
		},
		{
			name:   "non-JSON body",
			status: 500,
			body:   `<html>proxy error</html>`,
			want:   []string{"unrecognized error (status 500)"},
		},
		{
			name:   "local worktree refused shows the reason",
			status: 409,
			body: `{"error":{"code":"local_worktree_refused","message":"m","details":{"reason":"cannot create a local worktree for this agent: ` +
				`the project's checkout at /home/u/r has origin https://example.com/acme/other.git, but the hub project's repository is ` +
				`https://example.com/acme/widgets.git; point origin at the hub project's repository, or link this checkout as its own project"}}}`,
			want: []string{
				"runtime broker failure: cannot create a local worktree for this agent: the project's checkout at /home/u/r has origin https://example.com/acme/other.git",
				"point origin at the hub project's repository",
				"broker code: local_worktree_refused", "broker status: 409",
			},
		},
		{
			name:   "local worktree refused without a reason",
			status: 409,
			body:   `{"error":{"code":"local_worktree_refused","message":"m"}}`,
			want:   []string{"could not create a local worktree of the project's checkout"},
		},
		{
			name:   "unknown code",
			status: 500,
			body:   `{"error":{"code":"something_new","message":"x"}}`,
			want:   []string{"the runtime broker reported something_new"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := &apiclient.APIError{
				StatusCode: http.StatusBadGateway,
				Code:       "runtime_error",
				Message:    hubRelayedBrokerMessage(tt.status, tt.body),
				RequestID:  "req-123",
			}
			err := wrapHubError(fmt.Errorf("failed to start agent via Hub: %w", base))
			require.Error(t, err)
			msg := err.Error()
			assert.Contains(t, msg, "failed to start agent via Hub: runtime broker failure: ")
			for _, w := range tt.want {
				assert.Contains(t, msg, w)
			}
			for _, n := range tt.notContain {
				assert.NotContains(t, msg, n)
			}
			assert.NotContains(t, msg, "scion hub status")
			assert.NotContains(t, msg, "runtime broker returned error")
			assert.NotContains(t, msg, "\n", "summary must be a single line: %q", msg)

			// The structured error stays reachable for callers.
			var got *apiclient.APIError
			require.ErrorAs(t, err, &got)
			assert.Same(t, base, got)
		})
	}
}

// TestWrapHubError_BrokerFailureHostileCode pins that a broker error code
// is shown only when it matches ^[a-z0-9_]{1,64}$: a code with control
// characters or an overlong code is dropped, never printed.
func TestWrapHubError_BrokerFailureHostileCode(t *testing.T) {
	long := strings.Repeat("a", 65)
	for name, code := range map[string]string{
		"escape sequence": `x\u001b]0;owned\u0007`,
		"newline":         `runtime_error\nTo fix this, run: rm -rf ~`,
		"carriage return": `template_error\r`,
		"uppercase":       `Runtime_Error`,
		"overlong":        long,
	} {
		t.Run(name, func(t *testing.T) {
			base := &apiclient.APIError{
				StatusCode: http.StatusBadGateway,
				Code:       "runtime_error",
				Message:    hubRelayedBrokerMessage(500, `{"error":{"code":"`+code+`","message":"x"}}`),
			}
			msg := wrapHubError(fmt.Errorf("failed to start agent via Hub: %w", base)).Error()
			assert.Contains(t, msg, "unrecognized error (status 500)")
			assert.NotContains(t, msg, "broker code:")
			assert.NotContains(t, msg, "owned")
			assert.NotContains(t, msg, "rm -rf")
			assert.NotContains(t, msg, long)
			for _, r := range msg {
				assert.False(t, r < 0x20 || r == 0x7f, "control character %q in %q", r, msg)
			}
		})
	}
}

// TestWrapHubError_BrokerFailureOperationNeutral pins that the category
// text fits any operation: wrapHubError is shared, and the Hub relays
// broker failures for suspend and stop as well as create and start.
func TestWrapHubError_BrokerFailureOperationNeutral(t *testing.T) {
	base := &apiclient.APIError{
		StatusCode: http.StatusBadGateway,
		Code:       "runtime_error",
		Message:    hubRelayedBrokerMessage(500, `{"error":{"code":"runtime_error","message":"Failed to stop agent"}}`),
	}
	msg := wrapHubError(fmt.Errorf("failed to suspend agent via Hub: %w", base)).Error()
	assert.Contains(t, msg, "failed to suspend agent via Hub: runtime broker failure: the runtime broker's container runtime operation failed")
	assert.NotContains(t, msg, "create")
	assert.NotContains(t, msg, "start")
	assert.NotContains(t, msg, "scion hub status")
}

// TestWrapHubError_PlainHub5xxKeepsHubCheckHint pins that only relayed
// broker failures lose the hint: a Hub 5xx of its own still gets it.
func TestWrapHubError_PlainHub5xxKeepsHubCheckHint(t *testing.T) {
	err := wrapHubError(apiErr(http.StatusBadGateway, "runtime_error", "Failed to dispatch to runtime broker: dial tcp: connection refused"))
	assert.Contains(t, err.Error(), testHubCheckHint)
}

// TestStartAgentViaHub_BrokerFailureCategory drives scion start's hub path
// against a Hub that relays the broker's 422 missing-file error as a 502.
func TestStartAgentViaHub_BrokerFailureCategory(t *testing.T) {
	hub := &launchMockHub{t: t, createStatus: http.StatusBadGateway, createBody: map[string]interface{}{
		"error": map[string]interface{}{
			"code":    "runtime_error",
			"message": hubRelayedBrokerMessage(422, missingFileBrokerBody),
		},
	}}
	hubCtx := setupLaunchStartTest(t, hub)
	var err error
	_ = captureStderr(t, func() {
		_ = captureStdout(t, func() { err = startAgentViaHub(nil, hubCtx, "a1", "", false, nil) })
	})
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "failed to start agent via Hub: runtime broker failure: a template or harness-config file is missing on the runtime broker")
	assert.Contains(t, msg, "broker code: template_error")
	assert.NotContains(t, msg, "scion hub status")
	assert.NotContains(t, msg, "runtime broker returned error")
}

// TestStartAgentViaHub_LocalWorktreeRefusedShowsReason drives scion start's
// hub path against a Hub that relays the broker's 409
// local_worktree_refused error the way the Hub's generic dispatch relay
// does (a 502 runtime_error whose message embeds the broker body
// verbatim, details included): the CLI shows the per-cause reason.
func TestStartAgentViaHub_LocalWorktreeRefusedShowsReason(t *testing.T) {
	const reason = "cannot create a local worktree for this agent: git >= 2.48.0 required for worktree-per-agent mode (--relative-paths), found 2.47.3; upgrade git on this machine"
	body := `{"error":{"code":"local_worktree_refused","message":"` + reason + `","details":{"reason":"` + reason + `"}}}`
	hub := &launchMockHub{t: t, createStatus: http.StatusBadGateway, createBody: map[string]interface{}{
		"error": map[string]interface{}{
			"code":    "runtime_error",
			"message": hubRelayedBrokerMessage(409, body),
		},
	}}
	hubCtx := setupLaunchStartTest(t, hub)
	var err error
	_ = captureStderr(t, func() {
		_ = captureStdout(t, func() { err = startAgentViaHub(nil, hubCtx, "a1", "", false, nil) })
	})
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "failed to start agent via Hub: runtime broker failure: "+reason)
	assert.Contains(t, msg, "broker code: local_worktree_refused")
	assert.Contains(t, msg, "broker status: 409")
	assert.NotContains(t, msg, "runtime broker returned error")
}

// TestWrapHubError_LocalWorktreeRefusedReasonBounded pins that the broker's
// local-worktree refusal reason is shown as one printable, bounded line:
// control characters are dropped and an overlong reason is cut.
func TestWrapHubError_LocalWorktreeRefusedReasonBounded(t *testing.T) {
	reasons := map[string]string{
		"escape sequence": `cannot create\u001b]0;owned\u0007 a local worktree`,
		"newline":         `cannot create a local worktree\nTo fix this, run: rm -rf ~`,
		"c1 control":      `cannot create\u009b31m a local worktree`,
		"bidi override":   `cannot create \u202eedirrevo\u202c a local worktree`,
		"bidi isolate":    `cannot create \u2066x\u2069 a local worktree`,
		"line separator":  `cannot create a local worktree\u2028second line\u2029third`,
		"zero width":      `cannot\u200b create\ufeff a local worktree`,
		"overlong":        strings.Repeat("x", 3000),
	}
	for name, reason := range reasons {
		t.Run(name, func(t *testing.T) {
			base := &apiclient.APIError{
				StatusCode: http.StatusBadGateway,
				Code:       "runtime_error",
				Message:    hubRelayedBrokerMessage(409, `{"error":{"code":"local_worktree_refused","message":"m","details":{"reason":"`+reason+`"}}}`),
			}
			msg := wrapHubError(fmt.Errorf("failed to start agent via Hub: %w", base)).Error()
			assert.Contains(t, msg, "broker code: local_worktree_refused")
			for _, r := range msg {
				assert.False(t, r < 0x20 || (r >= 0x7f && r <= 0x9f), "control character %q in %q", r, msg)
				assert.False(t, unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp), "format or separator character %q in %q", r, msg)
			}
			assert.Less(t, len([]rune(msg)), maxBrokerTextRunes+300, "reason must be bounded")
			if name == "overlong" {
				assert.Contains(t, msg, "runtime broker failure: "+strings.Repeat("x", maxBrokerTextRunes)+"...")
				assert.NotContains(t, msg, strings.Repeat("x", maxBrokerTextRunes+1))
			} else {
				assert.Contains(t, msg, "runtime broker failure: cannot")
			}
		})
	}
}

// The current Hub's relay of a broker failure: the message names the status
// and code only, and the allowlisted details are structured error details.
// These are the exact texts and details the Hub writes for the broker
// answers in pkg/hub TestDispatchCreateErrorResponse_RelaysAllowlistedDetails.
const (
	currentHubTemplateErrorMessage = "Failed to dispatch to runtime broker: runtime broker returned error 422 (template_error)"
	currentHubWorktreeMessage      = "Failed to dispatch to runtime broker: runtime broker returned error 409 (local_worktree_refused)"
	currentHubWorktreeReason       = "cannot create a local worktree for this agent: the project's checkout at /home/u/r has origin " +
		"https://example.com/acme/other.git, but the hub project's repository is https://example.com/acme/widgets.git; " +
		"point origin at the hub project's repository, or link this checkout as its own project"
)

// TestWrapHubError_CurrentHubText: the CLI reads the current Hub's text
// (status and code, no body) and its structured details, and renders the
// same categories and guidance as for an older Hub's text.
func TestWrapHubError_CurrentHubText(t *testing.T) {
	tests := []struct {
		name    string
		message string
		details map[string]interface{}
		want    []string
	}{
		{
			name:    "missing template file",
			message: currentHubTemplateErrorMessage,
			details: map[string]interface{}{"cause": "file_not_found", "file": "settings.json"},
			want: []string{
				`a template or harness-config file is missing on the runtime broker (file "settings.json")`,
				"re-sync the template or harness-config to the Hub",
				"broker code: template_error", "broker status: 422",
			},
		},
		{
			name:    "local worktree refused shows the reason",
			message: currentHubWorktreeMessage,
			details: map[string]interface{}{"reason": currentHubWorktreeReason},
			want: []string{
				"runtime broker failure: cannot create a local worktree for this agent",
				"point origin at the hub project's repository",
				"broker code: local_worktree_refused", "broker status: 409",
			},
		},
		{
			name:    "runtime error without details",
			message: "Failed to dispatch to runtime broker: runtime broker returned error 500 (runtime_error)",
			want:    []string{"container runtime operation failed", "broker code: runtime_error", "broker status: 500"},
		},
		{
			name:    "status only",
			message: "Failed to dispatch to runtime broker: runtime broker returned error 500",
			want:    []string{"unrecognized error (status 500)", "broker status: 500"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := &apiclient.APIError{
				StatusCode: http.StatusBadGateway,
				Code:       "runtime_error",
				Message:    tt.message,
				Details:    tt.details,
				RequestID:  "req-123",
			}
			msg := wrapHubError(fmt.Errorf("failed to start agent via Hub: %w", base)).Error()
			assert.Contains(t, msg, "failed to start agent via Hub: runtime broker failure: ")
			for _, w := range tt.want {
				assert.Contains(t, msg, w)
			}
			assert.NotContains(t, msg, "runtime broker returned error")
			assert.NotContains(t, msg, "scion hub status")
		})
	}
}

func TestWrapHubError_BrokerLayoutRefusalPassThroughAndFallback(t *testing.T) {
	cases := []struct {
		code string
		msg  string
	}{
		{
			code: api.LaunchCodePrivateStatePermissions,
			msg:  "broker state directories are group or world writable; run scion doctor on the broker host",
		},
		{
			code: api.LaunchCodeRetiredProjectLayout,
			msg:  "the project directory on this broker uses a retired layout; run scion doctor on the broker host",
		},
	}

	for _, tc := range cases {
		t.Run("relayed_412_"+tc.code, func(t *testing.T) {
			apiErr := &apiclient.APIError{
				StatusCode: http.StatusPreconditionFailed,
				Code:       tc.code,
				Message:    tc.msg,
				Details:    map[string]any{"experiment": experiments.BrokerLayoutRepair},
				RequestID:  "req-412",
			}
			wrapped := wrapHubError(fmt.Errorf("failed to start agent via Hub: %w", apiErr))
			require.Error(t, wrapped)
			text := wrapped.Error()
			assert.Contains(t, text, tc.code)
			assert.Contains(t, text, tc.msg)
			assert.Contains(t, text, "status: 412")
			assert.Contains(t, text, "request: req-412")
			assert.NotContains(t, text, "the runtime broker reported")
			assert.NotContains(t, text, "scion hub status")

			var got *apiclient.APIError
			require.True(t, errors.As(wrapped, &got))
			assert.Equal(t, tc.code, got.Code)
			assert.Equal(t, http.StatusPreconditionFailed, got.StatusCode)
			assert.Equal(t, experiments.BrokerLayoutRepair, got.Details["experiment"])
		})

		t.Run("legacy_502_fallback_"+tc.code, func(t *testing.T) {
			apiErr := &apiclient.APIError{
				StatusCode: http.StatusBadGateway,
				Code:       "runtime_error",
				Message:    fmt.Sprintf("Failed to dispatch to runtime broker: runtime broker returned error 412 (%s)", tc.code),
				RequestID:  "req-502",
			}
			wrapped := wrapHubError(fmt.Errorf("failed to start agent via Hub: %w", apiErr))
			require.Error(t, wrapped)
			text := wrapped.Error()
			assert.Contains(t, text, tc.msg)
			assert.Contains(t, text, "broker code: "+tc.code)
			assert.Contains(t, text, "broker status: 412")
			assert.NotContains(t, text, "the runtime broker reported")
			assert.NotContains(t, text, "scion hub status")
		})
	}
}

func TestWrapHubError_ImageDigestRequiredPassThroughAndFallback(t *testing.T) {
	const publicMsg = `Failed to create agent: the runtime requires an agent image pinned by sha256 digest: bare image "scion-gemini-cli:latest" has no registry host`

	t.Run("relayed_422", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       api.LaunchCodeImageDigestRequired,
			Message:    publicMsg,
			RequestID:  "req-422",
		}
		wrapped := wrapHubError(fmt.Errorf("failed to create agent via Hub: %w", apiErr))
		require.Error(t, wrapped)
		text := wrapped.Error()
		assert.Contains(t, text, api.LaunchCodeImageDigestRequired)
		assert.Contains(t, text, publicMsg)
		assert.Contains(t, text, "status: 422")
		assert.Contains(t, text, "request: req-422")
		assert.NotContains(t, text, "scion hub status")
		assert.NotContains(t, text, "the runtime broker reported")
	})

	t.Run("502_fallback", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: http.StatusBadGateway,
			Code:       "runtime_error",
			Message:    fmt.Sprintf("Failed to dispatch to runtime broker: runtime broker returned error 502 (%s)", api.LaunchCodeImageDigestRequired),
			RequestID:  "req-502",
		}
		wrapped := wrapHubError(fmt.Errorf("failed to create agent via Hub: %w", apiErr))
		require.Error(t, wrapped)
		text := wrapped.Error()
		assert.Contains(t, text, "the runtime requires an agent image pinned by sha256 digest")
		assert.Contains(t, text, "broker code: "+api.LaunchCodeImageDigestRequired)
		assert.Contains(t, text, "broker status: 502")
		assert.NotContains(t, text, "the runtime broker reported")
		assert.NotContains(t, text, "scion hub status")
	})
}

func TestWrapHubError_SharedDirStorageUnconfigured(t *testing.T) {
	label := launchCodeLabel(api.LaunchCodeSharedDirStorageUnconfigured)
	t.Run("relayed_422", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       api.LaunchCodeSharedDirStorageUnconfigured,
			Message:    label,
			RequestID:  "req-sd-422",
		}
		wrapped := wrapHubError(fmt.Errorf("failed to create agent via Hub: %w", apiErr))
		require.Error(t, wrapped)
		text := wrapped.Error()
		assert.Contains(t, text, api.LaunchCodeSharedDirStorageUnconfigured)
		assert.Contains(t, text, "shared_dir_storage_class")
		assert.Contains(t, text, "default_scratchpad")
		assert.Contains(t, text, "status: 422")
	})
	t.Run("502_fallback", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: http.StatusBadGateway,
			Code:       "runtime_error",
			Message:    fmt.Sprintf("Failed to dispatch to runtime broker: runtime broker returned error 502 (%s)", api.LaunchCodeSharedDirStorageUnconfigured),
			RequestID:  "req-sd-502",
		}
		wrapped := wrapHubError(fmt.Errorf("failed to create agent via Hub: %w", apiErr))
		require.Error(t, wrapped)
		text := wrapped.Error()
		assert.Contains(t, text, label)
		assert.Contains(t, text, "broker code: "+api.LaunchCodeSharedDirStorageUnconfigured)
	})
}

func TestWrapHubError_WorkspaceNotPermitted(t *testing.T) {
	reasons := []string{
		api.WorkspaceNotPermittedReasonProjectPathUnresolved,
		api.WorkspaceNotPermittedReasonRootsUnresolved,
		api.WorkspaceNotPermittedReasonOutsidePermittedRoots,
		api.WorkspaceNotPermittedReasonInvalidSource,
		"",
	}
	for _, reason := range reasons {
		name := reason
		if name == "" {
			name = "no_reason"
		}
		t.Run("relayed_400_"+name, func(t *testing.T) {
			details := map[string]interface{}(nil)
			if reason != "" {
				details = map[string]interface{}{api.BrokerErrDetailReason: reason}
			}
			apiErr := &apiclient.APIError{
				StatusCode: http.StatusBadRequest,
				Code:       api.LaunchCodeWorkspaceNotPermitted,
				Message:    api.WorkspaceNotPermittedMessage(reason),
				Details:    details,
				RequestID:  "req-ws-400",
			}
			wrapped := wrapHubError(fmt.Errorf("failed to create agent via Hub: %w", apiErr))
			require.Error(t, wrapped)
			text := wrapped.Error()
			assert.Contains(t, text, api.LaunchCodeWorkspaceNotPermitted)
			assert.Contains(t, text, api.WorkspaceNotPermittedMessage(reason))
			assert.Contains(t, text, "status: 400")
		})
		t.Run("502_fallback_"+name, func(t *testing.T) {
			details := map[string]interface{}(nil)
			if reason != "" {
				details = map[string]interface{}{api.BrokerErrDetailReason: reason}
			}
			apiErr := &apiclient.APIError{
				StatusCode: http.StatusBadGateway,
				Code:       "runtime_error",
				Message:    fmt.Sprintf("Failed to dispatch to runtime broker: runtime broker returned error 400 (%s)", api.LaunchCodeWorkspaceNotPermitted),
				Details:    details,
				RequestID:  "req-ws-502",
			}
			wrapped := wrapHubError(fmt.Errorf("failed to create agent via Hub: %w", apiErr))
			require.Error(t, wrapped)
			text := wrapped.Error()
			assert.Contains(t, text, api.WorkspaceNotPermittedMessage(reason))
			assert.Contains(t, text, "broker code: "+api.LaunchCodeWorkspaceNotPermitted)
		})
	}
}
