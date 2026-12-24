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
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// ToolName is the single read-only function declared to providers.
const ToolName = "read_context"

// hintPattern restricts hints to short human names.
var hintPattern = regexp.MustCompile(`^[\p{L}\p{N} ._-]+$`)

// ErrKindDisabled is returned by ParseArgsForKinds and ValidateForKinds when a
// request names a kind this build knows but the session did not enable. It is
// distinct from a malformed request.
var ErrKindDisabled = errors.New("recall: kind is not enabled")

const (
	legacyKindDescription = "replies: what an agent said back to the user earlier. sent: what the user asked an agent earlier and its delivery/receipt state. agent_status: read-only Hub lifecycle status of an agent (phase, activity, staleness; says nothing about whether a report or task is finished). projects: the caller's complete authorized project count (including zero-agent projects) and bounded project names."
	inboxKindDescription  = "inbox: counts of what currently needs the user's attention in their Scion Inbox (decisions, reviews, agent questions, secret and command requests, unread conversations). Zero arguments; send it alone, never with another fact. It does not read the Voice reply queue."
)

// ToolSchema returns the JSON schema of read_context's parameters for the four
// legacy kinds, shared by every provider wire layer.
func ToolSchema() map[string]any { return ToolSchemaForKinds(LegacyKinds()) }

// ToolSchemaForKinds returns the read_context parameter schema restricted to
// kinds. When only inbox is allowed the hint and limit properties are omitted
// and a request holds exactly one fact.
func ToolSchemaForKinds(kinds []Kind) map[string]any {
	enum := make([]string, 0, len(kinds))
	var desc []string
	legacy := false
	inbox := false
	for _, k := range CanonicalKinds() {
		if !HasKind(kinds, k) {
			continue
		}
		enum = append(enum, string(k))
		if k == KindInbox {
			inbox = true
		} else {
			legacy = true
		}
	}
	if legacy {
		desc = append(desc, legacyKindDescription)
	}
	if inbox {
		desc = append(desc, inboxKindDescription)
	}
	props := map[string]any{
		"kind": map[string]any{
			"type":        "string",
			"enum":        enum,
			"description": strings.Join(desc, " "),
		},
	}
	maxItems := MaxFactRequests
	if legacy {
		orInbox, noInbox := "", ""
		if inbox {
			orInbox, noInbox = " or inbox", " Never for inbox."
		}
		props["target_hint"] = map[string]any{
			"type":        "string",
			"description": "Agent name as the user said it. Omit when the user did not name one or when kind is projects" + orInbox + ".",
		}
		props["project_hint"] = map[string]any{
			"type":        "string",
			"description": "Project name as the user said it. Omit when not named or when kind is projects" + orInbox + ".",
		}
		props["limit"] = map[string]any{
			"type":        "integer",
			"minimum":     1,
			"maximum":     MaxProjectNames,
			"description": "How many recent replies (1-5, default 3) or project names (1-20, default 20) to return." + noInbox,
		}
		props["exact"] = map[string]any{
			"type":        "boolean",
			"description": "Set true ONLY when the user's current utterance explicitly asks for verbatim/exact wording (for example 'what did they say exactly?', 'tell me what they said', or 'read it all'). Omit or set false for recaps, fact-only questions, or summary requests ('in a nutshell', 'summarize')." + noInbox,
		}
	} else {
		maxItems = 1
	}
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"facts": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": maxItems,
				"items": map[string]any{
					"type":       "object",
					"properties": props,
					"required":   []string{"kind"},
				},
			},
		},
		"required": []string{"facts"},
	}
}

// ToolDescription is the function description shared by provider wire layers
// for the four legacy kinds.
const ToolDescription = "Read-only lookup of what agents said earlier, what the user asked an agent earlier, an agent's current Hub status, or the caller's authorized projects. " +
	"Use it to answer questions about earlier replies, sent messages, agent lifecycle status, or project counts/names. " +
	"It never contacts anyone and never performs anything."

// inboxToolDescription is the function description when only inbox is allowed.
const inboxToolDescription = "Read-only lookup of counts of what currently needs the user's attention in their Scion Inbox. " +
	"It never contacts anyone and never performs anything."

// ToolDescriptionForKinds returns the function description for kinds.
func ToolDescriptionForKinds(kinds []Kind) string {
	legacy := false
	for _, k := range kinds {
		if k != KindInbox {
			legacy = true
		}
	}
	switch {
	case !legacy && HasKind(kinds, KindInbox):
		return inboxToolDescription
	case legacy && HasKind(kinds, KindInbox):
		return ToolDescription + " It can also read counts of what needs the user's attention in their Scion Inbox."
	}
	return ToolDescription
}

// ParseArgs validates untrusted read_context arguments decoded from JSON for
// the four legacy kinds.
func ParseArgs(args map[string]any) (ReadArgs, error) {
	return ParseArgsForKinds(args, LegacyKinds())
}

