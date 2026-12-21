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
	"testing"
)

func TestVoiceSettings_ValidateAndSchema(t *testing.T) {
	valid := VoiceSettings{
		Provider:            "gemini",
		GeminiModel:         "gemini-2.5-flash-native-audio-preview-12-2025",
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
