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
	"encoding/binary"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

var (
	// clarificationInterrogative requires a genuine disambiguation/clarification
	// question cue for unmuted no-tool DirectReply passthrough.
	clarificationInterrogative = regexp.MustCompile(`\b(which|who|what|where|did\s+you\s+mean|do\s+you\s+mean|should\s+i|would\s+you\s+like|could\s+you\s+clarify|can\s+you\s+clarify|can\s+you\s+specify|could\s+you\s+specify)\b`)

	// forbiddenPreReceiptClaims blocks any routing, delivery, contact, read, or
	// future-action claim in a no-tool DirectReply or clarification, even when
	// phrased with a trailing question mark.
	forbiddenPreReceiptClaims = regexp.MustCompile(`\b(sent|send\s+it|sending|delivered|accepted|dispatched|forwarded|passed\s+.*along|passed\s+it|went\s+through|on\s+its\s+way|contacted|contact\s+them|messaged|notified|told\s+them|asked\s+them|got\s+it|has\s+your|have\s+your|read\s+(your|the|it|that)|has\s+read|have\s+read|already\s+read|saw\s+(your|the|it|that)|already\s+saw|has\s+seen|have\s+seen|looked\s+at|opened\s+(your|the|it|that)|i'll\s+(contact|ask|message|send|tell|notify|reach\s+out)|i\s+will\s+(contact|ask|message|send|tell|notify|reach\s+out)|all\s+set)\b`)

	multiSpaceRe = regexp.MustCompile(`\s+`)
)

// IsAllowedDirectClarification reports whether a no-tool DirectReply is a
// genuine, unmuted clarification question with zero routing or action claims.
//
// Any non-question output or any output claiming a send, contact, delivery,
// read, or future routing action (even with a question mark appended) is
// rejected so unsupported no-tool speech never reaches the client.
func IsAllowedDirectClarification(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || !strings.HasSuffix(trimmed, "?") {
		return false
	}
	// Reject multi-sentence outputs that smuggle an assertion before a question.
	if strings.ContainsAny(trimmed[:len(trimmed)-1], ".!") {
		return false
	}
	lower := strings.ToLower(trimmed)
	if forbiddenPreReceiptClaims.MatchString(lower) {
		return false
	}
	return clarificationInterrogative.MatchString(lower)
}

// EnforceReceiptInvariant validates provider-generated spoken text against the
// Hub's authoritative ToolResultMessage using constrained canonical responses
// derived strictly from the Hub receipt (rather than an open-ended denylist).
//
// Hard invariants enforced:
//   - ToolOutcomeAccepted: permits only constrained canonical "sent" forms bound
//     to the exact receipt.Recipient and receipt.Project; NEVER permits wrong
//     recipients, "read"/"saw" claims, or arbitrary appended clauses/questions.
//   - ToolOutcomeDenied: permits only constrained canonical refusal forms bound
//     to receipt.Recipient; rejects all paraphrases and false-success claims.
//   - ToolOutcomeUnknown: permits only constrained canonical unknown-status forms
//     bound to receipt.Recipient; rejects all false-success or confirmation claims.
//   - ToolOutcomeAmbiguous: permits only a genuine clarification question naming
//     the receipt's candidates with zero send/action claims.
//
// When providerText matches the constrained canonical allowlist for receipt,
// EnforceReceiptInvariant returns (trimmedText, false). Otherwise it returns
// (canonicalReceiptText(receipt), true) so callers discard non-compliant
// provider audio.
func EnforceReceiptInvariant(receipt voiceproto.ToolResultMessage, providerText string) (text string, overridden bool) {
	trimmed := strings.TrimSpace(providerText)
	canonical := canonicalReceiptText(receipt)
	if trimmed == "" {
		return canonical, true
	}

	switch receipt.Outcome {
	case voiceproto.ToolOutcomeAccepted:
		if matchesAcceptedCanonical(receipt, trimmed) {
			return trimmed, false
		}
		return canonical, true

	case voiceproto.ToolOutcomeDenied:
		if matchesDeniedCanonical(receipt, trimmed) {
			return trimmed, false
		}
		return canonical, true

	case voiceproto.ToolOutcomeUnknown:
		if matchesUnknownCanonical(receipt, trimmed) {
			return trimmed, false
		}
		return canonical, true

	case voiceproto.ToolOutcomeAmbiguous:
		if matchesAmbiguousCanonical(receipt, trimmed) {
			return trimmed, false
		}
		return canonical, true

	default:
		return canonical, true
	}
}

