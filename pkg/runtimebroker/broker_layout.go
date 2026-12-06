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

package runtimebroker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/brokerlayout"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
)

const (
	// healthCheckLayout is the /healthz check key for the broker's on-disk
	// layout audit (ptone/scion#11151, ptone/scion#11152, design D3).
	healthCheckLayout = "layout"

	// brokerLayoutRepairWait bounds how long a concurrent launch waits on the
	// broker-wide layout mutex while another launch runs Apply (§6.3).
	brokerLayoutRepairWait = 30 * time.Second
)

// layoutProjectSlug resolves the project slug for launch-time layout checks
// from an explicit slug or from a hub-managed project path.
func layoutProjectSlug(explicitSlug, projectPath string) string {
	if explicitSlug != "" {
		return explicitSlug
	}
	if projectPath == "" {
		return ""
	}
	clean := filepath.Clean(projectPath)
	if filepath.Base(clean) == config.DotScion {
		clean = filepath.Dir(clean)
	}
	parent := filepath.Base(filepath.Dir(clean))
	base := filepath.Base(clean)
	switch parent {
	case config.ProjectsDir:
		return base
	case config.ProjectConfigsDir:
		if slug := config.ExtractSlugFromExternalDir(base); slug != "" {
			return slug
		}
	}
	return strings.TrimSpace(explicitSlug)
}

func (s *Server) updateLayoutState(rep *brokerlayout.Report) {
	s.layoutReport.Store(rep)
	s.layoutDegraded.Store(rep != nil && rep.HasUnrepairableHost())
}

// scanBrokerLayoutAtStartup runs the read-only broker layout scan during
// startServices (never Apply, per D6). Host-wide unrepairable findings put the
// broker into degraded mode (/healthz reports layout: degraded + finding codes
// without host paths, per D3) rather than refusing to start.
func (s *Server) scanBrokerLayoutAtStartup(globalDir string) error {
	rep, err := brokerlayout.Scan(globalDir)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return nil
		}
		return fmt.Errorf("broker layout scan: %w", err)
	}
	s.updateLayoutState(rep)

	for _, f := range rep.UnrepairableHost() {
		slog.Error("broker layout: host-wide finding; launches refused until fixed", f.LogAttrs()...)
	}
	for _, f := range rep.UnrepairableProject("") {
		slog.Error("broker layout: project finding; launches for this project refused until fixed", f.LogAttrs()...)
	}
	for _, f := range rep.Repairable() {
		slog.Warn("broker layout: repairable finding; will be repaired on first launch while broker.layout_repair is enabled", f.LogAttrs()...)
	}
	for _, f := range rep.Findings {
		if f.Disposition == brokerlayout.Advisory {
			slog.Info("broker layout: advisory finding", f.LogAttrs()...)
		}
	}
	return nil
}

func (s *Server) acquireLayoutRepairLock(ctx context.Context, wait time.Duration) (func(), bool) {
	s.layoutRepairMuOnce.Do(func() {
		s.layoutRepairMu = make(chan struct{}, 1)
	})
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case s.layoutRepairMu <- struct{}{}:
		return func() { <-s.layoutRepairMu }, true
	case <-ctx.Done():
		return nil, false
	case <-timer.C:
		return nil, false
	}
}

