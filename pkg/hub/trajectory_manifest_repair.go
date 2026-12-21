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
	"time"

	"go.opentelemetry.io/otel/metric"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/trajectoryrepair"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trajectoryretention"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	trajectoryManifestRepairJobName = "trajectory-manifest-repair"
	trajectoryRetentionJobName      = "trajectory-retention"
)

// MetricTrajectoryManifestRepair is the OTel counter name for trajectory
// segment manifest repair outcomes.
const MetricTrajectoryManifestRepair = trajectoryrepair.MetricManifestRepair

// NewOTelTrajectoryManifestRepairMetrics creates the OTel counter for
// trajectory segment manifest repairs.
func NewOTelTrajectoryManifestRepairMetrics(mp metric.MeterProvider) (*trajectoryrepair.OTelMetrics, error) {
	return trajectoryrepair.NewOTelMetrics(mp)
}

// SetTrajectoryManifestRepairMetrics installs the manifest repair metrics
// recorder on the server's repair sweeper.
func (s *Server) SetTrajectoryManifestRepairMetrics(m trajectoryrepair.Metrics) {
	if s == nil {
		return
	}
	s.trajectoryManifestRepairSweeper().SetMetrics(m)
}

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

// registerTrajectoryRetention registers the "trajectory-retention" recurring
// singleton job. Runs regardless of whether tokenomics.trajectory_capture is
// currently enabled so previously captured rows do not grow without bound.
func registerTrajectoryRetention(sched *Scheduler, st trajectoryretention.Store, nowFn func() time.Time) {
	sweeper := trajectoryretention.NewSweeper(
		st,
		trajectoryretention.WithNow(nowFn),
	)
	sched.RegisterRecurringSingleton(
		trajectoryRetentionJobName,
		trajectoryretention.DefaultIntervalMinutes,
		store.LockTrajectoryRetention,
		func(ctx context.Context) {
			ctx, cancel := context.WithTimeout(ctx, trajectoryretention.DefaultTickTimeout)
			defer cancel()
			sweeper.RunTick(ctx)
		},
	)
}
