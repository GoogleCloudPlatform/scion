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

// ToolSchema returns the JSON schema of read_context's parameters, shared by
// every provider wire layer.
func ToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"facts": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": MaxFactRequests,
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"kind": map[string]any{
							"type":        "string",
							"enum":        []string{string(KindReplies), string(KindSent), string(KindAgentStatus), string(KindProjects)},
							"description": "replies: what an agent said back to the user earlier. sent: what the user asked an agent earlier and its delivery/receipt state. agent_status: read-only Hub lifecycle status of an agent (phase, activity, staleness; says nothing about whether a report or task is finished). projects: the caller's complete authorized project count (including zero-agent projects) and bounded project names.",
						},
						"target_hint": map[string]any{
							"type":        "string",
							"description": "Agent name as the user said it. Omit when the user did not name one or when kind is projects.",
						},
						"project_hint": map[string]any{
							"type":        "string",
							"description": "Project name as the user said it. Omit when not named or when kind is projects.",
						},
						"limit": map[string]any{
							"type":        "integer",
							"minimum":     1,
							"maximum":     MaxProjectNames,
							"description": "How many recent replies (1-5, default 3) or project names (1-20, default 20) to return.",
						},
						"exact": map[string]any{
							"type":        "boolean",
							"description": "Set true ONLY when the user's current utterance explicitly asks for verbatim/exact wording (for example 'what did they say exactly?', 'tell me what they said', or 'read it all'). Omit or set false for recaps, fact-only questions, or summary requests ('in a nutshell', 'summarize').",
						},
					},
					"required": []string{"kind"},
				},
			},
		},
		"required": []string{"facts"},
	}
}

// ToolDescription is the function description shared by provider wire layers.
const ToolDescription = "Read-only lookup of what agents said earlier, what the user asked an agent earlier, an agent's current Hub status, or the caller's authorized projects. " +
	"Use it to answer questions about earlier replies, sent messages, agent lifecycle status, or project counts/names. " +
	"It never contacts anyone and never performs anything."

// ParseArgs validates untrusted read_context arguments decoded from JSON.
func ParseArgs(args map[string]any) (ReadArgs, error) {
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
// not trust that the provider adapter already ran ParseArgs.
func (fr FactRequest) Validate() error {
	if !fr.Kind.Valid() {
		return errors.New("recall: unsupported kind")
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
