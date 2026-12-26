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

package ground

import "testing"

func owInput(text, project, body string, res ResolvedTarget) Input {
	return Input{
		Evidence:  finalEvidence(text),
		Call:      ProposedCall{TargetHint: "build", ProjectHint: project, Body: body},
		Resolved:  res,
		Directory: testDirectory(),
		Origin:    OriginSpeech,
	}
}

func TestPreserveOriginalWording_RecoversRewrittenBody(t *testing.T) {
	in := owInput("Ask Build to tell me a color", "atlas", "What color?", resolvedBuildAtlas(MatchExact))

	// The verifier itself must still reject the rewrite.
	if v := Decide(in); v.Kind != VerdictAskBody || v.Reason != ReasonMaterialMismatch {
		t.Fatalf("Decide(rewrite) = %v, want ask_body/material_mismatch", v)
	}
	v, ok := PreserveOriginalWording(in)
	if !ok || v.Kind != VerdictDraft || v.DraftBody != "tell me a color" {
		t.Fatalf("PreserveOriginalWording = %v %q ok=%v", v, v.DraftBody, ok)
	}
	if got := in.Evidence.Text[v.DraftBodyStart:v.DraftBodyEnd]; got != v.DraftBody {
		t.Fatalf("draft span %q != body %q", got, v.DraftBody)
	}
}

func TestPreserveOriginalWording_NegativeControls(t *testing.T) {
	tests := []struct {
		name string
		in   Input
	}{
		{"matching_body_not_a_rewrite", owInput("Ask Build to name a color", "atlas", "name a color", resolvedBuildAtlas(MatchExact))},
		{"quoted_text", owInput(`He said "ask Build to tell me a color"`, "atlas", "What color?", resolvedBuildAtlas(MatchExact))},
		{"assistant_echo_no_intent", owInput("You said ask Build to tell me a color", "atlas", "What color?", resolvedBuildAtlas(MatchExact))},
		{"ambiguous_target", owInput("Ask Build to tell me a color", "", "What color?", ambiguousBuildTarget())},
		{"denied_target", owInput("Ask Build to tell me a color", "atlas", "What color?", ResolvedTarget{Status: ResolutionDenied})},
		{"wrong_recipient", owInput("Ask Deploy to tell me a color", "atlas", "What color?", resolvedBuildAtlas(MatchExact))},
		{"empty_proposed_body", owInput("Ask Build to tell me a color", "atlas", "", resolvedBuildAtlas(MatchExact))},
		{"non_speech_origin", func() Input {
			i := owInput("Ask Build to tell me a color", "atlas", "What color?", resolvedBuildAtlas(MatchExact))
			i.Origin = OriginDraftConfirmed
			return i
		}()},
		{"absent_evidence", func() Input {
			i := owInput("", "atlas", "What color?", resolvedBuildAtlas(MatchExact))
			i.Evidence = nil
			return i
		}()},
		{"partial_only_evidence", func() Input {
			i := owInput("Ask Build to tell me a color", "atlas", "What color?", resolvedBuildAtlas(MatchExact))
			i.Evidence.Final = false
			i.Evidence.PartialOnly = true
			return i
		}()},
		{"unavailable_evidence", func() Input {
			i := owInput("Ask Build to tell me a color", "atlas", "What color?", resolvedBuildAtlas(MatchExact))
			i.Evidence = &SealedEvidence{}
			return i
		}()},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if v, ok := PreserveOriginalWording(tc.in); ok {
				t.Fatalf("recovered %v %q, want no recovery", v, v.DraftBody)
			}
		})
	}
}

func TestPreserveOriginalWording_SameNameCollisionStillAmbiguous(t *testing.T) {
	dir := append(testDirectory(), DirectoryEntry{
		AgentID: "agent-build-beacon", ProjectID: "proj-beacon", ProjectName: "Beacon",
		DisplayName: "Build", Slug: "build", Role: "builder", Allowed: true,
	})
	in := owInput("Ask Build to tell me a color", "", "What color?", resolvedBuildAtlas(MatchExact))
	in.Directory = dir
	if v, ok := PreserveOriginalWording(in); ok {
		t.Fatalf("recovered %v despite same-name collision", v)
	}
}

func TestPreserveOriginalWording_WrongProjectHintNotRecovered(t *testing.T) {
	in := owInput("Ask Build in Red to tell me a color", "atlas", "What color?", resolvedBuildAtlas(MatchExact))
	if v, ok := PreserveOriginalWording(in); ok {
		t.Fatalf("recovered %v despite wrong project", v)
	}
}
