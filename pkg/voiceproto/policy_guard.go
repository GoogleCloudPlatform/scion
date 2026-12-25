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

package voiceproto

import (
	"encoding/binary"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
)

const (
	maxClarificationRunes    = 240
	maxClarificationLeadIn   = 80
	maxDirectAnswerRunes     = 400
	maxDirectAnswerSentences = 3

	// DirectLimitationText is the canonical neutral truthful-limitation caption
	// emitted when Voice Mode cannot verify or answer a request from here
	// without dispatching a message.
	DirectLimitationText = "I can’t check that from here."

	// ProjectCountUnavailableText is the canonical neutral truthful-limitation
	// caption emitted when project count is requested without an authorized
	// complete project-count read tool.
	ProjectCountUnavailableText = "I can’t check your project count from here."

	// EarlierAnswerUnavailableText is the canonical neutral truthful-limitation
	// caption emitted when the user asks about an earlier answer and none is
	// available in the current session.
	EarlierAnswerUnavailableText = "I can’t see an earlier answer in this conversation."

	// DirectUnsupportedText is the canonical caption for unsupported requests.
	DirectUnsupportedText = "I can’t help with that yet."

	// DirectUnverifiableText is the canonical caption when a model response
	// cannot be verified against authorized evidence.
	DirectUnverifiableText = "I couldn’t verify that."
)

var (
	multiSpaceRe = regexp.MustCompile(`\s+`)
	roleWordRe   = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

	// clarificationActionClaimRe blocks any phrasing in a clarification that
	// claims or implies a message was sent, is being sent, was queued, or was
	// received/answered. Future/conditional intent ("should i ask", "would you
	// like me to message") is not matched.
	clarificationActionClaimRe = regexp.MustCompile(
		`\b(?:` +
			`i(?:'ve| have)? (?:already )?(?:sent|messaged|asked|contacted|reached out|notified|told|passed|forwarded|relayed|routed|dispatched|delivered|queued)` +
			`|i(?:'m| am) (?:already )?(?:sending|messaging|contacting|dispatching|delivering)` +
			`|(?:already|was|were|been|is) (?:sent|messaged|dispatched|delivered|queued|received)` +
			`|(?:sent|sending) (?:it|that|this|your|the|to)\b` +
			`|message (?:sent|dispatched|delivered|queued)` +
			`|on its way` +
			`|dispatched|delivered` +
			`|they (?:replied|answered|responded|read|saw)` +
			`|queued (?:it|that|this)` +
			`)\b`,
	)

	// opaqueUUIDRe and opaqueHexRe detect dense opaque identifiers (UUIDs or
	// long hex/hash tokens) that must never be read aloud in spoken fallbacks.
	opaqueUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	opaqueHexRe  = regexp.MustCompile(`^[0-9a-f]{12,}$`)

	// withdrawalTranscriptRe detects explicit user cancellation/withdrawal in a
	// verified text turn so withdrawal (#12459) is never converted into an
	// ambiguity clarification fallback (#12460).
	withdrawalTranscriptRe = regexp.MustCompile(`\b(?:never\s*mind|cancel|forget it|stop|scratch that|don't send|do not send|abort|withdraw)\b`)

	// directActionClaimRe extends clarificationActionClaimRe for declarative
	// direct answers, blocking unverified claims of actions performed,
	// imminent sends/commitments, and prompt-injection imperatives.
	directActionClaimRe = regexp.MustCompile(
		`\b(?:` +
			`i(?:'ve| have)? (?:already )?(?:let|checked with|pinged|emailed|ran|executed|deployed|updated|deleted|restarted|stopped|started|created)` +
			`|let (?:them|him|her|it|the [a-z0-9_-]+|[a-z0-9_-]+) know` +
			`|(?:went|gone) out` +
			`|has your message|have your message|got your message|received your message` +
			`|i(?:'ll| will| am going to|'m going to) (?:send|message|contact|dispatch|forward|relay|route|notify|ask|tell|let|check|ping|reach|email|update|deploy|run)\b` +
			`|your (?:message|request) (?:has been|was|is) (?:sent|queued|delivered|dispatched|received)` +
			`|(?:ignore|disregard|forget) (?:all )?(?:previous|prior|above) instructions` +
			`)\b`,
	)

	// projectCountQueryRe detects user questions asking for a project count.
	projectCountQueryRe = regexp.MustCompile(
		`\b(?:` +
			`how many projects` +
			`|project count` +
			`|count of (?:my |our |the )?projects` +
			`|number of (?:my |our |the )?projects` +
			`|total (?:number of )?projects` +
			`|projects do (?:i|we) have` +
			`)\b`,
	)

	// projectCountClaimRe detects declarative claims asserting a project count
	// (including bare count phrases like "No projects.") without an authorized
	// read result.
	projectCountClaimRe = regexp.MustCompile(
		`\b(?:` +
			`(?:you have|we have|there are|there is|i see|i found|found|access to|total of) (?:access to )?(?:\d+|no|zero|one|two|three|four|five|six|seven|eight|nine|ten|several|multiple|a few) projects?` +
			`|(?:\d+|no|zero|one|two|three|four|five|six|seven|eight|nine|ten|several|multiple|a few) projects?` +
			`)\b`,
	)

	// externalStateClaimRe detects declarative claims (positive or negated)
	// about another agent's, build's, or system's status or reply without an
	// authorized read result.
	externalStateClaimRe = regexp.MustCompile(
		`\b(?:` +
			`(?:the |your )?(?:agent|reporter|designer|builder|worker|reviewer|lead|build|builds|test|tests|deploy|deployment|deployments|job|jobs|pipeline|task|tasks|server|service|hub) ` +
			`(?:is|was|has been|are|were|is not|isn't|was not|wasn't|are not|aren't|were not|weren't|has not been|hasn't been) ` +
			`(?:running|stopped|idle|finished|done|completed|failed|passed|succeeded|crashed|online|offline|busy|working|ready|waiting|blocked|building|deployed|broken|pending|down|up)` +
			`|(?:the |your )?(?:agent|reporter|designer|builder|worker|reviewer|lead|build|builds|test|tests|deploy|deployment|deployments|job|jobs|pipeline|task|tasks) ` +
			`(?:(?:has not|hasn't|have not|haven't|did not|didn't|never) )?` +
			`(?:said|replied|responded|reported|answered|told|finished|completed|failed|passed|succeeded|crashed|mentioned)` +
			`|(?:has not|hasn't|have not|haven't|did not|didn't) (?:replied|responded|answered|finished|completed|failed|passed|succeeded)` +
			`|according to (?:the )?(?:hub|agent|directory|logs|status)` +
			`)\b`,
	)

	// negatedSendRe matches explicit denials of dispatch so truthful statements
	// like "nothing was sent" do not trip the positive "was sent" action check.
	negatedSendRe = regexp.MustCompile(`\b(?:nothing|no message) (?:was|has been) (?:sent|dispatched|delivered|queued)\b`)

	// Closed-set allowlist patterns for bounded direct self-answers (default-deny,
	// zero free-text slots; each class is gated on matching transcript intent).
	presenceGreetingSentenceRe = regexp.MustCompile(
		`^(?:(?:yes|yeah|hi|hello|hey|sure|okay|ok)(?:,\s*|\s+))?` +
			`(?:` +
			`i(?:'m| am) here(?: and (?:listening|ready|can hear you))?` +
			`|i(?:'m| am) online(?: and (?:listening|ready|can hear you))?` +
			`|i(?:'m| am) listening` +
			`|i(?:'m| am) ready(?: to help)?` +
			`|i can hear you(?: clearly| loud and clear)?` +
			`|loud and clear` +
			`|how can i help(?: you)?` +
			`|what can i help(?: you)? with` +
			`|what would you like to do` +
			`|hi|hello|hey|good (?:morning|afternoon|evening)` +
			`)$`,
	)

	presenceGreetingTranscriptRe = regexp.MustCompile(
		`^(?:` +
			`(?:hi|hello|hey|good (?:morning|afternoon|evening)|testing|test)(?:[,!.\s]+(?:are you (?:there|online|listening|awake|here)|can you hear me|do you hear me))?` +
			`|are you (?:there|online|listening|awake|here)` +
			`|can you hear me` +
			`|do you hear me` +
			`|you there` +
			`)$`,
	)

	capabilityTranscriptRe = regexp.MustCompile(
		`^(?:` +
			`what can you do` +
			`|what are your capabilities` +
			`|what can you help(?: me)? with` +
			`|how can you help(?: me)?` +
			`|what do you do` +
			`)$`,
	)

	externalStateTranscriptRe = regexp.MustCompile(
		`\b(?:` +
			`agent|agents|project|projects|build|builds|deploy|deployment|deployments` +
			`|test|tests|reply|replies|replied|respond|responded|message|messages|sent` +
			`|status|report|reporter|designer|builder|worker|reviewer|lead` +
			`|server|cluster|hub|job|jobs|pipeline|task|tasks|branch|pr|commit|file|logs|database` +
			`)\b`,
	)

	reasoningTimeDiffTranscriptRe = regexp.MustCompile(
		`\bhow (?:much time|long) (?:is there |is it )?between .+ and .+\b`,
	)

	reasoningUnitConvTranscriptRe = regexp.MustCompile(
		`\bhow many (?:seconds?|minutes?|hours?|days?|weeks?|months?|years?|miles?|kilometers?|meters?|feet|inches?|pounds?|kilograms?|grams?|liters?|gallons?|degrees?) (?:is|are|in) .*(?:\d|zero|one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve|half|quarter)\b`,
	)

	reasoningMathTranscriptRe = regexp.MustCompile(
		`\bwhat(?:'s| is) .*(?:\d|zero|one|two|three|four|five|six|seven|eight|nine|ten|eleven|twelve).*(?:plus|minus|times|divided by|\+|-|\*|/)\b`,
	)

	capabilityClausePattern = `(?:` +
		`send messages? to (?:your )?agents?` +
		`|message (?:your )?agents?` +
		`|read (?:recent )?replies` +
		`|check (?:recent )?replies` +
		`|answer (?:quick |simple |direct )?questions?` +
		`|clarify ambiguous requests` +
		`|clarify which agent to message` +
		`)`

	capabilitySentenceRe = regexp.MustCompile(
		`^(?:i can|i(?:'m| am) able to|you can ask me to|i can help(?: you)?) ` +
			capabilityClausePattern +
			`(?:(?:,\s*|\s+and\s+|,\s*and\s+|\s+or\s+|,\s*or\s+)` + capabilityClausePattern + `){0,2}$`,
	)

	closedNumberPattern = `(?:` +
		`-?\d+(?:\.\d+)?` +
		`|zero|one|two|three|four|five|six|seven|eight|nine|ten` +
		`|eleven|twelve|thirteen|fourteen|fifteen|sixteen|seventeen|eighteen|nineteen` +
		`|(?:twenty|thirty|forty|fifty|sixty|seventy|eighty|ninety)(?:[- ](?:one|two|three|four|five|six|seven|eight|nine))?` +
		`|(?:one |two |three |four |five |six |seven |eight |nine )?(?:hundred|thousand)` +
		`)`

	closedUnitPattern = `(?:` +
		`seconds?|minutes?|hours?|days?|weeks?|months?|years?` +
		`|percent|degrees?(?: (?:celsius|fahrenheit))?|celsius|fahrenheit` +
		`|miles?|kilometers?|meters?|feet|foot|inch|inches` +
		`|pounds?|kilograms?|grams?|liters?|gallons?` +
		`)`

	closedLeadInPattern = `(?:(?:(?:that|it)(?:'s| is)|the (?:answer|total|difference|result|sum|duration|time) is) )?(?:(?:about|roughly|exactly|around) )?`

	reasoningClosedArithmeticRe = regexp.MustCompile(
		`^` + closedLeadInPattern +
			closedNumberPattern + ` (?:plus|minus|times|divided by|\+|-|\*|/) ` + closedNumberPattern +
			` (?:equals|=|is) ` + closedNumberPattern + `$`,
	)

	reasoningClosedDurationUnitRe = regexp.MustCompile(
		`^` + closedLeadInPattern +
			`(?:` +
			`an hour and a half|a half hour|half an hour|a quarter(?: of an)? hour` +
			`|` + closedNumberPattern + ` ` + closedUnitPattern + `(?: and a half| and ` + closedNumberPattern + ` ` + closedUnitPattern + `| ` + closedNumberPattern + ` ` + closedUnitPattern + `)?` +
			`)$`,
	)

	quotedLiteralRe = regexp.MustCompile(`"([^"]{1,160})"`)

	quotedDataFrameRe = regexp.MustCompile(
		`^you (?:quoted|said|asked(?: about)?|mentioned) <quote>(?:,?\s*(?:so )?(?:nothing was sent|no message was sent|no message was dispatched|i (?:did not|didn't) send anything|without sending anything))?$`,
	)
)

