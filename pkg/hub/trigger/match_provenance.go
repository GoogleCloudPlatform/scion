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

package trigger

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

var matchProvenanceOptionIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// MatchProvenanceFromStoredTrace decodes a persisted trigger_fires.rule_trace
// JSON string and derives MatchProvenance using MatchProvenanceFromTrace.
// Returns nil when ruleTraceJSON or decidedDialect is empty, or decoding fails.
func MatchProvenanceFromStoredTrace(ruleTraceJSON, decidedDialect string) *hubfire.MatchProvenance {
	if ruleTraceJSON == "" || decidedDialect == "" {
		return nil
	}
	var trace triggerrule.RuleTrace
	if err := json.Unmarshal([]byte(ruleTraceJSON), &trace); err != nil {
		return nil
	}
	return MatchProvenanceFromTrace(trace.Elements, decidedDialect)
}

// MatchProvenanceFromTrace derives the content-free MatchProvenance summary
// from an already-computed rule trace without performing a second evaluation.
//
// The deciding element is the last executed element whose Dialect matches
// decidedDialect. Returns nil when decidedDialect is empty, no element matches,
// or the deciding element carries no structured provenance (for example,
// CEL-only rules or dry-run traces).
func MatchProvenanceFromTrace(elements []triggerrule.RuleTraceElement, decidedDialect string) *hubfire.MatchProvenance {
	if decidedDialect == "" || len(elements) == 0 {
		return nil
	}
	var deciding *triggerrule.RuleTraceElement
	for i := len(elements) - 1; i >= 0; i-- {
		if elements[i].Dialect == decidedDialect {
			deciding = &elements[i]
			break
		}
	}
	if deciding == nil || len(deciding.ProvenanceData) == 0 {
		return nil
	}

	class, _ := deciding.ProvenanceData["class"].(string)

	var answer string
	switch v := deciding.ProvenanceData["answer"].(type) {
	case string:
		if matchProvenanceOptionIDRE.MatchString(v) {
			answer = v
		}
	case bool:
		answer = strconv.FormatBool(v)
	}

	var pTop *float64
	switch v := deciding.ProvenanceData["p_top"].(type) {
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1 {
			p := v
			pTop = &p
		}
	case json.Number:
		if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && f <= 1 {
			p := f
			pTop = &p
		}
	}

	return &hubfire.MatchProvenance{
		Dialect:      decidedDialect,
		ElementIndex: deciding.Index,
		Class:        class,
		Answer:       answer,
		PTop:         pTop,
	}
}
