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
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/wsclient"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func assertNoUnsafeTerminalRunes(t *testing.T, s string, allowMultiline bool) {
	t.Helper()
	for _, r := range s {
		if allowMultiline && (r == '\n' || r == '\t') {
			continue
		}
		assert.False(t, unsafeTextRune(r), "unexpected unsafe rune %U in %q", r, s)
	}
}

func TestFormatCLIError_SanitizesHubErrors(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })

	hostileAPI := &apiclient.APIError{
		StatusCode: 400,
		Code:       "invalid_request",
		Message:    "bad \x1b[31mred\x1b[0m \x1b]52;c;aGk=\x07 \rspoof\t\u009b2J\x7f\u202eevil\u2066iso\u2069 https://alice:s3cret@hub.example.com/a",
		RequestID:  "req-\x1b]0;title\x07-1",
	}

	t.Run("direct APIError non-terminal", func(t *testing.T) {
		out := formatCLIError(f, hostileAPI)
		assertNoUnsafeTerminalRunes(t, out, true)
		assert.NotContains(t, out, "s3cret")
		assert.Contains(t, out, "https://alice:xxxxx@hub.example.com/a")
		assert.Contains(t, out, "\uFFFD[31mred\uFFFD[0m")
		assert.Contains(t, out, "\uFFFD]52;c;aGk=\uFFFD")
		assert.Contains(t, out, "\uFFFDspoof\t\uFFFD2J\uFFFD\uFFFDevil\uFFFDiso\uFFFD")
		assert.Contains(t, out, "req-\uFFFD]0;title\uFFFD-1")
	})

	t.Run("direct APIError terminal banner preserves only banner ANSI", func(t *testing.T) {
		banner := formatCLIErrorBanner(hostileAPI)
		prefix := "\n" + util.BgRed + util.White + util.Bold + "Error: "
		suffix := util.Reset + "\n\n"
		require.True(t, strings.HasPrefix(banner, prefix), "banner=%q", banner)
		require.True(t, strings.HasSuffix(banner, suffix), "banner=%q", banner)
		body := strings.TrimSuffix(strings.TrimPrefix(banner, prefix), suffix)
		assertNoUnsafeTerminalRunes(t, body, true)
		assert.NotContains(t, body, "\x1b")
		assert.Contains(t, body, "\uFFFD[31mred\uFFFD[0m")
		assert.Contains(t, body, "\uFFFD]52;c;aGk=\uFFFD")
		assert.Contains(t, body, "\uFFFDevil")
	})

	t.Run("wrapped APIError preserves local hint newlines", func(t *testing.T) {
		wrapped := fmt.Errorf("get artifact: %w\nThe artifact does not exist.", hostileAPI)
		out := formatCLIError(f, wrapped)
		assertNoUnsafeTerminalRunes(t, out, true)
		assert.Contains(t, out, "\nThe artifact does not exist.\n")
		assert.Contains(t, out, "\uFFFD]52;c;aGk=\uFFFD")
	})

	t.Run("wrapHubError sanitizes hub error text", func(t *testing.T) {
		wrapped := wrapHubError(hostileAPI)
		out := formatCLIError(f, wrapped)
		assertNoUnsafeTerminalRunes(t, out, true)
		assert.Contains(t, out, "\uFFFD]52;c;aGk=\uFFFD")
		assert.NotContains(t, out, "s3cret")
	})

	t.Run("non-APIError hubclient errors are sanitized", func(t *testing.T) {
		cases := []struct {
			name string
			err  error
		}{
			{
				name: "WorkspaceMigrationPreflightError",
				err:  &hubclient.WorkspaceMigrationPreflightError{Code: "blocked\x1b[2J\u202e"},
			},
			{
				name: "PricingImportValidationError",
				err:  &hubclient.PricingImportValidationError{Message: "bad pricing\x1b]52;c;aGk=\x07\rspoof"},
			},
			{
				name: "LaunchNotRunningError",
				err: &hubclient.LaunchNotRunningError{
					Outcome: hubclient.LaunchOutcome{
						Agent:   &hubclient.Agent{Name: "agent-1"},
						Message: "failed \x1b[31mboom\x1b[0m\u202e",
					},
				},
			},
			{
				name: "RuleProposalSubmittedError",
				err: &hubclient.RuleProposalSubmittedError{
					Response: hubclient.RuleProposalSubmitResponse{
						Proposal: hubclient.RuleProposalView{ID: "prop-\x1b]0;pwn\x07"},
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				out := formatCLIError(f, tc.err)
				assertNoUnsafeTerminalRunes(t, out, true)
				assert.Contains(t, out, "\uFFFD")
			})
		}
	})

	t.Run("hub CLI wrapper errors are sanitized in terminal banner", func(t *testing.T) {
		extractBannerBody := func(t *testing.T, err error) string {
			t.Helper()
			banner := formatCLIErrorBanner(err)
			prefix := "\n" + util.BgRed + util.White + util.Bold + "Error: "
			suffix := util.Reset + "\n\n"
			require.True(t, strings.HasPrefix(banner, prefix), "banner=%q", banner)
			require.True(t, strings.HasSuffix(banner, suffix), "banner=%q", banner)
			return strings.TrimSuffix(strings.TrimPrefix(banner, prefix), suffix)
		}

		cases := []struct {
			name            string
			err             error
			expectMultiline bool
		}{
			{
				name: "incompleteCreateError",
				err: incompleteCreateError("a1", &apiclient.APIError{
					StatusCode: 409,
					Message:    "bad \x1b]52;c;aGk=\x07\u202e",
					Details: map[string]any{
						"template": "t\x1b[31m",
						"task":     "k\rspoof",
					},
				}),
				expectMultiline: true,
			},
			{
				name: "newLaunchFailedError without LaunchInfo",
				err: newLaunchFailedError("a1", &hubclient.Agent{
					Message:  "boom \x1b[2J\u202e",
					Template: "tpl\x07",
				}),
				expectMultiline: true,
			},
			{
				name: "newLaunchFailedError with LaunchInfo",
				err: newLaunchFailedError("a1", &hubclient.Agent{
					Message:  "boom \x1b[2J\u202e",
					Template: "tpl\x07",
					Launch: &hubclient.AgentLaunch{
						Kind:  "create",
						Error: "launch_err\x1b[31m",
						Cause: "cause\u009b2J",
					},
					AppliedConfig: &hubclient.AgentConfig{
						Task: "task\rspoof",
					},
				}),
				expectMultiline: true,
			},
			{
				name: "handleWorkspaceMigrationError preflight blocked",
				err: handleWorkspaceMigrationError(
					&hubclient.WorkspaceMigrationPreflightError{Code: "blocked\x1b[2J\u202e"},
					false,
					&bytes.Buffer{},
					false,
				),
			},
			{
				name: "workspaceMigrationExitError failed state",
				err:  newWorkspaceMigrationExitError(exitCodeMigrationFailed, "workspace migration failed (err\x1b]0;pwn\x07\u202e)", false),
			},
			{
				name: "describeAttachClose PTYCloseError",
				err: describeAttachClose(&wsclient.PTYCloseError{
					Code:   4500,
					Reason: "bye \x1b]0;pwn\x07\u202e",
				}, "a1"),
				expectMultiline: true,
			},
			{
				name: "describeAttachClose PTYReconnectError wrapping PTYPreflightError",
				err: describeAttachClose(&wsclient.PTYReconnectError{
					Close: &wsclient.PTYCloseError{Code: 4503, Reason: "orig \x1b[31m"},
					Err: &wsclient.PTYPreflightError{
						Status:  503,
						Code:    "code\x07",
						Reason:  "reason\u202e",
						Message: "refused \x1b]52;c;aGk=\x07",
					},
				}, "a1"),
				expectMultiline: true,
			},
			{
				name: "describeAttachPreflight PTYPreflightError",
				err: describeAttachPreflight(&wsclient.PTYPreflightError{
					Status:  503,
					Code:    "runtime_attach_unsupported\x1b[2J",
					Reason:  "agent_pty_unavailable\u202e",
					Message: "no pty \x1b]0;pwn\x07",
				}, "a1"),
				expectMultiline: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				require.Error(t, tc.err)
				body := extractBannerBody(t, tc.err)
				assertNoUnsafeTerminalRunes(t, body, true)
				assert.NotContains(t, body, "\x1b")
				assert.Contains(t, body, "\uFFFD")
				if tc.expectMultiline {
					assert.Contains(t, body, "\n")
				}
			})
		}
	})

	t.Run("arbitrary error is fail-closed sanitized by default", func(t *testing.T) {
		banner := formatCLIErrorBanner(errors.New("raw \x1b[31mred\x1b[0m \x1b]52;c;aGk=\x07\u202e"))
		prefix := "\n" + util.BgRed + util.White + util.Bold + "Error: "
		suffix := util.Reset + "\n\n"
		body := strings.TrimSuffix(strings.TrimPrefix(banner, prefix), suffix)
		assertNoUnsafeTerminalRunes(t, body, true)
		assert.NotContains(t, body, "\x1b")
		assert.Contains(t, body, "\uFFFD[31mred\uFFFD[0m")
	})

	t.Run("preformattedCLIError keeps local ANSI on terminal and strips on non-terminal", func(t *testing.T) {
		styled := &preformattedCLIError{msg: util.Yellow + "boom" + util.Reset}
		assert.Contains(t, formatCLIErrorBanner(styled), util.Yellow+"boom"+util.Reset)
		assert.Equal(t, "\nError: boom\n\n", formatCLIError(f, styled))
	})

	t.Run("checkAgentContainerContext sanitizes endpoint inside preformatted banner", func(t *testing.T) {
		t.Setenv("SCION_HOST_UID", "1000")
		t.Setenv("SCION_NETWORK_MODE", "")
		_ = os.Unsetenv("SCION_NETWORK_MODE")
		t.Setenv("SCION_HUB_ENDPOINT", "http://localhost:9810/\u202eevil\u009b2J")
		origHubEndpoint := hubEndpoint
		hubEndpoint = ""
		t.Cleanup(func() { hubEndpoint = origHubEndpoint })

		err := checkAgentContainerContext(&cobra.Command{Use: "start"})
		require.Error(t, err)
		var pre *preformattedCLIError
		require.True(t, errors.As(err, &pre))
		assert.NotContains(t, err.Error(), "\u202e")
		assert.NotContains(t, err.Error(), "\u009b")
		assert.Contains(t, err.Error(), "\uFFFDevil\uFFFD2J")
		out := formatCLIError(f, err)
		assertNoUnsafeTerminalRunes(t, out, true)
	})
}

