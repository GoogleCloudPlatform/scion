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

package pi

import (
	"fmt"
	"sort"

	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

// BuildTrajectories assembles streamed convert.Record values into complete
// ATIF-v1.8 Trajectory documents, validating each assembled trajectory against
// the Harbor ATIF-v1.8 schema and semantics.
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

	var result []*atifv18.Trajectory
	for _, sid := range order {
		b := buckets[sid]
		if len(b.steps) == 0 {
			continue
		}
		agent := atifv18.Agent{
			Name:    AgentName,
			Version: "unknown",
		}
		if b.meta != nil {
			agent = b.meta.Agent
		}

		sidCopy := sid
		traj := &atifv18.Trajectory{
			SchemaVersion: atifv18.SchemaVersionV18,
			SessionID:     &sidCopy,
			Agent:         agent,
			Steps:         b.steps,
			FinalMetrics:  computeFinalMetrics(b.steps),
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

func computeFinalMetrics(steps []atifv18.Step) *atifv18.FinalMetrics {
	var (
		totalPrompt, totalCompletion, totalCached int64
		hasPrompt, hasCompletion, hasCached       bool
		totalCost                                 float64
		hasAnyCost                                bool
		allTokenStepsHaveCost                     = true
		totalSteps                                = len(steps)
	)

	for i := range steps {
		s := &steps[i]
		if s.Metrics == nil {
			continue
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

	fm := &atifv18.FinalMetrics{
		TotalSteps: &totalSteps,
	}
	if hasPrompt {
		fm.TotalPromptTokens = &totalPrompt
	}
	if hasCompletion {
		fm.TotalCompletionTokens = &totalCompletion
	}
	if hasCached {
		fm.TotalCachedTokens = &totalCached
	}
	if hasAnyCost && allTokenStepsHaveCost {
		fm.TotalCostUSD = &totalCost
	}
	return fm
}
