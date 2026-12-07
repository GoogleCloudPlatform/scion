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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/clitime"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteMessageDeliveryStatusText(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	deliveredAt := now.Add(2 * time.Second)
	verified := true
	cmd := &cobra.Command{}
	var buf bytes.Buffer
	cmd.SetOut(&buf)

	err := writeMessageDeliveryStatusText(cmd, &hubclient.MessageDeliveryStatus{
		ID:             "msg-123",
		ConversationID: "conv-456",
		RecipientID:    "agent-789",
		RecipientKind:  "agent",
		DeliveryStatus: store.DeliveryStatusDelivered,
		DispatchState:  store.MessageDispatchDelivered,
		Verified:       &verified,
		AcceptedAt:     now,
		DeliveredAt:    &deliveredAt,
		Outcome: &store.DeliveryOutcome{
			Outcome:  "delivered",
			Stage:    "confirm",
			Verified: &verified,
			Verify:   "hook:prompt-submit",
			Attempts: 1,
		},
	})
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "ID")
	assert.Contains(t, out, "msg-123")
	assert.Contains(t, out, "DELIVERY STATUS")
	assert.Contains(t, out, "delivered")
	assert.Contains(t, out, "VERIFIED")
	assert.Contains(t, out, "true")
	assert.Contains(t, out, "hook:prompt-submit")
	assert.Contains(t, out, "DELIVERED AT")
}

func TestFormatVerifiedStatus(t *testing.T) {
	assert.Equal(t, "unverified (legacy)", formatVerifiedStatus(nil, store.DeliveryStatusDelivered))
	assert.Equal(t, "-", formatVerifiedStatus(nil, store.DeliveryStatusAccepted))
	assert.Equal(t, "-", formatVerifiedStatus(nil, store.DeliveryStatusUnconfirmed))
	assert.Equal(t, "-", formatVerifiedStatus(nil, store.DeliveryStatusFailed))
	assert.Equal(t, "-", formatVerifiedStatus(nil, store.DeliveryStatusDeferred))
	assert.Equal(t, "-", formatVerifiedStatus(nil, store.DeliveryStatusNotApplicable))
	assert.Equal(t, "-", formatVerifiedStatus(nil, ""))
	tr := true
	assert.Equal(t, "true", formatVerifiedStatus(&tr, store.DeliveryStatusDelivered))
	fa := false
	assert.Equal(t, "false", formatVerifiedStatus(&fa, store.DeliveryStatusUnconfirmed))
}

func TestFormatMessageStatusError(t *testing.T) {
	notFoundErr := &apiclient.APIError{StatusCode: http.StatusNotFound, Message: "Message not found"}
	got404 := formatMessageStatusError(notFoundErr)
	require.Error(t, got404)
	assert.Contains(t, got404.Error(), "hub.message_delivery_status")
	var unwrapped *apiclient.APIError
	assert.True(t, errors.As(got404, &unwrapped))
	assert.Equal(t, http.StatusNotFound, unwrapped.StatusCode)

	otherAPI := &apiclient.APIError{StatusCode: http.StatusInternalServerError, Message: "boom"}
	assert.Equal(t, otherAPI, formatMessageStatusError(otherAPI))

	plain := errors.New("network timeout")
	assert.Equal(t, plain, formatMessageStatusError(plain))
}

