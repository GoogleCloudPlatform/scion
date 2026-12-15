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

package hub

import (
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
)

// registerTriggerRules builds the Stage 1 trigger CEL environment over Stage 1
// limits and default cache config, registers it on s.celDialect, grants consumer
// "trigger" pure CEL admission on s.rules, and attaches the shared
// *triggerrule.Rules wrapper to s.triggerRules.
//
// Registration performs no network I/O and reads neither the database nor the
// operational settings store.
func (s *Server) registerTriggerRules() error {
	if s.rules == nil || s.celDialect == nil {
		return fmt.Errorf("triggers: cannot register rules before rule engine and CEL dialect are initialized")
	}
	celEng, err := celengine.New(
		triggerrule.Env(),
		triggerrule.Stage1Limits(),
		triggerrule.Stage1CacheConfig(),
	)
	if err != nil {
		return fmt.Errorf("create trigger CEL engine: %w", err)
	}
	if err := s.celDialect.RegisterEnvironment(celEng); err != nil {
		return fmt.Errorf("register trigger CEL environment: %w", err)
	}
	agentCELEng, err := celengine.New(
		triggerrule.AgentEnv(),
		triggerrule.Stage1Limits(),
		triggerrule.Stage1CacheConfig(),
	)
	if err != nil {
		return fmt.Errorf("create trigger agent CEL engine: %w", err)
	}
	if err := s.celDialect.RegisterEnvironment(agentCELEng); err != nil {
		return fmt.Errorf("register trigger agent CEL environment: %w", err)
	}
	if err := s.rules.AllowConsumerDialects(
		triggerrule.ConsumerName,
		ruleengine.Grant(ruleengine.DialectCEL),
		ruleengine.GrantIO(systemone.DialectName),
	); err != nil {
		return fmt.Errorf("grant trigger rule dialects: %w", err)
	}
	if err := systemone.RegisterConsumerEnvironment(
		s.rules,
		triggerrule.ConsumerName,
		trigger.SystemOneContentEnv(),
	); err != nil {
		return fmt.Errorf("register trigger system_one content environment: %w", err)
	}
	if err := systemone.RegisterConsumerEnvironment(
		s.rules,
		triggerrule.ConsumerName,
		trigger.SystemOneChatContentEnv(),
	); err != nil {
		return fmt.Errorf("register trigger chat system_one content environment: %w", err)
	}
	if err := systemone.RegisterConsumerEnvironment(
		s.rules,
		triggerrule.ConsumerName,
		trigger.SystemOneAgentContentEnv(),
	); err != nil {
		return fmt.Errorf("register trigger agent system_one content environment: %w", err)
	}
	trRules, err := triggerrule.New(s.rules)
	if err != nil {
		return fmt.Errorf("create trigger rules wrapper: %w", err)
	}
	s.triggerRules = trRules
	return nil
}

// TriggerRules returns the Hub Server's shared *triggerrule.Rules wrapper.
func (s *Server) TriggerRules() *triggerrule.Rules {
	if s == nil {
		return nil
	}
	return s.triggerRules
}

// invalidateTriggerRuleCache removes cached compiled programs bound to
// (projectID, triggerID, revision) across registered dialects (3b-1 F4).
// Passing revision <= 0 invalidates every revision of triggerID.
func (s *Server) invalidateTriggerRuleCache(projectID, triggerID string, revision int64) {
	if s == nil || s.triggerRules == nil || triggerID == "" {
		return
	}
	scope := celengine.CacheScope{
		Consumer:  triggerrule.ConsumerName,
		ProjectID: projectID,
		ID:        triggerID,
		Revision:  revision,
	}
	s.invalidateTriggerScopeAllDialects(scope)
}

// invalidateTriggerRuleCacheForProject removes all cached trigger programs
// scoped to projectID (3b-1 F4 / project cascade deletion).
func (s *Server) invalidateTriggerRuleCacheForProject(projectID string) {
	if s == nil || s.triggerRules == nil || projectID == "" {
		return
	}
	s.invalidateTriggerScopeAllDialects(celengine.CacheScope{
		Consumer:  triggerrule.ConsumerName,
		ProjectID: projectID,
	})
}

func (s *Server) invalidateTriggerScopeAllDialects(scope celengine.CacheScope) {
	if s.rules != nil {
		for _, d := range s.rules.Dialects() {
			s.triggerRules.Invalidate(d, scope)
		}
		return
	}
	s.triggerRules.Invalidate(ruleengine.DialectCEL, scope)
}
