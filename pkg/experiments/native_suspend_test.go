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

// TestNativeSuspendExperimentRegistered pins the hub.native_suspend entry: a
// server-only alpha experiment that ships off.
func TestNativeSuspendExperimentRegistered(t *testing.T) {
	e, ok := Default().Lookup(NativeSuspend)
	if !ok {
		t.Fatalf("%s is not registered", NativeSuspend)
	}
	if NativeSuspend != "hub.native_suspend" {
		t.Fatalf("frozen name changed: %q", NativeSuspend)
	}
	if e.Default {
		t.Fatal("native suspend must default to off")
	}
	if len(e.Layers) != 1 || !e.HasLayer(LayerServer) {
		t.Fatalf("must be a server-only experiment, got %v", e.Layers)
	}
	if e.Title != "Native runtime suspend" || e.Description == "" || e.Issue != "GoogleCloudPlatform/scion#5887" || e.Owner != "lifecycle" || e.Stage != StageAlpha || e.ReviewBy != "2027-03-31" {
		t.Fatalf("incomplete registration: %+v", e)
	}
}
