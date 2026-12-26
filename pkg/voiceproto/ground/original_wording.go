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

import "strings"

// PreserveOriginalWording recovers the user's original wording when a speech
// proposal was rejected only because the model rewrote the body.
//
// It never relaxes Decide: it applies only when Decide(in) returns
// AskBody/material_mismatch, and the body it substitutes is the span the
// strict closed grammar extracts from the current turn's sealed final
// transcript (never quoted, prior-turn or model text). The substituted input
// must also match the user's words on every material fact (negation,
// amounts, times, identifiers, outcomes), and is then re-verified by Decide in full (recipient, collision, project hint,
// facts and verbatim checks), and only a resulting Draft verdict is returned.
// Every other outcome returns ok=false so the caller keeps the original
// rejection.
func PreserveOriginalWording(in Input) (Verdict, bool) {
	if in.Origin != OriginSpeech || in.Evidence == nil {
		return Verdict{}, false
	}
	if v := Decide(in); v.Kind != VerdictAskBody || v.Reason != ReasonMaterialMismatch {
		return Verdict{}, false
	}
	parsed, fail := parseClosedGrammar(in.Evidence.Text, in.Resolved, in.Call.ProjectHint, in.Directory)
	if fail != grammarOK {
		return Verdict{}, false
	}
	if parsed.bodyStart < 0 || parsed.bodyEnd > len(in.Evidence.Text) || parsed.bodyStart >= parsed.bodyEnd {
		return Verdict{}, false
	}
	span := in.Evidence.Text[parsed.bodyStart:parsed.bodyEnd]
	// Only a wording-only rewrite is recoverable: a proposal whose material
	// facts (negation, amounts, times, identifiers, outcomes) differ from the
	// user's words stays rejected.
	spanFacts, spanOK := ExtractFacts(span)
	bodyFacts, bodyOK := ExtractFacts(strings.TrimSpace(in.Call.Body))
	if !spanOK || !bodyOK || !FactsMatchBidirectional(spanFacts, bodyFacts) {
		return Verdict{}, false
	}
	recovered := in
	recovered.Call.Body = span
	v := Decide(recovered)
	if v.Kind != VerdictDraft || v.DraftBody != recovered.Call.Body {
		return Verdict{}, false
	}
	return v, true
}
