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

import "time"

// GitHubTriggersProjectReadiness is the project-scoped readiness view (§10.2):
// project members see overall readiness and missing App items without hub-level
// webhook configuration fields.
type GitHubTriggersProjectReadiness struct {
	Ready                      bool       `json:"ready"`
	MissingEvents              []string   `json:"missing_events"`
	MissingPermissions         []string   `json:"missing_permissions"`
	OptionalMissingEvents      []string   `json:"optional_missing_events,omitempty"`
	OptionalMissingPermissions []string   `json:"optional_missing_permissions,omitempty"`
	AppSlug                    string     `json:"app_slug,omitempty"`
	CheckedAt                  *time.Time `json:"checked_at,omitempty"`
	Error                      string     `json:"error,omitempty"`
}