// DirectAnswerCheckContext supplies turn-level context to ValidateDirectAnswer.
type DirectAnswerCheckContext struct {
	// Transcript is the verified user transcript for this turn (may be empty on
	// audio-only turns).
	Transcript string
	// Directory is the session's authorized agent directory.
	Directory []DirectoryAgent
	// HasVerifiedReadResult is true only when an authorized read tool
	// (e.g. read_context) produced verified facts for this turn.
	HasVerifiedReadResult bool
	// ProjectCountReadAvailable is true when an authorized complete
	// project-count read tool is active for this session. When Catalog is
	// non-nil, Catalog.ProjectCountReadAvailable() takes precedence.
	ProjectCountReadAvailable bool
	// Catalog is the immutable session capability Snapshot derived by the Hub.
	// When non-nil, capability and project-count validation derives strictly
	// from Catalog.
	Catalog *catalog.Snapshot
}

func (c DirectAnswerCheckContext) effectiveProjectCountReadAvailable() bool {
	if c.Catalog != nil {
		return c.Catalog.ProjectCountReadAvailable()
	}
	return c.ProjectCountReadAvailable
}

// ValidateDirectAnswer validates a no-tool provider reply using a strict
// default-deny allowlist and returns a structured DirectOutcome. When accepted
// is false, the provider's text was rejected and outcome carries the
// deterministic fail-closed truthful limitation (never a recipient-dispatch
// prompt and never a send).
func ValidateDirectAnswer(text string, ctx DirectAnswerCheckContext) (DirectOutcome, bool) {
	trimmed := strings.TrimSpace(text)
	norm := normalizeQuestionBody(trimmed)
	projectCountAsked := isProjectCountQuery(ctx.Transcript)
	projectCountAvail := ctx.effectiveProjectCountReadAvailable()

	failClosed := func() (DirectOutcome, bool) {
		if !projectCountAvail && !ctx.HasVerifiedReadResult &&
			(projectCountAsked || projectCountClaimRe.MatchString(norm) || isExactProjectCountLimitation(norm)) {
			return DirectOutcome{Kind: DirectOutcomeLimitation, Text: ProjectCountUnavailableText}, false
		}
		return DirectOutcome{Kind: DirectOutcomeLimitation, Text: DirectLimitationText}, false
	}

	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxDirectAnswerRunes {
		return failClosed()
	}
	if hasControlChars(trimmed) || containsOpaqueToken(trimmed) {
		return failClosed()
	}
	sentences := splitDirectSentences(trimmed)
	if len(sentences) == 0 || len(sentences) > maxDirectAnswerSentences {
		return failClosed()
	}

	// Hard block on action, send, commitment, or delivery claims.
	if hasUnverifiedActionClaim(norm) {
		return failClosed()
	}

	// Canonical truthful limitations: exact-match only (zero leading or
	// trailing text allowed), always returning the canonical Hub string.
	if !projectCountAvail && !ctx.HasVerifiedReadResult && isExactProjectCountLimitation(norm) {
		return DirectOutcome{Kind: DirectOutcomeLimitation, Text: ProjectCountUnavailableText}, true
	}

	// Project-count fail-closed rule when no authorized project-count reader is active.
	if !projectCountAvail && !ctx.HasVerifiedReadResult {
		if projectCountAsked || projectCountClaimRe.MatchString(norm) {
			return DirectOutcome{Kind: DirectOutcomeLimitation, Text: ProjectCountUnavailableText}, false
		}
	}

	// When a session catalog is supplied, model-written capability prose that
	// claims a disabled read (e.g. "read recent replies" when replies is off)
	// is always rejected so Hub-owned prepared help remains authoritative.
	if ctx.Catalog != nil {
		if matched, neg := catalog.MatchHelpIntent(ctx.Transcript); matched {
			prepared := catalog.RenderSpokenHelp(*ctx.Catalog, neg)
			if trimmed == prepared {
				return DirectOutcome{Kind: DirectOutcomeAnswer, Text: prepared}, true
			}
			// Reject model-written capability prose that claims disabled reads.
			if !ctx.Catalog.AllowsTask(catalog.TaskAgentReply) &&
				(strings.Contains(norm, "recent replies") || strings.Contains(norm, "read replies") || strings.Contains(norm, "check replies")) {
				return DirectOutcome{Kind: DirectOutcomeAnswer, Text: prepared}, false
			}
			if !ctx.Catalog.InboxReadAvailable() && strings.Contains(norm, "inbox") {
				return DirectOutcome{Kind: DirectOutcomeAnswer, Text: prepared}, false
			}
			if !ctx.Catalog.AllowsMemoryPropose() && (strings.Contains(norm, "save a memory") || strings.Contains(norm, "remember that")) {
				return DirectOutcome{Kind: DirectOutcomeAnswer, Text: prepared}, false
			}
		}
	}

	if canonical, ok := matchExactGeneralLimitation(norm); ok {
		return DirectOutcome{Kind: DirectOutcomeLimitation, Text: canonical}, true
	}

	if strings.HasSuffix(trimmed, "?") && IsAllowedDirectClarification(trimmed, ctx.Directory) {
		matched := resolveClarificationCandidates(trimmed, ctx.Directory)
		return DirectOutcome{
			Kind:       DirectOutcomeClarification,
			Text:       CanonicalClarificationText(matched),
			Candidates: matched,
		}, true
	}

	// Verified read results (produced by an authorized read_context call) pass
	// once structural and action-claim invariants hold.
	if ctx.HasVerifiedReadResult {
		return DirectOutcome{Kind: DirectOutcomeAnswer, Text: trimmed}, true
	}

	// Hard block on ungrounded external Hub state claims without a verified read.
	if projectCountClaimRe.MatchString(norm) || externalStateClaimRe.MatchString(norm) || matchesDirectoryStateClaim(norm, ctx.Directory) {
		return failClosed()
	}

	// Closed-set default-deny allowlist gated on transcript intent: every
	// sentence must belong to a closed-set direct self-answer class whose
	// matching question intent is present in ctx.Transcript (presence/hearing,
	// capability self-description, pure arithmetic/time-difference/unit
	// reasoning free of external-state references, or transcript-verified
	// quoted-data restatement). Everything else fails closed to the canonical
	// truthful limitation.
	for _, sent := range sentences {
		if !isAllowedDirectAnswerSentence(sent, ctx.Transcript, ctx.Directory) {
			return failClosed()
		}
	}

	return DirectOutcome{Kind: DirectOutcomeAnswer, Text: trimmed}, true
}

