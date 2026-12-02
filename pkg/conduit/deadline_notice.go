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

package conduit

import (
	"encoding/json"
	"time"
)

// streamDeadlineNotice is the unsigned JSON payload carried in
// AuthRefresh{stream_id, credential} sent toward a user session when a
// tunnel's authorization deadline moves forward on renewal. It is
// informational status metadata only (never a target grant); older clients
// without OnStreamRenewal ignore the frame.
type streamDeadlineNotice struct {
	AuthzDeadline *time.Time `json:"authzDeadline,omitempty"`
}

// EncodeStreamDeadline encodes deadline for a user-side AuthRefresh stream
// notice. It returns nil when deadline is zero.
func EncodeStreamDeadline(deadline time.Time) []byte {
	if deadline.IsZero() {
		return nil
	}
	d := deadline.UTC()
	b, err := json.Marshal(streamDeadlineNotice{AuthzDeadline: &d})
	if err != nil {
		return nil
	}
	return b
}

// DecodeStreamDeadline decodes a payload produced by EncodeStreamDeadline.
// It returns (time.Time{}, false) for empty, malformed, or non-deadline
// payloads.
func DecodeStreamDeadline(b []byte) (time.Time, bool) {
	if len(b) == 0 {
		return time.Time{}, false
	}
	var n streamDeadlineNotice
	if err := json.Unmarshal(b, &n); err != nil || n.AuthzDeadline == nil || n.AuthzDeadline.IsZero() {
		return time.Time{}, false
	}
	return n.AuthzDeadline.UTC(), true
}
