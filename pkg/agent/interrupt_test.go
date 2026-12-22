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

package agent

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
)

type interruptConduitStub struct {
	reqs   []*agentcontrol.DeliverRequest
	status int
	resp   agentcontrol.DeliverResponse
	err    error
}

func (s *interruptConduitStub) DeliverMessage(_ context.Context, _ string, req *agentcontrol.DeliverRequest) (int, agentcontrol.DeliverResponse, error) {
	cp := *req
	s.reqs = append(s.reqs, &cp)
	return s.status, s.resp, s.err
}

func TestAgentManager_Interrupt_ConduitAndFallback(t *testing.T) {
	t.Run("conduit delivers OpInterruptOnly with empty message_ids and submit_keys", func(t *testing.T) {
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{
				ID:              "agent-1",
				Name:            "worker",
				ContainerID:     "ctr-1",
				ContainerStatus: "Up 1 minute",
				Labels: map[string]string{
					"scion.project_id":  "proj-1",
					LabelConduitDeliver: "true",
				},
			}},
		}
		mgr := NewManager(rt).(*AgentManager)
		defer mgr.Close()
		mgr.SetConduitDeliverRuntimes([]string{rt.Name()})
		mgr.newHarness = func(string) api.Harness {
			h, _ := harness.Lookup("claude")
			return h
		}
		stub := &interruptConduitStub{
			status: http.StatusOK,
			resp:   agentcontrol.DeliverResponse{Outcome: agentcontrol.OutcomeDelivered, Stage: agentcontrol.StageInterrupt},
		}
		mgr.SetConduitDeliverer(stub)

		if err := mgr.Interrupt(context.Background(), "worker", "proj-1", true); err != nil {
			t.Fatalf("Interrupt failed: %v", err)
		}
		if len(stub.reqs) != 1 {
			t.Fatalf("expected 1 conduit request, got %d", len(stub.reqs))
		}
		req := stub.reqs[0]
		if req.Op != agentcontrol.OpInterruptOnly {
			t.Errorf("Op = %q, want %q", req.Op, agentcontrol.OpInterruptOnly)
		}
		if len(req.MessageIDs) != 0 {
			t.Errorf("MessageIDs = %v, want empty", req.MessageIDs)
		}
		if len(req.SubmitKeys) != 0 {
			t.Errorf("SubmitKeys = %v, want empty", req.SubmitKeys)
		}
		if !req.CancelStatusRelay {
			t.Errorf("CancelStatusRelay = false, want true")
		}
		wantKeys := []string{"Escape", "C-c"}
		if !reflect.DeepEqual(req.InterruptKeys, wantKeys) {
			t.Errorf("InterruptKeys = %v, want %v", req.InterruptKeys, wantKeys)
		}
	})

	t.Run("conduit 400 from older agent image falls back to exec and raw tmux", func(t *testing.T) {
		var execArgvs [][]string
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{
				ID:              "agent-1",
				Name:            "worker",
				ContainerID:     "ctr-1",
				ContainerStatus: "Up 1 minute",
				Labels: map[string]string{
					"scion.project_id":  "proj-1",
					LabelConduitDeliver: "true",
				},
			}},
			execHandler: func(cmd []string, _ string) (string, error) {
				execArgvs = append(execArgvs, append([]string(nil), cmd...))
				if len(cmd) >= 3 && cmd[0] == "sciontool" && cmd[1] == "deliver" && cmd[2] == "--capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"hook"}`, nil
				}
				if len(cmd) >= 3 && cmd[0] == "sciontool" && cmd[1] == "deliver" && cmd[2] == "--interrupt-only" {
					return "Error: unknown flag: --interrupt-only", errors.New("exit status 1")
				}
				return "", nil
			},
		}
		mgr := NewManager(rt).(*AgentManager)
		defer mgr.Close()
		mgr.SetConduitDeliverRuntimes([]string{rt.Name()})
		mgr.newHarness = func(string) api.Harness {
			h, _ := harness.Lookup("claude")
			return h
		}
		stub := &interruptConduitStub{
			status: http.StatusBadRequest,
			resp:   agentcontrol.DeliverResponse{Outcome: agentcontrol.OutcomeInvalid, Field: agentcontrol.FieldOp},
		}
		mgr.SetConduitDeliverer(stub)

		if err := mgr.Interrupt(context.Background(), "worker", "proj-1", true); err != nil {
			t.Fatalf("Interrupt fallback failed: %v", err)
		}
		// Verify raw tmux steps were executed without any Enter/submit key.
		var tmuxCalls [][]string
		for _, argv := range execArgvs {
			if len(argv) > 0 && argv[0] == "tmux" {
				tmuxCalls = append(tmuxCalls, argv)
			}
		}
		wantTmux := [][]string{
			tmuxdeliver.ExitModeArgv(),
			tmuxdeliver.SendKeyArgv("Escape"),
			tmuxdeliver.SendKeyArgv("C-c"),
		}
		if !reflect.DeepEqual(tmuxCalls, wantTmux) {
			t.Fatalf("raw tmux fallback mismatch:\ngot:  %#v\nwant: %#v", tmuxCalls, wantTmux)
		}
	})

	t.Run("shell harness returns ErrInterruptUnsupported", func(t *testing.T) {
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{
				ID:              "agent-sh",
				Name:            "shell-box",
				ContainerID:     "ctr-sh",
				ContainerStatus: "Up 1 minute",
				Labels:          map[string]string{"scion.project_id": "proj-1"},
			}},
		}
		mgr := NewManager(rt).(*AgentManager)
		defer mgr.Close()
		mgr.newHarness = func(string) api.Harness {
			h, _ := harness.Lookup("shell")
			return h
		}

		err := mgr.Interrupt(context.Background(), "shell-box", "proj-1", true)
		if !errors.Is(err, ErrInterruptUnsupported) {
			t.Fatalf("got err %v, want ErrInterruptUnsupported", err)
		}
	})

	t.Run("exec path invokes sciontool deliver --interrupt-only --cancel-status-relay", func(t *testing.T) {
		var sawDeliverCmd []string
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{
				ID:              "agent-2",
				Name:            "worker-2",
				ContainerID:     "ctr-2",
				ContainerStatus: "Up 1 minute",
				Labels:          map[string]string{"scion.project_id": "proj-1"},
			}},
			execHandler: func(cmd []string, _ string) (string, error) {
				if len(cmd) >= 3 && cmd[0] == "sciontool" && cmd[1] == "deliver" && cmd[2] == "--capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"],"resolved_verify":"none"}`, nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					sawDeliverCmd = append([]string(nil), cmd...)
					return `{"v":1,"outcome":"delivered","stage":"interrupt","attempts":1}`, nil
				}
				return "", nil
			},
		}
		mgr := NewManager(rt).(*AgentManager)
		defer mgr.Close()
		mgr.newHarness = func(string) api.Harness {
			h, _ := harness.Lookup("gemini-cli")
			return h
		}

		if err := mgr.Interrupt(context.Background(), "worker-2", "proj-1", true); err != nil {
			t.Fatalf("Interrupt exec failed: %v", err)
		}
		joined := strings.Join(sawDeliverCmd, " ")
		for _, want := range []string{"--interrupt-only", "--interrupt-key C-c", "--cancel-status-relay"} {
			if !strings.Contains(joined, want) {
				t.Errorf("deliver cmd %q missing %q", joined, want)
			}
		}
	})
}
