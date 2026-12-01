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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
)

func TestSendMessage_TypedErrAgentNotFoundReturns404(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "agent.ErrAgentNotFound",
			err:  agent.ErrAgentNotFound,
		},
		{
			name: "wrapped agent.ErrAgentNotFound",
			err:  fmt.Errorf("delivery target missing: %w", agent.ErrAgentNotFound),
		},
		{
			name: "runtimebroker.ErrAgentNotFound",
			err:  ErrAgentNotFound,
		},
		{
			name: "runtimebroker agentNotFoundError",
			err:  &agentNotFoundError{slug: "test-agent-1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			srv.manager.(*mockManager).messageErr = tc.err

			w := postBrokerMessage(t, srv, "", MessageRequest{Message: "hello"})
			if w.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want %d (body: %s)", w.Code, http.StatusNotFound, w.Body.String())
			}

			var resp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to decode error response: %v", err)
			}
			if resp.Error.Code != ErrCodeAgentNotFound {
				t.Errorf("error code = %q, want %q", resp.Error.Code, ErrCodeAgentNotFound)
			}
			if resp.Error.Message != "Agent not found" {
				t.Errorf("error message = %q, want %q", resp.Error.Message, "Agent not found")
			}
		})
	}
}

func TestSendMessage_UntypedNotFoundTextUsesRuntimeOpError(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "tmux session not found",
			err:  errors.New("can't find session: scion: not found"),
		},
		{
			name: "harness file not found",
			err:  errors.New("harness file /etc/scion/harness.json not found"),
		},
		{
			name: "runtime resource not found",
			err:  errors.New("runtime resource not found"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			srv.manager.(*mockManager).messageErr = tc.err

			w := postBrokerMessage(t, srv, "", MessageRequest{Message: "hello"})
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want %d (body: %s)", w.Code, http.StatusInternalServerError, w.Body.String())
			}

			var resp ErrorResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("failed to decode error response: %v", err)
			}
			if resp.Error.Code != ErrCodeRuntimeError {
				t.Errorf("error code = %q, want %q", resp.Error.Code, ErrCodeRuntimeError)
			}
			if resp.Error.Message != "Failed to send message to agent" {
				t.Errorf("error message = %q, want %q", resp.Error.Message, "Failed to send message to agent")
			}
		})
	}
}

func TestSendMessage_RealAgentManagerErrorClassification(t *testing.T) {
	t.Run("missing container returns 404 (buffered)", func(t *testing.T) {
		mockRT := &scionrt.MockRuntime{
			ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				return nil, nil
			},
		}
		mgr := agent.NewManager(mockRT)
		t.Cleanup(mgr.Close)

		srv := newTestServer(t)
		srv.manager = mgr

		w := postBrokerMessage(t, srv, "", MessageRequest{Message: "hello"})
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d (body: %s)", w.Code, http.StatusNotFound, w.Body.String())
		}
		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode error response: %v", err)
		}
		if resp.Error.Code != ErrCodeAgentNotFound {
			t.Errorf("error code = %q, want %q", resp.Error.Code, ErrCodeAgentNotFound)
		}
	})

	t.Run("missing container returns 404 (interrupt)", func(t *testing.T) {
		mockRT := &scionrt.MockRuntime{
			ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				return nil, nil
			},
		}
		mgr := agent.NewManager(mockRT)
		t.Cleanup(mgr.Close)

		srv := newTestServer(t)
		srv.manager = mgr

		w := postBrokerMessage(t, srv, "", MessageRequest{Message: "hello", Interrupt: true})
		if w.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d (body: %s)", w.Code, http.StatusNotFound, w.Body.String())
		}
		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode error response: %v", err)
		}
		if resp.Error.Code != ErrCodeAgentNotFound {
			t.Errorf("error code = %q, want %q", resp.Error.Code, ErrCodeAgentNotFound)
		}
	})

	t.Run("running container with exec not-found error returns 500 runtime_error", func(t *testing.T) {
		mockRT := &scionrt.MockRuntime{
			ListFunc: func(ctx context.Context, filter map[string]string) ([]api.AgentInfo, error) {
				return []api.AgentInfo{{
					ContainerID: "c1",
					Name:        "test-agent-1",
					Phase:       string(state.PhaseRunning),
					Labels:      map[string]string{"scion.name": "test-agent-1"},
				}}, nil
			},
			ExecFunc: func(ctx context.Context, id string, cmd []string) (string, error) {
				return "", errors.New("tmux: session scion not found")
			},
		}
		mgr := agent.NewManager(mockRT)
		t.Cleanup(mgr.Close)

		srv := newTestServer(t)
		srv.manager = mgr

		w := postBrokerMessage(t, srv, "", MessageRequest{Message: "hello", Interrupt: true})
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d (body: %s)", w.Code, http.StatusInternalServerError, w.Body.String())
		}
		var resp ErrorResponse
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("failed to decode error response: %v", err)
		}
		if resp.Error.Code != ErrCodeRuntimeError {
			t.Errorf("error code = %q, want %q", resp.Error.Code, ErrCodeRuntimeError)
		}
	})
}