// checkAndRepairBrokerLayout performs the launch-time scoped re-check (§6.1, §6.3).
//   - Fast path (no findings for host + projectSlug): takes no mutex/lock and
//     makes zero disk writes. If the broker was previously degraded and an
//     operator fixed the host-wide findings externally, refreshes /healthz back
//     to ok without a restart.
//   - Repairable findings + experiment broker.layout_repair ON: takes the
//     broker-wide layout mutex (30s bounded wait), runs whole-host Apply,
//     re-scans, updates /healthz, and proceeds.
//   - Repairable findings + experiment OFF: refuses clearly naming the
//     experiment without modifying disk.
//   - Unrepairable findings remaining: refuses clearly without leaking host paths.
func (s *Server) checkAndRepairBrokerLayout(ctx context.Context, projectSlug, agentName string, defaults *api.HubAgentDefaults) *startContextError {
	// Only run launch-time layout checks once startServices has completed the
	// startup scan. Isolated handler unit tests that construct a Server via
	// New() without startServices bypass startup hooks.
	if s.layoutReport.Load() == nil {
		return nil
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return nil
	}

	scopedRep, err := brokerlayout.ScanScope(globalDir, projectSlug)
	if err != nil {
		if errors.Is(err, errors.ErrUnsupported) {
			return nil
		}
		slog.Error("broker layout: scoped re-check failed", "slug", projectSlug, "error", err)
		return &startContextError{
			Status:  http.StatusInternalServerError,
			Code:    "runtime_error",
			Message: "broker layout check failed; run scion doctor on the broker host",
		}
	}

	repFindings := scopedRep.RepairableForLaunch(projectSlug, agentName)
	unrepFindings := scopedRep.UnrepairableForLaunch(projectSlug, agentName)

	// Fast path: no findings for this launch.
	if len(repFindings) == 0 && len(unrepFindings) == 0 {
		if s.layoutDegraded.Load() {
			if fullRep, fullErr := brokerlayout.Scan(globalDir); fullErr == nil {
				s.updateLayoutState(fullRep)
			}
		}
		return nil
	}

	// If repairable findings exist, check the broker.layout_repair experiment.
	if len(repFindings) > 0 {
		repairEnabled := api.HubAgentDefaultsFromContext(ctx).ExperimentEnabled(experiments.BrokerLayoutRepair) ||
			defaults.ExperimentEnabled(experiments.BrokerLayoutRepair)
		if !repairEnabled {
			if len(unrepFindings) > 0 {
				for _, f := range unrepFindings {
					slog.Error("broker layout: launch refused due to unrepairable finding", f.LogAttrs()...)
				}
				return brokerLayoutRefusal(unrepFindings, false)
			}
			return brokerLayoutRefusal(repFindings, true)
		}

		unlock, ok := s.acquireLayoutRepairLock(ctx, brokerLayoutRepairWait)
		if !ok {
			return &startContextError{
				Status:  http.StatusServiceUnavailable,
				Code:    "runtime_error",
				Message: "broker layout repair is in progress; retry shortly",
			}
		}
		defer unlock()

		fullRep, scanErr := brokerlayout.Scan(globalDir)
		if scanErr != nil {
			slog.Error("broker layout: full scan before repair failed", "error", scanErr)
			return &startContextError{
				Status:  http.StatusInternalServerError,
				Code:    "runtime_error",
				Message: "broker layout check failed; run scion doctor on the broker host",
			}
		}
		if fullRep.HasRepairable() {
			applyRes, applyErr := brokerlayout.Apply(globalDir, fullRep)
			if applyErr != nil {
				slog.Error("broker layout: repair failed", "error", applyErr)
			}
			// Record the broker's own marker removal in workspace-config-records
			// so checkWorkspaceConfigRecord accepts the migrated absent .scion state.
			if applyRes != nil {
				for _, mp := range applyRes.MigratedProjects {
					projPath := filepath.Join(globalDir, config.ProjectsDir, mp.Slug)
					if recErr := recordWorkspaceConfigState(projPath, mp.ProjectID); recErr != nil {
						slog.Warn("broker layout: failed updating workspace config record after marker migration",
							"slug", mp.Slug, "project_id", mp.ProjectID, "error", recErr)
					}
				}
			}
			if postRep, postErr := brokerlayout.Scan(globalDir); postErr == nil {
				fullRep = postRep
			}
		}
		s.updateLayoutState(fullRep)
		scopedRep = fullRep
		repFindings = scopedRep.RepairableForLaunch(projectSlug, agentName)
		unrepFindings = scopedRep.UnrepairableForLaunch(projectSlug, agentName)
	} else if s.layoutDegraded.Load() && !scopedRep.HasUnrepairableHost() {
		if fullRep, fullErr := brokerlayout.Scan(globalDir); fullErr == nil {
			s.updateLayoutState(fullRep)
		}
	}

	if len(unrepFindings) > 0 {
		for _, f := range unrepFindings {
			slog.Error("broker layout: launch refused due to unrepairable finding", f.LogAttrs()...)
		}
		return brokerLayoutRefusal(unrepFindings, false)
	}
	if len(repFindings) > 0 {
		// Still repairable after Apply (e.g. .broker-layout.lock contention).
		return &startContextError{
			Status:  http.StatusServiceUnavailable,
			Code:    "runtime_error",
			Message: "broker layout repair did not complete; retry shortly or run scion doctor on the broker host",
		}
	}
	return nil
}

// brokerLayoutRefusal builds a path-free refusal error for layout findings.
func brokerLayoutRefusal(findings []brokerlayout.Finding, repairDisabled bool) *startContextError {
	hasPerm := false
	for _, f := range findings {
		if f.Kind == brokerlayout.KindPrivateStateMode {
			hasPerm = true
			break
		}
	}

	if hasPerm {
		msg := "broker state directories are group or world writable; run scion doctor on the broker host"
		if repairDisabled {
			msg = fmt.Sprintf("broker state directories are group or world writable; automatic repair is disabled on this hub (experiment %s); run scion doctor on the broker host", experiments.BrokerLayoutRepair)
		}
		return &startContextError{
			Status:  http.StatusPreconditionFailed,
			Code:    "private_state_permissions",
			Message: msg,
			Details: map[string]interface{}{"experiment": experiments.BrokerLayoutRepair},
		}
	}

	msg := "the project directory on this broker uses a retired layout; run scion doctor on the broker host"
	if repairDisabled {
		msg = fmt.Sprintf("the project directory on this broker uses a retired layout; automatic repair is disabled on this hub (experiment %s); run scion doctor on the broker host", experiments.BrokerLayoutRepair)
	}
	return &startContextError{
		Status:  http.StatusPreconditionFailed,
		Code:    "retired_project_layout",
		Message: msg,
		Details: map[string]interface{}{"experiment": experiments.BrokerLayoutRepair},
	}
}
