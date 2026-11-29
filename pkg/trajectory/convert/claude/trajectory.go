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

package claude

import (
	"fmt"
	"sort"

	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

// BuildTrajectories assembles streamed convert.Record values into complete
// ATIF-v1.8 Trajectory documents. Subagent sessions whose ParentSessionID
// matches a parent session are embedded in the parent's SubagentTrajectories
// with unique TrajectoryID values (ATIF-v1.7/v1.8 embedded form); orphan
// subagents are returned as standalone trajectories.
func BuildTrajectories(records []convert.Record) ([]*atifv18.Trajectory, error) {
	type sessionBucket struct {
		meta  *convert.SessionMeta
		steps []atifv18.Step
	}
	order := make([]string, 0)
	buckets := make(map[string]*sessionBucket)

	ensure := func(sid string) *sessionBucket {
		b, ok := buckets[sid]
		if !ok {
			b = &sessionBucket{}
			buckets[sid] = b
			order = append(order, sid)
		}
		return b
	}

	for _, r := range records {
		switch r.Type {
		case convert.RecordTypeATIFStep:
			if r.ATIFStep == nil || r.SessionID == "" {
				continue
			}
			b := ensure(r.SessionID)
			b.steps = append(b.steps, *r.ATIFStep)
		case convert.RecordTypeSessionMeta:
			if r.SessionMeta == nil || r.SessionMeta.SessionID == "" {
				continue
			}
			b := ensure(r.SessionMeta.SessionID)
			metaCopy := *r.SessionMeta
			b.meta = &metaCopy
		}
	}

	built := make(map[string]*atifv18.Trajectory, len(order))
	parentOf := make(map[string]string)

	for _, sid := range order {
		b := buckets[sid]
		if len(b.steps) == 0 {
			continue
		}
		agent := atifv18.Agent{
			Name:    "claude-code",
			Version: "unknown",
		}
		if b.meta != nil {
			agent = b.meta.Agent
			if b.meta.IsSubagent && b.meta.ParentSessionID != nil && *b.meta.ParentSessionID != "" {
				parentOf[sid] = *b.meta.ParentSessionID
			}
		}

		sidCopy := sid
		traj := &atifv18.Trajectory{
			SchemaVersion: atifv18.SchemaVersionV18,
			SessionID:     &sidCopy,
			Agent:         agent,
			Steps:         b.steps,
			FinalMetrics:  computeFinalMetrics(b.steps, nil),
		}
		if b.meta != nil && b.meta.IsSubagent {
			tid := sid
			traj.TrajectoryID = &tid
		}
		built[sid] = traj
	}

	// Attach child subagents to their parent trajectories in deterministic order.
	embedded := make(map[string]bool)
	for _, sid := range order {
		parentID, isChild := parentOf[sid]
		if !isChild {
			continue
		}
		parent, hasParent := built[parentID]
		child, hasChild := built[sid]
		if !hasParent || !hasChild {
			continue
		}
		parent.SubagentTrajectories = append(parent.SubagentTrajectories, *child)
		embedded[sid] = true
	}

	var result []*atifv18.Trajectory
	for _, sid := range order {
		if embedded[sid] {
			continue
		}
		traj, ok := built[sid]
		if !ok {
			continue
		}
		if len(traj.SubagentTrajectories) > 0 {
			// Recompute parent final_metrics to include embedded subagents.
			traj.FinalMetrics = computeFinalMetrics(traj.Steps, traj.SubagentTrajectories)
		}
		if err := atifv18.ValidateTrajectory(traj); err != nil {
			return nil, fmt.Errorf("validate assembled trajectory %s: %w", sid, err)
		}
		result = append(result, traj)
	}

	sort.SliceStable(result, func(i, j int) bool {
		si, sj := "", ""
		if result[i].SessionID != nil {
			si = *result[i].SessionID
		}
		if result[j].SessionID != nil {
			sj = *result[j].SessionID
		}
		return si < sj
	})

	return result, nil
}

// computeFinalMetrics sums prompt, completion, cached tokens, steps, and
// all-or-nothing cost across steps and embedded subagent trajectories.
func computeFinalMetrics(steps []atifv18.Step, subagents []atifv18.Trajectory) *atifv18.FinalMetrics {
	var (
		totalPrompt, totalCompletion, totalCached int64
		hasPrompt, hasCompletion, hasCached       bool
		totalCost                                 float64
		hasAnyCost                                bool
		allTokenStepsHaveCost                     = true
		totalSteps                                = len(steps)
	)

	addStep := func(s *atifv18.Step) {
		if s.Metrics == nil {
			return
		}
		hasTokens := false
		if s.Metrics.PromptTokens != nil {
			totalPrompt += *s.Metrics.PromptTokens
			hasPrompt = true
			hasTokens = true
		}
		if s.Metrics.CompletionTokens != nil {
			totalCompletion += *s.Metrics.CompletionTokens
			hasCompletion = true
			hasTokens = true
		}
		if s.Metrics.CachedTokens != nil {
			totalCached += *s.Metrics.CachedTokens
			hasCached = true
			hasTokens = true
		}
		if s.Metrics.CostUSD != nil {
			totalCost += *s.Metrics.CostUSD
			hasAnyCost = true
		} else if hasTokens {
			allTokenStepsHaveCost = false
		}
	}

	for i := range steps {
		addStep(&steps[i])
	}
	for i := range subagents {
		totalSteps += len(subagents[i].Steps)
		for j := range subagents[i].Steps {
			addStep(&subagents[i].Steps[j])
		}
	}

	fm := &atifv18.FinalMetrics{
		TotalSteps: &totalSteps,
	}
	if hasPrompt {
		v := totalPrompt
		fm.TotalPromptTokens = &v
	}
	if hasCompletion {
		v := totalCompletion
		fm.TotalCompletionTokens = &v
	}
	if hasCached {
		v := totalCached
		fm.TotalCachedTokens = &v
	}
	if hasAnyCost && allTokenStepsHaveCost {
		v := totalCost
		fm.TotalCostUSD = &v
	}
	return fm
}
