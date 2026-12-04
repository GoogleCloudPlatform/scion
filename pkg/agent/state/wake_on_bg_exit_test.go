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

package state

import "testing"

func TestWakeOnBackgroundExitEnabled(t *testing.T) {
	envMap := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}

	cases := []struct {
		name string
		env  map[string]string
		want bool
	}{
		{name: "unset", env: nil, want: false},
		{name: "hint true", env: map[string]string{WakeOnBackgroundExitHintEnv: "true"}, want: true},
		{name: "hint 1", env: map[string]string{WakeOnBackgroundExitHintEnv: " 1 "}, want: true},
		{name: "hint TRUE", env: map[string]string{WakeOnBackgroundExitHintEnv: "TRUE"}, want: true},
		{name: "hint false", env: map[string]string{WakeOnBackgroundExitHintEnv: "false"}, want: false},
		{name: "override enables over unset", env: map[string]string{WakeOnBackgroundExitEnv: "true"}, want: true},
		{name: "override disables over hint", env: map[string]string{
			WakeOnBackgroundExitHintEnv: "true",
			WakeOnBackgroundExitEnv:     "false",
		}, want: false},
		{name: "override 0 disables over hint", env: map[string]string{
			WakeOnBackgroundExitHintEnv: "true",
			WakeOnBackgroundExitEnv:     "0",
		}, want: false},
		{name: "override 1 enables over hint false", env: map[string]string{
			WakeOnBackgroundExitHintEnv: "false",
			WakeOnBackgroundExitEnv:     "1",
		}, want: true},
	}

	if WakeOnBackgroundExitEnabled(nil) {
		t.Fatal("WakeOnBackgroundExitEnabled(nil) = true, want false")
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := WakeOnBackgroundExitEnabled(envMap(tc.env)); got != tc.want {
				t.Errorf("WakeOnBackgroundExitEnabled(%v) = %v, want %v", tc.env, got, tc.want)
			}
		})
	}
}
