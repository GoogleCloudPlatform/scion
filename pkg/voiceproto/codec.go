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
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// MarshalMessage validates and encodes a v1 control envelope to JSON.
func MarshalMessage(msg Message) ([]byte, error) {
	if msg == nil {
		return nil, errors.New("message is nil")
	}
	if err := msg.Validate(); err != nil {
		return nil, fmt.Errorf("validate %s: %w", msg.MessageType(), err)
	}
	return json.Marshal(msg)
}

// UnmarshalMessage decodes and validates a v1 control envelope from JSON.
// Unknown JSON fields are rejected to prevent silent schema drift or leakage
// of provider-internal fields across the client boundary.
func UnmarshalMessage(data []byte) (Message, error) {
	var hdr EnvelopeHeader
	if err := json.Unmarshal(data, &hdr); err != nil {
		return nil, fmt.Errorf("decode envelope header: %w", err)
	}
	if hdr.V != ProtocolVersion {
		return nil, fmt.Errorf("unsupported protocol version %d (want %d)", hdr.V, ProtocolVersion)
	}
	if hdr.Type == "" {
		return nil, errors.New("missing message type")
	}

	switch hdr.Type {
	case TypeSessionHello:
		var m SessionHelloMessage
		return decodeAndValidate(data, &m)
	case TypeSessionReady:
		var m SessionReadyMessage
		return decodeAndValidate(data, &m)
	case TypeSessionHelp:
		var m SessionHelpMessage
		return decodeAndValidate(data, &m)
	case TypeInputStart:
		var m InputStartMessage
		return decodeAndValidate(data, &m)
	case TypeInputEnd:
		var m InputEndMessage
		return decodeAndValidate(data, &m)
	case TypePlaybackAck:
		var m PlaybackAckMessage
		return decodeAndValidate(data, &m)
	case TypePlaybackClaim:
		var m PlaybackClaimMessage
		return decodeAndValidate(data, &m)
	case TypeCardAction:
		var m CardActionMessage
		return decodeAndValidate(data, &m)
	case TypeDraftAction:
		var m DraftActionMessage
		return decodeAndValidate(data, &m)
	case TypeActivityUpdate:
		var m ActivityUpdateMessage
		return decodeAndValidate(data, &m)
	case TypeAppReadiness:
		var m AppReadinessMessage
		return decodeAndValidate(data, &m)
	case TypeRecapPresented:
		var m RecapPresentedMessage
		return decodeAndValidate(data, &m)
	case TypeSessionCancel:
		var m SessionCancelMessage
		return decodeAndValidate(data, &m)
	case TypeSessionSilence:
		var m SessionSilenceMessage
		return decodeAndValidate(data, &m)
	case TypeSessionClose:
		var m SessionCloseMessage
		return decodeAndValidate(data, &m)
	case TypeToolResult:
		var m ToolResultMessage
		return decodeAndValidate(data, &m)
	case TypeTurnCommitted:
		var m TurnCommittedMessage
		return decodeAndValidate(data, &m)
	case TypeReplyCard:
		var m ReplyCardMessage
		return decodeAndValidate(data, &m)
	case TypeDraftUpdate:
		var m DraftUpdateMessage
		return decodeAndValidate(data, &m)
	case TypeReplyStateChanged:
		var m ReplyStateChangedMessage
		return decodeAndValidate(data, &m)
	case TypePlaybackStart:
		var m PlaybackStartMessage
		return decodeAndValidate(data, &m)
	case TypePlaybackEnd:
		var m PlaybackEndMessage
		return decodeAndValidate(data, &m)
	case TypePlaybackLease:
		var m PlaybackLeaseMessage
		return decodeAndValidate(data, &m)
	case TypeCaptionUpdate:
		var m CaptionUpdateMessage
		return decodeAndValidate(data, &m)
	case TypeSessionError:
		var m SessionErrorMessage
		return decodeAndValidate(data, &m)
	case TypeAnswerSource:
		var m AnswerSourceMessage
		return decodeAndValidate(data, &m)
	case TypeMemoryStatus:
		var m MemoryStatusMessage
		return decodeAndValidate(data, &m)
	case TypeMemoryProposal:
		var m MemoryProposalMessage
		return decodeAndValidate(data, &m)
	case TypeMemoryInvalidated:
		var m MemoryInvalidatedMessage
		return decodeAndValidate(data, &m)
	case TypeProactiveCard:
		var m ProactiveCardMessage
		return decodeAndValidate(data, &m)
	case TypeProactiveDigest:
		var m ProactiveDigestMessage
		return decodeAndValidate(data, &m)
	case TypeAppReadinessAck:
		var m AppReadinessAckMessage
		return decodeAndValidate(data, &m)
	case TypeDebugTranscriptState:
		var m DebugTranscriptStateMessage
		return decodeAndValidate(data, &m)
	case TypeDebugPlaybackStatus:
		var m DebugPlaybackStatusMessage
		return decodeAndValidate(data, &m)
	default:
		return nil, fmt.Errorf("unknown message type %q", hdr.Type)
	}
}

func decodeAndValidate[T Message](data []byte, dst *T) (Message, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return nil, fmt.Errorf("decode payload: %w", err)
	}
	// Ensure there is no trailing JSON garbage.
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("trailing data after JSON envelope")
	}
	if err := (*dst).Validate(); err != nil {
		return nil, fmt.Errorf("validate %s: %w", (*dst).MessageType(), err)
	}
	return *dst, nil
}
