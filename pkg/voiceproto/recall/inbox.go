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
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// InboxHref is the only navigation target an Inbox answer carries. It is a
// constant: per-category links are never forwarded.
const InboxHref = "/profile/inbox"

// MaxInboxCount bounds a projected group count.
const MaxInboxCount = 1_000_000

// InboxGroupID names one spoken Inbox group. The slice order of
// InboxSummary.Groups is the speech order.
type InboxGroupID string

// Inbox groups, in speech order.
const (
	GroupDecisions        InboxGroupID = "decisions"
	GroupReviewsToAddress InboxGroupID = "reviews_to_address"
	GroupReviewsRequested InboxGroupID = "reviews_requested"
	GroupAgentQuestions   InboxGroupID = "agent_questions"
	GroupAgentSecrets     InboxGroupID = "agent_secrets"
	GroupPendingSecrets   InboxGroupID = "pending_secrets"
	GroupAgentCommands    InboxGroupID = "agent_commands"
	GroupUnreadChat       InboxGroupID = "unread_conversations"
)

// InboxGroupIDs returns the eight group ids in speech order.
func InboxGroupIDs() []InboxGroupID {
	return []InboxGroupID{
		GroupDecisions, GroupReviewsToAddress, GroupReviewsRequested, GroupAgentQuestions,
		GroupAgentSecrets, GroupPendingSecrets, GroupAgentCommands, GroupUnreadChat,
	}
}

// InboxGroupState is the check state of one group.
type InboxGroupState string

// Inbox group states.
const (
	InboxStateOK          InboxGroupState = "ok"
	InboxStateNotEnabled  InboxGroupState = "not_enabled"
	InboxStateUnavailable InboxGroupState = "unavailable"
	InboxStateTimedOut    InboxGroupState = "timed_out"
	InboxStateFailed      InboxGroupState = "failed"
)

// Valid reports whether s is a defined group state.
func (s InboxGroupState) Valid() bool {
	switch s {
	case InboxStateOK, InboxStateNotEnabled, InboxStateUnavailable, InboxStateTimedOut, InboxStateFailed:
		return true
	}
	return false
}

// InboxGroup is one projected group. Count and Capped are meaningful, and
// non-zero, only when State is ok.
type InboxGroup struct {
	ID    InboxGroupID    `json:"id"`
	State InboxGroupState `json:"state"`
	Count int             `json:"count"`
	// Capped says Count is a lower bound ("at least").
	Capped bool `json:"capped"`
}

// InboxSummary is the closed projection of the Scion Inbox the provider, the
// wire and the web card may see. It has no field for agent ids, expiry times,
// previews, bodies, links or sub-counts, so none of those can reach a consumer.
type InboxSummary struct {
	GeneratedAt time.Time
	// Groups always holds all eight groups in speech order.
	Groups      []InboxGroup
	Total       int
	TotalCapped bool
	// Complete is derived by ProjectInbox: every group ok or not enabled, and
	// at least one ok.
	Complete bool
	Href     string
}

// Hub inbox category keys ProjectInbox reads.
const (
	InboxSrcDecisions       = "decisions"
	InboxSrcAgentSecrets    = "agent_secrets"
	InboxSrcAgentExecutions = "agent_executions"
	InboxSrcWaiting         = "waiting"
	InboxSrcReviews         = "reviews"
	InboxSrcPendingSecrets  = "pending_secrets"
	InboxSrcChat            = "chat"
)

// InboxSource is the named-field copy of one Hub inbox category. The Hub
// adapter fills only these fields; everything else a category carries has no
// place here.
type InboxSource struct {
	// State is the Hub category state: ok, disabled, unavailable or error.
	State string
	// TimedOut is true for an error state whose code is "timeout".
	TimedOut bool
	Count    int
	Capped   bool
	// The review fields apply to the reviews category only.
	HasToAddress    bool
	ToAddress       int
	ToAddressCapped bool
	HasRequested    bool
	Requested       int
	RequestedCapped bool
}

