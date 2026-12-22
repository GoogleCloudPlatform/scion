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
	"regexp"
	"strings"
)

// Accepted-send confirmations are accepted by default. Only two targeted
// checks reject them: a false outcome claim and a clear destination conflict.
// Dense identifier handling (hashes, UUIDs) is deliberately out of scope here.

var nonWordRe = regexp.MustCompile(`[^a-z0-9' ]+`)

var (
	// falseOutcomeRes match wording that contradicts an accepted receipt or
	// claims more than acceptance establishes. Input is lowercased with
	// typographic apostrophes folded.
	falseOutcomeRes = []*regexp.Regexp{
		// Negated or failed delivery: "not sent", "couldn't send", "failed to deliver".
		regexp.MustCompile(`(?:\b(?:not|never|cannot|unable to|failed to|fail to)\b|n't\b)[^.!?;]{0,40}\b(?:sent|send|sending|deliver\w*|dispatch\w*|go through|gone through|went through|go out|went out|goes out|reach\w*|get through|got through)\b`),
		regexp.MustCompile(`\b(?:failed|failure|error|denied|refused|rejected|blocked|unsent|unconfirmed|unknown status)\b`),
		regexp.MustCompile(`\bstatus (?:is |was )?unknown\b`),
		// Other outcomes.
		regexp.MustCompile(`\b(?:queued|queuing|queueing|pending|delayed|bounced|cancel(?:l)?ed|cancel(?:l)?ing|recalled|retracted|on hold)\b`),
		// Claims beyond acceptance.
		regexp.MustCompile(`\b(?:read|saw|seen|looked at|opened|viewed|reviewed|received|replied|answered|responded|acknowledged|confirmed|working on)\b`),
	}

	// futureNotifyRe matches a promise to report later ("I'll let you know when
	// they reply / read it"), which is not a claim that it already happened.
	futureNotifyRe = regexp.MustCompile(`\bi(?:'ll| will| shall) (?:let you know|tell you|notify you|update you) (?:when|once|as soon as|if) (?:they|he|she|it|the agent|someone) (?:reply|replies|read|reads|respond|responds|get back|gets back|see|sees)(?: it| that| this)?\b`)

	projectClauseRe = regexp.MustCompile(`\bin (?:the )?project ([a-z0-9][a-z0-9_-]*(?: [a-z0-9_-]+)*?)(?:$|[,.;!?]| (?:and|with|about|for|so|but|now|right)\b)|\bin the ([a-z0-9][a-z0-9_-]*(?: [a-z0-9_-]+)*?) project\b`)
	// targetClauseRe captures the words after "to" up to a boundary word.
	targetClauseRe = regexp.MustCompile(`\b(?:sent|send|sending|message[d]?|passed|pass|forwarded|forward|relayed|relay|routed|route|delivered|deliver|dispatched|dispatch)\b[^.!?;]{0,40}?\bto ((?:[a-z0-9_-]+ ?){1,6})`)

	targetStopWords = map[string]bool{
		"in": true, "to": true, "for": true, "about": true, "with": true, "and": true, "so": true, "but": true,
		"on": true, "at": true, "right": true, "now": true, "just": true, "as": true, "if": true,
		"because": true, "when": true, "which": true, "that": true, "please": true, "along": true,
		"already": true, "shortly": true, "directly": true, "again": true, "too": true, "earlier": true,
	}
	targetFillerWords = map[string]bool{
		"the": true, "a": true, "an": true, "agent": true, "team": true, "project": true,
		"my": true, "our": true, "your": true, "their": true,
	}
	targetPronouns = map[string]bool{
		"them": true, "him": true, "her": true, "it": true, "you": true, "me": true, "us": true,
		"there": true, "they": true, "whoever": true, "someone": true, "everyone": true,
	}
)

func normalizeSpoken(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("’", "'", "‘", "'").Replace(s)
	return foldLabelSeparators(s)
}

func labelTokens(s string) []string {
	return strings.Fields(normalizeSpoken(s))
}

