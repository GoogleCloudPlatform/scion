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

package experiments

import "testing"

// TestAutoShutoffExperimentRegistered pins the hub.auto_shutoff entry: an
// alpha server+web experiment that ships default-off.
func TestAutoShutoffExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(AutoShutoff)
	if !ok {
		t.Fatalf("%s is not registered", AutoShutoff)
	}
	if AutoShutoff != "hub.auto_shutoff" {
		t.Fatalf("frozen name changed: %q", AutoShutoff)
	}
	if e.Default {
		t.Fatal("auto shut-off experiment must default to off")
	}
	if len(e.Layers) != 2 || !e.HasLayer(LayerServer) || !e.HasLayer(LayerWeb) {
		t.Fatalf("must gate LayerServer and LayerWeb, got %v", e.Layers)
	}
	if e.Title == "" || e.Description == "" || e.Issue != "GoogleCloudPlatform/scion#4789" || e.Owner != "lifecycle" || e.Stage != StageAlpha || e.ReviewBy != "2027-06-30" {
		t.Fatalf("incomplete registration: %+v", e)
	}
}
