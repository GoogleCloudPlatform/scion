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

package api

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// ThinkingLevelMin and ThinkingLevelMax bound the stored integer thinking level.
	ThinkingLevelMin = 0
	ThinkingLevelMax = 100

	// ThinkingLevelAcceptedNames is the canonical display list of named
	// thinking-level shorthands used in validation errors.
	ThinkingLevelAcceptedNames = "low, medium, high, max"
)

// thinkingLevelNames maps the thinking-level shorthands to the fixed integer
// levels they stand for. Storage stays integer; the names are input sugar at
// the CLI and Hub API edges (ptone/scion#3016, ptone/scion#3461).
var thinkingLevelNames = map[string]int{
	"low":    25,
	"medium": 50,
	"high":   75,
	"max":    100,
}

// ParseThinkingLevelName resolves a case-insensitive thinking-level shorthand
// (low, medium, high, max) to its integer level. Leading and trailing
// whitespace is ignored.
func ParseThinkingLevelName(name string) (int, bool) {
	level, ok := thinkingLevelNames[strings.ToLower(strings.TrimSpace(name))]
	return level, ok
}

// ParseThinkingLevel parses a thinking-level value: an integer from 0 to 100,
// or a case-insensitive shorthand from ParseThinkingLevelName.
func ParseThinkingLevel(value string) (int, error) {
	v := strings.TrimSpace(value)
	if level, ok := ParseThinkingLevelName(v); ok {
		return level, nil
	}
	level, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("invalid thinking_level %q: must be an integer from %d to %d or one of %s", value, ThinkingLevelMin, ThinkingLevelMax, ThinkingLevelAcceptedNames)
	}
	if level < ThinkingLevelMin || level > ThinkingLevelMax {
		return 0, fmt.Errorf("invalid thinking_level %d: must be between %d and %d (or one of %s)", level, ThinkingLevelMin, ThinkingLevelMax, ThinkingLevelAcceptedNames)
	}
	return level, nil
}
