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

package geminicli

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
			Name:    AgentName,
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
			FinalMetrics:  computeFinalMetrics(b.steps),
		}
		built[sid] = traj
	}

	// Attach subagent trajectories to their parent when the parent exists.
	embedded := make(map[string]bool)
	childrenByParent := make(map[string][]string)
	for childSID, parentSID := range parentOf {
		if _, hasParent := built[parentSID]; hasParent && childSID != parentSID {
			childrenByParent[parentSID] = append(childrenByParent[parentSID], childSID)
			embedded[childSID] = true
		}
	}
	for parentSID, childSIDs := range childrenByParent {
		sort.Strings(childSIDs)
		parent := built[parentSID]
		subTrajs := make([]atifv18.Trajectory, 0, len(childSIDs))
		for _, childSID := range childSIDs {
			child := built[childSID]
			cid := childSID
			subTrajs = append(subTrajs, atifv18.Trajectory{
				SchemaVersion: atifv18.SchemaVersionV18,
				SessionID:     &cid,
				TrajectoryID:  &cid,
				Agent:         child.Agent,
				Steps:         child.Steps,
				FinalMetrics:  child.FinalMetrics,
			})
		}
		parent.SubagentTrajectories = subTrajs
	}

	out := make([]*atifv18.Trajectory, 0, len(built))
	for _, sid := range order {
		if embedded[sid] {
			continue
		}
		if traj, ok := built[sid]; ok {
			if err := atifv18.ValidateTrajectory(traj); err != nil {
				return nil, fmt.Errorf("validate trajectory %s: %w", sid, err)
			}
			out = append(out, traj)
		}
	}
	return out, nil
}

func computeFinalMetrics(steps []atifv18.Step) *atifv18.FinalMetrics {
	var (
		totalPrompt     int64
		totalCompletion int64
		totalCached     int64
		hasPrompt       bool
		hasCompletion   bool
		hasCached       bool
	)
	for _, s := range steps {
		if s.Metrics == nil {
			continue
		}
		if s.Metrics.PromptTokens != nil {
			totalPrompt += *s.Metrics.PromptTokens
			hasPrompt = true
		}
		if s.Metrics.CompletionTokens != nil {
			totalCompletion += *s.Metrics.CompletionTokens
			hasCompletion = true
		}
		if s.Metrics.CachedTokens != nil {
			totalCached += *s.Metrics.CachedTokens
			hasCached = true
		}
	}
	totalSteps := len(steps)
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
	return fm
}
