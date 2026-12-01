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
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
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
			assert.Equal(t, messageWaitDefaultFlagValue, f.NoOptDefVal)
			assert.False(t, f.Hidden)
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
		c.Flags().Lookup("wait").NoOptDefVal = messageWaitDefaultFlagValue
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

func TestWaitForMessageDelivery_BackoffAndOutcomes(t *testing.T) {
	t.Run("backoff 1s 2s 4s 5s 5s then delivered", func(t *testing.T) {
		_, sleeps := withFakeWaitClock(t)
		var polls atomic.Int32
		verified := true
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/v1/messages/msg-1/delivery", r.URL.Path)
			n := polls.Add(1)
			st := hubclient.MessageDeliveryStatus{
				ID:             "msg-1",
				DeliveryStatus: store.DeliveryStatusAccepted,
				DispatchState:  store.MessageDispatchDispatched,
			}
			if n >= 6 {
				st.DeliveryStatus = store.DeliveryStatusDelivered
				st.DispatchState = store.MessageDispatchDelivered
				st.Verified = &verified
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(st)
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		got, timedOut, err := waitForMessageDelivery(context.Background(), client, "msg-1", 120*time.Second)
		require.NoError(t, err)
		assert.False(t, timedOut)
		assert.Equal(t, store.DeliveryStatusDelivered, got.DeliveryStatus)
		assert.Equal(t, []time.Duration{
			1 * time.Second,
			2 * time.Second,
			4 * time.Second,
			5 * time.Second,
			5 * time.Second,
		}, *sleeps)
		assert.NoError(t, deliveryWaitResultError(got, timedOut, false))
	})

	t.Run("exit codes for failed unconfirmed timeout", func(t *testing.T) {
		reason := "agent did not become ready"
		tests := []struct {
			name         string
			status       hubclient.MessageDeliveryStatus
			timeout      time.Duration
			wantTimedOut bool
			wantCode     int
		}{
			{
				name: "failed -> exit 2",
				status: hubclient.MessageDeliveryStatus{
					ID:             "msg-fail",
					DeliveryStatus: store.DeliveryStatusFailed,
					DispatchState:  store.MessageDispatchFailed,
					FailureReason:  &reason,
				},
				timeout:  10 * time.Second,
				wantCode: 2,
			},
			{
				name: "unconfirmed -> exit 3",
				status: hubclient.MessageDeliveryStatus{
					ID:             "msg-partial",
					DeliveryStatus: store.DeliveryStatusUnconfirmed,
					DispatchState:  store.MessageDispatchPartial,
				},
				timeout:  10 * time.Second,
				wantCode: 3,
			},
			{
				name: "timeout while still accepted -> exit 4",
				status: hubclient.MessageDeliveryStatus{
					ID:             "msg-timeout",
					DeliveryStatus: store.DeliveryStatusAccepted,
					DispatchState:  store.MessageDispatchAwaitingSession,
					Held:           true,
				},
				timeout:      3 * time.Second,
				wantTimedOut: true,
				wantCode:     4,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, _ = withFakeWaitClock(t)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(tc.status)
				}))
				defer srv.Close()

				client, err := hubclient.New(srv.URL)
				require.NoError(t, err)

				got, timedOut, err := waitForMessageDelivery(context.Background(), client, tc.status.ID, tc.timeout)
				require.NoError(t, err)
				assert.Equal(t, tc.wantTimedOut, timedOut)

				// Text mode: exitCode matches, isReportedInJSON is false
				var textBuf bytes.Buffer
				origFmt := outputFormat
				outputFormat = ""
				textErr := outputAndReturnMessageDeliveryWaitTo(&textBuf, got, timedOut)
				outputFormat = origFmt
				require.Error(t, textErr)
				assert.Equal(t, tc.wantCode, exitCodeFor(textErr))
				assert.False(t, isReportedInJSON(textErr))
				assert.Contains(t, textBuf.String(), tc.status.ID)

				// JSON mode: exitCode matches, isReportedInJSON is true, valid JSON written
				var jsonBuf bytes.Buffer
				outputFormat = "json"
				jsonErr := outputAndReturnMessageDeliveryWaitTo(&jsonBuf, got, timedOut)
				outputFormat = origFmt
				require.Error(t, jsonErr)
				assert.Equal(t, tc.wantCode, exitCodeFor(jsonErr))
				assert.True(t, isReportedInJSON(jsonErr))
				var decoded hubclient.MessageDeliveryStatus
				require.NoError(t, json.Unmarshal(jsonBuf.Bytes(), &decoded))
				assert.Equal(t, tc.status.ID, decoded.ID)
				assert.Equal(t, tc.status.DeliveryStatus, decoded.DeliveryStatus)
			})
		}
	})

	t.Run("experiment disabled (404) -> exit 1 immediately with hint", func(t *testing.T) {
		_, sleeps := withFakeWaitClock(t)
		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			polls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"route not found"}}`))
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		_, _, err = waitForMessageDelivery(context.Background(), client, "msg-404", 10*time.Second)
		require.Error(t, err)
		assert.Equal(t, 1, exitCodeFor(err))
		assert.Contains(t, err.Error(), "hub.message_delivery_status")
		assert.Equal(t, int32(1), polls.Load(), "404 must stop immediately without retrying")
		assert.Empty(t, *sleeps)
	})

	t.Run("auth errors (401/403) stop immediately without retry", func(t *testing.T) {
		for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			_, sleeps := withFakeWaitClock(t)
			var polls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				polls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_, _ = w.Write([]byte(`{"error":{"code":"denied","message":"denied"}}`))
			}))
			defer srv.Close()

			client, err := hubclient.New(srv.URL)
			require.NoError(t, err)

			_, _, err = waitForMessageDelivery(context.Background(), client, "msg-auth", 10*time.Second)
			require.Error(t, err)
			assert.Equal(t, 1, exitCodeFor(err))
			assert.Equal(t, int32(1), polls.Load())
			assert.Empty(t, *sleeps)
		}
	})

	t.Run("transient 5xx errors retry with backoff until recovery", func(t *testing.T) {
		_, sleeps := withFakeWaitClock(t)
		var polls atomic.Int32
		verified := true
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := polls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"hub restarting"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(hubclient.MessageDeliveryStatus{
				ID:             "msg-recover",
				DeliveryStatus: store.DeliveryStatusDelivered,
				DispatchState:  store.MessageDispatchDelivered,
				Verified:       &verified,
			})
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)

		got, timedOut, err := waitForMessageDelivery(context.Background(), client, "msg-recover", 30*time.Second)
		require.NoError(t, err)
		assert.False(t, timedOut)
		assert.Equal(t, store.DeliveryStatusDelivered, got.DeliveryStatus)
		assert.Equal(t, int32(3), polls.Load())
		assert.Equal(t, []time.Duration{1 * time.Second, 2 * time.Second}, *sleeps)
	})
}

func TestSendMessageViaHub_DefaultNonBlockingAndWait(t *testing.T) {
	t.Run("default send without --wait never polls /delivery", func(t *testing.T) {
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
	})

	t.Run("send with --wait polls returned message_id and returns exit code", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		_, _ = withFakeWaitClock(t)

		var deliveryPolls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/agents/my-agent/message" {
				_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
					Status:         "accepted",
					MessageID:      "msg-wait-1",
					ConversationID: "conv-1",
				})
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/msg-wait-1/delivery" {
				n := deliveryPolls.Add(1)
				st := hubclient.MessageDeliveryStatus{
					ID:             "msg-wait-1",
					ConversationID: "conv-1",
					DeliveryStatus: store.DeliveryStatusAccepted,
					DispatchState:  store.MessageDispatchDispatched,
				}
				if n >= 2 {
					st.DeliveryStatus = store.DeliveryStatusUnconfirmed
					st.DispatchState = store.MessageDispatchPartial
				}
				_ = json.NewEncoder(w).Encode(st)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

		msgWaitEnabled = true
		msgWaitDuration = 30 * time.Second
		defer func() {
			msgWaitEnabled = false
			msgWaitDuration = 0
		}()

		out := captureStdout(t, func() {
			err = sendMessageViaHub(hubCtx, "my-agent", "hello", false, false)
		})
		require.Error(t, err)
		assert.Equal(t, 3, exitCodeFor(err))
		assert.Equal(t, int32(2), deliveryPolls.Load())
		assert.Contains(t, out, "Message accepted for agent 'my-agent'")
		assert.Contains(t, out, "DELIVERY STATUS")
		assert.Contains(t, out, "unconfirmed")
	})

	t.Run("send with --wait and --format json outputs single combined send+delivery JSON document", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		_, _ = withFakeWaitClock(t)

		verified := true
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/agents/my-agent/message" {
				_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
					Status:         "accepted",
					MessageID:      "msg-wait-json",
					ConversationID: "conv-1",
					MentionResults: []messages.MentionResult{
						{Slug: "reviewer", Status: "delivered"},
					},
				})
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/msg-wait-json/delivery" {
				_ = json.NewEncoder(w).Encode(hubclient.MessageDeliveryStatus{
					ID:             "msg-wait-json",
					ConversationID: "conv-1",
					DeliveryStatus: store.DeliveryStatusDelivered,
					DispatchState:  store.MessageDispatchDelivered,
					Verified:       &verified,
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

		origFmt := outputFormat
		outputFormat = "json"
		msgWaitEnabled = true
		msgWaitDuration = 30 * time.Second
		defer func() {
			outputFormat = origFmt
			msgWaitEnabled = false
			msgWaitDuration = 0
		}()

		out := captureStdout(t, func() {
			err = sendMessageViaHub(hubCtx, "my-agent", "hello @reviewer", false, false)
		})
		require.NoError(t, err)
		var decoded struct {
			Send      hubclient.MessageResponse       `json:"send"`
			Delivery  hubclient.MessageDeliveryStatus `json:"delivery"`
			WaitError string                          `json:"wait_error"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &decoded))
		assert.Equal(t, "msg-wait-json", decoded.Send.MessageID)
		assert.Equal(t, "conv-1", decoded.Send.ConversationID)
		require.Len(t, decoded.Send.MentionResults, 1)
		assert.Equal(t, "reviewer", decoded.Send.MentionResults[0].Slug)
		assert.Equal(t, "msg-wait-json", decoded.Delivery.ID)
		assert.Equal(t, store.DeliveryStatusDelivered, decoded.Delivery.DeliveryStatus)
		require.NotNil(t, decoded.Delivery.Verified)
		assert.True(t, *decoded.Delivery.Verified)
		assert.Empty(t, decoded.WaitError)
	})

	t.Run("send OK then wait 404 (experiment off) preserves message ID on stdout in text and JSON, exit 1", func(t *testing.T) {
		for _, mode := range []string{"text", "json"} {
			t.Run(mode, func(t *testing.T) {
				orig := saveMessageTestState()
				defer orig.restore()
				_, _ = withFakeWaitClock(t)

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/agents/my-agent/message" {
						_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
							Status:         "accepted",
							MessageID:      "msg-sent-404",
							ConversationID: "conv-404",
						})
						return
					}
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"code":"not_found","message":"route not found"}}`))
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
				msgWaitDuration = 30 * time.Second
				defer func() {
					outputFormat = origFmt
					msgWaitEnabled = false
					msgWaitDuration = 0
				}()

				out := captureStdout(t, func() {
					err = sendMessageViaHub(hubCtx, "my-agent", "hello", false, false)
				})
				require.Error(t, err)
				assert.Equal(t, 1, exitCodeFor(err))
				assert.Contains(t, err.Error(), "msg-sent-404")
				assert.Contains(t, err.Error(), "was sent")
				assert.Contains(t, err.Error(), "hub.message_delivery_status")

				if mode == "json" {
					assert.True(t, isReportedInJSON(err))
					var decoded struct {
						Send      hubclient.MessageResponse        `json:"send"`
						Delivery  *hubclient.MessageDeliveryStatus `json:"delivery"`
						WaitError string                           `json:"wait_error"`
					}
					require.NoError(t, json.Unmarshal([]byte(out), &decoded))
					assert.Equal(t, "msg-sent-404", decoded.Send.MessageID)
					assert.Equal(t, "conv-404", decoded.Send.ConversationID)
					assert.Nil(t, decoded.Delivery)
					assert.Contains(t, decoded.WaitError, "hub.message_delivery_status")
				} else {
					assert.False(t, isReportedInJSON(err))
					assert.Contains(t, out, "msg-sent-404")
					assert.Contains(t, out, "Message accepted for agent 'my-agent'")
				}
			})
		}
	})

	t.Run("send OK then mid-wait 5xx after accepted exits 4 at deadline with send+delivery JSON", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		_, sleeps := withFakeWaitClock(t)

		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/agents/my-agent/message" {
				_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
					Status:         "accepted",
					MessageID:      "msg-sent-503",
					ConversationID: "conv-503",
				})
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/msg-sent-503/delivery" {
				n := polls.Add(1)
				if n == 1 {
					_ = json.NewEncoder(w).Encode(hubclient.MessageDeliveryStatus{
						ID:             "msg-sent-503",
						RecipientKind:  "agent",
						DeliveryStatus: store.DeliveryStatusAccepted,
						DispatchState:  store.MessageDispatchDispatched,
					})
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"hub restarting"}}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

		origFmt := outputFormat
		outputFormat = "json"
		msgWaitEnabled = true
		msgWaitDuration = 3 * time.Second
		defer func() {
			outputFormat = origFmt
			msgWaitEnabled = false
			msgWaitDuration = 0
		}()

		out := captureStdout(t, func() {
			err = sendMessageViaHub(hubCtx, "my-agent", "hello", false, false)
		})
		require.Error(t, err)
		assert.Equal(t, 4, exitCodeFor(err))
		assert.True(t, isReportedInJSON(err))
		assert.Equal(t, int32(2), polls.Load(), "must bound final poll by remaining wait deadline")
		assert.Equal(t, []time.Duration{1 * time.Second, 2 * time.Second}, *sleeps)
		var decoded struct {
			Send      hubclient.MessageResponse        `json:"send"`
			Delivery  *hubclient.MessageDeliveryStatus `json:"delivery"`
			WaitError string                           `json:"wait_error"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &decoded))
		assert.Equal(t, "msg-sent-503", decoded.Send.MessageID)
		require.NotNil(t, decoded.Delivery)
		assert.Equal(t, store.DeliveryStatusAccepted, decoded.Delivery.DeliveryStatus)
		assert.Empty(t, decoded.WaitError)
	})

	t.Run("send OK then all-5xx with no prior accepted exits 1 and preserves message ID", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		_, sleeps := withFakeWaitClock(t)

		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/agents/my-agent/message" {
				_ = json.NewEncoder(w).Encode(hubclient.MessageResponse{
					Status:         "accepted",
					MessageID:      "msg-all-503",
					ConversationID: "conv-503",
				})
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/msg-all-503/delivery" {
				polls.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"unavailable","message":"hub restarting"}}`))
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

		origFmt := outputFormat
		outputFormat = "json"
		msgWaitEnabled = true
		msgWaitDuration = 3 * time.Second
		defer func() {
			outputFormat = origFmt
			msgWaitEnabled = false
			msgWaitDuration = 0
		}()

		out := captureStdout(t, func() {
			err = sendMessageViaHub(hubCtx, "my-agent", "hello", false, false)
		})
		require.Error(t, err)
		assert.Equal(t, 1, exitCodeFor(err))
		assert.True(t, isReportedInJSON(err))
		assert.GreaterOrEqual(t, polls.Load(), int32(3))
		assert.Equal(t, []time.Duration{1 * time.Second, 2 * time.Second}, *sleeps)
		var decoded struct {
			Send      hubclient.MessageResponse `json:"send"`
			WaitError string                    `json:"wait_error"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &decoded))
		assert.Equal(t, "msg-all-503", decoded.Send.MessageID)
		assert.Contains(t, decoded.WaitError, "503")
	})

	t.Run("conv: send with --wait stops immediately on non-agent recipientKind and preserves message ID", func(t *testing.T) {
		orig := saveMessageTestState()
		defer orig.restore()
		_, sleeps := withFakeWaitClock(t)
		t.Setenv("SCION_AGENT_NAME", "sender-agent")

		var polls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/proj-1/agents/sender-agent/outbound-message" {
				_ = json.NewEncoder(w).Encode(hubclient.OutboundMessageResult{
					Status:         "sent",
					MessageID:      "msg-conv-user",
					ConversationID: "11111111-1111-1111-1111-111111111111",
				})
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/messages/msg-conv-user/delivery" {
				polls.Add(1)
				_ = json.NewEncoder(w).Encode(hubclient.MessageDeliveryStatus{
					ID:             "msg-conv-user",
					ConversationID: "11111111-1111-1111-1111-111111111111",
					RecipientKind:  "user",
					DeliveryStatus: store.DeliveryStatusAccepted,
					DispatchState:  store.MessageDispatchDispatched,
				})
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		client, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		hubCtx := &HubContext{Client: client, Endpoint: srv.URL, ProjectID: "proj-1"}

		ref, err := messaging.ParseReference("conv:11111111-1111-1111-1111-111111111111")
		require.NoError(t, err)

		origFmt := outputFormat
		outputFormat = "json"
		msgWaitEnabled = true
		msgWaitDuration = 120 * time.Second
		defer func() {
			outputFormat = origFmt
			msgWaitEnabled = false
			msgWaitDuration = 0
		}()

		out := captureStdout(t, func() {
			err = sendMessageViaConversation(hubCtx, ref, "hello human", false, false, nil)
		})
		require.Error(t, err)
		assert.Equal(t, 1, exitCodeFor(err))
		assert.True(t, isReportedInJSON(err))
		assert.Equal(t, int32(1), polls.Load(), "must stop on first poll for non-agent recipientKind")
		assert.Empty(t, *sleeps)
		var decoded struct {
			Send      hubclient.OutboundMessageResult `json:"send"`
			WaitError string                          `json:"wait_error"`
		}
		require.NoError(t, json.Unmarshal([]byte(out), &decoded))
		assert.Equal(t, "msg-conv-user", decoded.Send.MessageID)
		assert.Contains(t, decoded.WaitError, "tracked only for agent recipients")
	})

	t.Run("messageCmd RunE rejects --wait with group[] and user recipients before any network call", func(t *testing.T) {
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
	})
}
