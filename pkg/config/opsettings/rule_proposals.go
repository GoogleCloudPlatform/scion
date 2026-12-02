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

package opsettings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// RuleProposalsSectionName is the Layer-1 operational settings section for
// agent rule proposals (ptone/scion#10465).
const RuleProposalsSectionName = "rule_proposals"

// Default and bounding values for rule_proposals operational settings.
const (
	DefaultRuleProposalsMaxPendingPerAgent = 10
	MinRuleProposalsMaxPendingPerAgent     = 1
	MaxRuleProposalsMaxPendingPerAgent     = 1000

	DefaultRuleProposalsExpiryTTL = 72 * time.Hour
	MinRuleProposalsExpiryTTL     = time.Minute
	MaxRuleProposalsExpiryTTL     = 30 * 24 * time.Hour
)

// RuleProposalsSettings configures operational limits for agent-submitted
// rule proposals (ptone/scion#10465). DB-only (no settings.yaml representation).
// Absent row or unset fields resolve to the defaults above.
type RuleProposalsSettings struct {
	MaxPendingPerAgent *int   `json:"max_pending_per_agent,omitempty"`
	ExpiryTTL          string `json:"expiry_ttl,omitempty"`
}

// EffectiveRuleProposalsConfig holds resolved, validated runtime values for
// rule proposal submission and expiry.
type EffectiveRuleProposalsConfig struct {
	MaxPendingPerAgent int
	ExpiryTTL          time.Duration
}

// DefaultRuleProposalsConfig returns the default effective configuration.
func DefaultRuleProposalsConfig() EffectiveRuleProposalsConfig {
	return EffectiveRuleProposalsConfig{
		MaxPendingPerAgent: DefaultRuleProposalsMaxPendingPerAgent,
		ExpiryTTL:          DefaultRuleProposalsExpiryTTL,
	}
}

// Resolve returns effective runtime values from s, falling back to defaults for
// unset fields and returning an error for out-of-range values.
func (s RuleProposalsSettings) Resolve() (EffectiveRuleProposalsConfig, error) {
	eff := DefaultRuleProposalsConfig()
	if s.MaxPendingPerAgent != nil {
		v := *s.MaxPendingPerAgent
		if v < MinRuleProposalsMaxPendingPerAgent || v > MaxRuleProposalsMaxPendingPerAgent {
			return EffectiveRuleProposalsConfig{}, fmt.Errorf("rule_proposals.max_pending_per_agent must be between %d and %d (got %d)",
				MinRuleProposalsMaxPendingPerAgent, MaxRuleProposalsMaxPendingPerAgent, v)
		}
		eff.MaxPendingPerAgent = v
	}
	if raw := strings.TrimSpace(s.ExpiryTTL); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return EffectiveRuleProposalsConfig{}, fmt.Errorf("rule_proposals.expiry_ttl: invalid duration %q: %w", raw, err)
		}
		if d < MinRuleProposalsExpiryTTL || d > MaxRuleProposalsExpiryTTL {
			return EffectiveRuleProposalsConfig{}, fmt.Errorf("rule_proposals.expiry_ttl must be between %s and %s (got %s)",
				MinRuleProposalsExpiryTTL, MaxRuleProposalsExpiryTTL, d)
		}
		eff.ExpiryTTL = d
	}
	return eff, nil
}

// ParseRuleProposalsDoc parses and validates a stored rule_proposals document.
func ParseRuleProposalsDoc(raw json.RawMessage) (RuleProposalsSettings, error) {
	var doc RuleProposalsSettings
	if len(bytes.TrimSpace(raw)) == 0 {
		return doc, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return RuleProposalsSettings{}, fmt.Errorf("rule_proposals settings: %w", err)
	}
	if dec.More() {
		return RuleProposalsSettings{}, fmt.Errorf("rule_proposals settings: trailing data")
	}
	if _, err := doc.Resolve(); err != nil {
		return RuleProposalsSettings{}, err
	}
	return doc, nil
}

func ruleProposalsSchema() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"max_pending_per_agent": map[string]interface{}{
				"type":    "integer",
				"minimum": MinRuleProposalsMaxPendingPerAgent,
				"maximum": MaxRuleProposalsMaxPendingPerAgent,
			},
			"expiry_ttl": map[string]interface{}{
				"type": "string",
			},
		},
		"additionalProperties": false,
	}
}
