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

package opsettings

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestVoiceSettings_ValidateAndSchema(t *testing.T) {
	valid := VoiceSettings{
		Provider:            "gemini",
		GeminiModel:         "gemini-2.5-flash-native-audio-preview-12-2025",
		GeminiVoice:         "Aoede",
		GeminiCredentialRef: "LEGACY_VOICE_KEY",
		CredentialVersion:   3,
	}
	got, err := valid.Validate()
	if err != nil {
		t.Fatalf("Validate(valid) unexpected error: %v", err)
	}
	if got.CredentialVersion != 3 {
		t.Fatalf("CredentialVersion = %d, want 3", got.CredentialVersion)
	}

	doc, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if errs := Validate(VoiceSectionName, doc); len(errs) > 0 {
		t.Fatalf("schema Validate(valid) returned errors: %+v", errs)
	}

	parsed, err := ParseVoiceDoc(doc)
	if err != nil {
		t.Fatalf("ParseVoiceDoc: %v", err)
	}
	if parsed != got {
		t.Fatalf("ParseVoiceDoc = %+v, want %+v", parsed, got)
	}

	// Negative credential_version must fail both Validate() and JSON schema.
	neg := valid
	neg.CredentialVersion = -1
	if _, err := neg.Validate(); err == nil {
		t.Fatal("Validate(negative credential_version) expected error, got nil")
	}
	negDoc, _ := json.Marshal(neg)
	if errs := Validate(VoiceSectionName, negDoc); len(errs) == 0 {
		t.Fatal("schema Validate(negative credential_version) expected error, got none")
	}
}

func TestIsValidVoiceID(t *testing.T) {
	valid := []string{
		"",
		"Aoede",
		"Puck",
		"Kore",
		"en-US_voice.01",
		"A",
		strings.Repeat("v", VoiceMaxVoiceIDLength),
	}
	for _, id := range valid {
		if !IsValidVoiceID(id) {
			t.Errorf("IsValidVoiceID(%q) = false, want true", id)
		}
	}

	invalid := []string{
		strings.Repeat("v", VoiceMaxVoiceIDLength+1),
		"Aoede ",
		" Aoede",
		"Aoede Kore",
		"Aoede\t",
		"Aoede\n",
		"Aoede\r\nX-Injected: 1",
		"Aoede\x00",
		"Aoede\x7f",
		"voices/Aoede",
		`voices\Aoede`,
		"Aoede?key=secret",
		"Aoede#frag",
		"Aoede&foo=bar",
		"<script>alert(1)</script>",
		`Aoede"quoted"`,
		"Aoede'single'",
		"Aoede:v1",
		"Äoede",
	}
	for _, id := range invalid {
		if IsValidVoiceID(id) {
			t.Errorf("IsValidVoiceID(%q) = true, want false", id)
		}
	}
}

func TestVoiceSettings_Validate_GeminiVoice(t *testing.T) {
	got, err := VoiceSettings{
		Provider:    "gemini",
		GeminiModel: "gemini-4-live",
		GeminiVoice: "  Aoede  ",
	}.Validate()
	if err != nil {
		t.Fatalf("Validate() unexpected error: %v", err)
	}
	if got.GeminiVoice != "Aoede" {
		t.Fatalf("GeminiVoice = %q, want %q", got.GeminiVoice, "Aoede")
	}

	// Empty / whitespace-only voice normalizes to unset "".
	got, err = VoiceSettings{
		Provider:    "gemini",
		GeminiVoice: "   ",
	}.Validate()
	if err != nil {
		t.Fatalf("Validate() whitespace-only voice unexpected error: %v", err)
	}
	if got.GeminiVoice != "" {
		t.Fatalf("GeminiVoice = %q, want empty", got.GeminiVoice)
	}

	for _, bad := range []string{
		"voices/Aoede",
		"Aoede<script>",
		"Aoede?key=abc",
		"Aoede\r\n",
		strings.Repeat("a", VoiceMaxVoiceIDLength+1),
	} {
		if _, err := (VoiceSettings{Provider: "gemini", GeminiVoice: bad}).Validate(); err == nil {
			t.Errorf("Validate(GeminiVoice=%q) = nil, want error", bad)
		}
	}
}

func TestParseVoiceDoc_GeminiVoice(t *testing.T) {
	// Legacy doc without gemini_voice deserializes cleanly to "".
	got, err := ParseVoiceDoc(json.RawMessage(`{"provider":"gemini","gemini_model":"gemini-4-live"}`))
	if err != nil {
		t.Fatalf("ParseVoiceDoc legacy doc error: %v", err)
	}
	if got.GeminiVoice != "" {
		t.Fatalf("legacy doc GeminiVoice = %q, want empty", got.GeminiVoice)
	}

	// Doc with valid gemini_voice.
	got, err = ParseVoiceDoc(json.RawMessage(`{"provider":"gemini","gemini_voice":"Puck"}`))
	if err != nil {
		t.Fatalf("ParseVoiceDoc valid gemini_voice error: %v", err)
	}
	if got.GeminiVoice != "Puck" {
		t.Fatalf("GeminiVoice = %q, want Puck", got.GeminiVoice)
	}

	// Doc with invalid gemini_voice fails closed.
	if _, err := ParseVoiceDoc(json.RawMessage(`{"provider":"gemini","gemini_voice":"<bad>"}`)); err == nil {
		t.Fatal("ParseVoiceDoc invalid gemini_voice = nil, want error")
	}
}

