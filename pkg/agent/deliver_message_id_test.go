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
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
)

func parseDeliveredEnvelopeMessageID(t *testing.T, text string) string {
	t.Helper()
	const begin = "---BEGIN SCION MESSAGE---\n"
	const end = "\n---END SCION MESSAGE---"
	start := strings.Index(text, begin)
	if start < 0 {
		t.Fatalf("missing begin delimiter in %q", text)
	}
	rest := text[start+len(begin):]
	stop := strings.Index(rest, end)
	if stop < 0 {
		t.Fatalf("missing end delimiter in %q", text)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(rest[:stop]), &env); err != nil {
		t.Fatalf("unmarshal envelope JSON: %v", err)
	}
	id, _ := env["message_id"].(string)
	return id
}

// TestDeliverEnvelopeMessageID_AcrossTransportPaths verifies that an envelope
// carrying message_id reaches all three broker transport paths:
//   - exec `sciontool deliver`
//   - legacy exec (`tmux load-buffer`)
//   - Conduit (`DeliverRequest.Text`)
func TestDeliverEnvelopeMessageID_AcrossTransportPaths(t *testing.T) {
	const msgID = "99999999-8888-7777-6666-555555555555"
	envelope := messages.FormatForDelivery(&messages.StructuredMessage{
		Version:         messages.Version,
		Timestamp:       "2026-12-01T10:00:00Z",
		Sender:          "user:alice@example.com",
		Recipient:       "agent:worker",
		Msg:             "please handle this once",
		Type:            messages.TypeInstruction,
		StoredMessageID: msgID,
	})

	t.Run("exec_sciontool_deliver", func(t *testing.T) {
		var gotStdin string
		var gotArgs []string
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{
				ID:              "agent-exec-1",
				Name:            "agent-exec-1",
				ContainerID:     "ctr-exec-1",
				ContainerStatus: "running",
			}},
			execHandler: func(cmd []string, stdin string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return `{"v":1,"verify":["none","hook"],"ready":["hook","delay"]}` + "\n", nil
				}
				if len(cmd) >= 2 && cmd[0] == "sciontool" && cmd[1] == "deliver" {
					gotArgs = append([]string(nil), cmd...)
					gotStdin = stdin
					return `{"v":1,"outcome":"delivered","stage":"confirm","verified":true,"verify":"hook:prompt-submit","attempts":1}` + "\n", nil
				}
				return "", errors.New("unexpected exec: " + strings.Join(cmd, " "))
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()

		ctx := WithDeliveryMessageID(context.Background(), msgID)
		if err := mgr.Message(ctx, "agent-exec-1", "", envelope, true); err != nil {
			t.Fatalf("Message failed: %v", err)
		}
		if got := parseDeliveredEnvelopeMessageID(t, gotStdin); got != msgID {
			t.Fatalf("sciontool deliver stdin envelope message_id = %q, want %q", got, msgID)
		}
		if !strings.Contains(strings.Join(gotArgs, " "), "--message-id "+msgID) {
			t.Fatalf("expected --message-id %s in args %v", msgID, gotArgs)
		}
	})

	t.Run("legacy_exec", func(t *testing.T) {
		var loadBufStdin string
		rt := &deliverExecMockRuntime{
			agents: []api.AgentInfo{{
				ID:              "agent-legacy-1",
				Name:            "agent-legacy-1",
				ContainerID:     "ctr-legacy-1",
				ContainerStatus: "running",
			}},
			execHandler: func(cmd []string, stdin string) (string, error) {
				if strings.Join(cmd, " ") == "sciontool deliver --capabilities" {
					return "", errors.New("unknown command \"deliver\" for \"sciontool\"")
				}
				if len(cmd) >= 2 && cmd[0] == "tmux" && cmd[1] == "load-buffer" {
					loadBufStdin = stdin
				}
				return "", nil
			},
		}
		mgr := NewManager(rt)
		defer mgr.Close()

		ctx := WithDeliveryMessageID(context.Background(), msgID)
		if err := mgr.Message(ctx, "agent-legacy-1", "", envelope, true); err != nil {
			t.Fatalf("legacy Message failed: %v", err)
		}
		if got := parseDeliveredEnvelopeMessageID(t, loadBufStdin); got != msgID {
			t.Fatalf("legacy tmux load-buffer envelope message_id = %q, want %q", got, msgID)
		}
	})

	t.Run("conduit", func(t *testing.T) {
		var execs []string
		m := newConduitTestManager(t, true, shippedSpec, &execs)
		d := &fakeDeliverer{answers: []fakeAnswer{answer(http.StatusOK, agentcontrol.OutcomeDelivered)}}
		m.SetConduitDeliverer(d)

		err := m.deliver(context.Background(), deliveryRequest{
			agentID:    "test-agent",
			message:    envelope,
			messageIDs: []string{msgID},
		})
		if err != nil {
			t.Fatalf("conduit deliver failed: %v", err)
		}
		if d.calls() != 1 {
			t.Fatalf("expected 1 conduit deliverer call, got %d", d.calls())
		}
		if d.reqs[0].Text == nil {
			t.Fatal("expected non-nil DeliverRequest.Text")
		}
		if got := parseDeliveredEnvelopeMessageID(t, *d.reqs[0].Text); got != msgID {
			t.Fatalf("conduit DeliverRequest.Text envelope message_id = %q, want %q", got, msgID)
		}
	})
}
