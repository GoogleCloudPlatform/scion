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

package api

import "testing"

func TestDeleteRemovesAgentFiles(t *testing.T) {
	tests := []struct {
		name          string
		deleteFiles   bool
		soft          bool
		retainFiles   bool
		purgeRetained bool
		localOnly     bool
		want          bool
	}{
		{name: "hard delete with files", deleteFiles: true, want: true},
		{name: "hard delete without files", deleteFiles: false, want: false},
		{name: "soft delete retain_files=false removes files", deleteFiles: true, soft: true, retainFiles: false, want: true},
		{name: "soft delete retain_files=true keeps files", deleteFiles: true, soft: true, retainFiles: true, want: false},
		{name: "soft delete without deleteFiles keeps files", deleteFiles: false, soft: true, retainFiles: false, want: false},
		{name: "purgeRetained removes files", deleteFiles: true, purgeRetained: true, want: true},
		{name: "localOnly never holds/removes target files", deleteFiles: true, localOnly: true, want: false},
		{name: "localOnly overrides purgeRetained", deleteFiles: true, purgeRetained: true, localOnly: true, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DeleteRemovesAgentFiles(tc.deleteFiles, tc.soft, tc.retainFiles, tc.purgeRetained, tc.localOnly)
			if got != tc.want {
				t.Fatalf("DeleteRemovesAgentFiles(%v, %v, %v, %v, %v) = %v, want %v",
					tc.deleteFiles, tc.soft, tc.retainFiles, tc.purgeRetained, tc.localOnly, got, tc.want)
			}
		})
	}
}
