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

package gcp

import (
	"strings"
	"testing"
)

func TestIsWorkloadIdentityPoolPrincipal(t *testing.T) {
	valid := []string{
		"my-cluster-project.svc.id.goog",
		"p.svc.id.goog",
		"proj-123.svc.id.goog",
		"a1-b2.svc.id.goog",
		"my-proj.example.com.svc.id.goog",
		"a.0.svc.id.goog",
	}
	for _, s := range valid {
		if !IsWorkloadIdentityPoolPrincipal(s) {
			t.Errorf("IsWorkloadIdentityPoolPrincipal(%q) = false, want true", s)
		}
	}

	invalid := []string{
		"",
		".svc.id.goog",
		"svc.id.goog",
		"svc.id.goog.svc.id.goog",
		"proj.svc.id.goog.svc.id.goog",
		"evil.svc.id.goog.attacker.com",
		"proj.svc.id.goog[ns/sa]",
		"proj.svc.id.goog.",
		"UPPER.svc.id.goog",
		"BadProj.svc.id.goog",
		"proj..svc.id.goog",
		"bad..proj.svc.id.goog",
		"proj-.svc.id.goog",
		"-proj.svc.id.goog",
		"123proj.svc.id.goog",
		"a.-b.svc.id.goog",
		"a-.b.svc.id.goog",
		"a.b-.svc.id.goog",
		".a.svc.id.goog",
		"café.svc.id.goog",
		"proj_1.svc.id.goog",
		"proj space.svc.id.goog",
		strings.Repeat("a", 64) + ".svc.id.goog",
		strings.Repeat("a.", 130) + "a.svc.id.goog",
	}
	for _, s := range invalid {
		if IsWorkloadIdentityPoolPrincipal(s) {
			t.Errorf("IsWorkloadIdentityPoolPrincipal(%q) = true, want false", s)
		}
	}
}
