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

// AppSnapshotMount describes the immutable Scion Application snapshot to mount
// read-only into an agent container on create, start, or restart
// (ptone/scion#11027, design §4.5).
type AppSnapshotMount struct {
	Name       string `json:"name,omitempty"`
	Version    string `json:"version,omitempty"`
	Commit     string `json:"commit,omitempty"`
	MountName  string `json:"mountName"`
	Digest     string `json:"digest"`
	PathOnPATH bool   `json:"pathOnPath"`
}
