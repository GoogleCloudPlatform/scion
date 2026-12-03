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
	"context"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	ruleProposalSweepIntervalMinutes = 1
	ruleProposalSweepBatch           = 200
	ruleProposalSweepTimeout         = 30 * time.Second
)

// registerRuleProposalExpiry registers the "rule-proposal-expiry" recurring
// singleton job. Must be called before the scheduler starts.
func (s *Server) registerRuleProposalExpiry(sched *Scheduler) {
	sched.RegisterRecurringSingleton("rule-proposal-expiry", ruleProposalSweepIntervalMinutes,
		store.LockRuleProposalExpiry, func(ctx context.Context) {
			ctx, cancel := context.WithTimeout(ctx, ruleProposalSweepTimeout)
			defer cancel()
			if _, err := s.sweepExpiredRuleProposals(ctx, time.Now().UTC()); err != nil {
				slog.Error("rule_proposals: expiry sweep failed", "error", err)
			}
		})
}

// sweepExpiredRuleProposals transitions overdue pending rule proposals to
// expired via TransitionRuleProposalStatus and closes their linked decision
// cards. Returns the number of proposals transitioned.
func (s *Server) sweepExpiredRuleProposals(ctx context.Context, now time.Time) (int, error) {
	if s == nil || s.store == nil {
		return 0, nil
	}
	now = now.UTC().Truncate(time.Microsecond)
	expiredTotal := 0
	for {
		res, err := s.store.ListRuleProposals(ctx, store.RuleProposalFilter{
			Status:        store.RuleProposalStatusPending,
			ExpiresBefore: &now,
		}, store.ListOptions{
			Limit:          ruleProposalSweepBatch,
			SkipTotalCount: true,
		})
		if err != nil {
			return expiredTotal, err
		}
		if len(res.Items) == 0 {
			break
		}
		for i := range res.Items {
			prop := &res.Items[i]
			updated, transitioned, terr := s.store.TransitionRuleProposalStatus(
				ctx,
				prop.ID,
				store.RuleProposalStatusPending,
				store.RuleProposalStatusExpired,
				store.RuleProposalTransition{DecidedAt: &now},
			)
			if terr != nil {
				return expiredTotal, terr
			}
			if transitioned {
				expiredTotal++
				s.closeRuleProposalDecisionCard(ctx, updated, "proposal expired")
			}
		}
		if len(res.Items) < ruleProposalSweepBatch {
			break
		}
	}
	return expiredTotal, nil
}
