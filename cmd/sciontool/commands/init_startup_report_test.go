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

package commands

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

func TestBuildInitStartupStatusUpdate_PopulatesProvenanceAndWarnings(t *testing.T) {
	t.Setenv(api.EnvImageVersion, "v0.12.0")
	t.Setenv(api.EnvImageRevision, "1e823035")
	resetInitStartupWarnings()
	t.Cleanup(resetInitStartupWarnings)

	recordInitStartupWarning("test startup warning")

	upd := buildInitStartupStatusUpdate(time.Now().Add(-25*time.Millisecond), "2026-12-14T00:00:00Z")
	if upd.Phase != state.PhaseRunning || upd.Activity != state.ActivityInitializing {
		t.Fatalf("Phase/Activity = %q/%q, want running/initializing", upd.Phase, upd.Activity)
	}
	if upd.ReportedRuntime == nil {
		t.Fatal("ReportedRuntime is nil, want populated")
	}
	if upd.ReportedRuntime.ImageVersion != "v0.12.0" {
		t.Errorf("ImageVersion = %q, want %q", upd.ReportedRuntime.ImageVersion, "v0.12.0")
	}
	if upd.ReportedRuntime.ImageRevision != "1e823035" {
		t.Errorf("ImageRevision = %q, want %q", upd.ReportedRuntime.ImageRevision, "1e823035")
	}
	if upd.ReportedRuntime.SciontoolVersion != strings.TrimSpace(version.Short()) {
		t.Errorf("SciontoolVersion = %q, want %q", upd.ReportedRuntime.SciontoolVersion, strings.TrimSpace(version.Short()))
	}
	if !slices.IsSorted(upd.ReportedRuntime.Capabilities) {
		t.Errorf("Capabilities not sorted: %v", upd.ReportedRuntime.Capabilities)
	}
	if !slices.Contains(upd.ReportedRuntime.Capabilities, api.ImageCapNetnsSetup) {
		t.Errorf("Capabilities %v missing %q", upd.ReportedRuntime.Capabilities, api.ImageCapNetnsSetup)
	}
	if len(upd.StartupWarnings) != 1 || upd.StartupWarnings[0] != "test startup warning" {
		t.Errorf("StartupWarnings = %v, want [test startup warning]", upd.StartupWarnings)
	}
}

func TestHeartbeatStatusUpdate_OmitsProvenanceAndWarnings(t *testing.T) {
	hb := hub.StatusUpdate{Heartbeat: true}
	raw, err := json.Marshal(hb)
	if err != nil {
		t.Fatalf("json.Marshal(heartbeat): %v", err)
	}
	if strings.Contains(string(raw), "reportedRuntime") {
		t.Errorf("heartbeat JSON unexpectedly contained reportedRuntime: %s", raw)
	}
	if strings.Contains(string(raw), "startupWarnings") {
		t.Errorf("heartbeat JSON unexpectedly contained startupWarnings: %s", raw)
	}
}
