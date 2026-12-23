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

package voice

import "github.com/GoogleCloudPlatform/scion/pkg/voicememory"

// MemoryStore is the narrow persistence interface for Voice Mode personal
// memory (ptone/scion#12551), aliased from pkg/voicememory so entadapter can
// implement it without an import cycle against pkg/hub/voice.
type MemoryStore = voicememory.Store

// Domain type aliases for convenience within pkg/hub/voice.
type (
	MemoryKind       = voicememory.Kind
	MemoryRefKind    = voicememory.RefKind
	MemorySourceKind = voicememory.SourceKind
	MemoryEntry      = voicememory.Entry
	MemoryState      = voicememory.State
	MemoryListResult = voicememory.ListResult
	MemoryAuditActor = voicememory.AuditActor
)
