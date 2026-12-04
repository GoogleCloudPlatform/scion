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
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestMergeDispatchedAgent_ExitFields pins mergeDispatchedAgentConfig's
// separation of concerns (ptone/scion#9919): config retries merge only
// config/metadata fields and never mutate runtime status fields (phase, exit
// fields, activity, message); status writes go through persistDispatchedStatus
// -> UpdateAgentStatus.
func TestMergeDispatchedAgent_ExitFields(t *testing.T) {
	ec := 137
	dst := &store.Agent{
		Phase:      string(state.PhaseStopped),
		ExitReason: "crashed",
		ExitCode:   &ec,
		Image:      "old:v1",
	}
	src := &store.Agent{
		Phase:      string(state.PhaseRunning),
		ExitReason: "",
		ExitCode:   nil,
		Image:      "new:v2",
		Runtime:    "docker",
	}

	mergeDispatchedAgentConfig(dst, src)

	if dst.Image != "new:v2" || dst.Runtime != "docker" {
		t.Errorf("expected config fields merged, got image=%q runtime=%q", dst.Image, dst.Runtime)
	}
	if dst.Phase != string(state.PhaseStopped) {
		t.Errorf("expected phase untouched, got %q", dst.Phase)
	}
	if dst.ExitReason != "crashed" || dst.ExitCode == nil || *dst.ExitCode != 137 {
		t.Errorf("expected exit fields untouched, got reason=%q code=%v", dst.ExitReason, dst.ExitCode)
	}
}
