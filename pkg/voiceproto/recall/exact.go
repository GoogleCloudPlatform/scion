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

package recall

import (
	"errors"
	"regexp"
	"strings"
)

// SourceRef identifies one durable source record bound by the Session's
// server-side focus ledger. The model and client never supply these IDs
// directly; the Hub re-authorizes ownership, agent access, isolation, and
// parent verification at read time.
type SourceRef struct {
	MessageID string
	AgentID   string
	Kind      FactKind
}

// Validate checks that r names a well-formed durable reply or sent reference.
// For FactReply, AgentID may be omitted when resolving a client focus hint by
// message_id alone; the Hub still resolves and re-authorizes the sender agent
// from durable records. For FactSent, AgentID is always required.
func (r SourceRef) Validate() error {
	if strings.TrimSpace(r.MessageID) == "" {
		return errors.New("recall: source_ref message_id is required")
	}
	if r.Kind != "" && r.Kind != FactReply && r.Kind != FactSent {
		return errors.New("recall: unsupported source_ref kind")
	}
	if r.Kind == FactSent && strings.TrimSpace(r.AgentID) == "" {
		return errors.New("recall: source_ref agent_id is required for sent")
	}
	return nil
}

// ReadIntent classifies the user's current-turn wording preference from the
// user's own utterance only (never from source reply text).
type ReadIntent string

const (
	// ReadIntentDefault is a normal recall/fact-only turn (not exact mode).
	ReadIntentDefault ReadIntent = "default"
	// ReadIntentSummary is an explicit summary/recap override (e.g. "in a
	// nutshell", "summarize", "recap"), which always overrides exact wording.
	ReadIntentSummary ReadIntent = "summary"
	// ReadIntentExact is an explicit per-turn request for verbatim/original
	// wording (e.g. "what did they say exactly?", "tell me what they said",
	// "read it all").
	ReadIntentExact ReadIntent = "exact"
)

// FallbackReason is a closed, content-free category describing why a recall
// turn degraded to a deterministic fallback, clarification, or unavailable
// response. It never carries message text, agent names, or identifiers.
// Metrics/counters consuming this seam belong to S7.
type FallbackReason string

const (
	FallbackReasonNone                FallbackReason = ""
	FallbackReasonGroundingFailed     FallbackReason = "grounding_failed"
	FallbackReasonSummaryVerifyFailed FallbackReason = "summary_verify_failed"
	FallbackReasonOriginalUnavailable FallbackReason = "original_unavailable"
	FallbackReasonOriginalTooLong     FallbackReason = "original_too_long"
	FallbackReasonAccessRevoked       FallbackReason = "access_revoked"
	FallbackReasonMissingParent       FallbackReason = "missing_parent"
	FallbackReasonAmbiguousSource     FallbackReason = "ambiguous_source"
	FallbackReasonLookupTimeout       FallbackReason = "lookup_timeout"
	FallbackReasonLookupUnavailable   FallbackReason = "lookup_unavailable"
	FallbackReasonProviderError       FallbackReason = "provider_error"
)

