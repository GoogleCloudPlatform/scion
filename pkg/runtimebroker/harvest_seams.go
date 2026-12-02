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
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker/harvest"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// deleteHarvestFenceMargin is reserved before a delete's notAfter deadline so
// the broker has headroom to recheck the fence and complete DeleteTarget.
const deleteHarvestFenceMargin = 2 * time.Second

// SetHarvestEngine installs the broker's trajectory+usage harvest engine
// (Tokenomics P6.1). Passing nil clears any explicitly injected engine.
func (s *Server) SetHarvestEngine(eng *harvest.Engine) {
	s.harvestEngineMu.Lock()
	s.harvestEngine = eng
	s.harvestEngineMu.Unlock()
}

func (s *Server) getHarvestEngine() *harvest.Engine {
	s.harvestEngineMu.RLock()
	eng := s.harvestEngine
	s.harvestEngineMu.RUnlock()
	return eng
}

// resolveHarvestEngineAndHub returns the Engine to run and, when using live
// HubConnections, resolves the owning connection's current HubClient, BrokerID,
// and verified HubID at harvest time (supporting multi-hub routing and
// credential rotation via Reinitialize).
//
// If a test explicitly injected an Engine via SetHarvestEngine, that engine
// is returned directly (with hubClient/hubID overridden only if a matching
// HubConnection exists). If no engine was injected and no HubConnection has a
// BrokerHarvestClient, returns (nil, nil, "").
func (s *Server) resolveHarvestEngineAndHub(ctx context.Context, r *http.Request, projectID string) (*harvest.Engine, harvest.HubClient, string) {
	eng := s.getHarvestEngine()

	conn := s.resolveHubConnectionForHarvest(r, projectID)
	var (
		hubAdapter harvest.HubClient
		hubID      string
	)
	if conn != nil {
		conn.mu.RLock()
		hc := conn.HubClient
		bid := conn.BrokerID
		conn.mu.RUnlock()
		if hc != nil && bid != "" {
			if bhc, ok := hc.(hubclient.BrokerHarvestClient); ok {
				hubAdapter = harvest.NewHubClientAdapter(bhc, bid)
				hubID = conn.resolveVerifiedHubID(ctx, s.config.ColocatedHubID)
			}
		}
	}

	if eng != nil {
		return eng, hubAdapter, hubID
	}
	if hubAdapter == nil {
		return nil, nil, ""
	}

	s.harvestEngineMu.Lock()
	if s.harvestEngine == nil {
		s.harvestEngine = harvest.New(harvest.Config{
			Logger: logging.Subsystem("broker.harvest"),
		})
	}
	eng = s.harvestEngine
	s.harvestEngineMu.Unlock()
	return eng, hubAdapter, hubID
}

// resolveHubConnectionForHarvest selects the HubConnection owning a harvest
// target in order:
//  1. Request header X-Scion-Hub-Connection (when r != nil);
//  2. Authenticating hub connection from request context (when r != nil);
//  3. Connection whose project filter owns projectID (multi-hub mode);
//  4. Single configured HubConnection with a HubClient.
func (s *Server) resolveHubConnectionForHarvest(r *http.Request, projectID string) *HubConnection {
	if r != nil {
		if name := s.resolveHubNameForLaunch(r); name != "" {
			s.hubMu.RLock()
			conn := s.hubConnections[name]
			s.hubMu.RUnlock()
			if conn != nil {
				return conn
			}
		}
	}

	conns := s.hubConnectionList()
	var withClient []*HubConnection
	for _, c := range conns {
		c.mu.RLock()
		hasClient := c.HubClient != nil && c.BrokerID != ""
		endpoint := c.HubEndpoint
		c.mu.RUnlock()
		if !hasClient {
			continue
		}
		withClient = append(withClient, c)
		if projectID != "" && endpoint != "" {
			if filter := s.buildProjectFilterForHub(endpoint); filter != nil && filter(projectID) {
				return c
			}
		}
	}
	if len(withClient) == 1 {
		return withClient[0]
	}
	return nil
}

