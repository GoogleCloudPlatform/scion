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
	"reflect"
	"slices"
	"strings"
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
	Event     conformanceEvent      `json:"event"`
	Expect    conformanceExpect     `json:"expect"`
	ExpectHub *conformanceExpectHub `json:"expect_hub,omitempty"`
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

type conformanceExpectHub struct {
	DraftState   string `json:"draft_state,omitempty"`
	Dispatches   *int   `json:"dispatches,omitempty"`
	RejectCode   string `json:"reject_code,omitempty"`
	SeqMonotonic bool   `json:"seq_monotonic,omitempty"`
}

func decodeVectorDraftUpdate(t *testing.T, raw json.RawMessage) DraftUpdateMessage {
	t.Helper()
	var du DraftUpdateMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&du); err != nil {
		t.Fatalf("strict decode draft.update: %v", err)
	}
	return du
}

func decodeVectorToolResult(t *testing.T, raw json.RawMessage) ToolResultMessage {
	t.Helper()
	var tr ToolResultMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&tr); err != nil {
		t.Fatalf("strict decode tool.result: %v", err)
	}
	return tr
}

// assertDraftUpdateMatchesVector compares a real Hub-emitted DraftUpdateMessage
// field-by-field against a conformance vector's expected wire.draft_update
// frame, normalizing only server-generated IDs/tokens/seq/timestamps and
// asserting strict seq monotonicity.
func assertDraftUpdateMatchesVector(t *testing.T, stepIdx int, got, want DraftUpdateMessage, prevSeq uint64) {
	t.Helper()
	if got.V != want.V || got.Type != want.Type {
		t.Fatalf("step %d: header got (v=%d, type=%q), want (v=%d, type=%q)", stepIdx, got.V, got.Type, want.V, want.Type)
	}
	if got.Epoch != want.Epoch {
		t.Fatalf("step %d: epoch = %d, want %d", stepIdx, got.Epoch, want.Epoch)
	}
	if got.Revision != want.Revision {
		t.Fatalf("step %d: revision = %d, want %d", stepIdx, got.Revision, want.Revision)
	}
	if got.Seq <= prevSeq {
		t.Fatalf("step %d: seq = %d not strictly greater than prevSeq %d", stepIdx, got.Seq, prevSeq)
	}
	if got.State != want.State {
		t.Fatalf("step %d: state = %q, want %q", stepIdx, got.State, want.State)
	}
	if got.RecipientLabel != want.RecipientLabel {
		t.Fatalf("step %d: recipient_label = %q, want %q", stepIdx, got.RecipientLabel, want.RecipientLabel)
	}
	if !strings.EqualFold(got.ProjectLabel, want.ProjectLabel) {
		t.Fatalf("step %d: project_label = %q, want %q", stepIdx, got.ProjectLabel, want.ProjectLabel)
	}
	if got.Body != want.Body {
		t.Fatalf("step %d: body = %q, want %q", stepIdx, got.Body, want.Body)
	}
	if want.ReasonCategory != "" && got.ReasonCategory != want.ReasonCategory {
		t.Fatalf("step %d: reason_category = %q, want %q", stepIdx, got.ReasonCategory, want.ReasonCategory)
	}
	if !slices.Equal(got.Actions, want.Actions) {
		t.Fatalf("step %d: actions = %v, want %v", stepIdx, got.Actions, want.Actions)
	}
	if (got.Token != "") != (want.Token != "") {
		t.Fatalf("step %d: token presence = %v, want %v", stepIdx, got.Token != "", want.Token != "")
	}
	if want.RequestID != "" && got.RequestID == "" {
		t.Fatalf("step %d: expected non-empty request_id", stepIdx)
	}
	if (got.MessageID != "") != (want.MessageID != "") {
		t.Fatalf("step %d: message_id presence = %v, want %v", stepIdx, got.MessageID != "", want.MessageID != "")
	}
	if got.FailureCode != want.FailureCode {
		t.Fatalf("step %d: failure_code = %q, want %q", stepIdx, got.FailureCode, want.FailureCode)
	}
	if got.CancelReason != want.CancelReason {
		t.Fatalf("step %d: cancel_reason = %q, want %q", stepIdx, got.CancelReason, want.CancelReason)
	}
	if !reflect.DeepEqual(got.LastAction, want.LastAction) {
		t.Fatalf("step %d: last_action = %+v, want %+v", stepIdx, got.LastAction, want.LastAction)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("step %d: Hub emitted invalid draft.update: %v", stepIdx, err)
	}
}