// acceptedConflictReason returns a closed reason when providerText contradicts
// the accepted receipt, or "" when the confirmation is acceptable. It never
// returns or logs transcript content.
func acceptedConflictReason(receipt ToolResultMessage, providerText string, directory []DirectoryAgent) InvariantReason {
	text := strings.ToLower(strings.NewReplacer("’", "'", "‘", "'").Replace(providerText))
	for _, phrase := range []string{"don't worry", "do not worry", "not to worry"} {
		text = strings.ReplaceAll(text, phrase, "")
	}
	text = futureNotifyRe.ReplaceAllString(text, "")
	for _, re := range falseOutcomeRes {
		if re.MatchString(text) {
			return InvariantReasonFalseOutcomeClaim
		}
	}
	folded := foldLabelSeparators(text)
	if projectConflict(receipt, folded, directory) {
		return InvariantReasonProjectMismatch
	}
	if recipientConflict(receipt, folded, directory) {
		return InvariantReasonRecipientMismatch
	}
	return ""
}

func projectConflict(receipt ToolResultMessage, folded string, directory []DirectoryAgent) bool {
	want := normalizeSpoken(strings.TrimSpace(receipt.Project))
	if m := projectClauseRe.FindStringSubmatch(folded); m != nil {
		named := m[1]
		if named == "" {
			named = m[2]
		}
		named = strings.TrimSpace(named)
		if named != "" {
			return want == "" || normalizeSpoken(named) != want
		}
	}
	// Also catch short project clauses ("Reporter in Alpha") when another
	// directory project distinct from receipt.Project is explicitly named.
	if len(directory) > 0 {
		padded := " " + strings.Join(strings.Fields(nonWordRe.ReplaceAllString(foldLabelSeparators(folded), " ")), " ") + " "
		seen := make(map[string]bool)
		for _, a := range directory {
			p := normalizeSpoken(strings.TrimSpace(a.Project))
			if p == "" || p == want || seen[p] {
				continue
			}
			seen[p] = true
			if strings.Contains(padded, " in "+p+" ") || strings.Contains(padded, " in the "+p+" ") {
				return true
			}
		}
	}
	return false
}

func recipientConflict(receipt ToolResultMessage, folded string, directory []DirectoryAgent) bool {
	recip := labelTokens(receipt.Recipient)
	known := map[string]bool{}
	for _, t := range recip {
		known[t] = true
	}
	for _, t := range labelTokens(receipt.Project) {
		known[t] = true
	}

	// Recognize the resolved recipient's own DisplayName tokens so same-name
	// display-name confirmations (e.g., "Reporter in Beta" for reporter-beta)
	// pass when qualified or disambiguated by project.
	var ownDisplayName string
	for _, a := range directory {
		if a.AgentID == receipt.Recipient && (receipt.Project == "" || a.Project == receipt.Project) {
			for _, t := range labelTokens(a.DisplayName) {
				known[t] = true
			}
			ownDisplayName = strings.Join(labelTokens(a.DisplayName), " ")
			break
		}
	}

	if m := targetClauseRe.FindStringSubmatch(folded); m != nil {
		var named []string
		for _, w := range strings.Fields(m[1]) {
			if targetStopWords[w] {
				break
			}
			named = append(named, w)
		}
		if len(named) > 0 && !targetPronouns[named[0]] {
			for _, w := range named {
				if targetFillerWords[w] {
					continue
				}
				if !known[w] {
					return true
				}
			}
		}
	}

	// A different authorized agent named in full is a destination conflict,
	// except when it shares the resolved recipient's own DisplayName (wrong
	// project is caught separately by projectConflict).
	own := strings.Join(recip, " ")
	// Punctuation becomes spaces so a name in sentence-final position
	// ("I told build-red.") is still found.
	padded := " " + strings.Join(strings.Fields(nonWordRe.ReplaceAllString(foldLabelSeparators(folded), " ")), " ") + " "
	for _, a := range directory {
		if a.AgentID == receipt.Recipient && a.Project == receipt.Project {
			continue
		}
		for _, label := range []string{a.AgentID, a.DisplayName} {
			name := strings.Join(labelTokens(label), " ")
			if name == "" || name == own || strings.Contains(" "+own+" ", " "+name+" ") {
				continue
			}
			if ownDisplayName != "" && (name == ownDisplayName || strings.Contains(" "+ownDisplayName+" ", " "+name+" ")) {
				continue
			}
			if strings.Contains(padded, " "+name+" ") {
				return true
			}
		}
	}
	return false
}
