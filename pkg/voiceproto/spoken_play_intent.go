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

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/catalog"
)

// SpokenPlayIntentKind classifies a trusted user transcript that asks to list,
// select, or play pending replies by voice.
type SpokenPlayIntentKind int

const (
	// SpokenPlayList asks what replies are pending ("any replies?").
	SpokenPlayList SpokenPlayIntentKind = iota + 1
	// SpokenPlayPending plays the pending reply directly ("read my pending
	// reply"); with several pending replies it presents the list instead.
	SpokenPlayPending
	// SpokenPlayIt plays the single offered reply ("play it").
	SpokenPlayIt
	// SpokenPlayOrdinal plays the Nth entry of the last presented list.
	SpokenPlayOrdinal
	// SpokenPlaySender plays the entry from a named sender in the last
	// presented list.
	SpokenPlaySender
	// SpokenPlayUpdatesNav navigates the user to the proactive Updates surface
	// ("read pending updates", "any updates?"). It never selects, opens, reads,
	// or plays any item and never mutates reply or update state.
	SpokenPlayUpdatesNav
)

// SpokenPlayIntent is a parsed spoken playback request.
type SpokenPlayIntent struct {
	Kind SpokenPlayIntentKind
	// Ordinal is 1-based; -1 selects the last presented entry.
	Ordinal int
	// Sender is the normalized sender name as spoken.
	Sender string
	// Project is the optional normalized project name when qualified by project.
	Project string
	// Full requests the explicit full read rather than the summary.
	Full bool
}

var (
	spokenLeadRe  = regexp.MustCompile(`^(?:(?:please|ok|okay|hey|um|uh|so|and) )+`)
	spokenTrailRe = regexp.MustCompile(`(?: please| now)+$`)

	spokenUpdatesNavRe = regexp.MustCompile(
		`^(?:` +
			`(?:do i have |have i got |are there )?any (?:new |pending |unread |unheard |waiting )?updates?(?: for me| waiting| pending)?` +
			`|what (?:new |pending |unread )?updates? do i have` +
			`|(?:check|list|show|open) (?:my )?(?:new |pending |unread )?updates?` +
			`|(?:play|read|read out|read me) (?:my )?(?:new |pending |unread |unheard )?updates?(?: to me)?` +
			`)$`)

	spokenListRe = regexp.MustCompile(
		`^(?:` +
			`(?:do i have |have i got |are there )?any (?:new |pending |unheard |waiting )?repl(?:y|ies)(?: for me| waiting| pending)?` +
			`|what (?:pending )?replies do i have` +
			`|(?:check|list) (?:my )?(?:pending )?replies` +
			`)$`)
	spokenPendingRe    = regexp.MustCompile(`^(?:play|read|read out|read me) my (?:pending |unheard )?repl(?:y|ies)(?: to me)?$`)
	spokenItRe         = regexp.MustCompile(`^(?:play|read) (?:it|that|that one|this one)(?: to me| out loud| out)?$|^read it (?:out )?to me$`)
	spokenFullRe       = regexp.MustCompile(`^(?:read|play) (?:it|that|the (?:reply|one|thing|message)) (?:all|in full)$|^(?:read|play) (?:me )?the (?:full|whole|entire) (?:reply|one|thing|message)$|^read (?:it|that) all$`)
	spokenOrdRe        = regexp.MustCompile(`^(?:play|read) (?:me )?the (first|second|third|fourth|fifth|sixth|seventh|eighth|ninth|tenth|eleventh|twelfth|last|1st|2nd|3rd|4th|5th|6th|7th|8th|9th|10th|11th|12th) (?:one|reply)(?: to me)?$`)
	spokenFromRe       = regexp.MustCompile(`^(?:play|read) (?:me )?the (?:(full|whole|entire) )?(?:one|reply|message) from ([\p{L}\p{N}][\p{L}\p{N} ._-]*?)(?: (in full|all))?(?: to me)?$`)
	spokenPossRe       = regexp.MustCompile(`^(?:play|read) (?:me )?([\p{L}\p{N}][\p{L}\p{N} ._-]*?)'s (?:(full|whole|entire) )?(?:one|reply|message)(?: (in full|all))?(?: to me)?$`)
	spokenSenderProjRe = regexp.MustCompile(`^([\p{L}\p{N}][\p{L}\p{N} ._-]*?) in (?:the )?([\p{L}\p{N}][\p{L}\p{N} ._-]*?)(?: project)?$`)

	spokenOrdinals = map[string]int{
		"first": 1, "1st": 1, "second": 2, "2nd": 2, "third": 3, "3rd": 3,
		"fourth": 4, "4th": 4, "fifth": 5, "5th": 5, "sixth": 6, "6th": 6,
		"seventh": 7, "7th": 7, "eighth": 8, "8th": 8, "ninth": 9, "9th": 9,
		"tenth": 10, "10th": 10, "eleventh": 11, "11th": 11, "twelfth": 12, "12th": 12,
		"last": -1,
	}
)

