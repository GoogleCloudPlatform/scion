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

package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

var _ voiceproto.RecallProvider = (*Adapter)(nil)

// readCallFromPlan validates a fully assembled read_context call. A call
// without an id or with malformed arguments is an invalid provider response.
func (a *Adapter) readCallFromPlan(callID, finalArgs string, hasFinal bool, bufArgs, requestID string) (*recall.ReadCall, error) {
	id := strings.TrimSpace(callID)
	if id == "" {
		return nil, fmt.Errorf("%w: tool call missing call_id", voiceproto.ErrInvalidProviderResponse)
	}
	raw := finalArgs
	if !hasFinal {
		raw = bufArgs
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return nil, fmt.Errorf("%w: malformed read_context arguments json", voiceproto.ErrInvalidProviderResponse)
	}
	args, err := recall.ParseArgsForKinds(v, effectiveRecallKinds(a.cfg))
	if errors.Is(err, recall.ErrKindDisabled) {
		return nil, &voiceproto.ReadDisabledError{Kind: recall.InboxKindOf(v)}
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", voiceproto.ErrInvalidProviderResponse, err)
	}
	return &recall.ReadCall{ProviderToolCallID: id, RequestID: requestID, Args: args}, nil
}

// RespondToRead returns the Hub's facts to OpenAI as the read_context
// function_call_output and collects the spoken answer from a response.create
// with tools disabled, so a tool call in the answer turn is
// ErrUnexpectedToolCall and can never become a send. Provider audio is cached
// under providerToolCallID for SynthesizeSpeech. On every path after the
// facts are sent, the realtime connection is closed so the recalled text does
// not stay in the context of a later turn that has the send tool. The
// Session, not this adapter, decides whether the answer may be played.
func (a *Adapter) RespondToRead(ctx context.Context, providerToolCallID string, facts recall.Facts) (voiceproto.SpokenResponse, error) {
	callID := strings.TrimSpace(providerToolCallID)
	if callID == "" {
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: provider_tool_call_id is required", voiceproto.ErrInvalidProviderResponse)
	}
	if !a.cfg.RecallEnabled && (a.cfg.Catalog == nil || len(a.cfg.Catalog.AllowedReadKinds()) == 0) {
		return voiceproto.SpokenResponse{}, errors.New("openai realtime: recall is not enabled")
	}

	a.turnMu.Lock()
	defer a.turnMu.Unlock()

	if a.closed {
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: adapter is closed", voiceproto.ErrProviderUnavailable)
	}
	if a.pendingToolCallID == "" || callID != a.pendingToolCallID {
		a.resetConnLocked()
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: stale or mismatched provider_tool_call_id", voiceproto.ErrInvalidProviderResponse)
	}
	if a.conn == nil {
		a.pendingToolCallID = ""
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: primary connection lost before read response", voiceproto.ErrProviderUnavailable)
	}
	// The call id can never be replayed, and whatever happens next the
	// conversation holding the recalled text ends.
	a.pendingToolCallID = ""
	ended := false
	defer func() {
		if !ended {
			a.resetConnLocked()
		}
	}()

	outputJSON, err := json.Marshal(facts.ModelPayload())
	if err != nil {
		return voiceproto.SpokenResponse{}, fmt.Errorf("openai realtime: marshal read facts: %w", err)
	}
	itemEv := conversationItemCreateEvent{
		Type: "conversation.item.create",
		Item: conversationItemBody{Type: "function_call_output", CallID: callID, Output: string(outputJSON)},
	}
	if err := a.writeJSONLocked(ctx, itemEv); err != nil {
		return voiceproto.SpokenResponse{}, fmt.Errorf("openai realtime: send read function_call_output: %w", err)
	}
	if err := a.writeJSONLocked(ctx, buildReceiptResponseCreate()); err != nil {
		return voiceproto.SpokenResponse{}, fmt.Errorf("openai realtime: send read response.create: %w", err)
	}

	var (
		activeResponseID string
		audioBuf         bytes.Buffer
		transcriptBuf    strings.Builder
		transcriptDone   string
		donePayload      *serverResponsePayload
	)
	for donePayload == nil {
		ev, err := a.readEventLocked(ctx)
		if err != nil {
			return voiceproto.SpokenResponse{}, fmt.Errorf("openai realtime: read recall answer: %w", err)
		}
		evRespID := eventResponseID(ev)
		if evRespID != "" && a.priorResponseIDs[evRespID] {
			continue
		}
		if ev.Type == "response.created" && evRespID != "" {
			if activeResponseID == "" {
				activeResponseID = evRespID
			}
			continue
		}
		if activeResponseID != "" && evRespID != "" && evRespID != activeResponseID {
			continue
		}
		if activeResponseID == "" && evRespID != "" && strings.HasPrefix(ev.Type, "response.") {
			activeResponseID = evRespID
		}

		switch ev.Type {
		case "error":
			return voiceproto.SpokenResponse{}, fmt.Errorf("%w: upstream error event during recall answer", voiceproto.ErrProviderUnavailable)
		case "response.function_call_arguments.delta", "response.function_call_arguments.done":
			return voiceproto.SpokenResponse{}, fmt.Errorf("%w: during recall answer", voiceproto.ErrUnexpectedToolCall)
		case "response.output_item.added", "response.output_item.done":
			if ev.Item != nil && ev.Item.Type == "function_call" {
				return voiceproto.SpokenResponse{}, fmt.Errorf("%w: during recall answer", voiceproto.ErrUnexpectedToolCall)
			}
		case "response.output_audio.delta":
			if ev.Delta != "" {
				decoded, err := base64.StdEncoding.DecodeString(ev.Delta)
				if err != nil {
					return voiceproto.SpokenResponse{}, fmt.Errorf("%w: invalid base64 audio delta", voiceproto.ErrInvalidProviderResponse)
				}
				if audioBuf.Len()+len(decoded) > a.cfg.MaxTurnAudioBytes {
					return voiceproto.SpokenResponse{}, fmt.Errorf("%w: upstream audio exceeded per-turn byte limit", voiceproto.ErrInvalidProviderResponse)
				}
				_, _ = audioBuf.Write(decoded)
			}
		case "response.output_audio_transcript.delta":
			if ev.Delta != "" {
				if transcriptBuf.Len()+len(ev.Delta) > a.cfg.MaxTextBytes {
					return voiceproto.SpokenResponse{}, fmt.Errorf("%w: recall transcript exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
				}
				transcriptBuf.WriteString(ev.Delta)
			}
		case "response.output_audio_transcript.done":
			if len(ev.Transcript) > a.cfg.MaxTextBytes {
				return voiceproto.SpokenResponse{}, fmt.Errorf("%w: recall transcript exceeded max byte limit", voiceproto.ErrInvalidProviderResponse)
			}
			if ev.Transcript != "" {
				transcriptDone = ev.Transcript
			}
		case "response.done":
			if activeResponseID != "" {
				a.priorResponseIDs[activeResponseID] = true
			}
			if ev.Response != nil && ev.Response.ID != "" {
				a.priorResponseIDs[ev.Response.ID] = true
			}
			if ev.Response == nil {
				return voiceproto.SpokenResponse{}, fmt.Errorf("%w: recall response.done without payload", voiceproto.ErrInvalidProviderResponse)
			}
			donePayload = ev.Response
		}
	}
	if donePayload.Status != "completed" {
		return voiceproto.SpokenResponse{}, fmt.Errorf("%w: recall response did not complete cleanly", voiceproto.ErrInvalidProviderResponse)
	}
	for _, item := range donePayload.Output {
		if item.Type == "function_call" {
			return voiceproto.SpokenResponse{}, fmt.Errorf("%w: function_call in recall response.done output", voiceproto.ErrUnexpectedToolCall)
		}
	}

	text := strings.TrimSpace(transcriptBuf.String())
	if text == "" {
		text = strings.TrimSpace(transcriptDone)
	}
	// End the provider conversation before caching: the reset clears the
	// audio caches, and the next utterance opens a fresh connection.
	a.resetConnLocked()
	ended = true
	if audioBuf.Len() == 0 {
		a.markMissingAudio(callID, voiceproto.ErrReceiptAudioMissing)
		return voiceproto.SpokenResponse{Text: text, FrameCount: 1, RawProviderTranscript: text}, nil
	}
	rawPCM := audioBuf.Bytes()
	a.putCachedAudioWithTranscript(callID, rawPCM, text)
	return voiceproto.SpokenResponse{Text: text, FrameCount: a.answerFrameCount(len(rawPCM)), RawProviderTranscript: text}, nil
}

// answerFrameCount is the frame count of n bytes of provider PCM at the
// session audio format.
func (a *Adapter) answerFrameCount(n int) int {
	bpf := a.cfg.AudioFormat.BytesPerFrame()
	if bpf <= 0 {
		return 1
	}
	scaled := n
	if a.cfg.AudioFormat.SampleRateHz != openaiSampleRateHz {
		scaled = int((int64(n/2)*int64(a.cfg.AudioFormat.SampleRateHz)+openaiSampleRateHz-1)/openaiSampleRateHz) * 2
	}
	if fc := (scaled + bpf - 1) / bpf; fc > 1 {
		return fc
	}
	return 1
}