func normalizeSentence(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimRight(s, ".!")
	s = strings.TrimSpace(s)
	return multiSpaceRe.ReplaceAllString(s, " ")
}

func matchesAcceptedCanonical(receipt voiceproto.ToolResultMessage, providerText string) bool {
	norm := normalizeSentence(providerText)
	recip := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	proj := strings.ToLower(strings.TrimSpace(receipt.Project))
	if recip == "" {
		return false
	}
	var allowed []string
	if proj != "" {
		allowed = []string{
			fmt.Sprintf("sent to %s in project %s", recip, proj),
			fmt.Sprintf("message sent to %s in project %s", recip, proj),
			fmt.Sprintf("your message was sent to %s in project %s", recip, proj),
			fmt.Sprintf("i sent your message to %s in project %s", recip, proj),
			fmt.Sprintf("sent to %s in %s", recip, proj),
		}
	} else {
		allowed = []string{
			fmt.Sprintf("sent to %s", recip),
			fmt.Sprintf("message sent to %s", recip),
			fmt.Sprintf("your message was sent to %s", recip),
			fmt.Sprintf("i sent your message to %s", recip),
		}
	}
	for _, cand := range allowed {
		if norm == cand {
			return true
		}
	}
	return false
}

func matchesDeniedCanonical(receipt voiceproto.ToolResultMessage, providerText string) bool {
	norm := normalizeSentence(providerText)
	target := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	if target == "" {
		target = "that agent"
	}
	reason := normalizeSentence(receipt.Reason)
	allowed := []string{
		fmt.Sprintf("cannot send to %s: permission denied", target),
		fmt.Sprintf("cannot send to %s", target),
		fmt.Sprintf("i cannot send to %s: permission denied", target),
		fmt.Sprintf("i cannot send that to %s because permission was denied", target),
		fmt.Sprintf("permission denied for %s", target),
	}
	if reason != "" {
		allowed = append(allowed, fmt.Sprintf("cannot send to %s: %s", target, reason))
	}
	for _, cand := range allowed {
		if norm == cand {
			return true
		}
	}
	return false
}

func matchesUnknownCanonical(receipt voiceproto.ToolResultMessage, providerText string) bool {
	norm := normalizeSentence(providerText)
	target := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	if target == "" {
		target = "that request"
	}
	allowed := []string{
		fmt.Sprintf("delivery status for %s is unknown; checking with the hub", target),
		fmt.Sprintf("delivery status for %s is unknown", target),
		"delivery status is unknown; checking with the hub",
		"delivery status is unknown right now; checking with the hub",
	}
	for _, cand := range allowed {
		if norm == cand {
			return true
		}
	}
	return false
}

func matchesAmbiguousCanonical(receipt voiceproto.ToolResultMessage, providerText string) bool {
	if !IsAllowedDirectClarification(providerText) {
		return false
	}
	if len(receipt.Candidates) < 2 {
		return false
	}
	lower := strings.ToLower(providerText)
	for _, c := range receipt.Candidates {
		id := strings.ToLower(strings.TrimSpace(c.AgentID))
		if id == "" || !strings.Contains(lower, id) {
			return false
		}
	}
	return true
}