func TestVoiceSchema_IncludesGeminiVoiceAndForbidsAdditionalProperties(t *testing.T) {
	schema := voiceSchema()
	if add, ok := schema["additionalProperties"].(bool); !ok || add {
		t.Fatalf("additionalProperties = %v, want false", schema["additionalProperties"])
	}
	props, ok := schema["properties"].(map[string]interface{})
	if !ok {
		t.Fatalf("properties missing or wrong type: %T", schema["properties"])
	}
	gv, ok := props["gemini_voice"].(map[string]interface{})
	if !ok {
		t.Fatalf("gemini_voice property missing from voiceSchema")
	}
	if gv["type"] != "string" {
		t.Errorf("gemini_voice type = %v, want string", gv["type"])
	}
	if gv["maxLength"] != VoiceMaxVoiceIDLength {
		t.Errorf("gemini_voice maxLength = %v, want %d", gv["maxLength"], VoiceMaxVoiceIDLength)
	}
	om, ok := props["openai_model"].(map[string]interface{})
	if !ok || om["type"] != "string" || om["maxLength"] != VoiceMaxModelLength {
		t.Errorf("openai_model schema = %v, want string maxLength %d", om, VoiceMaxModelLength)
	}
	ov, ok := props["openai_voice"].(map[string]interface{})
	if !ok || ov["type"] != "string" || ov["maxLength"] != VoiceMaxVoiceIDLength {
		t.Errorf("openai_voice schema = %v, want string maxLength %d", ov, VoiceMaxVoiceIDLength)
	}
}

func TestVoiceSettings_Validate_OpenAI(t *testing.T) {
	valid := VoiceSettings{
		Provider:    "  OpenAI ",
		OpenAIModel: " gpt-realtime-2.1 ",
		OpenAIVoice: "  coral  ",
	}
	got, err := valid.Validate()
	if err != nil {
		t.Fatalf("Validate(openai) unexpected error: %v", err)
	}
	if got.Provider != VoiceProviderOpenAI || got.OpenAIModel != "gpt-realtime-2.1" || got.OpenAIVoice != "coral" {
		t.Fatalf("Validate(openai) = %+v, want normalized openai settings", got)
	}

	doc, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if errs := Validate(VoiceSectionName, doc); len(errs) > 0 {
		t.Fatalf("schema Validate(openai) returned errors: %+v", errs)
	}
	parsed, err := ParseVoiceDoc(doc)
	if err != nil {
		t.Fatalf("ParseVoiceDoc(openai): %v", err)
	}
	if parsed != got {
		t.Fatalf("ParseVoiceDoc(openai) = %+v, want %+v", parsed, got)
	}

	// Legacy JSON doc without OpenAI fields parses cleanly.
	legacy, err := ParseVoiceDoc(json.RawMessage(`{"provider":"gemini","gemini_model":"gemini-4-live"}`))
	if err != nil {
		t.Fatalf("ParseVoiceDoc legacy: %v", err)
	}
	if legacy.OpenAIModel != "" || legacy.OpenAIVoice != "" {
		t.Fatalf("legacy doc OpenAI fields = (%q, %q), want empty", legacy.OpenAIModel, legacy.OpenAIVoice)
	}

	// Unsupported providers fail closed.
	for _, badProv := range []string{"simulator", "anthropic", "unknown"} {
		if _, err := (VoiceSettings{Provider: badProv}).Validate(); err == nil {
			t.Errorf("Validate(Provider=%q) = nil, want error", badProv)
		}
	}

	// Invalid OpenAI model and voice identifiers fail closed.
	for _, badModel := range []string{"gpt/realtime", "gpt realtime", "gpt?key=1", strings.Repeat("m", VoiceMaxModelLength+1)} {
		if _, err := (VoiceSettings{Provider: VoiceProviderOpenAI, OpenAIModel: badModel}).Validate(); err == nil {
			t.Errorf("Validate(OpenAIModel=%q) = nil, want error", badModel)
		}
	}
	for _, badVoice := range []string{"voices/coral", "coral<script>", "coral\r\n", strings.Repeat("v", VoiceMaxVoiceIDLength+1)} {
		if _, err := (VoiceSettings{Provider: VoiceProviderOpenAI, OpenAIVoice: badVoice}).Validate(); err == nil {
			t.Errorf("Validate(OpenAIVoice=%q) = nil, want error", badVoice)
		}
	}
}

