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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

// The spoken-confirmation flow depends on this adapter's declared ability to
// verify spoken input: a false value makes every spoken send fail closed in
// both confirmation modes.
func TestAdapterSpokenInputVerificationDeclaration(t *testing.T) {
	var p voiceproto.VerifiedSpeechInputReporter = &Adapter{}
	if got := p.HasVerifiedSpeechInput(); got != false {
		t.Fatalf("HasVerifiedSpeechInput = %v, want false", got)
	}
}