func canonicalReceiptText(receipt voiceproto.ToolResultMessage) string {
	switch receipt.Outcome {
	case voiceproto.ToolOutcomeAccepted:
		if receipt.Project != "" {
			return fmt.Sprintf("Sent to %s in project %s.", receipt.Recipient, receipt.Project)
		}
		return fmt.Sprintf("Sent to %s.", receipt.Recipient)

	case voiceproto.ToolOutcomeAmbiguous:
		names := make([]string, 0, len(receipt.Candidates))
		for _, c := range receipt.Candidates {
			if c.Project != "" {
				names = append(names, fmt.Sprintf("%s (%s)", c.AgentID, c.Project))
			} else {
				names = append(names, c.AgentID)
			}
		}
		return fmt.Sprintf("Which agent should I contact: %s?", strings.Join(names, " or "))

	case voiceproto.ToolOutcomeDenied:
		target := receipt.Recipient
		if target == "" {
			target = "that agent"
		}
		if receipt.Reason != "" {
			return fmt.Sprintf("Cannot send to %s: %s.", target, receipt.Reason)
		}
		return fmt.Sprintf("Cannot send to %s: permission denied.", target)

	case voiceproto.ToolOutcomeUnknown:
		target := receipt.Recipient
		if target == "" {
			target = "that request"
		}
		return fmt.Sprintf("Delivery status for %s is unknown; checking with the hub.", target)

	default:
		return "Unable to confirm delivery status with the hub."
	}
}

// GenerateWaitingCuePCM produces a short, deterministic, non-verbal PCM16
// waiting/arrival cue frame for the requested AudioFormat (440 Hz soft chime
// with linear fade-in/fade-out). Zero verbal claims, zero network calls.
func GenerateWaitingCuePCM(format voiceproto.AudioFormat) []byte {
	if err := format.Validate(); err != nil {
		format = voiceproto.DefaultAudioFormat()
	}
	samples := format.SamplesPerFrame()
	if samples <= 0 {
		samples = voiceproto.DefaultAudioFormat().SamplesPerFrame()
	}
	buf := make([]byte, samples*2)
	const freqHz = 440.0
	const peakAmp = 4000.0 // ~-18 dBFS subtle non-verbal chime
	sr := float64(format.SampleRateHz)
	for i := range samples {
		env := 1.0
		fadeLen := samples / 6
		if fadeLen > 0 {
			if i < fadeLen {
				env = float64(i) / float64(fadeLen)
			} else if i >= samples-fadeLen {
				env = float64(samples-1-i) / float64(fadeLen)
			}
		}
		sample := int16(peakAmp * env * math.Sin(2*math.Pi*freqHz*float64(i)/sr))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(sample))
	}
	return buf
}

// framePCM16 slices raw PCM16 bytes into exact format.BytesPerFrame() frames,
// zero-padding the final frame if partial and clamping each frame within
// voiceproto.MaxAudioFramePayloadBytes. Fails closed with ErrSpeechUnavailable
// when raw is empty rather than fabricating synthetic counter frames.
func framePCM16(raw []byte, format voiceproto.AudioFormat) ([][]byte, error) {
	if len(raw) == 0 {
		return nil, ErrSpeechUnavailable
	}
	if err := format.Validate(); err != nil {
		return nil, fmt.Errorf("gemini live: invalid audio format: %w", err)
	}
	frameBytes := format.BytesPerFrame()
	if frameBytes <= 0 || frameBytes > voiceproto.MaxAudioFramePayloadBytes {
		return nil, fmt.Errorf("gemini live: unsupported frame byte size %d", frameBytes)
	}

	numFrames := (len(raw) + frameBytes - 1) / frameBytes
	frames := make([][]byte, 0, numFrames)
	for off := 0; off < len(raw); off += frameBytes {
		end := off + frameBytes
		chunk := make([]byte, frameBytes)
		if end > len(raw) {
			copy(chunk, raw[off:])
		} else {
			copy(chunk, raw[off:end])
		}
		frames = append(frames, chunk)
	}
	return frames, nil
}
