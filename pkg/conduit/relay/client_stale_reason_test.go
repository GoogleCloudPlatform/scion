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

package relay_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/conduit/registry"
	"github.com/GoogleCloudPlatform/scion/pkg/conduit/relay"
	conduitv1 "github.com/GoogleCloudPlatform/scion/proto/conduit/v1"
)

// TestRemoteSession_StaleReasonClosedSet verifies that both the HTTP RPC path
// (Call) and the WebSocket stream dial path (OpenStream) only treat a 404 or
// 409 as ErrStaleRoute when X-Conduit-Stale-Reason is in the owner relay's
// closed set. Missing headers or values outside the set must be returned as
// ordinary failures (neither ErrStaleRoute nor ErrOwnerUnreachable).
func TestRemoteSession_StaleReasonClosedSet(t *testing.T) {
	auth, err := relay.NewHMACPeerAuthFromSecret(relay.HMACPeerAuthConfig{
		Secret: bytes.Repeat([]byte{7}, 32),
		SelfID: "relay-caller",
	})
	if err != nil {
		t.Fatal(err)
	}

	inSetReasons := []string{
		"not_local",
		"relay_target_mismatch",
		"relay_not_serving",
		"not_sent",
		string(registry.ReasonNotFound),
		string(registry.ReasonNotRoutable),
		string(registry.ReasonRelayMissing),
		string(registry.ReasonRelaySuperseded),
		string(registry.ReasonRelayStale),
		string(registry.ReasonSessionStale),
		string(registry.ReasonDraining),
		string(registry.ReasonProjectMismatch),
		string(registry.ReasonExecScopeMismatch),
		string(registry.ReasonIncarnationMismatch),
		string(registry.ReasonCapabilityMissing),
		string(registry.ReasonEpochObsolete),
	}

	outOfSetReasons := []struct {
		name      string
		setHeader bool
		value     string
	}{
		{name: "missing_header", setHeader: false},
		{name: "empty_header", setHeader: true, value: ""},
		{name: "unknown_reason", setHeader: true, value: "relay_busy"},
		{name: "ok_reason", setHeader: true, value: string(registry.ReasonOK)},
		{name: "read_error_is_503_not_stale", setHeader: true, value: string(registry.ReasonReadError)},
		{name: "session_exists", setHeader: true, value: "session_exists"},
	}

	statuses := []int{http.StatusNotFound, http.StatusConflict}

	newSession := func(t *testing.T, status int, setHeader bool, reason string) *relay.RemoteSession {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if setHeader {
				w.Header().Set(relay.HeaderStaleReason, reason)
			}
			http.Error(w, "refused", status)
		}))
		t.Cleanup(srv.Close)
		pc := &relay.PeerClient{
			HTTP: srv.Client(),
			Auth: auth,
		}
		rec := registry.SessionRecord{
			SessionID:       "sess-1",
			RelayInstanceID: "relay-owner",
			RelayGeneration: 1,
		}
		want := registry.Want{
			ProjectID:   "proj-1",
			Incarnation: "inc-1",
		}
		return relay.NewRemoteSession(pc, srv.URL, rec, want)
	}

	invokePaths := []struct {
		name string
		run  func(ctx context.Context, rs *relay.RemoteSession) error
	}{
		{
			name: "http_rpc",
			run: func(ctx context.Context, rs *relay.RemoteSession) error {
				_, err := rs.Call(ctx, &conduitv1.RpcRequest{RequestId: "r1", Method: "POST", Path: "/rpc"})
				return err
			},
		},
		{
			name: "ws_stream",
			run: func(ctx context.Context, rs *relay.RemoteSession) error {
				_, err := rs.OpenStream(ctx, &conduitv1.StreamOpen{Kind: conduitv1.StreamKind_STREAM_KIND_PTY})
				return err
			},
		},
	}

	for _, status := range statuses {
		for _, path := range invokePaths {
			t.Run(fmt.Sprintf("HTTP_%d/%s/in_set", status, path.name), func(t *testing.T) {
				for _, reason := range inSetReasons {
					t.Run(reason, func(t *testing.T) {
						rs := newSession(t, status, true, reason)
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()

						err := path.run(ctx, rs)
						if !errors.Is(err, relay.ErrStaleRoute) {
							t.Fatalf("err = %v, want ErrStaleRoute", err)
						}
						var stale *relay.StaleRouteError
						if !errors.As(err, &stale) {
							t.Fatalf("err = %T (%v), want *relay.StaleRouteError", err, err)
						}
						if stale.Reason != reason {
							t.Fatalf("StaleRouteError.Reason = %q, want %q", stale.Reason, reason)
						}
						if errors.Is(err, relay.ErrOwnerUnreachable) {
							t.Fatalf("err = %v, must not wrap ErrOwnerUnreachable", err)
						}
					})
				}
			})

			t.Run(fmt.Sprintf("HTTP_%d/%s/rejected", status, path.name), func(t *testing.T) {
				for _, tc := range outOfSetReasons {
					t.Run(tc.name, func(t *testing.T) {
						rs := newSession(t, status, tc.setHeader, tc.value)
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()

						err := path.run(ctx, rs)
						if err == nil {
							t.Fatalf("expected non-nil error for HTTP %d (%s)", status, tc.name)
						}
						if errors.Is(err, relay.ErrStaleRoute) {
							t.Fatalf("err = %v, must NOT be ErrStaleRoute for %s", err, tc.name)
						}
						if errors.Is(err, relay.ErrOwnerUnreachable) {
							t.Fatalf("err = %v, must NOT be ErrOwnerUnreachable for %s", err, tc.name)
						}
					})
				}
			})
		}
	}
}
