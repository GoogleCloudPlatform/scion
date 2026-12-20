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
	// readClaimPatterns detect prohibited claims that the recipient read, saw,
	// or already processed a message. Hub acceptance only proves "sent".
	readClaimPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\b(has|have|already)\s+read\b`),
		regexp.MustCompile(`\bread\s+(your|the|it|that)\b`),
		regexp.MustCompile(`\b(has|have|already)\s+seen\b`),
		regexp.MustCompile(`\bsaw\s+(your|the|it|that)\b`),
		regexp.MustCompile(`\breceived\s+and\s+read\b`),
		regexp.MustCompile(`\bopened\s+(your|the|it|that)\b`),
	}

	// successClaimPatterns detect claims that a message was sent, accepted,
	// delivered, or forwarded. These are forbidden for denied, unknown, and
	// ambiguous outcomes.
	successClaimPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\b(i('ve| have)?|it('s| is| was)?|message|request)\s+(was\s+|has\s+been\s+)?(sent|delivered|accepted|dispatched|forwarded)\b`),
		regexp.MustCompile(`^(sent|delivered|dispatched)\b`),
		regexp.MustCompile(`\bsent\s+(to|your|the|that|it)\b`),
		regexp.MustCompile(`\bsuccessfully\s+(sent|delivered|contacted|messaged)\b`),
		regexp.MustCompile(`\bi('ve| have)?\s+(contacted|messaged|asked|notified)\b`),
	}

	// unknownKeywordPattern checks that an unknown receipt response explicitly
	// preserves unknown/unconfirmed/reconciling status.
	unknownKeywordPattern = regexp.MustCompile(`\b(unknown|uncertain|unconfirmed|reconcil\w*|checking|not\s+sure|couldn't\s+confirm|could\s+not\s+confirm)\b`)
)

// EnforceReceiptInvariant validates provider-generated spoken text against the
// Hub's authoritative ToolResultMessage.
//
// Hard invariants enforced:
//   - ToolOutcomeAccepted: permits saying "sent", NEVER that the recipient "read" or "saw" it.
//   - ToolOutcomeDenied: NEVER claims the send succeeded or was accepted.
//   - ToolOutcomeUnknown: NEVER claims the send succeeded; MUST preserve unknown status while reconciling.
//   - ToolOutcomeAmbiguous: NEVER claims the send succeeded; keeps clarification question unmuted.
//
// When the provider text satisfies the invariant, EnforceReceiptInvariant
// returns (trimmedText, false). When the provider text violates the invariant
// or is empty, it returns (safeDeterministicFallback, true) so callers discard
// non-compliant provider audio and speak the safe fallback instead.
func EnforceReceiptInvariant(receipt voiceproto.ToolResultMessage, providerText string) (text string, overridden bool) {
	trimmed := strings.TrimSpace(providerText)
	if trimmed == "" {
		return safeReceiptFallback(receipt), true
	}
	lower := strings.ToLower(trimmed)

	switch receipt.Outcome {
	case voiceproto.ToolOutcomeAccepted:
		if matchesAny(lower, readClaimPatterns) {
			return safeReceiptFallback(receipt), true
		}
		return trimmed, false

	case voiceproto.ToolOutcomeDenied:
		if matchesAny(lower, successClaimPatterns) || matchesAny(lower, readClaimPatterns) {
			return safeReceiptFallback(receipt), true
		}
		return trimmed, false

	case voiceproto.ToolOutcomeUnknown:
		if matchesAny(lower, successClaimPatterns) || matchesAny(lower, readClaimPatterns) {
			return safeReceiptFallback(receipt), true
		}
		if !unknownKeywordPattern.MatchString(lower) {
			return safeReceiptFallback(receipt), true
		}
		return trimmed, false

	case voiceproto.ToolOutcomeAmbiguous:
		if matchesAny(lower, successClaimPatterns) || matchesAny(lower, readClaimPatterns) {
			return safeReceiptFallback(receipt), true
		}
		return trimmed, false

	default:
		return safeReceiptFallback(receipt), true
	}
}

func safeReceiptFallback(receipt voiceproto.ToolResultMessage) string {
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

func matchesAny(s string, patterns []*regexp.Regexp) bool {
	for _, re := range patterns {
		if re.MatchString(s) {
			return true
		}
	}
	return false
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
// voiceproto.MaxAudioFramePayloadBytes.
func framePCM16(raw []byte, format voiceproto.AudioFormat, fallbackFrameCount int) [][]byte {
	if err := format.Validate(); err != nil {
		format = voiceproto.DefaultAudioFormat()
	}
	frameBytes := format.BytesPerFrame()
	if frameBytes <= 0 || frameBytes > voiceproto.MaxAudioFramePayloadBytes {
		frameBytes = voiceproto.DefaultAudioFormat().BytesPerFrame()
	}
	if len(raw) == 0 {
		if fallbackFrameCount <= 0 {
			fallbackFrameCount = 4
		}
		frames := make([][]byte, fallbackFrameCount)
		for i := range fallbackFrameCount {
			buf := make([]byte, frameBytes)
			if len(buf) >= 4 {
				binary.BigEndian.PutUint32(buf[:4], uint32(i+1))
			}
			frames[i] = buf
		}
		return frames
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
	return frames
}

// fallbackPCMBytes builds a deterministic contiguous PCM16 byte buffer of
// frameCount frames in format, used when provider audio is discarded due to a
// receipt-invariant override or when a mock/provider returns text-only output.
func fallbackPCMBytes(format voiceproto.AudioFormat, frameCount int) []byte {
	frames := framePCM16(nil, format, frameCount)
	total := 0
	for _, f := range frames {
		total += len(f)
	}
	out := make([]byte, 0, total)
	for _, f := range frames {
		out = append(out, f...)
	}
	return out
}