func TestMessageWaitFlagRegistrationAndParsing(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
	}{
		{"messageStatusCmd", messageStatusCmd},
		{"messageCmd", messageCmd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.cmd.Flags().Lookup("wait")
			require.NotNil(t, f, "--wait flag must be registered")
			assert.Equal(t, messageWaitDefaultSentinel, f.NoOptDefVal)
			assert.False(t, f.Hidden)

			usages := tc.cmd.Flags().FlagUsages()
			assert.NotContains(t, usages, "\x00", "FlagUsages must not contain NUL bytes (pflag uses NUL as its internal usage column marker)")
			assert.Contains(t, usages, "--wait string", "FlagUsages must render --wait flag cleanly")
		})
	}

	assert.True(t, agentAllowed["message"])
	assert.True(t, agentAllowed["message.status"])
	assert.True(t, windowsAllowed["message"])
	assert.True(t, windowsAllowed["message.status"])

	makeCmd := func(args ...string) (*cobra.Command, string, error) {
		var val string
		c := &cobra.Command{Use: "test"}
		c.Flags().StringVar(&val, "wait", "", "")
		c.Flags().Lookup("wait").NoOptDefVal = messageWaitDefaultSentinel
		err := c.ParseFlags(args)
		return c, val, err
	}

	t.Run("omitted", func(t *testing.T) {
		c, val, err := makeCmd()
		require.NoError(t, err)
		d, enabled, err := parseMessageWaitDuration(c, val)
		require.NoError(t, err)
		assert.False(t, enabled)
		assert.Zero(t, d)
	})

	t.Run("bare --wait defaults to 120s", func(t *testing.T) {
		c, val, err := makeCmd("--wait")
		require.NoError(t, err)
		d, enabled, err := parseMessageWaitDuration(c, val)
		require.NoError(t, err)
		assert.True(t, enabled)
		assert.Equal(t, 120*time.Second, d)
	})

	t.Run("explicit duration", func(t *testing.T) {
		c, val, err := makeCmd("--wait=45s")
		require.NoError(t, err)
		d, enabled, err := parseMessageWaitDuration(c, val)
		require.NoError(t, err)
		assert.True(t, enabled)
		assert.Equal(t, 45*time.Second, d)
	})

	t.Run("max 10m allowed", func(t *testing.T) {
		c, val, err := makeCmd("--wait=10m")
		require.NoError(t, err)
		d, enabled, err := parseMessageWaitDuration(c, val)
		require.NoError(t, err)
		assert.True(t, enabled)
		assert.Equal(t, 10*time.Minute, d)
	})

	t.Run("over 10m rejected", func(t *testing.T) {
		c, val, err := makeCmd("--wait=10m1s")
		require.NoError(t, err)
		_, _, err = parseMessageWaitDuration(c, val)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum")
	})

	t.Run("non-positive rejected", func(t *testing.T) {
		for _, raw := range []string{"0s", "-5s"} {
			c, val, err := makeCmd("--wait=" + raw)
			require.NoError(t, err)
			_, _, err = parseMessageWaitDuration(c, val)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "must be positive")
		}
	})

	t.Run("invalid duration rejected", func(t *testing.T) {
		c, val, err := makeCmd("--wait=notaduration")
		require.NoError(t, err)
		_, _, err = parseMessageWaitDuration(c, val)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid --wait duration")
	})
}

func withFakeWaitClock(t *testing.T) (*time.Time, *[]time.Duration) {
	t.Helper()
	origClock := messageWaitClock
	origSleep := messageWaitSleep
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	var sleeps []time.Duration
	messageWaitClock = func() time.Time { return now }
	messageWaitSleep = func(ctx context.Context, d time.Duration) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		sleeps = append(sleeps, d)
		now = now.Add(d)
		return nil
	}
	t.Cleanup(func() {
		messageWaitClock = origClock
		messageWaitSleep = origSleep
	})
	return &now, &sleeps
}

