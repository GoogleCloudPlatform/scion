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

import "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"

// Test-only aliases preserving the legacy GitHubWebhook* names used by the
// unchanged G1 ingress and E2E test suites. Production code uses source.* and
// TriggerSourceSkipReason* directly.
const (
	GitHubWebhookStatusQueued              = source.RouteStatusQueued
	GitHubWebhookStatusDuplicate           = source.RouteStatusDuplicate
	GitHubWebhookStatusSkipped             = source.RouteStatusSkipped
	GitHubWebhookStatusIgnored             = source.RouteStatusIgnored
	GitHubWebhookStatusUnknownInstallation = source.RouteStatusUnknownInstallation
	GitHubWebhookStatusNoProject           = source.RouteStatusNoProject
	GitHubWebhookStatusError               = source.RouteStatusError

	GitHubWebhookSkipReasonQueueFull         = TriggerSourceSkipReasonQueueFull
	GitHubWebhookSkipReasonAttributesCeiling = "attributes_ceiling"
	GitHubWebhookSkipReasonInvalidEvent      = TriggerSourceSkipReasonInvalidEvent

	GitHubWebhookRoutingRoutedToPrimary = source.RoutingRoutedToPrimary
	GitHubWebhookRoutingStalePrimary    = source.RoutingStalePrimary
)

type (
	GitHubWebhookProjectEvent     = source.AcceptedEvent
	GitHubWebhookSkippedProject   = source.SkippedTarget
	GitHubWebhookAcceptedResponse = source.AcceptedResponse
)