var (
	// Negated summary directives ("don't summarize, read it all", "no summary,
	// give me the exact wording") are stripped before checking summary overrides
	// so explicit refusals of summarization do not suppress exact-read intent.
	negatedSummaryRE = regexp.MustCompile(
		`\b(?:don['’]?t|do\s+not|no|without)\s+(?:a\s+)?(?:summarize|summarise|summary|recap|nutshell|short\s+version|brief\s+version)\b`,
	)

	// Positive structural patterns for explicit summary/recap overrides.
	// Checked BEFORE exact patterns so "tell me what they said in a nutshell"
	// or "summarize what they said" is always classified as ReadIntentSummary.
	summaryOverrideRE = regexp.MustCompile(
		`\b(?:in\s+a\s+nutshell|nutshell|summarize|summarise|summary|` +
			`short\s+version|brief\s+version|quick\s+summary|in\s+short|keep\s+it\s+short|briefly|in\s+brief|` +
			`tl;?\s*dr|the\s+gist|gist|recap|overview|highlights|` +
			`high[\s-]+level|main\s+points|key\s+points|bullet\s+points)\b`,
	)

	// Positive structural patterns for explicit exact-wording requests.
	exactDirectPhraseRE = regexp.MustCompile(
		`\b(?:exact\s+(?:wording|words|quote|text|message|reply)|` +
			`verbatim|word[\s-]+for[\s-]+word|` +
			`read\s+(?:it\s+all|all\s+of\s+it|everything|the\s+(?:whole|full|entire)|back\s+the\s+(?:whole|full|entire))|` +
			`(?:full|whole|entire|original)\s+(?:reply|message|text|thing|response)|` +
			`quote\s+(?:what\s+\w+\s+said|their|the\s+(?:reply|message|original)))\b`,
	)

	// Positive structural wording-request forms about what a speaker said/wrote:
	//   - "what exactly/specifically did/does/do <speaker> say/write/reply"
	//   - "exactly/specifically what <speaker> said/wrote/replied"
	//   - "what did/does/do <speaker> say/write/reply ... exactly/specifically"
	//   - "say/said/wrote/replied it/that exactly/specifically"
	// Fact questions such as "How many votes exactly?", "Tell me how many votes
	// there were exactly", "Did Holly reply with exactly five votes?", and
	// "What exactly is the deadline Holly gave in her message?" do NOT match.
	exactAdverbWithSpeechRE = regexp.MustCompile(
		`\bwhat\s+(?:exactly|specifically)\s+(?:did|does|do)\s+[^?.!]{1,40}\b(?:say|write|reply)\b|` +
			`\b(?:exactly|specifically)\s+what\s+[^?.!]{1,40}\b(?:said|wrote|replied|say|write|reply)\b|` +
			`\bwhat\s+(?:did|does|do)\s+[^?.!]{1,40}\b(?:say|write|reply)\b[^?.!]{0,25}\b(?:exactly|specifically)\b|` +
			`\b(?:say|said|wrote|replied)\s+(?:it|that)\s+(?:exactly|specifically)\b`,
	)

	// "tell me what they said" / "tell me what <agent> said" (only reached when
	// no summary override like "in a nutshell" matched above).
	tellMeWhatSaidRE = regexp.MustCompile(
		`\btell\s+me\s+what\s+(?:they|he|she|[a-z0-9][a-z0-9._-]*(?:\s+[a-z0-9][a-z0-9._-]*)?)\s+(?:said|wrote|replied)\b`,
	)
)

// ClassifyReadIntent classifies the user's current utterance into
// ReadIntentSummary, ReadIntentExact, or ReadIntentDefault using positive
// structural rules. Only the user's current utterance may be passed here;
// source reply text must never be inspected by this function.
func ClassifyReadIntent(utterance string) ReadIntent {
	norm := strings.ToLower(strings.Join(strings.Fields(utterance), " "))
	if norm == "" {
		return ReadIntentDefault
	}
	forSummary := negatedSummaryRE.ReplaceAllString(norm, " ")
	if summaryOverrideRE.MatchString(forSummary) {
		return ReadIntentSummary
	}
	if exactDirectPhraseRE.MatchString(norm) ||
		exactAdverbWithSpeechRE.MatchString(norm) ||
		tellMeWhatSaidRE.MatchString(norm) {
		return ReadIntentExact
	}
	return ReadIntentDefault
}

// ResolveTurnExact decides whether the current turn is an exact-read turn.
// Exact mode is strictly per-turn:
//   - When user utterance text is present, ClassifyReadIntent is authoritative
//     (so an explicit summary override like "tell me what they said in a
//     nutshell" always overrides a stray model exact=true, and fact-only or
//     recap turns never accidentally enter exact mode).
//   - When no user utterance text is available (pure audio turn), model-supplied
//     FactRequest.Exact selects exact mode for this turn only.
func ResolveTurnExact(utterance string, reqs []FactRequest) (bool, ReadIntent) {
	if strings.TrimSpace(utterance) != "" {
		intent := ClassifyReadIntent(utterance)
		return intent == ReadIntentExact, intent
	}
	for _, fr := range reqs {
		if fr.Exact {
			return true, ReadIntentExact
		}
	}
	return false, ReadIntentDefault
}

// ExactQuoteExceedsSpeechLimit reports whether the shortest valid attributed
// verbatim quote of facts exceeds MaxAnswerRunes, so it cannot be spoken whole
// under ValidateGrounded's V6 length limit. Callers disclose this once and keep
// the full original accessible via the source card without calling altered
// speech exact.
func ExactQuoteExceedsSpeechLimit(facts Facts) bool {
	for _, f := range facts.Facts {
		if f.Kind != FactReply && f.Kind != FactSent {
			continue
		}
		if f.Truncated || strings.TrimSpace(f.QuotedText) == "" {
			continue
		}
		// Shortest valid attribution frame is "<speaker> said <quoted_text>"
		// (or "you asked <recipient>: <quoted_text>" for FactSent).
		minFrame := len([]rune(f.Speaker)) + len(" said ") + len([]rune(f.QuotedText))
		if f.Kind == FactSent {
			minFrame = len("you asked ") + len([]rune(f.Recipient)) + len(": ") + len([]rune(f.QuotedText))
		}
		if minFrame > MaxAnswerRunes {
			return true
		}
	}
	return false
}