// TestMessageDeliveryWaitMatrix exercises the --wait polling loop and send+wait
// output/exit-code contract across recipient kinds, deadline timings, and error
// classes in both text and JSON modes.
func TestMessageDeliveryWaitMatrix(t *testing.T) {
	verified := true
	failReason := "agent did not become ready"

	type pollResponse struct {
		httpStatus int
		rawBody    string
		status     *hubclient.MessageDeliveryStatus
	}

	accepted := func(id, kind string) pollResponse {
		return pollResponse{
			httpStatus: http.StatusOK,
			status: &hubclient.MessageDeliveryStatus{
				ID:             id,
				ConversationID: "conv-matrix",
				RecipientKind:  kind,
				DeliveryStatus: store.DeliveryStatusAccepted,
				DispatchState:  store.MessageDispatchDispatched,
			},
		}
	}
	delivered := func(id, kind string) pollResponse {
		return pollResponse{
			httpStatus: http.StatusOK,
			status: &hubclient.MessageDeliveryStatus{
				ID:             id,
				ConversationID: "conv-matrix",
				RecipientKind:  kind,
				DeliveryStatus: store.DeliveryStatusDelivered,
				DispatchState:  store.MessageDispatchDelivered,
				Verified:       &verified,
			},
		}
	}
	failed := func(id, kind string) pollResponse {
		return pollResponse{
			httpStatus: http.StatusOK,
			status: &hubclient.MessageDeliveryStatus{
				ID:             id,
				ConversationID: "conv-matrix",
				RecipientKind:  kind,
				DeliveryStatus: store.DeliveryStatusFailed,
				DispatchState:  store.MessageDispatchFailed,
				FailureReason:  &failReason,
			},
		}
	}
	unconfirmed := func(id, kind string) pollResponse {
		return pollResponse{
			httpStatus: http.StatusOK,
			status: &hubclient.MessageDeliveryStatus{
				ID:             id,
				ConversationID: "conv-matrix",
				RecipientKind:  kind,
				DeliveryStatus: store.DeliveryStatusUnconfirmed,
				DispatchState:  store.MessageDispatchPartial,
			},
		}
	}
	deferred := func(id, kind string) pollResponse {
		return pollResponse{
			httpStatus: http.StatusOK,
			status: &hubclient.MessageDeliveryStatus{
				ID:             id,
				ConversationID: "conv-matrix",
				RecipientKind:  kind,
				DeliveryStatus: store.DeliveryStatusDeferred,
				DispatchState:  store.MessageDispatchDeferred,
			},
		}
	}
	notApplicable := func(id, kind string) pollResponse {
		return pollResponse{
			httpStatus: http.StatusOK,
			status: &hubclient.MessageDeliveryStatus{
				ID:             id,
				ConversationID: "conv-matrix",
				RecipientKind:  kind,
				DeliveryStatus: store.DeliveryStatusNotApplicable,
				DispatchState:  store.MessageDispatchNotApplicable,
			},
		}
	}
	errResp := func(code int, body string) pollResponse {
		return pollResponse{httpStatus: code, rawBody: body}
	}

	cases := []struct {
		name           string
		sendPath       string // "agent" | "conv_outbound" | "thread_outbound"
		msgID          string
		timeout        time.Duration
		pollFn         func(poll int32) pollResponse
		wantExitCode   int
		wantPolls      int32
		wantSleeps     []time.Duration
		wantErrContain string
		wantWaitError  bool
		wantDelivery   string // expected delivery.deliveryStatus in JSON when !wantWaitError
	}{
		// --- Recipient kinds ---
		{
			name:     "agent/delivered_before_deadline_full_backoff",
			sendPath: "agent",
			msgID:    "msg-agent-backoff",
			timeout:  120 * time.Second,
			pollFn: func(n int32) pollResponse {
				if n >= 6 {
					return delivered("msg-agent-backoff", "agent")
				}
				return accepted("msg-agent-backoff", "agent")
			},
			wantExitCode: 0,
			wantPolls:    6,
			wantSleeps:   []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second},
			wantDelivery: store.DeliveryStatusDelivered,
		},
		{
			name:     "conv_agent_dm/polls_and_delivers",
			sendPath: "conv_outbound",
			msgID:    "msg-conv-agent",
			timeout:  30 * time.Second,
			pollFn: func(n int32) pollResponse {
				if n >= 2 {
					return delivered("msg-conv-agent", "agent")
				}
				return accepted("msg-conv-agent", "agent")
			},
			wantExitCode: 0,
			wantPolls:    2,
			wantSleeps:   []time.Duration{1 * time.Second},
			wantDelivery: store.DeliveryStatusDelivered,
		},
		{
			name:           "conv_user_dm/stops_on_first_poll_no_sleep",
			sendPath:       "conv_outbound",
			msgID:          "msg-conv-user",
			timeout:        120 * time.Second,
			pollFn:         func(int32) pollResponse { return accepted("msg-conv-user", "user") },
			wantExitCode:   1,
			wantPolls:      1,
			wantErrContain: "tracked only for agent recipients",
			wantWaitError:  true,
		},
		{
			name:           "conv_group/empty_recipient_kind_stops_on_first_poll",
			sendPath:       "conv_outbound",
			msgID:          "msg-conv-group",
			timeout:        120 * time.Second,
			pollFn:         func(int32) pollResponse { return accepted("msg-conv-group", "") },
			wantExitCode:   1,
			wantPolls:      1,
			wantErrContain: "tracked only for agent recipients",
			wantWaitError:  true,
		},
		{
			name:           "thread/empty_recipient_kind_stops_on_first_poll",
			sendPath:       "thread_outbound",
			msgID:          "msg-thread",
			timeout:        120 * time.Second,
			pollFn:         func(int32) pollResponse { return accepted("msg-thread", "") },
			wantExitCode:   1,
			wantPolls:      1,
			wantErrContain: "tracked only for agent recipients",
			wantWaitError:  true,
		},
		// --- Timing edges ---
		{
			name:     "timing/delivered_during_final_sleep_caught_by_deadline_poll",
			sendPath: "agent",
			msgID:    "msg-final-sleep",
			timeout:  3 * time.Second,
			pollFn: func(n int32) pollResponse {
				if n >= 3 {
					return delivered("msg-final-sleep", "agent")
				}
				return accepted("msg-final-sleep", "agent")
			},
			wantExitCode: 0,
			wantPolls:    3,
			wantSleeps:   []time.Duration{1 * time.Second, 2 * time.Second},
			wantDelivery: store.DeliveryStatusDelivered,
		},
		{
			name:         "timing/never_leaves_accepted_polls_at_deadline_then_exits_4",
			sendPath:     "agent",
			msgID:        "msg-timeout",
			timeout:      3 * time.Second,
			pollFn:       func(int32) pollResponse { return accepted("msg-timeout", "agent") },
			wantExitCode: 4,
			wantPolls:    3,
			wantSleeps:   []time.Duration{1 * time.Second, 2 * time.Second},
			wantDelivery: store.DeliveryStatusAccepted,
		},
		{
			name:         "outcome/failed_exits_2",
			sendPath:     "agent",
			msgID:        "msg-failed",
			timeout:      10 * time.Second,
			pollFn:       func(int32) pollResponse { return failed("msg-failed", "agent") },
			wantExitCode: 2,
			wantPolls:    1,
			wantDelivery: store.DeliveryStatusFailed,
		},
		{
			name:     "outcome/unconfirmed_exits_3",
			sendPath: "agent",
			msgID:    "msg-partial",
			timeout:  10 * time.Second,
			pollFn: func(n int32) pollResponse {
				if n >= 2 {
					return unconfirmed("msg-partial", "agent")
				}
				return accepted("msg-partial", "agent")
			},
			wantExitCode: 3,
			wantPolls:    2,
			wantSleeps:   []time.Duration{1 * time.Second},
			wantDelivery: store.DeliveryStatusUnconfirmed,
		},
		{
			name:           "outcome/deferred_exits_5_immediately",
			sendPath:       "agent",
			msgID:          "msg-deferred",
			timeout:        120 * time.Second,
			pollFn:         func(int32) pollResponse { return deferred("msg-deferred", "agent") },
			wantExitCode:   5,
			wantPolls:      1,
			wantErrContain: "catch-up",
			wantDelivery:   store.DeliveryStatusDeferred,
		},
		{
			name:           "outcome/not_applicable_exits_5_immediately",
			sendPath:       "agent",
			msgID:          "msg-not-applicable",
			timeout:        120 * time.Second,
			pollFn:         func(int32) pollResponse { return notApplicable("msg-not-applicable", "agent") },
			wantExitCode:   5,
			wantPolls:      1,
			wantErrContain: "not_applicable",
			wantDelivery:   store.DeliveryStatusNotApplicable,
		},
		// --- Error classes ---
		{
			name:     "error/transient_503_recovers_before_deadline",
			sendPath: "agent",
			msgID:    "msg-503-recover",
			timeout:  30 * time.Second,
			pollFn: func(n int32) pollResponse {
				if n <= 2 {
					return errResp(http.StatusServiceUnavailable, `{"error":{"code":"unavailable","message":"restarting"}}`)
				}
				return delivered("msg-503-recover", "agent")
			},
			wantExitCode: 0,
			wantPolls:    3,
			wantSleeps:   []time.Duration{1 * time.Second, 2 * time.Second},
			wantDelivery: store.DeliveryStatusDelivered,
		},
		{
			name:     "error/transient_503_at_deadline_after_accepted_exits_4",
			sendPath: "agent",
			msgID:    "msg-503-after-accepted",
			timeout:  3 * time.Second,
			pollFn: func(n int32) pollResponse {
				if n == 1 {
					return accepted("msg-503-after-accepted", "agent")
				}
				return errResp(http.StatusServiceUnavailable, `{"error":{"code":"unavailable","message":"restarting"}}`)
			},
			wantExitCode: 4,
			wantPolls:    3,
			wantSleeps:   []time.Duration{1 * time.Second, 2 * time.Second},
			wantDelivery: store.DeliveryStatusAccepted,
		},
		{
			name:     "error/transient_503_with_no_prior_status_exits_1",
			sendPath: "agent",
			msgID:    "msg-503-all",
			timeout:  3 * time.Second,
			pollFn: func(int32) pollResponse {
				return errResp(http.StatusServiceUnavailable, `{"error":{"code":"unavailable","message":"restarting"}}`)
			},
			wantExitCode:   1,
			wantPolls:      3,
			wantSleeps:     []time.Duration{1 * time.Second, 2 * time.Second},
			wantErrContain: "503",
			wantWaitError:  true,
		},
		{
			name:     "error/404_experiment_off_stops_immediately_exits_1",
			sendPath: "agent",
			msgID:    "msg-404",
			timeout:  30 * time.Second,
			pollFn: func(int32) pollResponse {
				return errResp(http.StatusNotFound, `{"error":{"code":"not_found","message":"route not found"}}`)
			},
			wantExitCode:   1,
			wantPolls:      1,
			wantErrContain: "hub.message_delivery_status",
			wantWaitError:  true,
		},
		{
			name:     "error/401_unauthorized_stops_immediately_exits_1",
			sendPath: "agent",
			msgID:    "msg-401",
			timeout:  30 * time.Second,
			pollFn: func(int32) pollResponse {
				return errResp(http.StatusUnauthorized, `{"error":{"code":"unauthorized","message":"denied"}}`)
			},
			wantExitCode:  1,
			wantPolls:     1,
			wantWaitError: true,
		},
		{
			name:     "error/403_forbidden_stops_immediately_exits_1",
			sendPath: "agent",
			msgID:    "msg-403",
			timeout:  30 * time.Second,
			pollFn: func(int32) pollResponse {
				return errResp(http.StatusForbidden, `{"error":{"code":"forbidden","message":"denied"}}`)
			},
			wantExitCode:  1,
			wantPolls:     1,
			wantWaitError: true,
		},
	}

	for _, tc := range cases {
		for _, mode := range []string{"text", "json"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				orig := saveMessageTestState()
				defer orig.restore()
				_, sleeps := withFakeWaitClock(t)

				if tc.sendPath != "agent" {
					t.Setenv("SCION_AGENT_NAME", "sender-agent")
				}

				var polls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch {
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/agents/my-agent/message":
						_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
							Status:         "accepted",
							MessageID:      tc.msgID,
							ConversationID: "conv-matrix",
							MentionResults: []messages.MentionResult{
								{Slug: "reviewer", Status: "delivered"},
							},
						})
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/agents/sender-agent/outbound-message":
						_ = json.NewEncoder(w).Encode(hubclient.OutboundMessageResult{
							Status:         "sent",
							MessageID:      tc.msgID,
							ConversationID: "conv-matrix",
						})
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/"+tc.msgID+"/delivery":
						resp := tc.pollFn(polls.Add(1))
						if resp.httpStatus != http.StatusOK {
							w.WriteHeader(resp.httpStatus)
							_, _ = w.Write([]byte(resp.rawBody))
							return
						}
						_ = json.NewEncoder(w).Encode(resp.status)
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()

				client, err := hubclient.New(srv.URL)
				require.NoError(t, err)
				hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

				origFmt := outputFormat
				if mode == "json" {
					outputFormat = "json"
				} else {
					outputFormat = ""
				}
				msgWaitEnabled = true
				msgWaitDuration = tc.timeout
				defer func() {
					outputFormat = origFmt
					msgWaitEnabled = false
					msgWaitDuration = 0
				}()

				var runErr error
				out := captureStdout(t, func() {
					switch tc.sendPath {
					case "agent":
						runErr = sendMessageViaHub(hubCtx, "my-agent", "hello @reviewer", false, false)
					case "conv_outbound":
						ref, perr := messaging.ParseReference("conv:11111111-1111-1111-1111-111111111111")
						require.NoError(t, perr)
						runErr = sendMessageViaConversation(hubCtx, ref, "hello", false, false, nil)
					case "thread_outbound":
						ref, perr := messaging.ParseReference("#general")
						require.NoError(t, perr)
						runErr = sendMessageViaConversation(hubCtx, ref, "hello", false, false, nil)
					}
				})

				assert.Equal(t, tc.wantPolls, polls.Load(), "poll count")
				if len(tc.wantSleeps) == 0 {
					assert.Empty(t, *sleeps)
				} else {
					assert.Equal(t, tc.wantSleeps, *sleeps)
				}

				if tc.wantExitCode == 0 {
					require.NoError(t, runErr)
				} else {
					require.Error(t, runErr)
					assert.Equal(t, tc.wantExitCode, exitCodeFor(runErr))
					assert.Equal(t, mode == "json", isReportedInJSON(runErr))
					if tc.wantErrContain != "" {
						assert.Contains(t, runErr.Error(), tc.wantErrContain)
					}
					if tc.wantWaitError {
						assert.Contains(t, runErr.Error(), tc.msgID)
						assert.Contains(t, runErr.Error(), "was sent")
					}
				}

				// Message ID must always be present on stdout in both text and JSON modes.
				assert.Contains(t, out, tc.msgID, "stdout must always preserve the sent message ID")

				if mode == "json" {
					var decoded struct {
						Send      json.RawMessage                  `json:"send"`
						Delivery  *hubclient.MessageDeliveryStatus `json:"delivery"`
						WaitError string                           `json:"wait_error"`
					}
					require.NoError(t, json.Unmarshal([]byte(out), &decoded))
					assert.Contains(t, string(decoded.Send), tc.msgID)
					if tc.sendPath == "agent" {
						assert.Contains(t, string(decoded.Send), `"mention_results"`)
					}
					if tc.wantWaitError {
						assert.Nil(t, decoded.Delivery)
						assert.NotEmpty(t, decoded.WaitError)
						if tc.wantErrContain != "" {
							assert.Contains(t, decoded.WaitError, tc.wantErrContain)
						}
					} else {
						require.NotNil(t, decoded.Delivery)
						assert.Equal(t, tc.wantDelivery, decoded.Delivery.DeliveryStatus)
						assert.Empty(t, decoded.WaitError)
					}
				}
			})
		}
	}
}