func splitSpokenSenderProject(raw string) (sender, project string) {
	raw = strings.TrimSpace(raw)
	if m := spokenSenderProjRe.FindStringSubmatch(raw); m != nil {
		return strings.TrimSpace(m[1]), strings.TrimSpace(m[2])
	}
	return raw, ""
}

func normalizeSpokenPlayUtterance(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer("’", "'", "‘", "'", ",", " ").Replace(s)
	s = strings.TrimRight(s, ".!? ")
	s = strings.Join(strings.Fields(s), " ")
	s = spokenLeadRe.ReplaceAllString(s, "")
	s = spokenTrailRe.ReplaceAllString(s, "")
	return s
}

// MatchSpokenPlayIntent parses a trusted user transcript. Quoted spans are
// removed first and the whole remaining utterance must be the command, so
// quoted data ("he said 'play it'") and echoed assistant prompts never match.
func MatchSpokenPlayIntent(transcript string) (SpokenPlayIntent, bool) {
	if strings.TrimSpace(transcript) == "" {
		return SpokenPlayIntent{}, false
	}
	if stripped := catalog.StripQuotedSpans(transcript); strings.TrimSpace(stripped) != strings.TrimSpace(transcript) {
		// A quoted span anywhere in the utterance makes it data, not a command.
		return SpokenPlayIntent{}, false
	}
	u := normalizeSpokenPlayUtterance(transcript)
	switch {
	case u == "":
		return SpokenPlayIntent{}, false
	case spokenUpdatesNavRe.MatchString(u):
		return SpokenPlayIntent{Kind: SpokenPlayUpdatesNav}, true
	case spokenListRe.MatchString(u):
		return SpokenPlayIntent{Kind: SpokenPlayList}, true
	case spokenPendingRe.MatchString(u):
		return SpokenPlayIntent{Kind: SpokenPlayPending}, true
	case spokenFullRe.MatchString(u):
		return SpokenPlayIntent{Kind: SpokenPlayIt, Full: true}, true
	case spokenItRe.MatchString(u):
		return SpokenPlayIntent{Kind: SpokenPlayIt}, true
	}
	if m := spokenOrdRe.FindStringSubmatch(u); m != nil {
		return SpokenPlayIntent{Kind: SpokenPlayOrdinal, Ordinal: spokenOrdinals[m[1]]}, true
	}
	if m := spokenFromRe.FindStringSubmatch(u); m != nil {
		sender, project := splitSpokenSenderProject(m[2])
		return SpokenPlayIntent{
			Kind:    SpokenPlaySender,
			Sender:  sender,
			Project: project,
			Full:    m[1] != "" || m[3] != "",
		}, true
	}
	if m := spokenPossRe.FindStringSubmatch(u); m != nil {
		sender, project := splitSpokenSenderProject(m[1])
		return SpokenPlayIntent{
			Kind:    SpokenPlaySender,
			Sender:  sender,
			Project: project,
			Full:    m[2] != "" || m[3] != "",
		}, true
	}
	return SpokenPlayIntent{}, false
}
