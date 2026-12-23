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
							"enum":        []string{string(KindReplies)},
							"description": "replies: what an agent said back to the user earlier.",
						},
						"target_hint": map[string]any{
							"type":        "string",
							"description": "Agent name as the user said it. Omit when the user did not name one.",
						},
						"project_hint": map[string]any{
							"type":        "string",
							"description": "Project name as the user said it. Omit when not named.",
						},
						"limit": map[string]any{
							"type":        "integer",
							"minimum":     1,
							"maximum":     MaxFactLimit,
							"description": "How many recent records to read. Default 3.",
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
const ToolDescription = "Read-only lookup of what agents said earlier. Use it to answer questions about earlier replies. " +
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
			case "kind", "target_hint", "project_hint", "limit":
			default:
				return ReadArgs{}, fmt.Errorf("recall: facts[%d] has unknown field %q", i, k)
			}
		}
		kind, _ := m["kind"].(string)
		fr := FactRequest{Kind: Kind(kind), Limit: DefaultFactLimit}
		if !fr.Kind.Valid() {
			return ReadArgs{}, fmt.Errorf("recall: facts[%d] has unsupported kind", i)
		}
		var err error
		if fr.TargetHint, err = hint(m, "target_hint"); err != nil {
			return ReadArgs{}, fmt.Errorf("recall: facts[%d]: %w", i, err)
		}
		if fr.ProjectHint, err = hint(m, "project_hint"); err != nil {
			return ReadArgs{}, fmt.Errorf("recall: facts[%d]: %w", i, err)
		}
		if v, present := m["limit"]; present {
			f, isNum := v.(float64)
			if !isNum || f != float64(int(f)) || f < 1 || f > MaxFactLimit {
				return ReadArgs{}, fmt.Errorf("recall: facts[%d] limit out of range", i)
			}
			fr.Limit = int(f)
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
	if fr.Limit < 1 || fr.Limit > MaxFactLimit {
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
