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

package gemini

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/recall"
)

var _ voiceproto.RecallProvider = (*Adapter)(nil)

// appendRecallDeclaration adds the read-only read_context function when the
// connection negotiated recall (or when cfg.Catalog allows at least one read
// kind). Without it the tool is never declared.
func appendRecallDeclaration(cfg Config, decls []wireFunctionDeclaration) []wireFunctionDeclaration {
	kinds := effectiveRecallKinds(cfg)
	if len(kinds) == 0 {
		return decls
	}
	return append(decls, wireFunctionDeclaration{
		Name:        recall.ToolName,
		Description: recall.ToolDescriptionForKinds(kinds),
		Parameters:  geminiSchema(recall.ToolSchemaForKinds(kinds)),
	})
}

func effectiveRecallKinds(cfg Config) []recall.Kind {
	if cfg.Catalog != nil {
		return cfg.Catalog.AllowedReadKinds()
	}
	return recall.EffectiveKinds(cfg.RecallEnabled, cfg.ReadKinds)
}

// geminiSchema converts the shared JSON schema to Gemini's upper-case type
// names.
func geminiSchema(v map[string]any) map[string]any {
	return convertSchemaNode(v).(map[string]any)
}

func convertSchemaNode(v any) any {
	switch n := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(n))
		for k, child := range n {
			if k == "type" {
				if t, ok := child.(string); ok {
					out[k] = strings.ToUpper(t)
					continue
				}
			}
			out[k] = convertSchemaNode(child)
		}
		return out
	case []any:
		out := make([]any, 0, len(n))
		for _, c := range n {
			out = append(out, convertSchemaNode(c))
		}
		return out
	default:
		return v
	}
}

// extractReadCall recognizes a read_context call. isRead is true when the
// envelope names read_context, in which case err reports an invalid call: a
// read mixed with any other call, a missing id, a call when recall was not
// declared, or malformed arguments.
func (a *Adapter) extractReadCall(calls []wireFunctionCall, requestID string) (rc *recall.ReadCall, isRead bool, err error) {
	var read *wireFunctionCall
	for i := range calls {
		if calls[i].Name == recall.ToolName {
			read = &calls[i]
			break
		}
	}
	if read == nil {
		return nil, false, nil
	}
	kinds := effectiveRecallKinds(a.cfg)
	switch {
	case len(kinds) == 0:
		return nil, true, &voiceproto.ReadDisabledError{}
	case len(calls) != 1:
		return nil, true, fmt.Errorf("%w: read_context combined with another call", voiceproto.ErrInvalidProviderResponse)
	case strings.TrimSpace(read.ID) == "":
		return nil, true, errors.New("gemini live: read toolCall missing function call id")
	}
	args, perr := recall.ParseArgsForKinds(read.Args, kinds)
	if errors.Is(perr, recall.ErrKindDisabled) {
		return nil, true, &voiceproto.ReadDisabledError{Kind: recall.InboxKindOf(read.Args)}
	}
	if perr != nil {
		return nil, true, fmt.Errorf("%w: %w", voiceproto.ErrInvalidProviderResponse, perr)
	}
	return &recall.ReadCall{ProviderToolCallID: read.ID, RequestID: requestID, Args: args}, true, nil
}

// RespondToRead returns the Hub's facts to Gemini as the read_context
// toolResponse and collects the spoken answer. The tool stays declared in the
// live setup, so any further tool call in the answer turn is rejected as
// ErrUnexpectedToolCall; it can never become a send. Provider audio is cached
// under providerToolCallID for SynthesizeSpeech, and the live connection is
// closed so the recalled text does not stay in the context of a later turn
// that has the send tool. The Session, not this
// adapter, decides whether the answer may be played.
func (a *Adapter) RespondToRead(ctx context.Context, providerToolCallID string, facts recall.Facts) (voiceproto.SpokenResponse, error) {
	if strings.TrimSpace(providerToolCallID) == "" {
		return voiceproto.SpokenResponse{}, errors.New("gemini live: provider_tool_call_id is required")
	}
	if !a.cfg.RecallEnabled && (a.cfg.Catalog == nil || len(a.cfg.Catalog.AllowedReadKinds()) == 0) {
		return voiceproto.SpokenResponse{}, errors.New("gemini live: recall is not enabled")
	}
	a.turnMu.Lock()
	defer a.turnMu.Unlock()

	if err := a.ensureConnectedLocked(ctx); err != nil {
		return voiceproto.SpokenResponse{}, err
	}
	respMsg := toolResponseEnvelope{
		ToolResponse: toolResponsePayload{
			FunctionResponses: []wireFunctionResponse{{
				ID:       providerToolCallID,
				Name:     recall.ToolName,
				Response: facts.ModelPayload(),
			}},
		},
	}
	if err := a.writeJSONLocked(ctx, respMsg); err != nil {
		return voiceproto.SpokenResponse{}, fmt.Errorf("gemini live: send read toolResponse: %w", err)
	}

	var audioBuf bytes.Buffer
	var transcriptParts []string
	for {
		env, err := a.readEnvelopeLocked(ctx)
		if err != nil {
			return voiceproto.SpokenResponse{}, fmt.Errorf("gemini live: read recall answer: %w", err)
		}
		if env.GoAway != nil {
			a.resetConnLocked()
			return voiceproto.SpokenResponse{}, errors.New("gemini live: server sent goAway during recall answer")
		}
		if env.ToolCall != nil && len(env.ToolCall.FunctionCalls) > 0 {
			a.resetConnLocked()
			return voiceproto.SpokenResponse{}, fmt.Errorf("%w: during recall answer", ErrUnexpectedToolCall)
		}
		if env.ServerContent != nil {
			if err := appendServerContent(env.ServerContent, &audioBuf, &transcriptParts, a.cfg.MaxTurnAudioBytes); err != nil {
				a.resetConnLocked()
				return voiceproto.SpokenResponse{}, err
			}
			if env.ServerContent.TurnComplete {
				if a.expectTrailingToolTurnComplete && audioBuf.Len() == 0 && len(transcriptParts) == 0 {
					a.expectTrailingToolTurnComplete = false
					continue
				}
				a.expectTrailingToolTurnComplete = false
				break
			}
			if audioBuf.Len() > 0 || len(transcriptParts) > 0 {
				a.expectTrailingToolTurnComplete = false
			}
		}
	}

	text := strings.TrimSpace(strings.Join(transcriptParts, " "))
	// End the provider conversation: the recalled third-party text must not
	// stay in the context of a later turn that has send_agent_message
	// declared. The reset clears the audio caches, so it runs before this
	// turn's audio is cached; the next utterance opens a fresh connection.
	a.resetConnLocked()
	if audioBuf.Len() == 0 {
		a.markMissingAudio(providerToolCallID, ErrReceiptAudioMissing)
		return voiceproto.SpokenResponse{Text: text, FrameCount: 1, RawProviderTranscript: text}, nil
	}
	rawPCM := audioBuf.Bytes()
	a.putCachedAudioWithTranscript(providerToolCallID, rawPCM, text)
	frameCount := 1
	if bpf := a.cfg.AudioFormat.BytesPerFrame(); bpf > 0 {
		frameCount = (len(rawPCM) + bpf - 1) / bpf
		if frameCount < 1 {
			frameCount = 1
		}
	}
	return voiceproto.SpokenResponse{Text: text, FrameCount: frameCount, RawProviderTranscript: text}, nil
}