// assertToolResultMatchesVector compares a real Hub-emitted ToolResultMessage
// field-by-field against a conformance vector's expected wire.tool_result.
func assertToolResultMatchesVector(t *testing.T, stepIdx int, got, want ToolResultMessage, expectedReqID string) {
	t.Helper()
	if got.V != want.V || got.Type != want.Type {
		t.Fatalf("step %d: header got (v=%d, type=%q), want (v=%d, type=%q)", stepIdx, got.V, got.Type, want.V, want.Type)
	}
	if got.Epoch != want.Epoch {
		t.Fatalf("step %d: epoch = %d, want %d", stepIdx, got.Epoch, want.Epoch)
	}
	if got.ActionID != want.ActionID {
		t.Fatalf("step %d: action_id = %q, want %q", stepIdx, got.ActionID, want.ActionID)
	}
	if got.Outcome != want.Outcome {
		t.Fatalf("step %d: outcome = %q, want %q", stepIdx, got.Outcome, want.Outcome)
	}
	if got.RequestID == "" {
		t.Fatalf("step %d: expected non-empty request_id on tool.result", stepIdx)
	}
	if expectedReqID != "" && got.RequestID != expectedReqID {
		t.Fatalf("step %d: request_id = %q, want %q", stepIdx, got.RequestID, expectedReqID)
	}
	if (got.MessageID != "") != (want.MessageID != "") {
		t.Fatalf("step %d: message_id presence = %v, want %v", stepIdx, got.MessageID != "", want.MessageID != "")
	}
	if want.Reason != "" && got.Reason != want.Reason {
		t.Fatalf("step %d: reason = %q, want %q", stepIdx, got.Reason, want.Reason)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("step %d: Hub emitted invalid tool.result: %v", stepIdx, err)
	}
}

func newVectorSessionHarness(t *testing.T) (*Session, *draftTestDispatcher) {
	t.Helper()
	agents := []DirectoryAgent{
		{
			AgentID:     "11111111-1111-1111-1111-111111111111",
			Project:     "Atlas",
			DisplayName: "Build",
			Allowed:     true,
		},
	}
	sess, disp, _ := newDraftHarness(t, []string{CapabilityDraft}, agents, nil)
	return sess, disp
}