func runtimeForManager(mgr agent.Manager, fallback scionrt.Runtime) scionrt.Runtime {
	switch m := mgr.(type) {
	case *agent.AgentManager:
		if m != nil && m.Runtime != nil {
			return m.Runtime
		}
	case managerRuntimeProvider:
		if m != nil {
			if rt := m.managerRuntime(); rt != nil {
				return rt
			}
		}
	}
	return fallback
}

// resolveHarvestTarget builds a harvest.Target from existing broker state
// (runtime capability, agent metadata, scion-agent.json, and the shared
// ResolveMoveBundleDirsForRuntime home resolver) before files are removed.
func (s *Server) resolveHarvestTarget(
	ctx context.Context,
	mgr agent.Manager,
	runtimeNameHint string,
	slug, agentID, projectID, runID, projectPath, harnessHint string,
) harvest.Target {
	rt := runtimeForManager(mgr, s.currentRuntime())
	runtimeName := runtimeNameHint
	if runtimeName == "" && rt != nil {
		runtimeName = rt.Name()
	}
	readable := scionrt.HomeReadableByBroker(rt)

	target := harvest.Target{
		AgentID:      agentID,
		Slug:         slug,
		ProjectID:    projectID,
		RunID:        runID,
		Harness:      harnessHint,
		RuntimeName:  runtimeName,
		HomeReadable: readable,
	}
	if !readable {
		return target
	}

	// Never fall back to the broker's CWD or global project when a Hub project
	// ID is present without a resolved projectPath — doing so could resolve a
	// different agent's home sharing the same slug (R1). Likewise refuse empty
	// or non-clean slugs.
	if strings.TrimSpace(slug) == "" || !isSingleCleanPathElement(slug) {
		return target
	}
	if strings.TrimSpace(projectPath) == "" && strings.TrimSpace(projectID) != "" {
		return target
	}

	dirs, err := agent.ResolveMoveBundleDirsForRuntime(ctx, agent.MoveBundleRuntimeInput{
		RuntimeName: runtimeName,
		AgentSlug:   slug,
		AgentID:     agentID,
		ProjectPath: projectPath,
		ProjectID:   projectID,
		BrokerMode:  true,
	})
	if err == nil && dirs.HomeDir != "" {
		target.HomeDir = dirs.HomeDir
		if dirs.AgentDir != "" {
			if h := readHarnessFromAgentDir(dirs.AgentDir); h != "" {
				target.Harness = h
			}
		}
	}

	return target
}