// InboxRaw is the Hub-side input to ProjectInbox.
type InboxRaw struct {
	GeneratedAt time.Time
	Total       int
	TotalCapped bool
	// Sources is keyed by the InboxSrc* constants. An absent key is a failed
	// group, never a zero.
	Sources map[string]InboxSource
}

// ProjectInbox is the only constructor of InboxSummary: it copies named fields
// of raw into the closed type, forces count and capped to zero for any group
// that is not ok, and derives Complete.
func ProjectInbox(raw InboxRaw) InboxSummary {
	src := func(key string) (InboxSource, bool) {
		s, ok := raw.Sources[key]
		return s, ok
	}
	groupOf := func(id InboxGroupID, key string, pick func(InboxSource) (count int, capped, present bool)) InboxGroup {
		g := InboxGroup{ID: id, State: InboxStateFailed}
		s, ok := src(key)
		if !ok {
			return g
		}
		switch s.State {
		case "ok":
			count, capped, present := pick(s)
			if !present || count < 0 || count > MaxInboxCount {
				return g
			}
			g.State, g.Count, g.Capped = InboxStateOK, count, capped
		case "disabled":
			g.State = InboxStateNotEnabled
		case "unavailable":
			g.State = InboxStateUnavailable
		case "error":
			if s.TimedOut {
				g.State = InboxStateTimedOut
			}
		}
		return g
	}
	plain := func(s InboxSource) (int, bool, bool) { return s.Count, s.Capped, true }
	groups := []InboxGroup{
		groupOf(GroupDecisions, InboxSrcDecisions, plain),
		groupOf(GroupReviewsToAddress, InboxSrcReviews, func(s InboxSource) (int, bool, bool) {
			return s.ToAddress, s.ToAddressCapped, s.HasToAddress
		}),
		groupOf(GroupReviewsRequested, InboxSrcReviews, func(s InboxSource) (int, bool, bool) {
			return s.Requested, s.RequestedCapped, s.HasRequested
		}),
		groupOf(GroupAgentQuestions, InboxSrcWaiting, plain),
		groupOf(GroupAgentSecrets, InboxSrcAgentSecrets, plain),
		groupOf(GroupPendingSecrets, InboxSrcPendingSecrets, plain),
		groupOf(GroupAgentCommands, InboxSrcAgentExecutions, plain),
		groupOf(GroupUnreadChat, InboxSrcChat, plain),
	}
	out := InboxSummary{GeneratedAt: raw.GeneratedAt.UTC(), Groups: groups, Href: InboxHref}
	if raw.Total > 0 && raw.Total <= MaxInboxCount {
		out.Total = raw.Total
	}
	out.TotalCapped = raw.TotalCapped
	anyOK := false
	out.Complete = true
	for _, g := range groups {
		switch g.State {
		case InboxStateOK:
			anyOK = true
		case InboxStateNotEnabled:
		default:
			out.Complete = false
		}
	}
	out.Complete = out.Complete && anyOK
	return out
}

// AnyOK reports whether at least one group was checked successfully.
func (s InboxSummary) AnyOK() bool {
	for _, g := range s.Groups {
		if g.State == InboxStateOK {
			return true
		}
	}
	return false
}

// AllFailed reports whether no group was checked and at least one failed,
// timed out or was unavailable: a read failure rather than "not enabled".
func (s InboxSummary) AllFailed() bool {
	if s.AnyOK() {
		return false
	}
	for _, g := range s.Groups {
		if g.State != InboxStateNotEnabled {
			return true
		}
	}
	return false
}

// Partial reports whether at least one group could not be checked.
func (s InboxSummary) Partial() bool {
	for _, g := range s.Groups {
		switch g.State {
		case InboxStateUnavailable, InboxStateTimedOut, InboxStateFailed:
			return true
		}
	}
	return false
}

