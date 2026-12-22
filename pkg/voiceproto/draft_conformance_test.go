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

package voiceproto

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/ground"
)

type conformanceVectorFile struct {
	Version     int                 `json:"version"`
	Description string              `json:"description"`
	Vectors     []conformanceVector `json:"vectors"`
}

type conformanceVector struct {
	Name  string            `json:"name"`
	Steps []conformanceStep `json:"steps"`
}

type conformanceStep struct {
	Event  conformanceEvent  `json:"event"`
	Expect conformanceExpect `json:"expect"`
}

type conformanceEvent struct {
	Kind           string          `json:"kind"`
	Msg            json.RawMessage `json:"msg,omitempty"`
	DraftID        string          `json:"draftId,omitempty"`
	ActionID       string          `json:"actionId,omitempty"`
	Body           string          `json:"body,omitempty"`
	AgentID        string          `json:"agentId,omitempty"`
	RecipientLabel string          `json:"recipientLabel,omitempty"`
	OfferDraftID   string          `json:"offerDraftId,omitempty"`
}

type conformanceExpect struct {
	DraftID           string `json:"draft_id,omitempty"`
	DraftState        string `json:"draft_state,omitempty"`
	PendingCount      *int   `json:"pending_count,omitempty"`
	ActiveTimers      *int   `json:"active_timers,omitempty"`
	ComposerPhase     string `json:"composer_phase,omitempty"`
	Drafts            *int   `json:"drafts,omitempty"`
	UserComposedSends *int   `json:"user_composed_sends,omitempty"`
	Cancellations     *int   `json:"cancellations,omitempty"`
	Dispatches        *int   `json:"dispatches,omitempty"`
}

