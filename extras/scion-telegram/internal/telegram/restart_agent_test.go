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

package telegram

import "testing"

func TestParseRestartArgs(t *testing.T) {
	cases := []struct {
		in             string
		group          bool
		project, agent string
		ok             bool
	}{
		{"/restart stale", true, "", "stale", true},
		{"/restart", true, "", "", false},
		{"/restart alpha stale", true, "", "", false},
		{"/restart alpha stale", false, "alpha", "stale", true},
		{"/restart@scion_bot alpha stale", false, "alpha", "stale", true},
		{"/restart stale", false, "", "", false},
	}
	for _, c := range cases {
		project, agent, ok := parseRestartArgs(c.in, c.group)
		if project != c.project || agent != c.agent || ok != c.ok {
			t.Errorf("parseRestartArgs(%q, %v) = %q, %q, %v", c.in, c.group, project, agent, ok)
		}
	}
}