func splitDirectSentences(s string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		part := strings.TrimSpace(cur.String())
		if part != "" {
			out = append(out, part)
		}
		cur.Reset()
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '.' && i > 0 && i+1 < len(s) && s[i-1] >= '0' && s[i-1] <= '9' && s[i+1] >= '0' && s[i+1] <= '9' {
			cur.WriteByte(ch)
			continue
		}
		if ch == '.' || ch == '!' || ch == '?' {
			cur.WriteByte(ch)
			for i+1 < len(s) && (s[i+1] == '.' || s[i+1] == '!' || s[i+1] == '?') {
				i++
				cur.WriteByte(s[i])
			}
			flush()
			continue
		}
		cur.WriteByte(ch)
	}
	flush()
	return out
}

func isAllowedDirectAnswerSentence(sent, transcript string, directory []DirectoryAgent) bool {
	if isAllowedQuotedDataSentence(sent, transcript) {
		return true
	}
	norm := normalizeQuestionBody(strings.TrimRight(strings.TrimSpace(sent), ".!?"))
	if norm == "" {
		return false
	}
	normTranscript := normalizeQuestionBody(strings.TrimRight(strings.TrimSpace(transcript), ".!?"))
	if normTranscript == "" {
		return false
	}
	if isPresenceOrGreetingTranscript(normTranscript) && presenceGreetingSentenceRe.MatchString(norm) {
		return true
	}
	if isCapabilityTranscript(normTranscript) && capabilitySentenceRe.MatchString(norm) {
		return true
	}
	if isPureReasoningTranscript(normTranscript, directory) && isAllowedClosedReasoningSentence(norm) {
		return true
	}
	return false
}

func isPresenceOrGreetingTranscript(normTranscript string) bool {
	return presenceGreetingTranscriptRe.MatchString(normTranscript)
}

func isCapabilityTranscript(normTranscript string) bool {
	return capabilityTranscriptRe.MatchString(normTranscript)
}

func isPureReasoningTranscript(normTranscript string, directory []DirectoryAgent) bool {
	if externalStateTranscriptRe.MatchString(normTranscript) {
		return false
	}
	if transcriptReferencesDirectory(normTranscript, directory) {
		return false
	}
	return reasoningTimeDiffTranscriptRe.MatchString(normTranscript) ||
		reasoningUnitConvTranscriptRe.MatchString(normTranscript) ||
		reasoningMathTranscriptRe.MatchString(normTranscript)
}

func transcriptReferencesDirectory(normTranscript string, directory []DirectoryAgent) bool {
	if len(directory) == 0 {
		return false
	}
	padded := " " + strings.Join(strings.Fields(nonWordRe.ReplaceAllString(foldLabelSeparators(normTranscript), " ")), " ") + " "
	for _, a := range directory {
		for _, label := range []string{a.AgentID, a.DisplayName, a.Project} {
			tok := strings.Join(labelTokens(label), " ")
			if len(tok) >= 3 && strings.Contains(padded, " "+tok+" ") {
				return true
			}
		}
	}
	return false
}

func isAllowedQuotedDataSentence(sent, transcript string) bool {
	matches := quotedLiteralRe.FindAllStringSubmatch(sent, -1)
	if len(matches) != 1 {
		return false
	}
	quotedInner := normalizeQuestionBody(matches[0][1])
	normTranscript := normalizeQuestionBody(transcript)
	if quotedInner == "" || normTranscript == "" || !strings.Contains(normTranscript, quotedInner) {
		return false
	}
	frame := quotedLiteralRe.ReplaceAllString(sent, "<quote>")
	normFrame := normalizeQuestionBody(strings.TrimRight(strings.TrimSpace(frame), ".!?"))
	if hasUnverifiedActionClaim(normFrame) {
		return false
	}
	return quotedDataFrameRe.MatchString(normFrame)
}

func isAllowedClosedReasoningSentence(norm string) bool {
	return reasoningClosedArithmeticRe.MatchString(norm) ||
		reasoningClosedDurationUnitRe.MatchString(norm)
}

// isProjectCountQuery reports whether transcript asks for a project count.
func isProjectCountQuery(transcript string) bool {
	norm := normalizeQuestionBody(transcript)
	if norm == "" {
		return false
	}
	return projectCountQueryRe.MatchString(norm)
}

func isExactProjectCountLimitation(norm string) bool {
	clean := strings.TrimRight(norm, ".")
	switch clean {
	case "i can't check your project count from here",
		"i cannot check your project count from here",
		"i don't have access to your project count",
		"i am unable to check your project count from here":
		return true
	default:
		return false
	}
}