// Clear reports whether the Inbox is verifiably empty: a complete read where
// every checked group is zero and uncapped. Only Clear may produce "clear".
func (s InboxSummary) Clear() bool {
	if !s.Complete || s.Total != 0 || s.TotalCapped {
		return false
	}
	for _, g := range s.Groups {
		if g.State == InboxStateOK && (g.Count != 0 || g.Capped) {
			return false
		}
	}
	return true
}

// InboxClearText is the only wording for a verified empty Inbox.
const InboxClearText = "Your Scion Inbox is clear."

type inboxPhrase struct{ singular, plural string }

var inboxPhrases = map[InboxGroupID]inboxPhrase{
	GroupDecisions:        {"%s decision needs you.", "%s decisions need you."},
	GroupReviewsToAddress: {"%s review needs your response.", "%s reviews need your response."},
	GroupReviewsRequested: {"You've been asked to review %s item.", "You've been asked to review %s items."},
	GroupAgentQuestions:   {"%s agent is waiting for your input.", "%s agents are waiting for your input."},
	GroupAgentSecrets:     {"%s agent secret request needs you.", "%s agent secret requests need you."},
	GroupPendingSecrets:   {"%s pending secret is waiting.", "%s pending secrets are waiting."},
	GroupAgentCommands:    {"%s command request needs you.", "%s command requests need you."},
	GroupUnreadChat:       {"%s unread conversation.", "%s unread conversations."},
}

var inboxGapLabels = map[InboxGroupID]string{
	GroupDecisions:        "decisions",
	GroupReviewsToAddress: "reviews",
	GroupReviewsRequested: "reviews",
	GroupAgentQuestions:   "agent questions",
	GroupAgentSecrets:     "agent secrets",
	GroupPendingSecrets:   "pending secrets",
	GroupAgentCommands:    "command requests",
	GroupUnreadChat:       "chat",
}

var spelledNumbers = []string{"zero", "one", "two", "three", "four", "five", "six", "seven", "eight", "nine", "ten"}

// inboxNumber renders a count for speech and captions: one to ten are spelled
// out, 11 and above are digits. A capped count is a lower bound.
func inboxNumber(n int, capped bool, sentenceStart bool) string {
	var w string
	if n >= 0 && n < len(spelledNumbers) {
		w = spelledNumbers[n]
	} else {
		w = strconv.Itoa(n)
	}
	if capped {
		w = "at least " + w
	}
	if sentenceStart {
		r := []rune(w)
		r[0] = unicode.ToUpper(r[0])
		w = string(r)
	}
	return w
}

// RenderInboxSummary renders the deterministic sentences spoken and captioned
// for s: counted groups in fixed order, then one gap clause naming every group
// that could not be checked. It returns nil when there is nothing honest to
// say (no group checked, or an unclear read with no counts). The model never
// formats numbers.
func RenderInboxSummary(s *InboxSummary) []string {
	if s == nil || !s.AnyOK() {
		return nil
	}
	var out []string
	allZero := true
	for _, g := range s.Groups {
		if g.State != InboxStateOK || (g.Count == 0 && !g.Capped) {
			continue
		}
		allZero = false
		p, ok := inboxPhrases[g.ID]
		if !ok {
			continue
		}
		tmpl := p.plural
		if g.Count == 1 {
			tmpl = p.singular
		}
		start := !strings.HasPrefix(tmpl, "You")
		out = append(out, fmt.Sprintf(tmpl, inboxNumber(g.Count, g.Capped, start)))
	}
	var labels []string
	seen := map[string]bool{}
	for _, g := range s.Groups {
		switch g.State {
		case InboxStateUnavailable, InboxStateTimedOut, InboxStateFailed:
			if l := inboxGapLabels[g.ID]; l != "" && !seen[l] {
				seen[l] = true
				labels = append(labels, l)
			}
		}
	}
	if len(labels) > 0 {
		out = append(out, "I couldn't check "+joinLabels(labels)+".")
		if allZero {
			out = append(out, "Nothing else is pending.")
		}
		return out
	}
	if allZero {
		if !s.Clear() {
			return nil
		}
		return []string{InboxClearText}
	}
	return out
}

