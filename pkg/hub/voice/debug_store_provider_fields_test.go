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

package voice

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func providerFieldTurn(intended, provider string, verify voiceproto.VerifyOutcome) voiceproto.TurnCaptureEvent {
	ev := synthTurn(intended)
	ev.ProviderOutputTranscript = voiceproto.BuildProviderOutputTranscript(
		provider, true, verify, voiceproto.InvariantOverrideNone, "openai", "")
	return ev
}

// An authorized synthetic provider field is stored faithfully (the answered
// instead of read aloud case) and serializes only the owner-visible keys.
func TestDebugStoreProviderFields_StoredFaithfullyWithAllowlistedKeys(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	_, err := st.Start("u1")
	require.NoError(t, err)
	sink := st.Sink("u1", allowAll)
	record(sink, providerFieldTurn("Want to hear 2 more replies?", "Sure, go ahead.", voiceproto.VerifyOutcomeMismatch))

	_, entries, err := st.Entries("u1", "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	pf := entries[0].ProviderOutputTranscript
	require.NotNil(t, pf.Text)
	assert.Equal(t, "Sure, go ahead.", *pf.Text)
	assert.Equal(t, voiceproto.VerifyOutcomeMismatch, pf.VerifyOutcome)
	assert.Equal(t, "openai", pf.ProviderFamily)
	assert.Equal(t, "Want to hear 2 more replies?", *entries[0].IntendedSpeech.Text, "intended speech stays separate")

	raw, err := json.Marshal(entries[0])
	require.NoError(t, err)
	var top map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &top))
	allowed := map[string]bool{"entry_id": true, "log_session_id": true, "turn_group_key": true, "attempt_seq": true,
		"entry_kind": true, "created_at": true, "expires_at": true, "conn_ref": true, "turn_ref": true,
		"reply_ref": true, "play_ref": true, "user_input_transcription": true, "translation": true,
		"intended_speech": true, "provider_output_transcript": true, "browser_playback_status": true}
	for k := range top {
		assert.Truef(t, allowed[k], "unexpected stored entry key %q", k)
	}
	for _, banned := range []string{"request_id", "message_id", "utterance_id", "audio", "pcm", "token", "credential"} {
		assert.NotContains(t, string(raw), `"`+banned+`"`)
	}
}

// The per-field byte cap applies to provider text, never splits a rune, and is
// marked partial/truncated rather than silently clipped. The odd cap lands
// mid-rune (é is 2 bytes), unlike an even cap.
func TestDebugStoreProviderFields_FieldCapMarksPartial(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{MaxFieldBytes: 9})
	_, err := st.Start("u1")
	require.NoError(t, err)
	record(st.Sink("u1", allowAll), providerFieldTurn("hi", strings.Repeat("é", 20), voiceproto.VerifyOutcomeOK))

	_, entries, err := st.Entries("u1", "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	pf := entries[0].ProviderOutputTranscript
	assert.Equal(t, voiceproto.TaggedStatusPartial, pf.Status)
	assert.Equal(t, voiceproto.DebugReasonTruncatedMaxBytes, pf.Reason)
	assert.True(t, pf.Truncated)
	assert.Equal(t, strings.Repeat("é", 4), *pf.Text, "odd cap 9 bytes must back off to the 8-byte rune boundary")
}

// Capture is default-off: with no started capture nothing is stored, and after
// Stop/Delete a late provider field is not retained.
func TestDebugStoreProviderFields_DefaultOffStopAndDelete(t *testing.T) {
	st, _ := newTestDebugStore(DebugCaptureConfig{})
	sink := st.Sink("u1", allowAll)
	assert.False(t, sink.Active())
	sink.RecordTurn(providerFieldTurn("a", "SENTINEL_PF_OFF", voiceproto.VerifyOutcomeOK))

	_, err := st.Start("u1")
	require.NoError(t, err)
	record(sink, providerFieldTurn("a", "kept", voiceproto.VerifyOutcomeOK))
	st.Stop("u1")
	record(sink, providerFieldTurn("b", "SENTINEL_PF_LATE", voiceproto.VerifyOutcomeOK))

	_, entries, err := st.Entries("u1", "")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	raw, _ := json.Marshal(entries)
	assert.NotContains(t, string(raw), "SENTINEL_PF")

	assert.Equal(t, 1, st.DeleteAll("u1"))
	_, entries, _ = st.Entries("u1", "")
	assert.Empty(t, entries, "delete-all removes captured provider fields")
}