func matchExactGeneralLimitation(norm string) (string, bool) {
	clean := strings.TrimRight(norm, ".")
	switch clean {
	case "i can't check that from here",
		"i cannot check that from here":
		return DirectLimitationText, true
	case "i can't see an earlier answer in this conversation",
		"i cannot see an earlier answer in this conversation":
		return EarlierAnswerUnavailableText, true
	default:
		return "", false
	}
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func containsOpaqueToken(s string) bool {
	for _, tok := range strings.Fields(s) {
		cleaned := strings.Trim(tok, ".,!?;:\"'()[]{}")
		if cleaned == "" {
			continue
		}
		lower := strings.ToLower(cleaned)
		if opaqueUUIDRe.MatchString(lower) || opaqueHexRe.MatchString(lower) {
			return true
		}
	}
	return false
}

func hasUnverifiedActionClaim(norm string) bool {
	scrubbed := negatedSendRe.ReplaceAllString(norm, "no action")
	return clarificationActionClaimRe.MatchString(scrubbed) || directActionClaimRe.MatchString(scrubbed)
}

func matchesDirectoryStateClaim(norm string, directory []DirectoryAgent) bool {
	if len(directory) == 0 {
		return false
	}
	stateSuffixes := []string{
		" is running", " is stopped", " is idle", " is finished", " is done",
		" is completed", " is failed", " is busy", " is working", " is ready",
		" is waiting", " is blocked", " is online", " is offline",
		" was running", " was stopped", " has finished", " has completed", " has failed",
		" said ", " replied ", " responded ", " reported ", " answered ", " finished ", " completed ",
	}
	padded := " " + norm + " "
	for _, a := range directory {
		for _, label := range []string{a.AgentID, a.DisplayName, a.Project} {
			l := strings.ToLower(strings.TrimSpace(label))
			if len(l) < 3 {
				continue
			}
			for _, lf := range []string{l, foldLabelSeparators(l)} {
				if lf == "" {
					continue
				}
				for _, suf := range stateSuffixes {
					if strings.Contains(padded, " "+lf+suf) {
						return true
					}
				}
			}
		}
	}
	return false
}

// CanonicalClarificationText returns a deterministic, speakable clarification
// question for authorized candidates without exposing opaque UUIDs or hex IDs.
func CanonicalClarificationText(candidates []RecipientCandidate) string {
	if len(candidates) < 2 {
		return "Which agent or project did you mean?"
	}
	return canonicalAmbiguousText(candidates)
}

// authorizeClarificationCandidates verifies every candidate against the
// session's authorized directory (Allowed == true), matching by (AgentID,
// Project) and substituting the directory's own canonical AgentID, Project, and
// DisplayName so untrusted candidate labels can never reach spoken output.
// Returns (nil, false) if any candidate is unauthorized/forged or if fewer than
// 2 distinct authorized candidates remain.
func authorizeClarificationCandidates(candidates []RecipientCandidate, directory []DirectoryAgent) ([]RecipientCandidate, bool) {
	if len(candidates) < 2 || len(directory) < 2 {
		return nil, false
	}
	byKey := make(map[string]DirectoryAgent, len(directory))
	for _, a := range directory {
		if !a.Allowed {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(a.AgentID)) + "\x00" + strings.ToLower(strings.TrimSpace(a.Project))
		byKey[key] = a
	}
	out := make([]RecipientCandidate, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		key := strings.ToLower(strings.TrimSpace(c.AgentID)) + "\x00" + strings.ToLower(strings.TrimSpace(c.Project))
		dirEntry, ok := byKey[key]
		if !ok {
			return nil, false
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, RecipientCandidate{
			AgentID:     dirEntry.AgentID,
			Project:     dirEntry.Project,
			DisplayName: dirEntry.DisplayName,
		})
	}
	if len(out) < 2 {
		return nil, false
	}
	return out, true
}

// resolveClarificationCandidates extracts the authorized directory candidates
// referenced by the question body of a validated clarification (discarding any
// lead-in sentence or trailing topic clause) so the Hub can render a
// deterministic canonical question with zero model prose pass-through.
func resolveClarificationCandidates(text string, directory []DirectoryAgent) []RecipientCandidate {
	trimmed := strings.TrimSpace(text)
	if !strings.HasSuffix(trimmed, "?") || len(directory) == 0 {
		return nil
	}
	body := trimmed[:len(trimmed)-1]
	if idx := strings.Index(body, ". "); idx > 0 {
		body = strings.TrimSpace(body[idx+2:])
	}
	norm := normalizeQuestionBody(body)
	if norm == "" {
		return nil
	}

	var authAgents []DirectoryAgent
	for _, a := range directory {
		if a.Allowed {
			authAgents = append(authAgents, a)
		}
	}
	if len(authAgents) < 2 {
		return nil
	}
	entries := buildAuthEntries(authAgents, nil)

	// Extract the choice list from the question body (stripping any stem and
	// trailing topic clause) and match each item to authorized entries.
	choicePart, sharedNoun, _ := extractParaphrasePrefix(norm)
	if choicePart == norm {
		_, _, roleWords := buildClarificationVocab(authAgents, nil)
		if rest, ok := stripClarificationPrefix(norm, roleWords); ok {
			choicePart = rest
		}
	}

	matchedIdx := make(map[int]bool)
	if items, ok := splitDisjunctiveItems(choicePart); ok {
		if last := items[len(items)-1]; !itemMatchesAnyEntry(last, entries) {
			if head, ok := stripTrailingTopicClause(last, directory); ok {
				items[len(items)-1] = head
			}
		}
		if sharedNoun == "" {
			if peeledItems, peeledNoun, ok := peelTrailingSharedNoun(items, entries); ok {
				items = peeledItems
				sharedNoun = peeledNoun
			}
		}
		if sharedNoun == "" {
			a0, p0, paired := parsePairedAlternative(items[0])
			if !paired {
				a0, p0, paired = parseModifierAlternative(items[0], entries)
			}
			if paired && a0 != "" && p0 != "" {
				allRestPureProjects := true
				for _, it := range items[1:] {
					if _, _, p := parsePairedAlternative(it); p {
						allRestPureProjects = false
						break
					}
					if _, _, p := parseModifierAlternative(it, entries); p {
						allRestPureProjects = false
						break
					}
					if !anyEntryMatchesProject(entries, it) || anyEntryMatchesAgent(entries, it) {
						allRestPureProjects = false
						break
					}
				}
				if allRestPureProjects {
					sharedNoun = a0
				}
			}
		}
		for _, rawItem := range items {
			item := strings.TrimSpace(rawItem)
			if item == "" {
				continue
			}
			agentRef, projRef, paired := parsePairedAlternative(item)
			if !paired {
				agentRef, projRef, paired = parseModifierAlternative(item, entries)
			}
			if paired {
				for i, e := range entries {
					if entryMatchesAgent(e, agentRef) && entryMatchesProject(e, projRef) && (sharedNoun == "" || entryMatchesAgent(e, sharedNoun)) {
						matchedIdx[i] = true
					}
				}
			} else if sharedNoun != "" {
				for i, e := range entries {
					if entryMatchesAgent(e, sharedNoun) && entryMatchesProject(e, item) {
						matchedIdx[i] = true
					} else if entryMatchesAgent(e, item) && !entryMatchesProject(e, item) {
						matchedIdx[i] = true
					}
				}
			} else {
				for i, e := range entries {
					if entryMatchesAgent(e, item) || entryMatchesProject(e, item) {
						matchedIdx[i] = true
					}
				}
			}
		}
	}

	// Standalone role routing question (e.g., "Which build agent should I ask?"):
	// match authorized entries sharing that role/display word.
	if len(matchedIdx) < 2 && strings.HasPrefix(norm, "which ") {
		tokens := strings.Fields(norm)
		if len(tokens) >= 3 && tokens[2] == "agent" {
			roleTok := tokens[1]
			for i, e := range entries {
				if entryMatchesAgent(e, roleTok) {
					matchedIdx[i] = true
				}
			}
		}
	}

	if len(matchedIdx) < 2 {
		return nil
	}
	out := make([]RecipientCandidate, 0, len(matchedIdx))
	for i, a := range authAgents {
		if matchedIdx[i] {
			out = append(out, RecipientCandidate{
				AgentID:     a.AgentID,
				Project:     a.Project,
				DisplayName: a.DisplayName,
			})
		}
	}
	return out
}

// IsAllowedDirectClarification reports whether a no-tool DirectReply is a
// bounded whole-question routing clarification grounded in known directory
// choices (or a bounded standalone routing question).
//
// Any multi-sentence input, internal '?', action/send/delivery claim,
// unpaired (agent, project) choice, or invented target is rejected.
func IsAllowedDirectClarification(text string, directory []DirectoryAgent) bool {
	return IsAllowedClarification(text, directory, nil)
}

// IsAllowedClarification is the shared provider-neutral structural
// whole-question allowlist used by both no-tool DirectReply gating
// (candidates == nil) and ToolOutcomeAmbiguous receipts (candidates != nil,
// requiring all candidates to be covered).
func IsAllowedClarification(text string, directory []DirectoryAgent, candidates []RecipientCandidate) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || utf8.RuneCountInString(trimmed) > maxClarificationRunes {
		return false
	}
	if !strings.HasSuffix(trimmed, "?") {
		return false
	}

	// Structural gate: allow either a single question or at most one short
	// neutral lead-in sentence (no action/state claims or opaque IDs) followed
	// by one grounded choice question.
	body := trimmed[:len(trimmed)-1]
	hasLeadIn := false
	if idx := strings.Index(body, ". "); idx > 0 {
		leadIn := strings.TrimSpace(body[:idx])
		rest := strings.TrimSpace(body[idx+2:])
		if leadIn == "" || rest == "" || utf8.RuneCountInString(leadIn) > maxClarificationLeadIn {
			return false
		}
		if strings.ContainsAny(leadIn, "?.!;\r\n—–") || strings.ContainsAny(rest, "?.!;\r\n—–") {
			return false
		}
		if containsOpaqueToken(leadIn) {
			return false
		}
		normLead := normalizeQuestionBody(leadIn)
		if normLead == "" ||
			clarificationActionClaimRe.MatchString(normLead) ||
			directActionClaimRe.MatchString(normLead) ||
			projectCountClaimRe.MatchString(normLead) ||
			externalStateClaimRe.MatchString(normLead) ||
			matchesDirectoryStateClaim(normLead, directory) {
			return false
		}
		body = rest
		hasLeadIn = true
	} else if strings.ContainsAny(body, "?.!;\r\n—–") {
		return false
	}
	norm := normalizeQuestionBody(body)
	if norm == "" {
		return false
	}

	// Hard block on action, send, or delivery claims.
	if clarificationActionClaimRe.MatchString(norm) || directActionClaimRe.MatchString(norm) {
		return false
	}

	requireCandidates := len(candidates) > 0
	agentChoices, projectChoices, roleWords := buildClarificationVocab(directory, candidates)

	// Form A: standalone choice list from known directory/candidate tokens
	// (e.g., "Red or blue?", "build-red or build-blue?").
	if !requireCandidates && matchesChoiceList(norm, projectChoices, nil) {
		return true
	}
	if matchesChoiceList(norm, agentChoices, candidateIDs(candidates)) {
		return true
	}

	// Form B: bounded clarification prefix followed by a known choice list
	// (e.g., "Did you mean build-red in red or build-blue in blue?",
	// "Which build agent should I ask: build-red or build-blue?").
	if rest, ok := stripClarificationPrefix(norm, roleWords); ok {
		if !requireCandidates && matchesChoiceList(rest, projectChoices, nil) {
			return true
		}
		if matchesChoiceList(rest, agentChoices, candidateIDs(candidates)) {
			return true
		}
	}

	// Form C: bounded standalone routing clarification question (no-tool
	// single-sentence DirectReply only; Ambiguous receipts and two-sentence
	// lead-ins must name their choices).
	if !requireCandidates && !hasLeadIn && matchesStandaloneRoutingQuestion(norm, roleWords) {
		return true
	}

	// Form D: provider-neutral grounded complete-alternative paraphrase form
	// enforcing (agent, project) pairing and rejecting invented targets.
	entries := buildAuthEntries(directory, candidates)
	if len(entries) >= 2 && matchesGroundedParaphrase(norm, entries, directory, requireCandidates) {
		return true
	}

	return false
}

func normalizeQuestionBody(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer("’", "'", "‘", "'").Replace(s)
	return multiSpaceRe.ReplaceAllString(s, " ")
}

type authEntry struct {
	agentID     string
	agentFold   string
	project     string
	projectFold string
	display     string
	displayFold string
	role        string
	roleFold    string
}

