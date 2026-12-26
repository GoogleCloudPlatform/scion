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
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/replyrender"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto/speech"
)

// maxRequestLabelWords bounds how much of the user's original request is
// repeated back by ear.
const maxRequestLabelWords = 10

// idLikeToken matches long hex/UUID-style or underscore-prefixed identifier
// tokens that must never be spoken in a reply introduction.
var idLikeToken = regexp.MustCompile(`(?i)^(?:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[0-9a-f]{12,}|[a-z]{2,8}_[a-z0-9_]*\d[a-z0-9_]*)$`)

// idSubstring matches a UUID or long hex run anywhere in a string, including
// when embedded in a slug such as "agent-<uuid>".
var idSubstring = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|[0-9a-f]{12,}`)

// maxSentRequests bounds the per-session linked-request memory.
const maxSentRequests = 100

// sentRequest is a request this session dispatched and the Hub accepted. It is
// the only source of linked-request attribution in a spoken reply intro.
type sentRequest struct {
	MessageID string
	Recipient string
	Project   string
	Label     string
	Question  string
}

// replyIntroInput carries the verified facts used to build one spoken intro.
type replyIntroInput struct {
	Sender  string
	Project string
	// Request is the verified request this reply answers, or nil when the
	// link is absent or cannot be verified.
	Request *sentRequest
	// OutOfOrder reports that an earlier verified request is still unanswered.
	OutOfOrder bool
	// SenderCollides reports another known sender with the same name in a
	// different project.
	SenderCollides bool
	// Style selects the unlinked-reply copy for an automatic proactive read.
	Style introStyle
}

// introStyle selects the unlinked-reply intro wording.
type introStyle int

const (
	// introDefault is the neutral fallback ("Here's what <sender> said.").
	introDefault introStyle = iota
	// introNewMessage announces a confirmed fresh proactive delivery.
	introNewMessage
	// introContinuation continues an immediately preceding same-sender read.
	introContinuation
)

// buildReplyIntro returns exactly one natural introduction sentence for a
// reply. It never contains message IDs, UUIDs, or links.
func buildReplyIntro(in replyIntroInput) string {
	sender := spokenName(in.Sender)
	if sender == "" {
		sender = "an agent"
	}
	if in.SenderCollides {
		if p := spokenName(in.Project); p != "" {
			sender += " in the " + p + " project"
		}
	}
	label := ""
	if in.Request != nil {
		label = in.Request.Label
	}
	switch {
	case label == "" && in.Style == introNewMessage:
		return "New message from " + sender + "."
	case label == "" && in.Style == introContinuation:
		return sender + " says"
	case label == "":
		return "Here's what " + sender + " said."
	case in.OutOfOrder:
		return "This is " + sender + "'s answer to your earlier request, \"" + label + "\"."
	default:
		return "Here's what " + sender + " said about your request, \"" + label + "\"."
	}
}

// RequestLabel derives a short, ID-free label from the user's original request
// body. It returns "" when the body cannot be labelled safely.
func RequestLabel(body string) string {
	return requestLabel(body)
}

// requestLabel derives a short, ID-free label from the user's original request
// body. It returns "" when the body cannot be labelled safely.
func requestLabel(body string) string {
	fields := strings.Fields(body)
	if len(fields) == 0 {
		return ""
	}
	if idSubstring.MatchString(body) || !speech.Speakable(body) {
		return ""
	}
	for _, f := range fields {
		if idLikeToken.MatchString(strings.TrimFunc(f, isEdgePunct)) {
			return ""
		}
	}
	if len(fields) > maxRequestLabelWords {
		fields = fields[:maxRequestLabelWords]
	}
	label := strings.TrimFunc(strings.Join(fields, " "), isEdgePunct)
	if !speech.Speakable(label) {
		return ""
	}
	return label
}

func isEdgePunct(r rune) bool {
	return unicode.IsPunct(r) || unicode.IsSpace(r) || r == '"'
}

// spokenName turns a slug such as "voice-mode-designer" into speakable words.
func spokenName(s string) string {
	s = speech.Label(s, "")
	if idLikeToken.MatchString(s) || idSubstring.MatchString(s) {
		return ""
	}
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == '_' || unicode.IsSpace(r) }), " ")
}

// noteSentRequestLocked remembers an accepted dispatch so later replies that
// link to its message ID can be attributed by ear. Caller holds s.mu.
func (s *Session) noteSentRequestLocked(rec DispatchReceipt, body string) {
	if rec.Outcome != ToolOutcomeAccepted || rec.MessageID == "" {
		return
	}
	s.sentRequests = append(s.sentRequests, sentRequest{
		MessageID: rec.MessageID,
		Recipient: rec.Recipient,
		Project:   rec.Project,
		Label:     requestLabel(body),
		Question:  sanitizeSentQuestion(body),
	})
	if n := len(s.sentRequests); n > maxSentRequests {
		s.sentRequests = append([]sentRequest(nil), s.sentRequests[n-maxSentRequests:]...)
	}
}

func sanitizeSentQuestion(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}
	if utf8.RuneCountInString(body) > replyrender.DefaultMaxParentQuestionRunes {
		body = strings.TrimSpace(string([]rune(body)[:replyrender.DefaultMaxParentQuestionRunes]))
	}
	compact, _ := speech.CompactBody(body)
	if compact == speech.FallbackEmpty {
		return ""
	}
	if utf8.RuneCountInString(compact) > replyrender.DefaultMaxParentQuestionRunes {
		compact = strings.TrimSpace(string([]rune(compact)[:replyrender.DefaultMaxParentQuestionRunes]))
	}
	return compact
}

// linkedSentQuestionLocked returns the bounded sanitized question from an
// accepted same-session dispatch matching rec.ReplyToMessageID and rec.Sender.
// Caller holds s.mu.
func (s *Session) linkedSentQuestionLocked(rec *ReplyRecord) string {
	if rec == nil || rec.ReplyToMessageID == "" {
		return ""
	}
	for _, r := range s.sentRequests {
		if r.MessageID == rec.ReplyToMessageID && strings.EqualFold(r.Recipient, rec.Sender) {
			return r.Question
		}
	}
	return ""
}

// senderCollidesLocked reports whether another known reply or sent request in
// this session shares rec.Sender in a different project. Caller holds s.mu.
func (s *Session) senderCollidesLocked(rec *ReplyRecord) bool {
	for _, other := range s.replies {
		if other.MessageID != rec.MessageID && strings.EqualFold(other.Sender, rec.Sender) && !strings.EqualFold(other.Project, rec.Project) {
			return true
		}
	}
	for _, r := range s.sentRequests {
		if strings.EqualFold(r.Recipient, rec.Sender) && r.Project != "" && !strings.EqualFold(r.Project, rec.Project) {
			return true
		}
	}
	return false
}

// replyIntroLocked builds the spoken introduction for rec from verified session
// state. A request link counts only when it matches a request this session
// dispatched to the same sender. Caller holds s.mu.
func (s *Session) replyIntroLocked(rec *ReplyRecord) string {
	in := replyIntroInput{Sender: rec.Sender, Project: rec.Project, Style: rec.introStyle}
	linkedIdx := -1
	if rec.ReplyToMessageID != "" {
		for i, r := range s.sentRequests {
			if r.MessageID == rec.ReplyToMessageID && strings.EqualFold(r.Recipient, rec.Sender) {
				linkedIdx = i
				in.Request = &s.sentRequests[i]
				break
			}
		}
	}
	if linkedIdx >= 0 {
		for i := 0; i < linkedIdx; i++ {
			if strings.EqualFold(s.sentRequests[i].Recipient, rec.Sender) && !s.requestAnsweredLocked(s.sentRequests[i].MessageID, rec.MessageID) {
				in.OutOfOrder = true
				break
			}
		}
	}
	for _, other := range s.replies {
		if other.MessageID != rec.MessageID && strings.EqualFold(other.Sender, rec.Sender) && !strings.EqualFold(other.Project, rec.Project) {
			in.SenderCollides = true
			break
		}
	}
	if !in.SenderCollides {
		for _, r := range s.sentRequests {
			if strings.EqualFold(r.Recipient, rec.Sender) && r.Project != "" && !strings.EqualFold(r.Project, rec.Project) {
				in.SenderCollides = true
				break
			}
		}
	}
	return buildReplyIntro(in) + " "
}

// requestAnsweredLocked reports whether another reply in the session already
// links to requestID. Caller holds s.mu.
func (s *Session) requestAnsweredLocked(requestID, exceptReplyID string) bool {
	for _, r := range s.replies {
		if r.MessageID != exceptReplyID && r.ReplyToMessageID == requestID {
			return true
		}
	}
	return false
}

// lastProactiveRead identifies the most recent automatic proactive read so an
// immediately following read from the same sender can continue it.
type lastProactiveRead struct {
	sender  string
	project string
}

// decideProactiveIntroLocked chooses the intro style for one play attempt and
// records it on rec. Only the first automatic play of a confirmed fresh
// proactive delivery is eligible; manual Play, retries, catch-up and linked
// replies never are. Any other play ends a continuation run. Caller holds s.mu.
func (s *Session) decideProactiveIntroLocked(rec *ReplyRecord, manualPlay bool) {
	rec.introStyle = introDefault
	fresh := rec.FreshProactive
	rec.FreshProactive = false // consumed: a retry or replay is never fresh
	if manualPlay || !fresh || rec.ReplyToMessageID != "" {
		s.lastProactive = nil
		return
	}
	if last := s.lastProactive; last != nil &&
		strings.EqualFold(last.sender, rec.Sender) && strings.EqualFold(last.project, rec.Project) {
		rec.introStyle = introContinuation
	} else {
		rec.introStyle = introNewMessage
	}
	s.lastProactive = &lastProactiveRead{sender: rec.Sender, project: rec.Project}
}
