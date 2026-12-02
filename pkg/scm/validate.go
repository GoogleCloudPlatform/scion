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

package scm

import "regexp"

// validSegmentRe matches valid repository path segments (owner, group,
// subgroup, org, project, workspace, or repo name).
var validSegmentRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// ValidSegment reports whether s is a valid SCM repository path segment:
// non-empty, matching [a-zA-Z0-9._-]+, and neither "." nor "..".
func ValidSegment(s string) bool {
	if s == "." || s == ".." {
		return false
	}
	return validSegmentRe.MatchString(s)
}
