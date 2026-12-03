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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trajectoryrepair"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const trajectoryManifestRepairJobName = "trajectory-manifest-repair"

func (s *Server) trajectoryManifestRepairSweeper() *trajectoryrepair.Sweeper {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trajectoryRepairSweeper == nil {
		s.trajectoryRepairSweeper = trajectoryrepair.NewSweeper(
			s.store,
			s.GetStorage,
			trajectoryrepair.WithNow(s.trajectoryNow),
		)
	}
	return s.trajectoryRepairSweeper
}

// registerTrajectoryManifestRepair registers the "trajectory-manifest-repair"
// recurring singleton job. Runs regardless of whether tokenomics.trajectory_capture
// is currently enabled so turning capture off does not strand broken rows.
func (s *Server) registerTrajectoryManifestRepair(sched *Scheduler) {
	sweeper := s.trajectoryManifestRepairSweeper()
	sched.RegisterRecurringSingleton(
		trajectoryManifestRepairJobName,
		trajectoryrepair.DefaultIntervalMinutes,
		store.LockTrajectoryManifestRepair,
		func(ctx context.Context) {
			ctx, cancel := context.WithTimeout(ctx, trajectoryrepair.DefaultTickTimeout)
			defer cancel()
			sweeper.RunTick(ctx)
		},
	)
}