func TestSiblingErrorPrinters_SanitizeControlAndBidiChars(t *testing.T) {
	hostileAPI := &apiclient.APIError{
		StatusCode: 502,
		Code:       "bad_gateway",
		Message:    "hub \x1b[31mred\x1b[0m \x1b]52;c;aGk=\x07\r\nnext\u009b2J\x7f\u202eevil https://tok3n@hub.example.com/x",
	}

	t.Run("reportPlainError", func(t *testing.T) {
		var buf bytes.Buffer
		reportPlainError(&buf, hostileAPI)
		line := strings.TrimSuffix(buf.String(), "\n")
		assertNoUnsafeTerminalRunes(t, line, false)
		assert.NotContains(t, line, "tok3n")
		assert.Contains(t, line, "https://xxxxx@hub.example.com/x")
		assert.Contains(t, line, "hub red \uFFFD]52;c;aGk=\uFFFD next\uFFFD2J\uFFFD\uFFFDevil")
	})

	t.Run("reportSSHError", func(t *testing.T) {
		var buf bytes.Buffer
		reportSSHError(&buf, hostileAPI)
		line := strings.TrimSuffix(buf.String(), "\n")
		assertNoUnsafeTerminalRunes(t, line, false)
		assert.NotContains(t, line, "tok3n")
		assert.Contains(t, line, "https://xxxxx@hub.example.com/x")
		assert.Contains(t, line, "hub red \uFFFD]52;c;aGk=\uFFFD next\uFFFD2J\uFFFD\uFFFDevil")
	})

	t.Run("sshOneLine", func(t *testing.T) {
		line := sshOneLine(hostileAPI.Error())
		assertNoUnsafeTerminalRunes(t, line, false)
		assert.NotContains(t, line, "tok3n")
		assert.Contains(t, line, "https://xxxxx@hub.example.com/x")
		assert.Contains(t, line, "hub red \uFFFD]52;c;aGk=\uFFFD next\uFFFD2J\uFFFD\uFFFDevil")
	})
}
