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

package firepayload

import "github.com/GoogleCloudPlatform/scion/pkg/store"

// Revealer is the area-facing contract for per-request exec argv redaction
// and schedule creator resolution. Implemented in package hub by
// *execRevealer.
type Revealer interface {
	PayloadFor(eventType, raw string) string
	ResolveCreator(createdBy string) (string, string)
	PreloadCreators(schedules []store.Schedule)
	Reveals(agentID string) bool
}

// ScheduledRowView is the area-facing value view of a scheduled row
// (a schedule or scheduled event), carrying no pointers back into hub.
type ScheduledRowView struct {
	Attribution store.InitiatorAttribution
	// Edit marks a PATCH of a schedule definition. Pause and resume share
	// ActionUpdate with it, so agentScheduleEditAllowed keys on this flag.
	Edit bool
}

// ScheduledAccessView is the area-facing value view of a scheduled-event
// access decision, carrying no pointers back into hub.
type ScheduledAccessView struct {
	Allowed bool
	// Reason is logged for a denial.
	Reason string
	// ByPolicy is true when the authorization service denied the request,
	// the one user denial authorizeScheduledEventRow explains to the caller.
	ByPolicy bool
	// NotHeldByAgent is true when an agent caller addressed a row in its
	// project whose authority is held by another principal (or legacy unknown).
	NotHeldByAgent bool
}
