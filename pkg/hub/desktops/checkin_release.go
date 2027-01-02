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

package desktops

import (
	"context"
	"log/slog"
	"time"
)

// GuestReleaser releases one bound guest connection. *GuestCredentials
// implements it.
type GuestReleaser interface {
	Release(ctx context.Context, bindingID, sessionID string) (bool, error)
}

// ReleaseGuestConnection releases sessionID from its binding, detached from
// ctx's cancellation and bounded by timeout. The release is conditional on the
// session id, so a delayed one never disturbs a newer connection. A failure or
// timeout is logged as unresolved and returned.
func ReleaseGuestConnection(ctx context.Context, rel GuestReleaser, bindingID, sessionID, allocationID string, timeout time.Duration) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if _, err := rel.Release(rctx, bindingID, sessionID); err != nil {
		slog.Warn("Conduit: releasing a desktop guest connection is unresolved",
			"allocation_id", allocationID, "session_id", sessionID, "error", err)
		return err
	}
	return nil
}