func TestSendMessageViaHub_DefaultNonBlocking(t *testing.T) {
	orig := saveMessageTestState()
	defer orig.restore()

	var deliveryPolls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/messages/msg-default/delivery" {
			deliveryPolls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/agents/my-agent/message" {
			_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
				Status:         "accepted",
				MessageID:      "msg-default",
				ConversationID: "conv-1",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client, err := hubclient.New(srv.URL)
	require.NoError(t, err)
	hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

	msgWaitEnabled = false
	out := captureStdout(t, func() {
		err = sendMessageViaHub(hubCtx, "my-agent", "hello", false, false)
	})
	require.NoError(t, err)
	assert.Zero(t, deliveryPolls.Load(), "default send must remain non-blocking and never poll /delivery")
	assert.Contains(t, out, "Message accepted for agent 'my-agent'")
}

func TestMessageCmd_WaitRejectsGroupAndUserRecipients(t *testing.T) {
	for _, tc := range []struct {
		name      string
		recipient string
		wantErr   string
	}{
		{"group[]", "group[agent:a,agent:b]", "--wait cannot be used with group[]"},
		{"@email", "@alice@example.com", "--wait cannot be used with user recipients"},
		{"user:", "user:alice", "--wait cannot be used with user recipients"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := saveMessageTestState()
			defer orig.restore()

			origWait := msgWait
			defer func() {
				msgWait = origWait
				_ = messageCmd.Flags().Set("wait", "")
				messageCmd.Flags().Lookup("wait").Changed = false
			}()

			require.NoError(t, messageCmd.Flags().Set("wait", "10s"))
			err := messageCmd.RunE(messageCmd, []string{tc.recipient, "hello"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestMessageWaitSpaceSeparatedForm(t *testing.T) {
	newMessageProbe := func() (*cobra.Command, *string) {
		var waitVal, bodyFile string
		c := &cobra.Command{Use: "message", Args: messageCmd.Args}
		c.Flags().StringVar(&waitVal, "wait", "", "")
		c.Flags().Lookup("wait").NoOptDefVal = messageCmd.Flags().Lookup("wait").NoOptDefVal
		c.Flags().StringVar(&bodyFile, "body-file", "", "")
		c.Flags().Bool("raw", false, "")
		return c, &waitVal
	}

	newStatusProbe := func() (*cobra.Command, *string) {
		var waitVal string
		c := &cobra.Command{Use: "status", Args: messageStatusCmd.Args}
		c.Flags().StringVar(&waitVal, "wait", "", "")
		c.Flags().Lookup("wait").NoOptDefVal = messageStatusCmd.Flags().Lookup("wait").NoOptDefVal
		return c, &waitVal
	}

	t.Run("isWaitDurationToken", func(t *testing.T) {
		for _, tc := range []struct {
			arg  string
			want bool
		}{
			{"", false},
			{"0", false},
			{"+0", false},
			{"-0", false},
			{"0.0", false},
			{"hello", false},
			{"msg-123", false},
			{"0s", true},
			{"2m", true},
			{"500ms", true},
			{"1m30s", true},
			{"100µs", true},
			{"100μs", true},
		} {
			assert.Equal(t, tc.want, isWaitDurationToken(tc.arg), "isWaitDurationToken(%q)", tc.arg)
		}
	})

	t.Run("message", func(t *testing.T) {
		cases := []struct {
			name            string
			cliArgs         []string
			wantErr         string
			wantErrContains []string
			wantUsage       bool
			wantEnabled     bool
			wantDur         time.Duration
		}{
			{
				name:        "bare --wait",
				cliArgs:     []string{"@agent", "hello", "--wait"},
				wantEnabled: true,
				wantDur:     120 * time.Second,
			},
			{
				name:        "explicit --wait=2m",
				cliArgs:     []string{"@agent", "hello", "--wait=2m"},
				wantEnabled: true,
				wantDur:     2 * time.Minute,
			},
			{
				name:        "explicit --wait=120s allows duration-like body",
				cliArgs:     []string{"@agent", "2m", "--wait=120s"},
				wantEnabled: true,
				wantDur:     120 * time.Second,
			},
			{
				name:        "bare --wait with -- terminator allows duration-like body",
				cliArgs:     []string{"@agent", "--wait", "--", "2m"},
				wantEnabled: true,
				wantDur:     120 * time.Second,
			},
			{
				name:        "bare --wait allows bare 0 body",
				cliArgs:     []string{"@agent", "0", "--wait"},
				wantEnabled: true,
				wantDur:     120 * time.Second,
			},
			{
				name:        "bare --wait allows unitless 0.0 body",
				cliArgs:     []string{"@agent", "0.0", "--wait"},
				wantEnabled: true,
				wantDur:     120 * time.Second,
			},
			{
				name:        "bare --wait allows multi-word quoted message containing duration",
				cliArgs:     []string{"@agent", "please wait 2m", "--wait"},
				wantEnabled: true,
				wantDur:     120 * time.Second,
			},
			{
				name:        "omitted --wait allows duration-like body",
				cliArgs:     []string{"@agent", "2m"},
				wantEnabled: false,
				wantDur:     0,
			},
			{
				name:      "space-separated --wait 2m after message rejected",
				cliArgs:   []string{"@agent", "hello", "--wait", "2m"},
				wantErr:   "--wait=2m",
				wantUsage: true,
			},
			{
				name:      "space-separated --wait 2m before recipient rejected",
				cliArgs:   []string{"--wait", "2m", "@agent", "hello"},
				wantErr:   "--wait=2m",
				wantUsage: true,
			},
			{
				name:      "space-separated --wait 30s between recipient and message rejected",
				cliArgs:   []string{"@agent", "--wait", "30s", "hello"},
				wantErr:   "--wait=30s",
				wantUsage: true,
			},
			{
				name:      "space-separated --wait 2m with --body-file rejected with wait hint",
				cliArgs:   []string{"@agent", "--body-file", "msg.txt", "--wait", "2m"},
				wantErr:   "--wait=2m",
				wantUsage: true,
			},
			{
				name:      "space-separated --wait 0s rejected",
				cliArgs:   []string{"@agent", "hello", "--wait", "0s"},
				wantErr:   "--wait=0s",
				wantUsage: true,
			},
			{
				name:            "single-word duration message with bare --wait clarifies -- vs multi-word quoting",
				cliArgs:         []string{"@agent", "2m", "--wait"},
				wantErr:         "--wait=2m",
				wantErrContains: []string{"-- 2m", "multi-word message, quote the entire message"},
				wantUsage:       true,
			},
			{
				name:            "unquoted multi-word message with duration token suggests quoting and --",
				cliArgs:         []string{"@agent", "meet", "in", "5m", "--wait"},
				wantErr:         "--wait=5m",
				wantErrContains: []string{"-- 5m", "multi-word message, quote the entire message"},
				wantUsage:       true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c, waitVal := newMessageProbe()
				require.NoError(t, c.ParseFlags(tc.cliArgs))
				posArgs := c.Flags().Args()
				err := c.Args(c, posArgs)
				if tc.wantErr != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.wantErr)
					for _, sub := range tc.wantErrContains {
						assert.Contains(t, err.Error(), sub)
					}
					if tc.wantUsage {
						var ue *usageError
						assert.True(t, errors.As(err, &ue), "expected usageError, got %T: %v", err, err)
					}
					return
				}
				require.NoError(t, err)
				d, enabled, err := parseMessageWaitDuration(c, *waitVal)
				require.NoError(t, err)
				assert.Equal(t, tc.wantEnabled, enabled)
				assert.Equal(t, tc.wantDur, d)
			})
		}
	})

	t.Run("message status", func(t *testing.T) {
		cases := []struct {
			name               string
			cliArgs            []string
			wantErr            string
			wantErrContains    []string
			wantErrNotContains []string
			wantUsage          bool
			wantEnabled        bool
			wantDur            time.Duration
		}{
			{
				name:        "bare --wait after id",
				cliArgs:     []string{"msg-123", "--wait"},
				wantEnabled: true,
				wantDur:     120 * time.Second,
			},
			{
				name:        "bare --wait before id",
				cliArgs:     []string{"--wait", "msg-123"},
				wantEnabled: true,
				wantDur:     120 * time.Second,
			},
			{
				name:        "explicit --wait=2m",
				cliArgs:     []string{"msg-123", "--wait=2m"},
				wantEnabled: true,
				wantDur:     2 * time.Minute,
			},
			{
				name:        "explicit --wait=120s",
				cliArgs:     []string{"msg-123", "--wait=120s"},
				wantEnabled: true,
				wantDur:     120 * time.Second,
			},
			{
				name:        "omitted --wait",
				cliArgs:     []string{"msg-123"},
				wantEnabled: false,
				wantDur:     0,
			},
			{
				name:               "space-separated --wait 2m after id rejected",
				cliArgs:            []string{"msg-123", "--wait", "2m"},
				wantErr:            "--wait=2m",
				wantErrContains:    []string{"bare --wait"},
				wantErrNotContains: []string{"-- 2m", "quote", "message,"},
				wantUsage:          true,
			},
			{
				name:               "space-separated --wait 2m before id rejected",
				cliArgs:            []string{"--wait", "2m", "msg-123"},
				wantErr:            "--wait=2m",
				wantErrContains:    []string{"bare --wait"},
				wantErrNotContains: []string{"-- 2m", "quote", "message,"},
				wantUsage:          true,
			},
			{
				name:               "space-separated --wait 500ms rejected",
				cliArgs:            []string{"msg-123", "--wait", "500ms"},
				wantErr:            "--wait=500ms",
				wantErrContains:    []string{"bare --wait"},
				wantErrNotContains: []string{"-- 500ms", "quote", "message,"},
				wantUsage:          true,
			},
			{
				name:      "space-separated non-duration extra arg with bare --wait gives hint",
				cliArgs:   []string{"msg-123", "--wait", "bogus"},
				wantErr:   "--wait=<duration>",
				wantUsage: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				c, waitVal := newStatusProbe()
				require.NoError(t, c.ParseFlags(tc.cliArgs))
				posArgs := c.Flags().Args()
				err := c.Args(c, posArgs)
				if tc.wantErr != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.wantErr)
					for _, sub := range tc.wantErrContains {
						assert.Contains(t, err.Error(), sub)
					}
					for _, sub := range tc.wantErrNotContains {
						assert.NotContains(t, err.Error(), sub)
					}
					if tc.wantUsage {
						var ue *usageError
						assert.True(t, errors.As(err, &ue), "expected usageError, got %T: %v", err, err)
					}
					return
				}
				require.NoError(t, err)
				d, enabled, err := parseMessageWaitDuration(c, *waitVal)
				require.NoError(t, err)
				assert.Equal(t, tc.wantEnabled, enabled)
				assert.Equal(t, tc.wantDur, d)
			})
		}
	})
}