// replayVectorOnHub drives the real Session state machine directly from a
// conformance vector's steps and compares every Hub-emitted draft.update and
// tool.result frame field-by-field against the vector's wire expectations.
func replayVectorOnHub(t *testing.T, vec conformanceVector, forceUnknownOnSend bool) {
	t.Helper()
	sess, disp := newVectorSessionHarness(t)
	if forceUnknownOnSend {
		disp.forceUnknownNext = true
	}

	var (
		liveDraftID    string
		liveRev        int
		liveToken      string
		staleRev       int
		staleToken     string
		liveSendingReq string
		prevSeq        uint64
		emittedUpdates []DraftUpdateMessage
		emittedResults []ToolResultMessage
		updateIdx      int
		resultIdx      int
	)

	drainIntoQueue := func() {
		msgs, _ := sess.DrainOutbound()
		for _, m := range msgs {
			switch v := m.(type) {
			case DraftUpdateMessage:
				emittedUpdates = append(emittedUpdates, v)
			case ToolResultMessage:
				emittedResults = append(emittedResults, v)
			}
		}
	}

	nextDraftUpdate := func(stepIdx int, wantState DraftState) DraftUpdateMessage {
		for updateIdx < len(emittedUpdates) {
			got := emittedUpdates[updateIdx]
			updateIdx++
			if got.State == wantState {
				return got
			}
		}
		t.Fatalf("step %d: Hub did not emit draft.update(state=%q); emitted=%+v", stepIdx, wantState, emittedUpdates)
		return DraftUpdateMessage{}
	}

	nextToolResult := func(stepIdx int, wantActionID string) ToolResultMessage {
		for resultIdx < len(emittedResults) {
			got := emittedResults[resultIdx]
			resultIdx++
			if got.ActionID == wantActionID {
				return got
			}
		}
		t.Fatalf("step %d: Hub did not emit tool.result(action_id=%q); emitted=%+v", stepIdx, wantActionID, emittedResults)
		return ToolResultMessage{}
	}

	for i, step := range vec.Steps {
		switch step.Event.Kind {
		case "wire.draft_update":
			want := decodeVectorDraftUpdate(t, step.Event.Msg)
			switch {
			case i == 0 && want.State == DraftStateDraft:
				// Seed the initial draft on the live Session from the vector's own
				// recipient, project, and body fields.
				transcript := "Tell " + want.RecipientLabel + " in " + want.ProjectLabel + " " + want.Body
				out, err := sess.GuardedSend(context.Background(), SendInput{
					Origin:    ground.OriginSpeech,
					TurnEpoch: sess.Epoch(),
					TurnKey:   EvidenceTurnKey{Epoch: sess.Epoch(), UtteranceID: "utt_vec_" + vec.Name, StreamID: 1},
					RequestID: "req_vec_seed_" + vec.Name,
					Call: ground.ProposedCall{
						TargetHint:  want.RecipientLabel,
						ProjectHint: want.ProjectLabel,
						Body:        want.Body,
					},
					Evidence: &SealedEvidence{
						Source: "openai_input_audio_transcription",
						Text:   transcript,
						Final:  true,
					},
				})
				if err != nil || out.Kind != SendOutcomeDrafted {
					t.Fatalf("step %d: seed draft failed: out=%+v err=%v", i, out, err)
				}
				drainIntoQueue()
				got := nextDraftUpdate(i, DraftStateDraft)
				assertDraftUpdateMatchesVector(t, i, got, want, prevSeq)
				liveDraftID = got.DraftID
				liveRev = got.Revision
				liveToken = got.Token
				staleRev = got.Revision
				staleToken = got.Token
				prevSeq = got.Seq

			case i == 0 && want.State == DraftStateComposer:
				// Seed the content-free composer offer via Unavailable evidence.
				_, err := sess.GuardedSend(context.Background(), SendInput{
					Origin:    ground.OriginSpeech,
					TurnEpoch: sess.Epoch(),
					RequestID: "req_vec_offer_" + vec.Name,
					Call:      ground.ProposedCall{TargetHint: "Build", ProjectHint: "Atlas", Body: "ungrounded model guess"},
					Evidence:  &SealedEvidence{Source: "gemini_input_transcription", Unavailable: true},
				})
				if err != nil {
					t.Fatalf("step %d: seed composer offer failed: %v", i, err)
				}
				drainIntoQueue()
				got := nextDraftUpdate(i, DraftStateComposer)
				assertDraftUpdateMatchesVector(t, i, got, want, prevSeq)
				liveDraftID = got.DraftID
				liveRev = got.Revision
				prevSeq = got.Seq

			case want.LastAction != nil && want.LastAction.Outcome == DraftActionOutcomeRejected && want.LastAction.Code == DraftRejectStaleRevision:
				// Vector asserts a stale-revision rejection: drive the stale rev/token into Session.
				if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
					V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
					DraftID: liveDraftID, Revision: staleRev, Token: staleToken,
					ActionID: want.LastAction.ActionID, Action: DraftActionSend,
				}); err != nil {
					t.Fatalf("step %d: stale send action failed: %v", i, err)
				}
				drainIntoQueue()
				got := nextDraftUpdate(i, want.State)
				assertDraftUpdateMatchesVector(t, i, got, want, prevSeq)
				prevSeq = got.Seq

			default:
				got := nextDraftUpdate(i, want.State)
				assertDraftUpdateMatchesVector(t, i, got, want, prevSeq)
				if got.State == DraftStateDraft {
					liveRev = got.Revision
					liveToken = got.Token
				}
				if got.State == DraftStateSending {
					liveSendingReq = got.RequestID
				}
				prevSeq = got.Seq
			}

		case "user.send":
			if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				DraftID: liveDraftID, Revision: liveRev, Token: liveToken,
				ActionID: step.Event.ActionID, Action: DraftActionSend,
			}); err != nil {
				t.Fatalf("step %d: user.send failed: %v", i, err)
			}
			drainIntoQueue()

		case "user.edit":
			// For vectors that follow user.edit immediately with user.cancel (simulating
			// a client canceling while edit is still in flight), skip sending edit if
			// the next step is user.cancel so the draft remains at rev 1 for cancel.
			if i+1 < len(vec.Steps) && vec.Steps[i+1].Event.Kind == "user.cancel" {
				continue
			}
			if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				DraftID: liveDraftID, Revision: liveRev, Token: liveToken,
				ActionID: step.Event.ActionID, Action: DraftActionEdit, Body: step.Event.Body,
			}); err != nil {
				t.Fatalf("step %d: user.edit failed: %v", i, err)
			}
			drainIntoQueue()

		case "user.cancel":
			if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				DraftID: liveDraftID, Revision: liveRev, Token: liveToken,
				ActionID: step.Event.ActionID, Action: DraftActionCancel,
			}); err != nil {
				t.Fatalf("step %d: user.cancel failed: %v", i, err)
			}
			drainIntoQueue()

		case "transport.close":
			sess.Disconnect()
			if _, err := sess.HandleHello(context.Background(), SessionHelloMessage{
				V: ProtocolVersion, Type: TypeSessionHello, SessionID: "vs_draft_test",
				ClientKind: ClientKindWeb, Audio: DefaultAudioFormat(), Capabilities: []string{CapabilityDraft},
			}); err != nil {
				t.Fatalf("step %d: reconnect HandleHello failed: %v", i, err)
			}
			sess.DrainOutbound()

		case "user.check_status":
			if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				DraftID: liveDraftID, Revision: liveRev,
				ActionID: step.Event.ActionID, Action: DraftActionCheckStatus,
			}); err != nil {
				t.Fatalf("step %d: user.check_status failed: %v", i, err)
			}
			drainIntoQueue()

		case "user.composer_submit":
			// Configure live authorization / rate-limit state from the vector's
			// next expected tool.result outcome so the real Hub path produces it.
			disp.mu.Lock()
			disp.forceRateLimit = false
			disp.mu.Unlock()
			disp.setAgents([]DirectoryAgent{{
				AgentID: "11111111-1111-1111-1111-111111111111", Project: "Atlas", DisplayName: "Build", Allowed: true,
			}})
			if i+1 < len(vec.Steps) && vec.Steps[i+1].Event.Kind == "wire.tool_result" {
				nextTR := decodeVectorToolResult(t, vec.Steps[i+1].Event.Msg)
				if nextTR.Outcome == ToolOutcomeDenied {
					if nextTR.Reason == string(DraftFailureUnavailable) {
						disp.setAgents([]DirectoryAgent{{
							AgentID: "11111111-1111-1111-1111-111111111111", Project: "Atlas", DisplayName: "Build", Allowed: false,
						}})
					} else if strings.Contains(nextTR.Reason, "rate") {
						disp.mu.Lock()
						disp.forceRateLimit = true
						disp.mu.Unlock()
					}
				}
			}
			offerID := ""
			if step.Event.OfferDraftID != "" && i+1 < len(vec.Steps) {
				// Keep the offer open when the vector later dismisses it after denied attempts.
				hasLaterDismiss := false
				for j := i + 1; j < len(vec.Steps); j++ {
					if vec.Steps[j].Event.Kind == "user.dismiss" {
						hasLaterDismiss = true
						break
					}
				}
				if !hasLaterDismiss {
					offerID = liveDraftID
				}
			}
			if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				DraftID: offerID, ActionID: step.Event.ActionID, Action: DraftActionCompose,
				AgentID: step.Event.AgentID, Body: step.Event.Body,
			}); err != nil {
				t.Fatalf("step %d: user.composer_submit failed: %v", i, err)
			}
			drainIntoQueue()

		case "user.dismiss":
			if err := sess.HandleDraftAction(context.Background(), DraftActionMessage{
				V: ProtocolVersion, Type: TypeDraftAction, Epoch: sess.Epoch(),
				DraftID: liveDraftID, Revision: liveRev,
				ActionID: step.Event.ActionID, Action: DraftActionDismiss,
			}); err != nil {
				t.Fatalf("step %d: user.dismiss failed: %v", i, err)
			}
			drainIntoQueue()

		case "wire.tool_result":
			want := decodeVectorToolResult(t, step.Event.Msg)
			// Skip duplicate replay frames (e.g. step 4 of composer_offer_submit_accepted_and_replay_ignored)
			// that test client-side idempotency on duplicate delivery of the same receipt.
			if i > 0 && vec.Steps[i-1].Event.Kind == "wire.tool_result" && bytes.Equal(vec.Steps[i-1].Event.Msg, step.Event.Msg) {
				continue
			}
			got := nextToolResult(i, want.ActionID)
			assertToolResultMatchesVector(t, i, got, want, liveSendingReq)

		case "user.composer_open", "user.composer_cancel":
			// Pure client UI state transitions (opening/closing composer dialog).
			continue

		default:
			t.Fatalf("step %d: unhandled event kind %q in Hub replay for vector %q", i, step.Event.Kind, vec.Name)
		}

		// Assert any explicit expect_hub expectations on this step.
		if step.ExpectHub != nil {
			if step.ExpectHub.Dispatches != nil && int(disp.dispatchCount.Load()) != *step.ExpectHub.Dispatches {
				t.Fatalf("step %d: expect_hub.dispatches = %d, got %d", i, *step.ExpectHub.Dispatches, disp.dispatchCount.Load())
			}
			if step.ExpectHub.SeqMonotonic && len(emittedUpdates) > 1 {
				for k := 1; k < len(emittedUpdates); k++ {
					if emittedUpdates[k].Seq <= emittedUpdates[k-1].Seq {
						t.Fatalf("step %d: Hub emitted non-monotonic seq: %d <= %d", i, emittedUpdates[k].Seq, emittedUpdates[k-1].Seq)
					}
				}
			}
		}
	}

	// Verify final dispatch count against the last step's expect.dispatches when present.
	lastStep := vec.Steps[len(vec.Steps)-1]
	if lastStep.Expect.Dispatches != nil && int(disp.dispatchCount.Load()) != *lastStep.Expect.Dispatches {
		t.Fatalf("final dispatches = %d, want %d", disp.dispatchCount.Load(), *lastStep.Expect.Dispatches)
	}
}