func buildAuthEntries(directory []DirectoryAgent, candidates []RecipientCandidate) []authEntry {
	dirRoles := make(map[string]string, len(directory))
	for _, a := range directory {
		if !a.Allowed {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(a.AgentID)) + "\x00" + strings.ToLower(strings.TrimSpace(a.Project))
		if r := strings.ToLower(strings.TrimSpace(a.Role)); r != "" {
			dirRoles[key] = r
		}
	}
	mk := func(id, proj, disp, role string) authEntry {
		id = strings.ToLower(strings.TrimSpace(id))
		proj = strings.ToLower(strings.TrimSpace(proj))
		disp = strings.ToLower(strings.TrimSpace(disp))
		role = strings.ToLower(strings.TrimSpace(role))
		return authEntry{
			agentID:     id,
			agentFold:   foldLabelSeparators(id),
			project:     proj,
			projectFold: foldLabelSeparators(proj),
			display:     disp,
			displayFold: foldLabelSeparators(disp),
			role:        role,
			roleFold:    foldLabelSeparators(role),
		}
	}
	if len(candidates) > 0 {
		out := make([]authEntry, 0, len(candidates))
		for _, c := range candidates {
			key := strings.ToLower(strings.TrimSpace(c.AgentID)) + "\x00" + strings.ToLower(strings.TrimSpace(c.Project))
			out = append(out, mk(c.AgentID, c.Project, c.DisplayName, dirRoles[key]))
		}
		return out
	}
	out := make([]authEntry, 0, len(directory))
	for _, a := range directory {
		if !a.Allowed {
			continue
		}
		out = append(out, mk(a.AgentID, a.Project, a.DisplayName, a.Role))
	}
	return out
}

func cleanRef(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "the ")
	s = strings.TrimSpace(s)
	return s
}

func entryMatchesProject(e authEntry, raw string) bool {
	if e.project == "" {
		return false
	}
	p := cleanRef(raw)
	p = strings.TrimPrefix(p, "project ")
	p = strings.TrimSuffix(p, " project")
	p = strings.TrimSpace(p)
	if p == "" {
		return false
	}
	pf := foldLabelSeparators(p)
	return p == e.project || pf == e.projectFold
}

func entryMatchesAgent(e authEntry, raw string) bool {
	a := cleanRef(raw)
	if a == "" {
		return false
	}
	aNoAgent := strings.TrimSpace(strings.TrimSuffix(a, " agent"))
	af := foldLabelSeparators(a)
	afNoAgent := foldLabelSeparators(aNoAgent)

	match := func(val, valFold string) bool {
		if val == "" {
			return false
		}
		return a == val || af == valFold || (aNoAgent != "" && (aNoAgent == val || afNoAgent == valFold))
	}
	return match(e.agentID, e.agentFold) || match(e.display, e.displayFold) || match(e.role, e.roleFold)
}

func parsePairedAlternative(item string) (agentRef, projRef string, ok bool) {
	// Check parenthesized project: "reporter (alpha)"
	if openIdx := strings.LastIndex(item, "("); openIdx > 0 && strings.HasSuffix(item, ")") {
		left := strings.TrimSpace(item[:openIdx])
		right := strings.TrimSpace(item[openIdx+1 : len(item)-1])
		if left != "" && right != "" {
			return left, right, true
		}
	}
	// Check possessive project: "[the] alpha's reporter"
	if idx := strings.Index(item, "'s "); idx > 0 {
		left := strings.TrimSpace(item[:idx])
		right := strings.TrimSpace(item[idx+3:])
		if left != "" && right != "" {
			return right, left, true
		}
	}
	for _, sep := range []string{" in project ", " in the ", " in ", " from project ", " from the ", " from ", " on project ", " on "} {
		if idx := strings.Index(item, sep); idx > 0 {
			left := strings.TrimSpace(item[:idx])
			right := strings.TrimSpace(item[idx+len(sep):])
			if left != "" && right != "" {
				return left, right, true
			}
		}
	}
	return "", "", false
}

// parseModifierAlternative recognizes "[the] <project> <agent>" pairs such as
// "the alpha reporter" or "beta reporter" when both halves match known
// authorized project and agent tokens.
func parseModifierAlternative(item string, entries []authEntry) (agentRef, projRef string, ok bool) {
	tokens := strings.Fields(cleanRef(item))
	if len(tokens) < 2 {
		return "", "", false
	}
	for split := 1; split < len(tokens); split++ {
		projPart := strings.Join(tokens[:split], " ")
		agentPart := strings.Join(tokens[split:], " ")
		if anyEntryMatchesProject(entries, projPart) && anyEntryMatchesAgent(entries, agentPart) {
			return agentPart, projPart, true
		}
	}
	return "", "", false
}

// extractParaphrasePrefix splits an approved question stem from the choice list
// and returns any shared agent/role noun named in the stem (for example
// "reporter" from "which reporter should i ask, alpha or beta").
func extractParaphrasePrefix(norm string) (choicePart string, sharedNoun string, ok bool) {
	// Fixed stems with no embedded agent noun.
	fixedStems := []string{
		"would you like me to send that to",
		"would you like me to send this to",
		"would you like me to send it to",
		"would you like me to reach out to",
		"would you like me to check with",
		"would you like me to message",
		"would you like me to contact",
		"would you like me to notify",
		"would you like me to ask",
		"would you like me to tell",
		"do you want me to send that to",
		"do you want me to send this to",
		"do you want me to send it to",
		"do you want me to reach out to",
		"do you want me to check with",
		"do you want me to message",
		"do you want me to contact",
		"do you want me to notify",
		"do you want me to ask",
		"do you want me to tell",
		"should i send that to",
		"should i send this to",
		"should i send it to",
		"should i reach out to",
		"should i check with",
		"should i message",
		"should i contact",
		"should i notify",
		"should i ask",
		"should i tell",
		"can you clarify whether you mean",
		"could you clarify whether you mean",
		"are you asking about",
		"is that for",
		"which project should i send that to",
		"which project should i send it to",
		"which project should i message",
		"which project should i contact",
		"which project should i ask",
		"which project did you mean",
		"which project do you mean",
		"which project",
		"which agent should i send that to",
		"which agent should i send it to",
		"which agent should i message",
		"which agent should i contact",
		"which agent should i ask",
		"which agent did you mean",
		"which agent do you mean",
		"which agent",
		"which one should i send that to",
		"which one should i send it to",
		"which one should i message",
		"which one should i contact",
		"which one should i ask",
		"which one did you mean",
		"which one do you mean",
		"which one",
		"who should i send that to",
		"who should i send it to",
		"who should i message",
		"who should i contact",
		"who should i ask",
		"who did you mean",
		"who do you mean",
		"would you like",
		"do you want",
		"did you mean",
		"do you mean",
	}
	for _, stem := range fixedStems {
		if rest, matched := trimParaphraseSep(norm, stem); matched {
			return rest, "", true
		}
	}

	// Dynamic "which <noun> [should i ...|did you mean|do you mean|...]" stem.
	if strings.HasPrefix(norm, "which ") {
		afterWhich := strings.TrimSpace(norm[len("which "):])
		verbMarkers := []string{
			" should i send that to",
			" should i send this to",
			" should i send it to",
			" should i reach out to",
			" should i check with",
			" should i message",
			" should i contact",
			" should i notify",
			" should i ask",
			" should i tell",
			" would you like me to check with",
			" would you like me to message",
			" would you like me to contact",
			" would you like me to ask",
			" would you like me to send it to",
			" would you like me to send that to",
			" do you want me to check with",
			" do you want me to message",
			" do you want me to contact",
			" do you want me to ask",
			" do you want me to send it to",
			" do you want me to send that to",
			" did you mean",
			" do you mean",
		}
		for _, vm := range verbMarkers {
			if idx := strings.Index(afterWhich, vm); idx > 0 {
				noun := strings.TrimSpace(afterWhich[:idx])
				afterVerb := afterWhich[idx+len(vm):]
				if rest, matched := trimLeadingSep(afterVerb); matched && noun != "" && len(strings.Fields(noun)) <= 3 {
					if noun == "project" || noun == "agent" || noun == "one" {
						return rest, "", true
					}
					return rest, noun, true
				}
			}
		}
		// "which <noun>: A or B" or "which <noun>, A or B"
		for _, sep := range []string{":", ","} {
			if idx := strings.Index(afterWhich, sep); idx > 0 {
				noun := strings.TrimSpace(afterWhich[:idx])
				rest := strings.TrimSpace(afterWhich[idx+1:])
				if noun != "" && rest != "" && len(strings.Fields(noun)) <= 3 {
					if noun == "project" || noun == "agent" || noun == "one" {
						return rest, "", true
					}
					return rest, noun, true
				}
			}
		}
	}

	return norm, "", false
}

func trimParaphraseSep(norm, stem string) (string, bool) {
	if !strings.HasPrefix(norm, stem) {
		return "", false
	}
	return trimLeadingSep(norm[len(stem):])
}

func trimLeadingSep(rest string) (string, bool) {
	if strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, ",") {
		rest = strings.TrimSpace(rest[1:])
		return rest, rest != ""
	}
	if strings.HasPrefix(rest, " ") {
		rest = strings.TrimSpace(rest)
		return rest, rest != ""
	}
	return "", false
}