// ParseArgsForKinds validates untrusted read_context arguments against the
// kinds the session enabled. A known kind that is not enabled yields
// ErrKindDisabled. An inbox request is solo and zero-argument: any hint, limit
// or other field, or any additional fact, is rejected.
func ParseArgsForKinds(args map[string]any, allowed []Kind) (ReadArgs, error) {
	raw, ok := args["facts"].([]any)
	if !ok || len(raw) == 0 {
		return ReadArgs{}, errors.New("recall: facts is required")
	}
	if len(raw) > MaxFactRequests {
		return ReadArgs{}, fmt.Errorf("recall: at most %d fact requests", MaxFactRequests)
	}
	var out ReadArgs
	for i, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			return ReadArgs{}, fmt.Errorf("recall: facts[%d] is not an object", i)
		}
		for k := range m {
			switch k {
			case "kind", "target_hint", "project_hint", "limit", "exact":
			default:
				return ReadArgs{}, fmt.Errorf("recall: facts[%d] has unknown field %q", i, k)
			}
		}
		kind, _ := m["kind"].(string)
		k := Kind(kind)
		if !k.Valid() {
			return ReadArgs{}, fmt.Errorf("recall: facts[%d] has unsupported kind", i)
		}
		if !HasKind(allowed, k) {
			return ReadArgs{}, fmt.Errorf("%w: facts[%d]", ErrKindDisabled, i)
		}
		if k == KindInbox {
			if len(raw) != 1 {
				return ReadArgs{}, errors.New("recall: inbox must be the only fact")
			}
			if len(m) != 1 || len(args) != 1 {
				return ReadArgs{}, fmt.Errorf("recall: facts[%d]: inbox takes no arguments", i)
			}
			out.Facts = append(out.Facts, FactRequest{Kind: KindInbox})
			continue
		}
		defaultLimit := DefaultFactLimit
		maxLimit := MaxFactLimit
		if k == KindProjects {
			defaultLimit = MaxProjectNames
			maxLimit = MaxProjectNames
		}
		fr := FactRequest{Kind: k, Limit: defaultLimit}
		var err error
		if fr.TargetHint, err = hint(m, "target_hint"); err != nil {
			return ReadArgs{}, fmt.Errorf("recall: facts[%d]: %w", i, err)
		}
		if fr.ProjectHint, err = hint(m, "project_hint"); err != nil {
			return ReadArgs{}, fmt.Errorf("recall: facts[%d]: %w", i, err)
		}
		if v, present := m["limit"]; present {
			f, isNum := v.(float64)
			if !isNum || f != float64(int(f)) || f < 1 || f > float64(maxLimit) {
				return ReadArgs{}, fmt.Errorf("recall: facts[%d] limit out of range", i)
			}
			fr.Limit = int(f)
		}
		if v, present := m["exact"]; present && v != nil {
			b, isBool := v.(bool)
			if !isBool {
				return ReadArgs{}, fmt.Errorf("recall: facts[%d] exact must be a boolean", i)
			}
			fr.Exact = b
		}
		out.Facts = append(out.Facts, fr)
	}
	return out, nil
}

func hint(m map[string]any, key string) (string, error) {
	v, present := m[key]
	if !present || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if utf8.RuneCountInString(s) > MaxHintLen || !hintPattern.MatchString(s) {
		return "", fmt.Errorf("%s is not a valid name", key)
	}
	return s, nil
}

// Validate re-checks one request the Hub received from a Session. The Hub does
// not trust that the provider adapter already ran ParseArgs. It accepts any
// known kind; ValidateForKinds adds the session's enabled set.
func (fr FactRequest) Validate() error {
	if !fr.Kind.Valid() {
		return errors.New("recall: unsupported kind")
	}
	if fr.Kind == KindInbox {
		if fr.Limit != 0 || fr.TargetHint != "" || fr.ProjectHint != "" {
			return errors.New("recall: inbox takes no arguments")
		}
		return nil
	}
	maxLimit := MaxFactLimit
	if fr.Kind == KindProjects {
		maxLimit = MaxProjectNames
	}
	if fr.Limit < 1 || fr.Limit > maxLimit {
		return errors.New("recall: limit out of range")
	}
	for _, h := range []string{fr.TargetHint, fr.ProjectHint} {
		if h == "" {
			continue
		}
		if utf8.RuneCountInString(h) > MaxHintLen || !hintPattern.MatchString(h) {
			return errors.New("recall: invalid hint")
		}
	}
	return nil
}

// ValidateForKinds re-checks every request in q against allowed: each request
// validates, kinds outside allowed yield ErrKindDisabled, and an inbox request
// must be the only one.
func (q Query) ValidateForKinds(allowed []Kind) error {
	if n := len(q.Requests); n < 1 || n > MaxFactRequests {
		return errors.New("recall: invalid request count")
	}
	for _, fr := range q.Requests {
		if err := fr.Validate(); err != nil {
			return err
		}
		if !HasKind(allowed, fr.Kind) {
			return ErrKindDisabled
		}
		if fr.Kind == KindInbox && len(q.Requests) != 1 {
			return errors.New("recall: inbox must be the only fact")
		}
	}
	return nil
}

// ValidateForKinds is Validate plus the session's enabled set.
func (fr FactRequest) ValidateForKinds(allowed []Kind) error {
	if err := fr.Validate(); err != nil {
		return err
	}
	if !HasKind(allowed, fr.Kind) {
		return ErrKindDisabled
	}
	return nil
}