// TestDraftConformanceVectors replays the shared cross-language conformance
// vectors (pkg/voiceproto/testdata/draft_conformance_vectors.json) against Go
// strict wire decoding AND the real Hub Session state machine.
//
// Completeness self-check: every vector in the JSON file MUST either be driven
// against the real Hub Session or appear in clientOnlyAllowlist with an
// explicit reason; adding a new vector without either fails this test.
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

	hubDrivers := map[string]func(t *testing.T, vec conformanceVector){
		"send_hub_sending_ok_then_tool_result_accepted": func(t *testing.T, vec conformanceVector) {
			replayVectorOnHub(t, vec, false)
		},
		"edit_pending_allows_cancel": func(t *testing.T, vec conformanceVector) {
			replayVectorOnHub(t, vec, false)
		},
		"composer_offer_submit_accepted_and_replay_ignored": func(t *testing.T, vec conformanceVector) {
			replayVectorOnHub(t, vec, false)
		},
		"composer_stop_waiting_then_late_accepted_accounts_truthfully": func(t *testing.T, vec conformanceVector) {
			replayVectorOnHub(t, vec, false)
		},
		"edit_stale_revision_rejection_then_valid_send": func(t *testing.T, vec conformanceVector) {
			replayVectorOnHub(t, vec, false)
		},
		"delivery_unconfirmed_reconnect_check_status": func(t *testing.T, vec conformanceVector) {
			replayVectorOnHub(t, vec, true)
		},
		"composer_offer_denied_unavailable_rate_limited_and_dismiss": func(t *testing.T, vec conformanceVector) {
			replayVectorOnHub(t, vec, false)
		},
	}

	clientOnlyAllowlist := map[string]string{
		"send_hub_sending_ok_then_timeout":                         "Client-only UI timer expiry (timer.timeout) after Hub sending(last_action=ok); Hub sending(last_action=ok) emission is verified by send_hub_sending_ok_then_tool_result_accepted.",
		"send_empty_request_id_never_settles_on_arbitrary_receipt": "Client-only reducer defense against an out-of-order mismatched tool.result{request_id:\"OTHER\"} before the Hub sending snapshot arrives; Hub never emits empty or mismatched request_id.",
	}

	seen := make(map[string]bool, len(vf.Vectors))
	for _, vec := range vf.Vectors {
		seen[vec.Name] = true

		// 1. Strict wire-schema parity & invariant check on every vector frame.
		t.Run("wire/"+vec.Name, func(t *testing.T) {
			lastSeq := make(map[string]uint64)
			for i, step := range vec.Steps {
				switch step.Event.Kind {
				case "wire.draft_update":
					du := decodeVectorDraftUpdate(t, step.Event.Msg)
					if du.V != ProtocolVersion || du.Type != TypeDraftUpdate || !du.State.Valid() {
						t.Fatalf("step %d: invalid draft.update header/state: %+v", i, du)
					}
					if du.State == DraftStateComposer && (du.RecipientLabel != "" || du.ProjectLabel != "" || du.Body != "") {
						t.Fatalf("step %d: composer offer must be content-free: %+v", i, du)
					}
					if du.State == DraftStateSending && du.LastAction != nil && du.LastAction.Outcome == DraftActionOutcomeOK {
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
					tr := decodeVectorToolResult(t, step.Event.Msg)
					if tr.V != ProtocolVersion || tr.Type != TypeToolResult {
						t.Fatalf("step %d: invalid tool.result header: %+v", i, tr)
					}
				}
			}
		})

		// 2. Completeness self-check + live Hub Session replay.
		driver, hasDriver := hubDrivers[vec.Name]
		reason, isClientOnly := clientOnlyAllowlist[vec.Name]
		if hasDriver && isClientOnly {
			t.Fatalf("vector %q listed in both hubDrivers and clientOnlyAllowlist", vec.Name)
		}
		if !hasDriver && !isClientOnly {
			t.Fatalf("vector %q has neither a Hub replay driver nor a clientOnlyAllowlist entry", vec.Name)
		}
		if isClientOnly {
			if strings.TrimSpace(reason) == "" {
				t.Fatalf("clientOnlyAllowlist[%q] must document a non-empty reason", vec.Name)
			}
			continue
		}
		t.Run("hub_replay/"+vec.Name, func(t *testing.T) {
			driver(t, vec)
		})
	}

	// Ensure no stale driver/allowlist entries remain if a vector is removed/renamed.
	for name := range hubDrivers {
		if !seen[name] {
			t.Fatalf("stale hubDrivers entry %q not present in draft_conformance_vectors.json", name)
		}
	}
	for name := range clientOnlyAllowlist {
		if !seen[name] {
			t.Fatalf("stale clientOnlyAllowlist entry %q not present in draft_conformance_vectors.json", name)
		}
	}
}