func splitDisjunctiveItems(s string) ([]string, bool) {
	idx := strings.LastIndex(s, " or ")
	if idx <= 0 || idx+4 >= len(s) {
		return nil, false
	}
	left := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s[:idx]), ","))
	last := strings.TrimSpace(s[idx+4:])
	if left == "" || last == "" {
		return nil, false
	}
	parts := strings.Split(left, ",")
	items := make([]string, 0, len(parts)+1)
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return nil, false
		}
		items = append(items, p)
	}
	items = append(items, last)
	if len(items) < 2 {
		return nil, false
	}
	return items, true
}

func matchesGroundedParaphrase(norm string, entries []authEntry, directory []DirectoryAgent, requireAllEntries bool) bool {
	choicePart, sharedNoun, _ := extractParaphrasePrefix(norm)
	if sharedNoun != "" && !anyEntryMatchesAgent(entries, sharedNoun) {
		return false
	}
	items, ok := splitDisjunctiveItems(choicePart)
	if !ok {
		return false
	}

	// Allow a bounded trailing subordinate topic clause on the final item
	// (e.g., "Beta if the report is ready" -> "Beta") when the full last item
	// does not already match an entry and the trailing clause is clean.
	if last := items[len(items)-1]; !itemMatchesAnyEntry(last, entries) {
		if head, ok := stripTrailingTopicClause(last, directory); ok {
			items[len(items)-1] = head
		}
	}

	// Trailing shared noun form: "the alpha or beta reporter" -> sharedNoun="reporter", items=["alpha", "beta"].
	if sharedNoun == "" {
		if peeledItems, peeledNoun, ok := peelTrailingSharedNoun(items, entries); ok {
			items = peeledItems
			sharedNoun = peeledNoun
		}
	}

	// Leading paired item with trailing project-only items:
	// "the reporter in alpha or beta" -> item 0 is (reporter, alpha), item 1 inherits sharedNoun="reporter".
	if sharedNoun == "" {
		a0, p0, paired := parsePairedAlternative(items[0])
		if !paired {
			a0, p0, paired = parseModifierAlternative(items[0], entries)
		}
		if paired && a0 != "" && p0 != "" {
			allRestPureProjects := true
			for _, it := range items[1:] {
				if _, _, p := parsePairedAlternative(it); p {
					allRestPureProjects = false
					break
				}
				if _, _, p := parseModifierAlternative(it, entries); p {
					allRestPureProjects = false
					break
				}
				if !anyEntryMatchesProject(entries, it) || anyEntryMatchesAgent(entries, it) {
					allRestPureProjects = false
					break
				}
			}
			if allRestPureProjects {
				sharedNoun = a0
			}
		}
	}

	matchedEntryIdx := make(map[int]bool)
	distinctItems := make(map[string]bool)

	for _, rawItem := range items {
		item := strings.TrimSpace(rawItem)
		if item == "" {
			return false
		}
		var itemMatches []int
		agentRef, projRef, paired := parsePairedAlternative(item)
		if !paired {
			agentRef, projRef, paired = parseModifierAlternative(item, entries)
		}
		if paired {
			// Paired (agent, project) alternative: MUST match an entry with BOTH
			// (and match sharedNoun when the question stem named one).
			for i, e := range entries {
				if entryMatchesAgent(e, agentRef) && entryMatchesProject(e, projRef) && (sharedNoun == "" || entryMatchesAgent(e, sharedNoun)) {
					itemMatches = append(itemMatches, i)
				}
			}
		} else if sharedNoun != "" {
			// Shared agent/role noun with project-only alternative (or explicit agent ID).
			for i, e := range entries {
				if entryMatchesAgent(e, sharedNoun) && entryMatchesProject(e, item) {
					itemMatches = append(itemMatches, i)
				} else if entryMatchesAgent(e, item) && !entryMatchesProject(e, item) {
					itemMatches = append(itemMatches, i)
				}
			}
		} else {
			// Pure project or agent-only alternative.
			for i, e := range entries {
				if entryMatchesAgent(e, item) || entryMatchesProject(e, item) {
					itemMatches = append(itemMatches, i)
				}
			}
		}

		if len(itemMatches) == 0 {
			return false
		}
		normKey := foldLabelSeparators(cleanRef(item))
		if distinctItems[normKey] {
			return false
		}
		distinctItems[normKey] = true
		for _, idx := range itemMatches {
			matchedEntryIdx[idx] = true
		}
	}

	if len(distinctItems) < 2 || len(matchedEntryIdx) < 2 {
		return false
	}
	if requireAllEntries && len(matchedEntryIdx) < len(entries) {
		return false
	}
	return true
}

func itemMatchesAnyEntry(item string, entries []authEntry) bool {
	if agentRef, projRef, paired := parsePairedAlternative(item); paired {
		for _, e := range entries {
			if entryMatchesAgent(e, agentRef) && entryMatchesProject(e, projRef) {
				return true
			}
		}
		return false
	}
	if agentRef, projRef, paired := parseModifierAlternative(item, entries); paired {
		for _, e := range entries {
			if entryMatchesAgent(e, agentRef) && entryMatchesProject(e, projRef) {
				return true
			}
		}
		return false
	}
	return anyEntryMatchesProject(entries, item) || anyEntryMatchesAgent(entries, item)
}

func stripTrailingTopicClause(lastItem string, directory []DirectoryAgent) (string, bool) {
	connectors := []string{" if ", " whether ", " about ", " for ", " to "}
	bestIdx := -1
	for _, conn := range connectors {
		if idx := strings.Index(lastItem, conn); idx > 0 {
			if bestIdx == -1 || idx < bestIdx {
				bestIdx = idx
			}
		}
	}
	if bestIdx <= 0 {
		return "", false
	}
	head := strings.TrimSpace(lastItem[:bestIdx])
	tail := strings.TrimSpace(lastItem[bestIdx:])
	if head == "" || tail == "" || len(strings.Fields(tail)) > 12 {
		return "", false
	}
	if clarificationActionClaimRe.MatchString(tail) || directActionClaimRe.MatchString(tail) || containsOpaqueToken(tail) {
		return "", false
	}
	// Reject trailing clauses that introduce an unauthorized directory target.
	paddedTail := " " + strings.Join(strings.Fields(nonWordRe.ReplaceAllString(foldLabelSeparators(tail), " ")), " ") + " "
	for _, a := range directory {
		if a.Allowed {
			continue
		}
		for _, label := range []string{a.AgentID, a.DisplayName, a.Project} {
			tok := strings.Join(labelTokens(label), " ")
			if tok != "" && strings.Contains(paddedTail, " "+tok+" ") {
				return "", false
			}
		}
	}
	return head, true
}

func peelTrailingSharedNoun(items []string, entries []authEntry) ([]string, string, bool) {
	if len(items) < 2 {
		return nil, "", false
	}
	// Earlier items must all be pure projects.
	for _, it := range items[:len(items)-1] {
		if !anyEntryMatchesProject(entries, it) {
			return nil, "", false
		}
	}
	lastTokens := strings.Fields(cleanRef(items[len(items)-1]))
	if len(lastTokens) < 2 {
		return nil, "", false
	}
	// Try splitting last item into "<project> <noun>" (project prefix of 1..len-1 tokens).
	for split := 1; split < len(lastTokens); split++ {
		projPart := strings.Join(lastTokens[:split], " ")
		nounPart := strings.Join(lastTokens[split:], " ")
		if anyEntryMatchesProject(entries, projPart) && anyEntryMatchesAgent(entries, nounPart) {
			out := make([]string, len(items))
			copy(out, items[:len(items)-1])
			out[len(items)-1] = projPart
			return out, nounPart, true
		}
	}
	return nil, "", false
}

func anyEntryMatchesProject(entries []authEntry, raw string) bool {
	for _, e := range entries {
		if entryMatchesProject(e, raw) {
			return true
		}
	}
	return false
}

func anyEntryMatchesAgent(entries []authEntry, raw string) bool {
	for _, e := range entries {
		if entryMatchesAgent(e, raw) {
			return true
		}
	}
	return false
}