// readHarnessFromAgentDir reads the canonical harness type (e.g. "claude") from
// <agentDir>/scion-agent.json without creating or modifying any files.
func readHarnessFromAgentDir(agentDir string) string {
	data, err := os.ReadFile(filepath.Join(agentDir, "scion-agent.json"))
	if err != nil {
		return ""
	}
	var cfg struct {
		Harness       string `json:"harness"`
		HarnessConfig string `json:"harness_config"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return ""
	}
	if cfg.Harness != "" {
		return cfg.Harness
	}
	return cfg.HarnessConfig
}

// runPreDeleteHarvest runs a bounded pre_delete harvest before DeleteTarget or
// RemoveNFSAgentFiles remove files. When fence.set is true, the harvest (and
// any pre-harvest StopTarget) is bounded by min(60s, notAfter - now - margin).
// Returns the *harvest.Report as the P6.2 custody-hold hook; in P6.1 the
// delete path proceeds unless the subsequent fence check refuses it.
func (s *Server) runPreDeleteHarvest(
	ctx context.Context,
	r *http.Request,
	fence deleteFence,
	target *deleteTarget,
	hubAgentID, projectID, runID, projectPath string,
) *harvest.Report {
	rep, _ := s.runPreDeleteHarvestWithStopStatus(ctx, r, fence, target, hubAgentID, projectID, runID, projectPath)
	return rep
}

// runPreDeleteHarvestWithStopStatus is like runPreDeleteHarvest and also
// reports stopFailed=true if the pre-harvest StopTarget call failed (P6.2 O2)
// so a subsequent 409 capture_pending tells the Hub not to mark phase=stopped.
func (s *Server) runPreDeleteHarvestWithStopStatus(
	ctx context.Context,
	r *http.Request,
	fence deleteFence,
	target *deleteTarget,
	hubAgentID, projectID, runID, projectPath string,
) (*harvest.Report, bool) {
	if target == nil {
		return nil, false
	}

	effectiveAgentID := hubAgentID
	if effectiveAgentID == "" {
		effectiveAgentID = target.agentID
	}
	agentIDMismatch := hubAgentID != "" && target.agentID != "" && hubAgentID != target.agentID
	effectiveRunID := runID
	if effectiveRunID == "" {
		effectiveRunID = target.runID
	}
	effectiveProjectID := projectID
	if effectiveProjectID == "" {
		effectiveProjectID = target.projectID
	}
	// Fallback for purgeRetained / file-only deletes where no container carries
	// scion.run_id: read the recorded files-owner run from broker host state,
	// but ONLY when the project path is unambiguously resolved.
	if effectiveRunID == "" && !agentIDMismatch && (strings.TrimSpace(projectPath) != "" || strings.TrimSpace(effectiveProjectID) == "") {
		if owner, err := agent.RecordedRunOwner(agent.RunOwnerTarget{
			ProjectPath:  projectPath,
			AgentName:    target.name,
			HubProjectID: effectiveProjectID,
		}); err == nil && owner != "" {
			effectiveRunID = owner
		}
	}

	harvestCtx := ctx
	var cancel context.CancelFunc
	if fence.set {
		budget := fence.notAfter.Sub(s.deleteNow()) - deleteHarvestFenceMargin
		if budget <= 0 {
			return nil, false
		}
		if budget > harvest.DefaultAttemptTimeout {
			budget = harvest.DefaultAttemptTimeout
		}
		harvestCtx, cancel = context.WithTimeout(ctx, budget)
		defer cancel()
	}

	eng, hubAdapter, hubID := s.resolveHarvestEngineAndHub(harvestCtx, r, effectiveProjectID)
	if eng == nil {
		return nil, false
	}

	var ht harvest.Target
	if agentIDMismatch {
		ht = harvest.Target{
			AgentID:      effectiveAgentID,
			Slug:         target.name,
			ProjectID:    effectiveProjectID,
			RunID:        effectiveRunID,
			Harness:      target.harness,
			HomeReadable: true,
		}
	} else {
		ht = s.resolveHarvestTarget(
			harvestCtx,
			target.mgr,
			"",
			target.name,
			effectiveAgentID,
			effectiveProjectID,
			effectiveRunID,
			projectPath,
			target.harness,
		)
	}
	ht.Hub = hubAdapter
	ht.HubID = hubID

	// Stop the container only when the runtime's home is readable and resolved
	// (avoiding a graceful stop on non-readable runtimes solely to report
	// unavailable). Note (O2): this stop intentionally runs before
	// beginOwnedDelete so that if the post-harvest notAfter fence recheck
	// refuses the delete, ownership state remains unmutated; in that rare
	// deadline race the container is left stopped and the Hub retries the delete.
	stopFailed := false
	if ht.HomeReadable && ht.HomeDir != "" && target.containerID != "" && target.mgr != nil {
		if stopErr := target.mgr.StopTarget(harvestCtx, deleteRunRef(target, runID)); stopErr != nil {
			stopFailed = true
			ht.ContainerRunning = isHarvestAgentRunning(harvestCtx, target.mgr, target.name, effectiveAgentID, effectiveProjectID)
		}
	}

	rep := eng.Harvest(harvestCtx, ht, harvest.TriggerPreDelete)
	if s.agentLifecycleLog != nil {
		s.agentLifecycleLog.Info("Agent pre_delete harvest completed",
			"agent_id", effectiveAgentID,
			"slug", target.name,
			"project_id", effectiveProjectID,
			"run_id", effectiveRunID,
			"outcome", rep.Outcome,
			"trajectory", rep.Trajectory,
			"usage", rep.Usage,
			"segments_committed", rep.SegmentsCommitted,
			"usage_events_drained", rep.UsageEventsDrained,
			"error_code", rep.ErrorCode)
	}
	return &rep, stopFailed
}

// shouldHoldPreDelete decides whether a pre_delete harvest Report warrants a
// Tokenomics P6.2 custody hold (409 capture_pending) when captureHold=true.
//
// Proceed (return false) when:
//   - rep.Outcome is complete, nothing_pending, or unavailable (the runtime
//     cannot read the home, so a hold could never succeed);
//   - neither harvestable trajectory bytes nor deliverable usage events remain
//     (hub_mismatch and usage_rejected are never hold conditions, nor are
//     trajectory=no_state/capture_refused/skipped).
//
// Hold (return true) when:
//   - rep is nil (harvest could not run: fence budget <= 0 or no harvest
//     engine/hub client resolvable; refuses with error_code=harvest_not_run);
//   - rep.Outcome is failed or partial and either:
//   - trajectory is not no_state/capture_refused/skipped and either
//     pending_bytes > 0 or trajectory failed transiently; OR
//   - usage failed (not skipped/hub_mismatch, not usage_rejected) and either
//     usage_events_pending > 0 or error_code is transient.
func shouldHoldPreDelete(rep *harvest.Report) bool {
	if rep == nil {
		return true
	}
	switch rep.Outcome {
	case harvest.OutcomeComplete, harvest.OutcomeNothingPending, harvest.OutcomeUnavailable:
		return false
	}
	trajCode := rep.TrajectoryErrorCode
	if trajCode == "" && rep.Trajectory == harvest.TrajectoryError {
		trajCode = rep.ErrorCode
	}
	usageCode := rep.UsageErrorCode
	if usageCode == "" && (rep.Usage == harvest.UsageError || rep.Usage == harvest.UsageSkipped) {
		usageCode = rep.ErrorCode
	}

	trajIgnored := rep.Trajectory == harvest.TrajectoryNoState ||
		rep.Trajectory == harvest.TrajectoryCaptureRefused ||
		rep.Trajectory == harvest.TrajectorySkipped
	if !trajIgnored {
		if rep.PendingBytes > 0 || rep.PendingUnknown {
			return true
		}
		if rep.Trajectory == harvest.TrajectoryError && isTransientHarvestErrorCode(trajCode) {
			return true
		}
	}
	if rep.Usage == harvest.UsageError &&
		usageCode != harvest.ErrCodeHubMismatch &&
		usageCode != harvest.ErrCodeUsageRejected {
		if rep.UsageEventsPending > 0 || isTransientHarvestErrorCode(usageCode) {
			return true
		}
	}
	return false
}

const errCodeHarvestNotRun = harvest.ErrCodeHarvestNotRun

func isTransientHarvestErrorCode(code string) bool {
	switch code {
	case harvest.ErrCodeHubUnavailable, harvest.ErrCodeLockTimeout, harvest.ErrCodeDeadline, "":
		return true
	default:
		return false
	}
}

// runPreResetHarvest runs a bounded pre_reset harvest before Reprovision with
// ResetHome moves the broker-local home aside (or before the next Run lazily
// clears an NFS home leaf on Cloud Run / K8s NFS).
func (s *Server) runPreResetHarvest(
	ctx context.Context,
	r *http.Request,
	mgr agent.Manager,
	runtimeType string,
	req CreateAgentRequest,
	opts api.StartOptions,
) *harvest.Report {
	eng, hubAdapter, hubID := s.resolveHarvestEngineAndHub(ctx, r, req.ProjectID)
	if eng == nil {
		return nil
	}

	slug := req.Slug
	if slug == "" {
		slug = opts.Name
	}
	effectiveRunID := opts.RunID
	// Real Hub reprovision dispatches send no RunID ("A provision starts no
	// run"); resolve the prior run from broker host state so pre_reset can
	// ship unshipped trajectory bytes before resetAgentHome moves the home,
	// but ONLY when the project path is unambiguously resolved.
	if effectiveRunID == "" && (strings.TrimSpace(opts.ProjectPath) != "" || strings.TrimSpace(req.ProjectID) == "") {
		if owner, err := agent.RecordedRunOwner(agent.RunOwnerTargetFor(opts)); err == nil && owner != "" {
			effectiveRunID = owner
		}
	}
	harnessHint := ""
	if req.Config != nil {
		harnessHint = req.Config.HarnessConfig
	}
	ht := s.resolveHarvestTarget(
		ctx,
		mgr,
		runtimeType,
		slug,
		req.ID,
		req.ProjectID,
		effectiveRunID,
		opts.ProjectPath,
		harnessHint,
	)
	ht.Hub = hubAdapter
	ht.HubID = hubID
	if ht.HomeReadable && ht.HomeDir != "" {
		ht.ContainerRunning = isHarvestAgentRunning(ctx, mgr, slug, req.ID, req.ProjectID)
	}

	rep := eng.Harvest(ctx, ht, harvest.TriggerPreReset)
	if s.agentLifecycleLog != nil {
		s.agentLifecycleLog.Info("Agent pre_reset harvest completed",
			"agent_id", req.ID,
			"slug", slug,
			"project_id", req.ProjectID,
			"run_id", effectiveRunID,
			"outcome", rep.Outcome,
			"trajectory", rep.Trajectory,
			"usage", rep.Usage,
			"segments_committed", rep.SegmentsCommitted,
			"usage_events_drained", rep.UsageEventsDrained,
			"error_code", rep.ErrorCode)
	}
	return &rep
}

// agentInfoLooksRunning reports whether a listed container entry appears to be
// running or starting.
func agentInfoLooksRunning(a api.AgentInfo) bool {
	phase := strings.ToLower(strings.TrimSpace(a.Phase))
	status := strings.ToLower(strings.TrimSpace(a.ContainerStatus))
	return phase == "running" || phase == "starting" || phase == "cloning" ||
		strings.HasPrefix(status, "up") || status == "running"
}

// harvestEntryMayBelongToProject mirrors agent.mayBeProjectsEntry's
// refuse-when-in-doubt rule: skip only entries positively identified as
// belonging to another project. Unlabelled or legacy entries with no project
// identity still count as potentially ours so quiescence fails closed.
func harvestEntryMayBelongToProject(a api.AgentInfo, projectID string) bool {
	if projectID == "" {
		return true
	}
	if labelProjectID := projectkeys.ProjectIDFromLabels(a.Labels); labelProjectID != "" {
		return labelProjectID == projectID
	}
	if a.ProjectID != "" {
		return a.ProjectID == projectID
	}
	return true
}

// isHarvestAgentRunning reports whether the target agent currently has a
// running/starting container according to mgr.List. Fails closed (returns
// true) when mgr is nil, List returns an error, or a running container matches
// by name/slug/ID without positively belonging to a different project (mirroring
// Reprovision's refuse-when-in-doubt quiescence check).
func isHarvestAgentRunning(ctx context.Context, mgr agent.Manager, slug, agentID, projectID string) bool {
	if mgr == nil {
		return true
	}
	agents, err := mgr.List(ctx, map[string]string{"scion.agent": "true"})
	if err != nil {
		return true
	}
	matchesID := func(a api.AgentInfo, id string) bool {
		if id == "" {
			return false
		}
		return a.Name == id || strings.TrimPrefix(a.Name, "/") == id || strings.EqualFold(a.Name, id) ||
			a.Slug == id || a.ID == id || a.ContainerID == id
	}
	for _, a := range agents {
		if !matchesID(a, slug) && !matchesID(a, agentID) {
			continue
		}
		if !harvestEntryMayBelongToProject(a, projectID) {
			continue
		}
		if agentInfoLooksRunning(a) {
			return true
		}
	}
	return false
}
