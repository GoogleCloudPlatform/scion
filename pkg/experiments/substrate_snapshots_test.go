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

func TestSubstrateSnapshotsExperimentRegistered(t *testing.T) {
	exp, ok := Default().Lookup(SubstrateSnapshots)
	if !ok {
		t.Fatalf("%q not registered in DefaultRegistry", SubstrateSnapshots)
	}
	if exp.Default {
		t.Fatalf("%q Default = true, want false (opt-in alpha)", SubstrateSnapshots)
	}
	if !exp.HasLayer(LayerServer) {
		t.Fatalf("%q must gate LayerServer, got %v", SubstrateSnapshots, exp.Layers)
	}
	if exp.Stage != StageAlpha {
		t.Fatalf("%q Stage = %q, want %q", SubstrateSnapshots, exp.Stage, StageAlpha)
	}
}
