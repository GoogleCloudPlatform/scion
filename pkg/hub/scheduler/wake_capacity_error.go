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

package scheduler

import "fmt"

// WakeCapacityError is returned by wakeFireTarget when waking a target agent
// for a scheduled message is refused because the target's Runtime Broker is at
// its max_agents_per_broker capacity limit.
//
// Error() intentionally preserves the exact legacy format
// ("failed to wake agent %s: %s: %s") so sanitizeTriggerFireError and existing
// log/error assertions remain unaffected.
type WakeCapacityError struct {
	AgentSlug       string
	RuntimeBrokerID string
	Count           int
	Limit           int
	Code            string
	Message         string
}

// Error implements error.
func (e *WakeCapacityError) Error() string {
	return fmt.Sprintf("failed to wake agent %s: %s: %s", e.AgentSlug, e.Code, e.Message)
}