func TestLooksLikeRawAPIKey_RejectsOpenAISKPrefix(t *testing.T) {
	for _, rawKey := range []string{
		"sk-proj-abc1234567890",
		"sk-svcacct-abc1234567890",
		"sk-live-1234567890",
		"sk-1234567890",
		"sk_live_1234567890",
		"AIzaSy1234567890",
	} {
		if !looksLikeRawAPIKey(rawKey) {
			t.Errorf("looksLikeRawAPIKey(%q) = false, want true", rawKey)
		}
		if IsValidVoiceCredentialRefName(rawKey) {
			t.Errorf("IsValidVoiceCredentialRefName(%q) = true, want false", rawKey)
		}
		_, err := (VoiceSettings{Provider: VoiceProviderGemini, GeminiCredentialRef: rawKey}).Validate()
		if err == nil || !strings.Contains(err.Error(), "raw API keys are not permitted") {
			t.Errorf("Validate(GeminiCredentialRef=%q) err = %v, want raw API key error", rawKey, err)
		}
	}

	for _, ref := range []string{"OPENAI_API_KEY_REF", "VOICE_OPENAI_KEY", "HUB_VOICE_KEY"} {
		if looksLikeRawAPIKey(ref) {
			t.Errorf("looksLikeRawAPIKey(%q) = true, want false", ref)
		}
		if !IsValidVoiceCredentialRefName(ref) {
			t.Errorf("IsValidVoiceCredentialRefName(%q) = false, want true", ref)
		}
	}
}

func TestVoiceSettings_Validate_ReplyRenderer(t *testing.T) {
	// Zero/default settings keep reply renderer unconfigured with no default model.
	def := DefaultVoiceSettings()
	if def.ReplyRendererProvider != "" || def.ReplyRendererGeminiModel != "" || def.ReplyRendererOpenAIModel != "" {
		t.Fatalf("DefaultVoiceSettings() reply renderer fields = (%q, %q, %q), want all empty",
			def.ReplyRendererProvider, def.ReplyRendererGeminiModel, def.ReplyRendererOpenAIModel)
	}

	valid := VoiceSettings{
		Provider:                 "gemini",
		ReplyRendererProvider:    "  OpenAI ",
		ReplyRendererGeminiModel: " gemini-2.5-flash-lite ",
		ReplyRendererOpenAIModel: " gpt-4.1-mini ",
	}
	got, err := valid.Validate()
	if err != nil {
		t.Fatalf("Validate(reply renderer) unexpected error: %v", err)
	}
	if got.ReplyRendererProvider != VoiceProviderOpenAI ||
		got.ReplyRendererGeminiModel != "gemini-2.5-flash-lite" ||
		got.ReplyRendererOpenAIModel != "gpt-4.1-mini" {
		t.Fatalf("Validate(reply renderer) = %+v", got)
	}

	doc, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if errs := Validate(VoiceSectionName, doc); len(errs) > 0 {
		t.Fatalf("schema Validate(reply renderer) returned errors: %+v", errs)
	}
	parsed, err := ParseVoiceDoc(doc)
	if err != nil {
		t.Fatalf("ParseVoiceDoc(reply renderer): %v", err)
	}
	if parsed != got {
		t.Fatalf("ParseVoiceDoc = %+v, want %+v", parsed, got)
	}

	// Legacy doc without reply_renderer fields parses cleanly with empty defaults.
	legacy, err := ParseVoiceDoc(json.RawMessage(`{"provider":"gemini","gemini_model":"gemini-4-live"}`))
	if err != nil {
		t.Fatalf("ParseVoiceDoc legacy: %v", err)
	}
	if legacy.ReplyRendererProvider != "" || legacy.ReplyRendererGeminiModel != "" || legacy.ReplyRendererOpenAIModel != "" {
		t.Fatalf("legacy reply renderer fields = (%q, %q, %q), want all empty",
			legacy.ReplyRendererProvider, legacy.ReplyRendererGeminiModel, legacy.ReplyRendererOpenAIModel)
	}

	// Invalid provider and model identifiers fail closed.
	for _, badProv := range []string{"anthropic", "local", "fake"} {
		if _, err := (VoiceSettings{ReplyRendererProvider: badProv}).Validate(); err == nil {
			t.Errorf("Validate(ReplyRendererProvider=%q) = nil, want error", badProv)
		}
	}
	for _, badModel := range []string{"bad/model", "bad model", "bad?key=1", strings.Repeat("m", VoiceMaxModelLength+1)} {
		if _, err := (VoiceSettings{ReplyRendererProvider: VoiceProviderGemini, ReplyRendererGeminiModel: badModel}).Validate(); err == nil {
			t.Errorf("Validate(ReplyRendererGeminiModel=%q) = nil, want error", badModel)
		}
		if _, err := (VoiceSettings{ReplyRendererProvider: VoiceProviderOpenAI, ReplyRendererOpenAIModel: badModel}).Validate(); err == nil {
			t.Errorf("Validate(ReplyRendererOpenAIModel=%q) = nil, want error", badModel)
		}
	}
}
