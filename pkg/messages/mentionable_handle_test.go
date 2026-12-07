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

package messages

import "testing"

func TestIsMentionableHandle(t *testing.T) {
	tests := []struct {
		handle string
		want   bool
	}{
		{"alice-smith", true},
		{"alice", true},
		{"a", true},
		{"user_1", true},
		{"v1.2+build-3", true},
		{"alice-", true},
		{"cafe", true},
		{"", false},
		{"-alice", false},
		{".alice", false},
		{"+alice", false},
		{"alice.", false},
		{"alice+", false},
		{"josé-garcía", false},
		{"o'brien", false},
		{"alice@example.com", false},
		{"alice smith", false},
		{"10", false},
		{"5aaf533a", false},
	}

	for _, tt := range tests {
		if got := IsMentionableHandle(tt.handle); got != tt.want {
			t.Errorf("IsMentionableHandle(%q) = %v, want %v", tt.handle, got, tt.want)
		}
	}
}
