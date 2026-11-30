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

package trigger_test

import (
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
)

func TestSignatureReasonConstantsAndFormatHelperParity(t *testing.T) {
	if trigger.SignatureFailureReasonPrecheck != source.SignatureFailureReasonPrecheck {
		t.Errorf("Precheck mismatch: trigger=%q source=%q", trigger.SignatureFailureReasonPrecheck, source.SignatureFailureReasonPrecheck)
	}
	if trigger.SignatureFailureReasonReplay != source.SignatureFailureReasonReplay {
		t.Errorf("Replay mismatch: trigger=%q source=%q", trigger.SignatureFailureReasonReplay, source.SignatureFailureReasonReplay)
	}
	if trigger.SignatureFailureReasonMismatch != source.SignatureFailureReasonMismatch {
		t.Errorf("Mismatch mismatch: trigger=%q source=%q", trigger.SignatureFailureReasonMismatch, source.SignatureFailureReasonMismatch)
	}

	validHex := strings.Repeat("a1b2c3d4", 8)
	samples := []string{
		"sha256=" + validHex,
		"sha256=" + strings.ToUpper(validHex),
		"sha1=" + validHex,
		"sha256=deadbeef",
		"",
	}
	for _, s := range samples {
		if got, want := trigger.IsValidGitHubSignature256Format(s), source.IsValidHMACSHA256HexFormat(s, "sha256="); got != want {
			t.Errorf("IsValidGitHubSignature256Format(%q) = %v, want %v", s, got, want)
		}
	}
}