func joinLabels(l []string) string {
	switch len(l) {
	case 1:
		return l[0]
	case 2:
		return l[0] + " and " + l[1]
	}
	return strings.Join(l[:len(l)-1], ", ") + ", and " + l[len(l)-1]
}

// InboxSpeech joins the rendered sentences into the single text that is both
// spoken and shown.
func InboxSpeech(s *InboxSummary) string {
	return strings.Join(RenderInboxSummary(s), " ")
}

// InboxSpeechGrounded is the Inbox grounding guard. Model speech passes only
// when it is the Hub-rendered summary, ignoring case, punctuation and spacing.
// Anything else (an added number, a dropped "at least", "all caught up" on a
// partial read, an offer to act) fails and the Session shows the deterministic
// text caption-only.
func InboxSpeechGrounded(spoken string, s *InboxSummary) bool {
	want := InboxSpeech(s)
	return want != "" && normalizeInboxSpeech(spoken) == normalizeInboxSpeech(want)
}

func normalizeInboxSpeech(t string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(t) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		case r == '\'' || r == '’':
			// "You've" and "Youve" compare equal.
		default:
			space = true
		}
	}
	return b.String()
}

// InboxModelGroup, InboxModelPayload are the exact JSON the provider sees.
type InboxModelGroup struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Count  int    `json:"count"`
	Capped bool   `json:"capped"`
}

// InboxModelPayload is the closed provider-facing Inbox payload. A key-set
// test fails if a field is added.
type InboxModelPayload struct {
	GeneratedAt string            `json:"generated_at"`
	Groups      []InboxModelGroup `json:"groups"`
	Total       int               `json:"total"`
	TotalCapped bool              `json:"total_capped"`
	Complete    bool              `json:"complete"`
	Summary     []string          `json:"summary"`
	Data        bool              `json:"data"`
}

// ModelPayload projects s for the provider.
func (s InboxSummary) ModelPayload() InboxModelPayload {
	p := InboxModelPayload{
		GeneratedAt: s.GeneratedAt.UTC().Format(time.RFC3339),
		Groups:      make([]InboxModelGroup, 0, len(s.Groups)),
		Total:       s.Total,
		TotalCapped: s.TotalCapped,
		Complete:    s.Complete,
		Summary:     RenderInboxSummary(&s),
		Data:        true,
	}
	if p.Summary == nil {
		p.Summary = []string{}
	}
	for _, g := range s.Groups {
		p.Groups = append(p.Groups, InboxModelGroup{ID: string(g.ID), State: string(g.State), Count: g.Count, Capped: g.Capped})
	}
	return p
}

// TranscriptNamesVoiceReplies reports whether a trusted user transcript asks
// about Voice replies rather than the Inbox. An Inbox read for such a question
// is a source mismatch and must be refused, never answered from the Inbox.
func TranscriptNamesVoiceReplies(transcript string) bool {
	t := strings.ToLower(strings.ReplaceAll(transcript, "’", "'"))
	for _, m := range []string{"voice repl", "unplayed", "haven't played", "have not played", "not played", "unheard"} {
		if strings.Contains(t, m) {
			return true
		}
	}
	return false
}

// InboxKindOf returns KindInbox when the raw read_context arguments name the
// inbox kind in any fact, else "". It only words the fixed answer to a
// disabled read; it validates nothing.
func InboxKindOf(args map[string]any) Kind {
	facts, _ := args["facts"].([]any)
	for _, f := range facts {
		if m, ok := f.(map[string]any); ok {
			if k, _ := m["kind"].(string); Kind(k) == KindInbox {
				return KindInbox
			}
		}
	}
	return ""
}