func TestWaitForMessageDelivery_RetryNoticeRateLimited(t *testing.T) {
	clitime.SetZone(time.UTC)
	t.Cleanup(func() { clitime.SetZone(nil) })

	nonEmptyLines := func(s string) []string {
		var out []string
		for _, line := range strings.Split(s, "\n") {
			if line != "" {
				out = append(out, line)
			}
		}
		return out
	}

	t.Run("short transient outage emits single notice and keeps JSON stdout clean", func(t *testing.T) {
		_, _ = withFakeWaitClock(t)
		var polls atomic.Int32
		verified := true
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if polls.Add(1) <= 4 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"restarting"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(hubclient.MessageDeliveryStatus{
				ID:             "msg-short-503",
				ConversationID: "conv-1",
				RecipientKind:  "agent",
				DeliveryStatus: store.DeliveryStatusDelivered,
				DispatchState:  store.MessageDispatchDelivered,
				Verified:       &verified,
			})
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		var stderrBuf bytes.Buffer
		st, timedOut, err := waitForMessageDelivery(context.Background(), client, "msg-short-503", 30*time.Second, &stderrBuf)
		require.NoError(t, err)
		assert.False(t, timedOut)
		require.NotNil(t, st)
		assert.Equal(t, int32(5), polls.Load())

		lines := nonEmptyLines(stderrBuf.String())
		require.Len(t, lines, 1, "expected 1 rate-limited stderr notice across 4 failed attempts, got: %q", stderrBuf.String())
		assert.Contains(t, lines[0], "Hub unreachable, retrying until 12:00:30 UTC")

		origFmt := outputFormat
		outputFormat = "json"
		defer func() { outputFormat = origFmt }()
		var stdoutBuf bytes.Buffer
		require.NoError(t, outputAndReturnMessageDeliveryWaitTo(&stdoutBuf, st, timedOut))
		var decoded hubclient.MessageDeliveryStatus
		require.NoError(t, json.Unmarshal(stdoutBuf.Bytes(), &decoded))
		assert.Equal(t, "msg-short-503", decoded.ID)
		assert.NotContains(t, stdoutBuf.String(), "Hub unreachable")
	})

	t.Run("long unreachable Hub outage rate-limits notices across retry interval", func(t *testing.T) {
		_, _ = withFakeWaitClock(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		closedURL := srv.URL
		srv.Close()

		client, err := hubclient.New(closedURL)
		require.NoError(t, err)

		var stderrBuf bytes.Buffer
		// Backoff sleeps over 70s: 1, 2, 4, 5, 5, 5, 5, 5 (=32s), 5, 5, 5, 5, 5, 5 (=62s), 5 (=67s), 3 (=70s).
		// Notices should fire at t=0s, t=32s, and t=62s (3 total, not at every poll or at t=70s deadline).
		st, timedOut, err := waitForMessageDelivery(context.Background(), client, "msg-unreachable", 70*time.Second, &stderrBuf)
		require.Error(t, err)
		assert.False(t, timedOut)
		assert.Nil(t, st)

		lines := nonEmptyLines(stderrBuf.String())
		require.Len(t, lines, 3, "expected 3 rate-limited stderr notices over 70s outage, got: %q", stderrBuf.String())
		for _, line := range lines {
			assert.Contains(t, line, "Hub unreachable, retrying until 12:01:10 UTC")
		}
	})

	t.Run("terminal error and healthy polling emit no retry notice", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			status   int
			body     string
			wantErr  bool
			wantPoll int32
		}{
			{
				name:     "404 terminal",
				status:   http.StatusNotFound,
				body:     `{"error":{"code":"not_found","message":"missing"}}`,
				wantErr:  true,
				wantPoll: 1,
			},
			{
				name:     "healthy accepted then delivered",
				status:   http.StatusOK,
				wantErr:  false,
				wantPoll: 2,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _ = withFakeWaitClock(t)
				var polls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					n := polls.Add(1)
					if tc.status != http.StatusOK {
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					ds := store.DeliveryStatusAccepted
					if n >= 2 {
						ds = store.DeliveryStatusDelivered
					}
					_ = json.NewEncoder(w).Encode(hubclient.MessageDeliveryStatus{
						ID:             "msg-clean",
						RecipientKind:  "agent",
						DeliveryStatus: ds,
					})
				}))
				defer srv.Close()

				client, err := hubclient.New(srv.URL)
				require.NoError(t, err)

				var stderrBuf bytes.Buffer
				_, _, err = waitForMessageDelivery(context.Background(), client, "msg-clean", 30*time.Second, &stderrBuf)
				if tc.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tc.wantPoll, polls.Load())
				assert.Empty(t, stderrBuf.String())
			})
		}
	})
}
