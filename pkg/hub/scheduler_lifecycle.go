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
	"context"
	"log/slog"
)

// startScheduler pauses zone-prefixed schedules and then starts the
// scheduler, so the evaluator's first tick never sees an active prefixed row.
func (s *Server) startScheduler(ctx context.Context) {
	s.pauseZonePrefixedSchedules(ctx)
	s.recoverAbandonedDetachedFiresOnStart(ctx)
	if s.wakeRetry != nil {
		if err := s.wakeRetry.Start(ctx); err != nil {
			slog.Warn("Scheduler: failed to start wake retry drainer", "error", err)
		}
	}
	s.scheduler.Start(ctx)
}