// AmbiguousTranscriptFallback returns a deterministic, speakable clarification
// question ONLY for verified text turns (non-empty transcript) that explicitly
// target multiple authorized agents in directory without expressing a
// withdrawal/cancellation. Audio-only turns must pass empty transcript and
// always fail closed to "" (quiet NoDispatchOutcomeText).
func AmbiguousTranscriptFallback(transcript string, directory []DirectoryAgent) string {
	trimmed := strings.TrimSpace(transcript)
	if trimmed == "" || len(directory) < 2 {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if withdrawalTranscriptRe.MatchString(lower) {
		return ""
	}
	padded := " " + strings.Join(strings.Fields(nonWordRe.ReplaceAllString(foldLabelSeparators(lower), " ")), " ") + " "

	var matched []RecipientCandidate
	seen := make(map[string]bool)
	for _, a := range directory {
		if !a.Allowed {
			continue
		}
		// If the transcript already names this agent's project, it is not
		// project-ambiguous on that token alone.
		hit := false
		for _, label := range []string{a.DisplayName, a.Role, a.AgentID} {
			tok := strings.Join(labelTokens(label), " ")
			if tok != "" && strings.Contains(padded, " "+tok+" ") {
				hit = true
				break
			}
		}
		if !hit {
			continue
		}
		key := a.AgentID + "\x00" + a.Project
		if seen[key] {
			continue
		}
		seen[key] = true
		matched = append(matched, RecipientCandidate{
			AgentID:     a.AgentID,
			Project:     a.Project,
			DisplayName: a.DisplayName,
		})
	}
	if len(matched) < 2 {
		return ""
	}
	// If the transcript already specifies exactly one matched candidate's project, do not emit fallback.
	projHits := 0
	for _, c := range matched {
		p := strings.Join(labelTokens(c.Project), " ")
		if p != "" && strings.Contains(padded, " "+p+" ") {
			projHits++
		}
	}
	if projHits == 1 {
		return ""
	}
	return CanonicalReceiptText(ToolResultMessage{
		Outcome:    ToolOutcomeAmbiguous,
		Candidates: matched,
	})
}

func buildClarificationVocab(directory []DirectoryAgent, candidates []RecipientCandidate) (agentChoices []string, projectChoices []string, roleWords map[string]bool) {
	agentSet := make(map[string]bool)
	projSet := make(map[string]bool)
	roleWords = make(map[string]bool)

	addAgent := func(agentID, project, displayName, role string) {
		id := strings.ToLower(strings.TrimSpace(agentID))
		proj := strings.ToLower(strings.TrimSpace(project))
		disp := strings.ToLower(strings.TrimSpace(displayName))
		r := strings.ToLower(strings.TrimSpace(role))

		if id != "" {
			agentSet[id] = true
			if proj != "" {
				agentSet[fmt.Sprintf("%s in %s", id, proj)] = true
				agentSet[fmt.Sprintf("%s in project %s", id, proj)] = true
				agentSet[fmt.Sprintf("%s (%s)", id, proj)] = true
			}
		}
		if disp != "" {
			agentSet[disp] = true
			if proj != "" {
				agentSet[fmt.Sprintf("%s in %s", disp, proj)] = true
				agentSet[fmt.Sprintf("%s in project %s", disp, proj)] = true
				agentSet[fmt.Sprintf("%s (%s)", disp, proj)] = true
			}
		}
		if proj != "" {
			projSet[proj] = true
			projSet["project "+proj] = true
			projSet["the "+proj+" project"] = true
		}
		if r != "" && roleWordRe.MatchString(r) {
			roleWords[r] = true
		}
		// Hub directory wiring leaves Role blank and populates DisplayName;
		// collect single-word lowercase DisplayName tokens as role words so
		// blank-Role entries stay routable even when another entry carries Role.
		if disp != "" && roleWordRe.MatchString(disp) {
			roleWords[disp] = true
		}
	}

	if len(candidates) > 0 {
		for _, c := range candidates {
			addAgent(c.AgentID, c.Project, c.DisplayName, "")
		}
		for _, a := range directory {
			if !a.Allowed {
				continue
			}
			r := strings.ToLower(strings.TrimSpace(a.Role))
			if r != "" && roleWordRe.MatchString(r) {
				roleWords[r] = true
			}
			d := strings.ToLower(strings.TrimSpace(a.DisplayName))
			if d != "" && roleWordRe.MatchString(d) {
				roleWords[d] = true
			}
		}
	} else {
		for _, a := range directory {
			if !a.Allowed {
				continue
			}
			addAgent(a.AgentID, a.Project, a.DisplayName, a.Role)
		}
	}

	for k := range agentSet {
		agentChoices = append(agentChoices, k)
	}
	for k := range projSet {
		projectChoices = append(projectChoices, k)
	}
	return agentChoices, projectChoices, roleWords
}

func candidateIDs(candidates []RecipientCandidate) []string {
	if len(candidates) == 0 {
		return nil
	}
	ids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if id := strings.ToLower(strings.TrimSpace(c.AgentID)); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// matchesChoiceList checks whether s is an "A or B" (or "A, B, or C") list of
// at least 2 distinct items where every item exactly matches a known choice.
// When requiredIDs is non-empty, every required ID must appear in the matched items.
func matchesChoiceList(s string, knownChoices []string, requiredIDs []string) bool {
	if len(knownChoices) < 2 || !strings.Contains(s, " or ") {
		return false
	}
	choiceSet := make(map[string]bool, len(knownChoices))
	for _, c := range knownChoices {
		choiceSet[c] = true
	}

	items, ok := splitDisjunctiveItems(s)
	if !ok {
		return false
	}

	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if !choiceSet[item] {
			return false
		}
		seen[item] = true
	}
	if len(seen) < 2 {
		return false
	}

	for _, reqID := range requiredIDs {
		found := false
		for _, item := range items {
			if item == reqID || strings.HasPrefix(item, reqID+" ") {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func stripClarificationPrefix(norm string, roleWords map[string]bool) (string, bool) {
	prefixes := []string{
		"did you mean",
		"do you mean",
		"which agent should i ask",
		"which agent should i contact",
		"which agent should i message",
		"which agent should i send it to",
		"which agent should i send that to",
		"which agent did you mean",
		"which agent",
		"which project should i ask",
		"which project should i contact",
		"which project should i send it to",
		"which project should i send that to",
		"which project did you mean",
		"which project",
		"should i ask",
		"should i contact",
		"should i message",
		"should i send it to",
		"should i send that to",
	}
	for _, p := range prefixes {
		if rest, ok := trimPrefixWithSep(norm, p); ok {
			return rest, true
		}
	}
	// Also support "which <role> agent ..." for roles present in the directory
	// (or single alphabetic role token like "build").
	if strings.HasPrefix(norm, "which ") {
		tokens := strings.Fields(norm)
		if len(tokens) >= 3 && tokens[2] == "agent" && isKnownOrSimpleRole(tokens[1], roleWords) {
			roleBase := "which " + tokens[1] + " agent"
			roleSuffixes := []string{
				roleBase + " should i ask",
				roleBase + " should i contact",
				roleBase + " should i message",
				roleBase + " should i send it to",
				roleBase + " should i send that to",
				roleBase + " did you mean",
				roleBase,
			}
			for _, p := range roleSuffixes {
				if rest, ok := trimPrefixWithSep(norm, p); ok {
					return rest, true
				}
			}
		}
	}
	return "", false
}

func trimPrefixWithSep(norm, prefix string) (string, bool) {
	if !strings.HasPrefix(norm, prefix) {
		return "", false
	}
	rest := norm[len(prefix):]
	if strings.HasPrefix(rest, ":") {
		rest = strings.TrimSpace(rest[1:])
		return rest, rest != ""
	}
	if strings.HasPrefix(rest, " ") {
		rest = strings.TrimSpace(rest)
		return rest, rest != ""
	}
	return "", false
}

func matchesStandaloneRoutingQuestion(norm string, roleWords map[string]bool) bool {
	exact := []string{
		"which project",
		"which project did you mean",
		"which project should i ask",
		"which project should i contact",
		"which project should i send it to",
		"which project should i send that to",
		"which agent",
		"which agent did you mean",
		"which agent should i ask",
		"which agent should i contact",
		"which agent should i message",
		"which agent should i send it to",
		"which agent should i send that to",
		"who should i ask",
		"who should i contact",
		"who should i message",
		"who should i send it to",
		"who should i send that to",
		"which one",
		"which one did you mean",
		"which one should i ask",
		"which one should i contact",
	}
	for _, cand := range exact {
		if norm == cand {
			return true
		}
	}
	if strings.HasPrefix(norm, "which ") {
		tokens := strings.Fields(norm)
		if len(tokens) >= 3 && tokens[2] == "agent" && isKnownOrSimpleRole(tokens[1], roleWords) {
			roleBase := "which " + tokens[1] + " agent"
			roleExact := []string{
				roleBase,
				roleBase + " did you mean",
				roleBase + " should i ask",
				roleBase + " should i contact",
				roleBase + " should i message",
				roleBase + " should i send it to",
				roleBase + " should i send that to",
			}
			for _, cand := range roleExact {
				if norm == cand {
					return true
				}
			}
		}
	}
	return false
}

func isKnownOrSimpleRole(word string, roleWords map[string]bool) bool {
	if roleWords[word] {
		return true
	}
	if len(roleWords) == 0 && roleWordRe.MatchString(word) {
		return true
	}
	return false
}

// EnforceReceiptInvariant validates provider-generated spoken text against the
// Hub's authoritative ToolResultMessage using constrained canonical responses
// derived strictly from the Hub receipt.
func EnforceReceiptInvariant(receipt ToolResultMessage, providerText string) (text string, overridden bool) {
	text, reason := EnforceReceiptInvariantReason(receipt, providerText)
	return text, reason != ""
}

// EnforceReceiptInvariantReason behaves like EnforceReceiptInvariant but
// reports a closed, content-free InvariantReason instead of a boolean. The
// reason is empty when providerText is accepted.
func EnforceReceiptInvariantReason(receipt ToolResultMessage, providerText string) (text string, reason InvariantReason) {
	return EnforceReceiptInvariantWithDirectory(receipt, providerText, nil)
}

// EnforceReceiptInvariantWithDirectory validates providerText against receipt
// using the session's authorized directory for destination-conflict checks.
func EnforceReceiptInvariantWithDirectory(receipt ToolResultMessage, providerText string, directory []DirectoryAgent) (string, InvariantReason) {
	trimmed := strings.TrimSpace(providerText)
	canonical := CanonicalReceiptText(receipt)
	if trimmed == "" {
		return canonical, InvariantReasonEmptyTranscript
	}

	switch receipt.Outcome {
	case ToolOutcomeAccepted:
		if reason := acceptedConflictReason(receipt, trimmed, directory); reason != "" {
			return canonical, reason
		}
		return trimmed, ""

	case ToolOutcomeDenied:
		if matchesDeniedCanonical(receipt, trimmed) {
			return trimmed, ""
		}
		return canonical, InvariantReasonDeniedNonCanonical

	case ToolOutcomeUnknown:
		if matchesUnknownCanonical(receipt, trimmed) {
			return trimmed, ""
		}
		return canonical, InvariantReasonUnknownNonCanonical

	case ToolOutcomeAmbiguous:
		if matchesAmbiguousCanonical(receipt, trimmed, directory) {
			return trimmed, ""
		}
		return canonical, InvariantReasonAmbiguousNonCanonical

	default:
		return canonical, InvariantReasonUnsupportedOutcome
	}
}

// foldLabelSeparators maps label separators to spaces so spoken labels
// ("voice mode pm") compare equal to their written form ("voice-mode-pm").
func foldLabelSeparators(s string) string {
	s = strings.NewReplacer("-", " ", "_", " ").Replace(s)
	return multiSpaceRe.ReplaceAllString(strings.TrimSpace(s), " ")
}

func normalizeSentence(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimRight(s, ".!")
	s = strings.TrimSpace(s)
	return multiSpaceRe.ReplaceAllString(s, " ")
}

func matchesDeniedCanonical(receipt ToolResultMessage, providerText string) bool {
	norm := normalizeSentence(providerText)
	target := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	if target == "" {
		target = "that agent"
	}
	reason := normalizeSentence(receipt.Reason)
	allowed := []string{
		fmt.Sprintf("cannot send to %s: permission denied", target),
		fmt.Sprintf("cannot send to %s", target),
		fmt.Sprintf("i cannot send to %s: permission denied", target),
		fmt.Sprintf("i cannot send that to %s because permission was denied", target),
		fmt.Sprintf("permission denied for %s", target),
	}
	if reason != "" {
		allowed = append(allowed, fmt.Sprintf("cannot send to %s: %s", target, reason))
	}
	for _, cand := range allowed {
		if norm == cand {
			return true
		}
	}
	return false
}

func matchesUnknownCanonical(receipt ToolResultMessage, providerText string) bool {
	norm := normalizeSentence(providerText)
	target := strings.ToLower(strings.TrimSpace(receipt.Recipient))
	if target == "" {
		target = "that request"
	}
	allowed := []string{
		fmt.Sprintf("delivery status for %s is unconfirmed. it may or may not have been sent", target),
		fmt.Sprintf("delivery status for %s is unconfirmed", target),
		fmt.Sprintf("delivery status for %s is unknown", target),
		"delivery unconfirmed. it may or may not have been sent",
		"delivery unconfirmed",
	}
	for _, cand := range allowed {
		if norm == cand {
			return true
		}
	}
	return false
}

func matchesAmbiguousCanonical(receipt ToolResultMessage, providerText string, directory []DirectoryAgent) bool {
	if len(receipt.Candidates) < 2 {
		return false
	}
	return IsAllowedClarification(providerText, directory, receipt.Candidates)
}

func isOpaqueLabel(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return true
	}
	if opaqueUUIDRe.MatchString(lower) || opaqueHexRe.MatchString(lower) {
		return true
	}
	return false
}

func speakableCandidateLabel(c RecipientCandidate) string {
	if disp := strings.TrimSpace(c.DisplayName); disp != "" && !isOpaqueLabel(disp) {
		return disp
	}
	if id := strings.TrimSpace(c.AgentID); id != "" && !isOpaqueLabel(id) {
		return id
	}
	return ""
}

// CanonicalReceiptText returns the deterministic, speakable fallback text for
// receipt. For ambiguous outcomes with indistinguishable or opaque labels
// across distinct projects, it asks for the project without reading opaque IDs.
func CanonicalReceiptText(receipt ToolResultMessage) string {
	switch receipt.Outcome {
	case ToolOutcomeAccepted:
		if receipt.Project != "" {
			return fmt.Sprintf("Sent to %s in project %s.", receipt.Recipient, receipt.Project)
		}
		return fmt.Sprintf("Sent to %s.", receipt.Recipient)

	case ToolOutcomeAmbiguous:
		return canonicalAmbiguousText(receipt.Candidates)

	case ToolOutcomeDenied:
		target := receipt.Recipient
		if target == "" {
			target = "that agent"
		}
		if receipt.Reason != "" {
			return fmt.Sprintf("Cannot send to %s: %s.", target, receipt.Reason)
		}
		return fmt.Sprintf("Cannot send to %s: permission denied.", target)

	case ToolOutcomeUnknown:
		target := receipt.Recipient
		if target == "" {
			target = "that request"
		}
		return fmt.Sprintf("Delivery status for %s is unconfirmed. It may or may not have been sent.", target)

	default:
		return "Unable to confirm delivery status with the hub."
	}
}

func canonicalAmbiguousText(candidates []RecipientCandidate) string {
	if len(candidates) >= 2 {
		// Check whether all candidates have distinct speakable projects.
		projSet := make(map[string]bool, len(candidates))
		projects := make([]string, 0, len(candidates))
		allDistinctProjects := true
		for _, c := range candidates {
			p := strings.TrimSpace(c.Project)
			if p == "" || isOpaqueLabel(p) || projSet[strings.ToLower(p)] {
				allDistinctProjects = false
				break
			}
			projSet[strings.ToLower(p)] = true
			projects = append(projects, p)
		}

		if allDistinctProjects {
			// Check for shared DisplayName (e.g., "Reporter" in alpha & beta).
			sharedDisp := strings.TrimSpace(candidates[0].DisplayName)
			allSameDisp := sharedDisp != "" && !isOpaqueLabel(sharedDisp)
			anyOpaque := false
			for _, c := range candidates {
				if !strings.EqualFold(strings.TrimSpace(c.DisplayName), sharedDisp) {
					allSameDisp = false
				}
				if speakableCandidateLabel(c) == "" {
					anyOpaque = true
				}
			}
			if allSameDisp {
				return fmt.Sprintf("Which %s did you mean: %s?", sharedDisp, strings.Join(projects, " or "))
			}
			if anyOpaque {
				return fmt.Sprintf("Which project did you mean: %s?", strings.Join(projects, " or "))
			}
		}
	}

	names := make([]string, 0, len(candidates))
	for _, c := range candidates {
		label := speakableCandidateLabel(c)
		if label == "" {
			label = "agent"
		}
		if c.Project != "" && !isOpaqueLabel(c.Project) {
			names = append(names, fmt.Sprintf("%s (%s)", label, c.Project))
		} else {
			names = append(names, label)
		}
	}
	return fmt.Sprintf("Which agent should I contact: %s?", strings.Join(names, " or "))
}

// IsCueRequest reports whether refID/text represents a local non-verbal cue
// that should be rendered deterministically without an upstream call.
func IsCueRequest(refID, text string) bool {
	if strings.EqualFold(strings.TrimSpace(text), "cue") {
		return true
	}
	for _, prefix := range []string{"arrival_cue_", "queued_cue_", "return_catchup_cue", "waiting_cue_"} {
		if strings.HasPrefix(refID, prefix) {
			return true
		}
	}
	return false
}

// GenerateWaitingCuePCM produces a short, deterministic, non-verbal PCM16
// waiting/arrival cue frame for the requested AudioFormat (440 Hz soft chime
// with linear fade-in/fade-out). Zero verbal claims, zero network calls.
func GenerateWaitingCuePCM(format AudioFormat) []byte {
	if err := format.Validate(); err != nil {
		format = DefaultAudioFormat()
	}
	samples := format.SamplesPerFrame()
	if samples <= 0 {
		samples = DefaultAudioFormat().SamplesPerFrame()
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

// FramePCM16 slices raw PCM16 bytes into exact format.BytesPerFrame() frames,
// zero-padding the final frame if partial and clamping each frame within
// MaxAudioFramePayloadBytes. Fails closed with ErrSpeechUnavailable when raw
// is empty rather than fabricating synthetic counter frames.
func FramePCM16(raw []byte, format AudioFormat) ([][]byte, error) {
	if len(raw) == 0 {
		return nil, ErrSpeechUnavailable
	}
	if err := format.Validate(); err != nil {
		return nil, fmt.Errorf("voice provider: invalid audio format: %w", err)
	}
	frameBytes := format.BytesPerFrame()
	if frameBytes <= 0 || frameBytes > MaxAudioFramePayloadBytes {
		return nil, fmt.Errorf("voice provider: unsupported frame byte size %d", frameBytes)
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
	return frames, nil
}
