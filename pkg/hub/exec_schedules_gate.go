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

import "github.com/GoogleCloudPlatform/scion/pkg/experiments"

// execSchedulesEnabled reports whether the hub accepts and fires exec
// events: hub.exec_schedules and the hub.conduit it requires are both on
// (D8). It does not need a conduit router: authoring needs none, and the
// fire path's exec-start client checks routability itself.
func (s *Server) execSchedulesEnabled() bool {
	return s.experimentEnabled(experiments.ExecSchedules) && s.experimentEnabled(conduitExperiment)
}