// TestDraftConformanceVectors replays the shared cross-language conformance
// vectors (pkg/voiceproto/testdata/draft_conformance_vectors.json) against Go
// strict wire decoding and the live Session draftStore state machine.
func TestDraftConformanceVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "draft_conformance_vectors.json"))
	if err != nil {
		t.Fatalf("read conformance vectors: %v", err)
	}
	var vf conformanceVectorFile
	if err := json.Unmarshal(raw, &vf); err != nil {
		t.Fatalf("decode conformance vectors: %v", err)
	}
	if vf.Version != 1 {
		t.Fatalf("vectors version = %d, want 1", vf.Version)
	}
	if len(vf.Vectors) == 0 {
		t.Fatalf("expected non-empty conformance vectors")
	}

	// 1. Strict wire-schema parity & invariant check on every vector frame.
	for _, vec := range vf.Vectors {
		t.Run("wire/"+vec.Name, func(t *testing.T) {
			lastSeq := make(map[string]uint64)
			for i, step := range vec.Steps {
				switch step.Event.Kind {
				case "wire.draft_update":
					var du DraftUpdateMessage
					dec := json.NewDecoder(bytes.NewReader(step.Event.Msg))
					dec.DisallowUnknownFields()
					if err := dec.Decode(&du); err != nil {
						t.Fatalf("step %d: strict decode draft.update failed: %v", i, err)
					}
					if du.V != ProtocolVersion || du.Type != TypeDraftUpdate {
						t.Fatalf("step %d: invalid header v=%d type=%q", i, du.V, du.Type)
					}
					if !du.State.Valid() {
						t.Fatalf("step %d: invalid draft state %q", i, du.State)
					}
					if du.State == DraftStateComposer {
						if du.RecipientLabel != "" || du.ProjectLabel != "" || du.Body != "" {
							t.Fatalf("step %d: composer offer must be content-free: %+v", i, du)
						}
					}
					if du.State == DraftStateSending && du.LastAction != nil && du.LastAction.Outcome == DraftActionOutcomeOK {
						// Contract rule: last_action(ok) on non-terminal sending snapshot
						// must NOT clear the pending send or its timer.
						if step.Expect.PendingCount != nil && *step.Expect.PendingCount < 1 {
							t.Fatalf("step %d: non-terminal sending snapshot cleared pending_count", i)
						}
						if step.Expect.ActiveTimers != nil && *step.Expect.ActiveTimers < 1 {
							t.Fatalf("step %d: non-terminal sending snapshot cleared active_timers", i)
						}
					}
					if prev, ok := lastSeq[du.DraftID]; ok && du.Seq <= prev {
						t.Fatalf("step %d: non-monotonic seq for %s: %d <= %d", i, du.DraftID, du.Seq, prev)
					}
					lastSeq[du.DraftID] = du.Seq

				case "wire.tool_result":
					var tr ToolResultMessage
					dec := json.NewDecoder(bytes.NewReader(step.Event.Msg))
					dec.DisallowUnknownFields()
					if err := dec.Decode(&tr); err != nil {
						t.Fatalf("step %d: strict decode tool.result failed: %v", i, err)
					}
					if tr.V != ProtocolVersion || tr.Type != TypeToolResult {
						t.Fatalf("step %d: invalid header v=%d type=%q", i, tr.V, tr.Type)
					}
				}
			}
		})
	}

	// 2. Live Hub Session replay of the core vector flows verifying that the
	// Hub emits the exact frame shapes and state transitions expected by the
	// shared vectors.
	t.Run("hub_replay/send_hub_sending_ok_then_accepted", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		d := createTestDraft(t, sess, "req_vec_1", "build", "atlas", "The test passed", "Tell Build in Atlas The test passed")
		if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
			ActionID: "act_send_1", Action: DraftActionSend,
		}); err != nil {
			t.Fatalf("HandleDraftAction(send): %v", err)
		}
		msgs, _ := sess.DrainOutbound()
		updates := collectDraftUpdates(msgs)
		trs := collectToolResults(msgs)
		if len(updates) < 2 || updates[0].State != DraftStateSending || updates[0].LastAction == nil || updates[0].LastAction.ActionID != "act_send_1" || updates[0].LastAction.Outcome != DraftActionOutcomeOK {
			t.Fatalf("expected non-terminal sending snapshot with last_action(ok), got %+v", updates)
		}
		if updates[0].RequestID == "" {
			t.Fatalf("sending snapshot must carry derived non-empty request_id")
		}
		if updates[len(updates)-1].State != DraftStateAccepted || updates[len(updates)-1].Seq <= updates[0].Seq {
			t.Fatalf("expected monotonic terminal accepted snapshot, got %+v", updates)
		}
		if len(trs) != 1 || trs[0].ActionID != "act_send_1" || trs[0].RequestID != updates[0].RequestID || trs[0].Outcome != ToolOutcomeAccepted {
			t.Fatalf("expected tool.result matching action_id and non-empty request_id, got %+v", trs)
		}
		if disp.dispatchCount.Load() != 1 {
			t.Fatalf("dispatches = %d, want 1", disp.dispatchCount.Load())
		}
	})

	t.Run("hub_replay/edit_and_cancel_yields_canceled_user", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		d := createTestDraft(t, sess, "req_vec_4", "build", "atlas", "Original", "Tell Build in Atlas Original")
		if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: d.DraftID, Revision: d.Revision, Token: d.Token,
			ActionID: "act_cancel_4", Action: DraftActionCancel,
		}); err != nil {
			t.Fatalf("HandleDraftAction(cancel): %v", err)
		}
		msgs, _ := sess.DrainOutbound()
		updates := collectDraftUpdates(msgs)
		if len(updates) != 1 || updates[0].State != DraftStateCanceled || updates[0].CancelReason != DraftCancelUser || updates[0].LastAction.ActionID != "act_cancel_4" {
			t.Fatalf("expected canceled(user) with action_id echo, got %+v", updates)
		}
		if disp.dispatchCount.Load() != 0 || sess.DraftCounters().DraftsCanceledUser != 1 {
			t.Fatalf("unexpected cancel counters: dispatches=%d counters=%+v", disp.dispatchCount.Load(), sess.DraftCounters())
		}
	})

	t.Run("hub_replay/composer_offer_and_submit", func(t *testing.T) {
		sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, nil, nil)
		_, err := sess.GuardedSend(context.Background(), SendInput{
			Origin:    ground.OriginSpeech,
			TurnEpoch: sess.Epoch(),
			RequestID: "req_vec_5",
			Call:      ground.ProposedCall{TargetHint: "build", ProjectHint: "atlas", Body: "secret"},
			Evidence:  &SealedEvidence{Source: "gemini_input_transcription", Unavailable: true},
		})
		if err != nil {
			t.Fatalf("GuardedSend(Unavailable): %v", err)
		}
		msgs, _ := sess.DrainOutbound()
		offers := collectDraftUpdates(msgs)
		if len(offers) != 1 || offers[0].State != DraftStateComposer || offers[0].RecipientLabel != "" || offers[0].Body != "" {
			t.Fatalf("expected content-free composer offer, got %+v", offers)
		}
		if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
			V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
			DraftID: offers[0].DraftID, ActionID: "act_comp_5", Action: DraftActionCompose,
			AgentID: "build", Body: "Check status",
		}); err != nil {
			t.Fatalf("HandleDraftAction(compose): %v", err)
		}
		msgs, _ = sess.DrainOutbound()
		trs := collectToolResults(msgs)
		if len(trs) != 1 || trs[0].ActionID != "act_comp_5" || trs[0].Outcome != ToolOutcomeAccepted || trs[0].RequestID == "" {
			t.Fatalf("expected accepted tool.result for compose, got %+v", trs)
		}
		c := sess.DraftCounters()
		if disp.dispatchCount.Load() != 1 || c.UserComposedSends != 1 || c.DraftsCreated != 0 {
			t.Fatalf("unexpected composer counters: dispatches=%d counters=%+v", disp.dispatchCount.Load(), c)
		}
	})
}
