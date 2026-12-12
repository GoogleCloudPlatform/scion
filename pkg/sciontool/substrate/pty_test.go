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

package substrate

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func bootstrapForPTYTest(t *testing.T, srv *Server, controlToken string) {
	t.Helper()
	body, err := json.Marshal(BootstrapRequest{
		Env:          map[string]string{},
		StartCmd:     "true",
		ControlToken: controlToken,
	})
	if err != nil {
		t.Fatalf("marshal bootstrap: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/scion/v1/bootstrap", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer bootstrap-nonce")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
}

func TestHandlePTY_MethodAndAuth(t *testing.T) {
	srv := NewServer(WithNonceVerifier(FirstBootstrapWinsVerifier{}), WithInitRunner(func([]string, bool) int { return 0 }))
	h := srv.Handler()

	// Wrong HTTP method.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/scion/v1/pty", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /scion/v1/pty status = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != http.MethodGet {
		t.Errorf("Allow header = %q, want GET", allow)
	}

	// Before bootstrap -> 401.
	req := httptest.NewRequest(http.MethodGet, "/scion/v1/pty", nil)
	req.Header.Set("Authorization", "Bearer tok")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("pre-bootstrap /scion/v1/pty status = %d, want 401", rec.Code)
	}

	bootstrapForPTYTest(t, srv, "control-secret-token")

	// Missing auth -> 401.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/scion/v1/pty", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status = %d, want 401", rec.Code)
	}

	// Wrong auth -> 401.
	req = httptest.NewRequest(http.MethodGet, "/scion/v1/pty", nil)
	req.Header.Set("Authorization", "Bearer wrong-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong auth status = %d, want 401", rec.Code)
	}
}

func TestHandlePTY_ParamValidation(t *testing.T) {
	srv := NewServer(WithNonceVerifier(FirstBootstrapWinsVerifier{}), WithInitRunner(func([]string, bool) int { return 0 }))
	bootstrapForPTYTest(t, srv, "control-secret-token")
	h := srv.Handler()

	tests := []struct {
		name  string
		query string
		ws    bool
		want  string
	}{
		{"root user refused", "?user=root", true, `user must be "scion"`},
		{"other user refused", "?user=nobody", true, `user must be "scion"`},
		{"other session refused", "?session=other", true, `session must be "scion"`},
		{"tmux target syntax refused", "?session=scion:0", true, `session must be "scion"`},
		{"cols zero", "?cols=0", true, "invalid cols"},
		{"cols too large", "?cols=4097", true, "invalid cols"},
		{"cols non-numeric", "?cols=abc", true, "invalid cols"},
		{"rows negative", "?rows=-1", true, "invalid rows"},
		{"rows too large", "?rows=5000", true, "invalid rows"},
		{"missing websocket upgrade", "?cols=80&rows=24", false, "websocket upgrade required"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/scion/v1/pty"+tc.query, nil)
			req.Header.Set("Authorization", "Bearer control-secret-token")
			if tc.ws {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.want) {
				t.Errorf("body = %q, want substring %q", rec.Body.String(), tc.want)
			}
		})
	}
}

func TestHandleBootstrap_ForwardsEnablePortForwarding(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"default false", false},
		{"explicit true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotCh := make(chan BootstrapInitOptions, 1)
			srv := NewServer(WithNonceVerifier(FirstBootstrapWinsVerifier{}), WithBootstrapInitRunner(func(argv []string, opts BootstrapInitOptions) int {
				gotCh <- opts
				return 0
			}))
			body, err := json.Marshal(BootstrapRequest{
				Env:                  map[string]string{},
				StartCmd:             "true",
				ControlToken:         "tok",
				EnablePortForwarding: tc.want,
			})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			req := httptest.NewRequest(http.MethodPost, "/scion/v1/bootstrap", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer nonce")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			select {
			case got := <-gotCh:
				if got.ForwardTermSignal {
					t.Error("ForwardTermSignal = true, want false")
				}
				if got.EnablePortForwarding != tc.want {
					t.Errorf("EnablePortForwarding = %v, want %v", got.EnablePortForwarding, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for BootstrapInitRunner")
			}
		})
	}
}
