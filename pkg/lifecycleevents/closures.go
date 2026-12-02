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

package lifecycleevents

import "github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"

// RunClosureRule describes one lifecycle transition that can close an open run
// segment in Derive. Analytics consumers (such as BigQuery views) derive their
// closure-candidate predicates from RunClosureRules so new closing transitions
// in Derive cannot silently drift out of sync.
//
// Note: even when RequiresSegmentMetadataRevision is false, a transition such
// as launch_failed, stopped, or halted can still be emitted with a launch_id
// when no segment is open (for example, a pre-start timeout). Consumers must
// pair closures against an open `started` segment in transition_revision order
// rather than assuming every matching event closes a segment.
type RunClosureRule struct {
	// Transition is the telemetrycontract transition name.
	Transition string
	// RequiresSegmentMetadataRevision is true when the transition only ever
	// closes an open segment via ClosesOpenRun (which stamps
	// segment_metadata_revision on the wire), so events lacking
	// segment_metadata_revision (e.g. a post-stop deleted event carrying
	// AttrLaunch) must never be treated as closure candidates.
	RequiresSegmentMetadataRevision bool
}

// RunClosureRules returns the closed set of transitions that can close an open
// run segment in Derive (via Planned.ClosesOpenRun or Planned.ClosesSegment),
// in canonical order.
func RunClosureRules() []RunClosureRule {
	return []RunClosureRule{
		{Transition: telemetrycontract.TransitionStopped},
		{Transition: telemetrycontract.TransitionHalted},
		{Transition: telemetrycontract.TransitionLaunchFailed},
		{Transition: telemetrycontract.TransitionDeleted, RequiresSegmentMetadataRevision: true},
	}
}
