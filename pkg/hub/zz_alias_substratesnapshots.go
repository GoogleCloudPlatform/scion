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

package hub

import (
	"github.com/GoogleCloudPlatform/scion/pkg/hub/substratesnapshots"
)

// Type aliases for Substrate snapshot wire types moved to
// pkg/hub/substratesnapshots so callers and tests in package hub keep
// compiling with identical types.
type (
	SnapshotTagRequest  = substratesnapshots.SnapshotTagRequest
	RevertAgentRequest  = substratesnapshots.RevertAgentRequest
	SnapshotTagInfo     = substratesnapshots.SnapshotTagInfo
	SnapshotTagResponse = substratesnapshots.SnapshotTagResponse
	RevertAgentResponse = substratesnapshots.RevertAgentResponse
)