// MaxTopicTerms bounds the number of content words extracted from a user's
// utterance for topic matching on unfocused exact reads.
const MaxTopicTerms = 8

var topicWordRE = regexp.MustCompile(`[a-z0-9]+`)

var topicStopWords = map[string]bool{
	"what": true, "did": true, "does": true, "the": true, "and": true,
	"for": true, "with": true, "from": true, "about": true, "that": true,
	"this": true, "they": true, "them": true, "their": true, "she": true,
	"her": true, "his": true, "say": true, "said": true, "write": true,
	"wrote": true, "reply": true, "replied": true, "tell": true, "told": true,
	"read": true, "all": true, "exact": true, "exactly": true, "specifically": true,
	"word": true, "words": true, "wording": true, "verbatim": true, "quote": true,
	"full": true, "whole": true, "entire": true, "original": true, "message": true,
	"please": true, "can": true, "you": true, "give": true, "was": true,
	"were": true, "are": true, "has": true, "have": true, "had": true,
	"how": true, "many": true, "when": true, "where": true, "who": true,
	"which": true, "there": true, "here": true, "into": true, "onto": true,
	"over": true, "under": true, "just": true, "only": true, "back": true,
	"thing": true, "again": true, "agent": true, "sent": true, "response": true,
}

// ExtractTopicTerms extracts bounded lowercase content tokens (>= 3 chars)
// from a user's current utterance, excluding question/wording boilerplate and
// tokens already belonging to excludeHints (such as target_hint or project_hint).
func ExtractTopicTerms(utterance string, excludeHints ...string) []string {
	excluded := make(map[string]bool)
	for _, h := range excludeHints {
		for _, tok := range topicWordRE.FindAllString(strings.ToLower(h), -1) {
			excluded[tok] = true
		}
	}
	seen := make(map[string]bool)
	var out []string
	for _, tok := range topicWordRE.FindAllString(strings.ToLower(utterance), -1) {
		if len(tok) < 3 || topicStopWords[tok] || excluded[tok] || seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
		if len(out) == MaxTopicTerms {
			break
		}
	}
	return out
}

// FactMatchesTopic reports whether f matches at least one topic term in its
// quoted body or project label (whole-word case-insensitive match).
func FactMatchesTopic(f Fact, terms []string) bool {
	if len(terms) == 0 {
		return true
	}
	bodyLower := strings.ToLower(f.QuotedText)
	projLower := strings.ToLower(f.Project)
	for _, term := range terms {
		t := strings.ToLower(strings.TrimSpace(term))
		if t == "" {
			continue
		}
		if containsWord(bodyLower, t) || containsWord(projLower, t) {
			return true
		}
	}
	return false
}

// ValidateExactRead validates an exact-read answer using the existing
// whole-quote verbatim validator (ValidateGrounded) plus exact-source
// structural requirements:
//   - facts must be StatusOK with at least one fact;
//   - every cited reply fact must have a verified parent link (Verified == true);
//   - no cited reply/sent fact may be truncated or empty;
//   - ValidateGrounded must return zero violations (so a paraphrase or summary
//     is never accepted as an exact quote).
func ValidateExactRead(answer string, facts Facts, gctx GroundingContext) []Violation {
	if facts.Status != StatusOK || len(facts.Facts) == 0 {
		return []Violation{{Rule: "V1", Detail: "exact read requires verified source facts"}}
	}
	for _, f := range facts.Facts {
		if f.Kind == FactReply && !f.Verified {
			return []Violation{{Rule: "V1", Detail: "exact read source reply has unverified or missing parent"}}
		}
		if (f.Kind == FactReply || f.Kind == FactSent) && (f.Truncated || strings.TrimSpace(f.QuotedText) == "") {
			return []Violation{{Rule: "V1", Detail: "exact read original text is truncated or unavailable"}}
		}
	}
	return ValidateGrounded(answer, facts, gctx)
}
