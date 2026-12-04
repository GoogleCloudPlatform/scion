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

package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"
)

// replyMsgLeaseError is the failure message returned when the bridge cannot
// verify or acquire the same-caller reply-wait lease (fail closed).
const replyMsgLeaseError = "Failed to acquire reply wait lease."

// replyWaitLeaseStore coordinates the same-caller reply-wait concurrency guard
// across standalone bridge replicas. Implementations must provide atomic
// compare-and-set lease acquisition keyed by waitKey, holder-verified
// heartbeats, and holder-verified release.
//
// Threat model: in standalone multi-replica deployments, concurrent calls for
// the same principal and agent (including calls without a caller sharing the
// admin conversation) must never poll the same conversation concurrently, or
// one replica could pick up and return the other call's reply. All store errors
// and missing/invalid bindings fail closed.
type replyWaitLeaseStore interface {
	AcquireReplyWait(ctx context.Context, key, holder, taskID string, ttl time.Duration) (bool, error)
	HeartbeatReplyWait(ctx context.Context, key, holder string, ttl time.Duration) error
	ReleaseReplyWait(ctx context.Context, key, holder string) error
}

// hashReplyWaitKey hashes a replyWaitKey into a fixed-length lowercase hex
// SHA-256 digest. PostgreSQL TEXT columns reject NUL bytes (\x00), which
// replyWaitKey uses as a delimiter; hashing makes any key Postgres-safe
// without losing collision resistance or storing raw principal IDs in the
// lease table.
func hashReplyWaitKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// newReplyWaitHolder generates a per-call unique holder token for a reply-wait
// lease. Including a random nonce ensures that two concurrent calls on the same
// replica (or continuations of the same task) cannot steal or release each
// other's lease.
func newReplyWaitHolder(taskID string) string {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Sprintf("%s:%s:%d", OwnerID(), taskID, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s:%s:%s", OwnerID(), taskID, hex.EncodeToString(nonce[:]))
}
