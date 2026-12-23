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

import (
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ContinuityStore is the narrow persistence seam for Voice Mode DB-backed
// continuity (ptone/scion#12550).
type ContinuityStore = store.VoiceContinuityStore

const (
	// DefaultReconcileWindow is the default duration an unresolved send intent
	// remains in "Still checking delivery" before transitioning to "unconfirmed".
	DefaultReconcileWindow = 30 * time.Second

	// DefaultContinuationTTL is the rolling expiry for voice_continuations rows.
	DefaultContinuationTTL = 24 * time.Hour

	// DefaultPlaybackLeaseTTL is the default DB-clock TTL for playback leases.
	DefaultPlaybackLeaseTTL = 15 * time.Second

	// DefaultPlaybackLeaseRenewInterval is the periodic renewal interval for an
	// active playback lease.
	DefaultPlaybackLeaseRenewInterval = 5 * time.Second

	// DefaultMaxUnresolvedIntentsPerUser bounds the number of unresolved
	// intents reconciled on a single reconnect.
	DefaultMaxUnresolvedIntentsPerUser = 32
)
