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
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func TestGemini_LocalSpeech_129ReceiptsDiscardAndCanonicalBudget(t *testing.T) {
	var canonicalCalls atomic.Int32
	adapter, err := NewAdapter(Config{
		EndpointURL:      "ws://127.0.0.1:1/unused",
		CredentialLookup: StaticCredentialLookup("test-key"),
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// 1. After 129+ receipts evict req_001 from both audioCache and 128-entry
	//    seenReceiptRefs FIFO, SynthesisPurposeReceipt still stays strictly local.
	for i := 1; i <= 130; i++ {
		id := fmt.Sprintf("req_%03d", i)
		adapter.recordSeenReceiptRef(id)
		adapter.putCachedAudio(id, makeDeterministicPCM(uint32(i), voiceproto.DefaultAudioFormat(), 1))
	}
	receiptCtx := voiceproto.WithSynthesisPurpose(context.Background(), voiceproto.SynthesisPurposeReceipt)
	frames, handled, err := adapter.TryTakeLocalSpeech(receiptCtx, "req_001", "Sent.", voiceproto.DefaultAudioFormat())
	if !handled || !errors.Is(err, ErrSpeechUnavailable) || len(frames) != 0 {
		t.Fatalf("after 130 receipts TryTakeLocalSpeech(req_001): frames=%d handled=%v err=%v, want handled=true ErrSpeechUnavailable", len(frames), handled, err)
	}
	if _, err := adapter.SynthesizeSpeech(receiptCtx, "req_001", "Sent.", voiceproto.DefaultAudioFormat(), 1); !errors.Is(err, ErrSpeechUnavailable) {
		t.Fatalf("after 130 receipts SynthesizeSpeech(req_001): got %v, want ErrSpeechUnavailable", err)
	}

	// 2. DiscardLocalSpeech immediately invalidates an un-evicted cached receipt.
	adapter.putCachedAudio("req_skip", makeDeterministicPCM(0xCAFE0001, voiceproto.DefaultAudioFormat(), 1))
	adapter.DiscardLocalSpeech("req_skip")
	if _, handled, err := adapter.TryTakeLocalSpeech(receiptCtx, "req_skip", "Sent.", voiceproto.DefaultAudioFormat()); !handled || !errors.Is(err, ErrSpeechUnavailable) {
		t.Fatalf("after DiscardLocalSpeech TryTakeLocalSpeech(req_skip): handled=%v err=%v, want handled=true ErrSpeechUnavailable", handled, err)
	}

	// 3. CanonicalSynthesizer stays outside TryTakeLocalSpeech (subject to rate-limiter budget).
	canonAdapter, err := NewAdapter(Config{
		EndpointURL:      "ws://127.0.0.1:1/unused",
		CredentialLookup: StaticCredentialLookup("test-key"),
		CanonicalSynthesizer: func(_ context.Context, _ string, format voiceproto.AudioFormat) ([][]byte, error) {
			canonicalCalls.Add(1)
			return [][]byte{makeDeterministicPCM(0xCAFE0002, format, 1)}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdapter(canon): %v", err)
	}
	defer func() { _ = canonAdapter.Close() }()

	canonAdapter.recordSeenReceiptRef("req_canon")
	canonAdapter.markMissingAudio("req_canon", ErrReceiptAudioMissing)
	if _, handled, err := canonAdapter.TryTakeLocalSpeech(receiptCtx, "req_canon", "Sent.", voiceproto.DefaultAudioFormat()); handled || err != nil {
		t.Fatalf("TryTakeLocalSpeech(canon): handled=%v err=%v, want handled=false nil", handled, err)
	}
	if canonicalCalls.Load() != 0 {
		t.Fatalf("CanonicalSynthesizer called inside TryTakeLocalSpeech: %d", canonicalCalls.Load())
	}
	frames, err = canonAdapter.SynthesizeSpeech(receiptCtx, "req_canon", "Sent.", voiceproto.DefaultAudioFormat(), 1)
	if err != nil || len(frames) != 1 || canonicalCalls.Load() != 1 {
		t.Fatalf("SynthesizeSpeech(canon): frames=%d err=%v calls=%d", len(frames), err, canonicalCalls.Load())
	}
}
