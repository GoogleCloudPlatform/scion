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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

// newHTTP2TestServer starts an HTTPS server with HTTP/2 enabled around h and
// records the server-observed r.ProtoMajor for each incoming request.
func newHTTP2TestServer(t *testing.T, h http.Handler) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var protoMajor atomic.Int32
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protoMajor.Store(int32(r.ProtoMajor))
		h.ServeHTTP(w, r)
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	t.Cleanup(ts.Close)
	return ts, &protoMajor
}

// signHTTP2Request builds a request and signs it with HMACAuth using key.
func signHTTP2Request(t *testing.T, method, url string, body io.Reader, key []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	auth := &apiclient.HMACAuth{BrokerID: "broker-1", SecretKey: key}
	if err := auth.ApplyAuth(req); err != nil {
		t.Fatal(err)
	}
	return req
}

// TestRuntimeBroker_HTTP2SignedRequests verifies that the full Runtime Broker
// HTTP handler accepts signed requests with no body and with sized bodies
// (including multi-frame bodies) over HTTP/2, and enforces body-limit,
// framing, and signature checks the same way as over HTTP/1.1.
func TestRuntimeBroker_HTTP2SignedRequests(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := DefaultServerConfig()
	cfg.BrokerID = "broker-1"
	cfg.BrokerName = "test-host"
	cfg.HeartbeatEnabled = false
	cfg.ControlChannelEnabled = false
	cfg.BrokerAuthEnabled = true
	cfg.BrokerAuthStrictMode = true
	cfg.StateDir = t.TempDir()

	srv := New(cfg, &mockManager{}, &runtime.MockRuntime{NameFunc: func() string { return "docker" }}, config.RuntimeBuildRecord{})
	key := addLateComponentConn(t, srv, "hub-a")
	srv.buildAuthMiddleware()

	ts, serverProto := newHTTP2TestServer(t, srv.Handler())
	client := ts.Client()
	client.Timeout = 10 * time.Second

	// 64 KiB JSON payload: exceeds HTTP/2's 16 KiB default MAX_FRAME_SIZE so
	// the body is delivered across multiple DATA frames.
	const multiFrameSize = 64 * 1024
	multiFramePayload := brokerExactSizeJSON(t, `{"message":"`, `"}`, multiFrameSize)

	cases := []struct {
		name           string
		build          func(t *testing.T) *http.Request
		wantStatus     int
		wantBodySubstr string
	}{
		{
			name: "signed GET without body",
			build: func(t *testing.T) *http.Request {
				return signHTTP2Request(t, http.MethodGet, ts.URL+"/api/v1/info", nil, key)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "signed POST without body",
			build: func(t *testing.T) *http.Request {
				return signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents/test-agent/stop", nil, key)
			},
			wantStatus: http.StatusAccepted,
		},
		{
			name: "signed POST with sized body",
			build: func(t *testing.T) *http.Request {
				return signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents/test-agent/message", strings.NewReader(`{"message":"hello over h2"}`), key)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "signed POST with multi-frame sized body",
			build: func(t *testing.T) *http.Request {
				return signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents/test-agent/message", bytes.NewReader(multiFramePayload), key)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "signed POST with unsized streaming body rejected",
			build: func(t *testing.T) *http.Request {
				req := signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents/test-agent/message", nil, key)
				req.Body = io.NopCloser(&streamReader{strings.NewReader(`{"message":"streamed"}`)})
				req.ContentLength = -1
				req.GetBody = nil
				return req
			},
			wantStatus:     http.StatusUnauthorized,
			wantBodySubstr: apiclient.ErrUnsizedSignedBody.Error(),
		},
		{
			name: "signed POST with over-cap declared body rejected",
			build: func(t *testing.T) *http.Request {
				body := &countingBody{size: apiclient.MaxSignedRequestBodyBytes + 1}
				req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/agents/test-agent/message", body)
				if err != nil {
					t.Fatal(err)
				}
				req.ContentLength = body.size
				setUnverifiableHMACHeaders(req)
				return req
			},
			wantStatus:     http.StatusRequestEntityTooLarge,
			wantBodySubstr: `"payload_too_large"`,
		},
		{
			name: "signed POST with swapped body rejected",
			build: func(t *testing.T) *http.Request {
				req := signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents/test-agent/message", strings.NewReader(`{"message":"original"}`), key)
				swapped := `{"message":"tampered"}`
				req.Body = io.NopCloser(strings.NewReader(swapped))
				req.ContentLength = int64(len(swapped))
				req.GetBody = nil
				return req
			},
			wantStatus:     http.StatusUnauthorized,
			wantBodySubstr: `"invalid signature"`,
		},
		{
			name: "unauthenticated request rejected",
			build: func(t *testing.T) *http.Request {
				req, err := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/info", nil)
				if err != nil {
					t.Fatal(err)
				}
				return req
			},
			wantStatus: http.StatusUnauthorized,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			serverProto.Store(0)
			resp, err := client.Do(tc.build(t))
			if err != nil {
				t.Fatalf("HTTP/2 request failed: %v", err)
			}
			respBody, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatalf("read response body: %v", err)
			}

			if resp.ProtoMajor != 2 {
				t.Errorf("client response ProtoMajor = %d (proto %q), want 2", resp.ProtoMajor, resp.Proto)
			}
			if got := serverProto.Load(); got != 2 {
				t.Errorf("server observed ProtoMajor = %d, want 2", got)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body: %s", resp.StatusCode, tc.wantStatus, respBody)
			}
			if tc.wantBodySubstr != "" && !strings.Contains(string(respBody), tc.wantBodySubstr) {
				t.Errorf("response body %q does not contain %q", string(respBody), tc.wantBodySubstr)
			}
		})
	}
}

// TestBrokerAuthMiddlewares_HTTP2Parity exercises both single-key and
// multi-key broker HMAC middlewares directly over HTTP/2, checking body
// preservation (including multi-frame and cap-sized bodies) as well as framing
// and body-limit rejections.
func TestBrokerAuthMiddlewares_HTTP2Parity(t *testing.T) {
	multiFramePayload := bytes.Repeat([]byte("m"), 64*1024)
	capPayload := bytes.Repeat([]byte("c"), int(apiclient.MaxSignedRequestBodyBytes))

	for name, wrap := range bodyLimitMiddlewares(false) {
		t.Run(name, func(t *testing.T) {
			var (
				mu          sync.Mutex
				reached     bool
				handlerBody []byte
			)
			h := wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				mu.Lock()
				reached = true
				handlerBody = b
				mu.Unlock()
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))

			ts, serverProto := newHTTP2TestServer(t, h)
			client := ts.Client()
			client.Timeout = 10 * time.Second

			cases := []struct {
				name           string
				build          func(t *testing.T) *http.Request
				wantStatus     int
				wantReached    bool
				wantBody       []byte
				wantBodySubstr string
			}{
				{
					name: "bodyless GET verifies",
					build: func(t *testing.T) *http.Request {
						return signHTTP2Request(t, http.MethodGet, ts.URL+"/api/v1/agents/a1/logs", nil, bodyLimitSecret)
					},
					wantStatus:  http.StatusOK,
					wantReached: true,
				},
				{
					name: "bodyless DELETE verifies",
					build: func(t *testing.T) *http.Request {
						return signHTTP2Request(t, http.MethodDelete, ts.URL+"/api/v1/agents/a1", nil, bodyLimitSecret)
					},
					wantStatus:  http.StatusOK,
					wantReached: true,
				},
				{
					name: "bodyless POST verifies",
					build: func(t *testing.T) *http.Request {
						return signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents/a1/stop", nil, bodyLimitSecret)
					},
					wantStatus:  http.StatusOK,
					wantReached: true,
				},
				{
					name: "sized small POST verifies",
					build: func(t *testing.T) *http.Request {
						return signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents", strings.NewReader(`{"name":"a1"}`), bodyLimitSecret)
					},
					wantStatus:  http.StatusOK,
					wantReached: true,
					wantBody:    []byte(`{"name":"a1"}`),
				},
				{
					name: "sized multi-frame POST verifies",
					build: func(t *testing.T) *http.Request {
						return signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents", bytes.NewReader(multiFramePayload), bodyLimitSecret)
					},
					wantStatus:  http.StatusOK,
					wantReached: true,
					wantBody:    multiFramePayload,
				},
				{
					name: "signed body at cap verifies",
					build: func(t *testing.T) *http.Request {
						return signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents", bytes.NewReader(capPayload), bodyLimitSecret)
					},
					wantStatus:  http.StatusOK,
					wantReached: true,
					wantBody:    capPayload,
				},
				{
					name: "unsized streaming POST rejected",
					build: func(t *testing.T) *http.Request {
						req := signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents", nil, bodyLimitSecret)
						req.Body = io.NopCloser(&streamReader{strings.NewReader(`{"name":"a1"}`)})
						req.ContentLength = -1
						req.GetBody = nil
						return req
					},
					wantStatus:     http.StatusUnauthorized,
					wantReached:    false,
					wantBodySubstr: apiclient.ErrUnsizedSignedBody.Error(),
				},
				{
					name: "declared over-cap POST rejected with 413",
					build: func(t *testing.T) *http.Request {
						body := &countingBody{size: apiclient.MaxSignedRequestBodyBytes + 1}
						req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/agents", body)
						if err != nil {
							t.Fatal(err)
						}
						req.ContentLength = body.size
						setUnverifiableHMACHeaders(req)
						return req
					},
					wantStatus:     http.StatusRequestEntityTooLarge,
					wantReached:    false,
					wantBodySubstr: `"payload_too_large"`,
				},
				{
					name: "swapped sized body rejected",
					build: func(t *testing.T) *http.Request {
						req := signHTTP2Request(t, http.MethodPost, ts.URL+"/api/v1/agents", strings.NewReader(`{"name":"a1"}`), bodyLimitSecret)
						swapped := `{"name":"a2"}`
						req.Body = io.NopCloser(strings.NewReader(swapped))
						req.ContentLength = int64(len(swapped))
						req.GetBody = nil
						return req
					},
					wantStatus:     http.StatusUnauthorized,
					wantReached:    false,
					wantBodySubstr: `"invalid signature"`,
				},
			}

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					serverProto.Store(0)
					mu.Lock()
					reached = false
					handlerBody = nil
					mu.Unlock()

					resp, err := client.Do(tc.build(t))
					if err != nil {
						t.Fatalf("HTTP/2 request failed: %v", err)
					}
					respBody, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if err != nil {
						t.Fatalf("read response body: %v", err)
					}

					if resp.ProtoMajor != 2 {
						t.Errorf("client response ProtoMajor = %d (proto %q), want 2", resp.ProtoMajor, resp.Proto)
					}
					if got := serverProto.Load(); got != 2 {
						t.Errorf("server observed ProtoMajor = %d, want 2", got)
					}
					if resp.StatusCode != tc.wantStatus {
						t.Fatalf("status = %d, want %d; body: %s", resp.StatusCode, tc.wantStatus, respBody)
					}
					if tc.wantBodySubstr != "" && !strings.Contains(string(respBody), tc.wantBodySubstr) {
						t.Errorf("response body %q does not contain %q", string(respBody), tc.wantBodySubstr)
					}

					mu.Lock()
					gotReached := reached
					gotBody := handlerBody
					mu.Unlock()

					if gotReached != tc.wantReached {
						t.Errorf("handler reached = %v, want %v", gotReached, tc.wantReached)
					}
					if tc.wantReached && !bytes.Equal(gotBody, tc.wantBody) {
						t.Errorf("handler read %d bytes, want %d bytes", len(gotBody), len(tc.wantBody))
					}
				})
			}
		})
	}
}
