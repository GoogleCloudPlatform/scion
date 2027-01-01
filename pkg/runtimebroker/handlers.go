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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/tmuxdeliver"
	"github.com/GoogleCloudPlatform/scion/pkg/agenthome"
	"github.com/GoogleCloudPlatform/scion/pkg/agentkeys"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/harness"
	"github.com/GoogleCloudPlatform/scion/pkg/hostedguard"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/messages"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/firewallpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/templatecache"
	"github.com/GoogleCloudPlatform/scion/pkg/util"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	k8sexecutil "k8s.io/client-go/util/exec"
)

var tracer = otel.Tracer("scion-broker")

// matchesAgent checks whether an agent matches the given id and optional projectID.
// When projectID is provided, the entry must belong to it (matchesAgentProject).
// When projectID is empty, matching is by name/containerID/slug only.
func matchesAgent(a api.AgentInfo, id, projectID string) bool {
	nameMatch := a.Name == id || a.ContainerID == id || a.Slug == id
	if !nameMatch {
		return false
	}
	if projectID == "" {
		return true
	}
	return matchesAgentProject(a, projectID)
}

// matchesAgentProject reports whether an entry may stand for an agent of
// projectID (agent.EntryInProject): positively identified as belonging to
// it, or an entry with no project identity whose recorded path identifies
// as projectID (legacyEntryInProject), the rule every project-scoped
// operation applies.
func matchesAgentProject(a api.AgentInfo, projectID string) bool {
	return agent.EntryInProject(a, projectID)
}

// ============================================================================
// Health Endpoints
// ============================================================================

// GetHealthInfo returns the current health status of the Runtime Broker server.
// This can be called directly by co-located components (e.g., the WebServer)
// to build composite health responses without making an HTTP round-trip.
// Its command path checks cover every hub connection (the worst value of
// each); a heartbeat reports only its own connection's
// (heartbeatHealthReportFor).
func (s *Server) GetHealthInfo(ctx context.Context) *HealthResponse {
	return s.healthInfo(ctx, s.hubConnectionList())
}

// healthInfo is GetHealthInfo with the command path checks taken from
// conns only.
func (s *Server) healthInfo(_ context.Context, conns []*HubConnection) *HealthResponse {
	checks := make(map[string]string)

	// Check runtime availability. A degraded default runtime (the
	// *runtime.ErrorRuntime the broker falls back to when startup
	// resolution fails) is reported as unavailable, not as an available
	// runtime named "error" (ptone/scion#2766).
	if rt, ok := s.defaultRuntime(); ok {
		checks[rt.Name()] = "available"
	} else {
		checks["runtime"] = "unavailable"
	}

	status := "healthy"
	for _, v := range checks {
		if v != "available" && v != "healthy" {
			status = "degraded"
			break
		}
	}

	// NFS mount health is always reported per share. It degrades the
	// overall status only when the broker owns the mounts and a dispatch
	// would be refused: see nfsHealthDegradesStatus.
	if s.nfsMountReconciler != nil {
		if s.flatInstance() != nil {
			// A flat instance's health (its unauthenticated instance
			// route) carries codes only, never mount messages.
			checks["nfs_mounts"] = s.nfsMountReconciler.HealthCheckCodes()
		} else {
			checks["nfs_mounts"] = s.nfsMountReconciler.HealthCheckString()
		}
		if s.nfsHealthDegradesStatus() {
			status = degradeHealthStatus(status)
		}
	}

	// project_storage: ONE evaluation site for the conditions that report on
	// this key. Invalid project storage settings win the value
	// ("unavailable": the broker refuses every agent start; the fields at
	// fault are in the startup log and in each refusal). Otherwise the share
	// check on a shared Layout sets it: share not visible ("unhealthy", which
	// degrades status), owner uid/gid mismatch ("warning", which does not
	// degrade status or block agent starts), or "healthy". All detail strings
	// name configuration fields and numeric ids only, never host paths.
	// Readiness is unaffected, and stop, delete and status keep working.
	storageInvalid := s.storageInvalid()
	shareValue, shareNotVisible, shareChecked := s.shareHealthValue()
	switch {
	case storageInvalid:
		checks[healthCheckProjectStorage] = api.BrokerHealthUnavailable
	case shareChecked:
		checks[shareHealthCheck] = shareValue
	}
	if storageInvalid || shareNotVisible {
		status = degradeHealthStatus(status)
	}

	if s.storageOverridesError() != nil {
		checks[storageOverridesCheck] = storageOverridesCheckDegraded
		status = degradeHealthStatus(status)
	}

	if rep := s.layoutReport.Load(); rep != nil {
		checks[healthCheckLayout] = rep.HealthSummary()
		if s.layoutDegraded.Load() {
			status = degradeHealthStatus(status)
		}
	}

	if addCommandPathChecks(checks, conns) {
		status = degradeHealthStatus(status)
	}

	// Profiles whose runtime is not available on this broker
	// (ptone/scion#7010): reported by name, never degrading the status,
	// since the broker serves its other profiles normally.
	for name, value := range s.profileRuntimeHealthChecks() {
		checks[name] = value
	}

	return &HealthResponse{
		Status:  status,
		Version: s.version,
		Uptime:  time.Since(s.startTime).Round(time.Second).String(),
		Checks:  checks,
	}
}

// Health checks reporting whether the hub can send commands to this
// broker (its command path): the control channel, and the conduit.
const (
	healthCheckControlChannel = "control_channel"
	healthCheckConduit        = "conduit"
)

// addCommandPathChecks sets control_channel and conduit from the command
// paths of conns, and reports whether either is unhealthy (the broker is
// degraded then). control_channel is set for every connection that runs a
// control channel (ControlChannelClient.CommandPathState: healthy, or
// unhealthy when refused by the hub's transport policy or not connected past
// the grace; while starting or reconnecting within the grace, nothing); a
// connection without one (the control channel disabled, or no credentials)
// reports nothing.
// conduit is set only when there is something to report
// (ConduitDialer.CommandPathState). With several connections the worst
// value of each check is reported: the broker's own /healthz passes all of
// them, while each heartbeat passes only its own connection, so a hub is
// never told about another hub's control channel. The hub's health summary
// then shows a broker that is online but cannot receive commands.
func addCommandPathChecks(checks map[string]string, conns []*HubConnection) bool {
	set := func(name, value string) {
		if value != "" && commandPathRank(value) > commandPathRank(checks[name]) {
			checks[name] = value
		}
	}
	for _, hc := range conns {
		hc.mu.RLock()
		cc, cd := hc.ControlChannel, hc.conduitDialer
		hc.mu.RUnlock()
		// unknown (starting or reconnecting, within the grace) is not
		// reported: it is not a failure, and surfaces that list every
		// non-passing check would show it on a healthy broker.
		if v := commandPathOf(cc); v != api.BrokerHealthUnknown {
			set(healthCheckControlChannel, v)
		}
		if cd != nil {
			set(healthCheckConduit, cd.CommandPathState())
		}
	}
	return checks[healthCheckControlChannel] == api.BrokerHealthUnhealthy ||
		checks[healthCheckConduit] == api.BrokerHealthUnhealthy
}

// commandPathOf is cc's CommandPathState, or "" for no control channel.
func commandPathOf(cc *ControlChannelClient) string {
	if cc == nil {
		return ""
	}
	return cc.CommandPathState()
}

// commandPathRank orders command path values from best to worst, so that
// with several hub connections the worst is reported: nothing, healthy,
// unhealthy.
func commandPathRank(v string) int {
	switch v {
	case api.BrokerHealthHealthy:
		return 1
	case api.BrokerHealthUnhealthy:
		return 2
	default:
		return 0
	}
}

// heartbeatHealthReport returns the broker's health for the heartbeat,
// from the same computation as /healthz (GetHealthInfo): a degraded
// default runtime is reported as status "degraded" with check runtime
// "unavailable", and NFS mount health as nfs_mounts. The report is
// normalised to fixed values (api.NormalizeBrokerHealthReport): the
// per-share detail /healthz shows (share IDs, mount errors) is not sent,
// so nfs_mounts is "healthy" or "unhealthy". The hub stores it for display
// only; it never changes the broker's online/offline status. It carries no
// command path checks: a hub connection's heartbeat uses
// heartbeatHealthReportFor, which adds that connection's own.
func (s *Server) heartbeatHealthReport(ctx context.Context) *api.BrokerHealthReport {
	return s.heartbeatHealthReportFor(nil)(ctx)
}

// heartbeatHealthReportFor returns the heartbeat health of hub connection
// hc: heartbeatHealthReport plus the command path checks of hc alone
// (control_channel and conduit), never another connection's. A nil hc
// reports no command path checks.
func (s *Server) heartbeatHealthReportFor(hc *HubConnection) func(ctx context.Context) *api.BrokerHealthReport {
	var conns []*HubConnection
	if hc != nil {
		conns = []*HubConnection{hc}
	}
	return func(ctx context.Context) *api.BrokerHealthReport {
		info := s.healthInfo(ctx, conns)
		if info == nil {
			return nil
		}
		return api.NormalizeBrokerHealthReport(&api.BrokerHealthReport{Status: info.Status, Checks: info.Checks})
	}
}

// degradeHealthStatus lowers a healthy status to degraded. Any other
// status (already degraded, or worse) is returned unchanged, so a
// degrading check never raises a worse status back to degraded.
func degradeHealthStatus(status string) string {
	if status == "healthy" {
		return "degraded"
	}
	return status
}

// nfsHealthDegradesStatus reports whether an unhealthy NFS share should
// mark the broker degraded. It does only when the broker mounts the shares
// itself (auto_mount on, and the default runtime is not Kubernetes or Cloud
// Run, where the platform mounts the export and dispatch is not gated), the
// first reconcile pass has finished (a pending check is not a failure), and
// a share is unhealthy. Otherwise the broker only verifies mounts it does
// not manage, so a missing mount is reported in nfs_mounts without changing
// the overall status.
func (s *Server) nfsHealthDegradesStatus() bool {
	r := s.nfsMountReconciler
	if r == nil || !r.MountsShares() || r.IsHealthy() {
		return false
	}
	if s.nfsStartupReconcileDone != nil {
		select {
		case <-s.nfsStartupReconcileDone:
		default:
			return false // first pass still pending
		}
	}
	return true
}

// NFSWarnOnlyRuntime reports whether name is a runtime type on which the
// platform, not the broker, mounts the NFS export into the agent: the
// Kubernetes family (the kubelet mounts the volume) and the Cloud Run
// family. For these the broker never mounts a share. Off a shared
// project-storage Layout it never refuses a dispatch over NFS state and
// logs a warning instead. On a shared Layout it refuses only when the
// share's directory is not visible on the broker or the project
// configuration there does not identify the project (shareVisible,
// checkSharedProjectConfig); the exact mount-table source match is
// advisory. When it is the broker's default runtime the broker only
// verifies its shares (a verify-only reconciler), and scion doctor reports
// an unmounted share as a warning.
func NFSWarnOnlyRuntime(name string) bool {
	if isKubernetesRuntimeName(name) {
		return true
	}
	switch name {
	case "cloudrun", "cloudrun-instances", "cloudrun-sandbox":
		return true
	}
	return false
}

// defaultRuntime returns one snapshot of the broker's default runtime,
// read under s.mu (SwapRuntime replaces it concurrently), and whether it
// is usable: set, and not the *runtime.ErrorRuntime placeholder installed
// when runtime resolution failed at startup.
func (s *Server) defaultRuntime() (scionrt.Runtime, bool) {
	s.mu.RLock()
	rt := s.runtime
	s.mu.RUnlock()
	if rt == nil {
		return nil, false
	}
	if _, degraded := rt.(*scionrt.ErrorRuntime); degraded {
		return rt, false
	}
	return rt, true
}

// handleHealthz is the liveness endpoint. It always answers 200 and carries
// the overall status (healthy or degraded) in the body. A degraded default
// runtime does not return 503 here. A restart can clear a transient boot
// failure, but the CLI and liveness consumers treat any non-200 /healthz
// as "broker not running", and a persistent fault would restart-loop
// under a liveness probe. Operators restart after fixing the cause.
// /readyz returns 503 instead.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	resp := s.GetHealthInfo(r.Context())
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	// Check if we have a functional runtime. A degraded default
	// *runtime.ErrorRuntime cannot run agents, so it is not ready either.
	if _, ok := s.defaultRuntime(); !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "not_ready",
			"reason": "no runtime available",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"status": "ready",
	})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	// One snapshot of the raw default runtime, read under s.mu because
	// SwapRuntime replaces it concurrently. /info reports it even when it
	// is the degraded *runtime.ErrorRuntime placeholder.
	s.mu.RLock()
	rt := s.runtime
	s.mu.RUnlock()

	runtimeType := "unknown"
	if rt != nil {
		runtimeType = rt.Name()
	}

	resp := BrokerInfoResponse{
		BrokerID: s.config.BrokerID,
		Name:     s.config.BrokerName,
		Version:  s.version,
		Capabilities: &BrokerCapabilities{
			// WebPTY, like Attach, reflects the default runtime: the
			// same webPTYSupported answer the static registration
			// capabilities carry.
			WebPTY: webPTYSupported(rt),
			Sync:   true,
			// Attach reflects the default runtime's own capability
			// (scionrt.HasAttachSupport) rather than a blanket true, so a
			// runtime that opts out via the optional AttachCapableRuntime
			// interface is reported accurately here too.
			Attach:      scionrt.HasAttachSupport(rt),
			Exec:        true,
			Reprovision: true,
			AsyncLaunch: true,
			// Starts of existing agents can be async too (ptone/scion#4669).
			AsyncStart: true,
			// EmptyPerAgentWorkspace, like Attach, reflects the default
			// runtime (false for Cloud Run, which rejects the mode).
			EmptyPerAgentWorkspace: scionrt.HasEmptyPerAgentSupport(rt),
			EphemeralPersistence:   scionrt.HasEphemeralPersistenceSupport(rt),
			// This broker honours localOnly deletes and confirms a moved
			// agent's NFS workspace before provisioning it (agent move).
			AgentMove: true,
			// This broker can be the target of a forced move: it confirms
			// it has no files for the agent before provisioning it with a
			// fresh workspace (ptone/scion#5441).
			AgentMoveRecreate: true,
			// This broker implements the portable workspace+$HOME bundle move
			// endpoints (precheck, export, import) and WorkspaceSource="move-bundle"
			// provision (ptone/scion#8960), using the same single rule as
			// StaticCapabilities / heartbeat / registration.
			AgentMoveBundle: moveBundleSupported(rt),
			StartsInFlight:  s.startsInFlight != nil,
			// This broker's reprovision reuses an empty-per-agent
			// workspace in place (miller79/scion#167).
			ReprovisionEmptyPerAgent: true,
			// Home reset on the local-disk runtimes (ptone/scion#7757).
			ReprovisionResetHomeRuntimes: ReprovisionResetHomeRuntimes(),
			RestartingRuntimes:           RestartingRuntimes(),
			// Provision-rendered keys listed in changed_fields are
			// re-rendered at start (ptone/scion#3982).
			ChangedFields: true,
			// cleared_fields is applied at start (ptone/scion#4890).
			ClearedFields: true,
			// An explicit count limit of 0 is "no limit"
			// (ptone/scion#5605).
			UnlimitedCountLimits: true,
			// Hub-supplied LimitCeilings clamping and effective echo (ptone/scion#9371).
			LimitCeilings: true,
			// The resources sub-field entries of cleared_fields are
			// applied at start (ptone/scion#5676).
			ClearedResourceSubfields: true,
			// Hub telemetry defaults and policy are separate tiers
			// (ptone/scion#4218).
			TemplateTiers: true,
			// Create-time HomeFiles provisioning (ptone/scion#8058).
			HomeFiles: true,
			// Installation-only GitHub token host-env passthrough guard (ptone/scion#8058).
			GitHubTokenInstallationOnly: true,
			// Broker-side GH_* credential lookup for PAT-resolved Hub gh:// skills (ptone/scion#9549).
			HubGHCredentialRef:     true,
			AppSnapshots:           appSnapshotsSupported(rt),
			ArtifactAppReferenceV1: true,
			// Project SSH key delivery over dispatch without host SSH fallback (ptone/scion#1421).
			GitSSHKey: true,
			// Broker-direct multi-provider SCM skill resolution (ptone/scion#1421).
			SCMSkillProviders: SCMSkillProviders(),
			// Custody hold on captureHold deletes (ptone/scion#10610).
			CaptureHold: true,
			// Live env-gather evaluation on POST /start and POST /restart (ptone/scion#6101, ptone/scion#6109).
			StartEnvGather:     true,
			SupportedWorkloads: []string{"agents"},
			EnabledWorkloads:   []string{"agents"},
		},
		Profiles:         s.buildInfoProfiles(runtimeType),
		WorkspaceStorage: s.workspaceStorageDescriptor(),
	}

	writeJSON(w, http.StatusOK, resp)
}

// isLocalOnlyRuntime returns true for runtime types that require a local daemon
// or hardware and cannot function in a hosted cloud environment.
func isLocalOnlyRuntime(runtimeType string) bool {
	switch runtimeType {
	case "docker", "podman", "container", dockerSandboxRuntimeName:
		return true
	}
	return false
}

// buildInfoProfiles enumerates configured profiles from effective settings.
// Falls back to a single "default" profile when no profiles are configured.
//
// Each profile's advertised Type is its resolved runtime type
// (VersionedSettings.ResolveRuntime: the runtime entry's explicit type,
// else its runtimes-map key), not the map key itself, so a profile whose
// runtime entry is keyed differently from its type (e.g. an entry
// "k8s-staging" of type kubernetes) is advertised, and filtered, as the
// type it actually runs.
func (s *Server) buildInfoProfiles(defaultRuntimeType string) []BrokerProfile {
	vs, err := globalEffectiveSettings()
	if err != nil || len(vs.Profiles) == 0 {
		return []BrokerProfile{
			{Name: "default", Type: defaultRuntimeType, Available: true, Attach: s.attachSupportedForProfile(defaultRuntimeType, defaultRuntimeType)},
		}
	}

	// Retained built-in profiles (ptone/scion#5113) resolve by name for the
	// agents and projects that still use them, but are not offered as
	// selectable profiles: offering them would keep them in use forever.
	retained := make(map[string]bool)
	for _, name := range vs.RetainedProfileNames() {
		retained[name] = true
	}
	names := make([]string, 0, len(vs.Profiles))
	for name := range vs.Profiles {
		if retained[name] {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)

	var profiles []BrokerProfile
	for _, name := range names {
		rtType, rtCfg := resolveInfoProfileRuntime(vs, name, defaultRuntimeType)

		if !isLocalOnlyRuntime(defaultRuntimeType) && isLocalOnlyRuntime(rtType) {
			continue
		}

		profiles = append(profiles, BrokerProfile{
			Name:      name,
			Type:      rtType,
			Available: true,
			Context:   rtCfg.Context,
			Namespace: rtCfg.Namespace,
			Attach:    s.attachSupportedForProfile(rtType, defaultRuntimeType),
		})
	}

	if len(profiles) == 0 {
		return []BrokerProfile{
			{Name: "default", Type: defaultRuntimeType, Available: true, Attach: s.attachSupportedForProfile(defaultRuntimeType, defaultRuntimeType)},
		}
	}

	return profiles
}

// globalEffectiveSettings loads the broker's effective settings from its
// global settings directory: embedded defaults, the global settings file,
// the environment and the DB overlay, but never a project found from the
// process working directory. A request-time read must not depend on where
// the broker process was started (ptone/scion#5363), as the server's
// startup loads do not (ptone/scion#5362).
func globalEffectiveSettings() (*config.VersionedSettings, error) {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return nil, err
	}
	vs, _, err := config.LoadEffectiveSettings(globalDir)
	return vs, err
}

// heartbeatProfileAttach returns the attach capability of each profile
// buildInfoProfiles advertises, for the heartbeat's ProfileAttach field.
// A profile whose attach support is unknown (Attach == nil: no live
// runtime instance to ask yet) is left out, so the hub keeps whatever it
// has stored for it rather than flipping it on missing information.
func (s *Server) heartbeatProfileAttach() []hubclient.ProfileAttachState {
	runtimeType := "unknown"
	s.mu.RLock()
	if s.runtime != nil {
		runtimeType = s.runtime.Name()
	}
	s.mu.RUnlock()
	var out []hubclient.ProfileAttachState
	for _, p := range s.buildInfoProfiles(runtimeType) {
		if p.Attach == nil {
			continue
		}
		out = append(out, hubclient.ProfileAttachState{Name: p.Name, Attach: *p.Attach})
	}
	return out
}

// loadHeartbeatMappingSettings loads the broker's global settings plus the
// DB-backed overlay, the source of kubernetes_service_account_mappings at
// dispatch (resolveKubernetesAssignIdentity), for the heartbeat's service
// account report. s.loadMappingSettings replaces the loader when set
// (tests). It is a per-server field, not a package variable, so a test
// that substitutes settings never races with the heartbeat loop of
// another server in the same test binary (ptone/scion#4313).
func (s *Server) loadHeartbeatMappingSettings() (*config.VersionedSettings, error) {
	if s.loadMappingSettings != nil {
		return s.loadMappingSettings()
	}
	vs, _, err := config.LoadGlobalSettingsWithOverlay()
	return vs, err
}

// resolveLiveRuntimeInstance returns the already-built Runtime instance
// backing a profile resolving to rtType, without constructing anything new:
// s.runtime for the default type, or an auxiliary runtime some prior
// request already built and cached for that type (findAuxiliaryRuntimeByType
// — auxiliaryRuntimes is keyed by resolved IDENTITY, not type, so more than
// one instance can share rtType; this picks the lexicographically smallest
// identity, the same deterministic-but-coarse choice ForceRuntime's lookup
// makes). ok is false when no live instance exists yet for rtType — most
// commonly an auxiliary runtime type no request has resolved yet — and
// callers must leave the capability unknown in that case rather than guess
// from the type string alone (a substrate profile on a docker-default
// broker is not "probably fine" just because it's not the default type).
func (s *Server) resolveLiveRuntimeInstance(rtType, defaultRuntimeType string) (rt scionrt.Runtime, ok bool) {
	if rtType == defaultRuntimeType {
		// Read under s.mu: SwapRuntime replaces s.runtime concurrently.
		s.mu.RLock()
		def := s.runtime
		s.mu.RUnlock()
		if def == nil {
			return nil, false
		}
		return def, true
	}
	aux, found := s.findAuxiliaryRuntimeByType(rtType)
	if !found || aux.Runtime == nil {
		return nil, false
	}
	return aux.Runtime, true
}

// attachSupportedForProfile reports whether a profile resolving to rtType
// supports attach, asking resolveLiveRuntimeInstance for the live instance
// that actually backs it. nil means unknown (no live instance to ask, per
// resolveLiveRuntimeInstance) — callers, and every consumer of the
// resulting BrokerProfile.Attach, must read nil as supported.
func (s *Server) attachSupportedForProfile(rtType, defaultRuntimeType string) *bool {
	rt, ok := s.resolveLiveRuntimeInstance(rtType, defaultRuntimeType)
	if !ok {
		return nil
	}
	v := scionrt.HasAttachSupport(rt)
	return &v
}

// resolveInfoProfileRuntime returns the runtime type and runtime config
// buildInfoProfiles advertises for the named profile:
//
//   - a profile naming a runtime entry that exists resolves through
//     VersionedSettings.ResolveRuntime (explicit type, else the map key);
//   - a profile naming no runtime uses the broker's default runtime type,
//     with that type's runtimes-map entry if one exists;
//   - a profile naming a runtime entry that doesn't exist falls back to the
//     name as given, with no runtime config.
func resolveInfoProfileRuntime(vs *config.VersionedSettings, name, defaultRuntimeType string) (string, config.V1RuntimeConfig) {
	key := vs.Profiles[name].Runtime
	if key == "" {
		return defaultRuntimeType, vs.Runtimes[defaultRuntimeType]
	}
	if rtCfg, rtType, err := vs.ResolveRuntime(name); err == nil {
		return rtType, rtCfg
	}
	return key, config.V1RuntimeConfig{}
}

// handleHubConnections returns live status of all hub connections.
func (s *Server) handleHubConnections(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	s.hubMu.RLock()
	defer s.hubMu.RUnlock()

	mode := "single-hub"
	if len(s.hubConnections) > 1 {
		mode = "multi-hub"
	}

	connections := make([]HubConnectionInfo, 0, len(s.hubConnections))
	for _, conn := range s.hubConnections {
		snap := conn.snapshot()
		info := HubConnectionInfo{
			Name:              conn.Name,
			HubEndpoint:       snap.HubEndpoint,
			BrokerID:          snap.BrokerID,
			AuthMode:          string(snap.AuthMode),
			Status:            string(conn.GetStatus()),
			IsColocated:       conn.IsColocated,
			HasHeartbeat:      snap.Heartbeat != nil,
			HasControlChannel: snap.HasControlChannel,
		}
		if cc := snap.ControlChannel; cc != nil {
			info.CommandPath = cc.CommandPathState()
			info.TransportRefused = cc.TransportRefused()
		}
		if cd := snap.ConduitDialer; cd != nil && cd.TransportRefused() {
			info.TransportRefused = true
		}
		connections = append(connections, info)
	}

	resp := HubConnectionStatusResponse{
		Connections: connections,
		Mode:        mode,
	}

	writeJSON(w, http.StatusOK, resp)
}

// ============================================================================
// Agent Endpoints
// ============================================================================

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listAgents(w, r)
	case http.MethodPost:
		s.createAgent(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query := r.URL.Query()

	filter := map[string]string{
		"scion.agent": "true",
	}

	// Add an optional project filter.
	if projectID := query.Get("projectId"); projectID != "" {
		filter["scion.project_id"] = projectID
	}
	// The status query matches the agent's Phase after listing. It is not
	// a runtime label filter: containers carry no status label, so passing
	// it to the runtimes would match nothing (ptone/scion#3020).
	status := query.Get("status")

	agents, err := s.currentManager().List(ctx, filter)
	if err != nil {
		s.writeRuntimeOpError(w, ctx, "list agents", err)
		return
	}

	// Also list agents from auxiliary runtimes (e.g. Kubernetes), in a
	// deterministic (identity-sorted) order.
	auxRuntimes := s.sortedAuxiliaryRuntimes()

	// Dedup by name+projectID to prevent collision across projects while still
	// deduplicating the same agent found on multiple runtimes.
	dedupKey := func(a api.AgentInfo) string {
		pid := a.ProjectID
		if pid == "" {
			pid = projectkeys.ProjectIDFromLabels(a.Labels)
		}
		return a.Name + "\x00" + pid
	}
	seen := make(map[string]bool)
	for _, ag := range agents {
		seen[dedupKey(ag)] = true
	}
	for _, aux := range auxRuntimes {
		auxAgents, auxErr := aux.Manager.List(ctx, filter)
		if auxErr != nil {
			continue
		}
		for _, ag := range auxAgents {
			k := dedupKey(ag)
			if !seen[k] {
				seen[k] = true
				agents = append(agents, ag)
			}
		}
	}

	if status != "" {
		matched := make([]api.AgentInfo, 0, len(agents))
		for _, ag := range agents {
			if strings.EqualFold(ag.Phase, status) {
				matched = append(matched, ag)
			}
		}
		agents = matched
	}

	// Convert to API response format
	responses := make([]AgentResponse, 0, len(agents))
	for _, agent := range agents {
		responses = append(responses, AgentInfoToResponse(agent))
	}

	// Apply pagination
	limit := 50
	if l := query.Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	totalCount := len(responses)
	if len(responses) > limit {
		responses = responses[:limit]
	}

	writeJSON(w, http.StatusOK, ListAgentsResponse{
		Agents:     responses,
		TotalCount: totalCount,
	})
}

// skillResolverInputs bundles the dispatch-provided fields needed to attach a
// working skill resolver to a provisioning context. Populated from the
// create request body on the create path and from the start/restart request
// bodies (plus the URL-scoped projectID) on those paths, so every path that
// can reach ProvisionAgent carries the same resolver (#1960).
type skillResolverInputs struct {
	// HubEndpoint is used only as a fallback for rewriting relative
	// pre-resolved-skill URLs when the Hub connection doesn't already carry
	// its own endpoint.
	HubEndpoint string
	// ResolvedEnv supplies the default GITHUB_TOKEN used by the GitHub skill
	// resolver and as the install-phase credential for gh:// skill downloads.
	ResolvedEnv map[string]string
	// ProvisionCredentials supplies additional named GitHub credentials
	// (gh:// convention tokens like GH_{OWNER}) for private-repo skill
	// resolution. Never forwarded to the agent container environment.
	ProvisionCredentials map[string]string
	// PreResolvedSkills carries the Hub-registry skills the Hub resolved at
	// dispatch as the agent's creator (#1784); the broker's own identity
	// cannot read non-public skills.
	PreResolvedSkills *hubclient.ResolveSkillsResponse
	// ProjectID and UserID scope resolution of project/user-scope skill URIs.
	ProjectID string
	UserID    string
	// GitHubInstallationID identifies the GitHub App installation behind
	// ResolvedEnv["GITHUB_TOKEN"] when the Hub minted an installation token,
	// so broker-side skill cooldowns carry across per-create mints (#2664).
	GitHubInstallationID int64
}

// attachSkillResolver builds the hub/GitHub/GCP skill resolver router
// (wrapped in the caching resolver and, when the Hub pre-resolved
// creator-scoped skills, the outermost PreResolvedSkillResolver) and installs
// it — along with the GitHub token and project/user IDs used during
// resolution — onto ctx. Returns ctx unchanged when there is neither a usable
// Hub connection nor pre-resolved skills, matching the pre-#1960 create
// behavior for that case.
//
// Shared by createAgent, startAgent, and restartAgent: every path that can
// reach ProvisionAgent must carry the same resolver, or a required gh://
// skill fails closed with "no skill resolver available" on retry (#1960).
func (s *Server) attachSkillResolver(ctx context.Context, r *http.Request, in skillResolverInputs) context.Context {
	conn := s.resolveHubConnection(r)
	if conn != nil && conn.HubClient != nil {
		hubResolver := agent.NewHubSkillResolver(conn.HubClient.Skills())
		defaultGHToken := in.ResolvedEnv["GITHUB_TOKEN"]
		ghResolver := agent.NewGitHubSkillResolverWithCredentials(defaultGHToken, in.ProvisionCredentials, s.ghResolutionCache)
		if defaultGHToken != "" && in.GitHubInstallationID > 0 {
			ghResolver.SetInstallationID(in.GitHubInstallationID)
		}

		// GCP resolver uses Hub API for registry alias lookup.
		registrySvc := conn.HubClient.SkillRegistries()
		gcpLookup := func(ctx context.Context, name string) (*agent.RegistryLookupResult, error) {
			reg, err := registrySvc.Get(ctx, name)
			if err != nil {
				return nil, err
			}
			if reg == nil {
				return nil, fmt.Errorf("registry %q not found", name)
			}
			return &agent.RegistryLookupResult{
				Name:     reg.Name,
				Endpoint: reg.Endpoint,
				Type:     reg.Type,
				Status:   reg.Status,
			}, nil
		}

		scmResolver := agent.NewSCMSkillResolver(nil, in.ResolvedEnv, in.ProvisionCredentials, s.ghResolutionCache)
		router := buildSkillRouter(hubResolver, ghResolver, agent.NewGCPSkillResolver(gcpLookup), scmResolver)

		var resolver agent.SkillResolver = router
		if s.skCache != nil {
			resolver = agent.NewCachingSkillResolver(resolver, s.skCache)
		}
		// Skills the Hub resolved at dispatch as the agent's creator are
		// served first: the broker's own identity cannot read non-public
		// skills (#1784). Outermost so pre-resolved results never enter the
		// broker's resolution cache.
		if in.PreResolvedSkills != nil {
			resolver = agent.NewPreResolvedSkillResolver(in.PreResolvedSkills, resolver, preResolvedHubEndpoint(conn, in.HubEndpoint))
		}
		ctx = agent.ContextWithSkillResolver(ctx, resolver)
		// Credentials for install-phase downloads, only ever sent to GitHub
		// hosts: the default credential for gh:// skills resolved by the Hub,
		// which returns raw.githubusercontent.com URLs but not the credential
		// behind them; and, for gh:// skills the GitHub resolver served from
		// its on-disk cache (no file content kept), a lookup of the same
		// credential that resolver uses for the ref.
		ctx = ghResolver.WithInstallCredentials(ctx, defaultGHToken)
		if in.ProjectID != "" {
			ctx = agent.ContextWithResolveProjectID(ctx, in.ProjectID)
		}
		if in.UserID != "" {
			ctx = agent.ContextWithResolveUserID(ctx, in.UserID)
		}
	} else if in.PreResolvedSkills != nil {
		// No usable Hub connection for this request, but the Hub already
		// resolved its skills: install those, and fail closed (per skill)
		// for anything it did not cover.
		ctx = agent.ContextWithSkillResolver(ctx,
			agent.NewPreResolvedSkillResolver(in.PreResolvedSkills, nil, preResolvedHubEndpoint(conn, in.HubEndpoint)))
		if in.ProjectID != "" {
			ctx = agent.ContextWithResolveProjectID(ctx, in.ProjectID)
		}
		if in.UserID != "" {
			ctx = agent.ContextWithResolveUserID(ctx, in.UserID)
		}
	}
	return ctx
}

// isSingleCleanPathElement reports whether name is safe to join onto a
// directory as exactly one path segment: no path separator or NUL byte,
// not "." or "..", and unchanged by filepath.Clean (which also rejects an
// empty string). Every agent-addressing path built from a request-supplied name
// in this package and in pkg/agent joins that name onto a root this way, so
// an identifier that fails this check must never reach one of those joins.
//
// Both '/' and '\' are rejected explicitly and unconditionally, regardless
// of GOOS: relying on os.PathSeparator would only reject '\' when built for
// Windows, letting a name containing '\' slip through on every other
// platform even though it is a path separator there.
//
// It does not decode or interpret name in any way — a value like "%2e%2e"
// is a literal, ordinary-looking directory name, and passes.
func isSingleCleanPathElement(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsRune(name, '/') || strings.ContainsRune(name, '\\') || strings.ContainsRune(name, 0) {
		return false
	}
	return filepath.Clean(name) == name
}

// startSharerKey is the sharer key a failed start's file cleanup passes to
// agent.DeleteStartFailureFiles: the hub agent ID the start provisioned the
// agent's worktree under, or "" (the agent name) when the ID is not a
// valid path element, which no worktree was provisioned under.
func startSharerKey(agentID string) string {
	if isSingleCleanPathElement(agentID) {
		return agentID
	}
	return ""
}

// isShellCreateRequest reports whether req targets the reserved built-in
// "shell" harness config, which uses NoAuth semantics (no LLM env gathering).
func isShellCreateRequest(req CreateAgentRequest) bool {
	return req.Config != nil && req.Config.HarnessConfig == config.ShellHarnessConfigName
}

// validateHubInitFirewall re-validates the top-level initFirewall field sent
// by the Hub and checks that its union with this broker's own init_firewall
// policy does not exceed the combined cap. Any error causes the request to
// fail closed with HTTP 400 before any side effect or container creation.
func (s *Server) validateHubInitFirewall(raw *RemoteInitFirewall) (firewallpolicy.Policy, error) {
	var hubPolicy firewallpolicy.Policy
	if raw != nil {
		var err error
		hubPolicy, err = firewallpolicy.Normalize(raw.AllowDomains, raw.AllowSSH)
		if err != nil {
			return firewallpolicy.Policy{}, err
		}
	}
	if _, err := firewallpolicy.Union(hubPolicy, s.config.InitFirewall); err != nil {
		return firewallpolicy.Policy{}, err
	}
	return hubPolicy, nil
}

func (s *Server) createAgent(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	createStart := time.Now()
	// A flat instance releases the create's slug reservation before any
	// error response is written, and when the request unwinds without one
	// (a panic), unless the request has started the agent by then
	// (ptone/scion#5768).
	w, ownedAbandon := s.wrapOwnedCreate(w, r)
	defer s.finishOwnedCreate(r.Context(), w, ownedAbandon)

	var req CreateAgentRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	// Every error answer to a home-resetting request says whether the home
	// was moved aside (ptone/scion#7757); only the reprovision below can
	// move it, and it marks the reset applied there.
	var homeReset *homeResetErrorWriter
	if req.ResetHome {
		homeReset = newHomeResetErrorWriter(w)
		w = homeReset
		defer homeReset.finish()
	}
	// The signed-URL workspace download asks the Hub the create came from.
	if req.WorkspaceDownloadMode != "" {
		req.workspaceHubConn = s.resolveHubNameForLaunch(r)
	}

	ctx, span := tracer.Start(ctx, "broker.agent.create")
	defer span.End()
	span.SetAttributes(attribute.String("scion.agent.name", req.Name))

	// Validate required fields
	if req.Name == "" {
		ValidationError(w, "name is required", nil)
		return
	}
	// req.Name is joined onto a directory as a single path segment all the
	// way down (buildStartContext -> opts.Name -> GetAgentDir), so it must
	// be exactly that: reject anything that would join as more than one
	// segment, or as ".." / ".", before it reaches any of those joins.
	// GetAgentDir/GetAgent enforce the same constraint independently as the
	// backstop in front of their own stale-directory removal branch; this
	// rejects the same shape earlier, at the request boundary.
	if !isSingleCleanPathElement(req.Name) {
		ValidationError(w, "name must be a single path element", nil)
		return
	}

	// ProjectID reaches filesystem paths further on (the project-marker
	// block in buildStartContext, and worktree provisioning); an empty
	// value is a normal, valid case (not every deployment sends one), but a
	// non-empty value must be a single path element.
	if req.ProjectID != "" && !isSingleCleanPathElement(req.ProjectID) {
		ValidationError(w, "invalid projectId", nil)
		return
	}

	// Refuse creating/re-provisioning over a running agent currently held
	// unverified due to a missing host bind mount source (ptone/scion#7171).
	if s.refuseIfMountsUnverified(w, "create", req.Name, req.ProjectID) {
		return
	}
	if slug := api.Slugify(req.Name); slug != "" && slug != req.Name {
		if s.refuseIfMountsUnverified(w, "create", slug, req.ProjectID) {
			return
		}
	}

	// A request's template is a template slug or ID, never a host directory
	// or a remote source: the broker resolves an absolute template directory
	// only for the templates it hydrated itself (requestTemplateAllowed).
	if req.Config != nil && !requestTemplateAllowed(req.Config.Template) {
		ValidationError(w, requestTemplateRefusal, nil)
		return
	}

	hubInitFirewall, fwErr := s.validateHubInitFirewall(req.InitFirewall)
	if fwErr != nil {
		ValidationError(w, "invalid initFirewall: "+fwErr.Error(), nil)
		return
	}

	// ProjectSlug is joined onto the global projects directory below (to
	// resolve req.ProjectPath) and again later to compute the GCS-bootstrap
	// workspace directory, in both cases as a single path segment: a value
	// of ".." would resolve either join to the projects directory's own
	// parent (~/.scion itself), not a real per-project directory.
	if req.ProjectSlug != "" && !isSingleCleanPathElement(req.ProjectSlug) {
		ValidationError(w, "invalid projectSlug", nil)
		return
	}

	// Slug names the agent's launch marker file (launch_marker.go) on both
	// the synchronous and the async create path, joined onto the markers
	// directory as a single path segment. Empty is valid (Name is used
	// instead, and is checked above); a non-empty value must be a single
	// path element.
	if req.Slug != "" && !isSingleCleanPathElement(req.Slug) {
		ValidationError(w, "invalid slug", nil)
		return
	}
	// A forced move's reincarnation ID belongs only on its provision-only
	// request (checked again there with the fresh-agent-dir expectation).
	if req.MoveReincarnationID != "" && !req.ProvisionOnly {
		ValidationError(w, "moveReincarnationId is only valid on a provision-only request", nil)
		return
	}
	if req.WorkspaceSource != "" {
		if req.WorkspaceSource != api.WorkspaceSourceMoveBundle {
			ValidationError(w, "unsupported workspaceSource", nil)
			return
		}
		if !req.ProvisionOnly || req.Reprovision || req.ExpectExistingNFSWorkspace != agent.MoveWorkspaceFreshAgentDir || req.MoveReincarnationID == "" {
			ValidationError(w, "workspaceSource=move-bundle is only valid on a fresh-agent-dir move provision-only request with moveReincarnationId", nil)
			return
		}
	}
	// A home reset belongs only on a reprovision (ptone/scion#7757), and its
	// ID becomes part of a directory name.
	if (req.ResetHome || req.ResetHomeID != "") && (!req.ProvisionOnly || !req.Reprovision || req.MoveReincarnationID != "") {
		ValidationError(w, "resetHome is only valid on a provision-only reprovision request", nil)
		return
	}
	if req.ResetHome != (req.ResetHomeID != "") || req.ResetHome && !api.ValidResetHomeID(req.ResetHomeID) {
		ValidationError(w, "resetHome needs a resetHomeId of 1 to 64 characters of A-Z, a-z, 0-9 and '-'", nil)
		return
	}
	if len(req.HomeFiles) > 0 {
		if req.Reprovision {
			ValidationError(w, "homeFiles is not valid on a reprovision request", nil)
			return
		}
		if err := agent.ValidateHomeFiles(req.HomeFiles); err != nil {
			ValidationError(w, err.Error(), nil)
			return
		}
	}
	// No volume in the request may reach a Runtime Broker control path or use
	// an unsupported volume type for the target runtime; refused early so the
	// refusal has no side effect.
	{
		var cfgVols, inlineVols []api.VolumeMount
		if req.Config != nil {
			cfgVols = req.Config.Volumes
		}
		if req.InlineConfig != nil {
			inlineVols = req.InlineConfig.Volumes
		}
		// An unresolvable profile fails the create later; the default
		// runtime's name is used for these checks then.
		runtimeName := func() string {
			name, _ := s.resolveRuntimeNameForOpts(api.StartOptions{
				Name:        req.Name,
				ProjectPath: req.ProjectPath,
				Profile:     createRequestProfile(req),
			})
			return name
		}
		if len(cfgVols) > 0 || len(inlineVols) > 0 {
			if err := checkRequestVolumes(scionrt.EffectiveVolumeRuntimeKind(runtimeName()), cfgVols, inlineVols); err != nil {
				span.SetStatus(codes.Error, volumeRefusalCode(err))
				writeControlPathRefusal(w, err)
				return
			}
		}
		// On a hosted broker, member-written request config (volumes and
		// inline config) may not name host resources.
		if err := s.checkHostedRequestConfig(runtimeName, &api.ScionConfig{Volumes: cfgVols}, req.InlineConfig); err != nil {
			span.SetStatus(codes.Error, hostedguard.ErrorCode)
			writeHostedConfigRefusal(w, err)
			return
		}
		if !s.config.WorkstationMode && req.Config != nil && req.Config.Workspace != "" && filepath.IsAbs(req.Config.Workspace) {
			targetProjectPath, pathErr := s.hostedWorkspaceValidationProjectPath(req)
			if pathErr != nil {
				s.agentLifecycleLog.Warn("Hosted workspace validation refused create: target project path unresolved",
					"agent_id", req.ID, "project_id", req.ProjectID, "reason", api.WorkspaceNotPermittedReasonProjectPathUnresolved, "error", pathErr)
				span.SetStatus(codes.Error, api.LaunchCodeWorkspaceNotPermitted)
				writeWorkspaceNotPermitted(w, api.WorkspaceNotPermittedReasonProjectPathUnresolved, nil)
				return
			}
			err := agent.ValidateHostedAbsoluteWorkspace(ctx, targetProjectPath, req.Config.Workspace)
			if err != nil && errors.Is(err, config.ErrRetiredProjectMarker) {
				// Pre-upgrade hub-managed projects can still carry a retired
				// regular-file .scion marker until broker.layout_repair runs.
				// Run the launch-time layout check/repair before failing
				// workspace validation so repairable markers migrate cleanly
				// and disabled/unrepairable layouts report 412 retired_project_layout.
				layoutAgentName := req.Slug
				if layoutAgentName == "" {
					layoutAgentName = api.Slugify(req.Name)
				}
				if sce := s.checkAndRepairBrokerLayout(ctx, layoutProjectSlug(req.ProjectSlug, targetProjectPath), layoutAgentName, req.Config.HubAgentDefaults); sce != nil {
					span.SetStatus(codes.Error, sce.Code)
					s.writeStartContextError(w, sce, "create agent", "agent_id", req.ID)
					return
				}
				err = agent.ValidateHostedAbsoluteWorkspace(ctx, targetProjectPath, req.Config.Workspace)
			}
			if err != nil {
				reason, _ := workspaceNotPermittedFrom(err)
				s.agentLifecycleLog.Warn("Hosted workspace validation refused create",
					"agent_id", req.ID, "project_id", req.ProjectID, "reason", reason, "error", err)
				span.SetStatus(codes.Error, api.LaunchCodeWorkspaceNotPermitted)
				writeWorkspaceNotPermitted(w, reason, nil)
				return
			}
		}
	}

	// Flat Runtime Broker target checks (target required, mismatch,
	// explicit profile) run after decode and validation so a refusal has no
	// side effect.
	if refusal := s.createRuntimeTargetRefusal(&req); refusal != nil {
		span.SetStatus(codes.Error, refusal.code)
		refusal.write(w)
		return
	}

	// Refused while the broker drains for shutdown, before registration and
	// any file work (design wave 3 §1 C-e).
	if s.refuseIfDraining(w, "create", req.ID) {
		return
	}
	// Refused while the broker has no usable project storage settings,
	// before any tracker, registration or file work.
	if s.refuseIfStorageInvalid(w, "create", req.ID) {
		return
	}

	// A profile (or its runtime entry) that still carries a removed storage
	// override is refused here, before the dispatch attempt and any
	// preparation of the start: no workspace bootstrap, download or
	// provisioning, and no cluster object (ptone/scion#6371). Manager.Start
	// repeats the check as a backstop.
	if err := agent.CheckProfileStorageRefusal(ctx, createRequestProfile(req)); err != nil {
		if se, ok := storageMigrationRequiredFrom(err); ok {
			span.SetStatus(codes.Error, ErrCodeStorageMigrationRequired)
			s.writeStorageMigrationRequired(w, se, "create agent", req.ID, nil)
			return
		}
	}

	// A flat instance's placement is its operator's: the request's own
	// kubernetes block is checked against it here, before the dispatch
	// attempt and any preparation of the start. Provision-only creates
	// start no pod.
	if !req.ProvisionOnly {
		if perr := s.checkFlatCreatePlacement(req); perr != nil {
			span.SetStatus(codes.Error, perr.Error())
			s.writeStartContextError(w, perr, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
			return
		}
	}

	attemptKey := req.ID
	if attemptKey == "" {
		attemptKey = req.Name
	}

	// Debug log incoming request
	if s.config.Debug {
		s.agentLifecycleLog.Debug("Creating agent", "agent_id", req.ID, "project_id", req.ProjectID, "name", req.Name, "slug", req.Slug)
		s.agentLifecycleLog.Debug("Hub credentials",
			"agent_id", req.ID,
			"project_id", req.ProjectID,
			"hubEndpoint", req.HubEndpoint,
			"hasToken", req.AgentToken != "",
			"slug", req.Slug,
		)
		if req.Config != nil {
			s.agentLifecycleLog.Debug("Agent configuration",
				"agent_id", req.ID,
				"project_id", req.ProjectID,
				"template", req.Config.Template,
				"image", req.Config.Image,
				"templateID", req.Config.TemplateID,
			)
		}
	}

	// A global slug sent with a path marks the hub's global project; the
	// path resolves the project.
	var hubGlobalProject bool
	req.ProjectSlug, hubGlobalProject = splitHubGlobalSlug(req.ProjectPath, req.ProjectSlug)

	// A project path that is this broker's global directory, for a project
	// other than the global one, is refused here, before anything reads or
	// writes settings or templates: the env-gather preflight and the
	// harness-config policy gate below resolve (and can hydrate) templates
	// under HOME. buildStartContext repeats the check for every caller
	// (ptone/scion#5432).
	if req.ProjectPath != "" {
		if msg := globalDirProjectConflict(req.ProjectPath, req.ProjectID, hubGlobalProject); msg != "" {
			sce := &startContextError{Status: http.StatusConflict, Message: msg}
			span.SetStatus(codes.Error, startContextSpanText(sce))
			s.writeStartContextError(w, sce, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
			return
		}
	}

	// On a shared storage backend a hub-managed project runs from the
	// Layout's project root (sharedHubProjectPath). Its configuration is
	// hub-seeded and never written here: the record of its .scion entry is
	// checked and kept, nothing is aligned.
	sharedProjectPath, sharedLayout, sharedErr := "", false, (*startContextError)(nil)
	if req.ProjectSlug != "" && req.ProjectPath == "" {
		sharedProjectPath, sharedLayout, sharedErr = s.sharedHubProjectPath(ctx, req.ProjectID)
	}
	if sharedErr != nil {
		span.SetStatus(codes.Error, startContextSpanText(sharedErr))
		s.writeStartContextError(w, sharedErr, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
		return
	}
	if sharedLayout {
		req.ProjectPath = sharedProjectPath
		// A workspace bootstrap is skipped for a shared workspace that was
		// already in use (provisioning sentinel, or any content) when the
		// create was admitted; applySharedBootstrap checks again under the
		// provisioning locks.
		if ws, _, ok, wsErr := s.sharedBootstrapWorkspace(req); ok && wsErr == nil {
			req.workspaceAdmissionChecked = true
			req.workspaceAbsentAtAdmission = !sharedWorkspaceProvisioned(ws)
		}
		var checkErr error
		if lockErr := s.withWorkspaceLock(ctx, func() {
			checkErr = s.withCheckedWorkspaceConfig(req.ProjectPath, req.ProjectID, req.ProjectSlug, func() {})
		}, req.ProjectPath); lockErr != nil {
			s.writeRuntimeOpError(w, ctx, "create agent", lockErr, "agent_id", req.ID, "project_id", req.ProjectID)
			return
		}
		if checkErr != nil {
			sce := s.workspaceConfigStartContextError(checkErr, req.Name)
			span.SetStatus(codes.Error, "hub-managed workspace configuration check failed")
			writeError(w, sce.Status, ErrCodeConflict, sce.Message, nil)
			return
		}
	}

	// Resolve project path early for env-gather (needs settings access before buildStartContext)
	if req.ProjectSlug != "" && req.ProjectPath == "" {
		globalDir, err := config.GetGlobalDir()
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			// Fixed text only; the cause stays in the broker log
			// (ptone/scion#3496).
			s.agentLifecycleLog.Error("Create failed to resolve the global dir", "op", opGetGlobalDir,
				"agent_id", req.ID, "project_id", req.ProjectID, "run_id", req.RunID, "error", err)
			RuntimeError(w, failedOpText(opGetGlobalDir))
			return
		}
		req.ProjectPath = filepath.Join(globalDir, "projects", req.ProjectSlug)
		req.workspaceAdmissionChecked = true
		if _, statErr := os.Lstat(req.ProjectPath); os.IsNotExist(statErr) {
			req.workspaceAbsentAtAdmission = true
		}
		// Record the hub project ID for a broker copy of a hub workspace
		// before any project settings are read, under the process-wide
		// workspace lock on the project.
		// The workspace's .scion entry is checked against the broker's
		// record first, and an identity the alignment rewrites is
		// recorded in the same locked section
		// (alignHubManagedProjectIdentityChecked).
		var checkErr error
		if lockErr := s.withWorkspaceLock(ctx, func() {
			checkErr = s.alignHubManagedProjectIdentityChecked(ctx, req.ID, req.ProjectPath, req.ProjectSlug, req.ProjectID)
		}, req.ProjectPath); lockErr != nil {
			s.writeRuntimeOpError(w, ctx, "create agent", lockErr, "agent_id", req.ID, "project_id", req.ProjectID)
			return
		}
		if checkErr != nil {
			sce := s.workspaceConfigStartContextError(checkErr, req.Name)
			span.SetStatus(codes.Error, "hub-managed workspace configuration check failed")
			writeError(w, sce.Status, ErrCodeConflict, sce.Message, nil)
			return
		}
	} else if req.ProjectPath != "" {
		// A request that names the path of a hub-managed workspace
		// directly gets the same check before its settings are read.
		var checkErr error
		if lockErr := s.withWorkspaceLock(ctx, func() { checkErr = checkWorkspaceConfigRecord(req.ProjectPath, req.ProjectID) }, req.ProjectPath); lockErr != nil {
			s.writeRuntimeOpError(w, ctx, "create agent", lockErr, "agent_id", req.ID, "project_id", req.ProjectID)
			return
		}
		if checkErr != nil {
			sce := s.workspaceConfigStartContextError(checkErr, req.Name)
			span.SetStatus(codes.Error, "hub-managed workspace configuration check failed")
			writeError(w, sce.Status, ErrCodeConflict, sce.Message, nil)
			return
		}
	}

	// Shared-workspace dispatch verifies the project identity before loading
	// project settings: env-gather and the NFS check below load them before
	// buildStartContext (which repeats this check) does (ptone/scion#1799).
	if req.Config != nil && req.Config.SharedWorkspace {
		// A marker naming an earlier ID of the same project (a re-link) is
		// carried over to the current ID first (ptone/scion#4440), retiring
		// this flat instance's active ownership record under the earlier ID
		// before buildStartContext records the new run (ptone/scion#4764).
		createSlug := req.Slug
		if createSlug == "" {
			createSlug = api.Slugify(req.Name)
		}
		_, flatIdentityErr := s.flatCloudRunIdentityCheck(startContextInputs{
			Name:        req.Name,
			Operation:   opCreate,
			Config:      req.Config,
			ResolvedEnv: req.ResolvedEnv,
		})
		ownEnabled := s.ownership != nil && flatIdentityErr == nil
		lockErr, checkErr, err := s.relinkSharedProjectIdentityCheckedWithOwnership(ctx, req.ProjectPath, req.ProjectSlug, req.ProjectID, req.Name, req.PreviousProjectIDs, s.unrecordedRelinkAllowed(ctx, r), relinkOwnership{
			agentID: req.ID,
			slug:    createSlug,
			enabled: ownEnabled,
		})
		if lockErr != nil {
			s.writeRuntimeOpError(w, ctx, "create agent", lockErr, "agent_id", req.ID, "project_id", req.ProjectID)
			return
		}
		if checkErr != nil {
			if err != nil {
				s.agentLifecycleLog.Warn("project re-link: the re-link also failed; returning the workspace record conflict", "agent", req.Name, "relink_error", err.Error())
			}
			sce := s.workspaceConfigStartContextError(checkErr, req.Name)
			span.SetStatus(codes.Error, "hub-managed workspace configuration check failed")
			writeError(w, sce.Status, ErrCodeConflict, sce.Message, nil)
			return
		}
		if err != nil {
			sce := projectRelinkStartContextError(err)
			span.SetStatus(codes.Error, "shared-workspace project re-link failed")
			writeError(w, sce.Status, ErrCodeConflict, sce.Message, nil)
			return
		}
		if err := verifySharedProjectIdentity(req.ProjectPath, req.ProjectID); err != nil {
			sce := s.projectIdentityStartContextError(err, req.Name)
			span.SetStatus(codes.Error, "shared-workspace project identity check failed")
			writeError(w, sce.Status, ErrCodeConflict, sce.Message, nil)
			return
		}
	}

	// Refuse worktree-per-agent on Cloud Run after the workspace .scion record
	// and project-identity checks above (preserving the ptone/scion#1799
	// ordering invariant) and before env-gather or template/harness-config
	// hydration (ptone/scion#7865).
	if sce := s.createCloudRunWorktreePerAgentRefusal(req); sce != nil {
		span.SetStatus(codes.Error, startContextSpanText(sce))
		s.writeStartContextError(w, sce, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
		return
	}
	// Likewise refuse worktree-per-agent on shared (NFS) project storage for
	// local container runtimes (Docker, Podman, Apple container) before any
	// env-gather, hydration, or worktree provisioning (ptone/scion#8646).
	if sce := s.createLocalContainerNFSWorktreePerAgentRefusal(req); sce != nil {
		span.SetStatus(codes.Error, startContextSpanText(sce))
		s.writeStartContextError(w, sce, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
		return
	}

	// A profile that cannot be resolved fails the create at buildStartContext
	// anyway; report it here for all create shapes, ahead of env-gather and
	// the multi-hub global-project, harness-config policy, NFS, and
	// worktree-reprovision refusals below, so gather-env and non-gather
	// creates evaluate refusals in the same order and a gather-env create
	// whose profile cannot be resolved gets the profile error rather than a
	// missing-env 202 (ptone/scion#4888, ptone/scion#5687). It is the same
	// error and response buildStartContext would give.
	if _, perr := s.resolveRuntimeNameForOpts(api.StartOptions{
		Name:        req.Name,
		ProjectPath: req.ProjectPath,
		Profile:     createRequestProfile(req),
	}); perr != nil {
		span.SetStatus(codes.Error, perr.Error())
		s.writeStartContextError(w, perr, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
		return
	}

	// Env-gather: if GatherEnv is true, evaluate env completeness before building full context.
	// This needs the resolved project path and merged env to determine which keys are missing.
	// Hub-hydrated template and harness-config, filled by the env-gather
	// preflight below when it runs, hydrated on demand by the harness-config
	// policy gate otherwise, and handed to buildStartContext so launch uses
	// the bundle the preflights evaluated and avoids a redundant hydration.
	// tplHydrated/hcHydrated record that a hydration attempt completed
	// without error: an empty path is a legitimate result (unstamped,
	// hash-only, or no resolver) and must not trigger another attempt.
	var hydratedTemplatePath, hydratedHCPath string
	var tplHydrated, hcHydrated bool
	if req.GatherEnv && !req.NoAuth && !isShellCreateRequest(req) {
		// Hydrate a Hub-managed template before extracting required keys.
		// launch's own dispatch path (start_context.go) does the same
		// hydration and replaces opts.Template with the result before
		// ProvisionAgent resolves the harness-config template chain from
		// it — so scoring the on-disk slug here instead could score a
		// stale local template of the same name that launch will never
		// use. Unlike the harness-config hydration below, a failure here
		// is NOT a fall-back case: launch returns the same startContextError
		// mapping (hub_unreachable 503 / template_error 500, see
		// writeStartContextError) on a hydration error, so the preflight
		// must not be more lenient than launch by silently scoring a slug
		// launch would never actually reach. No timeout is applied here,
		// for the same reason: launch hydrates with the request context and
		// no cap (start_context.go), and a fixed cap shorter than a cold
		// download (DefaultHydratorConfig's DownloadTimeout is 5 minutes)
		// would fail creates here that launch would have completed.
		//
		// This hydration runs ahead of the harness-config policy refusal
		// and the NFS check below (the global-project 409 now comes before
		// it, ptone/scion#5432), so a request those would otherwise reject
		// can pay for a hub round trip first. Kept in this order to sit next to the harness-config
		// hydration it mirrors; revisit if that ordering cost matters.
		if req.Config != nil && (req.Config.TemplateID != "" || req.Config.TemplateHash != "") {
			hubConn := s.resolveHubConnection(r)
			if hubConn != nil {
				tplPath, err := s.hydrateTemplate(hubclient.WithTemplateAgentID(ctx, req.ID), req.Config, hubConn)
				if err != nil {
					sce := &startContextError{
						Status:      http.StatusInternalServerError,
						Message:     "Failed to hydrate template",
						IsHubError:  true,
						OriginalErr: err,
					}
					span.SetStatus(codes.Error, startContextSpanText(sce))
					s.writeStartContextError(w, sce, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
					return
				}
				hydratedTemplatePath = tplPath
				tplHydrated = true
			}
		}

		// Hydrate hub-managed harness-config before extracting required keys
		// so that config-driven auth metadata is available during env-gather.
		// Graceful degradation: if hydration fails, fall back to on-disk only.
		if req.Config != nil && (req.Config.HarnessConfigID != "" || req.Config.HarnessConfigHash != "") {
			hubConn := s.resolveHubConnection(r)
			if hubConn != nil {
				hydrateCtx, cancel := context.WithTimeout(hubclient.WithHarnessConfigAgentID(ctx, req.ID), 10*time.Second)
				hcPath, err := s.hydrateHarnessConfig(hydrateCtx, req.Config, hubConn)
				cancel()
				if err != nil {
					if s.config.Debug {
						s.envSecretLog.Debug("Env-gather: harness-config hydration failed, falling back to on-disk",
							"error", err.Error(),
						)
					}
				} else {
					hydratedHCPath = hcPath
					hcHydrated = true
				}
			}
		}

		envResp, hostedErr := s.evaluateEnvRequirements(req, attemptKey, hydratedTemplatePath, hydratedHCPath)
		// A member-written harness config refused on a hosted broker is
		// answered before any of its env is evaluated against this host.
		if re, ok := hostedConfigRefusalFrom(hostedErr); ok {
			span.SetStatus(codes.Error, hostedguard.ErrorCode)
			writeHostedConfigRefusalDetails(w, re, nil)
			return
		}
		if envResp != nil && len(envResp.Needs) > 0 {
			writeJSON(w, http.StatusAccepted, *envResp)
			return
		}
	}

	// Debug log project path
	if s.config.Debug && req.ProjectPath != "" {
		s.agentLifecycleLog.Debug("Using project path from Hub", "agent_id", req.ID, "path", req.ProjectPath)
	}

	// Reject global project in multi-hub mode
	if s.isMultiHubMode() && s.isGlobalProject(req.ProjectID, req.ProjectPath) {
		writeJSON(w, http.StatusConflict, map[string]interface{}{
			"error": map[string]string{
				"code":    "global_project_disabled",
				"message": "Global project is disabled when broker is connected to multiple hubs",
			},
		})
		return
	}

	// Harness-config policy, early check (enforceHarnessConfigPolicy): runs
	// on create, start and restart against the single hydrated
	// harness-config launch will use. It is an early-out only; the policy
	// hook pkg/agent evaluates where launch resolves the harness-config is
	// authoritative (see enforceHarnessConfigPolicy). On create it runs
	// before buildStartContext, so a
	// refusal happens before the broker mounts project state, downloads
	// workspaces, or projects secrets; this is therefore create's hydration
	// point, and buildStartContext reuses the result (Prehydrated below).
	//
	// The gate evaluates the hub-hydrated harness-config and the hydrated
	// template, whose bundled harness-configs/ outrank project/global ones
	// (ptone/scion#621). Hydration here is only needed when the policy can
	// refuse; with the default allow=true every entry passes and launch
	// hydrates as usual. A hydration failure fails the create with the same
	// mapping launch uses (buildStartContext).
	if !s.config.AllowContainerScriptHarnesses && req.Config != nil {
		if hubConn := s.resolveHubConnection(r); hubConn != nil {
			failHydrate := func(what string, err error) {
				sce := &startContextError{
					Status:      http.StatusInternalServerError,
					Message:     "Failed to hydrate " + what,
					IsHubError:  true,
					OriginalErr: err,
				}
				span.SetStatus(codes.Error, startContextSpanText(sce))
				s.writeStartContextError(w, sce, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
			}
			if !tplHydrated && (req.Config.TemplateID != "" || req.Config.TemplateHash != "") {
				tplPath, err := s.hydrateTemplate(hubclient.WithTemplateAgentID(ctx, req.ID), req.Config, hubConn)
				if err != nil {
					failHydrate("template", err)
					return
				}
				hydratedTemplatePath, tplHydrated = tplPath, true
			}
			if !hcHydrated && (req.Config.HarnessConfigID != "" || req.Config.HarnessConfigHash != "") {
				hcPath, err := s.hydrateHarnessConfig(hubclient.WithHarnessConfigAgentID(ctx, req.ID), req.Config, hubConn)
				if err != nil {
					failHydrate("harness-config", err)
					return
				}
				hydratedHCPath, hcHydrated = hcPath, true
			}
		}
	}
	if d := s.enforceHarnessConfigPolicy(harnessPolicyInput{
		Req:                  req,
		HydratedTemplatePath: hydratedTemplatePath,
		HydratedHCPath:       hydratedHCPath,
	}); !d.OK {
		span.SetStatus(codes.Error, d.detail())
		s.writeHarnessPolicyRefusal(w, d, "create agent", req.ID, nil)
		return
	}

	// N1-7: with nfs.auto_mount, ensure NFS shares are mounted before an
	// NFS-backed dispatch. No-op without NFS config, with auto_mount off, or
	// for a project that does not use the nfs workspace backend.
	nfsProfile := ""
	if req.Config != nil {
		nfsProfile = req.Config.Profile
	}
	if err := s.checkNFSForDispatch(r.Context(), req.Name, req.ProjectPath, req.ProjectSlug, nfsProfile); err != nil {
		span.SetStatus(codes.Error, "NFS workspace storage is not available: "+err.Error())
		writeError(w, http.StatusServiceUnavailable, "nfs_unavailable",
			"NFS workspace storage is not available: "+err.Error(), nil)
		return
	}

	// Design §3.4 Amendment A23.1 (review p1b-r1, R2): refuse a reprovision
	// request for a worktree-per-agent project before buildStartContext runs.
	// buildStartContext's tryProvisionWorktree finds or creates the agent's
	// worktree and sets opts.Workspace to its path with opts.GitClone left
	// nil -- exactly the explicit-mount shape Manager.Reprovision now
	// accepts, which would let a worktree-per-agent reprovision reach
	// ProvisionAgent's Case 1 despite that mode never having been designed
	// or reviewed for reincarnation (A23's contract excludes it). The Hub
	// already refuses worktree-per-agent before dispatching (A2/A4); this is
	// the broker's own independent defense, and it also keeps
	// tryProvisionWorktree off the reprovision path entirely.
	if req.Reprovision && req.WorkspaceMode == store.WorkspaceModeWorktreePerAgent {
		const msg = "reprovision refused: worktree-per-agent workspaces are not supported by reincarnate"
		span.SetStatus(codes.Error, msg)
		Conflict(w, "Failed to provision agent: "+msg)
		return
	}

	// Every create (sync, async, ProvisionOnly, and Reprovision) registers
	// under the agent's name before any name-addressed work:
	// buildStartContext (which can provision the agent's worktree and its
	// branch-keyed sharer registry entry), the GCS workspace download and
	// provisioning. An earlier start of the same name on this broker is
	// cancelled and waited for here, so its failure cleanup, which removes
	// files by name, has finished before this create writes any of them
	// (ptone/scion#2632).
	// The registration lets a delete or stop of the agent on this broker
	// cancel the create, instead of it running on (for example, blocked in
	// skill resolution) and failing minutes later. Synchronous creates
	// (including ProvisionOnly and Reprovision) take the name's launch marker
	// further down (takeName), superseding any earlier marker on shared
	// storage; an async create hands the registration over to its launch
	// (beginAsyncLaunch).
	// A create, ProvisionOnly included, is refused while a purge of the
	// agent's retained files runs here (ptone/scion#4744), and registered
	// against one until this handler returns; work handed over to an async
	// launch stays visible to a purge through the launch registry.
	purgeKeySlug := req.Slug
	if purgeKeySlug == "" {
		purgeKeySlug = req.Name
	}
	releaseProvision, provisionOK := s.retainedPurges.beginProvision(launchKey{ProjectID: req.ProjectID, Slug: purgeKeySlug})
	if !provisionOK {
		s.agentLifecycleLog.Info("Agent create refused: a removal of the agent's retained files is in progress",
			"agent_id", req.ID, "project_id", req.ProjectID, "run_id", req.RunID, "slug", purgeKeySlug)
		span.SetStatus(codes.Error, "retained purge in progress")
		RetainedPurgeInProgress(w, "create")
		return
	}
	defer releaseProvision()

	ss, ssErr := s.beginCreateRegistration(ctx, req)
	if ssErr != nil {
		s.writeCreateRegistrationError(w, span, req, ssErr)
		return
	}
	var unbindStart, finishTracked func()
	// Released on every return from here on. ss.finish runs before
	// finishTracked, so the start stays tracked as in flight until
	// Manager.Start, Run's deferred cleanup and ss.finish have all
	// returned.
	defer func() {
		if unbindStart != nil {
			unbindStart()
		}
		ss.finish()
		if finishTracked != nil {
			finishTracked()
		}
	}()

	// Build unified start context (project path, env, template, git-clone, secrets, manager)
	s.agentLifecycleLog.Info("Agent dispatch: pre-flight complete",
		"agent_id", req.ID, "name", req.Name, "elapsed", time.Since(createStart).String())
	buildCtxStart := time.Now()
	// Harness-config policy is evaluated where launch resolves the
	// harness-config: create admission (PolicyPreflight below), Preflight,
	// Provision and Start, on the sync and async paths alike (runLaunch's
	// context derives from this one). This hook is authoritative; the
	// enforceHarnessConfigPolicy pre-check above is an early, side-effect-free
	// refusal only, and when the two disagree the hook's refusal stands.
	ctx = s.withHarnessConfigPolicy(ctx)
	// A flat instance's ownership mirror installed by buildStartContext is
	// released when this request ends unless Start consumed it or the async
	// launch took it over (ptone/scion#3274).
	var sc *startContext
	ownedHandoff := false
	defer func() {
		if sc != nil && !ownedHandoff {
			// Only this request's own mirror: a same-run resend that
			// installed its own keeps it.
			s.releaseOwnedMirror(sc.Opts.RunID, sc.ownedStart)
		}
	}()
	if testHookCreateBeforeBuildStartContext != nil {
		testHookCreateBeforeBuildStartContext(req)
	}
	sc, err := s.buildStartContext(ctx, startContextInputs{
		Name:                        req.Name,
		AgentID:                     req.ID,
		Slug:                        req.Slug,
		ProjectPath:                 req.ProjectPath,
		ProjectSlug:                 req.ProjectSlug,
		ProjectID:                   req.ProjectID,
		HubGlobalProject:            hubGlobalProject,
		Config:                      req.Config,
		InlineConfig:                req.InlineConfig,
		SharedDirs:                  req.SharedDirs,
		AppSnapshot:                 req.AppSnapshot,
		HubEndpoint:                 req.HubEndpoint,
		AgentToken:                  req.AgentToken,
		CreatorName:                 req.CreatorName,
		ResolvedEnv:                 req.ResolvedEnv,
		EnvClassifications:          req.EnvClassifications,
		HubVersion:                  req.HubVersion,
		HubCapabilities:             req.HubCapabilities,
		ResolvedSecrets:             req.ResolvedSecrets,
		NoAuth:                      req.NoAuth,
		Attach:                      req.Attach,
		WorkspaceMode:               req.WorkspaceMode,
		RunID:                       req.RunID,
		PreviousProjectIDs:          req.PreviousProjectIDs,
		Persistence:                 req.Persistence,
		InitFirewall:                hubInitFirewall,
		HomeFiles:                   req.HomeFiles,
		HTTPRequest:                 r,
		Operation:                   opCreate,
		OwnedAbandon:                ownedAbandon,
		GitHubTokenInstallationOnly: req.GitHubTokenInstallationOnly,
		GitSSH:                      req.GitSSH,
		// Threaded only for the workspace-source checks; the download
		// itself runs after buildStartContext (below, or in runLaunch).
		WorkspaceStoragePath: req.WorkspaceStoragePath,
		// Reprovision is excluded: it re-renders an existing agent from its
		// own stored state, which admission's resolution of the request does
		// not reproduce; Provision's own policy evaluation covers it.
		PolicyPreflight: !s.config.AllowContainerScriptHarnesses && !req.Reprovision,
		// Launch uses the bundle the preflights (env-gather, policy gate)
		// evaluated; avoids a redundant hydration.
		Prehydrated: prehydratedBundle{
			TemplateDone:      tplHydrated,
			TemplatePath:      hydratedTemplatePath,
			HarnessConfigDone: hcHydrated,
			HarnessConfigPath: hydratedHCPath,
		},
	})
	if err != nil {
		if d, refused := harnessPolicyRefusalFrom(err); refused {
			span.SetStatus(codes.Error, d.detail())
			s.writeHarnessPolicyRefusal(w, d, "create agent", req.ID, nil)
			return
		}
		span.SetStatus(codes.Error, startContextSpanText(err))
		s.writeStartContextError(w, err, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
		return
	}
	opts := sc.Opts
	// Reincarnation (Reprovision) targets an existing agent's workspace, so
	// FreshProvision — which permits GetAgent to wipe and re-clone a leftover
	// populated workspace — must never be set for it, regardless of what
	// buildStartContext computed for opCreate.
	if req.Reprovision {
		opts.FreshProvision = false
		opts.HomeFiles = nil
	}
	s.agentLifecycleLog.Info("Agent dispatch: buildStartContext complete",
		"agent_id", req.ID, "name", req.Name, "elapsed", time.Since(buildCtxStart).String())

	// Kubernetes placement defaults, resolved once for the runtime
	// buildStartContext chose, before any 201 (sync or async). The async
	// worker uses this result and does not resolve again. Provision-only
	// creates start no pod and skip it; a reprovision is always
	// provision-only.
	if !req.ProvisionOnly {
		// On a flat instance this cannot refuse for a foreign runtime: a
		// profile was refused (422) before the attempt, buildStartContext
		// resolves only the instance's runtime, and checkFlatCreatePlacement
		// already checked the policy and its target before the attempt.
		// On a legacy Runtime Broker the request's own kubernetes blocks are
		// checked here against the operator-owned placement, before the
		// agent is provisioned or started and before any 201.
		rp, perr := s.placementForStart(ctx, sc.Resolution, opts.ProjectPath)
		if perr == nil {
			perr = s.checkCreatePlacement(req, rp)
		}
		if perr != nil {
			span.SetStatus(codes.Error, perr.Error())
			s.writeStartContextError(w, perr, "create agent", "agent_id", req.ID, "profile", createRequestProfile(req))
			return
		}
		opts.ResolvedPlacement, opts.PlacementResolved = rp, true
	}

	// Inject skill resolver from Hub connection for skill provisioning.
	ctx = s.attachSkillResolver(ctx, r, skillResolverInputs{
		HubEndpoint:          req.HubEndpoint,
		ResolvedEnv:          req.ResolvedEnv,
		ProvisionCredentials: req.ProvisionCredentials,
		PreResolvedSkills:    req.PreResolvedSkills,
		ProjectID:            req.ProjectID,
		UserID:               req.UserID,
		GitHubInstallationID: req.GitHubInstallationID,
	})

	// Carry the hub's operational agent_defaults into provisioning. No-op when
	// the hub sent none, which is every local and file-mode dispatch.
	ctx = withHubAgentDefaults(ctx, req.Config)

	// Carry the broker-provisioned-worktree signal (set above inside
	// buildStartContext's tryProvisionWorktree call) into provisioning/start.
	// See api.ContextWithProvisionedWorktreeRepoRoot for what this unlocks.
	// No-op unless tryProvisionWorktree actually provisioned a worktree for
	// this dispatch. Applied before the async-launch branch below so a
	// launch that goes async still carries the signal into its own
	// goroutine via ctx.
	if sc.ProvisionedWorktreeRepoRoot != "" {
		ctx = api.ContextWithProvisionedWorktreeRepoRoot(ctx, sc.ProvisionedWorktreeRepoRoot)
	}

	// Non-blocking create (design t1-async-create-v11.md §3.8.2, §7 P1b-1).
	// ProvisionOnly and Reprovision always stay synchronous (design §3.2).
	// With AsyncLaunch absent, no LaunchID to track the launch by, or a
	// LaunchTimeoutSeconds too small to leave any budget after the broker's
	// 20s abort margin (ctx' would already be expired when the 201 is sent),
	// or a resolved runtime that does not call the async launch hooks
	// (scionrt.HasAsyncLaunchSupport, asked of this request's runtime, not
	// the broker default), fall back to the synchronous path rather than
	// accept a launch that cannot possibly succeed or be cancelled. Behavior
	// is unchanged from here down for all of these non-conforming cases.
	if req.AsyncLaunch && !req.ProvisionOnly && !req.Reprovision {
		switch {
		case req.LaunchID == "":
			s.agentLifecycleLog.Warn("async launch requested with no launchId; falling back to synchronous create",
				"agent_id", req.ID, "name", req.Name)
		case req.LaunchTimeoutSeconds <= minAsyncLaunchTimeoutSeconds:
			s.agentLifecycleLog.Warn("async launch requested with too small a launchTimeoutSeconds; falling back to synchronous create",
				"agent_id", req.ID, "name", req.Name, "launch_timeout_seconds", req.LaunchTimeoutSeconds)
		case !managerSupportsAsyncLaunch(sc.Manager):
			s.agentLifecycleLog.Warn("async launch requested for a runtime that does not support async launch; falling back to synchronous create",
				"agent_id", req.ID, "name", req.Name, "runtime", sc.RuntimeType)
		default:
			// runLaunch completes the ownership mirror only for an accepted
			// launch; a refused one leaves it to the deferred release.
			ownedHandoff = s.beginAsyncLaunch(w, r, ctx, req, opts, sc.Manager, sc.RuntimeType, ss, sc.ownedStart, span, createStart)
			if ownedHandoff {
				ownedAbandon.handOff()
			}
			return
		}
	}

	// Synchronous path from here. A stop, delete or newer start of the name
	// that reached the registration while buildStartContext ran ends the
	// create here, before the GCS download, with the same 409 the supersede
	// wait gives, rather than a generic failure at Manager.Start. (The async
	// path checks the same at handOff.)
	if ss != nil && ss.cancelled() {
		s.writeCreateRegistrationError(w, span, req, errCreateStartCancelled)
		return
	}

	// If WorkspaceStoragePath is set, download workspace from GCS (non-git
	// bootstrap). Factored into downloadWorkspaceFromGCS so the async-launch
	// path (runLaunch) performs exactly the same step, in its own goroutine
	// (design §3.1: "Launch is the GCS workspace download ... plus
	// Manager.Start, in a goroutine"). This only runs here on paths that fall
	// through the async gate above (flag absent, ProvisionOnly, Reprovision,
	// no LaunchID, or a too-small LaunchTimeoutSeconds), so an eligible async
	// create never downloads twice.
	var bootstrapSkipped bootstrapOutcome
	if req.WorkspaceStoragePath != "" {
		var httpMessage string
		var dlErr error
		ownedAbandon.markWriting()
		if testHookCreateBeforeWorkspaceDownload != nil {
			testHookCreateBeforeWorkspaceDownload(opts)
		}
		opts, _, httpMessage, dlErr = s.downloadWorkspaceFromGCS(context.WithValue(ctx, bootstrapOutcomeKey{}, &bootstrapSkipped), req, opts)
		if dlErr != nil {
			span.SetStatus(codes.Error, dlErr.Error())
			if errors.Is(dlErr, errInvalidWorkspaceDir) {
				BadRequest(w, httpMessage)
				return
			}
			if errors.Is(dlErr, errWorkspaceStorageUnconfigured) {
				writeWorkspaceStorageUnconfigured(w)
				return
			}
			if errors.Is(dlErr, errWorkspaceDownloadModeUnsupported) {
				writeWorkspaceDownloadModeUnsupported(w)
				return
			}
			writeRuntimeErrorWithCause(w, httpMessage, dlErr)
			return
		}
	}

	// Every synchronous create (full start, ProvisionOnly, and Reprovision)
	// takes the name's launch marker before provisioning anything, as an async
	// launch does (runLaunch). This runs after the GCS workspace download
	// above, so that download's own path validation is still the first thing
	// to touch the project directory. On a full start the marker lets failure
	// cleanup confirm it still owns the name before removing files addressed
	// by that name; on ProvisionOnly/Reprovision it supersedes any earlier
	// start's marker on shared storage so a stale failure cannot remove the
	// newly provisioned files (ptone/scion#2632).
	if ss != nil {
		ownedAbandon.markWriting()
		if err := ss.takeName(opts); err != nil {
			s.agentLifecycleLog.Warn("Agent create failed before start",
				"agent_id", req.ID, "project_id", req.ProjectID,
				"name", req.Name, "slug", req.Slug, "error", sanitizeFailureCause(err.Error()))
			span.SetStatus(codes.Error, err.Error())
			RuntimeError(w, runtimeOpError(opCreateAgent, err).Error())
			return
		}
		// Last check before provisioning or start: for a full start, from
		// bind on the request ending no longer ends the create, so a create
		// whose caller has already gone (or that a stop, delete or newer
		// start reached) since the check after buildStartContext must not
		// proceed. finish removes the marker takeName wrote.
		if testHookSyncCreateBeforeBind != nil {
			testHookSyncCreateBeforeBind(req)
		}
		if ss.cancelled() {
			s.writeCreateRegistrationError(w, span, req, errCreateStartCancelled)
			return
		}
		if req.ProvisionOnly {
			// ProvisionOnly/Reprovision does not run Manager.Start or
			// completeOwnedStart, so ownedAbandon stays armed for
			// abandonOnErrorWriter and ctx stays linked to the request while
			// also cancelling if the registration is cancelled (stop, delete,
			// or newer create of the same name).
			provCtx, cancelProv := context.WithCancel(ctx)
			stopCancel := context.AfterFunc(ss.ctx, cancelProv)
			unbindStart = func() {
				stopCancel()
				cancelProv()
			}
			ctx = provCtx
		} else {
			// Tracked as a start in flight until Manager.Start, Run's deferred
			// cleanup and ss.finish have all returned (the deferred release
			// above runs finishTracked last).
			// The start runs with ctx's values as built up to here (policy
			// hook, skill resolver, hub agent defaults, worktree signal), never
			// under the registration's own context, which predates those
			// values. It is cancelled only when the registration is (a stop,
			// delete or newer start), by broker shutdown, or at the broker's
			// own bound, not when the request ends (bind, ptone/scion#4817).
			var startCtx, trackCtx context.Context
			// From here the start belongs to Manager.Start and its own failure
			// cleanup (completeOwnedStart): the reservation is no longer
			// released by an error response.
			ownedAbandon.disarm()
			startCtx, unbindStart = ss.bind(ctx, s.syncStartMaxDuration)
			trackCtx, finishTracked = s.startsInFlight.begin(startCtx, ss.key)
			s.startsInFlight.setRunID(trackCtx, opts.RunID)
			ctx = trackCtx
		}
	}

	// Branch based on provision-only flag
	if req.ProvisionOnly {
		// A provision-only create does not run Manager.Start (so ownedAbandon
		// is not disarmed above) and may write agent files from here; its
		// failures release the reservation only with the files proven absent.
		ownedAbandon.markWriting()
		// Provision only: set up dirs, worktree, templates without starting the container.
		// Reprovision (reincarnation) forces a fresh render of an existing agent's
		// config instead of reusing what's persisted — see Manager.Reprovision.
		var cfg *api.ScionConfig
		var err error
		if (req.MoveReincarnationID != "") != (req.ExpectExistingNFSWorkspace == agent.MoveWorkspaceFreshAgentDir) || req.Reprovision && req.MoveReincarnationID != "" {
			BadRequest(w, "a forced move's provision needs both the fresh-agent-dir expectation and the move reincarnation ID, on a provision that is not a reprovision")
			return
		}
		if req.ExpectExistingNFSWorkspace == agent.MoveWorkspaceFreshAgentDir {
			// A forced move recreates the workspace here: nothing for the
			// agent may exist on this broker yet, so provision never adopts
			// files it did not create. The provision marks the directory it
			// creates with the move's reincarnation ID.
			opts.MoveReincarnationID = req.MoveReincarnationID
			opts.WorkspaceSource = req.WorkspaceSource
			checker, ok := sc.Manager.(moveWorkspaceAbsenceChecker)
			if !ok {
				writeError(w, http.StatusConflict, api.BrokerErrCodeMoveTargetNotFresh, "this broker cannot confirm that a moved agent has no files here", nil)
				return
			}
			if paths, chkErr := checker.CheckMoveWorkspaceAbsent(ctx, opts); chkErr != nil {
				s.agentLifecycleLog.Warn("Agent move: refusing to recreate the agent over files on this broker",
					"agent_id", req.ID, "project_id", req.ProjectID, "paths", paths, "error", chkErr)
				span.SetStatus(codes.Error, "moved agent has files on this broker")
				// Fixed text: the paths are logged above, never returned
				// (ptone/scion#3113).
				msg := "Failed to provision moved agent: the agent already has files on this broker; refusing to recreate over them"
				if !errors.Is(chkErr, agent.ErrMoveWorkspacePresent) {
					msg = "Failed to provision moved agent: could not confirm that the agent has no files on this broker"
				}
				writeError(w, http.StatusConflict, api.BrokerErrCodeMoveTargetNotFresh, msg, nil)
				return
			}
		} else if req.ExpectExistingNFSWorkspace != "" {
			checker, ok := sc.Manager.(nfsMoveWorkspaceChecker)
			if !ok {
				Conflict(w, "this broker cannot confirm a moved agent's NFS workspace")
				return
			}
			if path, chkErr := checker.CheckNFSMoveWorkspace(opts.ProjectPath, req.ProjectID, opts.Name, req.ExpectExistingNFSWorkspace); chkErr != nil {
				s.agentLifecycleLog.Warn("Agent move: the agent's workspace is not on this broker's NFS export; refusing to provision",
					"agent_id", req.ID, "project_id", req.ProjectID, "path", path, "error", chkErr)
				span.SetStatus(codes.Error, chkErr.Error())
				Conflict(w, "Failed to provision moved agent: "+chkErr.Error())
				return
			}
		}
		if req.Reprovision {
			opts.ResetHome = req.ResetHome
			opts.ResetHomeID = req.ResetHomeID
			if req.ResetHome {
				s.runPreResetHarvest(ctx, r, sc.Manager, sc.RuntimeType, req, opts)
			}
			cfg, err = sc.Manager.Reprovision(ctx, opts)
			if err != nil && errors.Is(err, agent.ErrHomeResetApplied) {
				homeReset.markApplied()
			}
		} else {
			cfg, err = sc.Manager.Provision(ctx, opts)
		}
		if err != nil {
			// A skill failure anywhere in the error chain has its full text
			// logged once, with the correlation id its response carries.
			provisionSkill := skillFailureFrom(err, opts.RunID)
			if provisionSkill != nil {
				s.logSkillResolutionFailure(provisionSkill,
					"agent_id", req.ID, "project_id", req.ProjectID, "run_id", opts.RunID)
			}
			if d, ok := harnessPolicyRefusalFrom(err); ok {
				span.SetStatus(codes.Error, d.detail())
				s.writeHarnessPolicyRefusal(w, d, "provision agent", req.ID, nil)
				return
			}
			if wsReason, ok := workspaceNotPermittedFrom(err); ok {
				span.SetStatus(codes.Error, api.LaunchCodeWorkspaceNotPermitted)
				writeWorkspaceNotPermitted(w, wsReason, nil)
				return
			}
			// Design §3.4 Amendment A4.2: Reprovision wraps every refusal in
			// agent.ErrReprovisionRefused (workspace preconditions, running-container
			// check). Surface those as 409 Conflict rather than a generic 500 so
			// callers — and the reincarnate worker's failure message — can tell
			// "refused to run" apart from an actual provisioning error.
			if errors.Is(err, agent.ErrReprovisionRefused) {
				span.SetStatus(codes.Error, spanErrorText(err))
				logAttrs := []any{
					"agent_id", req.ID,
					"project_id", req.ProjectID,
					"run_id", opts.RunID,
				}
				var re *agent.ReprovisionRefusedError
				if errors.As(err, &re) {
					if re.Path != "" {
						logAttrs = append(logAttrs, "path", sanitizeFailureCause(re.Path))
					}
					cause := re.Error()
					if re.Err != nil {
						cause = cause + ": " + re.Err.Error()
					}
					logAttrs = append(logAttrs, "error", sanitizeFailureCause(cause))
				} else {
					logAttrs = append(logAttrs, "error", sanitizeFailureCause(err.Error()))
				}
				s.agentLifecycleLog.Warn("Agent reprovision refused", logAttrs...)
				Conflict(w, "Failed to provision agent: "+err.Error())
				return
			}
			span.SetStatus(codes.Error, spanErrorText(err))
			if errors.Is(err, agent.ErrProjectPathNotInitialized) {
				writeError(w, http.StatusConflict, ErrCodeProjectPathNotInitialized, err.Error(), nil)
				return
			}
			if config.IsAgentStateConflict(err) {
				writeError(w, http.StatusConflict, ErrCodeConflict, "Failed to provision agent: "+err.Error(), nil)
				return
			}
			if errors.Is(err, config.ErrHarnessConfigNotFound) || errors.Is(err, config.ErrTemplateNotFound) {
				// Names the resource without err's own text, which can carry
				// broker paths (ptone/scion#3113); the full error is logged.
				s.agentLifecycleLog.Warn("Agent provision failed: template or harness-config not found", append([]any{
					"agent_id", req.ID, "project_id", req.ProjectID, "run_id", opts.RunID},
					failureLogAttrs(err, provisionSkill)...)...)
				writeError(w, http.StatusNotFound, ErrCodeNotFound, notFoundMessage("provision agent", err, opts.TemplateName), nil)
				return
			}
			// A required skill reference that could not be resolved is mapped
			// to the status matching its cause (404 not found, 429 rate
			// limited, 504 timeout, 502 upstream/unreachable) rather than a
			// blanket 500/502, so the caller gets an actionable response (#2546).
			var skillErr *agent.SkillResolutionError
			if errors.As(err, &skillErr) {
				SkillResolutionFailed(w, skillErr, provisionSkill.ref)
				return
			}
			// An unusable harness-config provisioner is a configuration
			// error the caller must fix (ptone/scion#611).
			if ue, ok := unusableProvisionerFrom(err); ok {
				s.writeUnusableProvisioner(w, ue, "provision agent", req.ID, nil)
				return
			}
			if re, ok := hostedConfigRefusalFrom(err); ok {
				writeHostedConfigRefusalDetails(w, re, nil)
				return
			}
			if tpe, ok := templatePreflightErrorFrom(err); ok {
				writeTemplatePreflightError(w, "provision agent", tpe, nil)
				return
			}
			s.writeRuntimeOpError(w, ctx, "provision agent", err, "agent_id", req.ID)
			return
		}

		s.agentLifecycleLog.Info("Agent provisioned",
			"agent_id", req.ID, "project_id", req.ProjectID,
			"name", req.Name, "slug", req.Slug,
			"reprovision", req.Reprovision,
			"phase", string(state.PhaseCreated))

		// Build a response with "created" status (no container launched)
		agentResp := &AgentResponse{
			ID:     req.ID,
			Slug:   req.Slug,
			Name:   req.Name,
			Status: string(state.PhaseCreated),
			Phase:  string(state.PhaseCreated),
		}
		if cfg != nil {
			agentResp.HarnessConfig = cfg.HarnessConfig
			agentResp.Image = cfg.Image
			if cfg.Info != nil && !s.isFlat() {
				agentResp.Profile = cfg.Info.Profile
			}
		}
		// Report the runtime this dispatch resolved to (its profile), not
		// the broker's default runtime: the hub records this value as the
		// agent's runtime.
		agentResp.RuntimeType = sc.RuntimeType
		if rt := s.currentRuntime(); agentResp.RuntimeType == "" && rt != nil {
			agentResp.RuntimeType = rt.Name()
		}

		resp := CreateAgentResponse{
			Agent:   agentResp,
			Created: true,
			// Design §3.4 Amendment A2.2(a): echo Reprovision only when this branch actually
			// ran Manager.Reprovision, never merely because the request
			// asked for it — the hub's dispatch fails closed when it asked
			// for a reprovision and did not get this echo back.
			Reprovisioned: req.Reprovision,
			// A reprovision with ResetHome that succeeded always moved the
			// previous home aside (or found it already moved by an earlier
			// attempt of the same reset) and composed a fresh one.
			HomeReset: req.Reprovision && req.ResetHome,
		}
		writeJSON(w, http.StatusCreated, resp)
		return
	}

	// Full start: provision and launch the container
	startOpStart := time.Now()
	ownedAbandon.markWriting()
	agentInfo, err := sc.Manager.Start(ctx, opts)
	err = s.completeOwnedStart(ctx, sc.Manager, opts.RunID, err, true)
	if err != nil {
		// An unresolvable named resource (harness-config or template) is a
		// naming problem the caller can act on, not an infrastructure
		// failure — track and report it as a 404 instead of folding it into
		// the generic 502 the hub maps RuntimeError to (ptone/scion#1316
		// fault 3).
		notFoundErr := errors.Is(err, config.ErrHarnessConfigNotFound) || errors.Is(err, config.ErrTemplateNotFound)
		// A required skill reference that could not be resolved is mapped to
		// the status matching its cause (404 not found, 429 rate limited,
		// 504 timeout, 502 upstream/unreachable) rather than a blanket
		// 500/502, so the caller gets an actionable response (#2546).
		var skillErr *agent.SkillResolutionError
		isSkillErr := errors.As(err, &skillErr)
		policyDecision, isPolicyErr := harnessPolicyRefusalFrom(err)
		unusableErr, isUnusable := unusableProvisionerFrom(err)
		hostedErr, isHostedRefusal := hostedConfigRefusalFrom(err)
		agentPolicyErr, isAgentPolicyRefusal := agentPolicyErrorFrom(err)
		hostNetRefusalMsg, isHostNetRefusal := agent.HostNetworkRefusalMessage(err)
		wsReason, isWorkspaceNotPermitted := workspaceNotPermittedFrom(err)
		storageErr, isStorageRefusal := storageMigrationRequiredFrom(err)
		resourceErr, isResourceRefusal := resourceLimitsErrorFrom(err)
		imageDigestErr, isImageDigestRefusal := imageDigestErrorFrom(err)
		genericCmdMsg, isGenericCmdErr := genericCommandErrorFrom(err)
		templatePreflightErr, isTemplatePreflightErr := templatePreflightErrorFrom(err)

		createSkill := skillFailureFrom(err, opts.RunID)
		s.agentLifecycleLog.Error("Agent create failed", append(append([]any{
			"agent_id", req.ID, "project_id", req.ProjectID, "run_id", opts.RunID,
			"name", req.Name, "slug", req.Slug, "runtime", sc.RuntimeType, "profile", opts.Profile},
			failureLogAttrs(err, createSkill)...),
			runtimeCauseLogAttrs(err, createSkill)...)...)
		if createSkill != nil {
			s.logSkillResolutionFailure(createSkill,
				"agent_id", req.ID, "project_id", req.ProjectID, "run_id", opts.RunID)
		}

		// Clean up provisioned agent files so they don't become orphans --
		// but only while this start still owns the agent name. The files
		// are addressed by name, and a newer agent with the same name may
		// have started since (for example, this agent was deleted while
		// its start was blocked and the name was reused); its files must
		// survive this start's failure. ownsName is a fresh read of the
		// name's marker, taken right before the removal. Subject to that
		// guard, this covers every Start failure, including a skill
		// resolution failure above (#2546). It covers broker files only,
		// not the hub's agent record.
		// The files must also still be this run's (ptone/scion#2675): a
		// newer run recorded in the host state file owns them otherwise,
		// and an owner that cannot be determined keeps them
		// (ptone/scion#4771).
		if opts.ProjectPath != "" {
			// The ownership checks and the removal run under the
			// process-wide workspace lock on the agent's files.
			func() {
				lockCtx, cancelLock := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
				unlockFiles, lockErr := s.lockAgentFiles(lockCtx, opts.ProjectPath, opts.Name)
				cancelLock()
				if lockErr != nil {
					s.agentLifecycleLog.Warn("Skipped agent file cleanup after start failure: the agent's workspace lock is unavailable",
						"agent_id", req.ID, "project_id", req.ProjectID, "agent", opts.Name)
					return
				}
				defer unlockFiles()
				if !ss.ownsName() {
					s.agentLifecycleLog.Info("Skipped agent file cleanup after start failure: the agent name is now owned by a newer start",
						"agent_id", req.ID, "project_id", req.ProjectID, "agent", opts.Name)
				} else if owner, ownerErr := agentFilesRunOwner(agent.RunOwnerTargetFor(opts), opts.RunID); ownerErr != nil {
					s.agentLifecycleLog.Warn("Skipped agent file cleanup after start failure: the owner of the agent's files is unknown",
						"agent_id", req.ID, "project_id", req.ProjectID, "agent", opts.Name,
						"run_id", opts.RunID, "error", ownerErr)
				} else if owner != "" {
					s.agentLifecycleLog.Info("Skipped agent file cleanup after start failure: the agent's files belong to another run",
						"agent_id", req.ID, "project_id", req.ProjectID, "agent", opts.Name,
						"run_id", opts.RunID, "files_run_id", owner)
				} else if cleanupErr := agent.DeleteStartFailureFiles(opts.Name, startSharerKey(req.ID), opts.ProjectPath, opts.HubProjectID); cleanupErr != nil && !errors.Is(cleanupErr, agent.ErrAgentProjectUnresolved) {
					s.agentLifecycleLog.Warn("Failed to clean up agent files after start failure",
						"agent_id", req.ID, "project_id", req.ProjectID, "agent", opts.Name, "error", cleanupErr)
				} else {
					s.agentLifecycleLog.Info("Cleaned up provisioned agent files after start failure",
						"agent_id", req.ID, "project_id", req.ProjectID, "agent", opts.Name)
					// A flat instance retires the failed create's record
					// once its run ended and its files are proven gone
					// (ptone/scion#5768).
					if ownedAbandon != nil && cleanupErr == nil {
						removed := s.filesRemovedAfterCleanup(ownedAbandon.key.projectID, ownedAbandon.slug, opts.Name, opts.ProjectPath, opts.HubProjectID)
						s.retireEndedCreate(ownedAbandon.key, removed, ownedAbandon.hold)
					}
				}
			}()
		}
		span.SetStatus(codes.Error, spanErrorText(err))
		if writeVolumeStartRefusal(w, err, nil) {
			return
		}
		gitRefusal, isGitRefusal := util.StartRefusalText(err)
		switch {
		case isPolicyErr:
			s.writeHarnessPolicyRefusal(w, policyDecision, "create agent", req.ID, nil)
		case isUnusable:
			s.writeUnusableProvisioner(w, unusableErr, "create agent", req.ID, nil)
		case isHostedRefusal:
			writeHostedConfigRefusalDetails(w, hostedErr, nil)
		case isAgentPolicyRefusal:
			writeAgentPolicyRefused(w, agentPolicyErr, opCreateAgent, nil)
		case isHostNetRefusal:
			writeAgentPolicyRefusedMessage(w, hostNetRefusalMsg, opCreateAgent, nil)
		case isWorkspaceNotPermitted:
			writeWorkspaceNotPermitted(w, wsReason, nil)
		case isStorageRefusal:
			s.writeStorageMigrationRequired(w, storageErr, "create agent", req.ID, nil)
		case isResourceRefusal:
			// The runtime refused the resource spec before creating
			// anything (ptone/scion#7103). The full error is logged above.
			writeResourceLimitsRefused(w, resourceErr, opCreateAgent, nil)
		case isImageDigestRefusal:
			// The runtime requires a digest-pinned image and rejected or
			// could not resolve the supplied reference. Full error logged above.
			writeImageDigestRefused(w, imageDigestErr, opCreateAgent, nil)
		case isGenericCmdErr:
			writeGenericCommandRefused(w, opCreateAgent, genericCmdMsg, nil)
		case isTemplatePreflightErr:
			writeTemplatePreflightError(w, opCreateAgent, templatePreflightErr, nil)
		case errors.Is(err, agent.ErrContainerNameInUse):
			// Fixed text, as restart and the async launch give: a wrapped
			// error can carry runtime detail. The full error is logged above.
			Conflict(w, agent.ErrContainerNameInUse.Error())
		case isRunNameConflict(err):
			// Fixed text: the wrapped error names the namespace, object and
			// the other run's ID, which must not reach clients (see
			// runtimeOpError). The full error is logged above.
			Conflict(w, scionrt.ErrRunConflict.Error())
		case notFoundErr:
			// Names the resource without err's own text, which can carry
			// broker paths (ptone/scion#3113). The full error is logged above.
			writeError(w, http.StatusNotFound, ErrCodeNotFound, notFoundMessage(opCreateAgent, err, opts.TemplateName), nil)
		case isSkillErr:
			SkillResolutionFailed(w, skillErr, createSkill.ref)
		case isGitRefusal:
			// The repository's git config sets keys agents may not be given.
			writeGitConfigRefusalText(w, gitRefusal, nil)
		case errors.Is(err, agent.ErrProjectPathNotInitialized):
			writeError(w, http.StatusConflict, ErrCodeProjectPathNotInitialized, err.Error(), nil)
		case config.IsAgentStateConflict(err):
			writeError(w, http.StatusConflict, ErrCodeConflict, "Failed to create agent: "+err.Error(), nil)
		case errors.Is(err, agent.ErrProjectShareNotMounted):
			// The start found no project storage share on this broker
			// (the Kubernetes workspace leaves). err names the mount
			// point and is logged above; the body names the fields.
			writeError(w, http.StatusServiceUnavailable, ErrCodeProjectStorageUnavailable, projectShareNotMountedText(err), nil)
		case errors.Is(err, scionrt.ErrImageLacksNetnsSetup):
			writeError(w, http.StatusUnprocessableEntity, api.LaunchCodeImageLacksNetnsSetup, launchFailureText[api.LaunchCodeImageLacksNetnsSetup], nil)
		case errors.Is(err, agent.ErrInvalidMaxDuration):
			writeError(w, http.StatusUnprocessableEntity, api.LaunchCodeInvalidMaxDuration, launchFailureText[api.LaunchCodeInvalidMaxDuration], nil)
		case errors.Is(err, scionrt.ErrSharedDirClaimUnresolved):
			writeError(w, http.StatusUnprocessableEntity, api.LaunchCodeSharedDirStorageUnconfigured, launchFailureText[api.LaunchCodeSharedDirStorageUnconfigured], nil)
		default:
			writeCreateRuntimeError(w, err)
		}
		return
	}

	s.agentLifecycleLog.Info("Agent dispatch: start complete",
		"agent_id", req.ID, "name", req.Name,
		"startElapsed", time.Since(startOpStart).String(),
		"totalElapsed", time.Since(createStart).String())
	s.agentLifecycleLog.Info("Agent created",
		"agent_id", req.ID, "project_id", req.ProjectID,
		"name", req.Name, "slug", req.Slug,
		"phase", string(state.PhaseRunning),
		"container_status", agentInfo.ContainerStatus)

	// Log auth resolution info visible in broker logs
	for _, w := range agentInfo.Warnings {
		if strings.HasPrefix(w, "Auth:") {
			s.agentLifecycleLog.Info("Agent auth resolution", "agent_id", req.ID, "project_id", req.ProjectID, "agent", req.Name, "result", w)
		}
	}

	resp := CreateAgentResponse{
		Agent:   agentInfoPtr(AgentInfoToResponse(*agentInfo)),
		Created: true,
	}
	if (bootstrapSkipsExistingWorkspace(req) || bootstrapSkipped.skipped) && resp.Agent != nil {
		resp.Agent.Warnings = append(resp.Agent.Warnings, bootstrapSkippedWarning)
	}
	if len(sc.Warnings) > 0 && resp.Agent != nil {
		resp.Agent.Warnings = append(resp.Agent.Warnings, sc.Warnings...)
	}

	writeJSON(w, http.StatusCreated, resp)
}

// errInvalidWorkspaceDir marks a downloadWorkspaceFromGCS error caused by a
// workspace directory that fails scionrt.ValidateWorkspaceSource: a client
// error (400) on the synchronous path rather than a runtime error.
var errInvalidWorkspaceDir = errors.New("invalid workspace directory")

// errWorkspaceStorageUnconfigured marks a downloadWorkspaceFromGCS error
// caused by having no bucket to download the workspace upload from: the
// request carries no WorkspaceStorageBucket (a hub that predates it) and the
// broker has no StorageBucket setting. Answered with
// writeWorkspaceStorageUnconfigured (422), not a runtime error
// (ptone/scion#3422).
var errWorkspaceStorageUnconfigured = errors.New("storage bucket not configured for workspace bootstrap")

// workspaceStorageUnconfiguredMessage is the user-facing text for
// errWorkspaceStorageUnconfigured.
const workspaceStorageUnconfiguredMessage = "Cannot download the uploaded workspace: the create request names no storage bucket and this runtime broker has no storage bucket configured. " +
	"Update the hub so it sends the workspace bucket, or configure the broker's storage bucket (storage.bucket or --storage-bucket)."

// GCS workspace bootstrap ops (failedOpText): each names one step of
// downloadWorkspaceFromGCS in the fixed client text for its failure.
const (
	opGetGlobalDir       = "get global dir"
	opCreateWorkspaceDir = "create workspace directory"
	opDownloadWorkspace  = "download workspace from GCS"
)

// opValidateWorkspaceDir is the op logged when the GCS workspace bootstrap
// directory fails validation. The client gets invalidWorkspaceDirMessage
// (400), without the validation error, which names the broker's workspace
// path; that error is logged at the broker (ptone/scion#3855).
const opValidateWorkspaceDir = "validate workspace directory"

// invalidWorkspaceDirMessage is the client text for errInvalidWorkspaceDir.
const invalidWorkspaceDirMessage = "Invalid workspace directory"

// workspaceBootstrapFailed logs a runtime failure of the GCS workspace
// bootstrap step op and returns downloadWorkspaceFromGCS's error triple for
// it: the attempt status, the fixed client text, and cause wrapped for span
// status and logging.
func (s *Server) workspaceBootstrapFailed(req CreateAgentRequest, op string, cause error) (attemptMsg, httpMessage string, err error) {
	s.logWorkspaceBootstrapFailure(req, op, cause)
	return "failed to " + op, failedOpText(op), fmt.Errorf("failed to %s: %w", op, cause)
}

// logWorkspaceBootstrapFailure records a GCS workspace bootstrap failure's
// cause at the broker, which the client text leaves out. It names the
// agent, project and run, never the request's credentials. An invalid
// workspace directory is a 400 for the request, so it is logged at Warn;
// every other step failure is logged at Error.
func (s *Server) logWorkspaceBootstrapFailure(req CreateAgentRequest, op string, cause error) {
	level := slog.LevelError
	if op == opValidateWorkspaceDir {
		level = slog.LevelWarn
	}
	args := []any{"op", op, "agent_id", req.ID, "project_id", req.ProjectID, "run_id", req.RunID, "error", cause}
	args = append(args, runtimeFailureLogAttrs(cause)...)
	s.agentLifecycleLog.Log(context.Background(), level, "GCS workspace bootstrap failed", args...)
}

// workspaceStorageBucket returns the bucket a create request's workspace
// upload is downloaded from: the bucket the hub sent with the request, else
// this broker's own StorageBucket setting, else "".
func (s *Server) workspaceStorageBucket(req CreateAgentRequest) string {
	if req.WorkspaceStorageBucket != "" {
		return req.WorkspaceStorageBucket
	}
	return s.config.StorageBucket
}

// writeWorkspaceStorageUnconfigured answers a create that cannot download
// its workspace upload because no bucket is known for it.
func writeWorkspaceStorageUnconfigured(w http.ResponseWriter) {
	writeError(w, http.StatusUnprocessableEntity, ErrCodeWorkspaceStorageUnconfigured, workspaceStorageUnconfiguredMessage, nil)
}

// writeWorkspaceDownloadModeUnsupported answers a create whose workspace
// download mode this broker does not know.
func writeWorkspaceDownloadModeUnsupported(w http.ResponseWriter) {
	writeError(w, http.StatusUnprocessableEntity, ErrCodeWorkspaceDownloadModeUnsupported, workspaceDownloadModeUnsupportedMessage, nil)
}

// downloadWorkspaceFromGCS performs the non-git GCS workspace bootstrap when
// req.WorkspaceStoragePath is set. It was factored out of createAgent's
// inline admission step so the async-launch path (runLaunch) performs the
// same step in its goroutine (design t1-async-create-v11.md §3.1: "Launch is
// the GCS workspace download ... plus Manager.Start, in a goroutine"). It
// downloads from the request's bucket, else this broker's StorageBucket
// (workspaceStorageBucket), and refuses before creating the workspace
// directory when neither is set.
//
// Returns opts unchanged when WorkspaceStoragePath is empty. On error it
// returns: the short status string the synchronous caller records on the
// dispatch attempt; httpMessage, the capitalized client text; and err, a
// normal lowercase Go error that wraps the cause, for span status and
// logging only. err is errWorkspaceStorageUnconfigured when no bucket is
// known, which callers answer with a 422 rather than a runtime error, and
// wraps errInvalidWorkspaceDir for a directory that fails validation (400).
//
// For a runtime failure (resolving the global dir, creating the directory,
// the GCS download) httpMessage is the fixed failedOpText lead only, never
// the cause's own text: an os error names the broker's workspace path, and
// a GCS sync error can carry bucket, object or credential detail
// (ptone/scion#3496). The cause is logged here, with the agent, project and
// run, so it reaches the broker log on both the synchronous and the async
// path. Both paths send httpMessage to the client for every failure
// (the async path under runtime_error), so their texts are identical.
func (s *Server) downloadWorkspaceFromGCS(ctx context.Context, req CreateAgentRequest, opts api.StartOptions) (updated api.StartOptions, attemptMsg string, httpMessage string, err error) {
	if req.WorkspaceStoragePath == "" {
		return opts, "", "", nil
	}

	// The download mode is chosen before anything is created: a mode this
	// broker does not know is refused, never answered with the bucket
	// download (errWorkspaceDownloadModeUnsupported, 422).
	signed, modeErr := selectWorkspaceDownloadMode(req)
	if modeErr != nil {
		s.logWorkspaceBootstrapFailure(req, opSelectWorkspaceDownload, modeErr)
		return opts, "workspace download mode not supported", workspaceDownloadModeUnsupportedMessage, modeErr
	}

	// Validate (inside resolveGCSWorkspaceDir) before anything below
	// creates or writes under the directory.
	workspaceDir, attemptMsg, httpMessage, err := s.resolveGCSWorkspaceDir(req)
	if err != nil {
		if !errors.Is(err, errInvalidWorkspaceDir) {
			// resolveGCSWorkspaceDir also runs at async admission, where any
			// other error is left to this step, so the detail is logged here
			// rather than there (once per attempt).
			s.logWorkspaceBootstrapFailure(req, opGetGlobalDir, err)
		}
		return opts, attemptMsg, httpMessage, err
	}

	// Resolve the bucket before creating anything: a broker with no bucket
	// for the upload refuses the create with errWorkspaceStorageUnconfigured
	// (422) instead of leaving an empty workspace directory behind.
	// The signed-URL download needs no bucket: the Hub lists and signs.
	bucket := s.workspaceStorageBucket(req)
	if bucket == "" && !signed {
		return opts, "storage bucket not configured", workspaceStorageUnconfiguredMessage,
			errWorkspaceStorageUnconfigured
	}

	// The download and the records written with it run under the
	// process-wide workspace lock on the directory: two Runtime
	// Broker instances never materialize one project concurrently, and a
	// project removal never runs meanwhile.
	unlockWorkspace, lockErr := s.locks().Lock(ctx, workspaceDir)
	if lockErr != nil {
		attemptMsg, httpMessage, err = s.workspaceBootstrapFailed(req, opCreateWorkspaceDir, lockErr)
		return opts, attemptMsg, httpMessage, err
	}
	defer unlockWorkspace()

	// The signed download stages beside the workspace. A stage left by a
	// crashed attempt on a host-local workspace is removed right after the
	// lock is taken, before the skip check; a shared Layout leaf's stages are
	// removed inside its provisioning locks (applySharedSignedBootstrap).
	_, sharedRel, sharedWS, _ := s.sharedBootstrapWorkspace(req)
	if signed && !sharedWS {
		if recErr := recoverLocalBootstrapStages(filepath.Dir(workspaceDir), filepath.Base(workspaceDir)); recErr != nil {
			attemptMsg, httpMessage, err = s.workspaceBootstrapFailed(req, opDownloadWorkspace, recErr)
			return opts, attemptMsg, httpMessage, err
		}
	}

	// A project-level workspace that already existed when the create was
	// admitted is in use (by earlier agents of the project): it is never
	// overwritten from a laptop's upload. The agent uses it as it is and
	// the create answers with bootstrapSkippedWarning (ptone/scion#5815). Nothing is downloaded, recorded or
	// re-marked.
	// The signed mode decides its skip under this lock instead, after
	// recovery (signedBootstrapLocal): a project workspace that holds only
	// its root identity entry counts as absent there.
	if !signed && bootstrapSkipsExistingWorkspace(req) {
		s.agentLifecycleLog.Info("Workspace bootstrap skipped: the project workspace already exists on this broker",
			"agent_id", req.ID, "project_id", req.ProjectID)
		opts.Workspace = workspaceDir
		return opts, "", "", nil
	}

	// A hub-managed project on the shared Layout: the upload is applied to
	// the shared workspace under the project's provisioning locks, only
	// when it is not in use yet (no sentinel and no content), and the
	// sentinel is written after it. No broker-local record or workspace
	// marker is written: the project's identity lives in its configuration
	// at the project root.
	if sharedWS {
		var skipped bool
		var applyErr error
		if signed {
			skipped, applyErr = s.applySharedSignedBootstrap(ctx, req, sharedRel)
		} else {
			skipped, applyErr = s.applySharedBootstrap(ctx, workspaceDir, sharedRel, func(lockCtx context.Context) error {
				if s.config.Debug {
					s.agentLifecycleLog.Debug("Downloading workspace from GCS into the shared workspace", "agent_id", req.ID,
						"bucket", bucket, "storagePath", req.WorkspaceStoragePath+"/files", "projectSlug", req.ProjectSlug)
				}
				return s.workspaceDownloader()(lockCtx, bucket, req.WorkspaceStoragePath+"/files", workspaceDir)
			})
		}
		if applyErr != nil {
			attemptMsg, httpMessage, err = s.workspaceBootstrapFailed(req, signedBootstrapOp(applyErr), applyErr)
			return opts, attemptMsg, httpMessage, err
		}
		if skipped {
			s.agentLifecycleLog.Info("Workspace bootstrap skipped: the shared project workspace came into use meanwhile",
				"agent_id", req.ID, "project_id", req.ProjectID)
			// The create answers with bootstrapSkippedWarning too.
			if out, ok := ctx.Value(bootstrapOutcomeKey{}).(*bootstrapOutcome); ok {
				out.skipped = true
			}
		}
		opts.Workspace = workspaceDir
		return opts, "", "", nil
	}

	if signed {
		skipped, populated, signedErr := s.signedBootstrapLocal(ctx, req, workspaceDir)
		if signedErr != nil {
			attemptMsg, httpMessage, err = s.workspaceBootstrapFailed(req, signedBootstrapOp(signedErr), signedErr)
			return opts, attemptMsg, httpMessage, err
		}
		if skipped {
			// The project workspace came into use after admission: it is
			// never overwritten, as for one that existed at admission.
			s.agentLifecycleLog.Info("Workspace bootstrap skipped: the project workspace came into use meanwhile",
				"agent_id", req.ID, "project_id", req.ProjectID)
			if out, ok := ctx.Value(bootstrapOutcomeKey{}).(*bootstrapOutcome); ok {
				out.skipped = true
			}
			opts.Workspace = workspaceDir
			return opts, "", "", nil
		}
		if populated {
			// A marker-only project directory (left by an earlier failed
			// attempt) counts as absent in the signed mode, so this
			// bootstrap created the broker copy: record it.
			req.workspaceAbsentAtAdmission = true
		}
		return s.finishWorkspaceBootstrap(req, opts, workspaceDir), "", "", nil
	}

	var mkErr error
	if handled, err := config.EnsurePrivateStateDir(workspaceDir, 0o755); handled {
		mkErr = err
	} else {
		mkErr = os.MkdirAll(workspaceDir, 0755)
	}
	if mkErr != nil {
		attemptMsg, httpMessage, err = s.workspaceBootstrapFailed(req, opCreateWorkspaceDir, mkErr)
		return opts, attemptMsg, httpMessage, err
	}

	if s.config.Debug {
		s.agentLifecycleLog.Debug("Downloading workspace from GCS", "agent_id", req.ID,
			"bucket", bucket,
			"storagePath", req.WorkspaceStoragePath+"/files",
			"workspaceDir", workspaceDir,
			"projectSlug", req.ProjectSlug,
		)
	}

	if syncErr := s.workspaceDownloader()(ctx, bucket, req.WorkspaceStoragePath+"/files", workspaceDir); syncErr != nil {
		attemptMsg, httpMessage, err = s.workspaceBootstrapFailed(req, opDownloadWorkspace, syncErr)
		return opts, attemptMsg, httpMessage, err
	}
	return s.finishWorkspaceBootstrap(req, opts, workspaceDir), "", "", nil
}

// finishWorkspaceBootstrap records a host-local workspace bootstrap that
// completed: the broker workspace record for a project directory created by
// it. It returns opts with the workspace set.
func (s *Server) finishWorkspaceBootstrap(req CreateAgentRequest, opts api.StartOptions, workspaceDir string) api.StartOptions {
	if req.ProjectSlug != "" {
		if recErr := recordBrokerWorkspaceCopy(req.ProjectSlug, req.ProjectID, !req.workspaceAbsentAtAdmission); recErr != nil {
			s.agentLifecycleLog.Warn("Failed to write broker workspace record",
				append([]any{"agent_id", req.ID, "project_id", req.ProjectID}, identityErrorAttrs(recErr)...)...)
		}
	}

	opts.Workspace = workspaceDir
	// Keep opts.ProjectPath so that ProvisionAgent resolves the correct
	// agent directory. The explicit workspace takes precedence over the
	// worktree logic in ProvisionAgent, so no worktree will be created.
	return opts
}

// bootstrapOutcome records, for the synchronous create path, that the
// workspace bootstrap was skipped because the shared workspace came into
// use between admission and the provisioning locks, so the create answers
// with bootstrapSkippedWarning as for a skip decided at admission. Carried
// in the download's context under bootstrapOutcomeKey.
type bootstrapOutcome struct{ skipped bool }

type bootstrapOutcomeKey struct{}

// bootstrapSkippedWarning is the create warning for a workspace bootstrap
// whose upload was not applied because the project workspace already
// existed on the broker (bootstrapSkipsExistingWorkspace).
const bootstrapSkippedWarning = "The project workspace already exists on the runtime broker, so the uploaded files were not applied; use `scion sync to <agent>` to push changes"

// bootstrapSkipsExistingWorkspace reports whether a create's workspace
// bootstrap must leave the workspace alone: a project-level (slug)
// bootstrap whose workspace directory createAgent found existing when it
// admitted the create. Per-agent bootstrap directories, and a request
// whose project path was not checked at admission (one that names its
// project path, such as the global project), are always applied.
func bootstrapSkipsExistingWorkspace(req CreateAgentRequest) bool {
	return req.WorkspaceStoragePath != "" && req.ProjectSlug != "" && req.workspaceAdmissionChecked && !req.workspaceAbsentAtAdmission
}

// resolveGCSWorkspaceDir computes the directory a GCS workspace bootstrap
// downloads into and validates it as a workspace source. It only reads the
// filesystem (symlink resolution), so the async admission path can run it
// before accepting a launch, and downloadWorkspaceFromGCS runs it again
// right before creating the directory. Errors use the same three-part shape
// as downloadWorkspaceFromGCS; a validation failure wraps
// errInvalidWorkspaceDir.
func (s *Server) resolveGCSWorkspaceDir(req CreateAgentRequest) (resolvedDir string, attemptMsg string, httpMessage string, err error) {
	// For hub-managed projects (ProjectSlug set), use the conventional path
	// ~/.scion/projects/<slug>/ instead of the worktree-based path.
	var workspaceDir string
	var workspaceRoot string
	sharedWS, _, shared, sharedErr := s.sharedBootstrapWorkspace(req)
	switch {
	case sharedErr != nil:
		s.logWorkspaceBootstrapFailure(req, opValidateWorkspaceDir, sharedErr)
		return "", "invalid workspace directory", invalidWorkspaceDirMessage,
			fmt.Errorf("%w: %w", errInvalidWorkspaceDir, sharedErr)
	case shared:
		// A hub-managed project on the shared Layout: the project's
		// workspace Mount on the share, below its project root.
		workspaceRoot = req.ProjectPath
		workspaceDir = sharedWS
	case req.ProjectSlug != "":
		globalDir, gdErr := config.GetGlobalDir()
		if gdErr != nil {
			return "", "failed to resolve global dir", failedOpText(opGetGlobalDir),
				fmt.Errorf("failed to %s: %w", opGetGlobalDir, gdErr)
		}
		workspaceRoot = filepath.Join(globalDir, "projects")
		workspaceDir = filepath.Join(workspaceRoot, req.ProjectSlug)
	default:
		workspaceRoot = s.config.WorktreeBase
		workspaceDir = filepath.Join(workspaceRoot, req.Name, "workspace")
	}

	// Validate before anything is created or written: req.ProjectSlug
	// and req.Name are already constrained to a single path element by the
	// caller, but this still runs independently, the same gate every other
	// workspace source goes through, before MkdirAll/SyncFromGCS ever touch
	// the filesystem. Callers use the resolved, symlink-free path it
	// returns, not the original join.
	resolvedWorkspaceDir, verr := scionrt.ValidateWorkspaceSource(workspaceDir, workspaceRoot)
	if verr != nil {
		s.logWorkspaceBootstrapFailure(req, opValidateWorkspaceDir, verr)
		return "", "invalid workspace directory", invalidWorkspaceDirMessage,
			fmt.Errorf("%w: %w", errInvalidWorkspaceDir, verr)
	}
	return resolvedWorkspaceDir, "", "", nil
}

// hydrateTemplate resolves a Hub template to a local directory for provisioning.
// Returns the local template path, or empty string if no Hub template was specified.
//
// Resolution always goes through the connection's storage backend — there is a
// single read path for every topology. When the backend is the local filesystem
// (co-located workstation mode) the broker reads the resource directly from the
// backend's on-disk location; otherwise it hydrates from remote storage via
// signed URLs and the content-addressed cache.
func (s *Server) hydrateTemplate(ctx context.Context, cfg *CreateAgentConfig, conn *HubConnection) (string, error) {
	// Check if we have template info from Hub
	if cfg.TemplateID == "" && cfg.TemplateHash == "" {
		// No Hub template info provided, use local template handling
		return "", nil
	}

	// Local-backend direct read: the backend is the filesystem, so resolution is
	// a local path read — no HTTP, no cache.
	if conn.LocalStorage != nil {
		ref := cfg.TemplateID
		if ref == "" {
			ref = cfg.Template
		}
		path, err := s.resolveLocalResource(ctx, storage.ResourceKindTemplate, ref, conn)
		if err != nil {
			return "", err
		}
		if path != "" {
			return path, nil
		}
		// Not present in the backend yet — fall through to hydration.
	}

	hydrator := conn.Hydrator
	if hydrator == nil {
		return "", nil
	}

	// If we have a template hash, try to use it for cache lookup
	if cfg.TemplateHash != "" && cfg.TemplateID != "" {
		return hydrator.HydrateWithHash(ctx, cfg.TemplateID, cfg.TemplateHash)
	}

	// Just have template ID, do full hydration
	if cfg.TemplateID != "" {
		return hydrator.Hydrate(ctx, cfg.TemplateID)
	}

	return "", nil
}

// hydrateHarnessConfig resolves a Hub harness-config to a local directory for
// provisioning, mirroring hydrateTemplate. Returns the local directory path, or
// an empty string when no Hub harness-config was specified (the broker then
// falls back to its on-disk harness-config search). This is the §7.3 step-4
// consume path that makes harness-configs usable from a broker that lacks the
// config on its local filesystem.
func (s *Server) hydrateHarnessConfig(ctx context.Context, cfg *CreateAgentConfig, conn *HubConnection) (string, error) {
	if cfg == nil || (cfg.HarnessConfigID == "" && cfg.HarnessConfigHash == "") {
		if cfg != nil && cfg.HarnessConfig != "" {
			s.agentLifecycleLog.Warn("Harness-config hydration skipped: dispatch names harness-config but carries no config ID or hash; broker will fall back to on-disk search",
				"harness_config", cfg.HarnessConfig)
		}
		return "", nil
	}

	// Local-backend direct read (co-located workstation mode).
	//
	// Before returning the local path, verify that the dispatch's content
	// hash still matches the hub's authoritative hash. After a hub
	// re-bootstrap the DB hash changes, but the dispatch that created this
	// agent may carry the pre-bootstrap hash. In that window the on-disk
	// files are already updated (bootstrap writes storage before the DB),
	// so the local path is correct — but if the hashes diverge we must
	// re-fetch metadata to confirm, preventing a stale read if the storage
	// write is still in flight.
	if conn.LocalStorage != nil {
		ref := cfg.HarnessConfigID
		if ref == "" {
			ref = cfg.HarnessConfig
		}

		// Verify the dispatch hash is current by fetching live metadata
		// from the hub. For a co-located hub this is a cheap loopback DB
		// read. If the hashes match, the local storage path is
		// authoritative; if they differ the resource was re-bootstrapped
		// and we must use the current state.
		localPathOK := true
		var currentHC *hubclient.HarnessConfig
		if conn.HubClient != nil && cfg.HarnessConfigHash != "" && ref != "" {
			var metaErr error
			currentHC, metaErr = conn.HubClient.HarnessConfigs().Get(ctx, ref)
			if metaErr != nil {
				return "", wrapResourceMetaErr(metaErr, "harness-config")
			}
			if currentHC != nil && currentHC.ContentHash != cfg.HarnessConfigHash {
				s.agentLifecycleLog.Info("harness-config content hash changed since dispatch; using current version",
					"ref", ref,
					"dispatch_hash", cfg.HarnessConfigHash,
					"current_hash", currentHC.ContentHash)
				localPathOK = false
			}
		}

		if localPathOK {
			if currentHC != nil {
				// We already fetched metadata above; resolve the local
				// path directly to avoid a duplicate hub round-trip.
				if resolver, ok := conn.LocalStorage.(localObjectResolver); ok {
					objectPath := currentHC.StoragePath
					if objectPath == "" {
						objectPath = storage.ResourceStoragePath("", storage.ResourceKindHarnessConfig, currentHC.Scope, currentHC.ScopeID, currentHC.Slug)
					}
					dir := resolver.ObjectFSPath(objectPath)
					info, statErr := os.Stat(dir)
					if statErr == nil && info.IsDir() {
						return dir, nil
					}
				}
			} else {
				// Hash check was skipped (no hub client or no dispatch
				// hash); resolve via the standard path which fetches
				// metadata itself.
				path, err := s.resolveLocalResource(ctx, storage.ResourceKindHarnessConfig, ref, conn)
				if err != nil {
					return "", err
				}
				if path != "" {
					return path, nil
				}
			}
		}
		// Not present in the backend yet or hash mismatch — fall through to hydration.
	}

	resolver := conn.HCResolver
	if resolver == nil {
		s.agentLifecycleLog.Warn("Harness-config hydration skipped: dispatch carries a hub harness-config ID or hash but this hub connection has no harness-config resolver; broker will fall back to on-disk search",
			"harness_config", cfg.HarnessConfig,
			"harness_config_id", cfg.HarnessConfigID,
			"harness_config_hash", cfg.HarnessConfigHash)
		return "", nil
	}

	// Always resolve via the hub's current metadata rather than trusting
	// the dispatch hash, which may be stale after a re-bootstrap.
	if cfg.HarnessConfigID != "" {
		return resolver.Resolve(ctx, cfg.HarnessConfigID)
	}

	// Hash-only dispatch: the hub's integrity expectation cannot be honoured
	// without a record ID to resolve, so the broker falls back to on-disk
	// search. The hub always stamps ID and hash together, so this is reachable
	// only from a non-hub or hand-built request; warn so the substitution is
	// not silent (ptone/scion#620). Observability only; not refused.
	s.agentLifecycleLog.Warn("Harness-config hydration skipped: dispatch carries a harness-config hash but no config ID; broker will fall back to on-disk search and the hash is not verified",
		"harness_config", cfg.HarnessConfig,
		"harness_config_hash", cfg.HarnessConfigHash)
	return "", nil
}

// localObjectResolver is implemented by storage backends (the local filesystem
// backend) that can map an object path to an absolute on-disk path. This is the
// LocalDirBackend seam from §7.3: one assertion, used for every resource kind.
type localObjectResolver interface {
	ObjectFSPath(objectPath string) string
}

// resolveLocalResource resolves a resource of the given kind directly from a
// co-located local storage backend. It returns the on-disk directory backing the
// resource, or an empty string if the backend cannot serve it directly (caller
// then falls back to hydration). Metadata is fetched from the Hub to learn the
// resource's scope/slug; over a co-located loopback connection this is a cheap
// DB read.
func (s *Server) resolveLocalResource(ctx context.Context, kind storage.ResourceKind, ref string, conn *HubConnection) (string, error) {
	resolver, ok := conn.LocalStorage.(localObjectResolver)
	if !ok || conn.HubClient == nil || ref == "" {
		return "", nil
	}

	objectPath, err := s.resourceObjectPath(ctx, kind, ref, conn)
	if err != nil {
		return "", err
	}
	if objectPath == "" {
		return "", nil
	}

	dir := resolver.ObjectFSPath(objectPath)
	info, statErr := os.Stat(dir)
	if statErr != nil || !info.IsDir() {
		// Backend doesn't have the files on disk; let the caller hydrate.
		return "", nil
	}
	return dir, nil
}

// resourceObjectPath fetches resource metadata over the hub connection and
// returns its storage object path, falling back to the kind-keyed scope layout
// when the record carries no explicit StoragePath.
func (s *Server) resourceObjectPath(ctx context.Context, kind storage.ResourceKind, ref string, conn *HubConnection) (string, error) {
	switch kind {
	case storage.ResourceKindHarnessConfig:
		hc, err := conn.HubClient.HarnessConfigs().Get(ctx, ref)
		if err != nil {
			return "", wrapResourceMetaErr(err, "harness-config")
		}
		if hc.StoragePath != "" {
			return hc.StoragePath, nil
		}
		return storage.ResourceStoragePath("", kind, hc.Scope, hc.ScopeID, hc.Slug), nil
	default:
		tmpl, err := conn.HubClient.Templates().Get(ctx, ref)
		if err != nil {
			return "", wrapResourceMetaErr(err, "template")
		}
		if tmpl.StoragePath != "" {
			return tmpl.StoragePath, nil
		}
		scopeID := tmpl.ScopeID
		if scopeID == "" {
			scopeID = tmpl.ProjectID
		}
		return storage.ResourceStoragePath("", kind, tmpl.Scope, scopeID, tmpl.Slug), nil
	}
}

// wrapResourceMetaErr normalizes a hub metadata-fetch error, preserving the
// HubConnectivityError signal used by the provision path.
func wrapResourceMetaErr(err error, label string) error {
	if templatecache.IsHubConnectivityError(err) {
		return &templatecache.HubConnectivityError{Cause: err}
	}
	return fmt.Errorf("failed to get %s metadata: %w", label, err)
}

func (s *Server) handleAgentByID(w http.ResponseWriter, r *http.Request) {
	id, action := extractAction(r, "/api/v1/agents")

	if id == "" {
		NotFound(w, "Agent")
		return
	}
	// The ID is a single path segment (the agent's slug) that reaches
	// filesystem, container-name, and git-branch identity downstream, for
	// every action this handler dispatches to. Reject anything else here,
	// once, rather than at each individual action.
	//
	// Exception: a bare DELETE (no action sub-path) is exempted from this
	// gate. deleteAgent performs its own validation, gating only deletes
	// that actually touch files (deleteFiles or a soft delete); a
	// container-only removal (the default) never joins id onto a path, so
	// it must stay possible even for an existing agent recorded under a bad
	// id, and deleteAgent's own gate still applies whenever a file operation
	// is requested.
	isBareDelete := action == "" && r.Method == http.MethodDelete
	if !isBareDelete && !isSingleCleanPathElement(id) {
		BadRequest(w, "invalid agent id")
		return
	}

	// Extract projectId from query params for project-scoped agent resolution.
	// This prevents cross-project agent collision when two agents with the same
	// name exist in different projects on the same broker.
	projectID := r.URL.Query().Get("projectId")

	// Handle WebSocket attach for PTY
	if action == "attach" && isPTYWebSocketUpgrade(r) {
		s.handleAgentAttach(w, r)
		return
	}

	// Handle portable move-bundle endpoints (precheck, export, import).
	// Reached over both direct HTTP and the control channel under the broker's
	// HMAC auth middleware.
	if subaction, ok := strings.CutPrefix(action, "move-bundle/"); ok {
		s.handleMoveBundle(w, r, id, projectID, subaction)
		return
	}

	// Handle internal MCP client auth endpoints (ptone/scion#10066).
	if subaction, ok := strings.CutPrefix(action, "mcp-auth/"); ok {
		s.handleMCPAuth(w, r, id, projectID, subaction)
		return
	}

	// A delete the hub fenced with a deadline is refused once that deadline
	// has passed, before anything below (the recorded-runtime check
	// included) can act on it (ptone/scion#2906).
	var fence deleteFence
	if isBareDelete {
		var err error
		fence, err = parseDeleteNotAfter(r.URL.Query())
		if err != nil {
			ValidationError(w, err.Error(), nil)
			return
		}
		if s.refuseStaleDelete(w, fence, "arrival", id, projectID, r.URL.Query().Get("runId")) {
			return
		}
	}

	// Every request below except start acts on an existing agent: target the
	// runtime that holds it, checking the runtime type the hub recorded for
	// it first, and answer 503 only when no runtime lists the agent and this
	// broker has no manager for the recorded type (see applyRecordedRuntime).
	// Keys applies the same check itself, after reading its body, so it can
	// answer in its own result shape.
	if isExistingAgentRequest(action) {
		// Resolve the runtime the agent's own saved profile selects first,
		// so it is registered (also after a broker restart) and is the
		// only runtime the operation queries (see ensureAgentOwnRuntime).
		// Restart and delete fall back to the other runtimes when the
		// agent's own runtime does not list it.
		r = r.WithContext(s.ensureAgentOwnRuntime(r.Context(), id, projectID, r.URL.Query().Get("projectPath")))
		ctx, recorded, err := s.applyRecordedRuntime(r, id, projectID)
		if err != nil {
			writeRuntimeNotRegistered(w, recorded)
			return
		}
		r = r.WithContext(ctx)
	}

	// Handle actions
	if action != "" {
		s.handleAgentAction(w, r, id, projectID, action)
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.getAgent(w, r, id, projectID)
	case http.MethodDelete:
		s.deleteAgentFenced(w, r, id, projectID, fence)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
	}
}

func (s *Server) getAgent(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx := r.Context()

	m, err := s.lookupAgentMatch(ctx, id, projectID)
	if m.matched {
		writeJSON(w, http.StatusOK, AgentInfoToResponse(m.entry))
		return
	}
	if errors.Is(err, ErrAgentNotFound) {
		NotFound(w, "Agent")
		return
	}
	if errors.Is(err, ErrAgentListUnavailable) {
		AgentLookupUnavailable(w, err, id, "get", "")
		return
	}
	s.writeRuntimeOpError(w, ctx, "list agents", err, "agent_id", id)
}

// deleteAgent deletes the agent, parsing the delete's deadline itself. For
// callers that bypass handleAgentByID (tests); the route uses
// deleteAgentFenced with the deadline it already parsed and checked.
func (s *Server) deleteAgent(w http.ResponseWriter, r *http.Request, id, projectID string) {
	fence, err := parseDeleteNotAfter(r.URL.Query())
	if err != nil {
		ValidationError(w, err.Error(), nil)
		return
	}
	s.deleteAgentFenced(w, r, id, projectID, fence)
}

// deleteAgentFenced deletes the agent. fence is the delete's deadline,
// already parsed and checked on arrival by handleAgentByID.
func (s *Server) deleteAgentFenced(w http.ResponseWriter, r *http.Request, id, projectID string, fence deleteFence) {
	ctx := r.Context()

	ctx, span := tracer.Start(ctx, "broker.agent.delete")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.agent.id", id),
		attribute.String("scion.project.id", projectID),
	)

	query := r.URL.Query()
	if projectID == "" && s.config.HubEnabled {
		span.SetStatus(codes.Error, "missing projectId")
		ValidationError(w, "projectId is required", nil)
		return
	}
	s.pendingResume.drop(pendingResumeKey(id, projectID))
	defer func() {
		s.releaseAppSnapshotLease(id)
		if agentUUID := query.Get(api.AgentIDQueryParam); agentUUID != "" {
			s.releaseAppSnapshotLease(agentUUID)
		}
	}()

	deleteFiles := query.Get("deleteFiles") == "true"
	removeBranch := query.Get("removeBranch") == "true"
	softDelete := query.Get("softDelete") == "true"
	forceDelete := query.Get(api.ForceDeleteQueryParam) == "true"
	captureHold := query.Get(api.CaptureHoldQueryParam) == "true"
	// localOnly removes only this broker's own state for the agent (its
	// container, broker-local agent directory and home): never the agent's
	// files on the shared NFS export and never its branch. The hub sends it
	// to the source broker after moving the agent to another broker on the
	// same export, where the workspace now lives on (design ptone/scion#2727
	// §3.5). Only brokers advertising the AgentMove capability honour it.
	//
	// localOnly still runs the manager's normal file deletion below
	// (DeleteTarget: the broker-local agent directory and home, and any
	// worktree under the broker's project directory). That is safe only
	// because a hub-native project's directory on the broker is
	// broker-local (~/.scion/projects/<slug>), never on the export, and
	// linked projects cannot move. Keep it so: localOnly must never reach a
	// path under the NFS export (TestDeleteAgent_LocalOnlyNeverTouchesExport).
	localOnly := query.Get("localOnly") == "true"
	if localOnly {
		removeBranch = false
	}
	// moveReincarnationID marks a forced move's rollback delete: it removes
	// nothing unless every agent directory that exists carries that move's
	// marker (see the check after the target is resolved).
	moveReincarnationID := query.Get(api.MoveReincarnationIDQueryParam)
	if moveReincarnationID != "" && (!deleteFiles || localOnly || softDelete || removeBranch || projectID == "" ||
		query.Get(api.PurgeRetainedQueryParam) == "true") {
		span.SetStatus(codes.Error, "invalid forced move rollback delete")
		ValidationError(w, "moveReincarnationId needs deleteFiles and projectId, without localOnly, softDelete, removeBranch or purgeRetained", nil)
		return
	}
	// purgeRetained removes the retained files of a soft-deleted agent once
	// the soft-delete retention window has passed (ptone/scion#4744). It is
	// a files delete, never a soft one, and it removes nothing unless the
	// files are still those of a soft-deleted agent (see
	// retainedPurgeRefusal below).
	purgeRetained := query.Get(api.PurgeRetainedQueryParam) == "true"
	if purgeRetained {
		if localOnly {
			span.SetStatus(codes.Error, "purgeRetained with localOnly")
			ValidationError(w, "purgeRetained cannot be combined with localOnly", nil)
			return
		}
		// The purge registers against starts under the agent's project
		// key (retainedPurges, the start tracker and the launch registry
		// are all keyed by project ID and slug), so a purge with no
		// project scope could miss a start of the same agent scoped to
		// its project.
		if projectID == "" {
			span.SetStatus(codes.Error, "purgeRetained without projectId")
			ValidationError(w, "purgeRetained requires projectId", nil)
			return
		}
		deleteFiles = true
		softDelete = false
	}

	// Resolve the exact entry to delete, scoped to the requested project,
	// across the default and every auxiliary runtime (ptone/scion#1819).
	// Everything below acts on this entry only: the runtime operation uses
	// its container ID and the file deletion uses its project path. Nothing
	// re-resolves by bare slug, so a same-slug agent in another project can
	// never be touched, whatever the runtime.
	// projectPath is an optional hint from the hub (the provider's LocalPath
	// for a linked project); resolveDeleteTarget verifies it belongs to
	// projectID before using it.
	// The project path is needed both to delete files and to mark
	// agent-info.json deleted on a soft delete.
	// runId, when the hub sends it, names the run the delete is for
	// (ptone/scion#2550): resolveDeleteTarget then never targets an entry
	// labelled with a different run, so a stale delete cannot remove an
	// agent recreated under the same name.
	runID := query.Get("runId")
	span.SetAttributes(attribute.String("scion.agent.run_id", runID))
	// agentId, when the hub sends it, is the hub's ID of the agent being
	// deleted. It is compared against the agent ID an in-flight launch on
	// this broker was registered with, so a late delete for an old agent
	// leaves alone the start of a newer agent of the same name
	// (ptone/scion#2632), and against the runtime entry's agent_id label
	// (deleteSharerKey). It is also the key the agent's worktree and sharer
	// registry entry were provisioned under, so the file cleanup finds
	// them (ptone/scion#3405). Without it, the cancel matches by name as
	// before.
	hubAgentID := query.Get(api.AgentIDQueryParam)
	if runID != "" && scionrt.ValidateRunID(runID) != nil {
		// A run ID is a label value on the runtime entry; anything else
		// is a malformed request, not a runtime failure to retry.
		span.SetStatus(codes.Error, "invalid runId")
		ValidationError(w, "invalid runId", nil)
		return
	}
	if hubAgentID != "" && !isSingleCleanPathElement(hubAgentID) {
		// The ID names a directory under the shared base's worktrees
		// directory, as at provisioning, which accepts no other form.
		span.SetStatus(codes.Error, "invalid agentId")
		ValidationError(w, "invalid agentId", nil)
		return
	}

	// fence (notAfter, ptone/scion#2906) was checked on arrival by
	// handleAgentByID; it is checked again below once the target is
	// resolved.

	// Cancel any in-flight start of this agent on this broker first, before
	// resolving the delete target: a start still blocked in provisioning
	// (for example, skill resolution) may have no container or listable
	// entry yet, so resolution can 404 before reaching the CancelLocalFor
	// below, leaving the start to run on and fail long after the agent is
	// gone. A key that matches no in-flight start is a harmless no-op. A
	// delete naming a run leaves a start of a different run alone
	// (ptone/scion#2550). A purge of retained files cancels nothing: it
	// refuses while any start of the agent is in flight (see
	// retainedPurgeRefusal), since that start may be of a restored agent.
	if !purgeRetained {
		s.cancelLocalLaunchForRun(launchKey{ProjectID: projectID, Slug: id}, hubAgentID, runID)
		if reg := s.moveBundleJobs.Load(); reg != nil {
			if err := reg.cancelAndWaitForAgent(ctx, projectID, id); err != nil {
				s.agentLifecycleLog.Warn("Agent delete: timed out waiting for in-flight move-bundle job to stop",
					"agent_id", id, "project_id", projectID, "error", err)
			}
		}
	}

	s.agentLifecycleLog.Debug("Agent delete: resolving target",
		"agent_id", id, "project_id", projectID, "run_id", runID)
	target, err := s.resolveDeleteTarget(ctx, id, projectID, runID, query.Get("projectPath"), deleteFiles || softDelete)
	// Resolution can be slow (it lists every runtime), so check the deadline
	// again before the first side effect after it: the leftover cleanup of
	// a not-found, the launch cancel, the soft-delete marking and
	// DeleteTarget. Only a small marker-file read (agentFilesRunOwner) and
	// in-memory launch-registry checks (deleteInFlightRunID) run between here
	// and DeleteTarget.
	if s.refuseStaleDelete(w, fence, "resolved", id, projectID, runID) {
		span.SetStatus(codes.Error, "stale delete dispatch")
		return
	}
	if err != nil {
		span.SetStatus(codes.Error, err.Error())
		if errors.Is(err, errDeleteTargetRunMismatch) {
			// Only entries of a different run hold this name: the run the
			// hub meant is already gone. Touch nothing -- not even leftover
			// per-agent objects, which belong to the live run -- and answer
			// the run-mismatch 404 naming the run that holds the name, so
			// the hub does not finalize a row whose agent still runs here
			// (ptone/scion#3080). With no current run known, the hub
			// treats it as an idempotent success, as any delete 404.
			var mm *deleteRunMismatchError
			current := ""
			if errors.As(err, &mm) {
				current = mm.current
			}
			s.agentLifecycleLog.Info("Agent delete: no entry for the requested run; leaving the other run untouched",
				"agent_id", id, "project_id", projectID, "run_id", runID, "current_run_id", current)
			RunMismatch(w, runID, current)
			return
		}
		if errors.Is(err, errDeleteTargetNotFound) {
			// No container and no files, but per-agent runtime objects
			// may remain when the container was removed outside scion.
			// Beyond that, no side effects: the hub's broker clients
			// treat a 404 on delete as an idempotent success. A start
			// of another run in flight here may be creating such objects
			// under this name right now (ptone/scion#2675): leave them.
			// Launch keys use the request's slug; also check the
			// slugified id, the name cleanupLeftoverAgentResources acts on.
			// That start's run holds the name: report it as the current
			// run (ptone/scion#3080), as a run-scoped stop does.
			if current := s.deleteInFlightRunID(runID,
				launchKey{ProjectID: projectID, Slug: id},
				launchKey{ProjectID: projectID, Slug: api.Slugify(id)}); current != "" {
				s.agentLifecycleLog.Info("Agent delete: no matching agent in project; a start of another run is in flight, leaving per-agent objects untouched",
					"agent_id", id, "project_id", projectID, "run_id", runID, "current_run_id", current)
				RunMismatch(w, runID, current)
				return
			}
			if cleanErr := s.cleanupLeftoverAgentResources(ctx, id, projectID, runID); cleanErr != nil {
				s.writeRuntimeOpError(w, ctx, "delete agent", cleanErr, "agent_id", id, "project_id", projectID)
				return
			}
			// A flat instance's earlier delete of this agent may still be
			// waiting for its objects to be confirmed gone: retry that. A
			// whole-agent delete also retires a record whose every run
			// already ended (a failed create the Hub is rolling back), so
			// its slug is not left reserved.
			s.finishPendingOwnedDelete(ctx, projectID, api.Slugify(id), (deleteFiles && !softDelete) || localOnly)
			s.clearSwitchedRuntimeManagers(projectID, id)
			s.agentLifecycleLog.Info("Agent delete: no matching agent in project",
				"agent_id", id, "project_id", projectID)
			NotFound(w, "Agent")
			return
		}
		if errors.Is(err, errDeleteTargetUnknown) {
			s.writeRuntimeOpError(w, ctx, "delete agent", err, "agent_id", id, "project_id", projectID)
			return
		}
		if errors.Is(err, errAgentIdentityUnknown) {
			logArgs := []any{"agent_id", id, "project_id", projectID, "error", err}
			var idErr *agentIdentityUnknownError
			if errors.As(err, &idErr) {
				// The prober-supplied, runtime-specific scope is logged
				// here only; AgentIdentityUnknown's HTTP body never names it.
				logArgs = append(logArgs, logKeyRuntimeScope, idErr.Scope, "recordless_actors", idErr.Names)
			}
			s.agentLifecycleLog.Warn("Agent delete: agent identity unknown after a runtime process restart", logArgs...)
			AgentIdentityUnknown(w, err.Error())
			return
		}
		Conflict(w, "Failed to delete agent: "+err.Error())
		return
	}
	projectPath := target.projectPath
	agentProjectID := target.projectID

	// The runtime entry must be the agent the hub is deleting: an entry
	// labelled with another agent's ID is a different agent that holds the
	// name, so nothing is deleted. Checked before any side effect.
	sharerKey, idMismatch := deleteSharerKey(hubAgentID, target.agentID, target.name)
	if hubAgentID == "" && target.agentID != "" && !isSingleCleanPathElement(target.agentID) {
		s.agentLifecycleLog.Warn("Agent delete: the runtime entry's agent_id label is not a valid path element; looking up the agent's worktree by name",
			"agent_id", id, "project_id", agentProjectID, "container_id", target.containerID)
	}
	if idMismatch {
		span.SetStatus(codes.Error, "agent ID mismatch")
		s.agentLifecycleLog.Warn("Agent delete: the runtime entry belongs to another agent; nothing deleted",
			"agent_id", id, "project_id", agentProjectID, "hub_agent_id", hubAgentID,
			"entry_agent_id", target.agentID, "container_id", target.containerID)
		Conflict(w, "Agent delete: the runtime entry with this name belongs to another agent; nothing was deleted")
		return
	}

	// A delete that touches the agent's files (or its delete marks, or its
	// ownership record's slug) holds the process-wide workspace lock on
	// them from the file-ownership checks below through the last cleanup,
	// so another Runtime Broker instance (or another request) never
	// provisions or removes the same paths meanwhile.
	if projectPath != "" && (deleteFiles || softDelete || localOnly) {
		unlock, lockErr := s.lockAgentFiles(ctx, projectPath, target.name)
		if lockErr != nil {
			span.SetStatus(codes.Error, lockErr.Error())
			s.writeRuntimeOpError(w, ctx, "delete agent", lockErr, "agent_id", id, "project_id", projectID)
			return
		}
		defer unlock()
	}

	// A flat instance deletes only what it owns: a file-only agent needs
	// its ownership record (ptone/scion#3274). The record or run the delete
	// acts on is moved to deleting further below, once it is known whether
	// the files are another run's.
	ownedProject := agentProjectID
	if ownedProject == "" {
		ownedProject = projectID
	}
	if ownErr := s.checkOwnedDelete(ownedProject, target.name, target.containerID != ""); ownErr != nil {
		span.SetStatus(codes.Error, ownErr.Error())
		s.agentLifecycleLog.Info("Agent delete: not owned by this Runtime Broker instance; nothing deleted",
			"agent_id", id, "project_id", ownedProject, "error", ownErr)
		NotFound(w, "Agent")
		return
	}

	// deleteHubProjectID is the Hub project ID the delete resolves the
	// agent's hub-project state directory with; the forced move's rollback
	// check below uses the same one.
	deleteHubProjectID := projectID

	// Capture any recorded NFS home subPath root before DeleteTarget removes
	// the agent's local state directory (including home-storage.json). Only
	// needed for move rollback deletes, which are the only deletes that remove
	// broker-side NFS home leaves.
	var moveHomeSubPathRoot string
	if moveReincarnationID != "" && projectPath != "" {
		moveHomeSubPathRoot = agent.ReadHomeStorageSubPathRoot(ctx, projectPath, deleteHubProjectID, target.name)
	}

	// A forced move's rollback delete removes nothing unless every agent
	// directory it would remove that exists carries that move's marker,
	// checked under the files lock taken above. Anything else was not
	// created by the move: 409, with a fixed message (the paths are
	// logged here only). The check looks up the agent's worktree and sharer
	// registry entry by the same sharer key the delete below uses, so a
	// worktree provisioned under the hub agent ID is seen too.
	if moveReincarnationID != "" {
		checker, ok := target.mgr.(moveMarkerChecker)
		var paths []string
		chkErr := errors.New("this broker cannot check move markers")
		if ok && projectPath != "" {
			checkCtx := agent.WithDeleteHomeSubPathRoot(agent.WithDeleteHubAgentID(ctx, hubAgentID), moveHomeSubPathRoot)
			paths, chkErr = checker.CheckMoveMarkers(checkCtx, projectPath, agentProjectID, deleteHubProjectID, target.name, sharerKey, moveReincarnationID)
		} else if ok {
			chkErr = errors.New("no project path to check the move markers in")
		}
		if chkErr != nil {
			s.agentLifecycleLog.Warn("Agent delete: refusing a forced move's rollback delete of files the move did not create",
				"agent_id", id, "project_id", agentProjectID, "paths", paths, "error", chkErr)
			span.SetStatus(codes.Error, "move marker mismatch")
			writeError(w, http.StatusConflict, api.BrokerErrCodeMoveMarkerMismatch,
				"Failed to delete agent: its files on this broker were not created by this move; nothing was removed", nil)
			return
		}
	}

	// Wake any local launch waiting on this agent (design §3.8.1): purely a
	// local optimisation (the Hub's answer to the launch's next report is
	// what actually ends it), so a key that doesn't match an in-flight
	// launch is a harmless no-op. Not redundant with the early cancel: this
	// key carries the resolved entry's project, which the early one lacks
	// when the delete names no projectId. Run-aware for the same reason.
	// Never for a purge of retained files (see the early cancel above).
	if !purgeRetained {
		s.cancelLocalLaunchForRun(launchKey{ProjectID: agentProjectID, Slug: target.name}, hubAgentID, runID)
	}

	filesToDelete := deleteFiles
	if deleteFiles && projectPath == "" && projectID != "" {
		// The matched entry has no project path and none could be resolved
		// for this project. Do not let DeleteAgentFiles fall back to the
		// broker's CWD project, which may belong to someone else.
		s.agentLifecycleLog.Warn("Agent delete: no project path for matched agent; skipping file cleanup",
			"agent_id", id, "project_id", projectID)
		filesToDelete = false
	}

	// Agent files, worktree and leftover per-agent objects are addressed by
	// name only, so a delete naming a run must not remove those of another
	// run that reuses the name (ptone/scion#2675): the run recorded in the
	// host state file (ptone/scion#4771), or a start of another run still
	// in flight on this broker (which may not have recorded its run on disk
	// yet). An owner that cannot be determined (no trusted root, an
	// unreadable or invalid record) keeps the files too. Without a run ID,
	// or with no run recorded (legacy files), nothing changes. With no
	// project path for a project-scoped delete no file is touched (see
	// filesToDelete above), so there is nothing to check.
	var filesOwnerRun, inFlightRun string
	var filesOwnerErr error
	if runID != "" && isSingleCleanPathElement(target.name) {
		if projectPath != "" || projectID == "" {
			hubProjectID := projectID
			if hubProjectID == "" {
				hubProjectID = agentProjectID
			}
			filesOwnerRun, filesOwnerErr = agentFilesRunOwner(agent.RunOwnerTarget{
				ProjectPath:  projectPath,
				AgentName:    target.name,
				HubProjectID: hubProjectID,
			}, runID)
		}
		inFlightRun = s.deleteInFlightRunID(runID,
			launchKey{ProjectID: projectID, Slug: id},
			launchKey{ProjectID: agentProjectID, Slug: target.name})
	}
	otherRunInFlight := inFlightRun != ""
	filesOwnerUnknown := filesOwnerErr != nil
	if filesOwnerUnknown {
		s.agentLifecycleLog.Warn("Agent delete: the owner of the agent's files is unknown; keeping them",
			"agent_id", id, "project_id", agentProjectID, "run_id", runID, "error", filesOwnerErr)
	}
	filesOfOtherRun := filesOwnerRun != "" || filesOwnerUnknown || otherRunInFlight
	if filesOfOtherRun {
		if target.containerID == "" {
			// Files only: they are the other run's, and so is anything
			// left beside them. The run the hub meant is gone; touch
			// nothing and answer the run-mismatch 404, as for
			// errDeleteTargetRunMismatch. Only a start of the other run
			// in flight here is reported as the current run
			// (ptone/scion#3080); files alone are not a running agent,
			// as in currentRunID, so the hub may still finalize.
			s.agentLifecycleLog.Info("Agent delete: the agent's files belong to another run; leaving them untouched",
				"agent_id", id, "project_id", agentProjectID, "run_id", runID,
				"files_run_id", filesOwnerRun, "files_owner_unknown", filesOwnerUnknown, "other_run_in_flight", otherRunInFlight, "current_run_id", inFlightRun)
			RunMismatch(w, runID, inFlightRun)
			return
		}
		// Remove the requested run's entry, but not the other run's files.
		s.agentLifecycleLog.Info("Agent delete: the agent's files belong to another run; deleting the runtime entry only",
			"agent_id", id, "project_id", agentProjectID, "run_id", runID,
			"files_run_id", filesOwnerRun, "files_owner_unknown", filesOwnerUnknown, "other_run_in_flight", otherRunInFlight,
			"container_id", target.containerID)
		filesToDelete = false
	}

	// target.name is joined onto a project directory as a single path
	// segment by every file operation below -- the soft-delete
	// agent-info.json update and DeleteTarget's eventual filesystem cleanup
	// -- so before either one runs it must be exactly that, and the
	// resolved directory must still be contained under this project's
	// agents root. A delete that touches no files at all (deleteFiles=false
	// and not a soft-delete, the default) never joins target.name onto
	// anything, so it is intentionally left ungated here: rejecting it too
	// would make a legacy agent with a bad name impossible to remove by
	// container ID alone, when nothing about that request ever touches the
	// filesystem.
	if (softDelete && projectPath != "") || filesToDelete {
		if !isSingleCleanPathElement(target.name) {
			span.SetStatus(codes.Error, "invalid agent name")
			ValidationError(w, "agent id must be a single path element", nil)
			return
		}
		if projectPath != "" {
			if projectDir, dirErr := config.GetResolvedProjectDir(projectPath); dirErr == nil {
				if _, containErr := agent.CheckAgentDirContained(projectDir, target.name, false); containErr != nil {
					span.SetStatus(codes.Error, containErr.Error())
					ValidationError(w, "agent id resolves outside the project's agent directory", nil)
					return
				}
			}
		}
	}

	// A purge of retained files removes them only while they are still the
	// retained files of a soft-deleted agent: no runtime entry holds the
	// agent, no start, restart or create of it is in flight here (of any
	// run or agent ID: a start still provisioning has no runtime entry yet
	// and has not rewritten agent-info.json), its agent-info.json carries
	// the soft-delete mark and none of its directories is a symlink.
	//
	// No start path takes the agent-files lock held here, so the purge
	// registers with retainedPurges first, under both keys, until it
	// returns: a start, restart or create of the agent entered after that
	// is refused with a retryable 409 (retained_purge_in_progress). One
	// entered before it is seen here: beginPurge fails while such a
	// handler runs, and the start tracker and launch registry, which hold
	// those starts and any async launch a create handed over, are checked
	// after it.
	if purgeRetained {
		purgeKeys := []launchKey{{ProjectID: projectID, Slug: id}, {ProjectID: agentProjectID, Slug: target.name}}
		releasePurge, registered := s.retainedPurges.beginPurge(purgeKeys...)
		defer releasePurge()
		inFlight := !registered
		for _, k := range purgeKeys {
			inFlight = inFlight || s.launchRegistry.anyInFlight(k) || s.startsInFlight.anyFor(k)
		}
		if reason := retainedPurgeRefusal(target, projectPath, inFlight); reason != "" {
			span.SetStatus(codes.Error, "retained files refused")
			s.agentLifecycleLog.Info("Agent retained files purge refused; nothing removed",
				"agent_id", id, "project_id", agentProjectID, "run_id", runID,
				"container_id", target.containerID, "reason", reason)
			RetainedFilesRefused(w, reason)
			return
		}
	}

	// Tokenomics P6.1/P6.2 pre_delete harvest: runs before ownership
	// transitions and file removal whenever files will be deleted (including
	// purgeRetained) and at soft-delete time — skipped for localOnly deletes
	// (where a moved agent's shared NFS home is now owned by another broker).
	//
	// Bounded by the delete's notAfter fence (if set), and the fence is
	// rechecked immediately after harvest before beginOwnedDelete/DeleteTarget
	// so a slow harvest never pushes file deletion past the Hub's deadline.
	//
	// When captureHold=true and the delete will actually remove agent files
	// (hard delete, soft delete with retain_files=false, NFS home delete, or
	// purgeRetained; never soft delete with retained files or localOnly), a
	// harvest leaving pending capture or failing to run refuses with
	// 409 capture_pending while leaving the container stopped and all files
	// intact (P6.2 H2/R1).
	willRemoveFiles := filesToDelete || (deleteFiles && projectPath == "" && deleteHubProjectID != "")
	if (willRemoveFiles || softDelete) && !filesOfOtherRun && !localOnly {
		rep, harvestStopFailed := s.runPreDeleteHarvestWithStopStatus(ctx, r, fence, target, hubAgentID, deleteHubProjectID, runID, projectPath)
		if s.refuseStaleDelete(w, fence, "harvested", id, projectID, runID) {
			return
		}
		retainFiles := softDelete && !deleteFiles
		if captureHold && api.DeleteRemovesAgentFiles(willRemoveFiles, softDelete, retainFiles, purgeRetained, localOnly) && shouldHoldPreDelete(rep) {
			span.SetStatus(codes.Error, "capture pending custody hold")
			if rep == nil {
				// H2 ("the container stays stopped"): runPreDeleteHarvest
				// returned nil before reaching StopTarget (fence budget <= 0
				// or no harvest engine/hub client resolvable). Perform a
				// bounded stop before refusing so the container does not keep
				// running while held; report stop failure in 409 details so
				// the Hub does not falsely record phase=stopped (P6.2 O2).
				stopFailed := false
				if target.containerID != "" && target.mgr != nil {
					stopTimeout := 5 * time.Second
					skipStop := false
					if fence.set {
						remaining := fence.notAfter.Sub(s.deleteNow())
						if remaining <= 0 {
							skipStop = true
							stopFailed = true
							s.agentLifecycleLog.Warn("Agent delete held (harvest_not_run): skipped container stop because notAfter fence already elapsed",
								"agent_id", id, "project_id", agentProjectID, "run_id", runID)
						} else if remaining < stopTimeout {
							stopTimeout = remaining
						}
					}
					if !skipStop {
						stopCtx, stopCancel := context.WithTimeout(ctx, stopTimeout)
						stopErr := target.mgr.StopTarget(stopCtx, deleteRunRef(target, runID))
						stopCancel()
						if stopErr != nil {
							stopFailed = true
							s.agentLifecycleLog.Warn("Agent delete held (harvest_not_run): failed to stop container before 409",
								"agent_id", id, "project_id", agentProjectID, "run_id", runID, "error", stopErr)
						}
					}
				}
				s.agentLifecycleLog.Info("Agent delete held: pre_delete harvest did not run under captureHold; files kept intact",
					"agent_id", id, "project_id", agentProjectID, "run_id", runID,
					"error_code", errCodeHarvestNotRun, "container_stop_failed", stopFailed)
				CapturePendingWithStopStatus(w, 0, nil, 0, errCodeHarvestNotRun, stopFailed)
				return
			}
			s.agentLifecycleLog.Info("Agent delete held: pre_delete harvest left capture pending; files kept intact",
				"agent_id", id, "project_id", agentProjectID, "run_id", runID,
				"outcome", rep.Outcome, "trajectory", rep.Trajectory, "usage", rep.Usage,
				"pending_bytes", rep.PendingBytes, "usage_events_pending", rep.UsageEventsPending,
				"error_code", rep.ErrorCode, "container_stop_failed", harvestStopFailed)
			CapturePendingWithStopStatus(w, rep.PendingBytes, rep.OldestPendingAt, rep.UsageEventsPending, rep.ErrorCode, harvestStopFailed)
			return
		}
	}

	// Move what this delete acts on to deleting before anything is removed:
	// a delete fenced to a run never transitions the record, another run,
	// or the slug while another run is live, nor when the files are another
	// run's (ptone/scion#3274).
	ownedDel, ownErr := s.beginOwnedDelete(ownedProject, target.name, runID, target.containerID != "",
		((deleteFiles && !softDelete) || localOnly) && !filesOfOtherRun)
	if ownErr != nil {
		span.SetStatus(codes.Error, ownErr.Error())
		s.writeRuntimeOpError(w, ctx, "delete agent", ownErr, "agent_id", id, "project_id", projectID)
		return
	}

	s.agentLifecycleLog.Debug("Agent delete: resolved target",
		"agent_id", id, "project_id", agentProjectID, "run_id", runID,
		"container_id", target.containerID, "target_run_id", target.runID)

	// The request's project ID is the Hub project ID the agent was started
	// with (opts.HubProjectID); file deletion resolves the agent's state
	// directory with it, as lookup does. Without one, nothing changes.
	deleteCtx := api.ContextWithHubProjectID(ctx, deleteHubProjectID)
	if forceDelete {
		deleteCtx = api.ContextWithForceDelete(deleteCtx)
	}
	// The entry's image, already in hand, lets a delete-time ownership
	// repair run its helper without DeleteTarget listing the runtime again.
	deleteCtx = api.ContextWithDeleteRuntimeImage(deleteCtx, target.image)
	_, err = target.mgr.DeleteTarget(deleteCtx, target.name, sharerKey, deleteRunRef(target, runID), filesToDelete, projectPath, removeBranch)
	// A soft delete marks agent-info.json deleted only once the runtime
	// entry is gone (ptone/scion#4766): some runtimes do not let the host
	// write files in the container, so the host never writes the file while
	// the container may run. The mark is written only on a positive signal
	// that the runtime entry is gone: no error, or a file-cleanup failure
	// (agent.ErrAgentFilesDelete, returned only after a successful runtime
	// delete). Any other error (the runtime delete failed, found another
	// run, or anything else) writes no mark, and neither do files that are
	// another run's. The agent-files lock taken above (lockAgentFiles) is
	// held from before DeleteTarget through this write, so another delete,
	// or a start's failure cleanup (which takes the same lock), cannot come
	// in between. A start itself does not take that lock.
	runtimeDeleted := err == nil || errors.Is(err, agent.ErrAgentFilesDelete)
	if runtimeDeleted {
		s.dropSwitchedRuntimeManager(projectID, id, target.mgr)
		s.triggerSharedDirsMigrationRetry()
	}
	if runtimeDeleted && softDelete && projectPath != "" && !filesOfOtherRun {
		// Phase and deletedAt are written in one locked update (#4681).
		var deletedAt time.Time
		if deletedAtStr := query.Get("deletedAt"); deletedAtStr != "" {
			if t, perr := time.Parse(time.RFC3339, deletedAtStr); perr == nil {
				deletedAt = t
			}
		}
		// After the runtime delete the mark is advisory: the hub's agent
		// row records the soft delete, and the mark only feeds local
		// display. A failed mark (unparseable agent-info.json, a read-only
		// home, a full disk) may not clear on a retry, so it is logged and
		// does not change the delete response.
		if markErr := markAgentSoftDeleted(target.name, projectPath, deletedAt); markErr != nil {
			s.agentLifecycleLog.Warn("Failed to mark agent as deleted in agent-info.json", "agent_id", id, "error", markErr)
		}
	}
	if errors.Is(err, scionrt.ErrRunMismatch) {
		// The runtime found the name held by another run when it came to
		// delete (the entry was replaced after resolveDeleteTarget listed
		// it) and deleted nothing. Answer as for errDeleteTargetRunMismatch:
		// 404, with no file or leftover-object cleanup, since those now
		// belong to the newer run. No soft-delete mark was written.
		span.SetStatus(codes.Error, err.Error())
		// A delete naming no run answers the plain 404, as before.
		if runID == "" {
			s.agentLifecycleLog.Info("Agent delete: runtime entry belongs to another run; leaving it untouched",
				"agent_id", id, "project_id", projectID, "error", err)
			NotFound(w, "Agent")
			return
		}
		// Re-list and apply the resolution's own selection
		// (selectDeleteCandidates, ptone/scion#3080), so the hub gets the
		// answer the same runtime state gives a fresh delete:
		//   - only entries of other runs hold the name: the run-mismatch
		//     404 naming their run ("" for several runs), as from
		//     resolveDeleteTarget;
		//   - a container this delete may target is listed (a legacy
		//     container with no run label, or one of the requested run)
		//     beside another run's container: a retryable 409. This
		//     delete already did nothing, so the hub rolls back, and its
		//     retry resolves the target afresh and deletes it, as a fresh
		//     delete of this state would;
		//   - nothing listed, only files, a listing with no other run's
		//     container (stale: it contradicts the runtime), or a List
		//     failure: the run-mismatch 404 with no current run, which
		//     the hub treats as any delete 404.
		current, retarget := s.deleteRaceSelection(ctx, target.mgr, id, projectID, runID)
		if retarget {
			s.agentLifecycleLog.Info("Agent delete: runtime entry belongs to another run, and a container this delete may target appeared; nothing deleted, asking the hub to retry",
				"agent_id", id, "project_id", projectID, "run_id", runID, "error", err)
			Conflict(w, "Agent delete: a container this delete may target (such as a legacy container with no run label) appeared during the delete; nothing was deleted; retry the delete")
			return
		}
		s.agentLifecycleLog.Info("Agent delete: runtime entry belongs to another run; leaving it untouched",
			"agent_id", id, "project_id", projectID, "run_id", runID, "current_run_id", current, "error", err)
		RunMismatch(w, runID, current)
		return
	}
	if err != nil {
		// The delete failed. Unless only the file cleanup failed after a
		// successful runtime delete (agent.ErrAgentFilesDelete, for which
		// the soft-delete mark was attempted, since the pod is gone), the
		// entry may still be there and no mark was written; the hub
		// retries or reports the failure.
		if errors.Is(err, agent.ErrAgentFilesDeleteRefused) {
			// The files delete refused a path that is, or resolves into,
			// a project workspace (agent deletion never removes one). The
			// hub gets that reason; the paths stay in the log.
			s.agentLifecycleLog.Error("runtime op failed", "op", "delete agent", "agent_id", id, "project_id", projectID, "error", err)
			span.SetStatus(codes.Error, err.Error())
			RuntimeError(w, agentFilesDeleteRefusedMessage)
			return
		}
		s.writeDeleteOpError(w, ctx, "delete agent", err, "", "agent_id", id, "project_id", projectID)
		return
	}
	if target.containerID == "" {
		// The container was already gone, so DeleteTarget made no runtime
		// call and the runtime never removed the objects it created with
		// the container.
		if cleanErr := s.cleanupLeftoverAgentResources(ctx, target.name, projectID, runID); cleanErr != nil {
			s.writeRuntimeOpError(w, ctx, "delete agent", cleanErr, "agent_id", id, "project_id", projectID)
			return
		}
	}

	// On the NFS workspace, the agent's worktree (worktree-per-agent) or
	// its own workspace (clone-per-agent) lives on the export rather than
	// in the agent's files, so remove it here too. A failure does not fail
	// the delete; what failed is then left in place, and an agent created
	// again with the same name reuses it. The agent's branch is always
	// kept, whatever removeBranch says.
	if filesToDelete && !localOnly && agentProjectID != "" {
		if remover, ok := target.mgr.(nfsAgentFilesRemover); ok {
			// Each removal is audited with what it did: deleted, absent
			// (nothing was there) or failed. A workspace moved aside is
			// purged in the background, which audits its own result.
			rmCtx := agent.WithStorageAuditLogger(ctx, s.agentLifecycleLog)
			if moveReincarnationID != "" {
				rmCtx = agent.WithDeleteMoveReincarnationID(
					agent.WithDeleteHomeSubPathRoot(
						agent.WithDeleteHubAgentID(rmCtx, hubAgentID),
						moveHomeSubPathRoot,
					),
					moveReincarnationID,
				)
			}
			ds, rmErr := remover.RemoveNFSAgentFiles(rmCtx, projectPath, agentProjectID, target.name)
			if rmErr != nil {
				s.agentLifecycleLog.Warn("Agent delete: could not remove the agent's files on the NFS workspace; left in place",
					"agent_id", id, "project_id", agentProjectID, "error", rmErr)
			}
			for _, d := range ds {
				projectfs.Audit(ctx, s.agentLifecycleLog, projectfs.DeleterBroker, agentProjectID, target.name, d)
			}
		}
	}

	if ownedDel != nil {
		// The runtime delete succeeded; the files were removed, or there
		// were none this broker could find (no project path).
		ownedDel.filesRemoved = filesToDelete || projectPath == ""
	}
	s.finishOwnedDelete(ctx, target.mgr, ownedDel)

	switch {
	case purgeRetained:
		s.agentLifecycleLog.Info("Agent retained files removed after the soft-delete retention window",
			"agent_id", id, "project_id", agentProjectID, "run_id", runID,
			"remove_branch", removeBranch)
	case softDelete:
		s.agentLifecycleLog.Info("Agent soft-deleted",
			"agent_id", id, "project_id", agentProjectID, "run_id", runID,
			"delete_files", deleteFiles, "remove_branch", removeBranch)
	default:
		s.agentLifecycleLog.Info("Agent deleted",
			"agent_id", id, "project_id", agentProjectID, "run_id", runID,
			"delete_files", deleteFiles, "remove_branch", removeBranch)
	}

	s.unverifiedMountTracker().ClearMatching(id, agentProjectID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAgentAction(w http.ResponseWriter, r *http.Request, id, projectID, action string) {
	method, ok := api.RuntimeBrokerAgentActionMethod(action)
	if !ok {
		NotFound(w, "Action")
		return
	}
	if r.Method != method {
		MethodNotAllowed(w, method)
		return
	}

	switch action {
	case api.AgentActionStart:
		s.startAgent(w, r, id, projectID)
	case api.AgentActionStop:
		s.stopAgent(w, r, id, projectID)
	case api.AgentActionSuspend:
		s.suspendAgent(w, r, id, projectID)
	case api.AgentActionSnapshotTag:
		s.snapshotTagAgent(w, r, id, projectID)
	case api.AgentActionRevert:
		s.revertAgent(w, r, id, projectID)
	case api.AgentActionRestart:
		s.restartAgent(w, r, id, projectID)
	case api.AgentActionMessage:
		s.sendMessage(w, r, id, projectID)
	case api.AgentActionInterrupt:
		s.interruptAgent(w, r, id, projectID)
	case api.AgentActionKeys:
		s.sendKeys(w, r, id, projectID)
	case api.AgentActionAppReference:
		s.deliverAppReference(w, r, id, projectID)
	case api.AgentActionExec:
		s.execCommand(w, r, id, projectID)
	case api.AgentActionResetAuth:
		s.resetAuth(w, r, id, projectID)
	case api.AgentActionAcknowledgeMounts:
		s.acknowledgeAgentMounts(w, r, id, projectID)
	case api.AgentActionLogs:
		s.getLogs(w, r, id, projectID)
	case api.AgentActionStats:
		s.getStats(w, r, id, projectID)
	case api.AgentActionHasPrompt:
		s.checkAgentPrompt(w, r, id, projectID)
	}
}

func (s *Server) startAgent(w http.ResponseWriter, r *http.Request, id, projectID string) {
	// Refused while the broker drains for shutdown, before the start is
	// tracked or registered (design wave 3 §1 C-e).
	if s.refuseIfDraining(w, "start", id) {
		return
	}
	// Refused while the broker has no usable project storage settings,
	// before any tracker, registration or file work.
	if s.refuseIfStorageInvalid(w, "start", id) {
		return
	}
	// Refused while a move-bundle job (export or import) is running for this
	// agent, before tracking or launching a container concurrently with
	// tar/upload or extraction (ptone/scion#10733).
	if s.refuseIfMoveBundleJobRunning(w, "start", id, projectID) {
		return
	}
	// Refused while the agent's running container is held unverified due to a
	// missing host bind mount source (ptone/scion#7171).
	if s.refuseIfMountsUnverified(w, "start", id, projectID) {
		return
	}
	// An async start's launch deadline is measured from here (design
	// §3.8.2 step 4), as a create's is from its receipt.
	startReceivedAt := time.Now()
	// Tracked until Manager.Start and Run's deferred cleanup have returned.
	// The run comes from the runId query parameter when the hub sends it,
	// so the start carries its run from the moment it is tracked
	// (ptone/scion#2550); see trackedStartRunID for the body's runId.
	queryRunID := r.URL.Query().Get("runId")
	ctx, finishTracked := s.startsInFlight.beginRun(r.Context(), launchKey{ProjectID: projectID, Slug: id}, queryRunID)
	defer finishTracked()
	// Refused while a purge of the agent's retained files runs here
	// (ptone/scion#4744); registered until this handler returns.
	releaseProvision, provisionOK := s.retainedPurges.beginProvision(launchKey{ProjectID: projectID, Slug: id})
	if !provisionOK {
		s.agentLifecycleLog.Info("Agent start refused: a removal of the agent's retained files is in progress",
			"agent_id", id, "project_id", projectID, "run_id", queryRunID)
		RetainedPurgeInProgress(w, "start")
		return
	}
	defer releaseProvision()

	// ProjectID reaches filesystem paths further on (the project-marker
	// block in buildStartContext, and worktree provisioning); an empty
	// value is a normal, valid case, but a non-empty value must be a single
	// path element.
	if projectID != "" && !isSingleCleanPathElement(projectID) {
		BadRequest(w, "invalid projectId")
		return
	}

	ctx, span := tracer.Start(ctx, "broker.agent.start")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.agent.id", id),
		attribute.String("scion.project.id", projectID),
	)

	// id is joined onto a project directory as a single path segment by
	// every file operation below (applyInlineConfigUpdate, ProvisionedProfile,
	// GetSavedPhase, and ultimately GetAgentDir via mgr.Start), so it must be
	// exactly that: reject anything that would join as more than one
	// segment, or as ".." / ".", before any of those joins happens.
	if !isSingleCleanPathElement(id) {
		span.SetStatus(codes.Error, "invalid agent id")
		ValidationError(w, "agent id must be a single path element", nil)
		return
	}

	// Read optional task, projectPath, projectSlug, harnessConfig, and resolvedEnv from request body
	var startReq struct {
		Task               string                 `json:"task"`
		ProjectPath        string                 `json:"projectPath"`
		ProjectSlug        string                 `json:"projectSlug"`
		PreviousProjectIDs []string               `json:"previousProjectIds,omitempty"`
		HarnessConfig      string                 `json:"harnessConfig"`
		HarnessConfigID    string                 `json:"harnessConfigId"`
		HarnessConfigHash  string                 `json:"harnessConfigHash"`
		ResolvedEnv        map[string]string      `json:"resolvedEnv"`
		EnvClassifications map[string]api.EnvKind `json:"envClassifications,omitempty"`
		HubVersion         string                 `json:"hubVersion,omitempty"`
		HubCapabilities    []string               `json:"hubCapabilities,omitempty"`
		ResolvedSecrets    []api.ResolvedSecret   `json:"resolvedSecrets,omitempty"`
		InlineConfig       *api.ScionConfig       `json:"inlineConfig,omitempty"`
		SharedDirs         []api.SharedDir        `json:"sharedDirs,omitempty"`
		// SharedWorkspace must be re-sent on every start: hub-project agents
		// share a single git checkout instead of being given a worktree, and
		// without this flag the broker would create a worktree on restart.
		SharedWorkspace bool `json:"sharedWorkspace,omitempty"`
		// SharedWorkspaceClone is re-sent with SharedWorkspace on every
		// start, like GitClone below (see CreateAgentConfig).
		SharedWorkspaceClone *api.GitCloneConfig `json:"sharedWorkspaceClone,omitempty"`
		// Resume requests harness session continuation (e.g. Claude
		// --continue). The hub is the source of truth and sets this from the
		// agent's stored phase; when unset we fall back to GetSavedPhase below.
		Resume bool `json:"resume,omitempty"`
		// HubEndpoint, UserID, ProvisionCredentials, and PreResolvedSkills
		// carry the same dispatch-time metadata the create path sends, so a
		// re-provision reached via start (e.g. after the broker deletes a
		// stale agent dir) can resolve required skills exactly as create does
		// instead of failing closed with "no skill resolver available"
		// (#1960). ProjectID is not repeated here: it is already scoped via
		// the projectId query parameter on this endpoint.
		//
		// RunID is the hub-minted identity of the run this start begins
		// (ptone/scion#2550); see CreateAgentRequest.RunID.
		RunID                string                           `json:"runId,omitempty"`
		TemplateName         string                           `json:"templateName,omitempty"` // naming only; never loaded
		TemplateID           string                           `json:"templateId,omitempty"`   // hydrated only to provision again
		TemplateHash         string                           `json:"templateHash,omitempty"` // with TemplateID
		HubEndpoint          string                           `json:"hubEndpoint,omitempty"`
		UserID               string                           `json:"userId,omitempty"`
		ProvisionCredentials map[string]string                `json:"provisionCredentials,omitempty"`
		PreResolvedSkills    *hubclient.ResolveSkillsResponse `json:"preResolvedSkills,omitempty"`
		// Profile is the agent's settings profile as the Hub records it,
		// sent on every start (even when empty); nil from an older Hub. It
		// is used only for an agent without an image provenance record
		// (hubSentProfile).
		Profile *string `json:"profile,omitempty"`
		// GitClone, Branch, and WorkspaceMode carry the workspace-recreation
		// inputs the Hub sends on start (GoogleCloudPlatform/scion#1931), so
		// an agent's workspace can be recreated on a runtime that does not
		// keep it between stops. Threaded into cfg the same way create's
		// Config.GitClone and Config.Branch are, and into WorkspaceMode the
		// same way create's RemoteCreateAgentRequest.WorkspaceMode is.
		GitClone      *api.GitCloneConfig `json:"gitClone,omitempty"`
		Branch        string              `json:"branch,omitempty"`
		WorkspaceMode string              `json:"workspaceMode,omitempty"`
		// HubAgentDefaults carries the hub defaults a start applies at its
		// lowest tiers: the limits, resources, auto-expose default,
		// experiments and telemetry default (see api.HubAgentDefaults).
		HubAgentDefaults *api.HubAgentDefaults `json:"hubAgentDefaults,omitempty"`
		// TelemetryPolicy is the project's enforced telemetry on/off; see
		// CreateAgentConfig.TelemetryPolicy (ptone/scion#4218).
		TelemetryPolicy *bool `json:"telemetryPolicy,omitempty"`
		// ExpectedRuntimeTargetID is the agent's pinned runtime target
		// (flat Runtime Brokers; see CreateAgentRequest).
		ExpectedRuntimeTargetID string `json:"expectedRuntimeTargetId,omitempty"`
		// Persistence is the agent's stamped persistence (see
		// CreateAgentRequest.Persistence).
		Persistence api.Persistence `json:"persistence,omitempty"`
		// Image is the user's explicit image, which the hub sends on every
		// start so it ranks as the top tier (opts.Image) exactly as on
		// create. The hub never sends a template-derived image here
		// (ptone/scion#1799).
		Image string `json:"image,omitempty"`
		// NoAuth is the agent's no-credential intent, under the key create
		// uses (CreateAgentRequest.NoAuth); false from an older Hub.
		NoAuth bool `json:"noAuth,omitempty"`
		// GitHubTokenInstallationOnly mirrors CreateAgentRequest.GitHubTokenInstallationOnly.
		GitHubTokenInstallationOnly bool `json:"githubTokenInstallationOnly,omitempty"`
		// GitHubInstallationID mirrors CreateAgentRequest.GitHubInstallationID.
		GitHubInstallationID int64 `json:"githubInstallationId,omitempty"`
		// GitSSH mirrors CreateAgentRequest.GitSSH.
		GitSSH *api.ProvisionGitSSH `json:"git_ssh,omitempty"`
		// AsyncLaunch, LaunchID, LaunchTimeoutSeconds and
		// LaunchKeepaliveSeconds request an async start, under the same
		// wire keys and meaning as a create's (CreateAgentRequest; design
		// wave 3 §2 D-f, ptone/scion#4669).
		AsyncLaunch            bool                  `json:"asyncLaunch,omitempty"`
		LaunchID               string                `json:"launchId,omitempty"`
		LaunchTimeoutSeconds   int                   `json:"launchTimeoutSeconds,omitempty"`
		LaunchKeepaliveSeconds int                   `json:"launchKeepaliveSeconds,omitempty"`
		PriorStatus            *api.PriorStatus      `json:"priorStatus,omitempty"`
		TaskIsFallback         bool                  `json:"taskIsFallback,omitempty"`
		WakeForMessage         bool                  `json:"wakeForMessage,omitempty"`
		WakeReadyHoldSeconds   int                   `json:"wakeReadyHoldSeconds,omitempty"`
		InitFirewall           *RemoteInitFirewall   `json:"initFirewall,omitempty"`
		AppSnapshot            *api.AppSnapshotMount `json:"appSnapshot,omitempty"`
		// GatherEnv asks the broker to evaluate required env completeness and
		// return 202 EnvRequirementsResponse when required keys are missing,
		// before touching the container or agent dir (ptone/scion#6101).
		GatherEnv bool `json:"gatherEnv,omitempty"`
		// CheckEnvOnly asks the broker to evaluate required env completeness
		// and always return 202 EnvRequirementsResponse without mutating agent
		// state or starting a container (ptone/scion#6109).
		CheckEnvOnly bool `json:"checkEnvOnly,omitempty"`
		// AvailableAsNeededKeys lists authorized as_needed env/secret target
		// names the Hub can resolve in pass 2, for broker auth auto-detection.
		AvailableAsNeededKeys []string `json:"availableAsNeededKeys,omitempty"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := readJSONWithLimit(w, r, defaultMaxJSONBodyBytes, &startReq); err != nil {
			if isMaxBytesError(err) {
				span.SetStatus(codes.Error, "start request body too large")
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", defaultBodyTooLargeMsg, nil)
				return
			}
			// A flat instance must not read an undecodable body as "no
			// expectedRuntimeTargetId". Unknown keys still decode.
			if s.isFlat() {
				span.SetStatus(codes.Error, "invalid start request body")
				BadRequest(w, "Invalid request body: "+err.Error())
				return
			}
			s.agentLifecycleLog.Debug("No task in start request body (ignoring decode error)", "agent_id", id, "error", err)
		}
	}
	// The expected runtime target is checked before any runtime call. A
	// start without it is accepted: it can only use the server's own target.
	if refusal := s.expectedTargetRefusal(startReq.ExpectedRuntimeTargetID, false); refusal != nil {
		span.SetStatus(codes.Error, refusal.code)
		refusal.write(w)
		return
	}
	// Record the run on the tracked start, so a run-scoped stop for another
	// run leaves this start alone (ptone/scion#2550).
	trackedRunID := s.trackedStartRunID(id, projectID, queryRunID, startReq.RunID)
	s.startsInFlight.setRunID(ctx, trackedRunID)

	// An async start (design wave 3 §2 D-f, ptone/scion#4669) needs the
	// launch fields, a budget above the broker's 20s abort margin, and the
	// hub's agent ID (the launch reports' URL and the stop and delete agent
	// match). Without any of them the start is synchronous exactly as
	// before: tracked only, never registered. With them, the start
	// registers under the agent's name here, before any name-addressed
	// work, so a stop or delete of the agent, or a newer start of the
	// name, cancels it, and a newer create waits for it. The registration
	// follows ctx, the start tracker's context, so a tracker cancel before
	// the transfer also refuses it.
	hubAgentID := r.URL.Query().Get(api.AgentIDQueryParam)
	var ss *syncStart
	if startReq.AsyncLaunch {
		switch {
		case startReq.LaunchID == "":
			s.agentLifecycleLog.Warn("async launch requested with no launchId; falling back to synchronous start",
				"agent_id", id, "project_id", projectID)
		case startReq.LaunchTimeoutSeconds <= minAsyncLaunchTimeoutSeconds:
			s.agentLifecycleLog.Warn("async launch requested with too small a launchTimeoutSeconds; falling back to synchronous start",
				"agent_id", id, "project_id", projectID, "launch_timeout_seconds", startReq.LaunchTimeoutSeconds)
		case hubAgentID == "":
			s.agentLifecycleLog.Warn("async launch requested with no agentId; falling back to synchronous start",
				"agent_id", id, "project_id", projectID)
		}
	}
	if startReq.AsyncLaunch && startReq.LaunchID != "" && startReq.LaunchTimeoutSeconds > minAsyncLaunchTimeoutSeconds && hubAgentID != "" {
		var ssErr error
		ss, ssErr = s.beginNameRegistration(ctx, launchKey{ProjectID: projectID, Slug: id}, hubAgentID, trackedRunID, store.LaunchKindStart)
		if ssErr != nil {
			s.writeStartRegistrationError(w, span, id, projectID, trackedRunID, ssErr)
			return
		}
		// Released on every return, before finishTracked (deferred
		// earlier), so the start stays tracked until the registration is
		// released or handed over.
		defer ss.finish()
		// Admission (buildStartContext, the runtime checks, the inline
		// config update) and a synchronous fallback's Start run under a
		// context the registration's cancellation also ends.
		admissionCtx, cancelAdmission := context.WithCancel(ctx)
		stopAdmission := context.AfterFunc(ss.ctx, cancelAdmission)
		defer func() {
			stopAdmission()
			cancelAdmission()
		}()
		ctx = admissionCtx
	}
	// Inject skill resolver from Hub connection for skill provisioning, same
	// as createAgent (#1960). ProjectID comes from the URL-scoped function
	// argument since start doesn't repeat it in the body.
	ctx = s.attachSkillResolver(ctx, r, skillResolverInputs{
		HubEndpoint:          startReq.HubEndpoint,
		ResolvedEnv:          startReq.ResolvedEnv,
		ProvisionCredentials: startReq.ProvisionCredentials,
		PreResolvedSkills:    startReq.PreResolvedSkills,
		ProjectID:            projectID,
		UserID:               startReq.UserID,
		GitHubInstallationID: startReq.GitHubInstallationID,
	})
	ctx = withStartHubAgentDefaults(ctx, startReq.HubAgentDefaults)

	s.agentLifecycleLog.Debug("startAgent called", "agent_id", id, "task", startReq.Task, "projectPath", startReq.ProjectPath, "projectSlug", startReq.ProjectSlug, "harnessConfig", startReq.HarnessConfig, "resolvedEnvCount", len(startReq.ResolvedEnv))

	// The start's template name is used for naming (and recorded with the
	// agent); like create's template it must be a template slug or ID.
	if !requestTemplateAllowed(startReq.TemplateName) {
		ValidationError(w, requestTemplateRefusal, nil)
		return
	}

	hubInitFirewall, fwErr := s.validateHubInitFirewall(startReq.InitFirewall)
	if fwErr != nil {
		ValidationError(w, "invalid initFirewall: "+fwErr.Error(), nil)
		return
	}

	// Build config for buildStartContext (startAgent uses a subset of CreateAgentConfig)
	var cfg *CreateAgentConfig
	if startReq.Task != "" || startReq.HarnessConfig != "" || startReq.HarnessConfigID != "" || startReq.HarnessConfigHash != "" || len(startReq.SharedDirs) > 0 || startReq.SharedWorkspace || startReq.SharedWorkspaceClone != nil || startReq.GitClone != nil || startReq.Branch != "" || startReq.Image != "" {
		cfg = &CreateAgentConfig{
			Image:                startReq.Image,
			Task:                 startReq.Task,
			HarnessConfig:        startReq.HarnessConfig,
			HarnessConfigID:      startReq.HarnessConfigID,
			HarnessConfigHash:    startReq.HarnessConfigHash,
			SharedDirs:           startReq.SharedDirs,
			SharedWorkspace:      startReq.SharedWorkspace,
			SharedWorkspaceClone: startReq.SharedWorkspaceClone,
			GitClone:             startReq.GitClone,
			Branch:               startReq.Branch,
		}
	}

	// The URL path segment (id) is the agent's slug, not the Hub UUID: the
	// broker's own dispatch client sends agent.Slug there. It is also the
	// stable on-disk identity: create keys the agent directory, container
	// name, and worktree branch/sharer-registry entry on the slug, so start
	// must use the same value — never a hub-editable display name, which can
	// change independently of the slug and is not safe to use as a
	// filesystem path component. The Hub UUID is only available via the
	// resolvedEnv the Hub injects on every start dispatch
	// (pkg/hub/httpdispatcher.go's DispatchAgentStart), which sets
	// SCION_AGENT_ID/SCION_PROJECT_ID. AgentID and ProjectID must reach
	// buildStartContext so a worktree-per-agent start resolves this agent's
	// own worktree path, not the shared "worktrees" parent directory every
	// agent's worktree lives under.
	startAgentID := startReq.ResolvedEnv["SCION_AGENT_ID"]
	if startAgentID == "" {
		startAgentID = hubAgentID
	}

	// If the request names no project, recover the project path from the
	// agent's existing container, found by the same project-scoped search
	// across every runtime this broker has that stop and restart use. This
	// runs before buildStartContext so its runtime resolution reads the
	// agent's project settings and saved profile. A recovered path is the
	// project's .scion directory as the container recorded it, not a
	// project root, so buildStartContext is told where it came from.
	startProjectPath := startReq.ProjectPath
	var startHubGlobalProject bool
	startReq.ProjectSlug, startHubGlobalProject = splitHubGlobalSlug(startReq.ProjectPath, startReq.ProjectSlug)
	var startProjectPathFromContainer bool
	if startReq.ProjectPath == "" && startReq.ProjectSlug == "" {
		m, err := s.lookupAgentMatch(ctx, id, projectID)
		switch {
		case m.matched:
			startProjectPath = m.entry.ProjectPath
			startProjectPathFromContainer = startProjectPath != ""
		case errors.Is(err, ErrAgentNotFound):
			// No container to recover from; resolve as a request that names
			// no project.
		case errors.Is(err, errAuxiliaryRuntimeList):
			// The default runtime listed no match and an auxiliary runtime
			// could not list; resolve as a request that names no project
			// rather than failing a start that may not involve that runtime.
			s.agentLifecycleLog.Warn("Start agent: auxiliary runtime list failed while recovering the project path",
				"agent_id", id, "error", err)
		case errors.Is(err, ErrAgentListUnavailable):
			if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
				return
			}
			span.SetStatus(codes.Error, err.Error())
			AgentLookupUnavailable(w, err, id, "start", "")
			return
		default:
			// More than one container matches: none of them is taken as the
			// agent's project; resolve as a request that names no project.
			s.agentLifecycleLog.Warn("Start agent: project path not recovered", "agent_id", id, "error", err)
		}
	}

	// A flat instance's ownership mirror installed by buildStartContext is
	// released when this request ends unless Start consumed it or an async
	// start's launch took it over (ptone/scion#3274).
	var sc *startContext
	ownedHandoff := false
	defer func() {
		if sc != nil && !ownedHandoff {
			s.releaseOwnedMirror(sc.Opts.RunID, sc.ownedStart)
			s.retireEmptyOwnedStart(sc.ownedStart)
		}
	}()
	sc, err := s.buildStartContext(ctx, startContextInputs{
		Name:                        id,
		AgentID:                     startAgentID,
		ProjectID:                   projectID,
		ProjectPath:                 startProjectPath,
		ProjectPathFromContainer:    startProjectPathFromContainer,
		ProjectSlug:                 startReq.ProjectSlug,
		HubGlobalProject:            startHubGlobalProject,
		PreviousProjectIDs:          startReq.PreviousProjectIDs,
		Config:                      cfg,
		InlineConfig:                startReq.InlineConfig,
		HubEndpoint:                 startReq.HubEndpoint,
		ResolvedEnv:                 startReq.ResolvedEnv,
		EnvClassifications:          startReq.EnvClassifications,
		HubVersion:                  startReq.HubVersion,
		HubCapabilities:             startReq.HubCapabilities,
		ResolvedSecrets:             startReq.ResolvedSecrets,
		NoAuth:                      startReq.NoAuth,
		SharedDirs:                  startReq.SharedDirs,
		AppSnapshot:                 startReq.AppSnapshot,
		WorkspaceMode:               startReq.WorkspaceMode,
		RunID:                       startReq.RunID,
		TemplateName:                startReq.TemplateName,
		TelemetryPolicy:             startReq.TelemetryPolicy,
		InitFirewall:                hubInitFirewall,
		TemplateID:                  startReq.TemplateID,
		TemplateHash:                startReq.TemplateHash,
		HubProfile:                  startReq.Profile,
		Persistence:                 startReq.Persistence,
		HTTPRequest:                 r,
		Operation:                   opHTTPStart,
		GitHubTokenInstallationOnly: startReq.GitHubTokenInstallationOnly,
		GitSSH:                      startReq.GitSSH,
	})
	if err != nil {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		span.SetStatus(codes.Error, startContextSpanText(err))
		if isProfileUnresolvedError(err) {
			s.writeStartProfileUnresolved(ctx, w, err, id, projectID)
			return
		}
		s.writeStartContextError(w, err, "start agent", "agent_id", id)
		return
	}
	opts := sc.Opts

	// Once ProjectPath is resolved, confirm id's agent directory actually
	// resolves under this project's agents root before applyInlineConfigUpdate,
	// ProvisionedProfile, or GetSavedPhase touch it below -- the same
	// defense-in-depth pairing checkAgentDirContained already provides
	// against isSingleCleanPathElement inside ProvisionAgent and GetAgent.
	if opts.ProjectPath != "" {
		if projectDir, dirErr := config.GetResolvedProjectDir(opts.ProjectPath); dirErr == nil {
			if _, containErr := agent.CheckAgentDirContained(projectDir, id, startReq.SharedWorkspace); containErr != nil {
				if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
					return
				}
				span.SetStatus(codes.Error, containErr.Error())
				ValidationError(w, "agent id resolves outside the project's agent directory", nil)
				return
			}
		}
	}

	// Resolve saved profile for runtime selection, and re-resolve the
	// manager against it. This resolution is the authoritative one for what
	// actually starts, so the hub-default passthrough re-check runs again
	// here (recheckHubDefaultPassthrough), and so do the Kubernetes "assign"
	// and "block" consistency checks (rejectKubernetesAssignRuntimeChange,
	// rejectKubernetesBlockRuntimeChange): a saved profile buildStartContext
	// could not see may resolve to Kubernetes only at this later point.
	// This runs before any side effect below (applyInlineConfigUpdate's
	// scion-agent.json write), so a rejection here does not leave a partial
	// update applied.
	// The profile is the agent's provisioned one (broker-side image
	// provenance), else the Hub-sent one (runtimeClassificationProfile);
	// it is both the runtime-selection profile and the profile the start
	// runs with. A flat instance has no profiles (they are refused there)
	// and keeps opts.Profile; the consistency checks below still run.
	runtimeOpts, provisioned, provErr := runtimeSelectionOpts(opts, opts.Name, false, s.startProfileSource(opts, opts.Name, startReq.Profile))
	if provErr != nil {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		s.writeImageProvenanceError(w, provErr, "start agent", id)
		return
	}
	if !s.isFlat() {
		opts.Profile = runtimeOpts.Profile
	}
	// A saved profile names the runtime this existing agent was created
	// on; if settings cannot resolve it, fail rather than start the agent
	// on the default runtime (ptone/scion#2709).
	res, err := s.resolveManagerForOptsStrict(runtimeOpts, existingAgentProfileResolution(runtimeOpts.Profile, provisioned))
	res = res.forExistingAgent(id)
	mgr, resolvedRuntimeType := res.Manager, res.RuntimeType
	if err != nil {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		span.SetStatus(codes.Error, err.Error())
		s.writeStartProfileUnresolved(ctx, w, err, id, projectID)
		return
	}
	recheckHubDefaultPassthrough(opts.Env, sc.EnvClassifications, resolvedRuntimeType)
	if sce := rejectKubernetesAssignRuntimeChange(runtimeOpts, sc.AssignSelection, resolvedRuntimeType, func() dispatchProfileSelection {
		return s.resolveDispatchProfileSelection(runtimeOpts)
	}); sce != nil {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		s.writeStartContextError(w, sce, "start agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	if sce := rejectKubernetesBlockRuntimeChange(runtimeOpts, sc.BlockSelection, resolvedRuntimeType, func() dispatchProfileSelection {
		return s.resolveDispatchProfileSelection(runtimeOpts)
	}); sce != nil {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		s.writeStartContextError(w, sce, "start agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	// Start resolves through settings only (resolveManagerForOptsStrict),
	// never the pin, so there is no pinned entry to check.
	if sce := rejectCloudRunIdentityRuntimeChange(ctx, runtimeOpts, sc.CloudRunSelection, resolvedRuntimeType, func() dispatchProfileSelection {
		return s.resolveDispatchProfileSelection(runtimeOpts)
	}, nil); sce != nil {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		s.writeStartContextError(w, sce, "start agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	// Belt and braces: the preliminary classification (buildStartContext)
	// must agree with this authoritative runtime; the specific rejections
	// above report their own, more actionable errors first.
	if sce := rejectRuntimeClassificationMismatch(sc.RuntimeType, resolvedRuntimeType); sce != nil {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		s.writeStartContextError(w, sce, "start agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	// An NFS workspace share bound into a local container must show
	// nosuid,nodev (a fresh mount table read; see checkNFSMountFlagsForStart).
	if err := s.checkNFSMountFlagsForStart(ctx, id, opts.ProjectPath, resolvedRuntimeType); err != nil {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		span.SetStatus(codes.Error, "NFS workspace storage is not available: "+err.Error())
		writeError(w, http.StatusServiceUnavailable, "nfs_unavailable",
			"NFS workspace storage is not available: "+err.Error(), nil)
		return
	}

	// Harness-config policy gate: runs on create, start and restart against
	// the single hydrated harness-config launch will use (opts, as built by
	// buildStartContext above), before the start's side effects (applyInlineConfigUpdate, mgr.Start).
	if d := s.enforceHarnessConfigPolicy(harnessPolicyInputForStart(opts, id)); !d.OK {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		span.SetStatus(codes.Error, d.detail())
		s.writeHarnessPolicyRefusal(w, d, "start agent", id, nil)
		return
	}

	// Kubernetes placement defaults for the runtime this start uses, and
	// the agent's own kubernetes block as the inline update below would
	// leave it, checked before that update writes anything.
	rp, perr := s.placementForStart(ctx, res, opts.ProjectPath)
	if perr == nil {
		perr = s.checkStartLegacyPlacement(id, opts.ProjectPath, startReq.InlineConfig, startReq.SharedWorkspace, rp)
	}
	if perr != nil {
		if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
			return
		}
		span.SetStatus(codes.Error, perr.Error())
		s.writeStartContextError(w, perr, "start agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	opts.ResolvedPlacement, opts.PlacementResolved = rp, true

	// No volume in the Hub's inline config may reach a Runtime Broker
	// control path or use an unsupported volume type; refused before it is
	// merged into scion-agent.json.
	if startReq.InlineConfig != nil {
		if err := checkRequestVolumes(resolvedRuntimeType, startReq.InlineConfig.Volumes); err != nil {
			span.SetStatus(codes.Error, volumeRefusalCode(err))
			writeControlPathRefusal(w, err)
			return
		}
		// On a hosted broker, member-written inline config may not name
		// host resources.
		if err := s.checkHostedRequestConfig(func() string { return resolvedRuntimeType }, startReq.InlineConfig); err != nil {
			span.SetStatus(codes.Error, hostedguard.ErrorCode)
			writeHostedConfigRefusal(w, err)
			return
		}
	}

	// Live env-gather / check-env-only evaluation (ptone/scion#6101, #6109):
	// runs after all admission guards and before stopping any previous runtime
	// container, mutating scion-agent.json, or starting the agent.
	if startReq.CheckEnvOnly || (startReq.GatherEnv && !startReq.NoAuth) {
		var envResp *EnvRequirementsResponse
		var gatherErr error
		if !startReq.NoAuth {
			envResp, gatherErr = s.evaluateStartEnvGather(ctx, startEnvGatherInput{
				AgentID:               id,
				ProjectID:             projectID,
				ProjectPath:           opts.ProjectPath,
				Profile:               opts.Profile,
				RuntimeType:           resolvedRuntimeType,
				SharedWorkspace:       opts.SharedWorkspace,
				NoAuth:                startReq.NoAuth,
				AvailableAsNeededKeys: startReq.AvailableAsNeededKeys,
				ResolvedEnv:           opts.Env,
				ResolvedSecrets:       opts.ResolvedSecrets,
				InlineConfig:          startReq.InlineConfig,
				HarnessConfig:         startReq.HarnessConfig,
				HarnessConfigID:       startReq.HarnessConfigID,
				HarnessConfigHash:     startReq.HarnessConfigHash,
				TemplateName:          startReq.TemplateName,
				TemplateID:            startReq.TemplateID,
				TemplateHash:          startReq.TemplateHash,
				StartOpts:             opts,
			})
		}
		if gatherErr != nil {
			if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
				return
			}
			if re, ok := hostedConfigRefusalFrom(gatherErr); ok {
				span.SetStatus(codes.Error, hostedguard.ErrorCode)
				writeHostedConfigRefusalDetails(w, re, nil)
				return
			}
			if errors.Is(gatherErr, config.ErrAgentStateDirUnavailable) {
				span.SetStatus(codes.Error, gatherErr.Error())
				writeError(w, http.StatusConflict, ErrCodeConflict, gatherErr.Error(), nil)
				return
			}
			span.SetStatus(codes.Error, gatherErr.Error())
			RuntimeError(w, gatherErr.Error())
			return
		}
		if startReq.CheckEnvOnly {
			if envResp == nil {
				envResp = &EnvRequirementsResponse{AgentID: id}
			}
			writeJSON(w, http.StatusAccepted, *envResp)
			return
		}
		if envResp != nil && len(envResp.Needs) > 0 {
			writeJSON(w, http.StatusAccepted, *envResp)
			return
		}
	}

	// The runtime this start runs in may not be the one the agent's
	// container runs in (its profile's runtime or namespace was changed,
	// ptone/scion#4722). When it holds no container for the agent, stop one
	// left in another registered runtime first, as restart does, or refuse
	// the start, so the agent never runs in two runtimes at once. Last of
	// the checks, so a start refused above stops nothing; before any write.
	// A flat instance has one runtime target.
	if !s.isFlat() && mgr != nil {
		own := &agentOwnRuntime{mgr: mgr, rt: res.Runtime, record: res.Record, profile: runtimeOpts.Profile}
		var refusal *previousRuntimeRefusal
		if err := s.stopInPreviousRuntime(ctx, own, id, projectID); errors.As(err, &refusal) {
			if s.refuseCancelledStart(w, span, ss, id, projectID, trackedRunID) {
				return
			}
			span.SetStatus(codes.Error, refusal.msg)
			writeError(w, http.StatusConflict, ErrCodeConflict, refusal.msg, nil)
			return
		}
	}

	// Apply updated InlineConfig to scion-agent.json before starting.
	if startReq.InlineConfig != nil && opts.ProjectPath != "" {
		s.applyInlineConfigUpdate(ctx, id, opts.ProjectPath, startReq.InlineConfig, startReq.SharedWorkspace)
	}
	// The provision-rendered keys the hub changed or cleared since
	// provisioning: the start renders their files again
	// (ptone/scion#3982).
	opts.RerenderKeys = api.RerenderConfigKeys(startReq.InlineConfig)

	// The hub is the source of truth for resume intent: when it sets
	// req.Resume the harness must continue its prior session. We still fall
	// back to reading the saved phase from disk when the hub did not specify
	// resume (e.g. the local CLI path, which does not send this flag).
	if startReq.Resume {
		opts.Resume = true
	} else if opts.ProjectPath != "" {
		savedPhase := agent.GetSavedPhase(id, opts.ProjectPath)
		if savedPhase == string(state.PhaseSuspended) {
			opts.Resume = true
		}
	}
	opts.PriorStatus = startReq.PriorStatus
	opts.TaskIsFallback = startReq.TaskIsFallback
	opts.WakeForMessage = startReq.WakeForMessage

	// Clear any stale deferred resume instruction from an earlier run before
	// starting. When WakeForMessage is set, AgentManager.Start registers an
	// unarmed entry before Runtime.Run (OnDeferredResumePrepare), arms the TTL
	// timer after Runtime.Run succeeds (OnDeferredResume), or drops it on
	// failure/memory-restore (OnDeferredResumeCancel).
	prKey := pendingResumeKey(id, projectID)
	s.pendingResume.drop(prKey)
	if opts.WakeForMessage {
		runID := opts.RunID
		var readyHoldTTL time.Duration
		if startReq.WakeReadyHoldSeconds > 0 {
			readyHoldTTL = time.Duration(startReq.WakeReadyHoldSeconds) * time.Second
		}
		opts.OnDeferredResumePrepare = func(wake, standalone string, ready api.ReadySpec) {
			s.pendingResume.putUnarmed(prKey, pendingResume{
				agentID:    id,
				projectID:  projectID,
				wake:       wake,
				standalone: standalone,
				runID:      runID,
				readySpec:  ready,
			})
		}
		opts.OnDeferredResume = func(_, _ string) {
			s.pendingResume.arm(prKey, runID, func(spec api.ReadySpec) time.Duration {
				return s.effectivePendingResumeTTL(spec, readyHoldTTL)
			}, s.deliverStandaloneResume)
		}
		opts.OnDeferredResumeCancel = func() {
			s.pendingResume.dropIfRun(prKey, runID)
		}
	}

	ctx = s.withHarnessConfigPolicy(ctx)
	if ss != nil {
		if managerSupportsAsyncLaunch(mgr) {
			// Transfer (design wave 3 §2 D-f step 5): the launch takes the
			// registration over and runs Manager.Start; the 202 carries the
			// launch echo. A refusal has written its own answer.
			ownedHandoff = s.beginAsyncStart(w, r, ctx, ss, span, opts, mgr, asyncStartInputs{
				id:               id,
				projectID:        projectID,
				hubAgentID:       hubAgentID,
				launchID:         startReq.LaunchID,
				timeoutSeconds:   startReq.LaunchTimeoutSeconds,
				keepaliveSeconds: startReq.LaunchKeepaliveSeconds,
				receivedAt:       startReceivedAt,
				runtimeName:      resolvedRuntimeType,
				owned:            sc.ownedStart,
			})
			return
		}
		// This runtime cannot serve an async launch (as for a create,
		// managerSupportsAsyncLaunch): start synchronously, still under the
		// registration. The hub reads the answer, which carries no launch
		// echo, as synchronous.
		s.agentLifecycleLog.Warn("async launch requested for a runtime that does not support async launch; falling back to synchronous start",
			"agent_id", id, "project_id", projectID, "runtime", resolvedRuntimeType)
		if ss.cancelled() {
			s.writeStartRegistrationError(w, span, id, projectID, opts.RunID, errCreateStartCancelled)
			return
		}
	}
	defer s.reportRuntimePanic(ctx, w, mgr, id, projectID, opts.RunID, "start agent")
	agentInfo, err := mgr.Start(ctx, opts)
	err = s.completeOwnedStart(ctx, mgr, opts.RunID, err, true)
	if err != nil {
		s.pendingResume.dropIfRun(prKey, opts.RunID)
		span.SetStatus(codes.Error, spanErrorText(err))
		if d, ok := harnessPolicyRefusalFrom(err); ok {
			// Raised from inside Manager.Start, which may already have
			// acted: carry the start-attempted details like any other
			// start failure.
			s.writeHarnessPolicyRefusal(w, d, "start agent", id, s.startFailureDetails(ctx, mgr, id, projectID, opts.RunID))
			return
		}
		startSkill := skillFailureFrom(err, opts.RunID)
		s.agentLifecycleLog.Error("Agent start failed", append(append([]any{
			"agent_id", id, "project_id", projectID, "run_id", opts.RunID,
			"runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile},
			failureLogAttrs(err, startSkill)...), runtimeCauseLogAttrs(err, startSkill)...)...)
		if startSkill != nil {
			s.logSkillResolutionFailure(startSkill,
				"agent_id", id, "project_id", projectID, "run_id", opts.RunID)
		}
		// Manager.Start may have acted (removed the previous entry or
		// created a new one), so mark the failure for the hub, and report
		// the run the runtime holds now. Start can also re-provision the
		// agent, so a required skill reference that cannot be resolved gets
		// the same typed response as on create, with those details added.
		details := s.startFailureDetails(ctx, mgr, id, projectID, opts.RunID)
		if writeVolumeStartRefusal(w, err, details) {
			return
		}
		var skillErr *agent.SkillResolutionError
		ue, unusable := unusableProvisionerFrom(err)
		hostedErr, isHostedRefusal := hostedConfigRefusalFrom(err)
		agentPolicyErr, isAgentPolicyRefusal := agentPolicyErrorFrom(err)
		hostNetRefusalMsg, isHostNetRefusal := agent.HostNetworkRefusalMessage(err)
		wsReason, isWorkspaceNotPermitted := workspaceNotPermittedFrom(err)
		gitRefusal, isGitRefusal := util.StartRefusalText(err)
		storageErr, isStorageRefusal := storageMigrationRequiredFrom(err)
		resourceErr, isResourceRefusal := resourceLimitsErrorFrom(err)
		imageDigestErr, isImageDigestRefusal := imageDigestErrorFrom(err)
		genericCmdMsg, isGenericCmdErr := genericCommandErrorFrom(err)
		templatePreflightErr, isTemplatePreflightErr := templatePreflightErrorFrom(err)
		switch {
		case unusable:
			s.writeUnusableProvisioner(w, ue, "start agent", id, details)
		case isHostedRefusal:
			writeHostedConfigRefusalDetails(w, hostedErr, details)
		case isAgentPolicyRefusal:
			writeAgentPolicyRefused(w, agentPolicyErr, "start agent", details)
		case isHostNetRefusal:
			writeAgentPolicyRefusedMessage(w, hostNetRefusalMsg, "start agent", details)
		case isWorkspaceNotPermitted:
			writeWorkspaceNotPermitted(w, wsReason, details)
		case isStorageRefusal:
			s.writeStorageMigrationRequired(w, storageErr, "start agent", id, details)
		case isResourceRefusal:
			// As on create (ptone/scion#7103); logged above.
			writeResourceLimitsRefused(w, resourceErr, "start agent", details)
		case isImageDigestRefusal:
			// As on create; logged above.
			writeImageDigestRefused(w, imageDigestErr, "start agent", details)
		case isGenericCmdErr:
			writeGenericCommandRefused(w, "start agent", genericCmdMsg, details)
		case isTemplatePreflightErr:
			writeTemplatePreflightError(w, "start agent", templatePreflightErr, details)
		case errors.Is(err, agent.ErrContainerNameInUse):
			// Fixed text, as restart and the async launch give: a wrapped
			// error can carry runtime detail. The full error is logged above.
			writeError(w, http.StatusConflict, ErrCodeConflict, agent.ErrContainerNameInUse.Error(), details)
		case isRunNameConflict(err):
			// Another live run holds the agent name, and the runtime
			// deleted nothing of it (ptone/scion#2550). Fixed text: the
			// wrapped error carries identity (see runtimeOpError).
			writeError(w, http.StatusConflict, ErrCodeConflict, scionrt.ErrRunConflict.Error(), details)
		case errors.As(err, &skillErr):
			skillResolutionFailedWithDetails(w, skillErr, startSkill.ref, details)
		case isGitRefusal:
			// The repository's git config sets keys agents may not be given.
			writeGitConfigRefusalText(w, gitRefusal, details)
		case errors.Is(err, agent.ErrProjectPathNotInitialized):
			writeError(w, http.StatusConflict, ErrCodeProjectPathNotInitialized, err.Error(), details)
		case config.IsAgentStateConflict(err):
			writeError(w, http.StatusConflict, ErrCodeConflict, "Failed to start agent: "+err.Error(), details)
		case errors.Is(err, agent.ErrProjectShareNotMounted):
			// As on create: err names the mount point and is logged above.
			writeError(w, http.StatusServiceUnavailable, ErrCodeProjectStorageUnavailable, projectShareNotMountedText(err), details)
		case errors.Is(err, scionrt.ErrImageLacksNetnsSetup):
			writeError(w, http.StatusUnprocessableEntity, api.LaunchCodeImageLacksNetnsSetup, launchFailureText[api.LaunchCodeImageLacksNetnsSetup], details)
		case errors.Is(err, agent.ErrInvalidMaxDuration):
			writeError(w, http.StatusUnprocessableEntity, api.LaunchCodeInvalidMaxDuration, launchFailureText[api.LaunchCodeInvalidMaxDuration], details)
		case errors.Is(err, scionrt.ErrSharedDirClaimUnresolved):
			writeError(w, http.StatusUnprocessableEntity, api.LaunchCodeSharedDirStorageUnconfigured, launchFailureText[api.LaunchCodeSharedDirStorageUnconfigured], details)
		case errors.Is(err, config.ErrHarnessConfigNotFound), errors.Is(err, config.ErrTemplateNotFound):
			writeError(w, http.StatusNotFound, ErrCodeNotFound, notFoundMessage("start agent", err, opts.TemplateName), details)
		default:
			writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError, runtimeOpError("start agent", err).Error(), details)
		}
		return
	}

	s.agentLifecycleLog.Info("Agent started",
		"agent_id", id, "project_id", agentInfo.ProjectID,
		"name", agentInfo.Name, "slug", agentInfo.Slug,
		"phase", string(state.PhaseRunning),
		"container_status", agentInfo.ContainerStatus)

	// Send an immediate heartbeat so the hub gets the updated container status
	s.forceHeartbeatAll("start", id)

	agentResp := AgentInfoToResponse(*agentInfo)
	if len(sc.Warnings) > 0 {
		agentResp.Warnings = append(agentResp.Warnings, sc.Warnings...)
	}
	writeJSON(w, http.StatusAccepted, CreateAgentResponse{
		Agent:   &agentResp,
		Created: false,
	})
}

// restartAgentConfig builds the restart's CreateAgentConfig from the inputs
// a restart carries, the same subset startAgent builds from its request
// (ptone/scion#2157). namesProject is set when the request names the
// agent's project (projectPath or projectSlug), which only a Hub that sends
// the start inputs on restart does; the config is then always built, with
// sharedWorkspace, exactly as start builds it. It returns nil for a request
// from an older Hub, which carries none of these inputs, so buildStartContext
// runs exactly as it did before.
func restartAgentConfig(namesProject bool, harnessConfig, harnessConfigID, harnessConfigHash string, sharedDirs []api.SharedDir, sharedWorkspace bool, sharedWorkspaceClone, gitClone *api.GitCloneConfig, branch string) *CreateAgentConfig {
	if !namesProject && harnessConfig == "" && harnessConfigID == "" && harnessConfigHash == "" && len(sharedDirs) == 0 && sharedWorkspaceClone == nil && gitClone == nil && branch == "" {
		return nil
	}
	return &CreateAgentConfig{
		HarnessConfig:        harnessConfig,
		HarnessConfigID:      harnessConfigID,
		HarnessConfigHash:    harnessConfigHash,
		SharedDirs:           sharedDirs,
		SharedWorkspace:      sharedWorkspace,
		SharedWorkspaceClone: sharedWorkspaceClone,
		GitClone:             gitClone,
		Branch:               branch,
	}
}

// loadedAgentConfig is readAgentScionConfig's result: the parsed config,
// the resolved project directory and the file's path, or, on error, the
// stage that failed ("resolve", "read" or "parse").
type loadedAgentConfig struct {
	cfg        *api.ScionConfig
	projectDir string
	path       string
	stage      string
}

// readAgentScionConfig reads and parses the agent's persisted
// scion-agent.json, the file applyInlineConfigUpdate updates:
// config.GetAgentDir(projectDir, agentName, sharedWorkspace)/scion-agent.json,
// with projectDir resolved from projectPath.
func readAgentScionConfig(agentName, projectPath string, sharedWorkspace bool) (loadedAgentConfig, error) {
	projectDir, err := config.GetResolvedProjectDir(projectPath)
	if err != nil {
		return loadedAgentConfig{stage: "resolve"}, err
	}
	cfgPath := filepath.Join(config.GetAgentDir(projectDir, agentName, sharedWorkspace), "scion-agent.json")
	// Read without following a symbolic link (a plain single-link regular
	// file only); the write back goes through agent.WriteAgentConfigFile.
	data, err := agent.ReadAgentConfigFile(filepath.Dir(cfgPath))
	if err != nil {
		return loadedAgentConfig{projectDir: projectDir, path: cfgPath, stage: "read"}, err
	}
	var existing api.ScionConfig
	if err := json.Unmarshal(data, &existing); err != nil {
		return loadedAgentConfig{projectDir: projectDir, path: cfgPath, stage: "parse"}, err
	}
	return loadedAgentConfig{cfg: &existing, projectDir: projectDir, path: cfgPath}, nil
}

// applyInlineConfigUpdate merges the updated InlineConfig into the agent's
// scion-agent.json. This ensures config changes made via the Hub (e.g. limits
// set in the web configure form) are applied before the agent starts.
//
// sharedWorkspace branches the path: shared-workspace agents store
// scion-agent.json externally (~/.scion.project-configs/<slug>__<uuid>/.scion/
// agents/<name>/) so siblings cannot read it via /workspace.
func (s *Server) applyInlineConfigUpdate(ctx context.Context, agentName, projectPath string, inlineConfig *api.ScionConfig, sharedWorkspace bool) {
	// Load existing config
	loaded, err := readAgentScionConfig(agentName, projectPath, sharedWorkspace)
	if err != nil {
		switch loaded.stage {
		case "resolve":
			s.agentLifecycleLog.Warn("applyInlineConfigUpdate: failed to resolve project dir", "agent", agentName, "error", err)
		case "read":
			if errors.Is(err, os.ErrNotExist) {
				s.agentLifecycleLog.Debug("applyInlineConfigUpdate: scion-agent.json not present; inline config will be applied during provisioning", "agent", agentName, "path", loaded.path)
			} else {
				s.agentLifecycleLog.Warn("applyInlineConfigUpdate: failed to read scion-agent.json", "agent", agentName, "path", loaded.path, "error", err)
			}
		default:
			s.agentLifecycleLog.Warn("applyInlineConfigUpdate: failed to parse scion-agent.json", "agent", agentName, "error", err)
		}
		return
	}
	projectDir, cfgPath, existing := loaded.projectDir, loaded.path, *loaded.cfg

	// The Hub sends the agent's complete list of hub-, user- and
	// project-scoped skills whenever it sends skills at all, so drop the
	// existing entries for those scopes first: a skill the Hub no longer
	// sends is pruned instead of lingering (ptone/scion#2908). Entries from
	// the broker's own template chain ("template"), platform skills and
	// unscoped entries are kept. Known gap: Skills is omitempty, so a Hub
	// list that shrinks to empty arrives as nil and prunes nothing.
	if inlineConfig != nil && inlineConfig.Skills != nil {
		existing.Skills = dropHubManagedSkills(existing.Skills)
	}

	// Merge inline config over existing. MergeScionConfig appends skills, and
	// the Hub sends the agent's full skill list on every start and restart,
	// so collapse references that name the same skill and destination.
	merged := config.MergeScionConfig(&existing, inlineConfig)
	merged.Skills = dedupeSkillReferences(merged.Skills)
	merged.Volumes = dedupeVolumesByTarget(merged.Volumes)

	// The merge above keeps the previous value of any field the inline
	// config leaves empty, so a field cleared on the Hub would never reach
	// the agent. Remove the paths the Hub lists as cleared, after the merge
	// and before anything reads the config at start (ptone/scion#3906).
	// MergeScionConfig itself stays non-zero-wins: provisioning and
	// template layering depend on it. Neither the cleared list nor the
	// changed list (read by the start, StartOptions.RerenderKeys) is
	// written to disk.
	if inlineConfig != nil {
		s.applyClearedFields(ctx, merged, projectPath, projectDir, filepath.Dir(cfgPath), agentName, inlineConfig.ClearedFields)
	}
	merged.ClearedFields = nil
	merged.ChangedFields = nil

	// Write back
	updated, err := json.MarshalIndent(merged, "", "  ")
	if err != nil {
		s.agentLifecycleLog.Warn("applyInlineConfigUpdate: failed to marshal updated config", "agent", agentName, "error", err)
		return
	}
	if err := agent.WriteAgentConfigFile(filepath.Dir(cfgPath), updated); err != nil {
		s.agentLifecycleLog.Warn("applyInlineConfigUpdate: failed to write scion-agent.json", "agent", agentName, "error", err)
		return
	}
	if s.config.Debug {
		s.agentLifecycleLog.Debug("applyInlineConfigUpdate: applied inline config update",
			"agent", agentName, "maxTurns", api.FormatCountLimit(inlineConfig.MaxTurns), "maxModelCalls", api.FormatCountLimit(inlineConfig.MaxModelCalls))
	}
}

// hubManagedSkillScopes are the skill scopes whose lists the Hub always sends
// in full with an inline config's skills (see mergeInjectedSkills on the Hub).
var hubManagedSkillScopes = map[string]bool{"hub": true, "user": true, "project": true}

// dropHubManagedSkills returns refs without the entries whose Scope is one
// the Hub manages in full (hubManagedSkillScopes).
func dropHubManagedSkills(refs []api.SkillReference) []api.SkillReference {
	out := make([]api.SkillReference, 0, len(refs))
	for _, ref := range refs {
		if !hubManagedSkillScopes[ref.Scope] {
			out = append(out, ref)
		}
	}
	return out
}

// dedupeSkillReferences keeps only the final occurrence of each skill
// reference key (base URI plus As) and drops earlier ones, preserving the
// relative order of the references that remain. The key ignores a version
// specifier, so a reference to a newer version of a skill replaces the
// entry for the older one (ptone/scion#2908). The Hub resolver and the provision
// step's required-skill check collapse references that share a URI
// last-wins, taking As, Scope and Optional from the last one. The last
// reference for a URI is always the final occurrence of its own key, so it
// survives and stays last among that URI's references, and on that path the
// installed result is unchanged. Resolvers that resolve each reference on
// its own (gcp-skill://, and gh:// when the Hub is unavailable) install the
// same files under the same name; the surviving entry carries the latest
// Scope and Optional, matching the Hub path. References with the same URI
// but different As are kept as separate entries, because the dedupe does not
// merge different install names (the per-reference resolvers install both).
//
// References to different versions of a skill have different URIs, so the
// Hub resolver does not collapse them: here they collapse before resolution
// instead. The outcome still matches resolving the full list, for a
// different reason: every version installs under the same destination name,
// and install keeps the later entry for a shared destination name, which is
// the one the dedupe keeps. So the later version wins and the list does not
// grow when a newer version is appended.
func dedupeSkillReferences(refs []api.SkillReference) []api.SkillReference {
	return api.DedupeSkillReferences(refs)
}

// isContainerStopTolerable returns true if the error from stopping a container
// indicates the container is already stopped, exited, or doesn't exist. This
// covers both Docker and Podman error messages and exit codes.
func isContainerStopTolerable(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "not found") ||
		strings.Contains(msg, "no such") ||
		strings.Contains(msg, "No such") ||
		strings.Contains(msg, "not running") ||
		strings.Contains(msg, "is not running") ||
		strings.Contains(msg, "exit status 125")
}

// legacyAgentsInProject returns the entries that carry no project identity
// but whose recorded project path identifies as projectID
// (legacyEntryInProject). The project-scoped lookups fall back to these
// when no entry is positively identified as belonging to projectID, for
// containers that predate project labels. A same-named entry with no
// project identity from another project, or with no recorded path, is not
// returned, so every verb resolves such entries the way delete does.
func legacyAgentsInProject(agents []api.AgentInfo, projectID string) []api.AgentInfo {
	filtered := make([]api.AgentInfo, 0, len(agents))
	for _, a := range agents {
		if legacyEntryInProject(a, projectID) {
			filtered = append(filtered, a)
		}
	}
	return filtered
}

// projectScopedTargetFrom resolves an agent slug from a lookupAgentMatch
// result to its project-scoped container identifier (container ID for
// docker/podman, pod name for k8s), together with the agent.Manager whose
// runtime reported that identifier, so callers such as restart can also read
// the agent's project path from the same entry they stop. When multiple
// projects on this broker have an agent with the same slug, this ensures
// single-container operations act on the agent in the requested project rather
// than whichever the slug matches first, and the returned manager is the one
// the identifier came from, so the operation is dispatched to that same
// runtime.
//
// When a projectID is supplied but the agent cannot be resolved, it returns
// "" and a nil manager — callers must treat that as "not found in this
// project" rather than falling back to the bare slug, which would risk
// acting on a same-slug agent in a different project. Only when no
// projectID is supplied and the lookup genuinely found nothing does it
// degrade to the original id (using the matched manager when an entry matched
// without a container ID, or the fallback manager otherwise) for backward
// compatibility (solo/CLI mode, unlabeled containers).
//
// With or without a projectID, a lookup failure other than a genuine
// ErrAgentNotFound (a runtime listing error — including an auxiliary
// runtime's, when no other runtime matched — or an ambiguous match) is
// returned to the caller rather than silently treated as "not found" —
// callers must surface it as a real error instead of reporting a successful
// stop/restart, and must never proceed with the bare slug, which a second,
// independent lookup could resolve to a same-slug agent in another context
// (ptone/scion#2549). This matches execCommand and resetAuth.
// ErrAgentNotFound also covers a matching agent record with no resolvable
// container id (e.g. a malformed or partial runtime entry that carries no
// container id — nothing addressable to stop): that case is folded into
// the same "not found" outcome as a genuine no-match.
func (s *Server) projectScopedTargetFrom(ctx context.Context, id, projectID string, m agentMatch, err error) (string, agent.Manager, error) {
	if err == nil && m.containerID != "" {
		return m.containerID, m.manager, nil
	}
	if err != nil && !errors.Is(err, ErrAgentNotFound) {
		return "", nil, err
	}
	// A flat instance never passes an unresolved name to its runtime: an
	// agent it does not own (or cannot find) is not found.
	if projectID != "" || s.isFlat() {
		return "", nil, nil
	}
	if m.matched && m.manager != nil {
		return id, m.manager, nil
	}
	mgr, _ := s.fallbackAgentRuntimeTarget(ctx)
	return id, mgr, nil
}

// managerSupportsAsyncLaunch reports whether the runtime behind mgr can
// serve an async launch (scionrt.HasAsyncLaunchSupport). A manager whose
// runtime cannot be identified is treated as supporting it, the same
// default the capability itself uses, so only a runtime that opts out
// changes the create path.
func managerSupportsAsyncLaunch(mgr agent.Manager) bool {
	var rt scionrt.Runtime
	switch m := mgr.(type) {
	case *agent.AgentManager:
		rt = m.Runtime
	case managerRuntimeProvider:
		rt = m.managerRuntime()
	}
	if rt == nil {
		return true
	}
	return scionrt.HasAsyncLaunchSupport(rt)
}

// managerRuntimeProvider lets a manager other than agent.AgentManager
// (tests) supply the runtime it runs agents on directly.
//
// test seam: it exists so test managers (fakes that are not an
// agent.AgentManager) can supply a runtime; no production manager
// implements it.
type managerRuntimeProvider interface {
	managerRuntime() scionrt.Runtime
}

// hasRecordlessProber reports whether the default runtime or any currently
// registered auxiliary runtime implements the optional RecordlessActorProber
// capability. stopAgent uses this to decide whether an unresolved target is
// worth probing for record-less actors at all — unlike allManagers() (built,
// sorted, and used only once the probe actually runs), this doesn't build or
// sort the full manager list, so a broker with no prober never pays for
// either on an unresolved stop.
func (s *Server) hasRecordlessProber() bool {
	if am, ok := s.currentManager().(*agent.AgentManager); ok && am.Runtime != nil {
		if _, ok := am.Runtime.(scionrt.RecordlessActorProber); ok {
			return true
		}
	}
	s.auxiliaryRuntimesMu.RLock()
	defer s.auxiliaryRuntimesMu.RUnlock()
	for _, aux := range s.auxiliaryRuntimes {
		if aux.Manager == nil {
			continue
		}
		am, ok := aux.Manager.(*agent.AgentManager)
		if !ok || am.Runtime == nil {
			continue
		}
		if _, ok := am.Runtime.(scionrt.RecordlessActorProber); ok {
			return true
		}
	}
	return false
}

// testHookStopBetweenCancels, when set (tests only), runs in a stop (with
// or without a run ID) between its launch registry cancel and its start
// tracker cancel.
var testHookStopBetweenCancels func(key launchKey)

func (s *Server) stopAgent(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx, span := tracer.Start(r.Context(), "broker.agent.stop")
	defer span.End()
	span.SetAttributes(
		attribute.String("scion.agent.id", id),
		attribute.String("scion.project.id", projectID),
	)

	res, done := s.resolveStopLikeTarget(ctx, w, span, id, projectID, r.URL.Query().Get("runId"), r.URL.Query().Get(api.AgentIDQueryParam), stopOp)
	if done {
		return
	}
	stopRef := resolvedStopRef(res.target, res.match, res.runID)
	if s.finishResolvedStop(ctx, w, span, id, projectID, res, stopRef, stopOp) {
		s.clearStoppedUnverifiedHold(res, id, projectID)
	}
	s.releaseAppSnapshotLease(id)
	if agentUUID := r.URL.Query().Get(api.AgentIDQueryParam); agentUUID != "" {
		s.releaseAppSnapshotLease(agentUUID)
	}
}

// writeStopAccepted forces a heartbeat and answers a stop with 202
// "Stop operation accepted".
func (s *Server) writeStopAccepted(w http.ResponseWriter, id string) {
	s.forceHeartbeatAll("stop", id)
	writeJSON(w, http.StatusAccepted, map[string]string{
		"status":  "accepted",
		"message": "Stop operation accepted",
	})
}

// stopRunCheck selects what stopRunMismatch considers.
type stopRunCheck int

const (
	// stopCheckWithInFlight is the check before any side effect: the matched
	// entry, and in-flight launches and tracked starts.
	stopCheckWithInFlight stopRunCheck = iota
	// stopCheckEntryOnly is the check after the stop has cancelled its own
	// run's starts: only the matched runtime entry.
	stopCheckEntryOnly
)

// stopRunMismatch reports whether a stop naming run runID must be refused
// with 404 and no further side effects (ptone/scion#2550), given the stop's
// lookup result. It is a mismatch when:
//   - the matched entry (with or without a container ID) is labelled with a
//     different, non-empty run: that run now holds the name;
//   - with stopCheckWithInFlight only: nothing matched, but a launch or a
//     tracked start (start, restart or synchronous create) of a different
//     run is in flight on this broker under key: the name belongs to that
//     starting run, and the "not found in project" 202 must not be
//     reported for it.
//
// With stopCheckWithInFlight, a launch or tracked start of runID itself
// (an exact match) means the requested run is still starting: never a
// mismatch, whatever else holds the name, so the stop goes on to cancel
// that start rather than lose it. A start of another run overlapping it
// (for example one whose hub cancel was lost) does not change that.
//
// A run-scoped lookup that listed only distinct entries of other runs
// (otherRunsHoldNameError) is a mismatch too, with either check: nothing
// of the requested run exists, as for a run-scoped delete.
//
// A legacy entry or launch with no run label matches by name, as a
// run-scoped delete does. Any other lookup error is never a mismatch here;
// the caller reports it as before. current is the run that holds the name
// (the entry's, or the in-flight launch's), reported to the hub.
func (s *Server) stopRunMismatch(key launchKey, runID string, m agentMatch, lookupErr error, check stopRunCheck) (current string, mismatch bool) {
	if check == stopCheckWithInFlight && (s.startsInFlight.hasRun(key, runID) || s.launchRegistry.runInFlight(key, runID)) {
		return "", false
	}
	if m.matched {
		return m.entry.RunID, m.entry.RunID != "" && m.entry.RunID != runID
	}
	var otherRuns *otherRunsHoldNameError
	if errors.As(lookupErr, &otherRuns) {
		return otherRuns.currentRunID, true
	}
	if check == stopCheckEntryOnly {
		return "", false
	}
	if lookupErr != nil && !errors.Is(lookupErr, ErrAgentNotFound) {
		return "", false
	}
	if current, ok := s.launchRegistry.otherRunInFlightID(key, runID); ok {
		return current, true
	}
	return s.startsInFlight.otherRun(key, runID)
}

// refuseStopRunMismatch answers a run-scoped stop with the run-mismatch
// 404 and returns true when stopRunMismatch reports another run holding the
// name; it does nothing else.
func (s *Server) refuseStopRunMismatch(w http.ResponseWriter, span trace.Span, key launchKey, id, runID string, m agentMatch, lookupErr error, check stopRunCheck) bool {
	current, mismatch := s.stopRunMismatch(key, runID, m, lookupErr, check)
	if !mismatch {
		return false
	}
	s.agentLifecycleLog.Info("Agent stop: no entry for the requested run; leaving the other run untouched",
		"agent_id", id, "project_id", key.ProjectID, "run_id", runID, "current_run_id", current)
	span.SetStatus(codes.Error, "run mismatch")
	RunMismatch(w, runID, current)
	return true
}

// trackedStartRunID returns the run to record on a tracked start once its
// body is read. The body's runId is what the start actually begins (it
// goes into StartOptions.RunID), so it wins; the query parameter, recorded
// at begin, only covers the time before the body is read. A hub sends both
// with the same value, so a difference means a malformed request: it is
// logged, and the body's run is recorded. With no body runId, the query
// run stays as recorded.
func (s *Server) trackedStartRunID(id, projectID, queryRunID, bodyRunID string) string {
	if bodyRunID == "" {
		return queryRunID
	}
	if queryRunID != "" && queryRunID != bodyRunID {
		s.agentLifecycleLog.Warn("Agent start: runId query parameter and body differ; using the body's",
			"agent_id", id, "project_id", projectID, "query_run_id", queryRunID, "body_run_id", bodyRunID)
	}
	return bodyRunID
}

// resolvedStopRef is the runtime entry a broker stop acts on. When the
// target is the matched entry's container, it is that entry as an
// operation ID (AgentOperationID: namespace/pod for a Kubernetes entry),
// with the entry's run; otherwise it is the bare target with no run, so
// another entry's namespace or run is never applied. Both callers,
// stopAgent and restartAgent's stop leg, pass it to Manager.StopTarget, so
// the resolved entry is stopped without re-resolving by name.
//
// A legacy entry with no run label carries requestRunID instead (empty for
// a legacy stop, or for a restart whose hub sent no previous run ID), as
// deleteRunRef does for a run-scoped delete. A run-scoped stop therefore acts
// on an unlabelled pod
// exactly as a run-scoped delete does: the pod matches by name (a legacy
// pod predates run IDs), and the runtime's run-checked path still applies,
// so a pod recreated by another run after the lookup is left alone with
// ErrRunMismatch rather than stopped by name: by its run label when it was
// replaced before the runtime read it, or by the UID precondition when it
// was replaced between the runtime's read and delete.
func resolvedStopRef(target string, m agentMatch, requestRunID string) scionrt.RunRef {
	ref := scionrt.RunRef{ID: target}
	if m.containerID == target {
		// The target as an operation ID (namespace-qualified with the
		// matched entry's namespace for a pod listed outside the runtime's
		// default namespace, GoogleCloudPlatform/scion#2515), and its run.
		e := m.entry
		e.ContainerID = target
		ref.ID = scionrt.AgentOperationID(e)
		ref.RunID = m.entry.RunID
		if ref.RunID == "" {
			ref.RunID = requestRunID
		}
	}
	return ref
}

// reportRuntimePanic is deferred by startAgent and restartAgent just before
// their first runtime call. A panic from that point on may follow a runtime
// action (restart's stop, or part of Manager.Start), so it is answered like
// a failed Manager.Start, with startFailureDetails, rather than by the
// recovery middleware's generic error, which carries no start marker.
func (s *Server) reportRuntimePanic(ctx context.Context, w http.ResponseWriter, mgr agent.Manager, id, projectID, runID, op string) {
	p := recover()
	if p == nil {
		return
	}
	s.agentLifecycleLog.Error("Agent "+op+" panicked",
		"agent_id", id, "panic", p, "stack", string(debug.Stack()))
	details := s.panicFailureDetails(ctx, mgr, id, projectID, runID)
	writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError,
		runtimeOpError(op, fmt.Errorf("panic: %v", p)).Error(), details)
}

// panicFailureDetails is startFailureDetails for reportRuntimePanic. The
// runtime that panicked may panic again while it is re-listed for the
// current run; that panic is recovered here and the details fall back to
// startAttemptedDetails, so the startAttempted marker is still sent.
func (s *Server) panicFailureDetails(ctx context.Context, mgr agent.Manager, id, projectID, runID string) (details map[string]interface{}) {
	defer func() {
		if p := recover(); p != nil {
			s.agentLifecycleLog.Error("Agent start failure: re-listing the runtime panicked",
				"agent_id", id, "panic", p)
			details = startAttemptedDetails(runID)
		}
	}()
	return s.startFailureDetails(ctx, mgr, id, projectID, runID)
}

func (s *Server) restartAgent(w http.ResponseWriter, r *http.Request, id, projectID string) {
	// Refused while the broker drains for shutdown, before the start is
	// tracked or registered (design wave 3 §1 C-e).
	if s.refuseIfDraining(w, "restart", id) {
		return
	}
	// Refused while the broker has no usable project storage settings,
	// before any tracker, registration or file work.
	if s.refuseIfStorageInvalid(w, "restart", id) {
		return
	}
	// Refused while a move-bundle job (export or import) is running for this
	// agent, before tracking or launching a container concurrently with
	// tar/upload or extraction (ptone/scion#10733).
	if s.refuseIfMoveBundleJobRunning(w, "restart", id, projectID) {
		return
	}
	// Refused while the agent's running container is held unverified due to a
	// missing host bind mount source (ptone/scion#7171).
	if s.refuseIfMountsUnverified(w, "restart", id, projectID) {
		return
	}
	// Tracked until the start leg, including Run's deferred cleanup, has
	// returned, with its run from the runId query parameter as on start.
	queryRunID := r.URL.Query().Get("runId")
	ctx, finishTracked := s.startsInFlight.beginRun(r.Context(), launchKey{ProjectID: projectID, Slug: id}, queryRunID)
	defer finishTracked()
	// Refused while a purge of the agent's retained files runs here
	// (ptone/scion#4744); registered until this handler returns.
	releaseProvision, provisionOK := s.retainedPurges.beginProvision(launchKey{ProjectID: projectID, Slug: id})
	if !provisionOK {
		s.agentLifecycleLog.Info("Agent restart refused: a removal of the agent's retained files is in progress",
			"agent_id", id, "project_id", projectID, "run_id", queryRunID)
		RetainedPurgeInProgress(w, "restart")
		return
	}
	defer releaseProvision()

	// Read optional resolvedEnv from request body (hub sends fresh auth token)
	var restartReq struct {
		ResolvedEnv        map[string]string      `json:"resolvedEnv"`
		EnvClassifications map[string]api.EnvKind `json:"envClassifications,omitempty"`
		HubVersion         string                 `json:"hubVersion,omitempty"`
		HubCapabilities    []string               `json:"hubCapabilities,omitempty"`
		// HubEndpoint, UserID, ProvisionCredentials, and PreResolvedSkills
		// mirror the same fields on the start path (#1960): they let a
		// re-provision reached via restart resolve required skills exactly
		// as create does instead of failing closed.
		HubEndpoint          string                           `json:"hubEndpoint,omitempty"`
		UserID               string                           `json:"userId,omitempty"`
		ProvisionCredentials map[string]string                `json:"provisionCredentials,omitempty"`
		PreResolvedSkills    *hubclient.ResolveSkillsResponse `json:"preResolvedSkills,omitempty"`
		// RunID is the hub-minted identity of the run this restart starts
		// (ptone/scion#2550); see CreateAgentRequest.RunID.
		RunID string `json:"runId,omitempty"`
		// PreviousRunID is the run identity the hub expects this restart's
		// stop leg to replace (ptone/scion#3673). Empty keeps name-scoped
		// stop behaviour for compatibility with older hubs or agents without
		// a recorded run ID.
		PreviousRunID string `json:"previousRunId,omitempty"`
		// NoAuth mirrors the same field on the start path.
		NoAuth bool `json:"noAuth,omitempty"`
		// GitHubTokenInstallationOnly mirrors CreateAgentRequest.GitHubTokenInstallationOnly.
		GitHubTokenInstallationOnly bool `json:"githubTokenInstallationOnly,omitempty"`
		// GitHubInstallationID mirrors CreateAgentRequest.GitHubInstallationID.
		GitHubInstallationID int64 `json:"githubInstallationId,omitempty"`
		// GitSSH mirrors CreateAgentRequest.GitSSH.
		GitSSH *api.ProvisionGitSSH `json:"git_ssh,omitempty"`
		// TemplateName mirrors the same field on the start path.
		TemplateName string `json:"templateName,omitempty"`
		// Profile mirrors the same field on the start path.
		Profile *string `json:"profile,omitempty"`
		// HubAgentDefaults mirrors the same field on the start path.
		HubAgentDefaults *api.HubAgentDefaults `json:"hubAgentDefaults,omitempty"`
		// TelemetryPolicy mirrors the same field on the start path.
		TelemetryPolicy *bool `json:"telemetryPolicy,omitempty"`
		// ExpectedRuntimeTargetID mirrors the same field on the start path.
		ExpectedRuntimeTargetID string `json:"expectedRuntimeTargetId,omitempty"`
		// Persistence mirrors the same field on the start path.
		Persistence api.Persistence `json:"persistence,omitempty"`
		// Image mirrors the same field on the start path: the user's
		// explicit image, applied as the top tier (ptone/scion#1799).
		Image string `json:"image,omitempty"`
		// SharedWorkspace mirrors the start path's field, so a restart of a
		// shared-workspace agent resolves the agent's state from the same
		// broker-side external root as its start (ptone/scion#1799).
		SharedWorkspace bool `json:"sharedWorkspace,omitempty"`
		// The fields below mirror the same fields on the start path
		// (ptone/scion#2157): the project the agent belongs to, its harness
		// config, shared dirs, workspace-recreation inputs and template
		// identity. With them a restart no longer depends on finding the
		// agent's container to learn its project, and can recreate a
		// workspace the runtime did not keep. An older Hub sends none of
		// them; the restart then resolves the project from the container
		// as before.
		ProjectPath          string              `json:"projectPath,omitempty"`
		ProjectSlug          string              `json:"projectSlug,omitempty"`
		PreviousProjectIDs   []string            `json:"previousProjectIds,omitempty"`
		HarnessConfig        string              `json:"harnessConfig,omitempty"`
		HarnessConfigID      string              `json:"harnessConfigId,omitempty"`
		HarnessConfigHash    string              `json:"harnessConfigHash,omitempty"`
		SharedDirs           []api.SharedDir     `json:"sharedDirs,omitempty"`
		SharedWorkspaceClone *api.GitCloneConfig `json:"sharedWorkspaceClone,omitempty"`
		GitClone             *api.GitCloneConfig `json:"gitClone,omitempty"`
		Branch               string              `json:"branch,omitempty"`
		WorkspaceMode        string              `json:"workspaceMode,omitempty"`
		TemplateID           string              `json:"templateId,omitempty"`
		TemplateHash         string              `json:"templateHash,omitempty"`
		// ResolvedSecrets mirrors the start path's field: the type-aware
		// secrets the Hub resolved for this restart, handled exactly as on
		// start (buildStartContext). An older Hub sends none.
		ResolvedSecrets []api.ResolvedSecret `json:"resolvedSecrets,omitempty"`
		// InlineConfig mirrors the start path's field (ptone/scion#6780):
		// applied inline config edits, including cleared_fields and
		// changed_fields. An older Hub sends none.
		InlineConfig *api.ScionConfig `json:"inlineConfig,omitempty"`
		// PriorStatus mirrors the start path's field (ptone/scion#8900).
		PriorStatus *api.PriorStatus `json:"priorStatus,omitempty"`
		// InitFirewall carries the hub's operator-authoritative egress firewall policy.
		InitFirewall *RemoteInitFirewall   `json:"initFirewall,omitempty"`
		AppSnapshot  *api.AppSnapshotMount `json:"appSnapshot,omitempty"`
		// GatherEnv asks the broker to evaluate required env completeness and
		// return 202 EnvRequirementsResponse when required keys are missing,
		// before stopping the running container or mutating scion-agent.json
		// (ptone/scion#6101).
		GatherEnv bool `json:"gatherEnv,omitempty"`
		// AvailableAsNeededKeys lists authorized as_needed env/secret target
		// names the Hub can resolve in pass 2, for broker auth auto-detection.
		AvailableAsNeededKeys []string `json:"availableAsNeededKeys,omitempty"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := readJSONWithLimit(w, r, defaultMaxJSONBodyBytes, &restartReq); err != nil {
			if isMaxBytesError(err) {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", defaultBodyTooLargeMsg, nil)
				return
			}
			if s.isFlat() {
				BadRequest(w, "Invalid request body: "+err.Error())
				return
			}
			s.agentLifecycleLog.Debug("No resolvedEnv in restart request body (ignoring decode error)", "agent_id", id, "error", err)
		}
	}
	// As on start: the template name must be a template slug or ID.
	if !requestTemplateAllowed(restartReq.TemplateName) {
		ValidationError(w, requestTemplateRefusal, nil)
		return
	}
	hubInitFirewall, fwErr := s.validateHubInitFirewall(restartReq.InitFirewall)
	if fwErr != nil {
		ValidationError(w, "invalid initFirewall: "+fwErr.Error(), nil)
		return
	}
	// Checked before the stop leg and any runtime call, as on start.
	if refusal := s.expectedTargetRefusal(restartReq.ExpectedRuntimeTargetID, false); refusal != nil {
		refusal.write(w)
		return
	}
	// Record the run this restart starts on the tracked start, so a
	// run-scoped stop for another run leaves it alone (ptone/scion#2550).
	s.startsInFlight.setRunID(ctx, s.trackedStartRunID(id, projectID, queryRunID, restartReq.RunID))
	s.pendingResume.drop(pendingResumeKey(id, projectID))

	// Inject skill resolver from Hub connection for skill provisioning, same
	// as createAgent/startAgent (#1960).
	ctx = s.attachSkillResolver(ctx, r, skillResolverInputs{
		HubEndpoint:          restartReq.HubEndpoint,
		ResolvedEnv:          restartReq.ResolvedEnv,
		ProvisionCredentials: restartReq.ProvisionCredentials,
		PreResolvedSkills:    restartReq.PreResolvedSkills,
		ProjectID:            projectID,
		UserID:               restartReq.UserID,
		GitHubInstallationID: restartReq.GitHubInstallationID,
	})
	ctx = withStartHubAgentDefaults(ctx, restartReq.HubAgentDefaults)

	// Look up the agent with the same project-scoped search across every
	// runtime this broker has that the stop below uses, and read its name
	// and project path from the matched entry; the project path is what
	// lets the runtime resolution below read the agent's project settings
	// and saved profile. A lookup error leaves the agent unresolved here and
	// is reported where the stop target is resolved, after the
	// runtime checks.
	agentName := id
	var projectPath string
	var match agentMatch
	var matchErr error
	if restartReq.PreviousRunID != "" {
		match, matchErr = s.lookupAgentMatchForRun(ctx, id, projectID, restartReq.PreviousRunID)
	} else {
		match, matchErr = s.lookupAgentMatch(ctx, id, projectID)
		if own := s.ownRuntimeFor(ctx); own != nil && errors.Is(matchErr, ErrAgentNotFound) {
			// Restart starts the agent in the runtime its saved profile selects
			// now, which can differ from the one it is running in (the
			// profile's runtime or namespace was changed). If the agent's own
			// runtime holds no container for it, search the other registered
			// runtimes (previousRuntimeMatch), so the stop below reaches a
			// container left in a previous runtime instead of leaving it running
			// beside the new one.
			match, matchErr = s.previousRuntimeMatch(ctx, own, id, projectID, match, matchErr,
				"Restart: runtime list failed while searching the other runtimes; skipped")
		}
	}
	if match.matched {
		if match.containerID != "" {
			if s.refuseIfContainerMountsUnverified(w, "restart", runtimeNameForMatch(match, nil), match.containerID, id, projectID) {
				return
			}
		}
		if match.entry.Name != "" {
			agentName = match.entry.Name
		}
		projectPath = match.entry.ProjectPath
	}
	// A project the Hub names outranks the one recovered from the
	// container, as on start: the container's recorded path is the
	// project's .scion directory and is used only when the request names
	// no project.
	projectPathFromContainer := projectPath != ""
	restartProjectSlug, restartHubGlobalProject := splitHubGlobalSlug(restartReq.ProjectPath, restartReq.ProjectSlug)
	if restartReq.ProjectPath != "" || restartProjectSlug != "" {
		// Only when the request names a project: a non-empty project ID
		// must then be a single path element, the check startAgent applies
		// to every request. A restart that names no project (an older Hub)
		// is not checked here, as before.
		if projectID != "" && !isSingleCleanPathElement(projectID) {
			BadRequest(w, "invalid projectId")
			return
		}
		projectPath = restartReq.ProjectPath
		projectPathFromContainer = false
	}
	restartCfg := restartAgentConfig(restartReq.ProjectPath != "" || restartReq.ProjectSlug != "",
		restartReq.HarnessConfig, restartReq.HarnessConfigID, restartReq.HarnessConfigHash,
		restartReq.SharedDirs, restartReq.SharedWorkspace, restartReq.SharedWorkspaceClone, restartReq.GitClone, restartReq.Branch)
	// The runtime the stop below acts on. Without a saved profile the start
	// is pinned to it rather than to the project's active profile, so a
	// restart does not stop the agent on one runtime and start it on
	// another.
	var pin pinnedRuntime
	if matchErr == nil && match.containerID != "" && match.manager != nil {
		pin = s.restartPin(match)
	}

	// A flat instance's ownership mirror installed by buildStartContext is
	// released when this request ends unless Start consumed it
	// (ptone/scion#3274).
	var sc *startContext
	defer func() {
		if sc != nil {
			s.releaseOwnedMirror(sc.Opts.RunID, sc.ownedStart)
			s.retireEmptyOwnedStart(sc.ownedStart)
		}
	}()
	restartAgentID := restartReq.ResolvedEnv["SCION_AGENT_ID"]
	if restartAgentID == "" {
		restartAgentID = r.URL.Query().Get(api.AgentIDQueryParam)
	}
	sc, err := s.buildStartContext(ctx, startContextInputs{
		Name: agentName,
		// The Hub UUID, as on start: a worktree-per-agent restart resolves
		// this agent's own worktree from it.
		AgentID:                     restartAgentID,
		ProjectPath:                 projectPath,
		ProjectPathFromContainer:    projectPathFromContainer,
		ProjectSlug:                 restartProjectSlug,
		HubGlobalProject:            restartHubGlobalProject,
		PreviousProjectIDs:          restartReq.PreviousProjectIDs,
		Config:                      restartCfg,
		InlineConfig:                restartReq.InlineConfig,
		SharedDirs:                  restartReq.SharedDirs,
		AppSnapshot:                 restartReq.AppSnapshot,
		WorkspaceMode:               restartReq.WorkspaceMode,
		HubEndpoint:                 restartReq.HubEndpoint,
		ResolvedEnv:                 restartReq.ResolvedEnv,
		EnvClassifications:          restartReq.EnvClassifications,
		HubVersion:                  restartReq.HubVersion,
		HubCapabilities:             restartReq.HubCapabilities,
		ResolvedSecrets:             restartReq.ResolvedSecrets,
		NoAuth:                      restartReq.NoAuth,
		RunID:                       restartReq.RunID,
		SharedWorkspace:             restartReq.SharedWorkspace,
		HubProfile:                  restartReq.Profile,
		Persistence:                 restartReq.Persistence,
		TemplateName:                restartReq.TemplateName,
		TelemetryPolicy:             restartReq.TelemetryPolicy,
		InitFirewall:                hubInitFirewall,
		TemplateID:                  restartReq.TemplateID,
		TemplateHash:                restartReq.TemplateHash,
		GitHubTokenInstallationOnly: restartReq.GitHubTokenInstallationOnly,
		GitSSH:                      restartReq.GitSSH,
		// The Hub-supplied project ID (the request's projectId) locates a
		// shared-workspace agent's broker-side external state root, as on
		// start; never the project-id marker inside the workspace.
		ProjectID:     projectID,
		HTTPRequest:   r,
		Operation:     opHTTPRestart,
		PinnedRuntime: pin,
		// The Hub injects the agent's immutable ID into every restart's
		// resolved env (DispatchAgentRestart → buildStartEnv); a flat
		// instance records ownership under it.
		OwnershipAgentID: restartReq.ResolvedEnv["SCION_AGENT_ID"],
	})
	if err != nil {
		if isProfileUnresolvedError(err) {
			s.writeStartProfileUnresolved(ctx, w, err, id, projectID)
			return
		}
		s.writeStartContextError(w, err, "restart agent", "agent_id", id)
		return
	}
	opts := sc.Opts
	if restartReq.Image != "" {
		opts.Image = restartReq.Image
	}

	// Once ProjectPath is resolved, confirm agentName's agent directory
	// resolves under this project's agents root before any file read/write
	// (checkRestartLegacyPlacement, applyInlineConfigUpdate, ProvisionedProfile),
	// matching startAgent.
	if opts.ProjectPath != "" {
		if projectDir, dirErr := config.GetResolvedProjectDir(opts.ProjectPath); dirErr == nil {
			if _, containErr := agent.CheckAgentDirContained(projectDir, agentName, restartReq.SharedWorkspace); containErr != nil {
				trace.SpanFromContext(ctx).SetStatus(codes.Error, containErr.Error())
				ValidationError(w, "agent id resolves outside the project's agent directory", nil)
				return
			}
		}
	}

	// Resolve the profile as on start (provisioned, else Hub-sent; see
	// runtimeClassificationProfile), re-resolve the manager against it, and
	// re-run the hub-default-passthrough downgrade and the Kubernetes/block
	// rejection against this later, authoritative resolution — before the
	// stop below, a real side effect. A rejection here must leave the agent
	// exactly as it was; running this after the stop would return 400 with
	// the agent already stopped. See the identical re-check and comment in
	// startAgent.
	runtimeOpts, provisioned, provErr := runtimeSelectionOpts(opts, agentName, true, s.startProfileSource(opts, agentName, restartReq.Profile))
	if provErr != nil {
		s.writeImageProvenanceError(w, provErr, "restart agent", id)
		return
	}
	if !s.isFlat() {
		opts.Profile = runtimeOpts.Profile
	}
	// As in startAgent, an unresolvable saved profile fails before the
	// stop below instead of falling back to the default runtime.
	res, err := s.resolveExistingAgentManager(runtimeOpts, existingAgentProfileResolution(runtimeOpts.Profile, provisioned), pin)
	res = res.forExistingAgent(id)
	mgr, resolvedRuntimeType := res.Manager, res.RuntimeType
	if err != nil {
		s.writeStartProfileUnresolved(ctx, w, err, id, projectID)
		return
	}
	recheckHubDefaultPassthrough(opts.Env, sc.EnvClassifications, resolvedRuntimeType)
	if sce := rejectKubernetesAssignRuntimeChange(runtimeOpts, sc.AssignSelection, resolvedRuntimeType, func() dispatchProfileSelection {
		return s.resolveDispatchProfileSelection(runtimeOpts)
	}); sce != nil {
		s.writeStartContextError(w, sce, "restart agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	if sce := rejectKubernetesBlockRuntimeChange(runtimeOpts, sc.BlockSelection, resolvedRuntimeType, func() dispatchProfileSelection {
		return s.resolveDispatchProfileSelection(runtimeOpts)
	}); sce != nil {
		s.writeStartContextError(w, sce, "restart agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	if sce := rejectCloudRunIdentityRuntimeChange(ctx, runtimeOpts, sc.CloudRunSelection, resolvedRuntimeType, func() dispatchProfileSelection {
		return s.resolveDispatchProfileSelection(runtimeOpts)
	}, s.pinnedCloudRunEntry(runtimeOpts, pin)); sce != nil {
		s.writeStartContextError(w, sce, "restart agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	// Belt and braces: the preliminary classification (buildStartContext)
	// must agree with this authoritative runtime; the specific rejections
	// above report their own, more actionable errors first.
	if sce := rejectRuntimeClassificationMismatch(sc.RuntimeType, resolvedRuntimeType); sce != nil {
		s.writeStartContextError(w, sce, "restart agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	// As on start: checked before the stop below, so a refused restart
	// leaves the running agent alone.
	if err := s.checkNFSMountFlagsForStart(ctx, id, opts.ProjectPath, resolvedRuntimeType); err != nil {
		trace.SpanFromContext(ctx).SetStatus(codes.Error, "NFS workspace storage is not available: "+err.Error())
		writeError(w, http.StatusServiceUnavailable, "nfs_unavailable",
			"NFS workspace storage is not available: "+err.Error(), nil)
		return
	}

	// Harness-config policy gate: runs on create, start and restart against
	// the single hydrated harness-config launch will use (opts, as built by
	// buildStartContext above), before the stop below.
	if d := s.enforceHarnessConfigPolicy(harnessPolicyInputForStart(opts, agentName)); !d.OK {
		trace.SpanFromContext(ctx).SetStatus(codes.Error, d.detail())
		s.writeHarnessPolicyRefusal(w, d, "restart agent", id, nil)
		return
	}

	// Kubernetes placement defaults for the runtime the restart starts on,
	// and the agent's persisted kubernetes block, checked before this
	// endpoint's stop: a refusal here leaves the agent running. (A restart
	// the hub performs as its own stop followed by a start reaches the start
	// handler, whose refusal leaves the agent stopped.)
	rp, perr := s.placementForStart(ctx, res, opts.ProjectPath)
	if perr == nil {
		perr = s.checkRestartLegacyPlacement(agentName, opts.ProjectPath, restartReq.InlineConfig, restartReq.SharedWorkspace, rp)
	}
	if perr != nil {
		trace.SpanFromContext(ctx).SetStatus(codes.Error, perr.Error())
		s.writeStartContextError(w, perr, "restart agent", "agent_id", id, "runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile)
		return
	}
	opts.ResolvedPlacement, opts.PlacementResolved = rp, true

	// No volume in the Hub's inline config may reach a Runtime Broker
	// control path or use an unsupported volume type, and on a hosted broker
	// member-written inline config may not name host resources; refused
	// before this endpoint's stop so a refusal leaves the agent running
	// (matching startAgent).
	if restartReq.InlineConfig != nil {
		if err := checkRequestVolumes(resolvedRuntimeType, restartReq.InlineConfig.Volumes); err != nil {
			trace.SpanFromContext(ctx).SetStatus(codes.Error, volumeRefusalCode(err))
			writeControlPathRefusal(w, err)
			return
		}
		if err := s.checkHostedRequestConfig(func() string { return resolvedRuntimeType }, restartReq.InlineConfig); err != nil {
			trace.SpanFromContext(ctx).SetStatus(codes.Error, hostedguard.ErrorCode)
			writeHostedConfigRefusal(w, err)
			return
		}
	}

	// A profile (or its runtime entry) that still carries a removed storage
	// override is refused before this endpoint's stop, with the profile the
	// start resolved above: the refusal leaves the agent running
	// (ptone/scion#6371). Manager.Start repeats the check as a backstop.
	if err := agent.CheckProfileStorageRefusal(ctx, opts.Profile); err != nil {
		if se, ok := storageMigrationRequiredFrom(err); ok {
			trace.SpanFromContext(ctx).SetStatus(codes.Error, ErrCodeStorageMigrationRequired)
			s.writeStorageMigrationRequired(w, se, "restart agent", id, nil)
			return
		}
	}

	// Live env-gather evaluation (ptone/scion#6101): runs after all pre-stop
	// admission guards and BEFORE stopMgr.StopTarget so a gather response or
	// missing-env failure leaves the running container untouched.
	if restartReq.GatherEnv && !restartReq.NoAuth {
		envResp, gatherErr := s.evaluateStartEnvGather(ctx, startEnvGatherInput{
			AgentID:               agentName,
			ProjectID:             projectID,
			ProjectPath:           opts.ProjectPath,
			Profile:               opts.Profile,
			RuntimeType:           resolvedRuntimeType,
			SharedWorkspace:       opts.SharedWorkspace,
			NoAuth:                restartReq.NoAuth,
			AvailableAsNeededKeys: restartReq.AvailableAsNeededKeys,
			ResolvedEnv:           opts.Env,
			ResolvedSecrets:       opts.ResolvedSecrets,
			InlineConfig:          opts.InlineConfig,
			HarnessConfig:         restartReq.HarnessConfig,
			HarnessConfigID:       restartReq.HarnessConfigID,
			HarnessConfigHash:     restartReq.HarnessConfigHash,
			TemplateName:          restartReq.TemplateName,
			TemplateID:            restartReq.TemplateID,
			TemplateHash:          restartReq.TemplateHash,
			StartOpts:             opts,
		})
		if gatherErr != nil {
			if re, ok := hostedConfigRefusalFrom(gatherErr); ok {
				trace.SpanFromContext(ctx).SetStatus(codes.Error, hostedguard.ErrorCode)
				writeHostedConfigRefusalDetails(w, re, nil)
				return
			}
			if errors.Is(gatherErr, config.ErrAgentStateDirUnavailable) {
				trace.SpanFromContext(ctx).SetStatus(codes.Error, gatherErr.Error())
				writeError(w, http.StatusConflict, ErrCodeConflict, gatherErr.Error(), nil)
				return
			}
			trace.SpanFromContext(ctx).SetStatus(codes.Error, gatherErr.Error())
			RuntimeError(w, gatherErr.Error())
			return
		}
		if envResp != nil && len(envResp.Needs) > 0 {
			writeJSON(w, http.StatusAccepted, *envResp)
			return
		}
	}

	// Stop then start — tolerate only "already stopped / not found" stop
	// errors; any other stop failure aborts the restart so we never start a
	// new run on top of an un-stopped one (ptone/scion#3063).
	// When PreviousRunID is set (ptone/scion#3673), the lookup above was
	// run-scoped and we never fall back to the bare slug when nothing of
	// that run was found.
	var stopTarget string
	var stopMgr agent.Manager
	err = nil
	if restartReq.PreviousRunID == "" || match.containerID != "" || (matchErr != nil && !errors.Is(matchErr, ErrAgentNotFound)) {
		stopTarget, stopMgr, err = s.projectScopedTargetFrom(ctx, id, projectID, match, matchErr)
	}
	if err != nil {
		// Another run already holds the agent's name: abort without stopping
		// it or starting a new run on top of it (ptone/scion#3673).
		var otherRuns *otherRunsHoldNameError
		if errors.As(err, &otherRuns) {
			s.agentLifecycleLog.Warn("Restart: another run holds the agent name, aborting restart",
				"agent_id", id, "project_id", projectID,
				"previous_run_id", restartReq.PreviousRunID, "current_run_id", otherRuns.currentRunID)
			trace.SpanFromContext(ctx).SetStatus(codes.Error, scionrt.ErrRunConflict.Error())
			var details map[string]interface{}
			if otherRuns.currentRunID != "" {
				details = map[string]interface{}{api.BrokerErrorDetailCurrentRunID: otherRuns.currentRunID}
			}
			writeError(w, http.StatusConflict, ErrCodeConflict, scionrt.ErrRunConflict.Error(), details)
			return
		}
		// A lookup error other than "not found" must abort the restart
		// without starting a second container — otherwise a runtime hiccup
		// during the stop-target lookup would leave two containers running
		// for the same agent.
		if errors.Is(err, ErrAgentListUnavailable) {
			AgentLookupUnavailable(w, err, id, "restart", "")
			return
		}
		s.writeRuntimeOpError(w, ctx, "restart agent", err, "agent_id", id, "project_id", projectID)
		return
	}
	// From here on the restart touches the runtime (the stop, then the
	// start), so a panic is reported as an attempted start.
	defer s.reportRuntimePanic(ctx, w, mgr, id, projectID, opts.RunID, "restart agent")
	// An empty target means the agent isn't present in this project — skip the
	// stop (don't risk stopping a same-slug agent in another project) and let
	// the start below create it.
	if stopTarget == "" {
		// Before treating an unresolved target as absent and starting a fresh
		// container/actor, fail closed with 409 agent_identity_unknown if a
		// runtime restart left record-less actors in this project's scope
		// (RecordlessActorProber). With unique UUID-based actor names, Run
		// would otherwise mint a second actor alongside the pre-restart one
		// instead of colliding with AlreadyExists.
		_, mgrIsProber := managerRuntimeOf(mgr).(scionrt.RecordlessActorProber)
		if projectID != "" && (s.hasRecordlessProber() || mgrIsProber) {
			probeManagers := s.allManagers(ctx)
			if mgrIsProber {
				seenMgr := false
				for _, m := range probeManagers {
					if m == mgr {
						seenMgr = true
						break
					}
				}
				if !seenMgr {
					probeManagers = append(probeManagers, mgr)
				}
			}
			scope, recordless, perr := recordlessActorProbe(ctx, probeManagers, projectID)
			if perr != nil {
				trace.SpanFromContext(ctx).SetStatus(codes.Error, perr.Error())
				s.agentLifecycleLog.Warn("Restart: record-less actor probe failed",
					"agent_id", id, "project_id", projectID, "error", perr)
				RuntimeError(w, "Failed to restart agent")
				return
			}
			if len(recordless) > 0 {
				bodyMsg := fmt.Sprintf("%d actor(s) with no runtime-process record after a runtime restart; agent identity unknown; operator cleanup required", len(recordless))
				s.agentLifecycleLog.Warn("Restart: agent identity unknown after a runtime process restart",
					"agent_id", id, "project_id", projectID, logKeyRuntimeScope, scope, "recordless_actors", recordless, "error", bodyMsg)
				AgentIdentityUnknown(w, bodyMsg)
				return
			}
		}
		s.agentLifecycleLog.Warn("Restart: agent not found in project, proceeding with start", "agent_id", id)
	} else if err := stopMgr.StopTarget(ctx, resolvedStopRef(stopTarget, match, restartReq.PreviousRunID)); err != nil {
		if isContainerStopTolerable(err) {
			s.agentLifecycleLog.Warn("Restart: stop target not found or already stopped, proceeding with start", "agent_id", id, "error", err)
		} else if errors.Is(err, scionrt.ErrRunMismatch) {
			s.agentLifecycleLog.Warn("Restart: stop target belongs to another run, aborting restart",
				"agent_id", id, "project_id", projectID, "previous_run_id", restartReq.PreviousRunID, "error", err)
			trace.SpanFromContext(ctx).SetStatus(codes.Error, scionrt.ErrRunConflict.Error())
			var details map[string]interface{}
			if current, ok := s.currentRunID(ctx, stopMgr, id, projectID); ok && current != "" {
				details = map[string]interface{}{api.BrokerErrorDetailCurrentRunID: current}
			}
			writeError(w, http.StatusConflict, ErrCodeConflict, scionrt.ErrRunConflict.Error(), details)
			return
		} else {
			s.writeRuntimeOpError(w, ctx, "stop agent before restart", err, "agent_id", id, "project_id", projectID)
			return
		}
	}

	// Apply updated InlineConfig to scion-agent.json after the stop leg
	// succeeds (so a stop failure or run-conflict abort never mutates the
	// config of a still-running container) and before starting
	// (ptone/scion#6780). Using opts.InlineConfig keeps buildStartContext's
	// GitHubTokenInstallationOnly env filtering.
	if opts.InlineConfig != nil && opts.ProjectPath != "" {
		s.applyInlineConfigUpdate(ctx, agentName, opts.ProjectPath, opts.InlineConfig, restartReq.SharedWorkspace)
	}
	// The provision-rendered keys the hub changed or cleared since
	// provisioning: the start leg renders their files again
	// (ptone/scion#3982, ptone/scion#6780).
	opts.RerenderKeys = api.RerenderConfigKeys(opts.InlineConfig)

	// Policy is evaluated where Start resolves the harness-config; that
	// runs after the stop above, so a refusal leaves the agent stopped, as
	// any other start failure after the stop does. The pre-check before
	// the stop refuses the cases visible without Start's resolution.
	opts.PriorStatus = restartReq.PriorStatus
	ctx = s.withHarnessConfigPolicy(ctx)
	agentInfo, err := mgr.Start(ctx, opts)
	err = s.completeOwnedStart(ctx, mgr, opts.RunID, err, true)
	if err != nil {
		if d, ok := harnessPolicyRefusalFrom(err); ok {
			trace.SpanFromContext(ctx).SetStatus(codes.Error, d.detail())
			// Raised from inside Manager.Start, after the stop above:
			// carry the start-attempted details like any other start
			// failure.
			s.writeHarnessPolicyRefusal(w, d, "restart agent", id, s.startFailureDetails(ctx, mgr, id, projectID, opts.RunID))
			return
		}
		restartSkill := skillFailureFrom(err, opts.RunID)
		s.agentLifecycleLog.Error("Agent restart failed", append(append([]any{
			"agent_id", id, "project_id", projectID, "run_id", opts.RunID,
			"runtime", resolvedRuntimeType, "profile", runtimeOpts.Profile},
			failureLogAttrs(err, restartSkill)...), runtimeCauseLogAttrs(err, restartSkill)...)...)
		if restartSkill != nil {
			s.logSkillResolutionFailure(restartSkill,
				"agent_id", id, "project_id", projectID, "run_id", opts.RunID)
		}
		// The stop above and Manager.Start may have acted, so mark the
		// failure for the hub, and report the run the runtime holds now.
		details := s.startFailureDetails(ctx, mgr, id, projectID, opts.RunID)
		if writeVolumeStartRefusal(w, err, details) {
			return
		}
		if ue, ok := unusableProvisionerFrom(err); ok {
			s.writeUnusableProvisioner(w, ue, "restart agent", id, details)
			return
		}
		if re, ok := hostedConfigRefusalFrom(err); ok {
			writeHostedConfigRefusalDetails(w, re, details)
			return
		}
		if pe, ok := agentPolicyErrorFrom(err); ok {
			writeAgentPolicyRefused(w, pe, "restart agent", details)
			return
		}
		if msg, ok := agent.HostNetworkRefusalMessage(err); ok {
			writeAgentPolicyRefusedMessage(w, msg, "restart agent", details)
			return
		}
		if wsReason, ok := workspaceNotPermittedFrom(err); ok {
			writeWorkspaceNotPermitted(w, wsReason, details)
			return
		}
		if se, ok := storageMigrationRequiredFrom(err); ok {
			s.writeStorageMigrationRequired(w, se, "restart agent", id, details)
			return
		}
		// As on create (ptone/scion#7103); logged above.
		if re, ok := resourceLimitsErrorFrom(err); ok {
			writeResourceLimitsRefused(w, re, "restart agent", details)
			return
		}
		if ie, ok := imageDigestErrorFrom(err); ok {
			writeImageDigestRefused(w, ie, "restart agent", details)
			return
		}
		if genericCmdMsg, ok := genericCommandErrorFrom(err); ok {
			writeGenericCommandRefused(w, "restart agent", genericCmdMsg, details)
			return
		}
		if tpe, ok := templatePreflightErrorFrom(err); ok {
			writeTemplatePreflightError(w, "restart agent", tpe, details)
			return
		}
		// Start can re-provision the agent: a required skill reference that
		// cannot be resolved gets the same typed response as on start, and
		// is checked before the "not found" text match so a skill cause
		// is not reported as a missing agent.
		var skillErr *agent.SkillResolutionError
		if errors.As(err, &skillErr) {
			skillResolutionFailedWithDetails(w, skillErr, restartSkill.ref, details)
			return
		}
		if writeGitConfigRefusal(w, err, details) {
			return
		}
		if errors.Is(err, agent.ErrProjectPathNotInitialized) {
			writeError(w, http.StatusConflict, ErrCodeProjectPathNotInitialized, err.Error(), details)
			return
		}
		if config.IsAgentStateConflict(err) {
			writeError(w, http.StatusConflict, ErrCodeConflict, "Failed to restart agent: "+err.Error(), details)
			return
		}
		if errors.Is(err, agent.ErrProjectShareNotMounted) {
			// As on create: err names the mount point and is logged above.
			writeError(w, http.StatusServiceUnavailable, ErrCodeProjectStorageUnavailable, projectShareNotMountedText(err), details)
			return
		}
		if errors.Is(err, scionrt.ErrImageLacksNetnsSetup) {
			writeError(w, http.StatusUnprocessableEntity, api.LaunchCodeImageLacksNetnsSetup, launchFailureText[api.LaunchCodeImageLacksNetnsSetup], details)
			return
		}
		if errors.Is(err, agent.ErrInvalidMaxDuration) {
			writeError(w, http.StatusUnprocessableEntity, api.LaunchCodeInvalidMaxDuration, launchFailureText[api.LaunchCodeInvalidMaxDuration], details)
			return
		}
		if errors.Is(err, scionrt.ErrSharedDirClaimUnresolved) {
			writeError(w, http.StatusUnprocessableEntity, api.LaunchCodeSharedDirStorageUnconfigured, launchFailureText[api.LaunchCodeSharedDirStorageUnconfigured], details)
			return
		}
		if errors.Is(err, agent.ErrContainerNameInUse) {
			writeError(w, http.StatusConflict, ErrCodeConflict, agent.ErrContainerNameInUse.Error(), details)
			return
		}
		if isRunNameConflict(err) {
			// Another live run holds the agent name, and the runtime
			// deleted nothing of it (ptone/scion#2550). Fixed text: the
			// wrapped error carries identity (see runtimeOpError).
			writeError(w, http.StatusConflict, ErrCodeConflict, scionrt.ErrRunConflict.Error(), details)
			return
		}
		// A template or harness-config the restart's start could not
		// resolve is reported as such, with the same 404 not_found text
		// create uses (notFoundMessage), before the "not found" text match
		// below, which would report the agent itself as missing although
		// it exists (ptone/scion#5433).
		if errors.Is(err, config.ErrHarnessConfigNotFound) || errors.Is(err, config.ErrTemplateNotFound) {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, notFoundMessage("restart agent", err, opts.TemplateName), details)
			return
		}
		if strings.Contains(err.Error(), "not found") {
			writeError(w, http.StatusNotFound, ErrCodeAgentNotFound, "Agent not found", details)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrCodeRuntimeError, runtimeOpError("restart agent", err).Error(), details)
		return
	}

	s.agentLifecycleLog.Info("Agent restarted",
		"agent_id", id, "project_id", agentInfo.ProjectID,
		"name", agentInfo.Name, "slug", agentInfo.Slug,
		"phase", string(state.PhaseRunning),
		"container_status", agentInfo.ContainerStatus)

	s.forceHeartbeatAll("restart", id)

	agentResp := AgentInfoToResponse(*agentInfo)
	if len(sc.Warnings) > 0 {
		agentResp.Warnings = append(agentResp.Warnings, sc.Warnings...)
	}
	writeJSON(w, http.StatusAccepted, CreateAgentResponse{
		Agent:   &agentResp,
		Created: false,
	})
}

// maxBrokerSendMessageBodyBytes bounds POST /api/v1/agents/{id}/message at
// 8 MiB. The Hub decodes user message requests up to 1 MiB and forwards a
// single copy of the rendered text (top-level delivery_text plus metadata-only
// structured_message, without HTML escaping), so signed Hub-to-broker HTTP
// requests fit inside apiclient.MaxSignedRequestBodyBytes (2 MiB) enforced by
// the HMAC middleware, while control-channel frames are capped by the WebSocket
// frame limit. This handler cap bounds unsigned/local requests against
// unbounded reads while accommodating near-limit local/test deliveries.
const maxBrokerSendMessageBodyBytes int64 = 8 << 20

func (s *Server) sendMessage(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx := r.Context()

	ctx, span := tracer.Start(ctx, "broker.message.inject")
	defer span.End()
	span.SetAttributes(attribute.String("scion.agent.id", id))

	if r.Body == nil {
		BadRequest(w, "Invalid request body: empty request body")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBrokerSendMessageBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		if isMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", defaultBodyTooLargeMsg, nil)
			return
		}
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}
	// Raw keystroke delivery through messages has been removed. A request
	// that still carries structured_message.raw (any value, any case) is
	// refused before decoding, so it can never be delivered as an ordinary
	// message and never reaches the agent manager.
	if messages.HasRetiredRawField(body, "structured_message") {
		span.SetStatus(codes.Error, messages.RawInputRemovedCode)
		writeError(w, http.StatusUnprocessableEntity, messages.RawInputRemovedCode,
			messages.RawInputRemovedMessage, map[string]interface{}{
				"ingress":     "broker_message",
				"replacement": "POST /api/v1/agents/{id}/keys",
			})
		return
	}

	var req MessageRequest
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	// Determine the message to deliver.
	// Empty messages (no body) are sent as an empty string, which the agent
	// manager delivers as a plain tmux Enter keypress to trigger confirmations.
	//
	// Phase 9b: when the hub has pre-rendered the delivery envelope,
	// deliver it verbatim. The broker performs no formatting.
	// Preference order:
	//   1. req.DeliveryText (top-level wire field, Phase 9b(i))
	//   2. req.StructuredMessage.DeliveryText (carrier on StructuredMessage)
	//   3. FormatForDelivery(req.StructuredMessage) (legacy fallback)
	//   4. req.Message (plain text fallback)
	var deliveryText string
	if req.DeliveryText != "" {
		deliveryText = req.DeliveryText
	} else if req.StructuredMessage != nil && req.StructuredMessage.DeliveryText != "" {
		deliveryText = req.StructuredMessage.DeliveryText
	} else if req.StructuredMessage != nil {
		sm := req.StructuredMessage
		if sm.StoredMessageID == "" && req.MessageID != "" {
			cp := *sm
			cp.StoredMessageID = req.MessageID
			sm = &cp
		}
		deliveryText = messages.FormatForDelivery(sm)
	} else {
		deliveryText = req.Message
	}

	msgProjectID := projectID
	if msgProjectID == "" {
		msgProjectID = req.ProjectID
	}

	// Refuse message injection/inbox exec while the agent's container is held
	// unverified due to a missing host bind mount source (ptone/scion#7171).
	if s.unverifiedMountTracker().HasAny() {
		if s.refuseIfMountsUnverified(w, "message", id, msgProjectID) {
			return
		}
	}

	// Resolve the correct manager for this agent through the matched lookup
	// (may be on an auxiliary runtime like K8s). On a genuine ErrAgentNotFound
	// we fall back to the default/allowed manager so conduit delivery or
	// manager-side awaiting-session / not-found handling still runs.
	m, lookupErr := s.lookupAgentMatch(ctx, id, msgProjectID)
	if lookupErr != nil && !errors.Is(lookupErr, ErrAgentNotFound) {
		if errors.Is(lookupErr, ErrAgentListUnavailable) {
			AgentLookupUnavailable(w, lookupErr, id, "message", "")
			return
		}
		s.writeRuntimeOpError(w, ctx, "send message to agent", lookupErr, "agent_id", id, "project_id", msgProjectID)
		return
	}
	if s.unverifiedMountTracker().HasAny() {
		rt, target := m.runtime, m.containerID
		if rt != nil && target != "" {
			if s.refuseIfContainerMountsUnverified(w, "message", rt.Name(), target, id, msgProjectID) {
				return
			}
		}
	}

	var mgr agent.Manager
	if m.matched && m.manager != nil {
		mgr = m.manager
	} else {
		mgr, _ = s.fallbackAgentRuntimeTarget(ctx)
	}
	s.enableConduitDelivery(mgr)

	msgCtx := agent.WithDeliveryMessageID(ctx, req.MessageID)
	connName := r.Header.Get("X-Scion-Hub-Connection")
	if req.MessageID != "" {
		projID := projectID
		if projID == "" {
			projID = req.ProjectID
		}
		// Report delivery outcomes back to the hub so the message moves from
		// "dispatched" (Accepted) to "delivered" (with outcome/verified) or
		// "partial" (unconfirmed) (ptone/scion#9015, #4484). AgentManager only
		// invokes this on the exec injection path, never on conduit deliveries
		// which the hub already finalizes directly.
		delivery := hubclient.MessageDelivery{
			MessageID: req.MessageID,
			AgentID:   id,
			ProjectID: projID,
		}
		var deliveryReported atomic.Bool
		msgCtx = agent.WithDeliveryOutcomeHandler(msgCtx, func(res tmuxdeliver.Result) {
			if !deliveryReported.CompareAndSwap(false, true) {
				return
			}
			d := delivery
			d.Outcome = res.Outcome
			d.Stage = res.Stage
			v := res.Verified
			d.Verified = &v
			d.Verify = res.Verify
			d.Attempts = res.Attempts
			go s.reportMessageDelivery(connName, d)
		})
		msgCtx = agent.WithDeliverySuccessHandler(msgCtx, func() {
			if !deliveryReported.CompareAndSwap(false, true) {
				return
			}
			go s.reportMessageDelivery(connName, delivery)
		})
		if !req.Interrupt {
			// Non-interrupt messages are buffered and delivered after this
			// handler has already answered 200. Register a callback so a
			// later delivery failure is reported back to the hub, which
			// then marks the message failed instead of "dispatched" (#1820).
			failure := hubclient.MessageFailure{
				MessageID: req.MessageID,
				AgentID:   id,
				ProjectID: projID,
			}
			msgCtx = agent.WithDeliveryFailureHandler(msgCtx, func(deliveryErr error) {
				f := failure
				switch {
				case errors.Is(deliveryErr, agent.ErrContainerNotRunning):
					f.Code = hubclient.MessageFailureCodeAwaitingSession
					f.Reason = "container_not_running"
				case errors.Is(deliveryErr, agent.ErrHarnessNotReady):
					if errors.Is(deliveryErr, agent.ErrAwaitingSession) {
						f.Code = hubclient.MessageFailureCodeAwaitingSession
					}
					f.Reason = "not_ready"
					var notReadyErr *agent.HarnessNotReadyError
					if errors.As(deliveryErr, &notReadyErr) && notReadyErr.Diag != nil {
						f.ReadyDiag = notReadyErr.Diag
					}
				default:
					if errors.Is(deliveryErr, agent.ErrAwaitingSession) {
						f.Code = hubclient.MessageFailureCodeAwaitingSession
					}
					f.Reason = "broker delivery failed: " + deliveryErr.Error()
				}
				go s.reportMessageFailure(connName, f)
			})
		}
	}
	// Attachments (ptone/scion#4596): their capabilities are redeemed now,
	// at receipt, on a context detached from this request; the files are
	// written into the agent's home right before the text is delivered.
	inbox := s.startInboxDelivery(r.Header.Get("X-Scion-Hub-Connection"), id, req.MessageID, req.AttachmentRetentionDays, req.Attachments)
	if inbox != nil {
		msgCtx = agent.WithPreDelivery(msgCtx, inbox)
	}
	prKey := pendingResumeKey(id, projectID)
	claimedResume, hasClaimedResume := s.pendingResume.take(prKey)
	if hasClaimedResume {
		msgCtx = agent.WithResumeSuffix(msgCtx, claimedResume.wake)
	}
	if err := mgr.Message(msgCtx, id, projectID, deliveryText, req.Interrupt); err != nil {
		if hasClaimedResume {
			s.pendingResume.restore(prKey, claimedResume, s.deliverStandaloneResume)
		}
		if inbox != nil {
			inbox.Discard()
		}
		if req.Interrupt && req.MessageID != "" && errors.Is(err, agent.ErrAwaitingSession) {
			connName := r.Header.Get("X-Scion-Hub-Connection")
			projID := projectID
			if projID == "" {
				projID = req.ProjectID
			}
			failure := hubclient.MessageFailure{
				MessageID: req.MessageID,
				AgentID:   id,
				ProjectID: projID,
				Code:      hubclient.MessageFailureCodeAwaitingSession,
				Reason:    "broker delivery failed: " + err.Error(),
			}
			if errors.Is(err, agent.ErrHarnessNotReady) {
				failure.Reason = "not_ready"
				var notReadyErr *agent.HarnessNotReadyError
				if errors.As(err, &notReadyErr) && notReadyErr.Diag != nil {
					failure.ReadyDiag = notReadyErr.Diag
				}
			}
			if _, held := s.reportMessageFailureSync(connName, failure); held {
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		if errors.Is(err, ErrAgentNotFound) {
			span.SetStatus(codes.Error, err.Error())
			NotFound(w, "Agent")
			return
		}
		s.writeRuntimeOpError(w, ctx, "send message to agent", err, "agent_id", id, "project_id", projectID)
		return
	}
	if hasClaimedResume {
		s.pendingResume.commit(prKey, claimedResume.seq)
	}

	// Log message acceptance. Non-interrupt messages are buffered with a
	// debounce delay before actual tmux delivery, so we log "accepted"
	// rather than "delivered". Interrupt messages bypass the buffer and
	// are delivered immediately.
	logMsg := "message accepted (buffered)"
	if req.Interrupt {
		logMsg = "message delivered (interrupt, unbuffered)"
	}
	// The hub writes the message record; this delivery acknowledgement
	// is a lifecycle entry, so a broker sharing the hub's message log
	// does not list the message twice.
	logAttrs := []any{"agent_id", id, logging.AttrLogKind, logging.LogKindEvent}
	if req.ProjectID != "" {
		logAttrs = append(logAttrs, "project_id", req.ProjectID)
	}
	if req.StructuredMessage != nil {
		logAttrs = append(logAttrs, req.StructuredMessage.LogAttrs()...)
	}
	if s.dedicatedMessageLog != nil {
		s.dedicatedMessageLog.Info(logMsg, logAttrs...)
	} else {
		s.messageLog.Info(logMsg, logAttrs...)
	}

	w.WriteHeader(http.StatusOK)
}

// BrokerInterruptRequest is the JSON payload for POST /api/v1/agents/{id}/interrupt.
type BrokerInterruptRequest struct {
	ProjectID         string `json:"project_id,omitempty"`
	CancelStatusRelay bool   `json:"cancel_status_relay,omitempty"`
}

const maxBrokerInterruptBodyBytes int64 = 4096

func (s *Server) interruptAgent(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx := r.Context()

	ctx, span := tracer.Start(ctx, "broker.agent.interrupt")
	defer span.End()
	span.SetAttributes(attribute.String("scion.agent.id", id))

	var req BrokerInterruptRequest
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxBrokerInterruptBodyBytes)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			if isMaxBytesError(err) {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", defaultBodyTooLargeMsg, nil)
				return
			}
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
		if len(bytes.TrimSpace(body)) > 0 {
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&req); err != nil {
				BadRequest(w, "Invalid request body: "+err.Error())
				return
			}
			if _, err := dec.Token(); !errors.Is(err, io.EOF) {
				BadRequest(w, "Invalid request body: trailing data")
				return
			}
		}
	}

	intProjectID := projectID
	if intProjectID == "" {
		intProjectID = req.ProjectID
	}

	// Refuse interrupt injection while the agent's container is held unverified
	// due to a missing host bind mount source (ptone/scion#7171).
	if s.unverifiedMountTracker().HasAny() {
		if s.refuseIfMountsUnverified(w, "interrupt", id, intProjectID) {
			return
		}
	}

	m, lookupErr := s.lookupAgentMatch(ctx, id, intProjectID)
	if lookupErr != nil && !errors.Is(lookupErr, ErrAgentNotFound) {
		if errors.Is(lookupErr, ErrAgentListUnavailable) {
			AgentLookupUnavailable(w, lookupErr, id, "interrupt", "")
			return
		}
		s.writeRuntimeOpError(w, ctx, "interrupt agent", lookupErr, "agent_id", id, "project_id", intProjectID)
		return
	}
	if s.unverifiedMountTracker().HasAny() {
		rt, target := m.runtime, m.containerID
		if rt != nil && target != "" {
			if s.refuseIfContainerMountsUnverified(w, "interrupt", rt.Name(), target, id, intProjectID) {
				return
			}
		}
	}

	var mgr agent.Manager
	if m.matched && m.manager != nil {
		mgr = m.manager
	} else {
		mgr, _ = s.fallbackAgentRuntimeTarget(ctx)
	}
	s.enableConduitDelivery(mgr)

	if err := mgr.Interrupt(ctx, id, intProjectID, req.CancelStatusRelay); err != nil {
		if errors.Is(err, agent.ErrInterruptUnsupported) {
			span.SetStatus(codes.Error, err.Error())
			writeError(w, http.StatusUnprocessableEntity, "interrupt_unsupported", err.Error(), nil)
			return
		}
		if errors.Is(err, ErrAgentNotFound) {
			span.SetStatus(codes.Error, err.Error())
			NotFound(w, "Agent")
			return
		}
		s.writeRuntimeOpError(w, ctx, "interrupt agent", err, "agent_id", id, "project_id", intProjectID)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// sendKeys is the dedicated broker handler for the agent-keys terminal-
// injection route (POST /api/v1/agents/{id}/keys), frozen by
// .design/agent-keys-contract.md §4. Per decision 1 (Option B), it shares no
// code with sendMessage above: it never constructs or logs a
// StructuredMessage, never calls mgr.Message, and its
// delivery never goes through the message debounce buffer — only the
// dedicated mgr.SendKeys primitive.
//
// id is the agent slug (BrokerRoutePath's "{id}" path segment, resolved the
// same way every other broker route resolves it); projectID is the
// "projectId" query parameter. Both are also carried, redundantly, inside
// the decoded agentkeys.BrokerRequest body (ProjectID) — matching the
// existing MessageAgent convention of duplicating project_id into the body —
// but resolution uses the path/query values, exactly like every other
// broker route, not the body's copy.
func (s *Server) sendKeys(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx := r.Context()

	ctx, span := tracer.Start(ctx, "broker.keys.inject")
	defer span.End()
	span.SetAttributes(attribute.String("scion.agent.slug", id))

	req, ok := readKeysRequest(w, r)
	if !ok {
		span.SetStatus(codes.Error, "invalid keys request body")
		return
	}

	// admittedAt anchors every subsequent audit line's duration, including
	// the validation/scope rejections below — ptone/scion#2184's execution
	// order requires content-free audit on denial/validation paths too,
	// wherever actor/target can already be established, not only on
	// post-admission outcomes.
	admittedAt := time.Now().UTC()

	// Reject malformed/oversized/empty key content before any resolution or
	// dispatch — the AC's "empty/NUL/oversize/invalid shapes never execute".
	// A plain (non-BrokerResult) envelope, at the status the contract's
	// Outcome table assigns the validation failure: neither
	// OutcomeInvalidRequest nor OutcomePayloadTooLarge is broker-assertable
	// (agentkeys.ValidBrokerOutcome), so this is not the broker deciding a
	// keys Outcome — it is the same kind of pre-admission validation
	// rejection the public route also performs, just re-checked here because
	// this handler is itself an execution point, not merely a relay.
	if verr := agentkeys.ValidateKeys(req.Keys); verr != nil {
		outcome := agentkeys.OutcomeInvalidRequest
		status := http.StatusBadRequest
		if ve, ok := agentkeys.AsValidationError(verr); ok {
			outcome = ve.Outcome
			if st, ok := agentkeys.HTTPStatus(ve.Outcome); ok {
				status = st
			}
		}
		span.SetStatus(codes.Error, "invalid keys value")
		s.logKeysOutcome(req, outcome, time.Since(admittedAt))
		writeError(w, status, ErrCodeInvalidRequest, "Invalid keys value", nil)
		return
	}

	// Require authoritative project and agent identity; reject unscoped
	// target fallback (#2193 scope). The query "projectId" is the value
	// every other broker route resolves against (matchesAgent's
	// project-label/field match); the body's project_id must agree with it
	// rather than silently winning on its own — a disagreement here would
	// mean the Hub's routing decision and its own dispatch payload disagree
	// about which project owns the target, which is exactly the ambiguity
	// "reject unscoped target fallback" exists to close, not something to
	// resolve by picking one side. AgentID must also be present: it is the
	// hard identity-binding input SendKeys requires (see
	// agentkeys.BrokerRequest.AgentID's doc comment) and an empty value
	// would default to no binding at all.
	if projectID == "" || req.ProjectID == "" || req.AgentID == "" || projectID != req.ProjectID {
		span.SetStatus(codes.Error, "invalid keys target scope")
		s.logKeysOutcome(req, agentkeys.OutcomeInvalidRequest, time.Since(admittedAt))
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid keys target scope", nil)
		return
	}

	// Admission check: cap the Hub-issued deadline at the frozen admission
	// window (#2193 scope, "Cap admission at 30 seconds/request deadline")
	// and reject an already-expired (or missing/invalid) result before doing
	// any further work — contract §4.2's first enforcement point ("at
	// broker admission"). The broker only ever shrinks this deadline, never
	// extends it (CapExecuteBefore's own contract).
	deadline, capErr := agentkeys.CapExecuteBefore(admittedAt, req.ExecuteBefore, agentkeys.DefaultAdmissionWindow)
	if capErr != nil || !admittedAt.Before(deadline) {
		span.SetStatus(codes.Error, "admission deadline expired")
		s.logKeysOutcome(req, agentkeys.OutcomeKeysUnavailable, time.Since(admittedAt))
		writeKeysResult(w, req.OperationID, agentkeys.OutcomeKeysUnavailable, "admission deadline already passed")
		return
	}

	// Look the agent up in the runtime its saved profile selects first
	// (see ensureAgentOwnRuntime), as handleAgentByID does for the other
	// existing-agent actions.
	ctx = s.ensureAgentOwnRuntime(ctx, id, projectID, r.URL.Query().Get("projectPath"))
	r = r.WithContext(ctx)
	// Target the runtime holding the agent, recorded runtime type first,
	// failing only when no runtime lists it and the recorded type has no
	// manager here (see applyRecordedRuntime).
	// OutcomeKeysUnavailable is broker-assertable at 503: nothing ran.
	rtCtx, recorded, rtErr := s.applyRecordedRuntime(r, id, projectID)
	if rtErr != nil {
		span.SetStatus(codes.Error, "recorded runtime not registered")
		s.logKeysOutcome(req, agentkeys.OutcomeKeysUnavailable, time.Since(admittedAt))
		w.Header().Set("Retry-After", recordedRuntimeRetryAfterSeconds)
		writeKeysResult(w, req.OperationID, agentkeys.OutcomeKeysUnavailable, runtimeNotRegisteredMessage(recorded))
		return
	}
	if want := recordedRuntimeFrom(rtCtx); want != "" {
		ctx = withRecordedRuntime(ctx, want)
	}

	// Refuse terminal keystroke injection while the agent's container is held
	// unverified due to a missing host bind mount source (ptone/scion#7171).
	if s.unverifiedMountTracker().HasAny() {
		if s.refuseIfMountsUnverified(w, "keys", id, projectID) {
			return
		}
		if req.AgentID != "" && req.AgentID != id {
			if s.refuseIfMountsUnverified(w, "keys", req.AgentID, projectID) {
				return
			}
		}
		if target, _, rt, lookupErr := s.lookupAgentTarget(ctx, id, projectID); lookupErr == nil && rt != nil && target != "" {
			if s.refuseIfContainerMountsUnverified(w, "keys", rt.Name(), target, id, projectID) {
				return
			}
		}
	}

	// Bind ctx to the capped deadline so SendKeys's own internal checks
	// (after its target-lock wait, and immediately before Exec — contract
	// §4.2's remaining two enforcement points) observe it.
	execCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	mgr := s.resolveManagerForAgent(ctx, id, projectID)

	// projectID (the query value, already reconciled against req.ProjectID
	// above) is passed through, not req.ProjectID: SendKeys's own doc
	// comment requires resolution to use the path/query values like every
	// other broker route, and this is also the value the existing
	// message/interrupt injection path resolves its own injection-lock
	// scope against — passing the body's copy here even when the two agree
	// in value would still be the wrong field to depend on if that
	// reconciliation check above is ever weakened later.
	err := mgr.SendKeys(execCtx, projectID, id, req.AgentID, req.Keys)
	duration := time.Since(admittedAt)

	outcome := agentkeys.OutcomeDispatched
	switch {
	case err == nil:
		// success — outcome already set above.
	case errors.Is(err, agentkeys.ErrTargetNotFound):
		outcome = agentkeys.OutcomeNotFound
	case errors.Is(err, agentkeys.ErrAgentNotRunning):
		outcome = agentkeys.OutcomeAgentNotRunning
	case errors.Is(err, agentkeys.ErrTerminalNotReady):
		outcome = agentkeys.OutcomeTerminalNotReady
	case errors.Is(err, agent.ErrKeysUnsupported):
		// This backend does not support keys delivery.
		outcome = agentkeys.OutcomeKeysUnsupported
	case errors.Is(err, agent.ErrKeysNotStarted):
		// SendKeys wraps agent.ErrKeysNotStarted (by identity, via %w) only
		// at its own pre-delivery checkpoints — the lock wait, the post-lock
		// recheck, a readiness-probe failure that coincides with ctx expiry,
		// a ctx expiry discovered when the target re-verification's own
		// resolution fails, and the recheck immediately before delivery —
		// proven not to have started. (The tmux version gate, and a target
		// re-verification that resolves cleanly but finds a mismatch,
		// return ErrKeysUnsupported or agentkeys.ErrTargetNotFound instead,
		// handled by their own cases above.) Matching by
		// this sentinel's identity, rather than by
		// errors.Is(err, context.DeadlineExceeded/Canceled), is required:
		// the delivery-call failure path below deliberately
		// does not wrap its underlying error with %w, so a backend error
		// that happens to wrap a context error *after* the delivery call
		// began (e.g. a stream cancelled mid-call) can never match this
		// case by accident and be misreported as "definitely did not
		// start."
		outcome = agentkeys.OutcomeKeysUnavailable
	default:
		// An unclassified failure — including one where the tmux call may
		// have partially run. Never echo err.Error() into a log or
		// response: runtime stderr/argv can carry the injected keys
		// (contract §5). Respond with the ordinary (non-BrokerResult) error
		// envelope so a Hub-side adapter's "any other malformed/disagreeing
		// response" rule (agentkeys.BrokerOutcomeError's doc) classifies
		// this as keys_outcome_unknown, rather than the broker asserting an
		// outcome it is not positioned to decide.
		span.SetStatus(codes.Error, "keys dispatch failed")
		s.logKeysOutcome(req, "", duration)
		RuntimeError(w, "Failed to send keys")
		return
	}

	s.logKeysOutcome(req, outcome, duration)

	message := ""
	switch {
	case outcome == agentkeys.OutcomeKeysUnavailable && err != nil:
		message = "keys did not start before the admission deadline or cancellation"
	case outcome == agentkeys.OutcomeKeysUnsupported:
		message = "this backend does not support keys delivery"
	}
	writeKeysResult(w, req.OperationID, outcome, message)
}

// readKeysRequest decodes a POST .../keys body into an agentkeys.BrokerRequest,
// bounding the read at agentkeys.MaxHTTPBodyBytes (#2193 scope, "Validate
// body/input limits") and rejecting unknown fields and trailing content —
// readJSON's bare json.Decode accepts both, which this route's execution
// authority does not warrant being lenient about. Writes the response itself
// and returns ok=false on any failure; callers must not do any further work
// in that case.
//
// This still relies on encoding/json's own (lenient) string/field decoding
// rather than agentkeys.ValidateBody's stricter token-stream approach — a
// duplicate "keys" field keeps the last occurrence, and "KEYS" matches
// case-insensitively. Contract §2.2/§5(b) forbid that leniency for the
// public request body; it is deliberately not extended to BrokerRequest
// here, for two reasons: first, this body is Hub-generated, not directly
// client-supplied, so this decode is a second, defense-in-depth check on an
// already-authorized, already-validated internal contract, not the
// authoritative validation boundary (the Hub already ran the strict check
// once); second, ValidateBody's decoder is shaped for the public
// single-string-field {"keys":...} envelope specifically, and BrokerRequest
// carries four additional fields including a time.Time, so reusing it
// as-is is not a direct fit. A key/agent/project-ID/operation-ID field is
// exceedingly unlikely to ever legitimately arrive twice or case-varied
// from the Hub's own encoder; the value-level checks below (ValidateKeys,
// the project/agent-ID presence and agreement check) still hold whatever
// this decode step produces.
func readKeysRequest(w http.ResponseWriter, r *http.Request) (agentkeys.BrokerRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, agentkeys.MaxHTTPBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	var req agentkeys.BrokerRequest
	if err := dec.Decode(&req); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, ErrCodeInvalidRequest, "Keys request body too large", nil)
			return agentkeys.BrokerRequest{}, false
		}
		// Never echo the decode error verbatim: on this route it could in
		// principle quote a fragment of the request body, which may carry
		// the "keys" content itself (contract §5's redaction rule covers
		// "request JSON" explicitly).
		BadRequest(w, "Invalid keys request body")
		return agentkeys.BrokerRequest{}, false
	}
	// Reject trailing content after the single top-level JSON value: decode
	// again into a throwaway value and require io.EOF, the standard
	// encoding/json idiom for detecting extra bytes on a Decoder.
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		BadRequest(w, "Invalid keys request body")
		return agentkeys.BrokerRequest{}, false
	}
	return req, true
}

// logKeysOutcome writes a content-free audit line for a keys dispatch
// admission or outcome decision, following .design/agent-keys-contract.md
// §5's audit field list: never the keys payload, argv, runtime output, or
// any other input-bearing value. The broker-internal request carries no
// caller identity (agentkeys.BrokerRequest's doc comment — "strictly less
// than the public Request"), so actor kind/ID and credential ID/kind, which
// the full field list also calls for, are logged at the Hub layer (task
// 2.2) instead; this line covers exactly what is available on the broker
// side of the boundary.
//
// outcome == "" logs a generic warning for an unclassified failure the
// broker is not positioned to assert a contract Outcome for (see sendKeys's
// default case) rather than inventing one.
func (s *Server) logKeysOutcome(req agentkeys.BrokerRequest, outcome agentkeys.Outcome, duration time.Duration) {
	attrs := []any{
		"agent_id", req.AgentID,
		"project_id", req.ProjectID,
		"operation_id", req.OperationID,
		"route", "keys",
		"input_bytes", len(req.Keys),
		"duration", duration,
	}
	if outcome == "" {
		s.agentLifecycleLog.Warn("keys dispatch failed", attrs...)
		return
	}
	attrs = append(attrs, "outcome", string(outcome))
	s.agentLifecycleLog.Info("keys dispatch outcome", attrs...)
}

// writeKeysResult writes the frozen agentkeys.BrokerResult wire shape at the
// HTTP status the contract assigns to outcome (agentkeys.HTTPStatus).
// outcome must be OutcomeDispatched or one of the five broker-assertable
// failure outcomes (agentkeys.ValidBrokerOutcome) — see the contract §4.1
// "Outcome channel" paragraph. message must never contain key content,
// runtime argv, or runtime stdout/stderr (BrokerResult.Message's doc
// comment).
func writeKeysResult(w http.ResponseWriter, operationID string, outcome agentkeys.Outcome, message string) {
	status, ok := agentkeys.HTTPStatus(outcome)
	if !ok {
		// OutcomeDispatched has no HTTPStatus table entry (success has its
		// own 200 rather than an error status) — handle it explicitly
		// rather than trusting the table for the one value it deliberately
		// omits.
		status = http.StatusOK
	}
	writeJSON(w, status, agentkeys.BrokerResult{
		OperationID: operationID,
		Outcome:     outcome,
		Message:     message,
	})
}

func (s *Server) execCommand(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx := r.Context()

	var req ExecRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	if len(req.Command) == 0 {
		ValidationError(w, "command is required", nil)
		return
	}

	// Apply timeout if specified.
	if req.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(req.Timeout)*time.Second)
		defer cancel()
	}

	// Resolve the project-scoped container identifier (container ID for
	// docker/podman, pod name for k8s) and exec against the runtime whose
	// List call produced it, rather than a separately (and
	// non-deterministically) resolved one. Without this, rt.Exec resolves
	// the slug to a container across all projects and can target the wrong
	// agent — e.g. "scion look coordinator" in project A showing project
	// B's terminal — or, when the target and the runtime it executes
	// against are resolved by two independent lookups, dispatch a correct
	// container ID to the wrong runtime entirely. lookupAgentTarget pairs
	// the manager and runtime at the stage that produced the match, so
	// there is no independent runtime resolution to disagree with the
	// target. Mirrors the project-scoped lookup used by the PTY attach
	// handler and the single-lookup manager dispatch already applied to
	// stop/restart. lookupAgentTarget can return an empty identifier
	// without an error (e.g. a matching agent record with no resolvable
	// container), so guard against both — execing an empty target would
	// fall back to slug resolution inside the runtime and reintroduce the
	// cross-project collision.
	target, _, rt, err := s.lookupAgentTarget(ctx, id, projectID)
	if errors.Is(err, ErrAgentListUnavailable) {
		// The container runtime itself failed to respond, not "no such
		// agent" — tell the caller to retry rather than reporting the agent
		// missing (mirrors the PTY attach path in pty_handlers.go).
		AgentLookupUnavailable(w, err, id, "exec", "")
		return
	}
	// A lookup failure other than a genuine ErrAgentNotFound (e.g. an
	// ambiguous match) reflects a real problem resolving the agent and must
	// be surfaced as an error rather than reported as "not found", mirroring
	// projectScopedTarget's use by stopAgent and restartAgent. The
	// underlying err is logged server-side only, never echoed into the
	// response body.
	if err != nil && !errors.Is(err, ErrAgentNotFound) {
		s.agentLifecycleLog.Warn("Exec: lookup failed", "agent_id", id, "error", err)
		RuntimeError(w, "Failed to execute command")
		return
	}
	if err != nil || target == "" {
		NotFound(w, "Agent")
		return
	}
	if rt == nil {
		// Defensive only: lookupAgentTarget pairs a runtime with every
		// successful match, so this should be unreachable. Fail closed
		// rather than fall back to a default runtime that could differ
		// from the one the target actually came from.
		RuntimeUnavailable(w, "Agent runtime unavailable")
		return
	}

	if s.refuseIfContainerMountsUnverified(w, "exec", rt.Name(), target, id, projectID) {
		return
	}

	output, err := rt.Exec(ctx, target, req.Command)
	if err != nil {
		// A command that ran and exited non-zero is a command result, not a
		// missing agent, whatever its output says. Check this first: on k8s
		// the command's stderr is part of the error text, so a command in a
		// live pod printing "sh: foo: not found" must never be reported as
		// agent_not_found (the hub treats that as the container being gone;
		// ptone/scion#3470).
		if code, ok := execCommandExitCode(err); ok {
			writeJSON(w, http.StatusOK, ExecResponse{
				Output:   output,
				ExitCode: code,
			})
			return
		}
		if ctx.Err() == nil && isExecTargetNotFound(err) {
			NotFound(w, "Agent")
			return
		}
		s.writeRuntimeOpError(w, ctx, "execute command on agent", err, "agent_id", id, "project_id", projectID)
		return
	}

	writeJSON(w, http.StatusOK, ExecResponse{
		Output:   output,
		ExitCode: 0,
	})
}

// execCommandExitCode reports the exit code when err means the command ran
// inside the container and exited non-zero: an os/exec.ExitError (docker,
// podman, apple and cloudrun-sandbox exec run a CLI) or the k8s client-go
// util/exec.ExitError returned by remotecommand, or a runtime.CommandExitError
// (substrate, whose exec is an HTTP call to the actor). Mirrors
// classifyProbeErr.
func execCommandExitCode(err error) (int, bool) {
	var cmdExitErr *scionrt.CommandExitError
	if errors.As(err, &cmdExitErr) {
		return cmdExitErr.ExitStatus(), true
	}
	var stdExitErr *exec.ExitError
	if errors.As(err, &stdExitErr) {
		return stdExitErr.ExitCode(), true
	}
	var k8sExitErr k8sexecutil.ExitError
	if errors.As(err, &k8sExitErr) {
		return k8sExitErr.ExitStatus(), true
	}
	return 0, false
}

// execStderrMarker is where the k8s runtime appends the command's stderr to
// an exec stream error (wrapExecStreamError in pkg/runtime). Text after it
// is command output and must not drive classification.
const execStderrMarker = " (stderr: "

// execContainerNotFoundRe matches the runtimes' own wording for a missing
// agent container, never a bare "not found" (a missing config file, user or
// binary must not read as the container being gone; the hub would mark a
// healthy agent container_missing):
//   - "container not found" / "pod not found": the runtimes' agent lookups
//     (docker.go, podman.go, apple_container.go, k8s_runtime.go).
//   - `pods "<name>" not found`: a Kubernetes NotFound status in text form.
//   - `sandbox "<name>" not found`: cloudrun_sandbox_runtime.go.
//   - "no such container" (docker, podman) and "no container with name or
//     ID ... found" (podman): the container CLIs' daemon wording.
var execContainerNotFoundRe = regexp.MustCompile(`(?i)\b(?:containers?|pods?|sandbox(?:es)?)(?: "[^"]*"| '[^']*')? not found\b|\bno such container\b|\bno container with name or id\b`)

// isExecTargetNotFound reports whether an rt.Exec error (that is not a
// command exit, see execCommandExitCode) means the agent's container is
// gone. Structured signals come first: a Kubernetes NotFound status (the pod
// no longer exists) or runtime.ErrContainerNotFound (docker, podman and
// apple, when the container was removed after the lookup; ptone/scion#3655)
// is; a missing runtime binary (os/exec.ErrNotFound,
// "executable file not found") is a broker problem, not a missing agent.
// Otherwise the fallback is container-specific wording
// (execContainerNotFoundRe), matched only on the part of the message that
// cannot carry command output.
func isExecTargetNotFound(err error) bool {
	if k8serrors.IsNotFound(err) || errors.Is(err, scionrt.ErrContainerNotFound) {
		return true
	}
	if errors.Is(err, exec.ErrNotFound) {
		return false
	}
	msg := err.Error()
	if i := strings.Index(msg, execStderrMarker); i >= 0 {
		msg = msg[:i]
	}
	return execContainerNotFoundRe.MatchString(msg)
}

// scionTokenDirScript sets TOKEN_DIR to the scion user's ~/.scion inside
// the agent container, falling back to /home/scion when getent is missing
// or has no entry. (A `getent … | cut … || echo …` pipeline never takes the
// fallback: its status is cut's, which succeeds on empty input.) It is a
// brace group, so callers can chain it with && like a single command.
const scionTokenDirScript = `{ d="$(getent passwd scion 2>/dev/null | cut -d: -f6)"; ` +
	`[ -n "$d" ] || d=/home/scion; ` +
	`TOKEN_DIR="$d/.scion"; }`

// scionTokenWriteCmd returns the in-container command that writes the agent
// token (read from stdin) to the scion user's token file via temp+rename,
// created mode 0600. It removes any leftover temp file first: one owned by
// root cannot be opened for writing by the scion user, but the scion user
// owns the directory and so can unlink it. The temp name stays fixed because
// sciontool's stale-file cleanup and the home copy excludes know it by name.
func scionTokenWriteCmd() []string {
	return []string{"sh", "-c",
		"umask 077 && " +
			scionTokenDirScript + " && " +
			"mkdir -p \"$TOKEN_DIR\" && " +
			"rm -f \"$TOKEN_DIR/scion-token.tmp\" && " +
			"cat > \"$TOKEN_DIR/scion-token.tmp\" && " +
			"mv \"$TOKEN_DIR/scion-token.tmp\" \"$TOKEN_DIR/scion-token\"",
	}
}

// transportTokenWriteCmd returns the in-container command that writes the
// transport token (read from stdin) to the scion user's transport token
// file via temp+rename, created mode 0600. Like scionTokenWriteCmd, it removes
// any leftover temp file first.
func transportTokenWriteCmd() []string {
	return []string{"sh", "-c",
		"umask 077 && " +
			scionTokenDirScript + " && " +
			"mkdir -p \"$TOKEN_DIR\" && " +
			"rm -f \"$TOKEN_DIR/transport-token.tmp\" && " +
			"cat > \"$TOKEN_DIR/transport-token.tmp\" && " +
			"mv \"$TOKEN_DIR/transport-token.tmp\" \"$TOKEN_DIR/transport-token\"",
	}
}

// resetAuth writes a fresh token into a running agent's container and signals
// sciontool init (PID 1) to restart its token refresh loop via SIGUSR2.
func (s *Server) resetAuth(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx := r.Context()

	var req ResetAuthRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	if req.Token == "" {
		ValidationError(w, "token is required", nil)
		return
	}

	// The runtime whose List call produced the container ID is paired with
	// it by lookupAgentTarget itself, so the token write and the PID 1
	// signal below dispatch to the same backend the target came from
	// rather than a separately (and non-deterministically) resolved one —
	// see execCommand's matching comment for why that matters.
	target, _, rt, err := s.lookupAgentTarget(ctx, id, projectID)
	if errors.Is(err, ErrAgentListUnavailable) {
		// The container runtime itself failed to respond, not "no such
		// agent" — tell the caller to retry rather than reporting the agent
		// missing (mirrors the PTY attach path in pty_handlers.go).
		AgentLookupUnavailable(w, err, id, "reset_auth", "")
		return
	}
	// A lookup failure other than a genuine ErrAgentNotFound (e.g. an
	// ambiguous match) reflects a real problem resolving the agent and must
	// be surfaced as an error rather than reported as "not found", mirroring
	// projectScopedTarget's use by stopAgent and restartAgent. The
	// underlying err is logged server-side only, never echoed into the
	// response body.
	if err != nil && !errors.Is(err, ErrAgentNotFound) {
		s.agentLifecycleLog.Warn("Reset auth: lookup failed", "agent_id", id, "error", err)
		RuntimeError(w, "Failed to reset auth")
		return
	}
	if err != nil || target == "" {
		NotFound(w, "Agent")
		return
	}
	if rt == nil {
		// Defensive only: see execCommand's matching guard.
		RuntimeUnavailable(w, "Agent runtime unavailable")
		return
	}

	if s.refuseIfContainerMountsUnverified(w, "reset-auth", rt.Name(), target, id, projectID) {
		return
	}

	// Write the token to the canonical file atomically via temp+rename.
	// The token is delivered over the exec's stdin rather than embedded in
	// the script text: argv (including a heredoc body passed via `sh -c`)
	// becomes part of the outer host process's command line and is readable
	// via /proc/<pid>/cmdline for the lifetime of the exec, while stdin is
	// not. See #1355.
	writeCmd := scionTokenWriteCmd()

	if _, err := rt.ExecWithStdin(ctx, target, writeCmd, strings.NewReader(req.Token)); err != nil {
		s.writeRuntimeOpError(w, ctx, "write token file on agent", err, "agent_id", id)
		return
	}

	// Write the transport token, when the hub sent one, the same way
	// (stdin, temp+rename), with a umask so the file is created 0600.
	// sciontool init re-reads it on the signal below and normalises its
	// ownership. A failure here does not fail the reset: the agent token is
	// already in place.
	transportWritten := false
	transportFailed := false
	if req.TransportToken != "" {
		if _, err := rt.ExecWithStdin(ctx, target, transportTokenWriteCmd(), strings.NewReader(req.TransportToken)); err != nil {
			transportFailed = true
			s.agentLifecycleLog.Warn("reset-auth: failed to write transport token file", "agent_id", id, "error", err)
		} else {
			transportWritten = true
		}
	}

	// Ask sciontool init (PID 1) to re-read the credential file and restart
	// its refresh loop. This signal is the only reload trigger whose
	// delivery the broker can confirm. (Where init also watches the
	// credential file, it may reload on its own as well; a second reload is
	// harmless.)
	//
	// The signal goes to the runtime paired with the target above. A runtime
	// that implements InitSignaler delivers it from the runtime side to the
	// container's main process (docker, podman and Apple container: PID 1
	// usually runs as a different user than exec's scion user, so an
	// in-container kill as scion does not reach it). Other runtimes
	// (Kubernetes, where the pod runs init and exec as the same user, and the
	// remaining backends) keep the in-container `kill -USR2 1`.
	var signalErr error
	if sig, ok := rt.(scionrt.InitSignaler); ok {
		signalErr = sig.SignalInitReload(ctx, target)
	} else {
		_, signalErr = rt.Exec(ctx, target, []string{"kill", "-USR2", "1"})
	}

	transportNote := ""
	if transportWritten {
		transportNote = "; transport token written"
	} else if transportFailed {
		transportNote = "; transport token write failed"
	}

	s.forceHeartbeatAll("reset-auth", id)

	if signalErr != nil {
		// The credential is on disk, but the running agent did not confirm
		// the reload: report that to the caller as a failure. The raw error
		// stays in the log only.
		s.agentLifecycleLog.Warn("reset-auth: credential written but the reload signal was not delivered",
			"agent_id", id, "transport_token_written", transportWritten, "error", signalErr)
		writeError(w, http.StatusBadGateway, api.BrokerErrCodeReloadUnconfirmed,
			api.ReloadUnconfirmedMessage+transportNote, nil)
		return
	}

	s.agentLifecycleLog.Info("Auth reset completed", "agent_id", id,
		"transport_token_written", transportWritten)

	writeJSON(w, http.StatusOK, ResetAuthResponse{
		Message: "Auth reset: token written and init signaled" + transportNote,
	})
}

// maxAgentLogBytes bounds the amount of data read from an agent's agent.log file.
const maxAgentLogBytes int64 = 10 << 20 // 10 MiB

// parseLogsTail parses and validates the optional tail query parameter for
// getLogs. An absent, empty, or 0 value means no line limit (return all lines),
// matching the hub relay and hubclient conventions. Negative, non-numeric, or
// out-of-range values (> api.MaxAgentLogTail) are rejected.
func parseLogsTail(q url.Values) (int, error) {
	raw := q.Get("tail")
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > api.MaxAgentLogTail {
		return 0, fmt.Errorf("invalid tail parameter: must be an integer between 0 and %d", api.MaxAgentLogTail)
	}
	return n, nil
}

// tailLines returns the last n lines of data, preserving original line endings
// and trailing newline presence. When n <= 0 or data has at most n lines, data
// is returned unchanged.
func tailLines[T ~string | ~[]byte](data T, n int) T {
	if n <= 0 || len(data) == 0 {
		return data
	}
	end := len(data)
	// Ignore a single trailing newline when counting lines so "a\nb\n" counts
	// as 2 lines rather than 3.
	if data[end-1] == '\n' {
		end--
	}
	lines := 0
	for i := end - 1; i >= 0; i-- {
		if data[i] == '\n' {
			lines++
			if lines == n {
				return data[i+1:]
			}
		}
	}
	return data
}

func (s *Server) getLogs(w http.ResponseWriter, r *http.Request, id, projectID string) {
	tail, err := parseLogsTail(r.URL.Query())
	if err != nil {
		BadRequest(w, err.Error())
		return
	}

	ctx := r.Context()

	m, err := s.lookupAgentMatch(ctx, id, projectID)
	if !m.matched {
		if errors.Is(err, ErrAgentNotFound) {
			NotFound(w, "Agent")
			return
		}
		if errors.Is(err, ErrAgentListUnavailable) {
			AgentLookupUnavailable(w, err, id, "logs", "")
			return
		}
		s.writeRuntimeOpError(w, ctx, "list agents", err, "agent_id", id)
		return
	}

	// Try to read agent.log from the filesystem first (preferred source) when
	// the matched runtime's live agent home is readable on the broker host.
	// Runtimes that explicitly declare HomeReadableByBroker() == false (e.g.
	// Substrate or non-NFS Kubernetes) copy the home into the runtime once at
	// launch, so a stale or template-seeded file on broker disk must not shadow
	// live runtime logs. For NFS-backed runtimes (Kubernetes NFS homes, Cloud
	// Run), resolve the actual NFS home leaf rather than the broker-local
	// launch copy, and fall through to container logs when home storage is
	// local or unreadable.
	found := &m.entry
	brokerReadableHome := true
	if brh, ok := m.runtime.(scionrt.BrokerReadableHomeRuntime); ok {
		brokerReadableHome = brh.HomeReadableByBroker()
	}
	if brokerReadableHome {
		agentSlug := found.Slug
		if agentSlug == "" {
			agentSlug = found.Name
		}
		runtimeName := found.Runtime
		if m.runtime != nil {
			runtimeName = m.runtime.Name()
		}
		effProjectID := found.ProjectID
		if effProjectID == "" {
			effProjectID = projectID
		}
		agentHome, ok, resolveErr := agent.ResolveBrokerAgentHome(ctx, agent.BrokerAgentHomeInput{
			RuntimeName: runtimeName,
			AgentSlug:   agentSlug,
			AgentID:     found.ID,
			ProjectPath: found.ProjectPath,
			ProjectID:   effProjectID,
			BrokerMode:  true,
		})
		if resolveErr != nil && s.agentLifecycleLog != nil {
			s.agentLifecycleLog.Debug("Could not resolve broker agent home for logs; falling back to container logs",
				"agent_id", id, "runtime", runtimeName, "error", resolveErr)
		}
		if ok && agentHome != "" {
			data, err := agenthome.ReadFileAt(agentHome, "agent.log", maxAgentLogBytes)
			if err == nil {
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(tailLines(data, tail))
				return
			}
			if !errors.Is(err, os.ErrNotExist) {
				if s.agentLifecycleLog != nil {
					s.agentLifecycleLog.Warn("Refused to read agent.log",
						"agent_id", id, "error", err)
				}
				if errors.Is(err, dirfd.ErrTooLarge) {
					Unprocessable(w, "Agent log file exceeds maximum readable size")
					return
				}
				Unprocessable(w, "Agent log file could not be read: entry must be a regular file within size limits")
				return
			}
			// Fall through to container logs if agent.log does not exist.
		}
	}

	// Fallback: read container stdout logs from the matched runtime.
	rt := m.runtime
	if rt == nil {
		RuntimeUnavailable(w, "Agent runtime unavailable")
		return
	}
	containerID := m.containerID
	if containerID == "" {
		if s.isFlat() {
			// A flat instance never passes an unresolved name to its
			// runtime; an owned agent without a container has no logs yet.
			NotFound(w, "Agent container")
			return
		}
		containerID = id
	}
	var logs string
	if tail > 0 {
		if tlr, ok := rt.(scionrt.TailLogsRuntime); ok {
			logs, err = tlr.GetLogsTail(ctx, containerID, tail)
		} else {
			logs, err = rt.GetLogs(ctx, containerID)
		}
	} else {
		logs, err = rt.GetLogs(ctx, containerID)
	}
	if err != nil {
		if errors.Is(err, scionrt.ErrLogsNotSupported) {
			// The sentinel's own fixed text, never err.Error(): errors.Is also
			// matches a wrapped error, and a wrapping fmt.Errorf could carry a
			// runtime-specific scope or actor id that must never reach this
			// response body.
			RuntimeLogsUnsupported(w, scionrt.ErrLogsNotSupported.Error())
			return
		}
		s.writeRuntimeOpError(w, ctx, "get logs for agent", err, "agent_id", id)
		return
	}

	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, tailLines(logs, tail))
}

// getStats answers the agent stats action. No runtime reports resource
// usage yet (the Runtime interface has no stats method), so it returns 501
// with ErrCodeStatsNotImplemented rather than zero values a caller could
// mistake for a real reading.
func (s *Server) getStats(w http.ResponseWriter, r *http.Request, id, projectID string) {
	StatsNotImplemented(w, "agent resource statistics are not implemented by this broker")
}

// HasPromptResponse is the response for the has-prompt action.
type HasPromptResponse struct {
	HasPrompt bool `json:"hasPrompt"`
}

func (s *Server) checkAgentPrompt(w http.ResponseWriter, r *http.Request, id, projectID string) {
	ctx := r.Context()

	m, err := s.lookupAgentMatch(ctx, id, projectID)
	if !m.matched {
		if errors.Is(err, ErrAgentNotFound) {
			NotFound(w, "Agent")
			return
		}
		if errors.Is(err, ErrAgentListUnavailable) {
			AgentLookupUnavailable(w, err, id, "has_prompt", "")
			return
		}
		s.writeRuntimeOpError(w, ctx, "list agents", err, "agent_id", id)
		return
	}

	agent := &m.entry

	if agent.ProjectPath == "" {
		// No project path means we can't check prompt.md
		writeJSON(w, http.StatusOK, HasPromptResponse{HasPrompt: false})
		return
	}

	// Check if prompt.md exists and has content. The mode (worktree vs
	// shared-workspace) isn't carried on the request, so probe both
	// locations via ResolveAgentDir.
	projectDir, _ := config.GetResolvedProjectDir(agent.ProjectPath)
	if projectDir == "" {
		projectDir = agent.ProjectPath
	}
	agentDir := config.ResolveAgentDir(projectDir, agent.Name)
	promptPath := filepath.Join(agentDir, "prompt.md")
	dir, err := scionfs.Open(agentDir, scionfs.Options{Policy: scionfs.PolicyPrivateState})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSON(w, http.StatusOK, HasPromptResponse{HasPrompt: false})
			return
		}
		s.agentLifecycleLog.Warn("Failed to open agent dir for prompt.md", "agent_id", id, "path", agentDir, "error", err)
		writeJSON(w, http.StatusOK, HasPromptResponse{HasPrompt: false})
		return
	}
	content, err := dir.ReadFile("prompt.md")
	_ = dir.Close()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSON(w, http.StatusOK, HasPromptResponse{HasPrompt: false})
			return
		}
		// Log the error but return false
		s.agentLifecycleLog.Warn("Failed to read prompt.md", "agent_id", id, "path", promptPath, "error", err)
		writeJSON(w, http.StatusOK, HasPromptResponse{HasPrompt: false})
		return
	}

	hasPrompt := len(strings.TrimSpace(string(content))) > 0
	writeJSON(w, http.StatusOK, HasPromptResponse{HasPrompt: hasPrompt})
}

// extractRequiredEnvKeys determines the set of env keys required by the agent's
// harness, auth type, and settings profile. It uses a multi-phase approach:
//
// Phase 1 (auth-aware): Resolves the harness type and auth_selected_type from
// the resolved harness-config directory (hydrated, else on-disk) and settings, then calls RequiredAuthEnvKeysFromConfig()
// to get intrinsic credential requirements for the (harness, authType) pair.
//
// Phase 2 (settings-based): Extracts keys with empty values from settings
// harness_configs[*].env and profiles[*].env, allowing users to declare custom
// env requirements.
//
// Phase 3 (secrets): Collects explicitly-declared secrets from settings and templates.
//
// hydratedHarnessConfigPath, when non-empty, points to a hub-hydrated harness-
// config directory. Like launch (config.ResolveHarnessConfigDir), it replaces
// the on-disk search entirely rather than supplementing it: harness type, auth
// metadata and env all come from the hydrated copy, and broker-local
// directories of the same name are consulted only when no hydrated copy was
// supplied.
func (s *Server) extractRequiredEnvKeys(req CreateAgentRequest, hydratedTemplatePath string, hydratedHarnessConfigPath ...string) ([]string, map[string]api.SecretKeyInfo, map[string][]string, map[string]string) {
	keys, secretInfo, alternatives, settingsEnv, _ := s.extractRequiredEnvKeysChecked(req, hydratedTemplatePath, hydratedHarnessConfigPath...)
	return keys, secretInfo, alternatives, settingsEnv
}

// extractRequiredEnvKeysChecked is extractRequiredEnvKeys, plus the hosted
// harness-config refusal: on a hosted broker, a project-tier or
// template-bundled harness config is checked (agent.CheckHostedHarnessConfig)
// where it is resolved, and when it is refused none of its env is read or
// expanded against this host, and the refusal is returned.
func (s *Server) extractRequiredEnvKeysChecked(req CreateAgentRequest, hydratedTemplatePath string, hydratedHarnessConfigPath ...string) ([]string, map[string]api.SecretKeyInfo, map[string][]string, map[string]string, error) {
	var hostedErr error
	required := make(map[string]struct{})
	alternatives := make(map[string][]string)
	// settingsEnvSatisfied holds the non-empty env values that settings
	// (harness_configs/harness_overrides) and the harness-config directory
	// contribute to the pod. Populated below when harnessConfigName resolves;
	// returned so callers can fold it into their own "is this key satisfied"
	// checks (see the outer env-gather check in CreateAgent).
	settingsEnvSatisfied := make(map[string]string)

	var settings *config.VersionedSettings
	settingsPath := req.ProjectPath
	if settingsPath == "" {
		// Fall back to the broker's global .scion directory for settings
		// resolution. This matches what agent.Start → GetResolvedProjectDir("")
		// does when projectPath is empty (e.g., hub-only git projects without a
		// linked local path on the broker).
		if globalDir, err := config.GetGlobalDir(); err == nil {
			settingsPath = globalDir
			if s.config.Debug {
				s.envSecretLog.Debug("extractRequiredEnvKeys: projectPath empty, using global dir",
					"globalDir", globalDir,
				)
			}
		}
	}
	if settingsPath != "" {
		vs, _, err := config.LoadEffectiveSettings(settingsPath)
		if err == nil {
			vs = s.settingsView(vs)
			settings = vs
			if s.config.Debug {
				s.envSecretLog.Debug("extractRequiredEnvKeys: loaded settings",
					"path", settingsPath,
					"defaultHarnessConfig", vs.DefaultHarnessConfig,
					"harnessConfigCount", len(vs.HarnessConfigs),
				)
			}
		} else if s.config.Debug {
			s.envSecretLog.Debug("extractRequiredEnvKeys: failed to load settings",
				"path", settingsPath,
				"error", err.Error(),
			)
		}
	}

	profileName := ""
	if req.Config != nil {
		profileName = req.Config.Profile
	}
	if profileName == "" && settings != nil {
		profileName = settings.ActiveProfile
	}

	// Phase 1: Auth-aware env key extraction
	// Resolve harness type and auth_selected_type, then derive required keys.
	secretInfo := make(map[string]api.SecretKeyInfo)
	// Resolve the dispatch runtime name and any runtime-supplied egress
	// credential placeholder env vars once per preflight so Phase 1 (GCP
	// identity + auth satisfaction) and the final omitRequiredKey filter share
	// the exact same operator-validated settings view.
	preflightProfile := ""
	if req.Config != nil {
		preflightProfile = req.Config.Profile
	}
	dispatchRuntimeName, egressPlaceholders, _ := s.resolveRuntimePreflightForOpts(api.StartOptions{
		Name:        req.Name,
		ProjectPath: req.ProjectPath,
		Profile:     preflightProfile,
	})

	harnessConfigName := s.resolveHarnessConfigForEnvGather(req, settings)
	if s.config.Debug {
		s.envSecretLog.Debug("extractRequiredEnvKeys: harness resolution",
			"harnessConfigName", harnessConfigName,
			"hasSettings", settings != nil,
			"projectPath", req.ProjectPath,
		)
	}
	if harnessConfigName != "" {
		var harnessType, authType string
		// authMeta is the declarative auth block from the resolved harness-
		// config (Phase 1). When non-nil, the Phase-3 config-driven preflight
		// path is used; otherwise the broker falls back to the legacy compiled
		// per-harness tables in pkg/harness/auth.go.
		var authMeta *config.HarnessAuthMetadata
		// hcDirEnv is the resolved harness-config directory's own `env:`
		// block (hydrated or on-disk), captured alongside harnessType so it
		// can feed the launch-mirroring env merge below.
		var hcDirEnv map[string]string

		// Template-chain search root: projectPath, else the global dir for
		// hub-dispatched agents without a local project.
		harnessConfigSearchPath := req.ProjectPath
		if harnessConfigSearchPath == "" {
			harnessConfigSearchPath = settingsPath
		}
		// A template-bundled harness-config of the same name outranks the
		// project/global one: FindHarnessConfigDir checks template paths
		// first (pkg/config/harness_config.go), and launch resolves the
		// same template chain via resolveHarnessConfigDir
		// (pkg/agent/provision.go). Resolve it here too so the preflight
		// doesn't score a project/global `env:` block launch will not use.
		//
		// For a hub-dispatched agent, launch resolves the chain from the
		// hydrated template's local path, not the slug (start_context.go
		// replaces opts.Template with it before ProvisionAgent builds the
		// chain) — a hub-managed template of the same name as a stale local
		// one would otherwise be invisible here. hydratedTemplatePath is
		// that same path, hydrated by the caller (createAgent) alongside
		// the harness-config hydration below; it replaces the slug
		// whenever the caller supplied one, and GetTemplateChainInProject
		// resolves an absolute path directly (FindTemplateInProjectPath),
		// so this does not depend on the slug matching anything on disk.
		templateForChain := hydratedTemplatePath
		if templateForChain == "" && req.Config != nil {
			templateForChain = req.Config.Template
		}
		harnessConfigTemplatePaths := templateChainPaths(context.Background(), templateForChain, harnessConfigSearchPath)
		// Resolve through the shared resolver launch uses
		// (config.ResolveHarnessConfigDir, via resolveHarnessConfigDir in
		// pkg/agent/provision.go and harness.Resolve): a hydrated hub-managed
		// copy, when supplied, wins unconditionally and is never merged with
		// an on-disk copy of the same name, so harness type, auth type, auth
		// metadata and `env:` all come from it. The on-disk search
		// (template-bundled, project, global) is the fallback when no
		// hydrated copy was supplied, with the project tier in the single
		// resolved project dir provisioning and launch use
		// (harnessConfigProjectDir) (ptone/scion#618, ptone/scion#619).
		var hydratedHCPath string
		if len(hydratedHarnessConfigPath) > 0 {
			hydratedHCPath = hydratedHarnessConfigPath[0]
		}
		if hcProjectDir := harnessConfigProjectTier(req.ProjectPath); hydratedHCPath != "" || hcProjectDir != "" {
			if hcDir, err := config.ResolveHarnessConfigDir(hydratedHCPath, harnessConfigName, hcProjectDir, harnessConfigTemplatePaths...); err == nil && hcDir != nil {
				// On a hosted broker a refused member-written harness
				// config contributes nothing, so its env is never expanded
				// against this host (the caller answers 400).
				hostedErr = agent.CheckHostedHarnessConfig(!s.config.WorkstationMode, hcDir, "")
				if hostedErr == nil {
					harnessType = hcDir.Config.Harness
					authType = hcDir.Config.AuthSelectedType
					authMeta = hcDir.Config.Auth
					hcDirEnv = hcDir.Config.Env
				}
			} else if err != nil && s.config.Debug {
				s.envSecretLog.Debug("extractRequiredEnvKeys: harness-config dir not resolved",
					"harnessConfigName", harnessConfigName,
					"hydrated", hydratedHCPath != "",
					"error", err.Error(),
				)
			}
		}

		// Build the same layered env launch produces, so the preflight can
		// check satisfaction against exactly what the pod will receive:
		//  1. requestEnv: req.ResolvedEnv, then req.Config.Env overriding it
		//     — the same "opts.Env" launch starts from. Presence is kept
		//     even for an empty value, because resolveAuthEnvOverlay
		//     (pkg/agent/run.go) only fills a key that is entirely ABSENT
		//     from opts.Env; an explicit empty value here blocks
		//     resolveAuthEnvOverlay's fill of opts.Env. For an
		//     auth-candidate key the preflight treats this as blocking
		//     conservatively rather than as a launch-exact mirror — see
		//     authCandidateKeyValue.
		//  2. withSettings: requestEnv, with the resolved harness-config env
		//     (harness_configs.<h>.env plus
		//     profiles.<p>.harness_overrides.<h>.env, merged by
		//     ResolveHarnessConfig) filling only keys absent from requestEnv
		//     — mirroring resolveAuthEnvOverlay exactly.
		//  3. withDir: withSettings, with the harness-config directory's own
		//     env (evaluated once via the shared agent.BundleEnvLayer, matching
		//     launch: literal keys and values, no ${VAR} expansion, no
		//     empty-value broker-host passthrough) filling only keys still
		//     absent — since the directory's env is the lowest-ranked source.
		//
		// This "an empty entry blocks every lower layer" rule is correct for
		// an ordinary key, but NOT for a GCP-shared or harness-auth
		// "auth-candidate" key: run.go's Start deletes an empty auth-candidate
		// entry from opts.Env after auth resolves (its resolved.EnvVars only
		// ever carries non-empty values), clearing the way for the bundle env
		// layer to supply the value instead. The auth-key-group check below
		// uses authCandidateKeySatisfied for that reason, rather than withDir,
		// for every key it evaluates.
		requestEnv := buildRequestEnv(req)
		rawSettingsEnv := rawSettingsHarnessEnv(settings, profileName, harnessConfigName)
		withSettings := fillAbsentEnv(requestEnv, rawSettingsEnv)
		// expandedDirEnv is built once via the shared agent.BundleEnvLayer so
		// fillAbsentDirEnv and authCandidateKeyValue consult the identical
		// literal view that launch uses.
		expandedDirEnv, _ := agent.BundleEnvLayer(hcDirEnv)
		withDir := fillAbsentDirEnv(withSettings, expandedDirEnv)

		// Settings harness_configs entry can provide/override
		if settings != nil {
			if hcfg, ok := settings.HarnessConfigs[harnessConfigName]; ok {
				if harnessType == "" {
					harnessType = hcfg.Harness
				}
				if authType == "" {
					authType = hcfg.AuthSelectedType
				}
				if authMeta == nil && hcfg.Auth != nil {
					authMeta = hcfg.Auth
				}
			}
		}

		_ = harnessType // used only for cascade resolution; final value intentionally unused

		// Profile harness_overrides can override auth type (on a flat
		// instance, its agent_defaults.harness_overrides; the accessor
		// holds the profile-name guard)
		if override, ok, _ := settings.TierHarnessOverride(profileName, harnessConfigName); ok && override.AuthSelectedType != "" {
			authType = override.AuthSelectedType
		}

		// Template-level auth_selectedType takes high precedence. Read from
		// the same template launch uses: the hydrated copy for a hub
		// template, never a local template of the same slug
		// (ptone/scion#4218, P6).
		if tmpl := envGatherTemplate(context.Background(), req, hydratedTemplatePath); tmpl != nil {
			if cfg, err := tmpl.LoadConfig(); err == nil && cfg != nil && cfg.AuthSelectedType != "" {
				authType = cfg.AuthSelectedType
			}
		}

		// --harness-auth CLI flag takes ultimate precedence
		if req.Config != nil && req.Config.HarnessAuth != "" {
			authType = req.Config.HarnessAuth
		}

		// Determine if GCP credentials are available via identity config.
		// Both "assign" (broker-managed SA) and "passthrough" (ambient GCE
		// metadata) provide credentials, so either satisfies GCP auth needs.
		// This includes Kubernetes' own runtime-aware default of passthrough
		// when nothing is configured (ptone/scion#2328) — resolved the same
		// way buildStartContext resolves it at actual dispatch time
		// (resolveRuntimeNameForOpts mirrors resolveManagerForOpts,
		// effectiveGCPMetadataMode in start_context.go), so this preflight
		// and the dispatch agree on whether GCP credentials will be
		// available. Without this, an unconfigured Kubernetes agent using
		// ADC or vertex-ai could fail this preflight, or auto-detect the
		// wrong auth type, despite ADC actually being available once
		// dispatched.
		//
		// This preflight only ever runs on create (req is a
		// CreateAgentRequest), so, like buildStartContext's own early
		// resolution for a create dispatch, the profile here is
		// req.Config.Profile with no saved-profile fallback — there is
		// nothing to fall back to differently than buildStartContext would.
		//
		// resolveRuntimePreflightForOpts (resolved once above), not
		// resolveManagerForOpts: this only needs the resolved runtime's name
		// and placeholder env map, not a manager to dispatch through, and
		// resolveManagerForOpts's settings-differs branch builds and caches a
		// real client (a Kubernetes or Cloud Run client, for example) to get
		// one. Calling that here would build the client a second time
		// (buildStartContext builds its own later) and overwrite the
		// auxiliary-runtime cache entry with a throwaway one.
		//
		// Its error is not handled here: createAgent checks the same
		// resolution before calling this function and refuses the create
		// with it (ptone/scion#4888), so on error this only sees the
		// default runtime's name, as before.
		effectiveGCPMode := effectiveGCPMetadataMode(isKubernetesRuntimeName(dispatchRuntimeName), req.Config, req.ResolvedEnv)
		gcpSAAssigned := effectiveGCPMode == store.GCPMetadataModeAssign || effectiveGCPMode == store.GCPMetadataModePassthrough

		// When auth type is unset (auto-detect), check if resolved file secrets
		// or a GCP service account can satisfy an alternative auth method before
		// defaulting to api-key. This mirrors the auto-detect priority in each
		// harness's ResolveAuth.
		//
		// All auth preflight uses the config-driven path. AutoDetectAuthType
		// is safe to call with nil authMeta (returns "").
		if authType == "" {
			fileSecretNames := make(map[string]struct{})
			var fileSecretTargets []string
			for _, sec := range req.ResolvedSecrets {
				if sec.Type == "file" {
					if sec.Name != "" {
						fileSecretNames[sec.Name] = struct{}{}
					}
					if sec.Target != "" {
						fileSecretTargets = append(fileSecretTargets, sec.Target)
					}
				}
			}
			// withSettings (requestEnv layered with the resolved settings
			// env) is the right view here, not withDir: launch's own
			// auto-detect (autoDetectAuthSelectedType, pkg/agent/run.go)
			// runs after resolveAuthEnvOverlay has filled opts.Env from
			// settings, but the harness-config directory's env never
			// reaches opts.Env — it only reaches finalScionCfg.Env, which
			// auto-detect does not see.
			resolvedEnvKeys := make(map[string]struct{})
			for k, v := range withSettings {
				if v != "" {
					resolvedEnvKeys[k] = struct{}{}
				}
			}
			for _, sec := range req.ResolvedSecrets {
				if sec.Type == "environment" || sec.Type == "" {
					target := sec.Target
					if target == "" {
						target = sec.Name
					}
					if target != "" {
						resolvedEnvKeys[target] = struct{}{}
					}
				}
			}
			// Include as_needed secret targets the hub could resolve in
			// pass 2. Without this, autodetect cannot see deferred keys
			// and falls back to default_type, losing the credentials (#1447).
			for _, k := range req.AvailableAsNeededKeys {
				resolvedEnvKeys[k] = struct{}{}
			}
			// AutoDetectAuthType runs the file -> env -> identity chain as a
			// single call so a present default-type credential (e.g.
			// ANTHROPIC_API_KEY for claude) always wins over the identity
			// leg — shared with pkg/agent's Start(), which uses the same
			// function to select the auth type actually wired into the
			// container. Two exceptions to file-first: for an api-key
			// default harness, an API key beats a gcloud-adc (vertex-ai)
			// file credential (ptone/scion#4559), and bedrock
			// (AWS_BEARER_TOKEN_BEDROCK) beats both auth-file and gcloud-adc.
			if detected := harness.AutoDetectAuthType(authMeta, fileSecretNames, resolvedEnvKeys, gcpSAAssigned); detected != "" {
				authType = detected
			} else if satisfied := harness.SatisfiedAuthType(authMeta, resolvedEnvKeys, fileSecretNames, nil, fileSecretTargets, gcpSAAssigned); satisfied != "" {
				// A caller-supplied declared credential (for example a file
				// secret listed in required_files but not autodetect.files,
				// such as antigravity's AGY_TOKEN) already satisfies a real
				// auth type; keep it instead of letting runtime egress
				// placeholders hijack auth selection.
				authType = satisfied
			} else if len(egressPlaceholders) > 0 {
				// Only consult runtime-injected egress placeholders when no
				// real caller credential selected an auth type, matching
				// pkg/agent/run.go's applyEgressPlaceholderAuth so a shared
				// Substrate profile's API-key placeholder never overrides a
				// caller's vertex-ai, oauth-token, or auth-file credentials.
				for k := range egressPlaceholders {
					resolvedEnvKeys[k] = struct{}{}
				}
				if detected := harness.AutoDetectAuthType(authMeta, fileSecretNames, resolvedEnvKeys, gcpSAAssigned); detected != "" {
					authType = detected
				}
			}
		}

		// Resolve auth key groups and check satisfaction
		keyGroups := harness.RequiredAuthEnvKeysFromConfig(authMeta, authType)
		if len(keyGroups) > 0 {
			// Every key here is, by construction, an auth-candidate key (a
			// GCP shared name, or one of this harness's own required_env
			// names), so authCandidateKeySatisfied's launch-mirroring
			// fall-through (see its doc comment) applies to all of them —
			// unlike withDir, which is correct for an ordinary key but not
			// for these.
			secretEnvKeys := make(map[string]struct{})
			for _, sec := range req.ResolvedSecrets {
				if sec.Type == "environment" || sec.Type == "" {
					target := sec.Target
					if target == "" {
						target = sec.Name
					}
					if target != "" {
						secretEnvKeys[target] = struct{}{}
					}
				}
			}

			for _, group := range keyGroups {
				satisfied := false
				for _, key := range group {
					if _, ok := secretEnvKeys[key]; ok {
						satisfied = true
						break
					}
					if _, ok := egressPlaceholders[key]; ok {
						satisfied = true
						break
					}
					if authCandidateKeySatisfied(key, requestEnv, rawSettingsEnv, expandedDirEnv) {
						satisfied = true
						break
					}
				}
				if !satisfied {
					// Add the canonical (first) key as required
					canonicalKey := group[0]
					required[canonicalKey] = struct{}{}
					secretInfo[canonicalKey] = api.SecretKeyInfo{Source: "auth"}
					// Record alternative key names so the hub can match
					// as_needed env vars stored under non-canonical names.
					if len(group) > 1 {
						alternatives[canonicalKey] = group[1:]
					}
				}
			}
		}

		// settingsEnvSatisfied is what the outer needs/hubHas check
		// (createAgent) folds into its own requestEnv-based env, to fill
		// keys requestEnv did not already decide (and only those — an empty
		// ResolvedEnv/Config.Env entry is never overwritten there). Built
		// per-key rather than uniformly from withDir, because an
		// auth-candidate key (GOOGLE_CLOUD_PROJECT and friends, or one of
		// this harness's own required_env names — see
		// authCandidateKeySatisfied) needs the same launch-mirroring
		// fall-through the auth-key-group check above uses: a Phase 2/3
		// requirement can name an auth-candidate key too (e.g. a settings
		// harness_configs entry other than the selected one declaring
		// GOOGLE_CLOUD_PROJECT empty), and that requirement is checked by
		// the outer code, not by the keyGroups loop above.
		authKeys := authCandidateEnvKeys(authMeta)
		settingsEnvSatisfied = make(map[string]string)
		for k := range withDir {
			if _, existed := requestEnv[k]; existed {
				continue
			}
			if _, isAuthKey := authKeys[k]; isAuthKey {
				if v, satisfied := authCandidateKeyValue(k, requestEnv, rawSettingsEnv, expandedDirEnv); satisfied {
					settingsEnvSatisfied[k] = v
				}
				continue
			}
			if v := withDir[k]; v != "" {
				settingsEnvSatisfied[k] = v
			}
		}

		// Phase 1b: Auth-required file secrets (e.g. ADC for vertex-ai).
		// When a GCP service account is assigned, the metadata server provides
		// credentials, so the ADC file is not required.
		authSecrets := harness.RequiredAuthSecretsFromConfig(authMeta, authType, gcpSAAssigned)
		if len(authSecrets) > 0 {
			// Build lookup of file-type resolved secrets by Name and Target suffix
			fileSecrets := make(map[string]struct{})
			for _, sec := range req.ResolvedSecrets {
				if sec.Type == "file" {
					fileSecrets[sec.Name] = struct{}{}
					if sec.Target != "" {
						fileSecrets[sec.Target] = struct{}{}
					}
				}
			}

			for _, as := range authSecrets {
				if _, ok := fileSecrets[as.Key]; !ok {
					// Check if any alternative env keys satisfy this requirement
					// via resolved env, inline config env, or, on a
					// workstation broker only, process env (for example an
					// operator-supplied GOOGLE_APPLICATION_CREDENTIALS) or live
					// auto_inject_gcloud_adc with a readable regular host ADC
					// file. A hosted broker's launch never reads its own env or
					// host ADC for auth (GatherAuthWithEnv in broker mode), and
					// a member-written harness config must not make it read env
					// by name.
					if !altEnvKeySatisfiedWithPolicy(req.ResolvedEnv, as.AlternativeEnvKeys, s.config.WorkstationMode, req.GitHubTokenInstallationOnly) &&
						!s.workstationAutoInjectGcloudADCSatisfied(as.Key, req.NoAuth) {
						required[as.Key] = struct{}{}
						secretInfo[as.Key] = api.SecretKeyInfo{
							Description: as.Description,
							Source:      "auth",
							Type:        "file",
						}
					}
				}
			}
		}
	}

	// Phase 2: Settings-based empty-value env key extraction
	if settings != nil {
		// Get profile harness override env keys, from all of its
		// overrides (on a flat instance, its agent_defaults)
		overrideEnvKeys, _ := settings.TierAllHarnessOverrideEnvKeys(profileName)
		for k := range overrideEnvKeys {
			required[k] = struct{}{}
		}

		// Get harness config env keys for the selected harness config only.
		if harnessConfigName != "" {
			if hcfg, ok := settings.HarnessConfigs[harnessConfigName]; ok {
				for k, v := range hcfg.Env {
					if v == "" {
						required[k] = struct{}{}
					}
				}
			}
		}
	}

	// Phase 3: Secrets declarations from settings and template

	// 3a: Settings-derived empty-value env keys are secret-eligible
	for k := range required {
		if _, exists := secretInfo[k]; !exists {
			secretInfo[k] = api.SecretKeyInfo{Source: "settings"}
		}
	}

	// 3b: Settings harness_configs[*].secrets
	if settings != nil {
		for _, hcfg := range settings.HarnessConfigs {
			for _, sec := range hcfg.Secrets {
				required[sec.Key] = struct{}{}
				secretInfo[sec.Key] = api.SecretKeyInfo{
					Description: sec.Description,
					Source:      "settings",
					Type:        sec.Type,
				}
			}
		}

		// 3c: Profile secrets (on a flat instance, its agent_defaults)
		tierSecrets, _ := settings.TierSecrets(profileName)
		for _, sec := range tierSecrets {
			required[sec.Key] = struct{}{}
			secretInfo[sec.Key] = api.SecretKeyInfo{
				Description: sec.Description,
				Source:      "settings",
				Type:        sec.Type,
			}
		}
	}

	// 3d: Template secrets (from request or local template)
	for _, sec := range req.RequiredSecrets {
		required[sec.Key] = struct{}{}
		secretInfo[sec.Key] = api.SecretKeyInfo{
			Description: sec.Description,
			Source:      "template",
			Type:        sec.Type,
		}
	}
	// Also load the template's own config. For a hub template this is the
	// hydrated copy launch uses: the broker's local project may have no
	// template of that slug, or a different one (ptone/scion#4218, P6).
	if tmpl := envGatherTemplate(context.Background(), req, hydratedTemplatePath); tmpl != nil {
		if cfg, err := tmpl.LoadConfig(); err == nil && cfg != nil {
			for _, sec := range cfg.Secrets {
				required[sec.Key] = struct{}{}
				if _, exists := secretInfo[sec.Key]; !exists {
					secretInfo[sec.Key] = api.SecretKeyInfo{
						Description: sec.Description,
						Source:      "template",
						Type:        sec.Type,
					}
				}
			}
		}
	}

	// Hub-only keys (TZ) are never required: an empty value means "unset",
	// never "ask". Only the hub supplies them for a hub-dispatched agent, so
	// asking for one would let a laptop or parent agent fill it in.
	// Likewise, for an installation-only GitHub token agent, blocked GitHub
	// token keys (GITHUB_TOKEN, GH_* aliases, SCION_USER_GITHUB_TOKEN) are
	// never gathered from the caller.
	// Runtime-supplied egress credential placeholder env keys (resolved once
	// above) are satisfied by the gateway (atenet-egress) rather than gathered
	// as raw secrets from the Hub/caller.
	omitRequiredKey := func(k string) bool {
		if agent.IsHubOnlyEnvKey(k) || (req.GitHubTokenInstallationOnly && api.IsBlockedInstallationGitHubEnvKey(k)) {
			return true
		}
		if _, isPlaceholder := egressPlaceholders[k]; isPlaceholder && secretInfo[k].Type != "file" {
			return true
		}
		return false
	}
	for k := range required {
		if omitRequiredKey(k) {
			delete(required, k)
		}
	}
	for k := range secretInfo {
		if omitRequiredKey(k) {
			delete(secretInfo, k)
		}
	}
	for k := range alternatives {
		if omitRequiredKey(k) {
			delete(alternatives, k)
		}
	}

	keys := make([]string, 0, len(required))
	for k := range required {
		keys = append(keys, k)
	}
	return keys, secretInfo, alternatives, settingsEnvSatisfied, hostedErr
}

// buildRequestEnv returns req.ResolvedEnv overridden per-key by req.Config.Env
// ("KEY=VALUE" entries) — the same starting point launch uses for opts.Env
// before resolveAuthEnvOverlay (pkg/agent/run.go) runs. Presence is kept even
// for an empty value: an explicit empty entry here blocks
// resolveAuthEnvOverlay's fill of opts.Env. For an auth-candidate key the
// preflight treats this as blocking conservatively rather than as a
// launch-exact mirror — see authCandidateKeyValue.
func buildRequestEnv(req CreateAgentRequest) map[string]string {
	env := make(map[string]string, len(req.ResolvedEnv))
	for k, v := range req.ResolvedEnv {
		env[k] = v
	}
	if req.Config != nil {
		for _, e := range req.Config.Env {
			parts := strings.SplitN(e, "=", 2)
			if len(parts) == 2 {
				env[parts[0]] = parts[1]
			}
		}
	}
	return env
}

// evaluateEnvRequirements runs extractRequiredEnvKeysChecked and computes the
// EnvRequirementsResponse (Required, HubHas, Needs, SecretInfo, Alternatives)
// shared by createAgent, startAgent, and restartAgent (ptone/scion#6101).
// A non-nil error is returned only when hosted-broker harness-config policy
// refuses a member-written harness config.
func (s *Server) evaluateEnvRequirements(req CreateAgentRequest, attemptKey, hydratedTemplatePath, hydratedHCPath string) (*EnvRequirementsResponse, error) {
	// Build a preliminary merged env for env-gather evaluation. Shared
	// with extractRequiredEnvKeys's own requestEnv so both checks start
	// from the identical presence-aware base (see buildRequestEnv).
	env := buildRequestEnv(req)

	required, secretInfo, alternatives, settingsEnv, hostedErr := s.extractRequiredEnvKeysChecked(req, hydratedTemplatePath, hydratedHCPath)
	if hostedErr != nil {
		return nil, hostedErr
	}
	// Fold in the settings/harness-config-directory env
	// extractRequiredEnvKeys resolved (its withDir, minus whatever
	// requestEnv already decided — see settingsEnvSatisfied there), but
	// only to fill genuine gaps: env above is requestEnv, which already
	// reflects what outranks settings/dir for the pod, so an existing
	// entry — even an empty one — must not be overwritten here.
	for k, v := range settingsEnv {
		if _, exists := env[k]; !exists {
			env[k] = v
		}
	}
	if s.config.Debug {
		s.envSecretLog.Debug("Env-gather: evaluating env completeness",
			"gatherEnv", req.GatherEnv,
			"projectPath", req.ProjectPath,
			"requiredKeys", len(required),
			"required", required,
		)
	}
	resp := &EnvRequirementsResponse{
		AgentID:  attemptKey,
		Required: required,
	}
	if len(required) == 0 {
		return resp, nil
	}

	// Build lookup set of keys satisfied by resolved secrets.
	secretTargets := make(map[string]struct{})
	for _, sec := range req.ResolvedSecrets {
		if sec.Type == "environment" || sec.Type == "" {
			target := sec.Target
			if target == "" {
				target = sec.Name
			}
			if target != "" {
				secretTargets[target] = struct{}{}
			}
		}
		if sec.Type == "file" {
			secretTargets[sec.Name] = struct{}{}
		}
	}

	if s.config.Debug {
		targetKeys := make([]string, 0, len(secretTargets))
		for k := range secretTargets {
			targetKeys = append(targetKeys, k)
		}
		s.envSecretLog.Debug("Env-gather: resolved secret targets available",
			"secretTargetKeys", targetKeys,
			"resolvedSecretsCount", len(req.ResolvedSecrets),
		)
	}

	var hubHas, needs []string
	for _, key := range required {
		val, hasVal := env[key]
		if hasVal && val != "" {
			hubHas = append(hubHas, key)
		} else if _, fromSecret := secretTargets[key]; fromSecret {
			hubHas = append(hubHas, key)
		} else {
			needs = append(needs, key)
		}
	}
	resp.HubHas = hubHas
	resp.Needs = needs

	if len(needs) > 0 {
		if s.config.Debug {
			s.envSecretLog.Debug("Env-gather: returning 202 with requirements",
				"required", required,
				"hubHas", hubHas,
				"needs", needs,
			)
		}
		for _, key := range needs {
			if info, ok := secretInfo[key]; ok {
				if resp.SecretInfo == nil {
					resp.SecretInfo = make(map[string]api.SecretKeyInfo)
				}
				resp.SecretInfo[key] = info
			}
			if alts, ok := alternatives[key]; ok {
				if resp.Alternatives == nil {
					resp.Alternatives = make(map[string][]string)
				}
				resp.Alternatives[key] = alts
			}
		}
		return resp, nil
	}

	if s.config.Debug {
		s.envSecretLog.Debug("Env-gather: all required keys satisfied, proceeding with start",
			"required", required,
			"hubHas", hubHas,
		)
	}
	return resp, nil
}

// startEnvGatherInput carries the resolved start/restart context needed to
// evaluate required env completeness before touching the agent container or
// mutating scion-agent.json (ptone/scion#6101, ptone/scion#6109).
type startEnvGatherInput struct {
	AgentID               string
	ProjectID             string
	ProjectPath           string
	Profile               string
	RuntimeType           string
	SharedWorkspace       bool
	NoAuth                bool
	AvailableAsNeededKeys []string
	ResolvedEnv           map[string]string
	ResolvedSecrets       []api.ResolvedSecret
	InlineConfig          *api.ScionConfig
	HarnessConfig         string
	HarnessConfigID       string
	HarnessConfigHash     string
	TemplateName          string
	TemplateID            string
	TemplateHash          string
	StartOpts             api.StartOptions
}

// evaluateStartEnvGather evaluates required env completeness for a broker
// start or restart request. When the agent's on-disk directory exists, it
// layers InlineConfig over scion-agent.json in memory (without mutating disk)
// to obtain the effective HarnessConfig, AuthSelectedType, and Env. When the
// agent directory is missing, it fails closed with ErrAgentStateDirUnavailable
// for non-reprovisionable shared-workspace starts and otherwise evaluates
// against the hydrated template and harness-config that on-the-fly
// ProvisionAgent will use.
func (s *Server) evaluateStartEnvGather(ctx context.Context, in startEnvGatherInput) (*EnvRequirementsResponse, error) {
	if in.NoAuth || in.HarnessConfig == config.ShellHarnessConfigName {
		return nil, nil
	}

	needsProvision, needsProvErr := agent.AgentNeedsProvision(ctx, in.StartOpts)
	if needsProvErr == nil && needsProvision {
		if in.SharedWorkspace && !isKubernetesRuntimeName(in.RuntimeType) && in.RuntimeType != "substrate" {
			return nil, fmt.Errorf("%w: agent %q has no broker-side state directory; re-create the agent", config.ErrAgentStateDirUnavailable, in.AgentID)
		}
	}

	synthCfg := &CreateAgentConfig{
		Profile:           in.Profile,
		HarnessConfig:     in.HarnessConfig,
		HarnessConfigID:   in.HarnessConfigID,
		HarnessConfigHash: in.HarnessConfigHash,
		Template:          in.TemplateName,
		TemplateID:        in.TemplateID,
		TemplateHash:      in.TemplateHash,
	}

	// Build merged env: on-disk scion-agent.json / InlineConfig env forms the
	// lower layer (preserving empty passthrough markers), and Hub-resolved
	// opts.Env overlays non-empty values (or absent keys) on top.
	mergedEnv := make(map[string]string, len(in.ResolvedEnv))
	if !needsProvision && in.ProjectPath != "" {
		if loaded, err := readAgentScionConfig(in.AgentID, in.ProjectPath, in.SharedWorkspace); err == nil && loaded.cfg != nil {
			effective := *loaded.cfg
			if in.InlineConfig != nil {
				effective = *config.MergeScionConfig(&effective, in.InlineConfig)
				if len(in.InlineConfig.ClearedFields) > 0 {
					s.applyClearedFields(ctx, &effective, in.ProjectPath, loaded.projectDir, filepath.Dir(loaded.path), in.AgentID, in.InlineConfig.ClearedFields)
				}
			}
			if synthCfg.HarnessConfig == "" && effective.HarnessConfig != "" {
				synthCfg.HarnessConfig = effective.HarnessConfig
			}
			if effective.AuthSelectedType != "" {
				synthCfg.HarnessAuth = effective.AuthSelectedType
			}
			for k, v := range effective.Env {
				mergedEnv[k] = v
			}
		}
	} else if in.InlineConfig != nil {
		if synthCfg.HarnessConfig == "" && in.InlineConfig.HarnessConfig != "" {
			synthCfg.HarnessConfig = in.InlineConfig.HarnessConfig
		}
		if in.InlineConfig.AuthSelectedType != "" {
			synthCfg.HarnessAuth = in.InlineConfig.AuthSelectedType
		}
		for k, v := range in.InlineConfig.Env {
			mergedEnv[k] = v
		}
	}

	if synthCfg.HarnessConfig == config.ShellHarnessConfigName {
		return nil, nil
	}

	for k, v := range in.ResolvedEnv {
		if existing, exists := mergedEnv[k]; !exists || existing == "" || v != "" {
			mergedEnv[k] = v
		}
	}

	synthReq := CreateAgentRequest{
		ID:                    in.AgentID,
		Name:                  in.AgentID,
		ProjectID:             in.ProjectID,
		ProjectPath:           in.ProjectPath,
		Config:                synthCfg,
		InlineConfig:          in.InlineConfig,
		ResolvedEnv:           mergedEnv,
		ResolvedSecrets:       in.ResolvedSecrets,
		GatherEnv:             true,
		AvailableAsNeededKeys: in.AvailableAsNeededKeys,
		NoAuth:                in.NoAuth,
	}

	hydratedTemplatePath := in.StartOpts.Template
	if hydratedTemplatePath == "" {
		hydratedTemplatePath = in.StartOpts.TemplateEnvSource
	}
	hydratedHCPath := in.StartOpts.HarnessConfigPath

	return s.evaluateEnvRequirements(synthReq, in.AgentID, hydratedTemplatePath, hydratedHCPath)
}

// rawSettingsHarnessEnv returns the resolved harness-config env
// (harness_configs.<h>.env plus profiles.<p>.harness_overrides.<h>.env,
// merged by settings.ResolveHarnessConfig) unfiltered — including any
// explicitly empty values, which matter to fillAbsentEnv's presence check.
func rawSettingsHarnessEnv(settings *config.VersionedSettings, profileName, harnessConfigName string) map[string]string {
	if settings == nil || harnessConfigName == "" {
		return nil
	}
	hcEntry, err := settings.ResolveHarnessConfig(profileName, harnessConfigName)
	if err != nil {
		return nil
	}
	return hcEntry.Env
}

// fillAbsentEnv returns base with each key from fill added, but only when
// base does not already contain that key — even an empty value in base
// counts as present and blocks the fill. This mirrors resolveAuthEnvOverlay
// (pkg/agent/run.go), which writes a settings-resolved env value into
// opts.Env only when the key is not already there.
func fillAbsentEnv(base, fill map[string]string) map[string]string {
	merged := make(map[string]string, len(base)+len(fill))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range fill {
		if _, exists := merged[k]; !exists {
			merged[k] = v
		}
	}
	return merged
}

// fillAbsentDirEnv is fillAbsentEnv for the harness-config directory's own
// env. expandedDirEnv must already be expanded (expandDirEnv) — callers
// share one expanded view between this function and authCandidateKeyValue
// rather than each re-deriving it, so both agree on what a dir key expands
// to.
func fillAbsentDirEnv(base, expandedDirEnv map[string]string) map[string]string {
	merged := make(map[string]string, len(base)+len(expandedDirEnv))
	for k, v := range base {
		merged[k] = v
	}
	for k, v := range expandedDirEnv {
		if _, exists := merged[k]; !exists {
			merged[k] = v
		}
	}
	return merged
}

// altEnvKeySatisfied reports whether any of altKeys has a non-empty value in
// resolvedEnv or, when processEnv is set (a workstation broker) and for names
// not refused for agents (util.IsAgentRefusedHostEnvName), in this process's
// env.
func altEnvKeySatisfied(resolvedEnv map[string]string, altKeys []string, processEnv bool) bool {
	return altEnvKeySatisfiedWithPolicy(resolvedEnv, altKeys, processEnv, false)
}

// altEnvKeySatisfiedWithPolicy is altEnvKeySatisfied with an optional
// installation-only GitHub token policy: when githubTokenInstallationOnly is
// true, blocked GitHub token env keys are never satisfied from the broker
// process environment.
func altEnvKeySatisfiedWithPolicy(resolvedEnv map[string]string, altKeys []string, processEnv, githubTokenInstallationOnly bool) bool {
	for _, altKey := range altKeys {
		if v, ok := resolvedEnv[altKey]; ok && v != "" {
			return true
		}
		if !processEnv || util.IsAgentRefusedHostEnvName(altKey) {
			continue
		}
		if githubTokenInstallationOnly && api.IsBlockedInstallationGitHubEnvKey(altKey) {
			continue
		}
		if v := os.Getenv(altKey); v != "" {
			return true
		}
	}
	return false
}

// workstationAutoInjectGcloudADCSatisfied reports whether a workstation broker
// will satisfy the gcloud-adc file secret at agent start via
// auto_inject_gcloud_adc (pkg/runtimebroker/start_context.go). Reading global
// settings and checking the host ADC file live keeps Phase 1b env-gather
// consistent with runtime toggles of auto_inject_gcloud_adc without mutating
// the server process environment.
func (s *Server) workstationAutoInjectGcloudADCSatisfied(secretKey string, noAuth bool) bool {
	if !s.config.WorkstationMode || noAuth || secretKey != "gcloud-adc" {
		return false
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	return workstationGcloudADCReady(globalDir, home)
}

func workstationGcloudADCReady(globalDir, home string) bool {
	if globalDir == "" || home == "" {
		return false
	}
	vs, err := config.LoadSingleFileVersioned(globalDir)
	if err != nil || vs == nil || !vs.AutoInjectGcloudADC {
		return false
	}
	adcPath := filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
	return isReadableRegularFile(adcPath)
}

// authCandidateKeyValue returns the value key — a GCP-shared name or one of
// the harness's own auth required_env names — would have in the container,
// resolved the way launch actually resolves it, which differs from an
// ordinary key's requestEnv/settings/dir layering (withDir,
// fillAbsentDirEnv). satisfied reports whether that value is non-empty.
// bundleDirEnv must be evaluated via agent.BundleEnvLayer, the same map
// fillAbsentDirEnv consults, so both agree on the literal bundle entries.
//
// After auth resolves, run.go's Start deletes any such key from opts.Env
// whenever its value did not make it into the resolved auth's EnvVars —
// which only ever carries non-empty values (pkg/agent/run.go, the
// isAuthEnvKey / configAuthEnvKeySet deletion loop; copied here rather than
// imported to avoid depending on that package's unexported details — keep
// in sync if that list changes). So an empty settings value for one of
// these keys does not block the directory the way it would for an ordinary
// key: deleting it from opts.Env clears the way for the bundle env layer to
// supply the container's value.
//
// An empty requestEnv (ResolvedEnv/Config.Env) entry is still treated as
// blocking, conservatively, rather than as a launch-exact mirror.
func authCandidateKeyValue(key string, requestEnv, rawSettingsEnv, bundleDirEnv map[string]string) (value string, satisfied bool) {
	if v, ok := requestEnv[key]; ok {
		return v, v != ""
	}
	if v, ok := rawSettingsEnv[key]; ok && v != "" {
		return v, true
	}
	if v, ok := bundleDirEnv[key]; ok {
		return v, v != ""
	}
	return "", false
}

// authCandidateKeySatisfied is authCandidateKeyValue's satisfaction check,
// for callers that only need the bool.
func authCandidateKeySatisfied(key string, requestEnv, rawSettingsEnv, expandedDirEnv map[string]string) bool {
	_, satisfied := authCandidateKeyValue(key, requestEnv, rawSettingsEnv, expandedDirEnv)
	return satisfied
}

// authCandidateEnvKeys returns the set of env keys run.go's Start treats as
// "auth-candidate" for the empty-value deletion authCandidateKeyValue
// describes: the GCP shared names, plus every required_env name declared
// across the harness's auth metadata (mirrors pkg/agent's
// configAuthEnvKeySet, copied for the same reason as authCandidateKeyValue).
func authCandidateEnvKeys(authMeta *config.HarnessAuthMetadata) map[string]struct{} {
	keys := map[string]struct{}{
		"GOOGLE_CLOUD_PROJECT":        {},
		"GCP_PROJECT":                 {},
		"ANTHROPIC_VERTEX_PROJECT_ID": {},
		"GOOGLE_CLOUD_REGION":         {},
		"CLOUD_ML_REGION":             {},
		"GOOGLE_CLOUD_LOCATION":       {},
	}
	if authMeta != nil {
		for _, authType := range authMeta.Types {
			for _, req := range authType.RequiredEnv {
				for _, k := range req.AnyOf {
					keys[k] = struct{}{}
				}
			}
		}
	}
	return keys
}

// resolveHarnessConfigForEnvGather determines the harness-config name for the
// env-gather flow (pre-provisioning secret key extraction). It uses the unified
// config.ResolveHarnessConfigName with a broker-specific fallback: if the
// template name matches a valid harness-config directory or settings entry,
// it is used as the harness-config name.
func (s *Server) resolveHarnessConfigForEnvGather(req CreateAgentRequest, settings *config.VersionedSettings) string {
	// Broker-specific: treat template name as harness-config if it matches a
	// known harness-config directory or settings entry.
	cliFlag := ""
	if req.Config != nil {
		cliFlag = req.Config.HarnessConfig
	}
	if cliFlag == "" && req.Config != nil && req.Config.Template != "" && req.Config.Template != config.ShellHarnessConfigName {
		tpl := req.Config.Template
		if req.ProjectPath != "" {
			if _, err := config.FindHarnessConfigDir(tpl, harnessConfigProjectTier(req.ProjectPath)); err == nil {
				cliFlag = tpl
			}
		}
		if cliFlag == "" && settings != nil {
			if _, ok := settings.HarnessConfigs[tpl]; ok {
				cliFlag = tpl
			}
		}
	}

	profileName := ""
	if req.Config != nil {
		profileName = req.Config.Profile
	}

	res, err := config.ResolveHarnessConfigName(config.HarnessConfigInputs{
		CLIFlag:     cliFlag,
		Settings:    settings,
		ProfileName: profileName,
	})
	if err != nil {
		return ""
	}
	return res.Name
}

// hasAgentInProjectOrUnlabeled reports whether any entry may stand for an
// agent of projectID (matchesAgentProject): one identified as belonging to
// it, or one with no project identity accepted by legacyEntryInProject.
func hasAgentInProjectOrUnlabeled(agents []api.AgentInfo, projectID string) bool {
	for _, info := range agents {
		if matchesAgentProject(info, projectID) {
			return true
		}
	}
	return false
}

// resolveAgentRuntimeTarget finds the manager/runtime pair that contains an
// existing agent. Keeping the pair together prevents manager-based and direct
// runtime operations from drifting to different backends.
//
// A flat instance has a single manager/runtime pair and no auxiliary
// runtimes, so every path here, the fallbacks included, returns that pair.
// Its manager is owner-filtered (agent.OwnerScope): a List error or a miss
// never widens the search to unowned objects or bare names. The caller's
// operation then runs through the same owner-filtered manager and reports
// the agent as not found or unavailable.
func (s *Server) resolveAgentRuntimeTarget(ctx context.Context, id, projectID string) (agent.Manager, scionrt.Runtime) {
	if mgr, rt, found := s.findAgentRuntimeTarget(ctx, id, projectID); found {
		return mgr, rt
	}
	return s.fallbackAgentRuntimeTarget(ctx)
}

// fallbackAgentRuntimeTarget returns the manager/runtime pair to use when an
// agent lookup found no matching container: the agent's own runtime when known,
// else the first allowed auxiliary runtime when a recorded runtime type
// excludes the default, else the default pair.
func (s *Server) fallbackAgentRuntimeTarget(ctx context.Context) (agent.Manager, scionrt.Runtime) {
	// The agent's own runtime, when known, is the fallback too: the agent
	// is gone from it (or it could not be listed), and the operation
	// reports that from there rather than from an unrelated runtime.
	if own := s.ownRuntimeFor(ctx); own != nil {
		return own.mgr, own.rt
	}

	// Default fallback — the agent may have already been removed or the
	// runtime is genuinely the default one (e.g. pod already deleted). With
	// a recorded runtime type the fallback stays within that type: the first
	// allowed runtime (applyRecordedRuntime only restricts to a type that
	// has one).
	if !s.defaultRuntimeAllowed(ctx) {
		if auxRuntimes := s.sortedAuxiliaryRuntimesFor(ctx); len(auxRuntimes) > 0 {
			return auxRuntimes[0].Manager, auxRuntimes[0].Runtime
		}
	}
	mgr, rt, _ := s.defaultPair()
	return mgr, rt
}

// findAgentRuntimeTarget searches the runtimes a request carrying ctx may
// target, default first, for agent id and returns the manager/runtime pair
// that lists it. found is false when no runtime lists it (a failed List
// counts as not listing it).
func (s *Server) findAgentRuntimeTarget(ctx context.Context, id, projectID string) (agent.Manager, scionrt.Runtime, bool) {
	slug := strings.ToLower(id)
	filter := map[string]string{"scion.name": slug}
	if projectID != "" {
		filter["scion.project_id"] = projectID
	}

	// The agent's own runtime, when known, is the only one searched.
	if own := s.ownRuntimeFor(ctx); own != nil {
		agents, err := own.mgr.List(ctx, filter)
		if err == nil && len(agentsForProject(agents, projectID)) > 0 {
			return own.mgr, own.rt, true
		}
		if projectID != "" {
			agents, err := own.mgr.List(ctx, map[string]string{"scion.name": slug})
			if err == nil && hasAgentInProjectOrUnlabeled(agents, projectID) {
				return own.mgr, own.rt, true
			}
		}
		return nil, nil, false
	}

	// A recorded runtime type (ptone/scion#2748) restricts the search to
	// runtimes of that type; without one every runtime is searched.
	useDefault := s.defaultRuntimeAllowed(ctx)
	defMgr, defRT, _ := s.defaultPair()

	// Try the default runtime first.
	if useDefault && defMgr != nil {
		agents, err := defMgr.List(ctx, filter)
		if err == nil && len(agentsForProject(agents, projectID)) > 0 {
			return defMgr, defRT, true
		}
	}

	// Snapshot the auxiliary runtimes, sorted by identity, so manager calls
	// happen without the lock and in a deterministic order — more than one
	// auxiliary runtime can share a type (see auxiliaryRuntimeIdentity).
	auxRuntimes := s.sortedAuxiliaryRuntimesFor(ctx)

	for _, aux := range auxRuntimes {
		auxAgents, auxErr := aux.Manager.List(ctx, filter)
		if auxErr == nil && len(agentsForProject(auxAgents, projectID)) > 0 {
			return aux.Manager, aux.Runtime, true
		}
	}

	// If project-scoped lookup found nothing, retry without project filter.
	// This supports pre-existing containers and solo/CLI mode.
	if projectID != "" {
		fallbackFilter := map[string]string{"scion.name": slug}
		if useDefault && defMgr != nil {
			agents, err := defMgr.List(ctx, fallbackFilter)
			if err == nil && hasAgentInProjectOrUnlabeled(agents, projectID) {
				return defMgr, defRT, true
			}
		}
		for _, aux := range auxRuntimes {
			auxAgents, auxErr := aux.Manager.List(ctx, fallbackFilter)
			if auxErr == nil && hasAgentInProjectOrUnlabeled(auxAgents, projectID) {
				return aux.Manager, aux.Runtime, true
			}
		}
	}

	return nil, nil, false
}

// resolveManagerForAgent returns the manager for an existing agent so
// lifecycle operations target the backend where that agent is running.
func (s *Server) resolveManagerForAgent(ctx context.Context, id, projectID string) agent.Manager {
	manager, _ := s.resolveAgentRuntimeTarget(ctx, id, projectID)
	return manager
}

// allManagers returns the default manager plus every distinct auxiliary
// runtime's manager, in deterministic (sorted-by-identity) order. Used by
// resolveDeleteTarget, currentRunID (a failed start's run report) and the
// stop path's record-less-actor probe (recordlessActorProbe) to search
// every registered runtime rather than only the one a slug-based lookup
// happens to resolve to first — a record-less actor (see
// RecordlessActorProber) never matches a slug-based lookup at all, so that
// lookup must not be relied on here.
//
// A recorded runtime type on ctx (ptone/scion#2748) limits the list to
// runtimes of that type.
//
// When the agent's own runtime is known (ensureAgentOwnRuntime), it is the
// only manager returned.
func (s *Server) allManagers(ctx context.Context) []agent.Manager {
	if own := s.ownRuntimeFor(ctx); own != nil {
		return []agent.Manager{own.mgr}
	}
	var managers []agent.Manager
	defMgr := s.currentManager()
	if s.defaultRuntimeAllowed(ctx) {
		managers = append(managers, defMgr)
	}
	for _, aux := range s.sortedAuxiliaryRuntimesFor(ctx) {
		if aux.Manager != nil && aux.Manager != defMgr {
			managers = append(managers, aux.Manager)
		}
	}
	return managers
}

// resolveRuntimeForAgent returns the runtime for direct operations such as
// exec and log retrieval.
func (s *Server) resolveRuntimeForAgent(ctx context.Context, id, projectID string) scionrt.Runtime {
	_, runtime := s.resolveAgentRuntimeTarget(ctx, id, projectID)
	return runtime
}

// resolveRuntimeNameForOpts returns the settings-declared runtime type opts
// would resolve to (e.g. "docker", "kubernetes", "remote"), without
// resolveManagerForOpts's side effects when the resolved runtime differs
// from the broker's default: building a real runtime client (a Kubernetes or
// Cloud Run client, for example, via resolveAuxiliaryRuntime) and caching it in
// auxiliaryRuntimes. Callers that only need the name — currently just the
// auth preflight (extractRequiredEnvKeys) — use this instead, so a create to
// a non-default runtime does not build and cache a throwaway client purely
// to read its name; buildStartContext's own later, authoritative resolution
// (via resolveManagerForOpts) builds the real one.
//
// Its error is lenientProfileError's under profileCreate (or
// missingSettingsProfileError when settings failed to load), the same one
// resolveManagerForOptsStrict(profileCreate) returns for this dispatch: an
// unresolvable requested profile, non-empty active_profile, or profile runtime
// in either the Hub's stored profiles or the broker's settings. createAgent
// uses it to refuse such a create before the auth and env checks
// (ptone/scion#4888, ptone/scion#3817). The name returned with it is the
// default runtime's.
//
// This mirrors resolveManagerForOpts's own ForceRuntime-then-settings logic
// rather than sharing it, specifically so resolveManagerForOpts itself can
// stay identical to its upstream counterpart. Keep the two in sync by hand:
// a change to one of ForceRuntime handling, the settings load, or
// vs.ResolveRuntime's call here should be mirrored in the other.
//
// Unlike resolveManagerForOpts, this never calls runtime.GetRuntime
// (factory.go), so it returns settings.yaml's raw type rather than
// GetRuntime's normalized or auto-detected name. The two names can differ —
// "remote"/"k8s" where GetRuntime would normalize to "kubernetes",
// "local"/"auto" where GetRuntime would auto-detect a concrete runtime, a
// Cloud Run override of a "docker" profile, or an unrecognized type string —
// but isKubernetesRuntimeName classifies all of these identically either
// way. The one case where the classification itself can differ is a
// Kubernetes-type profile whose client fails to build: GetRuntime then
// returns the sentinel type "error" (not Kubernetes), while this function
// still returns the original Kubernetes-type string, so the preflight sees
// Kubernetes (passthrough) where the real dispatch would not. This is
// harmless: that dispatch fails on the unusable "error" runtime regardless,
// so the caller never runs with credentials the preflight shouldn't have
// promised — it only turns a would-be preflight message into a later
// runtime-error message instead.
func (s *Server) resolveRuntimeNameForOpts(opts api.StartOptions) (string, error) {
	name, _, err := s.resolveRuntimePreflightForOpts(opts)
	return name, err
}

func (s *Server) resolveRuntimePreflightForOpts(opts api.StartOptions) (string, map[string]string, error) {
	defRT := s.currentRuntime()
	if s.isFlat() {
		return defRT.Name(), scionrt.RuntimeEgressPlaceholderEnv(defRT), nil
	}
	substratePlaceholders := func(vs *config.VersionedSettings, profile string, rtCfg config.V1RuntimeConfig) map[string]string {
		if rtCfg.Substrate == nil {
			return nil
		}
		if scionrt.ValidateOperatorOnlySubstrateProfile(vs, profile) != nil {
			return nil
		}
		if substrate.Validate(rtCfg.Substrate) != nil {
			return nil
		}
		return substrate.EgressPlaceholderEnv(*rtCfg.Substrate)
	}
	if s.config.ForceRuntime != "" {
		// Mirror resolveForcedManagerForOpts for per-profile runtimes (such as
		// substrate): when an explicit profile names a valid config of the
		// forced runtime type, use that profile's own placeholder env map
		// rather than the default instance's. When multiple profiles exist for
		// the forced runtime and the explicit profile cannot be resolved, fail
		// closed before hydration or env-gather just like
		// resolveForcedManagerForOpts.
		if opts.Profile != "" && canonicalRuntimeTypeName(s.config.ForceRuntime) == "substrate" {
			projectDir, _ := config.GetResolvedProjectDir(opts.ProjectPath)
			if vs, _, err := s.loadRuntimeSettings(projectDir); err == nil && vs != nil {
				rtCfg, runtimeType, rerr := vs.ResolveRuntime(opts.Profile)
				if rerr != nil {
					if countProfilesForRuntimeType(vs, s.config.ForceRuntime) > 1 {
						if perr := s.lenientProfileError(opts, profileCreate, projectDir, vs, rerr); perr != nil {
							return defRT.Name(), nil, perr
						}
						return defRT.Name(), nil, fmt.Errorf("%w: agent %q: %w", errProfileUnresolved, opts.Name, rerr)
					}
				} else if canonicalRuntimeTypeName(runtimeType) == canonicalRuntimeTypeName(s.config.ForceRuntime) {
					return runtimeType, substratePlaceholders(vs, opts.Profile, rtCfg), nil
				}
			}
		}
		if s.config.ForceRuntime == defRT.Name() {
			return defRT.Name(), scionrt.RuntimeEgressPlaceholderEnv(defRT), nil
		}
		if aux, ok := s.findAuxiliaryRuntimeByType(s.config.ForceRuntime); ok {
			return aux.Runtime.Name(), scionrt.RuntimeEgressPlaceholderEnv(aux.Runtime), nil
		}
		s.agentLifecycleLog.Warn("ForceRuntime does not match default runtime, falling back to settings resolution", "force_runtime", s.config.ForceRuntime, "default_runtime", defRT.Name())
	}

	projectDir, _ := config.GetResolvedProjectDir(opts.ProjectPath)
	vs, _, err := s.loadRuntimeSettings(projectDir)
	if err != nil {
		s.agentLifecycleLog.Warn("failed to load project settings for runtime resolution; using broker default runtime",
			"projectDir", projectDir, "error", err)
	}
	if vs == nil {
		if opts.Profile != "" {
			return defRT.Name(), scionrt.RuntimeEgressPlaceholderEnv(defRT), s.missingSettingsProfileError(opts, projectDir, err)
		}
		return defRT.Name(), scionrt.RuntimeEgressPlaceholderEnv(defRT), nil
	}

	// ResolveRuntime("") uses vs.ActiveProfile as the fallback.
	rtCfg, runtimeType, err := vs.ResolveRuntime(opts.Profile)
	if err != nil {
		// An unresolvable profile on create fails the dispatch, as
		// resolveManagerForOptsStrict(profileCreate) does, so the caller can
		// report it before any auth or env check (ptone/scion#4888, ptone/scion#3817).
		if perr := s.lenientProfileError(opts, profileCreate, projectDir, vs, err); perr != nil {
			return defRT.Name(), scionrt.RuntimeEgressPlaceholderEnv(defRT), perr
		}
		// Zero-profile fallback (no requested profile and no active_profile).
		return defRT.Name(), scionrt.RuntimeEgressPlaceholderEnv(defRT), nil
	}
	if runtimeType == "substrate" {
		return runtimeType, substratePlaceholders(vs, opts.Profile, rtCfg), nil
	}
	if runtimeType == defRT.Name() && !scionrt.HasPerProfileInstances(defRT) {
		return runtimeType, scionrt.RuntimeEgressPlaceholderEnv(defRT), nil
	}
	return runtimeType, nil, nil
}

// resolveManagerForOpts returns the appropriate agent.Manager for the given
// start options, along with the name of the runtime type it resolved to
// (e.g. "docker", "kubernetes" — the same string runtime.Runtime.Name()
// returns). It loads the project's settings to determine the effective
// runtime. If the resolved runtime differs from the broker's default, a
// temporary manager is created and cached. Otherwise the broker's shared
// manager is returned.
//
// The resolved runtime-type string is also the single source of truth for
// every runtime-conditional decision made elsewhere for the same dispatch
// (e.g. buildStartContext's Kubernetes/GCP-identity-mode check,
// start_context.go, ptone/scion#2328). A broker can register more than one
// profile (e.g. a "docker" and a "kubernetes" profile on the same broker),
// so the profile this specific dispatch names — not the broker's default
// runtime — decides which one is actually used. buildStartContext itself
// calls this once and reuses the result for both the GCP-identity check and
// the manager it returns; start/restart call it again after their own,
// later saved-profile resolution (handlers.go), since that can resolve
// differently from buildStartContext's own earlier call. The auth preflight
// needs only the name, not a manager — see resolveRuntimeNameForOpts, above.
//
// When opts.Profile is empty, the project's active profile (from settings.yaml)
// is used. This ensures the broker respects the project's configured runtime
// even when no explicit --profile flag is passed.
//
// The result is resolveManagerForOptsStrict's, with its error dropped: on
// the error-carrying returns it still holds the agent runtime's default manager.
func (s *Server) resolveManagerForOpts(opts api.StartOptions) runtimeResolution {
	res, _ := s.resolveManagerForOptsStrict(opts, profileLenient)
	return res
}

// resolutionKind classifies the branch a runtime resolver returned
// (Kubernetes placement defaults, ptone/scion#5085). It is carried in
// runtimeResolution and not consulted by the resolvers or their callers.
type resolutionKind int

const (
	// resolutionUnset: not classified. Profile resolution for an empty
	// opts.Profile is left unset: the resolver cannot tell a create (whose
	// project active profile is its selection profile) from an existing
	// agent with no recorded profile. Choosing that signal is deferred to
	// the change that consumes How.
	resolutionUnset resolutionKind = iota
	// resolutionProfile: a profile found in settings was resolved for a
	// non-empty opts.Profile.
	resolutionProfile
	// resolutionUnrecorded: an existing agent with no recorded profile,
	// started on the runtime its container was found on (the pin).
	resolutionUnrecorded
	// resolutionForced: the forced runtime (ServerConfig.ForceRuntime)
	// resolved to a registered runtime.
	resolutionForced
	// resolutionFlat: a flat instance's single runtime.
	resolutionFlat
	// resolutionDefaultFallback: the agent runtime's default runtime, because
	// there were no project settings (non-strict) or the default or
	// requested profile did not resolve.
	resolutionDefaultFallback
	// resolutionErrorRuntime: the profile's runtime failed to build; the
	// manager wraps the error runtime and is stored in no holder.
	resolutionErrorRuntime
)

// String returns the kind's name.
func (k resolutionKind) String() string {
	switch k {
	case resolutionProfile:
		return "profile"
	case resolutionUnrecorded:
		return "unrecorded"
	case resolutionForced:
		return "forced"
	case resolutionFlat:
		return "flat"
	case resolutionDefaultFallback:
		return "defaultFallback"
	case resolutionErrorRuntime:
		return "errorRuntime"
	default:
		return "unset"
	}
}

// runtimeResolution is a runtime resolver's result: the manager, the
// runtime and the runtime's build record, all from one holder (a
// defaultPair snapshot, an auxiliary runtime, the pin, or a fresh build),
// with the runtime type name callers use. How, Profile and DispatchEntry
// describe how it was chosen (Kubernetes placement defaults,
// ptone/scion#5085); they are carried, not consulted.
type runtimeResolution struct {
	Manager agent.Manager
	Runtime scionrt.Runtime
	Record  config.RuntimeBuildRecord

	// RuntimeType is the resolved runtime's name (runtime.Runtime.Name()).
	RuntimeType string

	How resolutionKind
	// Profile is the selection profile resolved: opts.Profile, else the
	// settings' active profile. DispatchEntry is the runtimes key that
	// profile names, from the same settings read. Both are empty when no
	// profile was resolved from settings. Cause is reserved for a fixed
	// cause and is not set yet.
	Profile, DispatchEntry, Cause string
	// Agent names the agent in placement fixed causes; set by forCreate
	// and forExistingAgent (placement_resolve.go), which also settle How
	// for a profile resolution with an empty selection profile.
	Agent string
}

// defaultResolution is a resolution to the default holder from one
// defaultPair snapshot.
func defaultResolution(mgr agent.Manager, rt scionrt.Runtime, rec config.RuntimeBuildRecord, how resolutionKind) runtimeResolution {
	return runtimeResolution{Manager: mgr, Runtime: rt, Record: rec, RuntimeType: rt.Name(), How: how}
}

// pinnedRuntime is the runtime an existing agent's container was found
// on, as a manager, its runtime, the runtime's name, and the runtime's
// build record. The zero value pins nothing.
type pinnedRuntime struct {
	mgr    agent.Manager
	rt     scionrt.Runtime
	name   string
	record config.RuntimeBuildRecord
}

// pinnedRuntimeOf returns the pin for mgr on rt, with rt's build record;
// the zero value when rt is nil. Restart passes match.runtime and
// match.record; when match.runtime is nil it keeps today's fallback
// rt = runtimeOfManager(mgr) (name from it) with a ZERO record, and the
// zero pin when both are nil, as today (restartPin).
func pinnedRuntimeOf(mgr agent.Manager, rt scionrt.Runtime, rec config.RuntimeBuildRecord) pinnedRuntime {
	if rt == nil {
		return pinnedRuntime{}
	}
	return pinnedRuntime{mgr: mgr, rt: rt, name: rt.Name(), record: rec}
}

// otherRuntimeMatch is the agent match a restart builds for the one
// container its walk of the other runtimes found. The runtime is paired
// with the candidate's manager through runtimeOfManager, so the record is
// the zero value: a record is never paired through runtimeOfManager, and a
// pin taken from this match carries no build record.
func (s *Server) otherRuntimeMatch(slug string, c agentCandidate) (agentMatch, error) {
	return agentMatchFrom(slug, []api.AgentInfo{c.entry}, c.mgr, s.runtimeOfManager(c.mgr), config.RuntimeBuildRecord{})
}

// restartPin is the pin a restart takes for the agent match it stops: the
// match's runtime and record, or, when the match has no runtime, the
// runtime behind its manager (runtimeOfManager) with a zero record, since a
// record is never paired through runtimeOfManager. Both nil: the zero pin.
func (s *Server) restartPin(match agentMatch) pinnedRuntime {
	if match.runtime != nil {
		return pinnedRuntimeOf(match.manager, match.runtime, match.record)
	}
	return pinnedRuntimeOf(match.manager, s.runtimeOfManager(match.manager), config.RuntimeBuildRecord{})
}

// resolveExistingAgentManager is resolveManagerForOptsStrict for an
// existing agent's start or restart. When the agent has no saved or
// provisioned profile (opts.Profile is empty) and its container was found
// on a runtime (pin), that runtime is used instead of the project's active
// profile, so the agent starts where it was found. A forced runtime
// (ServerConfig.ForceRuntime) still takes precedence when it resolves to a
// registered runtime; one that resolves to none is ignored by
// resolveManagerForOptsStrict, so it does not drop the pin either.
func (s *Server) resolveExistingAgentManager(opts api.StartOptions, mode profileResolution, pin pinnedRuntime) (runtimeResolution, error) {
	if s.existingAgentUsesPin(opts, pin) {
		return runtimeResolution{Manager: pin.mgr, Runtime: pin.rt, Record: pin.record, RuntimeType: pin.name, How: resolutionUnrecorded}, nil
	}
	return s.resolveManagerForOptsStrict(opts, mode)
}

// existingAgentUsesPin reports whether resolveExistingAgentManager returns
// the pinned runtime for opts: no profile, a pin, no forced runtime, and the
// pinned runtime is not a stale unhardened DockerRuntime while operator
// settings enforce hardened Docker.
func (s *Server) existingAgentUsesPin(opts api.StartOptions, pin pinnedRuntime) bool {
	if opts.Profile != "" || pin.mgr == nil || pin.name == "" {
		return false
	}
	_, forced := s.forcedRuntime()
	if forced {
		return false
	}
	return staleUnhardenedDockerFallbackErr(pin.rt) == nil
}

// pinnedCloudRunEntry returns, for rejectCloudRunIdentityRuntimeChange, the
// global runtime entry the pinned runtime was built from when
// resolveExistingAgentManager runs opts on the pin ("" when the pin records
// none), or nil when it does not use the pin.
func (s *Server) pinnedCloudRunEntry(opts api.StartOptions, pin pinnedRuntime) *string {
	if s.isFlat() || !s.existingAgentUsesPin(opts, pin) {
		return nil
	}
	entry := ""
	if pin.record.Present {
		entry = pin.record.EntryName
	}
	return &entry
}

// profileResolution selects how resolveManagerForOptsStrict treats a
// profile it cannot resolve.
type profileResolution int

const (
	// profileLenient falls back to the broker's default runtime, as for an
	// existing agent with no recorded profile or non-dispatch lookups.
	profileLenient profileResolution = iota
	// profileCreate is for create, provision-only and reprovision dispatches
	// (ptone/scion#3817).
	profileCreate
	// profileStrict is for an existing agent's Hub-sent profile (an agent
	// without image provenance). A profile that does not resolve returns
	// errSavedProfileUnresolved.
	profileStrict
	// profileStrictProvisioned is for the profile recorded in an agent's
	// broker-side image provenance: errSavedProfileUnresolved, naming the
	// provisioned profile and how to recover.
	profileStrictProvisioned
)

// existingAgentProfileResolution returns the resolution mode for an existing
// agent's start/restart: lenient without a profile, otherwise strict
// (profileStrictProvisioned for a profile from image provenance).
func existingAgentProfileResolution(profile string, provisioned bool) profileResolution {
	switch {
	case profile == "":
		return profileLenient
	case provisioned:
		return profileStrictProvisioned
	default:
		return profileStrict
	}
}

// errSavedProfileUnresolved marks a start or restart of an existing agent
// whose saved profile (agent-info.json) cannot be resolved against the
// project's settings, so the broker cannot tell which runtime holds the
// agent. Handlers return it as a retryable 503 (RuntimeUnavailable) rather
// than running the agent on the broker's default runtime (ptone/scion#2709).
var errSavedProfileUnresolved = errors.New("saved runtime profile cannot be resolved")

// errDefaultProfileUnresolved marks a dispatch that needs the broker's
// default profile (active_profile) when the Hub's stored profiles, applied
// through the settings overlay, do not define it and do not hold exactly
// one profile to use instead (config.ActiveProfileError). Handlers return
// it as a retryable 503, like errSavedProfileUnresolved; it is never a
// startup error, so a broker whose agents all carry their own profile still
// runs.
var errDefaultProfileUnresolved = errors.New("default runtime profile cannot be resolved")

// errProfileUnresolved marks a dispatch that names a profile (not an
// existing agent's saved one, e.g. a create) which the Hub's stored
// profiles, applied through the settings overlay, do not define. Handlers
// return it as a retryable 503; the dispatch never falls back to the
// broker's default runtime.
var errProfileUnresolved = errors.New("requested runtime profile cannot be resolved")

// errProfileRuntimeUnresolved marks a dispatch whose profile (named, or
// the default profile) is one of the Hub's stored profiles but names a
// runtime the stored settings do not define
// (*config.StoredProfileRuntimeNotFoundError, ptone/scion#4889). Handlers
// return it as a 503, like errProfileUnresolved; the dispatch never falls
// back to the broker's default runtime.
var errProfileRuntimeUnresolved = errors.New("runtime profile's runtime cannot be resolved")

// settingsProfileUnresolvedError carries the client-safe description and the
// unresolved profile name for a non-overlay create/provision/reprovision
// profile resolution failure (ptone/scion#3817), matching the
// profile_unresolved detail shape of the Hub stored-profile errors when
// SettingsUnavailable is false.
type settingsProfileUnresolvedError struct {
	Profile             string
	Text                string
	SettingsUnavailable bool
}

func (e *settingsProfileUnresolvedError) Error() string {
	return e.Text
}

// availableSettingsProfiles formats the selectable profile names defined in vs
// (excluding retained built-ins from the primary list and appending them as
// StoredProfileNotFoundError does), or "none" when vs defines no profiles.
func availableSettingsProfiles(vs *config.VersionedSettings) string {
	if vs == nil || len(vs.Profiles) == 0 {
		return "none"
	}
	retainedSet := make(map[string]bool)
	retained := vs.RetainedProfileNames()
	for _, r := range retained {
		retainedSet[r] = true
	}
	names := make([]string, 0, len(vs.Profiles))
	for name := range vs.Profiles {
		if !retainedSet[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	out := "none"
	if len(names) > 0 {
		out = strings.Join(names, ", ")
	}
	if len(retained) > 0 {
		out += "; retained built-in: " + strings.Join(retained, ", ")
	}
	return out
}

// availableSettingsRuntimes formats the sorted runtime names defined in vs, or
// "none" when vs defines no runtimes.
func availableSettingsRuntimes(vs *config.VersionedSettings) string {
	if vs == nil || len(vs.Runtimes) == 0 {
		return "none"
	}
	names := make([]string, 0, len(vs.Runtimes))
	for name := range vs.Runtimes {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func (s *Server) missingSettingsProfileError(opts api.StartOptions, projectDir string, loadErr error) error {
	text := fmt.Sprintf("profile %q cannot be verified: no project settings loaded", opts.Profile)
	logMsg := "requested profile cannot be resolved: no settings loaded"
	if loadErr != nil {
		text = fmt.Sprintf("profile %q cannot be verified: project settings could not be loaded", opts.Profile)
		logMsg = "requested profile cannot be resolved: project settings could not be loaded"
	}
	cause := &settingsProfileUnresolvedError{
		Profile:             opts.Profile,
		Text:                text,
		SettingsUnavailable: true,
	}
	errAttr := error(cause)
	if loadErr != nil {
		errAttr = loadErr
	}
	s.agentLifecycleLog.Warn(logMsg,
		"agent", opts.Name, "profile", opts.Profile, "projectDir", projectDir, "reason", cause.Error(), "error", errAttr)
	return fmt.Errorf("%w: agent %q: %w", errProfileUnresolved, opts.Name, cause)
}

// lenientProfileError maps a ResolveRuntime error for a dispatch that is
// not resolving an existing agent's saved profile, or that needs the default
// profile, to the error the dispatch fails with, or nil when the caller keeps
// its default-runtime fallback. It is shared by resolveManagerForOptsStrict
// and resolveRuntimeNameForOpts so the two agree on which dispatches fail.
//
// Typed errors from the Hub's stored profiles always fail as before:
//   - no profile, and active_profile does not resolve
//     (*config.ActiveProfileError): errDefaultProfileUnresolved, in every
//     mode;
//   - a named profile the stored profiles lack
//     (*config.StoredProfileNotFoundError): errProfileUnresolved (non-strict);
//   - a stored profile whose runtime is not defined
//     (*config.StoredProfileRuntimeNotFoundError):
//     errProfileRuntimeUnresolved (non-strict).
//
// Under profileCreate (create, provisionOnly and reprovision, ptone/scion#3817),
// non-overlay settings misses fail with the same error sentinels and
// profile_unresolved details instead of saving an unresolvable profile:
//   - an unknown requested profile: errProfileUnresolved;
//   - an unknown non-empty active_profile (with no requested profile):
//     errDefaultProfileUnresolved;
//   - a configured profile whose runtime entry is missing:
//     errProfileRuntimeUnresolved;
//   - no requested profile and an empty active_profile keeps the zero-profile
//     default-runtime fallback (returns nil).
func (s *Server) lenientProfileError(opts api.StartOptions, mode profileResolution, projectDir string, vs *config.VersionedSettings, err error) error {
	strict := mode == profileStrict || mode == profileStrictProvisioned
	var ape *config.ActiveProfileError
	if opts.Profile == "" && errors.As(err, &ape) {
		s.agentLifecycleLog.Warn("default profile cannot be resolved for this dispatch",
			"agent", opts.Name, "projectDir", projectDir, "profile", ape.Configured, "reason", err.Error(), "error", err)
		return fmt.Errorf("%w: agent %q: %w", errDefaultProfileUnresolved, opts.Name, err)
	}
	if strict {
		return nil
	}
	var spe *config.StoredProfileNotFoundError
	if opts.Profile != "" && errors.As(err, &spe) {
		s.agentLifecycleLog.Warn("requested profile is not one of the hub's stored profiles",
			"agent", opts.Name, "profile", opts.Profile, "projectDir", projectDir, "reason", err.Error(), "error", err)
		return fmt.Errorf("%w: agent %q: %w", errProfileUnresolved, opts.Name, err)
	}
	var sre *config.StoredProfileRuntimeNotFoundError
	if errors.As(err, &sre) {
		s.agentLifecycleLog.Warn("stored profile's runtime is not one of the hub's stored runtimes",
			"agent", opts.Name, "profile", sre.Profile, "runtime", sre.Runtime, "projectDir", projectDir, "reason", err.Error(), "error", err)
		return fmt.Errorf("%w: agent %q: %w", errProfileRuntimeUnresolved, opts.Name, err)
	}
	if mode != profileCreate || vs == nil {
		return nil
	}
	profileName := opts.Profile
	if profileName == "" {
		profileName = vs.ActiveProfile
	}
	if profileName == "" {
		return nil
	}
	prof, ok := vs.Profiles[profileName]
	if !ok {
		available := availableSettingsProfiles(vs)
		if opts.Profile == "" {
			cause := &settingsProfileUnresolvedError{
				Profile: profileName,
				Text: fmt.Sprintf("active_profile %q not found in settings (available profiles: %s); set active_profile to one of them, or give the agent an explicit profile",
					profileName, available),
			}
			s.agentLifecycleLog.Warn("default profile cannot be resolved for this dispatch",
				"agent", opts.Name, "projectDir", projectDir, "profile", profileName, "reason", cause.Error(), "error", cause)
			return fmt.Errorf("%w: agent %q: %w", errDefaultProfileUnresolved, opts.Name, cause)
		}
		cause := &settingsProfileUnresolvedError{
			Profile: opts.Profile,
			Text:    fmt.Sprintf("profile %q not found in settings (available profiles: %s)", opts.Profile, available),
		}
		s.agentLifecycleLog.Warn("requested profile is not defined in settings",
			"agent", opts.Name, "profile", opts.Profile, "projectDir", projectDir, "reason", cause.Error(), "error", cause)
		return fmt.Errorf("%w: agent %q: %w", errProfileUnresolved, opts.Name, cause)
	}
	if _, ok := vs.Runtimes[prof.Runtime]; !ok {
		cause := &settingsProfileUnresolvedError{
			Profile: profileName,
			Text: fmt.Sprintf("runtime %q not found for profile %q in settings (available runtimes: %s)",
				prof.Runtime, profileName, availableSettingsRuntimes(vs)),
		}
		s.agentLifecycleLog.Warn("profile's runtime is not defined in settings",
			"agent", opts.Name, "profile", profileName, "runtime", prof.Runtime, "projectDir", projectDir, "reason", cause.Error(), "error", cause)
		return fmt.Errorf("%w: agent %q: %w", errProfileRuntimeUnresolved, opts.Name, cause)
	}
	return nil
}

// loadRuntimeSettings loads the settings resolveManagerForOptsStrict reads:
// s.loadSettings when a test sets it, config.LoadEffectiveSettings otherwise.
func (s *Server) loadRuntimeSettings(projectDir string) (*config.VersionedSettings, []string, error) {
	if s.loadSettings != nil {
		return s.loadSettings(projectDir)
	}
	return config.LoadEffectiveSettings(projectDir)
}

// resolveManagerForOptsStrict is resolveManagerForOpts with an error result.
// With a strict mode, used when opts.Profile is an existing agent's saved
// or provisioned profile, a settings load failure, missing settings or a
// profile/runtime the settings do not define returns
// errSavedProfileUnresolved instead of the broker's default manager
// (savedProfileUnresolved). With profileLenient those cases fall back to
// the default, as for a fresh start.
// In every mode, a dispatch with no profile whose default profile cannot be
// resolved against the Hub's stored profiles (*config.ActiveProfileError:
// active_profile is not one of them and they do not hold exactly one)
// returns errDefaultProfileUnresolved together with the default manager.
// With profileLenient, a named profile the stored profiles lack
// (*config.StoredProfileNotFoundError) likewise returns errProfileUnresolved
// with the default manager, and a stored profile (named or default) whose
// runtime the stored settings do not define
// (*config.StoredProfileRuntimeNotFoundError) returns
// errProfileRuntimeUnresolved with the default manager (ptone/scion#4889);
// see lenientProfileError.
//
// The returned error is sent to the client, so it names only the agent,
// the profile and a fixed cause; it does not include file paths or
// settings content. The full detail is logged here at Warn, once per
// failure.
func (s *Server) resolveManagerForOptsStrict(opts api.StartOptions, mode profileResolution) (runtimeResolution, error) {
	// Every default-holder return below uses this one snapshot, so its
	// manager, runtime and record belong together.
	defMgr, defRT, defRec := s.defaultPair()
	// A flat instance serves exactly one runtime target: it never consults
	// the saved agent profile or the settings active_profile, so it never
	// fails strict saved-profile resolution either.
	if s.isFlat() {
		return defaultResolution(defMgr, defRT, defRec, resolutionFlat), nil
	}
	strict := mode == profileStrict || mode == profileStrictProvisioned
	if s.config.ForceRuntime != "" {
		var forcedFallback runtimeResolution
		hasForcedFallback := false
		if s.config.ForceRuntime == defRT.Name() {
			forcedFallback = defaultResolution(defMgr, defRT, defRec, resolutionForced)
			hasForcedFallback = true
		} else if aux, ok := s.findAuxiliaryRuntimeByType(s.config.ForceRuntime); ok {
			forcedFallback = runtimeResolution{Manager: aux.Manager, Runtime: aux.Runtime, Record: aux.Record, RuntimeType: aux.Runtime.Name(), How: resolutionForced}
			hasForcedFallback = true
		}
		if hasForcedFallback {
			return s.resolveForcedManagerForOpts(opts, mode, defMgr, defRT, defRec, forcedFallback)
		}
		s.agentLifecycleLog.Warn("ForceRuntime does not match default runtime, falling back to settings resolution", "force_runtime", s.config.ForceRuntime, "default_runtime", defRT.Name())
	}

	// Load settings to check if the profile/active-profile specifies a
	// different runtime than the broker's auto-detected default. Any
	// decode error is logged instead of being swallowed: resolution falls
	// back to the broker's default runtime either way, but a malformed
	// settings file should leave a trace.
	projectDir, _ := config.GetResolvedProjectDir(opts.ProjectPath)
	vs, _, err := s.loadRuntimeSettings(projectDir)
	if err != nil && strict {
		return s.savedProfileUnresolved(opts, projectDir, mode, err,
			fmt.Errorf("%w: agent %q profile %q: project settings could not be loaded",
				errSavedProfileUnresolved, opts.Name, opts.Profile))
	}
	if err != nil {
		s.agentLifecycleLog.Warn("failed to load project settings for runtime resolution; using broker default runtime",
			"projectDir", projectDir, "error", err)
	}
	if vs == nil {
		// Defensive: LoadEffectiveSettings returns non-nil settings
		// whenever err is nil (it layers the embedded defaults), so a
		// project with no settings file reaches ResolveRuntime below and
		// fails there with "profile not found" instead.
		if strict {
			return s.savedProfileUnresolved(opts, projectDir, mode, errors.New("no project settings found"),
				fmt.Errorf("%w: agent %q profile %q: no project settings found",
					errSavedProfileUnresolved, opts.Name, opts.Profile))
		}
		if mode == profileCreate && opts.Profile != "" {
			perr := s.missingSettingsProfileError(opts, projectDir, err)
			if fallbackErr := staleUnhardenedDockerFallbackErr(defRT); fallbackErr != nil {
				return errorRuntimeResolution(fallbackErr), perr
			}
			return defaultResolution(defMgr, defRT, defRec, resolutionDefaultFallback), perr
		}
		if fallbackErr := staleUnhardenedDockerFallbackErr(defRT); fallbackErr != nil {
			return errorRuntimeResolution(fallbackErr), fallbackErr
		}
		return defaultResolution(defMgr, defRT, defRec, resolutionDefaultFallback), nil
	}

	// ResolveRuntime("") uses vs.ActiveProfile as the fallback. The
	// settings-level type (plus, for Kubernetes, context/namespace) feeds
	// the cheap pre-check just below, but that pre-check is a conservative
	// shortcut: it can only PROVE a match, never a mismatch, and a false
	// result falls through to full resolution rather than being treated as
	// conclusive. The authoritative comparison is by resolved IDENTITY (see
	// auxiliaryRuntimeIdentity) after that resolution, which is what
	// actually handles aliased type spellings ("k8s" vs "kubernetes") and
	// tells apart a profile of the SAME type but a genuinely different
	// instance (e.g. a different Kubernetes cluster, when the broker's own
	// default is also Kubernetes).
	rtConfig, runtimeType, err := vs.ResolveRuntime(opts.Profile)
	if err != nil {
		// A profile the Hub's stored profiles cannot resolve — or, under
		// profileCreate, a profile or non-empty active_profile that settings
		// cannot resolve (ptone/scion#3817) — fails this dispatch rather than
		// running it on the broker's default runtime (see lenientProfileError).
		// The default manager is still returned for resolveManagerForOpts,
		// which ignores the error, so agents already running (and the heartbeat
		// and reconcile paths) are unaffected (ptone/scion#3906). Saved and
		// provisioned profiles keep the strict handling below.
		if perr := s.lenientProfileError(opts, mode, projectDir, vs, err); perr != nil {
			if fallbackErr := staleUnhardenedDockerFallbackErr(defRT); fallbackErr != nil {
				return errorRuntimeResolution(fallbackErr), perr
			}
			return defaultResolution(defMgr, defRT, defRec, resolutionDefaultFallback), perr
		}
		if strict {
			// ResolveRuntime's errors name only the profile and runtime
			// ("profile %q not found", "runtime %q not found for profile %q").
			return s.savedProfileUnresolved(opts, projectDir, mode, err,
				fmt.Errorf("%w: agent %q: %w", errSavedProfileUnresolved, opts.Name, err))
		}
		// Profile or its runtime not found in settings; use default unless
		// falling back would bypass operator-enforced Docker hardening.
		if fallbackErr := staleUnhardenedDockerFallbackErr(defRT); fallbackErr != nil {
			return errorRuntimeResolution(fallbackErr), fallbackErr
		}
		return defaultResolution(defMgr, defRT, defRec, resolutionDefaultFallback), nil
	}

	// The selection profile and the runtimes entry it names, from the same
	// settings read: carried in the result, not consulted. With an empty
	// opts.Profile, How stays unset (see resolutionUnset).
	selProfile := opts.Profile
	if selProfile == "" {
		selProfile = vs.ActiveProfile
	}
	selEntry := vs.Profiles[selProfile].Runtime
	selHow := resolutionUnset
	if opts.Profile != "" {
		selHow = resolutionProfile
	}
	fromProfile := func(res runtimeResolution) runtimeResolution {
		res.Profile, res.DispatchEntry = selProfile, selEntry
		return res
	}

	// Cheap pre-check: a profile matching the broker's own default runtime
	// (type, and for Kubernetes also context/namespace) returns the shared
	// manager WITHOUT fully resolving the profile — in particular, without
	// the live Client.Verify() API round trip runtime.GetRuntime makes for
	// Kubernetes. Every agent start goes through this path, so paying that
	// network cost unconditionally, and risking a transient Verify failure
	// on a start that targets the broker's own healthy runtime, would be
	// worse than the settings-string comparison this performs instead.
	//
	// A runtime whose instances are bound to one profile's configuration
	// (the optional PerProfileInstancesRuntime capability) can't be shared
	// that way even on an otherwise-provable match — a second profile of the
	// same type (and, for Kubernetes, the same context/namespace) may still
	// carry its own runtime config — so when the default runtime reports
	// that capability, this shortcut is skipped unconditionally and the
	// profile is always fully resolved below. The broker does not keep the
	// default runtime's profile identity, so it cannot tell whether the
	// requested profile is the one the default runtime was built from; it
	// relies on the capability instead.
	if runtimeMatchesProfile(defRT, runtimeType, selEntry, rtConfig) && !scionrt.HasPerProfileInstances(defRT) {
		return fromProfile(defaultResolution(defMgr, defRT, defRec, selHow)), nil
	}

	// Resolve the profile's runtime so its true identity can be compared
	// against the default's — a settings-level type-string comparison
	// can't tell two distinct instances of one type apart (see the comment
	// above). Cache it as an auxiliary manager so LookupContainerID can find
	// agents created on non-default runtimes (e.g. K8s pods when default is
	// docker).
	//
	// Always resolved fresh here, never read back from that cache: a
	// runtime is constructed from the profile's own config (context,
	// namespace, GKE or Cloud Run settings — see runtime.GetRuntime), which
	// differs by project and profile even when the type is the same, so a
	// cached read keyed on anything coarser than the fully resolved
	// identity could hand one project's or profile's client to another.
	//
	// Use opts.Profile for ResolveRuntime so it picks up the same profile
	// that was just checked. When empty, GetRuntime falls back to settings
	// the same way ResolveRuntime does.
	//
	// resolveAuxiliaryRuntime is set to agent.ResolveRuntimeWithRecord by New() and
	// should never be nil in production; this falls back to the same
	// function so a Server built without New() (e.g. a test literal)
	// resolves identically to production instead of panicking.
	resolver := s.resolveAuxiliaryRuntime
	if resolver == nil {
		resolver = agent.ResolveRuntimeWithRecord
	}
	resolved, rec := resolver(opts.ProjectPath, opts.Name, opts.Profile)

	if s.config.Debug {
		s.agentLifecycleLog.Debug("Resolved runtime for start options",
			"agent", opts.Name, "profile", opts.Profile,
			"activeProfile", vs.ActiveProfile,
			"defaultRuntime", defRT.Name(),
			"resolvedRuntime", resolved.Name(),
		)
	}

	if resolved.Name() == "error" {
		// Resolution failed outright (e.g. cluster unreachable): there is no
		// identity to compare or register. Wrap it in a manager so the
		// caller's calls surface the underlying error, the same contract
		// callers get for any other runtime construction failure. The
		// manager is stored in no holder, so its record is the zero value.
		return fromProfile(runtimeResolution{Manager: agent.NewManager(resolved), Runtime: resolved, RuntimeType: resolved.Name(), How: resolutionErrorRuntime}), nil
	}

	// The profile's runtime resolved: clear the unavailable self-health
	// state the discovery pass recorded for these profile settings (the same
	// key, so a same-named profile with other settings stays reported).
	s.setProfileRuntimeUnavailable(auxProfileKey(selProfile, runtimeType, rtConfig, projectDir), selProfile, false)

	// A PerProfileInstancesRuntime default never short-circuits here either,
	// for the same reason the pre-check above skips it: auxiliaryRuntimeIdentity
	// only disambiguates target endpoints (Kubernetes context/namespace,
	// Substrate api_endpoint) rather than full per-profile settings such as
	// egress_allow, so two profiles targeting the same cluster would otherwise
	// collapse to one identity and incorrectly share the default manager.
	if !scionrt.HasPerProfileInstances(defRT) && auxiliaryRuntimeIdentity(resolved) == auxiliaryRuntimeIdentity(defRT) {
		return fromProfile(defaultResolution(defMgr, defRT, defRec, selHow)), nil
	}

	// Keyed by resolved IDENTITY, not type (see auxiliaryRuntimeIdentity):
	// two profiles resolving to distinct runtimes of the same type (e.g.
	// two Kubernetes clusters) must not overwrite each other's entry.
	identity := auxiliaryRuntimeIdentity(resolved)
	mgr := agent.NewManager(resolved)
	s.auxiliaryRuntimesMu.Lock()
	s.auxiliaryRuntimes[identity] = auxiliaryRuntime{Runtime: resolved, Manager: mgr, Record: rec}
	s.auxiliaryRuntimesMu.Unlock()

	return fromProfile(runtimeResolution{Manager: mgr, Runtime: resolved, Record: rec, RuntimeType: resolved.Name(), How: selHow}), nil
}

// countProfilesForRuntimeType counts how many profiles in vs resolve to a
// runtime entry whose canonical type matches forceType.
func countProfilesForRuntimeType(vs *config.VersionedSettings, forceType string) int {
	if vs == nil {
		return 0
	}
	want := canonicalRuntimeTypeName(forceType)
	count := 0
	for name := range vs.Profiles {
		_, rtType, err := vs.ResolveRuntime(name)
		if err == nil && canonicalRuntimeTypeName(rtType) == want {
			count++
		}
	}
	return count
}

// resolveForcedManagerForOpts handles ForceRuntime when it matches either the
// broker's default runtime or a registered auxiliary runtime. When no explicit
// profile is requested, or when the requested profile names a different runtime
// type, it returns forcedFallback directly. When an explicit profile resolves
// to the forced runtime type, its own runtime config is honoured (including
// per-profile instances and distinct Kubernetes clusters/namespaces) rather
// than short-circuiting to defMgr or an arbitrary auxiliary entry. When
// multiple profiles share the forced runtime type and the requested profile
// does not exist, resolution fails closed instead of silently falling back to
// another profile.
func (s *Server) resolveForcedManagerForOpts(
	opts api.StartOptions,
	mode profileResolution,
	defMgr agent.Manager,
	defRT scionrt.Runtime,
	defRec config.RuntimeBuildRecord,
	forcedFallback runtimeResolution,
) (runtimeResolution, error) {
	guardForcedFallback := func() (runtimeResolution, error) {
		if fallbackErr := staleUnhardenedDockerFallbackErr(forcedFallback.Runtime); fallbackErr != nil {
			return errorRuntimeResolution(fallbackErr), fallbackErr
		}
		return forcedFallback, nil
	}
	guardedForcedWithErr := func(err error) (runtimeResolution, error) {
		if fallbackErr := staleUnhardenedDockerFallbackErr(forcedFallback.Runtime); fallbackErr != nil {
			return errorRuntimeResolution(fallbackErr), err
		}
		return forcedFallback, err
	}

	if opts.Profile == "" {
		return guardForcedFallback()
	}

	projectDir, _ := config.GetResolvedProjectDir(opts.ProjectPath)
	vs, _, err := s.loadRuntimeSettings(projectDir)
	if err != nil || vs == nil {
		return guardForcedFallback()
	}

	rtConfig, runtimeType, resolveErr := vs.ResolveRuntime(opts.Profile)
	if resolveErr != nil {
		if countProfilesForRuntimeType(vs, s.config.ForceRuntime) <= 1 {
			return guardForcedFallback()
		}
		strict := mode == profileStrict || mode == profileStrictProvisioned
		if strict {
			return s.savedProfileUnresolved(opts, projectDir, mode, resolveErr,
				fmt.Errorf("%w: agent %q: %w", errSavedProfileUnresolved, opts.Name, resolveErr))
		}
		if perr := s.lenientProfileError(opts, profileCreate, projectDir, vs, resolveErr); perr != nil {
			return guardedForcedWithErr(perr)
		}
		return guardedForcedWithErr(fmt.Errorf("%w: agent %q: %w", errProfileUnresolved, opts.Name, resolveErr))
	}

	if canonicalRuntimeTypeName(runtimeType) != canonicalRuntimeTypeName(s.config.ForceRuntime) {
		return guardForcedFallback()
	}

	selEntry := vs.Profiles[opts.Profile].Runtime
	if s.config.ForceRuntime == defRT.Name() && runtimeMatchesProfile(defRT, runtimeType, selEntry, rtConfig) && !scionrt.HasPerProfileInstances(defRT) {
		return forcedFallback, nil
	}

	resolver := s.resolveAuxiliaryRuntime
	if resolver == nil {
		resolver = agent.ResolveRuntimeWithRecord
	}
	resolved, rec := resolver(opts.ProjectPath, opts.Name, opts.Profile)

	if s.config.Debug {
		s.agentLifecycleLog.Debug("Resolved forced runtime for profile",
			"agent", opts.Name, "profile", opts.Profile,
			"forceRuntime", s.config.ForceRuntime,
			"defaultRuntime", defRT.Name(),
			"resolvedRuntime", resolved.Name(),
		)
	}

	if resolved.Name() == "error" {
		return runtimeResolution{
			Manager:       agent.NewManager(resolved),
			Runtime:       resolved,
			RuntimeType:   resolved.Name(),
			How:           resolutionErrorRuntime,
			Profile:       opts.Profile,
			DispatchEntry: selEntry,
		}, nil
	}

	s.setProfileRuntimeUnavailable(auxProfileKey(opts.Profile, runtimeType, rtConfig, projectDir), opts.Profile, false)

	if !scionrt.HasPerProfileInstances(defRT) && auxiliaryRuntimeIdentity(resolved) == auxiliaryRuntimeIdentity(defRT) {
		return forcedFallback, nil
	}

	identity := auxiliaryRuntimeIdentity(resolved)
	mgr := agent.NewManager(resolved)
	s.auxiliaryRuntimesMu.Lock()
	s.auxiliaryRuntimes[identity] = auxiliaryRuntime{Runtime: resolved, Manager: mgr, Record: rec}
	s.auxiliaryRuntimesMu.Unlock()

	return runtimeResolution{
		Manager:       mgr,
		Runtime:       resolved,
		Record:        rec,
		RuntimeType:   resolved.Name(),
		How:           resolutionForced,
		Profile:       opts.Profile,
		DispatchEntry: selEntry,
	}, nil
}

// staleUnhardenedDockerFallbackErr refuses falling back to a broker's
// unhardened default DockerRuntime when operator settings require hardened
// Docker (or cannot be loaded to prove otherwise). Prevents a malformed or
// unresolvable project .scion/settings.yaml from downgrading onto a stale
// unhardened default runtime.
func staleUnhardenedDockerFallbackErr(defRT scionrt.Runtime) error {
	defaultDocker, ok := defRT.(*scionrt.DockerRuntime)
	if !ok || defaultDocker.Hardened {
		return nil
	}
	opHardened, err := scionrt.ResolveOperatorHardened("")
	if err != nil {
		return fmt.Errorf("cannot verify operator hardened Docker policy on fallback: %w", err)
	}
	if opHardened {
		return errors.New("refusing fallback to unhardened default Docker runtime while operator hardened Docker policy is enabled")
	}
	return nil
}

func errorRuntimeResolution(err error) runtimeResolution {
	er := &scionrt.ErrorRuntime{Err: err}
	return runtimeResolution{
		Manager:     agent.NewManager(er),
		Runtime:     er,
		RuntimeType: er.Name(),
		How:         resolutionErrorRuntime,
	}
}

// savedProfileUnresolved handles a strict resolution failure: it logs
// cause and returns clientErr, which handlers write as the 503. There is
// no fallback to the default runtime: the broker keeps no record of the
// runtime an existing agent last ran on outside the agent home.
//
// Under profileStrictProvisioned the profile is the one recorded in the
// agent's image provenance, and the error names it and how to recover.
// A saved profile missing from the hub's stored profiles
// (*config.StoredProfileNotFoundError) gets the 503 naming the available
// profiles (ptone/scion#3907), and a stored profile whose runtime the
// stored settings do not define (*config.StoredProfileRuntimeNotFoundError)
// gets the same 503 naming the profile (ptone/scion#4889).
func (s *Server) savedProfileUnresolved(opts api.StartOptions, projectDir string, mode profileResolution, cause, clientErr error) (runtimeResolution, error) {
	s.logSavedProfileUnresolved(opts, projectDir, cause)
	if mode == profileStrictProvisioned {
		return runtimeResolution{}, fmt.Errorf("%w; it is the profile the agent was provisioned with, which no longer resolves on this broker: restore the profile in settings, or re-provision the agent (scion reincarnate, or delete and re-create it)", clientErr)
	}
	return runtimeResolution{}, clientErr
}

// logSavedProfileUnresolved records why a saved profile could not be
// resolved, with the detail the client response leaves out.
func (s *Server) logSavedProfileUnresolved(opts api.StartOptions, projectDir string, err error) {
	attrs := []any{"agent", opts.Name, "profile", opts.Profile, "projectDir", projectDir, "reason", err.Error(), "error", err}
	var sre *config.StoredProfileRuntimeNotFoundError
	if errors.As(err, &sre) {
		attrs = append(attrs, "runtime", sre.Runtime)
	}
	s.agentLifecycleLog.Warn("saved runtime profile cannot be resolved; refusing to use the broker default runtime", attrs...)
}

// isProfileUnresolvedError reports whether err is one of the profile-resolution
// refusal sentinels handled by writeProfileUnresolved.
func isProfileUnresolvedError(err error) bool {
	return errors.Is(err, errSavedProfileUnresolved) ||
		errors.Is(err, errDefaultProfileUnresolved) ||
		errors.Is(err, errProfileUnresolved) ||
		errors.Is(err, errProfileRuntimeUnresolved)
}

// writeStartProfileUnresolved writes a profile-unresolved 503 for a start or
// restart refusal, adding startAttempted=false and, when a container entry
// exists on a listed runtime, the current run ID (ptone/scion#5589). That
// tells the hub no start was attempted and which run the runtime still holds,
// so failed-run settling records the runtime's run instead of keeping the
// newly minted one.
func (s *Server) writeStartProfileUnresolved(ctx context.Context, w http.ResponseWriter, err error, id, projectID string) {
	extra := map[string]interface{}{
		api.BrokerErrorDetailStartAttempted: false,
	}
	if current, ok := s.currentRunID(ctx, nil, id, projectID); ok {
		extra[api.BrokerErrorDetailCurrentRunID] = current
	}
	writeProfileUnresolvedWithDetails(w, err, extra)
}

// writeProfileUnresolved writes errSavedProfileUnresolved,
// errDefaultProfileUnresolved, errProfileUnresolved or
// errProfileRuntimeUnresolved as a retryable 503 (runtime_unavailable,
// Retry-After: 30): the runtime the dispatch needs is not available on this
// broker until its profile resolves. The suffix says what to fix for each
// case. When the cause is one of the Hub's stored-profile errors
// (storedProfileErrorDetails), the details carry
// api.BrokerErrorReasonProfileUnresolved and the profile, so the Hub can
// write its own text naming it (ptone/scion#4955).
func writeProfileUnresolved(w http.ResponseWriter, err error) {
	writeProfileUnresolvedWithDetails(w, err, nil)
}

func writeProfileUnresolvedWithDetails(w http.ResponseWriter, err error, extra map[string]interface{}) {
	suffix := "; the agent's runtime is not available on this broker, retry once its profile is configured"
	var spu *settingsProfileUnresolvedError
	isSettingsErr := errors.As(err, &spu)
	switch {
	case errors.Is(err, errDefaultProfileUnresolved):
		if isSettingsErr {
			suffix = "; retry once active_profile names a configured profile"
		} else {
			suffix = "; retry once active_profile names one of the hub's stored profiles"
		}
	case errors.Is(err, errProfileUnresolved):
		if isSettingsErr && spu.SettingsUnavailable {
			suffix = "; retry once project settings can be loaded"
		} else if isSettingsErr {
			suffix = "; retry once the profile is configured in settings, or choose an available profile"
		} else {
			suffix = "; retry once the profile is one of the hub's stored profiles, or choose one of them"
		}
	case errors.Is(err, errProfileRuntimeUnresolved):
		if isSettingsErr {
			suffix = "; retry once the profile's runtime is configured in settings, or choose another profile"
		} else {
			suffix = "; retry once the profile's runtime is one of the hub's stored runtimes, or choose another profile"
		}
	}
	details := storedProfileErrorDetails(err)
	if len(extra) > 0 {
		if details == nil {
			details = make(map[string]interface{}, len(extra))
		}
		for k, v := range extra {
			details[k] = v
		}
	}
	w.Header().Set("Retry-After", recordedRuntimeRetryAfterSeconds)
	writeError(w, http.StatusServiceUnavailable, ErrCodeRuntimeUnavailable, err.Error()+suffix, details)
}

// storedProfileErrorDetails returns the profile_unresolved details for a
// stored-profile or settings-profile error in err's chain, or nil for any
// other error.
func storedProfileErrorDetails(err error) map[string]interface{} {
	var (
		ape *config.ActiveProfileError
		spe *config.StoredProfileNotFoundError
		sre *config.StoredProfileRuntimeNotFoundError
		spu *settingsProfileUnresolvedError
	)
	var profile string
	switch {
	case errors.As(err, &sre):
		profile = sre.Profile
	case errors.As(err, &spe):
		profile = spe.Requested
	case errors.As(err, &ape):
		profile = ape.Configured
	case errors.As(err, &spu) && !spu.SettingsUnavailable:
		profile = spu.Profile
	default:
		return nil
	}
	return map[string]interface{}{
		api.BrokerErrorDetailReason:  api.BrokerErrorReasonProfileUnresolved,
		api.BrokerErrorDetailProfile: profile,
	}
}

// recheckHubDefaultPassthrough re-runs the hub-default passthrough gate's
// downgrade check (downgradeUnverifiedHubDefaultPassthrough, start_context.go)
// against resolvedRuntimeType, reading the current mode and
// RequireLocalRuntime flag out of env itself. startAgent and restartAgent
// call this once, immediately after they re-resolve the manager following
// buildStartContext's own resolution — a later, more specific resolution
// (after a saved-profile lookup) that buildStartContext cannot see — so the
// check runs against the runtime that actually starts, not just the one
// buildStartContext saw.
func recheckHubDefaultPassthrough(env map[string]string, envCls map[string]api.EnvKind, resolvedRuntimeType string) {
	downgradeUnverifiedHubDefaultPassthrough(env, envCls,
		env["SCION_METADATA_MODE"], env["SCION_METADATA_REQUIRE_LOCAL_RUNTIME"] == "true", resolvedRuntimeType)
}

// findAuxiliaryRuntimeByType returns a registered auxiliary runtime whose
// resolved type matches runtimeType. Auxiliary runtimes are keyed by
// resolved IDENTITY (see auxiliaryRuntimeIdentity), not by type, since more
// than one distinct runtime instance (e.g. two Kubernetes clusters) can
// share a type. ForceRuntime, however, is a config surface that only names a
// type, so when several auxiliary runtimes share the requested type this
// picks the one with the lexicographically smallest identity key — a
// deterministic, if coarse, choice rather than one dependent on map
// iteration order. Extending ForceRuntime to name a specific instance,
// rather than just a type, is a follow-up decision, not made here.
func (s *Server) findAuxiliaryRuntimeByType(runtimeType string) (auxiliaryRuntime, bool) {
	s.auxiliaryRuntimesMu.RLock()
	defer s.auxiliaryRuntimesMu.RUnlock()

	var matchKeys []string
	for key, aux := range s.auxiliaryRuntimes {
		if aux.Runtime != nil && aux.Runtime.Name() == runtimeType {
			matchKeys = append(matchKeys, key)
		}
	}
	if len(matchKeys) == 0 {
		return auxiliaryRuntime{}, false
	}
	sort.Strings(matchKeys)
	return s.auxiliaryRuntimes[matchKeys[0]], true
}

// Helper functions

// resolveProjectSettingsDir returns the directory containing settings.yaml for a project.
// For linked projects, projectPath already points to the .scion directory.
// For hub-managed projects, projectPath is the workspace root, so settings
// live in its .scion subdirectory or, for local-backend hub-managed projects
// without a workspace .scion directory, in the external project-configs
// directory identified by ~/.scion/broker-workspaces/<slug>. A workspace
// root's own settings file is workspace content, never project settings.
func resolveProjectSettingsDir(projectPath string) string {
	if filepath.Base(projectPath) == config.DotScion {
		return projectPath
	}
	candidate := filepath.Join(projectPath, config.DotScion)
	if info, err := os.Lstat(candidate); err == nil && info.IsDir() {
		return candidate
	}
	if extDir, ok := config.ResolveBrokerWorkspaceConfigDir(projectPath); ok {
		return extDir
	}
	if isHubManagedProjectPath(projectPath) {
		// A hub-managed workspace root without a .scion directory or broker
		// workspace record has no project settings; its own settings file is
		// workspace content.
		return candidate
	}
	if config.GetSettingsPath(projectPath) != "" {
		return projectPath
	}
	return projectPath // fallback to original
}

// forceHeartbeatAll sends an immediate heartbeat on all hub connections so the
// hub gets updated container status without waiting for the next periodic interval.
func (s *Server) forceHeartbeatAll(action, agentID string) {
	s.hubMu.RLock()
	defer s.hubMu.RUnlock()
	for _, conn := range s.hubConnections {
		if hb := conn.snapshot().Heartbeat; hb != nil {
			go func() {
				if err := hb.ForceHeartbeat(context.Background()); err != nil {
					s.agentLifecycleLog.Error("Failed to send forced heartbeat after "+action, "agent_id", agentID, "error", err)
				}
			}()
		}
	}
}

func boolPtr(b bool) *bool {
	return &b
}

func agentInfoPtr(a AgentResponse) *AgentResponse {
	return &a
}

// ============================================================================
// Project Endpoints
// ============================================================================

// handleProjectBySlug routes requests to /api/v1/projects/{slug}.
func (s *Server) handleProjectBySlug(w http.ResponseWriter, r *http.Request) {
	slug := extractID(r, "/api/v1/projects")
	if slug == "" {
		NotFound(w, "project")
		return
	}

	switch r.Method {
	case http.MethodDelete:
		s.deleteProject(w, r, slug)
	default:
		MethodNotAllowed(w, http.MethodDelete)
	}
}

// deleteProject ops (writeRuntimeOpError): a failed step answers with the
// fixed "Failed to <op>" text only; the cause, which names broker paths,
// stays in the broker log (ptone/scion#3496).
const (
	opResolveProjectPath     = "resolve project path"
	opResolveProjectsBase    = "resolve base path"
	opCheckSharedDirStorage  = "check project shared-dir storage"
	opRemoveSharedDirStorage = "remove project shared-dir storage"
	opRemoveProjectDir       = "remove project directory"
)

// deleteProject removes the local hub-managed project directory for the given
// slug, together with its shared-dir storage when that lives under
// ~/.scion/project-configs (see hubManagedProjectSharedDirsBase).
// Returns 204 on success (including when the directory doesn't exist).
func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request, slug string) {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		s.writeRuntimeOpError(w, r.Context(), opGetGlobalDir, err, "project_slug", slug)
		return
	}

	projectPath := filepath.Join(globalDir, "projects", slug)

	// Path traversal protection: ensure the resolved path stays inside the
	// projects base directory.
	projectsBase := filepath.Join(globalDir, "projects")
	absProject, err := s.projectAbs()(projectPath)
	if err != nil {
		s.writeRuntimeOpError(w, r.Context(), opResolveProjectPath, err, "project_slug", slug)
		return
	}
	absProjectsBase, err := s.projectAbs()(projectsBase)
	if err != nil {
		s.writeRuntimeOpError(w, r.Context(), opResolveProjectsBase, err, "project_slug", slug)
		return
	}
	if !strings.HasPrefix(absProject, absProjectsBase+string(filepath.Separator)) {
		s.agentLifecycleLog.Warn("project cleanup path traversal blocked", "slug", slug, "resolved", absProject)
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	// The removal holds the process-wide workspace lock on the project from
	// the checks below through the last removal, so no Runtime Broker
	// instance of this host provisions in or removes from the project
	// meanwhile.
	unlock, err := s.locks().Lock(r.Context(), projectPath)
	if err != nil {
		s.writeRuntimeOpError(w, r.Context(), opRemoveProjectDir, err, "project_slug", slug, "path", projectPath)
		return
	}
	defer unlock()

	// Another Runtime Broker instance of this host that still has agents in
	// the project keeps its workspace: nothing is removed, not even the
	// project's tree on the NFS workspace export below.
	inUseID := r.URL.Query().Get("project_id")
	if inUseID == "" {
		inUseID = projectIDAtPath(projectPath)
	}
	if inUseID != "" && s.locks().projectInUseByOthers(s, inUseID) {
		s.agentLifecycleLog.Info("Project directory kept: another Runtime Broker instance of this host still has agents in it",
			"slug", slug, "project_id", inUseID)
		Conflict(w, "the project is still in use by another Runtime Broker instance on this host")
		return
	}

	// Nor does this broker remove the directory of a project it still has
	// agents of, in any phase: a forced project delete can reach a broker
	// whose agents were not deleted, and the directory holds their legacy
	// agent directories and workspaces (a stopped agent's too). It is kept,
	// whole, and audited as kept.
	if inUseID != "" {
		has, err := s.projectHasAgentsHere(r.Context(), inUseID)
		if err != nil {
			s.agentLifecycleLog.Warn("Project delete: listing this broker's agents failed; the project directory is kept",
				"slug", slug, "project_id", inUseID, "error", err)
		}
		if has {
			projectfs.Audit(r.Context(), s.agentLifecycleLog, projectfs.DeleterBroker, inUseID, "", projectfs.Deletion{
				Tree: projectfs.TreeProjectDir, Path: projectPath, Outcome: projectfs.OutcomeKept, Reason: agentsKeptReason,
			})
			Conflict(w, "the project still has agents on this Runtime Broker")
			return
		}
	}

	// The project's tree on the shared project storage (projects/<id>) is
	// not this broker's to remove: the hub removes it, from its own mount
	// of the share, once the project delete has committed
	// (ptone/scion#5835). This broker releases the per-dir shared-dir
	// claims of its Kubernetes runtimes, best-effort: a failure is logged
	// and never fails or rolls back the project delete.
	s.releaseProjectSharedDirClaims(r.Context(), slug, r.URL.Query().Get("project_id"))

	projectConfigsRoot := filepath.Join(globalDir, config.ProjectConfigsDir)

	if _, err := os.Stat(projectPath); os.IsNotExist(err) {
		// The project directory is already gone (an earlier delete got
		// this far). Its project-configs entry may remain, so remove it
		// now: success only once both are gone, so a repeated delete
		// converges (design §7, CleanupProject convergence).
		requestedID := r.URL.Query().Get("project_id")
		dir, err := orphanProjectConfigDir(globalDir, slug, requestedID)
		if err != nil {
			s.writeRuntimeOpError(w, r.Context(), opRemoveProjectConfigDir, err, "project_slug", slug, "project_id", requestedID)
			return
		}
		if dir != "" {
			if err := s.removeProjectConfigs(globalDir, dir); err != nil {
				s.writeDeleteOpError(w, r.Context(), opRemoveProjectConfigDir, err, projectConfigsRoot, "project_slug", slug, "project_id", requestedID, "path", dir)
				return
			}
			s.agentLifecycleLog.Info("Removed hub-managed project config directory left by an earlier delete", "slug", slug, "path", dir)
			s.auditBrokerDeletion(r.Context(), requestedID, projectfs.TreeProjectConfig, dir)
		}
		removeMatchingBrokerWorkspaceRecord(slug, requestedID)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// The slug may already belong to a different project: the hub frees it
	// when its delete commits, before it asks brokers to clean up, so a
	// project re-created with the same slug may already be here. When the
	// directory's .scion entry or this broker's workspace record names
	// another project, leave the directory (and its shared-dir storage)
	// alone (ptone/scion#2569).
	if requestedID := r.URL.Query().Get("project_id"); requestedID != "" {
		if other := brokerProjectDirOwner(projectPath, slug, requestedID); other != "" {
			s.agentLifecycleLog.Warn("project directory not removed: it belongs to a different project",
				"slug", slug, "project_id", requestedID, "recorded_project_id", other)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	// Remove the project's shared-dir storage first: it can live outside
	// the project directory (ptone/scion#2878). Its location is computed
	// from the request's slug and project ID, but the project's .scion
	// entry must still be present to corroborate it, so a failure here must
	// leave that entry in place. The hub does not retry this cleanup
	// automatically; keeping the entry lets an operator re-run the delete.
	// A request without a project ID leaves the storage alone. When the
	// entry disagrees with the request, the storage is left alone and the
	// project directory is still removed; when the storage location cannot
	// be read, the delete fails and both stay in place.
	//
	// Only when that check accepts the entry is the project's whole
	// project-configs entry (agent homes, launch markers) resolved, read-only
	// while the .scion entry is still there to corroborate it; it is removed
	// after the project directory (ptone/scion#4506).
	configDir := ""
	if requestedID := r.URL.Query().Get("project_id"); requestedID == "" {
		s.agentLifecycleLog.Warn("project delete without project_id: shared-dir storage not removed", "slug", slug)
	} else if sharedDirsBase, err := hubManagedProjectSharedDirsBase(globalDir, absProject, slug, requestedID); errors.Is(err, errSharedDirStorageUnreadable) {
		s.writeRuntimeOpError(w, r.Context(), opCheckSharedDirStorage, err, "project_slug", slug, "project_id", requestedID)
		return
	} else if err != nil {
		s.agentLifecycleLog.Warn("project shared-dir storage not removed", "slug", slug, "project_id", requestedID, "reason", err)
	} else {
		configDir = projectConfigDirFor(globalDir, absProject, slug, requestedID)
		if sharedDirsBase != "" {
			if err := removeProjectConfigsSubtree(globalDir, sharedDirsBase); err != nil {
				s.writeDeleteOpError(w, r.Context(), opRemoveSharedDirStorage, err, projectConfigsRoot,
					"project_slug", slug, "project_id", requestedID, "path", sharedDirsBase)
				return
			}
			s.agentLifecycleLog.Info("Removed hub-managed project shared-dir storage", "slug", slug, "path", sharedDirsBase)
		}
	}

	if err := os.RemoveAll(projectPath); err != nil {
		s.writeDeleteOpError(w, r.Context(), opRemoveProjectDir, err, "", "project_slug", slug, "path", projectPath)
		return
	}
	removeMatchingBrokerWorkspaceRecord(slug, r.URL.Query().Get("project_id"))

	s.agentLifecycleLog.Info("Removed hub-managed project directory", "slug", slug, "path", projectPath)
	s.auditBrokerDeletion(r.Context(), r.URL.Query().Get("project_id"), projectfs.TreeProjectDir, projectPath)
	if configDir != "" {
		// A failure fails the delete: the project directory is gone, so a
		// repeated delete removes the entry by its canonical name
		// (orphanProjectConfigDir) and then succeeds.
		if err := s.removeProjectConfigs(globalDir, configDir); err != nil {
			s.writeDeleteOpError(w, r.Context(), opRemoveProjectConfigDir, err, projectConfigsRoot, "project_slug", slug, "path", configDir)
			return
		}
		s.agentLifecycleLog.Info("Removed hub-managed project config directory", "slug", slug, "path", configDir)
		s.auditBrokerDeletion(r.Context(), r.URL.Query().Get("project_id"), projectfs.TreeProjectConfig, configDir)
	}
	w.WriteHeader(http.StatusNoContent)
}

// removeMatchingBrokerWorkspaceRecord removes ~/.scion/broker-workspaces/<slug>
// when requestedID is non-empty and the record's trimmed content matches
// requestedID, so another project's workspace record is never deleted.
func removeMatchingBrokerWorkspaceRecord(slug, requestedID string) {
	if requestedID == "" {
		return
	}
	recordPath, err := config.BrokerWorkspaceRecordPath(slug)
	if err != nil {
		return
	}
	recorded, readErr := config.ReadWorkspaceRecord(recordPath)
	if readErr == nil && strings.TrimSpace(recorded) == requestedID {
		if globalDir, gErr := config.GetGlobalDir(); gErr == nil && globalDir != "" {
			if bwDir, oErr := scionfs.OpenBelow(globalDir, filepath.Base(filepath.Dir(recordPath)), scionfs.Options{Policy: scionfs.PolicyPrivateState}); oErr == nil {
				_ = bwDir.Remove(filepath.Base(recordPath))
				_ = bwDir.Close()
			}
		}
	}
}

// brokerProjectDirOwner returns the project ID recorded for the hub-managed
// project directory projectPath (~/.scion/projects/<slug>) when it differs
// from projectID, else "". When this broker has a workspace record for slug
// (broker-workspaces/<slug>, written with the hub project ID when the copy
// was populated), that record alone decides: a broker copy's .scion entry can
// legitimately hold another ID when identity alignment was skipped
// (recordHubProjectIdentity). Only without a record does the directory's
// .scion entry (project-id file or marker) decide. An absent or unreadable
// identity does not count as a different project.
func brokerProjectDirOwner(projectPath, slug, projectID string) string {
	if recordPath, err := config.BrokerWorkspaceRecordPath(slug); err == nil {
		if recorded, err := config.ReadWorkspaceRecord(recordPath); err == nil && recorded != "" {
			if recorded != projectID {
				return recorded
			}
			return ""
		}
	}
	if recorded := projectIDAtPath(filepath.Join(projectPath, config.DotScion)); recorded != "" && recorded != projectID {
		return recorded
	}
	return ""
}

// hubManagedProjectSharedDirsBase returns the shared-dir storage directory
// <globalDir>/project-configs/<slug>__<short requestedProjectID>/shared-dirs
// of the hub-managed project at projectPath (~/.scion/projects/<slug>), the
// location config.GetSharedDirsBasePath gives such a project with split
// storage, which removing projectPath would leave behind.
//
// The path is computed from slug and requestedProjectID (both required);
// the project's .scion entry (marker file or project-id file) only has to
// agree with it. It returns ("", nil) when there is nothing to remove: the
// entry is missing or records no project (legacy layout, storage inside
// projectPath), or the storage does not exist. It returns an error when the
// entry disagrees with the request (a different project ID or slug, or a
// storage location other than the computed one) or the computed directory
// is not a real directory inside project-configs
// (projectConfigPathContained); the caller then leaves the storage alone.
// Other read errors on the .scion entry or during the containment check
// (for example an unreadable marker) count as absence or disagreement, so
// the storage is left in place in those cases too.
// It returns an error wrapping errSharedDirStorageUnreadable when the
// computed location cannot be read (for example a permission or I/O
// error), so the caller can fail the delete and keep the .scion entry,
// letting an operator re-run the delete (the hub does not retry it
// automatically), instead of leaving the storage behind.
//
// This assumes <slug>__<short ID> under project-configs belongs to the
// project being deleted. A linked (non hub-managed) copy of the same
// project on this broker with the same slug would share that directory and
// lose its shared dirs too; that copy belongs to the same hub project the
// hub is deleting, so its shared dirs go with it.
func hubManagedProjectSharedDirsBase(globalDir, projectPath, slug, requestedProjectID string) (string, error) {
	if requestedProjectID == "" {
		return "", fmt.Errorf("no project ID requested")
	}
	if filepath.Base(projectPath) != slug {
		return "", fmt.Errorf("project path does not match the slug")
	}
	dir := expectedProjectConfigDir(globalDir, slug, requestedProjectID)
	if dir == "" {
		return "", fmt.Errorf("slug or project ID is not usable as a path component")
	}
	want := filepath.Join(dir, config.SharedDirsSubdir)

	scionPath := filepath.Join(projectPath, config.DotScion)
	recordedID := projectIDAtPath(scionPath)
	if recordedID == "" {
		return "", nil
	}
	if recordedID != requestedProjectID {
		return "", fmt.Errorf("project records a different project ID")
	}
	var base string
	if ext, ok := config.ResolveBrokerWorkspaceConfigDir(projectPath); ok {
		var err error
		if base, err = config.GetSharedDirsBasePath(ext); err != nil {
			return "", err
		}
	} else {
		var err error
		if base, err = config.GetSharedDirsBasePath(scionPath); err != nil {
			return "", err
		}
	}
	if filepath.Clean(base) != want {
		return "", fmt.Errorf("shared-dir storage location does not match the request")
	}
	// Classify layout errors before probing readability: a symlink or
	// non-directory at the project's project-configs entry is left alone
	// rather than reported as unreadable.
	if info, err := os.Lstat(dir); os.IsNotExist(err) {
		return "", nil
	} else if err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		return "", fmt.Errorf("shared-dir storage is not a real directory inside project-configs")
	}
	if _, err := os.Lstat(want); os.IsNotExist(err) {
		return "", nil
	} else if err != nil && !errors.Is(err, syscall.ENOTDIR) && !errors.Is(err, syscall.ELOOP) {
		// ENOTDIR and ELOOP here only come from a broken project-configs
		// root (or a component above it) that is not a directory or loops;
		// the project's own entry was classified above. The containment
		// check below rejects it.
		return "", fmt.Errorf("%w: %v", errSharedDirStorageUnreadable, err)
	}
	if !projectConfigPathContained(globalDir, want) {
		return "", fmt.Errorf("shared-dir storage is not a real directory inside project-configs")
	}
	return want, nil
}

// projectConfigDirFor returns the project-configs entry
// <globalDir>/project-configs/<slug>__<short projectID> of the hub-managed
// project at projectPath (~/.scion/projects/<slug>), or "" when it must be
// left alone: the slug or ID is not usable as a path component, the
// project's .scion entry is missing, unreadable or records another project
// or slug, the location it resolves to is not that entry, or the entry is
// not a real directory inside project-configs. Read-only.
//
// As with hubManagedProjectSharedDirsBase, a linked (non hub-managed) copy
// of the same hub project on this broker with the same slug shares this
// <slug>__<short ID> entry, so deleting the project removes that whole
// entry, the linked copy's agent homes and launch markers included.
func projectConfigDirFor(globalDir, projectPath, slug, projectID string) string {
	dir := expectedProjectConfigDir(globalDir, slug, projectID)
	if dir == "" || projectID == "" || filepath.Base(projectPath) != slug {
		return ""
	}
	scionPath := filepath.Join(projectPath, config.DotScion)
	if projectIDAtPath(scionPath) != projectID {
		return ""
	}
	var ext string
	var err error
	if extDir, ok := config.ResolveBrokerWorkspaceConfigDir(projectPath); ok {
		ext = extDir
	} else {
		ext, err = config.GetGitProjectExternalConfigDir(scionPath)
	}
	if err != nil || ext == "" || filepath.Dir(filepath.Clean(ext)) != dir {
		return ""
	}
	if !projectConfigPathContained(globalDir, dir) {
		return ""
	}
	return dir
}

// errSharedDirStorageUnreadable means a hub-managed project's shared-dir
// storage location could not be read, so whether there is storage to remove
// is not known.
var errSharedDirStorageUnreadable = errors.New("shared-dir storage location could not be read")

// removeProjectConfigsSubtree removes path, which must lie inside
// <globalDir>/project-configs, through an os.Root opened at project-configs,
// so no step of the removal (descending into or unlinking entries) can
// leave that root even if an entry is replaced with a symlink after the
// caller checked it. The remaining window is a swap of an entry for a
// symlink to another location inside project-configs between the caller's
// projectConfigPathContained check and this call.
func removeProjectConfigsSubtree(globalDir, path string) error {
	rootDir := filepath.Join(globalDir, config.ProjectConfigsDir)
	rel, err := filepath.Rel(rootDir, path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return fmt.Errorf("%s is not inside %s", path, rootDir)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	err = root.RemoveAll(rel)
	if err != nil && errors.Is(err, os.ErrPermission) {
		if mismatch := findForeignOwnerInRoot(root, rootDir, rel); mismatch != nil {
			return &deleteOwnershipError{mismatch: mismatch, err: err}
		}
	}
	return err
}

// errDeleteTargetNotFound means no agent with the requested slug exists in
// the requested project on any runtime of this broker, nor as files in that
// project's hub-managed directory.
var errDeleteTargetNotFound = errors.New("agent not found in project")

// errDeleteTargetRunMismatch means a delete carried a run ID and every entry
// holding the name belongs to a different run (ptone/scion#2550). The broker
// answers 404 like errDeleteTargetNotFound but, unlike it, performs no
// cleanup at all: whatever remains belongs to the live, newer run.
var errDeleteTargetRunMismatch = errors.New("no entry for the requested run")

// deleteRunMismatchError is resolveDeleteTarget's errDeleteTargetRunMismatch,
// carrying the run that holds the name (current): the single run of the
// container entries the run filter dropped, or "" when they carry more than
// one run or none of them is a container (ptone/scion#3080). The delete's
// run-mismatch 404 reports it so the hub does not finalize a row whose
// agent still runs here under another run.
type deleteRunMismatchError struct {
	current string
}

func (e *deleteRunMismatchError) Error() string { return errDeleteTargetRunMismatch.Error() }
func (e *deleteRunMismatchError) Unwrap() error { return errDeleteTargetRunMismatch }

// selectDeleteCandidates is a run-scoped delete's selection over the
// entries listed for the name, shared by resolveDeleteTarget and the
// DeleteTarget race path (deleteRaceSelection) so both answer the same
// runtime state the same way: filterDeleteCandidatesByRun picks the
// candidates that may be targets; when none is left and entries of other
// runs were dropped, mismatch is true and current is their run
// (otherRunContainerID, "" for several runs).
func selectDeleteCandidates(cands []agentCandidate, runID string) (targets []agentCandidate, mismatch bool, current string) {
	targets, otherRun := filterDeleteCandidatesByRun(cands, runID, func(c agentCandidate) api.AgentInfo { return c.entry })
	if len(targets) == 0 && otherRun {
		return nil, true, otherRunContainerID(cands, runID)
	}
	return targets, false, ""
}

// deleteRaceSelection re-lists the agent's entries after the runtime
// refused a run-scoped delete because another run took the name
// (scionrt.ErrRunMismatch) and applies selectDeleteCandidates to them. It
// lists allManagers(ctx) plus mgr (the runtime the delete went to), as
// currentRunID does. current is the run holding the name when only other
// runs' entries are left. retarget is true when a container the delete may
// target is left (a legacy unlabelled container, or one of runID) beside a
// container of another run, which confirms the runtime's refusal. Without
// such a container the listing contradicts the runtime (it is stale): a
// retry would resolve the same entry and be refused again, so retarget is
// false and the answer is the run-mismatch 404 with no current run, as
// before. A List failure gives neither.
func (s *Server) deleteRaceSelection(ctx context.Context, mgr agent.Manager, id, projectID, runID string) (current string, retarget bool) {
	managers := s.allManagers(ctx)
	if mgr != nil && !slices.Contains(managers, mgr) {
		managers = append(managers, mgr)
	}
	cands, err := s.collectAgentCandidates(ctx, managers, id, projectID,
		"Agent delete: could not re-list the agent to report its current run")
	if err != nil {
		return "", false
	}
	targets, _, current := selectDeleteCandidates(cands, runID)
	otherRunListed := slices.ContainsFunc(cands, func(c agentCandidate) bool {
		return c.entry.ContainerID != "" && c.entry.RunID != "" && c.entry.RunID != runID
	})
	return current, otherRunListed && candidatesHaveContainer(targets)
}

// otherRunContainerID returns the run of the container entries in cands
// labelled with a run other than runID, when they all carry the same one;
// "" when there are none or they carry more than one run. File-only entries
// do not count, as in currentRunID.
func otherRunContainerID(cands []agentCandidate, runID string) string {
	current := ""
	for _, c := range cands {
		r := c.entry.RunID
		if c.entry.ContainerID == "" || r == "" || r == runID {
			continue
		}
		if current != "" && current != r {
			return ""
		}
		current = r
	}
	return current
}

// markAgentSoftDeleted writes the soft-delete mark to agent-info.json; a
// variable so tests can observe the write. Tests that
// replace it must not call t.Parallel, since every Server shares it.
var markAgentSoftDeleted = agent.MarkAgentSoftDeleted

// checkRetainedAgentFiles checks that an agent's files are still the
// retained files of a soft-deleted agent; a variable so tests can replace
// its answer. Tests that replace it must not call t.Parallel, since every
// Server shares it.
var checkRetainedAgentFiles = agent.CheckRetainedAgentFiles

// retainedPurgeRefusal returns why a purge of retained files must remove
// nothing for target (ptone/scion#4744), or "" when the files may be
// removed: a runtime entry still holds the agent (a live agent, or one this
// broker cannot tell is gone), a start of the agent is in flight
// (launchInFlight), the agent's project directory is unknown, or
// checkRetainedAgentFiles refuses the files (no soft-delete mark, or a
// symlinked agent directory). The reasons name no host path.
func retainedPurgeRefusal(target *deleteTarget, projectPath string, launchInFlight bool) string {
	switch {
	case target.containerID != "":
		return "a runtime entry still holds the agent"
	case launchInFlight:
		return "a start of the agent is in flight"
	case projectPath == "":
		return "the agent's project directory could not be resolved"
	}
	err := checkRetainedAgentFiles(target.name, projectPath)
	switch {
	case err == nil:
		return ""
	case errors.Is(err, agent.ErrRetainedFilesSymlink):
		return "an agent directory is a symlink"
	case errors.Is(err, agent.ErrRetainedFilesNotMarked):
		return "the agent's files carry no soft-delete mark"
	default:
		return "the agent's files could not be checked"
	}
}

// deleteRunRef is the RunRef a resolved delete passes to the runtime: the
// entry's own run label, or, for a legacy entry with no run label, the run
// the request named (requestRunID, possibly empty). Passing the requested
// run for a legacy entry lets a run-aware runtime (Kubernetes) re-check the
// entry at delete time: an unlabelled entry still matches, but an entry of
// another run that replaced it after the list is left alone
// (ptone/scion#2550). A file-only target (no container) passes no run.
func deleteRunRef(t *deleteTarget, requestRunID string) scionrt.RunRef {
	ref := scionrt.RunRef{ID: t.containerID, RunID: t.runID}
	if ref.RunID == "" && ref.ID != "" {
		ref.RunID = requestRunID
	}
	return ref
}

// errDeleteTargetUnknown means the agent could not be resolved because a
// runtime listing failed.
var errDeleteTargetUnknown = errors.New("could not list agents to resolve delete target")

// nfsAgentFilesRemover is implemented by agent managers that can remove an
// agent's worktree or own workspace from the NFS workspace export on
// delete.
type nfsAgentFilesRemover interface {
	RemoveNFSAgentFiles(ctx context.Context, projectPath, projectID, agentName string) ([]projectfs.Deletion, error)
}

var _ nfsAgentFilesRemover = (*agent.AgentManager)(nil)

// nfsMoveWorkspaceChecker is implemented by managers that can confirm a
// moved agent's workspace on the NFS export (agent.AgentManager).
type nfsMoveWorkspaceChecker interface {
	CheckNFSMoveWorkspace(projectPath, projectID, agentName, kind string) (string, error)
}

var _ nfsMoveWorkspaceChecker = (*agent.AgentManager)(nil)

// moveWorkspaceAbsenceChecker is implemented by managers that can confirm,
// before a forced move provisions an agent, that the broker has no files
// for it yet (agent.AgentManager).
type moveWorkspaceAbsenceChecker interface {
	CheckMoveWorkspaceAbsent(ctx context.Context, opts api.StartOptions) ([]string, error)
}

var _ moveWorkspaceAbsenceChecker = (*agent.AgentManager)(nil)

// moveMarkerChecker is implemented by managers that can confirm a forced
// move's marker on the agent's directories before its rollback delete
// (agent.AgentManager).
type moveMarkerChecker interface {
	CheckMoveMarkers(ctx context.Context, projectPath, projectID, hubProjectID, agentName, sharerKey, moveID string) ([]string, error)
}

var _ moveMarkerChecker = (*agent.AgentManager)(nil)

// errAgentIdentityUnknown means a runtime process restart dropped the
// in-memory record a runtime needs to tell "not found" apart from "exists,
// but this process can no longer identify which project it belongs to," for
// at least one actor in the runtime's own scope for a project (see
// RecordlessActorProber). Reporting not-found here would let the hub treat
// an unresolved delete/stop as an idempotent success and orphan the actor.
var errAgentIdentityUnknown = errors.New("agent identity unknown after a runtime process restart")

// logKeyRuntimeScope is the structured-log key under which the broker
// records the runtime-specific scope a RecordlessActorProber reports (for
// example, a namespace) when a delete/stop fails with
// errAgentIdentityUnknown. The broker only carries this generic key; the
// value is whatever the prober supplies, and it goes to the broker log
// only, never into an HTTP response body.
const logKeyRuntimeScope = "runtime_scope"

// agentIdentityUnknownError carries the record-less actor names and the
// runtime's own scope for them (as reported by the prober) alongside
// errAgentIdentityUnknown, so resolveDeleteTarget's caller (deleteAgent) can
// log both at WARN in the broker log, without ever putting them in the HTTP
// response body: Error() deliberately reports only the count, exactly what
// AgentIdentityUnknown's body already carries, so nothing about this type
// changes what a caller sees from err.Error() or errors.Is(err,
// errAgentIdentityUnknown).
type agentIdentityUnknownError struct {
	Scope string
	Names []string
}

func (e *agentIdentityUnknownError) Error() string {
	return fmt.Sprintf("%d actor(s) with no runtime-process record after a runtime restart; agent identity unknown; operator cleanup required", len(e.Names))
}

func (e *agentIdentityUnknownError) Unwrap() error {
	return errAgentIdentityUnknown
}

// recordlessActorProbe checks every manager in managers whose runtime
// implements the optional RecordlessActorProber capability for record-less
// actors belonging to projectID, and returns the prober-reported scope with
// the actor names. A probe error is returned immediately as an explicit
// failure — never treated as "no record-less actors" — matching how a
// runtime listing failure elsewhere on this path is never treated as
// not-found either.
//
// Results are deduped by actor UID across every manager the probe checks,
// not by "scope/name", because two managers can both report an actor with
// the same scope and name for two different reasons that need different
// treatment —
//   - the SAME actor, reached twice (e.g. resolveManagerForOpts caching a
//     second manager for a profile whose runtime points at the same backend
//     as the default) — this must be deduped, or the 409 message
//     double-counts it;
//   - two DIFFERENT actors that merely collide on scope+name, because a
//     runtime may derive its scope from projectID alone regardless of which
//     backend a profile points at — this must NOT be deduped, or the
//     operator is told about only one of two actors that both need
//     cleaning up.
//
// The UID (see RecordlessActor) tells these apart where scope+name cannot:
// a real duplicate report of the same actor carries the same UID both
// times, while two distinct actors do not. Only currently registered
// managers are probed: a restarted broker does not probe a non-default
// profile's backend until that profile is used again and re-registers its
// runtime as an auxiliary runtime.
func recordlessActorProbe(ctx context.Context, managers []agent.Manager, projectID string) (scope string, actorNames []string, err error) {
	seen := make(map[string]bool)
	for _, mgr := range managers {
		am, ok := mgr.(*agent.AgentManager)
		if !ok || am.Runtime == nil {
			continue
		}
		prober, ok := am.Runtime.(scionrt.RecordlessActorProber)
		if !ok {
			continue
		}
		probeScope, found, perr := prober.RecordlessActors(ctx, projectID)
		if perr != nil {
			return "", nil, perr
		}
		for _, a := range found {
			key := a.UID
			if key == "" {
				// Defensive only: a UID is expected on every entry, so this
				// falls back to the collision-prone scope/name key rather
				// than dropping the entry.
				key = probeScope + "/" + a.Name
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			scope = probeScope
			actorNames = append(actorNames, a.Name)
		}
	}
	return scope, actorNames, nil
}

// deleteTarget is the single, project-matched agent a delete acts on.
type deleteTarget struct {
	mgr         agent.Manager
	name        string // agent directory / slug name used for file cleanup
	containerID string // empty for a file-only (never started / container gone) agent
	runID       string // the entry's scion.run_id label; empty for legacy or file-only entries
	agentID     string // the entry's agent_id label; empty for file-only or unlabelled entries
	harness     string // resolved harness/harness_config hint from runtime entry, if present
	image       string // the entry's image; empty for a file-only entry
	projectPath string
	projectID   string
}

// deleteSharerKey decides, for a delete, the key the agent's worktree and
// sharer registry entry are found under (agent.DeleteHubAgentFiles; ""
// means the agent name), from the hub's agent ID (hubAgentID, already
// validated), the runtime entry's agent_id label (labelID, "" for a
// file-only or unlabelled entry) and the agent name. mismatch reports a
// runtime entry labelled with another agent's ID: the delete must then
// touch nothing.
//
// A label equal to the agent name or its slug is the label of an agent
// started outside hub dispatch (created locally and linked, or a
// workstation's linked checkout), which is provisioned by name: that is no
// mismatch, and the name is the key. An older hub sends no agent ID: a
// label that is a valid path element is then the key, as it is the ID the
// agent was provisioned under.
func deleteSharerKey(hubAgentID, labelID, name string) (key string, mismatch bool) {
	switch {
	case labelID == "" || labelID == hubAgentID:
		return hubAgentID, false
	case labelID == name || labelID == api.Slugify(name):
		return "", false
	case hubAgentID == "":
		if isSingleCleanPathElement(labelID) {
			return labelID, false
		}
		return "", false
	default:
		return "", true
	}
}

// agentNameMatches reports whether a runtime entry is the agent named id.
func agentNameMatches(a api.AgentInfo, id string) bool {
	return a.Name == id || a.ContainerID == id || a.Slug == id ||
		strings.TrimPrefix(a.Name, "/") == id
}

// agentInProjectStrict is agent.InProjectStrict. Unlike matchesAgentProject,
// an entry with no project identity does not match.
func agentInProjectStrict(a api.AgentInfo, projectID string) bool {
	return agent.InProjectStrict(a, projectID)
}

// legacyEntryInProject is agent.LegacyEntryInProject: an entry with no
// project identity stands for an agent of projectID only if it is a
// container whose recorded project path identifies as projectID. Every
// project-scoped operation applies this one rule.
func legacyEntryInProject(a api.AgentInfo, projectID string) bool {
	return agent.LegacyEntryInProject(a, projectID)
}

// agentCandidate is a runtime entry for an agent name, with the manager
// that listed it.
type agentCandidate struct {
	mgr   agent.Manager
	entry api.AgentInfo
}

// candidatesHaveContainer reports whether any candidate is a runtime entry
// with a container (as opposed to an entry for the agent's files only).
func candidatesHaveContainer(cs []agentCandidate) bool {
	for _, c := range cs {
		if c.entry.ContainerID != "" {
			return true
		}
	}
	return false
}

// collectAgentCandidates lists managers for the entries named id, scoped
// to projectID the way a delete resolves its target: entries labelled with
// the project, else legacy (unlabelled) containers whose recorded path
// identifies as projectID. With no projectID, every entry of the name.
// Entries are de-duplicated by operation ID (scionrt.AgentOperationID: the
// container ID, namespace-qualified for Kubernetes pods; or path, for file-only
// entries). The error is the last List failure; the candidates from the
// managers that listed are still returned.
func (s *Server) collectAgentCandidates(ctx context.Context, managers []agent.Manager, id, projectID, logMsg string) ([]agentCandidate, error) {
	var listErr error
	collect := func(filter map[string]string, accept func(api.AgentInfo) bool) []agentCandidate {
		var out []agentCandidate
		seen := map[string]bool{}
		for _, mgr := range managers {
			if mgr == nil {
				continue
			}
			agents, err := mgr.List(ctx, filter)
			if err != nil {
				s.agentLifecycleLog.Warn(logMsg, "agent_id", id, "error", err)
				listErr = err
				continue
			}
			for _, a := range agents {
				if !agentNameMatches(a, id) || !accept(a) {
					continue
				}
				// Keyed by the operation ID, so same-named Kubernetes pods
				// in different namespaces stay distinct candidates (and
				// make the result ambiguous) instead of collapsing into one.
				key := scionrt.AgentOperationID(a)
				if key == "" {
					key = "path:" + a.ProjectPath + "|" + a.Name
				}
				if seen[key] {
					continue
				}
				seen[key] = true
				out = append(out, agentCandidate{mgr: mgr, entry: a})
			}
		}
		return out
	}

	var matches []agentCandidate
	if projectID != "" {
		matches = collect(map[string]string{
			"scion.agent":              "true",
			projectkeys.LabelProjectID: projectID,
		}, func(a api.AgentInfo) bool { return agentInProjectStrict(a, projectID) })
		if len(matches) == 0 {
			// Legacy (pre-label) containers carry no project ID. Accept one
			// only if its recorded project path positively identifies as
			// projectID; otherwise a same-named legacy container from another
			// project could be deleted.
			matches = collect(map[string]string{"scion.agent": "true"}, func(a api.AgentInfo) bool {
				return legacyEntryInProject(a, projectID)
			})
		}
	} else {
		matches = collect(map[string]string{"scion.agent": "true"}, func(api.AgentInfo) bool { return true })
	}
	return matches, listErr
}

// collectTargetCandidates lists the entries a delete or a run-scoped stop
// of id in projectID chooses its target from (ptone/scion#2550): the
// recorded-runtime restriction (GoogleCloudPlatform/scion#2423) narrows
// the managers first (allManagers), collectAgentCandidates applies the
// project scoping and the legacy-path check, and, when the agent's own
// runtime holds no container for it, the other registered runtimes are
// searched too (see below). A run filter (selectDeleteCandidates) applies
// only to what this returns, so stop and delete see the same candidates
// for the same project, name and runtime state. op names the operation in
// log messages. The error is collectAgentCandidates' List failure on the
// first listing.
func (s *Server) collectTargetCandidates(ctx context.Context, id, projectID, op string) ([]agentCandidate, error) {
	managers := s.targetManagers(ctx, id, projectID)
	matches, listErr := s.collectAgentCandidates(ctx, managers, id, projectID, op+": runtime list failed")

	// The agent's own runtime (ensureAgentOwnRuntime; managers is then just
	// that runtime) listed cleanly but holds no container for the agent (at
	// most an entry for its files). Its container may still run in a
	// runtime its profile selected before (the profile's runtime or
	// namespace was changed), so search the other registered runtimes too,
	// best effort: a runtime that cannot be listed is logged and skipped,
	// and does not fail the operation. A container found there is the target.
	// The run filter below applies to what this search finds as well.
	if own := s.ownRuntimeFor(ctx); own != nil && listErr == nil && !candidatesHaveContainer(matches) {
		walked, _ := s.collectAgentCandidates(ctx, s.otherManagers(ctx, own), id, projectID,
			op+": runtime list failed while searching the other runtimes; skipped")
		if candidatesHaveContainer(walked) {
			matches = matches[:0]
			for _, c := range walked {
				if c.entry.ContainerID != "" {
					matches = append(matches, c)
				}
			}
		} else if len(matches) == 0 {
			matches = walked
		}
		if !candidatesHaveContainer(matches) {
			// Name what was checked, so an operator can find a container
			// left where earlier settings put it.
			s.agentLifecycleLog.Warn(op+": no container found in the agent's own runtime or the other registered runtimes",
				"agent_id", id, "project_id", projectID, "profile", own.profile,
				"runtime", own.rt.Name(), "namespace", ownRuntimeNamespace(own.rt))
		}
	}
	return matches, listErr
}

// resolveDeleteTarget finds the one agent entry a delete of id in projectID
// must act on, searching the default runtime and every auxiliary runtime.
//
// With a projectID:
//   - runtime entries positively labelled for projectID are preferred; the
//     List call carries the project scope label;
//   - if none exist, a legacy container carrying no project identity at all
//     is accepted only if its recorded project path identifies as projectID
//     (pre-label containers). File-only entries synthesised from the
//     broker's CWD project are never accepted this way;
//   - a runtime entry's project path is used for files only if it verifiably
//     belongs to projectID;
//   - if no runtime entry matches, agent files are looked for only in the
//     project directory (hub-managed, or linked via the hub's path hint or
//     the broker's working project) whose recorded project ID is projectID;
//   - otherwise errDeleteTargetNotFound.
//
// Without a projectID (solo/CLI), any same-named entry matches, and the
// hub-managed directory scan must find exactly one project.
//
// With a runID (ptone/scion#2550), the entries found above are further
// filtered by their scion.run_id label (see filterDeleteCandidatesByRun):
//   - an entry labelled runID is a target;
//   - an entry labelled with a different, non-empty run ID is never a target;
//   - a legacy container with no run ID label (created before run IDs
//     existed) still matches by name, as before;
//   - a file-only entry (no container) matches only if no entry of another
//     run holds the name, since such files belong to that live run;
//   - if entries of another run were dropped and nothing is left, the result
//     is errDeleteTargetRunMismatch, and no file-only lookup is attempted.
//
// Without a runID, behaviour is exactly as before.
//
// More than one distinct match is an error (fail closed) rather than a guess.
func (s *Server) resolveDeleteTarget(ctx context.Context, id, projectID, runID, projectPathHint string, needProjectPath bool) (*deleteTarget, error) {
	managers := s.targetManagers(ctx, id, projectID)
	matches, listErr := s.collectTargetCandidates(ctx, id, projectID, "Agent delete")

	if runID != "" {
		var mismatch bool
		var current string
		matches, mismatch, current = selectDeleteCandidates(matches, runID)
		if mismatch {
			// A runtime that could not be listed may hold the requested
			// run's entry. Fail closed (see the listErr case below) rather
			// than answer 404, which the hub treats as a completed delete.
			if listErr != nil {
				return nil, errDeleteTargetUnknown
			}
			return nil, &deleteRunMismatchError{current: current}
		}
	}

	switch {
	case len(matches) > 1:
		return nil, fmt.Errorf("agent '%s' is ambiguous: %d agents match in project %q", id, len(matches), projectID)
	case len(matches) == 1:
		m := matches[0]
		t := &deleteTarget{
			mgr:         m.mgr,
			name:        id,
			containerID: scionrt.AgentOperationID(m.entry),
			runID:       m.entry.RunID,
			agentID:     m.entry.Labels[api.LabelAgentID],
			harness:     m.entry.Harness,
			image:       m.entry.Image,
			projectPath: m.entry.ProjectPath,
			projectID:   m.entry.ProjectID,
		}
		if t.harness == "" {
			t.harness = m.entry.HarnessConfig
		}
		if t.projectID == "" {
			t.projectID = m.entry.Project
		}
		if t.projectPath != "" && !s.trustedDeleteProjectPath(t.projectPath, projectID, projectPathHint) {
			// The path comes from a runtime label/annotation, which may be
			// stale or crafted. Never delete files there unless the path is
			// verifiably this project's and lies inside an allowed root; fall
			// back to the broker's own, identity-checked resolution below.
			s.agentLifecycleLog.Warn("Agent delete: ignoring runtime project path that does not belong to the project",
				"agent_id", id, "project_id", projectID, "path", t.projectPath)
			t.projectPath = ""
		}
		if t.projectPath == "" && needProjectPath {
			// The runtime entry carries no project path (e.g. no
			// annotation). Resolve it only from this project's own
			// directory (hub-managed or linked), never by a project-blind
			// scan.
			resolved, err := s.findAgentProjectDir(id, projectID, projectPathHint)
			if err != nil {
				return nil, err
			}
			t.projectPath = resolved
		}
		return t, nil
	}

	// No runtime entry was found. If a runtime could not be listed, that is
	// not known to be true: its container may still be running. Fail rather
	// than delete only the files (orphaning the container) or report a 404
	// (which the hub treats as a completed delete). listErr itself is
	// already logged where it was captured, above (a raw runtime List
	// error may carry an actor/runtime-scope name); errDeleteTargetUnknown's
	// own fixed message is what reaches the caller and, from there, the
	// HTTP body.
	if listErr != nil {
		return nil, errDeleteTargetUnknown
	}

	// Before accepting a file-only target below (which reports success —
	// files deleted, HTTP 204 — while never touching the runtime), check
	// whether a runtime process restart left at least one record-less actor
	// in the runtime's own scope for this project (the optional
	// RecordlessActorProber capability). This runs on every "no runtime
	// entry matched" outcome, not only when the file scan also finds
	// nothing: a persisted project directory (a workstation or a
	// PVC-backed $HOME) can resolve a file-only target even for an agent
	// whose actor is still running, record-less, on its backend — reporting
	// that as success would delete only the files and orphan the actor and
	// whatever the runtime provisioned for it. Scoped to projectID != "" so
	// a project-blind delete (solo/CLI) is unaffected; a runtime with no
	// RecordlessActorProber, or a project whose scope holds no record-less
	// actor, falls through unchanged.
	if projectID != "" {
		scope, recordless, perr := recordlessActorProbe(ctx, managers, projectID)
		if perr != nil {
			// Same rule as the listErr case above: log the raw error, return
			// errDeleteTargetUnknown's fixed, scope-free message.
			s.agentLifecycleLog.Warn("Agent delete: record-less actor probe failed", "agent_id", id, "project_id", projectID, "error", perr)
			return nil, errDeleteTargetUnknown
		}
		if len(recordless) > 0 {
			return nil, &agentIdentityUnknownError{Scope: scope, Names: recordless}
		}
	}

	// The agent may exist only as files (never started, or its container is
	// gone). Look only in this project's directory.
	resolved, err := s.findAgentProjectDir(id, projectID, projectPathHint)
	if err != nil {
		return nil, err
	}
	if resolved == "" {
		return nil, errDeleteTargetNotFound
	}
	s.agentLifecycleLog.Debug("Resolved agent project path for file-only delete",
		"agent_id", id, "project_id", projectID, "path", resolved)
	return &deleteTarget{
		mgr:         s.currentManager(),
		name:        id,
		projectPath: resolved,
		projectID:   projectID,
	}, nil
}

// filterDeleteCandidatesByRun keeps the delete candidates that may belong to
// run runID (see resolveDeleteTarget) and reports whether any candidate was
// dropped because it is labelled with a different run. It is a separate
// step over the candidate list, so it composes with however the candidates
// were looked up.
//
// Candidates labelled with exactly runID win: when there are any, only
// they are kept, so the run ID also resolves a name shared with a legacy
// or file-only entry instead of reporting it ambiguous.
//
// Without an exact match, a legacy container with no run ID label is kept
// so that deleting an agent started before run IDs existed works as
// before; it cannot be told apart from the requested run, and an agent
// started since then always carries a label. A file-only entry (no
// container) carries no label either, but when another run's entry holds
// the name those files are that run's, so it is dropped then.
func filterDeleteCandidatesByRun[T any](cands []T, runID string, entry func(T) api.AgentInfo) ([]T, bool) {
	var otherRun bool
	var exact []T
	for _, c := range cands {
		switch r := entry(c).RunID; {
		case r == runID:
			exact = append(exact, c)
		case r != "":
			otherRun = true
		}
	}
	if len(exact) > 0 {
		return exact, otherRun
	}
	var out []T
	for _, c := range cands {
		e := entry(c)
		switch {
		case e.RunID != "":
			// Another run's entry: never a target.
		case e.ContainerID != "":
			// Legacy unlabelled container: matches by name.
			out = append(out, c)
		case !otherRun:
			// File-only entry with no live entry of another run.
			out = append(out, c)
		}
	}
	return out, otherRun
}

// agentResourceCleaner is implemented by managers whose runtime can remove
// per-agent objects left behind after the agent's container is gone (see
// runtime.AgentResourceCleaner and agent.AgentManager.CleanupAgentResources).
type agentResourceCleaner interface {
	CleanupAgentResources(ctx context.Context, agentName, projectID, runID string) error
}

// cleanupLeftoverAgentResources removes the per-agent runtime objects of an
// agent whose container no longer exists, across the default and every
// auxiliary runtime, since the container may have run on any of them. When
// the request carries a recorded runtime type (ptone/scion#2748), only
// runtimes of that type are cleaned. It is scoped to projectID and does
// nothing without one. It is best effort: a failure is logged and does not
// fail the delete, matching the cleanup that runtime Delete does when the
// container still exists.
//
// runID is the run the delete names (ptone/scion#2550): only that run's
// objects and legacy objects with no run label are removed, never another
// run's, so a delete naming an older run leaves the objects of a newer run
// whose container does not exist yet (as Kubernetes deleteRun does when the
// pod is gone). An empty runID cleans by name, as before.
//
// On a flat instance the cleanup runs only for an agent whose ownership
// record this instance holds, and never, for a delete fenced to a run, while
// another run of the agent is live: leftover objects are found by name, so
// they may be that newer run's (ptone/scion#3274).
//
// A legacy Runtime Broker logs a cleanup failure and goes on (the delete
// still succeeds); a flat instance returns it, so the delete fails and is
// retried rather than reported done with its objects left behind.
func (s *Server) cleanupLeftoverAgentResources(ctx context.Context, agentName, projectID, runID string) error {
	if projectID == "" {
		return nil
	}
	slug := api.Slugify(agentName)
	if !s.leftoverCleanupAllowed(projectID, slug, runID) {
		s.agentLifecycleLog.Info("Agent delete: leftover runtime objects left in place (not this instance's to remove, or another run is live)",
			"agent_id", agentName, "project_id", projectID, "run_id", runID)
		return nil
	}
	var errs []error
	for _, mgr := range s.allManagers(ctx) {
		c, ok := mgr.(agentResourceCleaner)
		if !ok {
			continue
		}
		if err := c.CleanupAgentResources(ctx, slug, projectID, runID); err != nil {
			s.agentLifecycleLog.Warn("Agent delete: failed to remove leftover runtime objects",
				"agent_id", agentName, "project_id", projectID, "run_id", runID, "error", err)
			errs = append(errs, err)
		}
	}
	if s.ownership == nil {
		return nil
	}
	return errors.Join(errs...)
}

// findAgentProjectDir returns the .scion dir of the project that owns the
// agent's files, or "" if none. It checks the hub-managed project directories
// first. When projectID is set it then checks linked (non hub-managed)
// projects: the path the hub registered for this project on this broker
// (projectPathHint, i.e. the provider's LocalPath) and the broker's own
// working project. A linked path is used only if its recorded project identity
// equals projectID, so a stale or wrong hint can never redirect deletion to
// another project's files.
func (s *Server) findAgentProjectDir(agentName, projectID, projectPathHint string) (string, error) {
	// A hub-managed project (no linked path hint) on the shared Layout is
	// resolved there only, fail-closed, never by the broker-local scan.
	if projectPathHint == "" {
		if dir, handled, err := s.findAgentInSharedProject(context.Background(), agentName, projectID, true); handled {
			return dir, err
		}
	}
	resolved, err := findAgentInHubManagedProjects(agentName, projectID)
	if err != nil || resolved != "" || projectID == "" {
		return resolved, err
	}
	var candidates []string
	if projectPathHint != "" && (!s.config.HubEnabled || s.config.WorkstationMode || s.isManagedProjectPath(projectPathHint)) {
		candidates = append(candidates, projectPathHint)
	}
	if !s.config.HubEnabled || s.config.WorkstationMode {
		if cwdProject, err := config.GetResolvedProjectDir(""); err == nil {
			candidates = append(candidates, cwdProject)
		}
	}
	for _, c := range candidates {
		if dir := linkedProjectAgentDir(c, agentName, projectID); dir != "" {
			return dir, nil
		}
	}
	return "", nil
}

// linkedProjectAgentDir returns the resolved .scion dir of the linked project
// at path if that project's identity is projectID and it holds files for
// agentName, otherwise "". path may be the project root or its .scion entry.
// Identity comes from the project-id file inside the .scion directory.
func linkedProjectAgentDir(path, agentName, projectID string) string {
	if path == "" || projectID == "" || !isSingleCleanPathElement(agentName) {
		return ""
	}
	if !pathIdentifiesAs(path, projectID) {
		return ""
	}
	entry := scionEntry(path)
	if entry == "" {
		return ""
	}
	if info, err := os.Lstat(entry); err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return ""
	}
	if globalDir, err := config.GetGlobalDir(); err == nil && projectkeys.ResolvedPathEqual(entry, globalDir) {
		return ""
	}
	scionDir, err := config.GetResolvedProjectDir(entry)
	if err != nil || scionDir == "" {
		return ""
	}
	if !hubManagedProjectHasAgent(scionDir, agentName) {
		return ""
	}
	return scionDir
}

// scionEntry is agent.ScionEntry.
func scionEntry(path string) string { return agent.ScionEntry(path) }

// projectIDAtPath is agent.ProjectIDAtPath.
func projectIDAtPath(path string) string { return agent.ProjectIDAtPath(path) }

// pathIdentifiesAs is agent.PathIdentifiesAs.
func pathIdentifiesAs(path, projectID string) bool { return agent.PathIdentifiesAs(path, projectID) }

// externalConfigShortID is agent.ExternalConfigShortID.
func externalConfigShortID(path string) (string, bool) { return agent.ExternalConfigShortID(path) }

// isManagedProjectPath reports whether path lies inside one of the broker's
// local managed project roots:
//   - a direct child of <globalDir>/projects/<slug> (or its .scion dir),
//     verified with pathcanon.Within and without symlink escapes (including on
//     .scion itself);
//   - a canonical external project config dir under <globalDir>/project-configs.
//
// Shared-storage UUID-keyed project config dirs are checked by
// (*Server).isManagedProjectPath against the broker's configured StorageLayout.
func isManagedProjectPath(path string) bool {
	if path == "" {
		return false
	}
	if _, ok := externalConfigShortID(path); ok {
		return true
	}
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	projectDir := abs
	if filepath.Base(projectDir) == config.DotScion {
		projectDir = filepath.Dir(projectDir)
	}
	projectsDir := filepath.Join(globalDir, config.ProjectsDir)
	within, err := pathcanon.Within(projectsDir, projectDir)
	if err != nil || !within {
		return false
	}
	resolvedProjectDir := projectkeys.ResolvePathForCompare(projectDir)
	if !projectkeys.ResolvedPathEqual(filepath.Dir(resolvedProjectDir), projectsDir) {
		return false
	}
	info, err := os.Lstat(resolvedProjectDir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	// Fail closed if .scion exists and is a symlink or non-directory.
	scionPath := filepath.Join(resolvedProjectDir, config.DotScion)
	if sinfo, serr := os.Lstat(scionPath); serr == nil {
		if sinfo.Mode()&os.ModeSymlink != 0 || !sinfo.IsDir() {
			return false
		}
	} else if !os.IsNotExist(serr) {
		return false
	}
	// Accept either a direct child of <globalDir>/projects (not a symlink) or
	// a pre-migration symlink under <globalDir> pointing into
	// <globalDir>/projects.
	parentDir := filepath.Dir(projectDir)
	if projectkeys.ResolvedPathEqual(parentDir, projectsDir) {
		if rawInfo, rerr := os.Lstat(projectDir); rerr != nil || rawInfo.Mode()&os.ModeSymlink != 0 || !rawInfo.IsDir() {
			return false
		}
	} else {
		if withinGlobal, gerr := pathcanon.Within(globalDir, parentDir); gerr != nil || !withinGlobal {
			return false
		}
	}
	return true
}

// isManagedProjectPath reports whether path lies inside one of the broker's
// managed project roots, including the broker's configured shared storage
// layout when Backend.Shared() is enabled.
func (s *Server) isManagedProjectPath(path string) bool {
	if isManagedProjectPath(path) {
		return true
	}
	return s.isSharedLayoutProjectPath(path)
}

// isSharedLayoutProjectPath reports whether path is a shared-storage
// UUID-keyed project config dir strictly contained under the broker's
// configured StorageLayout.HostBase and its project tree.
func (s *Server) isSharedLayoutProjectPath(path string) bool {
	layout := s.config.StorageLayout
	if !layout.Backend.Shared() || layout.HostBase == "" {
		return false
	}
	entry := scionEntry(path)
	if entry == "" || !config.IsSharedProjectConfigDir(entry) {
		return false
	}
	probe, err := layout.ProjectRoot("00000000-0000-0000-0000-000000000000")
	if err != nil {
		return false
	}
	tree := filepath.Dir(probe.HostPath)
	projectDir := filepath.Dir(entry)
	if within, werr := pathcanon.Within(layout.HostBase, entry); werr != nil || !within {
		return false
	}
	if within, werr := pathcanon.Within(tree, projectDir); werr != nil || !within {
		return false
	}
	if info, lerr := os.Lstat(projectDir); lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	if info, lerr := os.Lstat(entry); lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	parentDir := filepath.Dir(projectDir)
	if filepath.Clean(parentDir) != filepath.Clean(tree) {
		if info, lerr := os.Lstat(parentDir); lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return false
		}
	}
	resolvedProjectDir := projectkeys.ResolvePathForCompare(projectDir)
	return projectkeys.ResolvedPathEqual(filepath.Dir(resolvedProjectDir), tree)
}

// trustedDeleteProjectPath reports whether a runtime entry's project path may
// be used for file operations during agent deletion: it must pass
// (*Server).trustedEntryProjectPath AND lie within a managed root, the
// Hub-supplied projectPathHint (registered LocalPath, in workstation/solo
// mode), the broker's own working project (in workstation/solo mode), or the
// global dir (only when projectID is empty).
func (s *Server) trustedDeleteProjectPath(path, projectID, projectPathHint string) bool {
	if !s.trustedEntryProjectPath(path, projectID) {
		return false
	}
	return s.isAllowedDeleteProjectRoot(path, projectID, projectPathHint)
}

func (s *Server) isAllowedDeleteProjectRoot(path, projectID, projectPathHint string) bool {
	if s.isManagedProjectPath(path) {
		return true
	}
	if projectID == "" {
		if globalDir, err := config.GetGlobalDir(); err == nil && projectkeys.ResolvedPathEqual(path, globalDir) {
			return true
		}
	}
	if s.config.HubEnabled && !s.config.WorkstationMode {
		// Hosted brokers have no linked local checkouts outside managed roots.
		return false
	}
	entry := scionEntry(path)
	if entry == "" {
		return false
	}
	if projectPathHint != "" {
		if hintEntry := scionEntry(projectPathHint); hintEntry != "" && projectkeys.ResolvedPathEqual(entry, hintEntry) {
			return true
		}
	}
	if cwdProject, err := config.GetResolvedProjectDir(""); err == nil && cwdProject != "" {
		if projectkeys.ResolvedPathEqual(entry, cwdProject) {
			if projectID != "" {
				if globalDir, gerr := config.GetGlobalDir(); gerr == nil && projectkeys.ResolvedPathEqual(cwdProject, globalDir) {
					return false
				}
			}
			return true
		}
	}
	return false
}

// trustedEntryProjectPath reports whether a project path taken from a runtime
// entry may be used for file operations on this server. With a projectID, the
// path must identify as that project (and on hosted brokers, lie within a
// managed root). Without one, the path must be a managed external project
// config dir, the global project directory, or a managed/working project
// carrying a valid project identity.
func (s *Server) trustedEntryProjectPath(path, projectID string) bool {
	if projectID != "" {
		if !pathIdentifiesAs(path, projectID) {
			return false
		}
		if s.config.HubEnabled && !s.config.WorkstationMode {
			return s.isManagedProjectPath(path)
		}
		return true
	}
	if _, ok := externalConfigShortID(path); ok {
		return true
	}
	globalDir, err := config.GetGlobalDir()
	if err == nil && projectkeys.ResolvedPathEqual(path, globalDir) {
		return true
	}
	if projectIDAtPath(path) == "" {
		return false
	}
	if s.isManagedProjectPath(path) {
		return true
	}
	if !s.config.HubEnabled || s.config.WorkstationMode {
		if cwdProject, cerr := config.GetResolvedProjectDir(""); cerr == nil && cwdProject != "" {
			return projectkeys.ResolvedPathEqual(scionEntry(path), cwdProject)
		}
	}
	return false
}

// trustedEntryProjectPath reports whether a project path taken from a runtime
// entry may be used for file operations. With a projectID, the path must
// identify as that project (pathIdentifiesAs). Without one, the path must
// be a managed external project config dir, the global project directory, or
// a managed/working project carrying a valid project identity.
func trustedEntryProjectPath(path, projectID string) bool {
	if projectID != "" {
		return pathIdentifiesAs(path, projectID)
	}
	if _, ok := externalConfigShortID(path); ok {
		return true
	}
	globalDir, err := config.GetGlobalDir()
	if err == nil && projectkeys.ResolvedPathEqual(path, globalDir) {
		return true
	}
	if projectIDAtPath(path) == "" {
		return false
	}
	if isManagedProjectPath(path) {
		return true
	}
	if cwdProject, cerr := config.GetResolvedProjectDir(""); cerr == nil && cwdProject != "" {
		return projectkeys.ResolvedPathEqual(scionEntry(path), cwdProject)
	}
	return false
}

// findAgentInHubManagedProjects scans hub-managed project directories
// (~/.scion/projects/<slug>/.scion/) for an agent directory matching the
// given name and returns that project's .scion dir path, or "" if none. A
// project moved from its pre-rename location by
// config.MigrateLegacyGlobalLayout is found here directly, since the
// migration runs at broker boot, before this function is ever reached.
//
// When .scion is a marker file (a hub-managed project with no git remote),
// the returned path is the project's external .scion dir under
// project-configs, where its agent directories live. It is resolved only
// through hubMarkerProjectScionDir, which accepts the dir named by the
// directory's slug and project ID and nothing else; the project ID is the
// requested one, or for an unscoped lookup the marker's own.
//
// When projectID is set, only a project directory whose recorded project
// ID (the project-id file, or the marker file's project-id) equals
// projectID is considered, so a same-named agent in another project is
// never returned (ptone/scion#1819). When projectID is empty, the name must
// be found in exactly one project; more than one is reported as an
// ambiguity error rather than a guess.
//
// Probes both the in-project location (worktree-mode agents) and the external
// per-agent state dir under ~/.scion/project-configs/ (shared-workspace agents,
// whose state lives external to the shared checkout). For a project whose
// .scion is a marker file, the returned dir is the external config dir the
// marker resolves to, where its agents live.
func findAgentInHubManagedProjects(agentName, projectID string) (string, error) {
	globalDir, err := config.GetGlobalDir()
	if err != nil {
		// Fail closed: without the global dir the agent's absence is not
		// known, and a 404 would let the hub treat the delete as done.
		return "", fmt.Errorf("%w: resolve global dir: %v", errDeleteTargetUnknown, err)
	}
	var found []string
	baseDir := filepath.Join(globalDir, "projects")
	entries, err := os.ReadDir(baseDir)
	if err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			wsPath := filepath.Join(baseDir, entry.Name())
			scionDir := filepath.Join(wsPath, ".scion")
			if projectID != "" && projectIDAtPath(scionDir) != projectID {
				continue
			}
			// A local-backend hub-managed project without a .scion directory
			// keeps its agents under its external project-configs dir, keyed
			// by its broker-private record in ~/.scion/broker-workspaces/<slug>.
			if info, statErr := os.Lstat(scionDir); statErr != nil || !info.IsDir() {
				recID, ok := config.BrokerWorkspaceProjectID(wsPath)
				if !ok {
					continue
				}
				if projectID != "" && recID != projectID {
					continue
				}
				resolved := hubBrokerWorkspaceScionDir(globalDir, entry.Name(), recID)
				if resolved == "" {
					continue
				}
				agentDir := filepath.Join(resolved, "agents", agentName)
				if _, err := os.Lstat(agentDir); err == nil && !projectConfigPathContained(globalDir, agentDir) {
					continue
				}
				scionDir = resolved
			}
			// Two marker files can resolve to the same external config
			// dir (the same project under two entries): that is one
			// project, not an ambiguity.
			if slices.Contains(found, scionDir) {
				continue
			}
			if hubManagedProjectHasAgent(scionDir, agentName) {
				found = append(found, scionDir)
			}
		}
	}
	switch len(found) {
	case 0:
		return "", nil
	case 1:
		return found[0], nil
	default:
		return "", fmt.Errorf("agent '%s' found in %d hub-managed projects; specify the project", agentName, len(found))
	}
}

func hubManagedProjectHasAgent(scionDir, agentName string) bool {
	if _, err := os.Stat(filepath.Join(scionDir, "agents", agentName)); err == nil {
		return true
	}
	// Shared-workspace agents have no in-project agentDir — probe the
	// external split-storage path.
	if extDir, err := config.GetGitProjectExternalAgentsDir(scionDir); err == nil && extDir != "" {
		if _, err := os.Stat(filepath.Join(extDir, agentName)); err == nil {
			return true
		}
	}
	return false
}

// isLocalhostEndpoint returns true if the given endpoint URL refers to a
// loopback address (localhost, 127.0.0.1, [::1], etc.). This is used to
// decide whether the ContainerHubEndpoint bridge address should be
// substituted — containers can reach external hosts directly but need a
// bridge address to reach services on the host's loopback interface. It is
// also the rule for whether the broker's own hub connection may send the dev
// token (DevAuthHubOptions); it matches the CLI's rule, hubsync.IsLocalhostEndpoint.
func isLocalhostEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	host := u.Hostname()
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// checkNFSForDispatch is the NFS pre-flight for an agent create. It
// applies only when NFS is configured with nfs.auto_mount on (otherwise
// mounts are managed externally and the broker does not gate on them, see
// checkNFSMountFlagsForDispatch for the one exception) and the project's
// effective settings select the nfs workspace backend (projects on any
// other backend are never affected by NFS state).
//
// It is decided by the dispatch's resolved runtime, which is checked before
// anything is mounted:
//   - Kubernetes or Cloud Run (NFSWarnOnlyRuntime): the platform
//     mounts the export into the agent, and the broker never mounts it. The
//     broker reads the share's last recorded status. Off a shared
//     project-storage Layout it logs a warning if the share is unhealthy and
//     continues. On a shared Layout an unhealthy share refuses the dispatch,
//     except on a verify-only reconciler, where the status is advisory and
//     the share's directory being visible admits it (shareVisible).
//   - Any other (local-container) runtime: the share is checked and, when
//     the broker mounts shares, mounted. If it is not mounted the dispatch
//     is refused, since the workspace would otherwise silently land on
//     local disk under the mount point.
func (s *Server) checkNFSForDispatch(ctx context.Context, name, projectPath, projectSlug, profile string) error {
	r := s.nfsMountReconciler
	if r == nil {
		return nil
	}
	if !r.AutoMount() {
		return s.checkNFSMountFlagsForDispatch(ctx, name, projectPath, projectSlug, profile)
	}
	nfsCfg := s.config.NFSConfig
	if nfsCfg == nil || len(nfsCfg.Shares) == 0 {
		return nil
	}
	projectDir := resolveDispatchProjectDir(projectPath, projectSlug)
	if !dispatchUsesNFSWorkspace(projectDir) {
		return nil
	}
	// The nfs workspace backend places workspaces on the first share only
	// (runtime.NFSWorkspaceBackend), so that is the share a dispatch needs.
	shareID := nfsCfg.Shares[0].ID

	runtimeType := s.resolveManagerForOpts(api.StartOptions{
		Name:        name,
		ProjectPath: projectDir,
		Profile:     profile,
	}).RuntimeType
	if NFSWarnOnlyRuntime(runtimeType) {
		if st, ok := r.ShareStatus(shareID); !ok || !st.Healthy {
			detail := "not checked yet"
			if ok {
				detail = st.Message
			}
			// The broker reads and creates project storage through its
			// own view of the share: on a shared Layout a share that is not
			// visible refuses the dispatch (ptone/scion#5823). For a
			// verify-only reconciler the status above is advisory
			// (shareVisible): a visible share directory admits the
			// dispatch. A hub-managed dispatch then has the project tree's
			// identity checked when its project root is resolved
			// (sharedHubProjectPath). A dispatch that carries a project
			// path (not hub-managed) is admitted on directory visibility
			// alone, with no hub-seeded identity check, as before #4219.
			var visibilityErr error
			if s.config.StorageLayout.Backend.Shared() && r.VerifyOnly() {
				if visibilityErr = shareVisible(ctx, s.config.StorageLayout, r); visibilityErr == nil {
					s.agentLifecycleLog.Warn("NFS share check is advisory on this broker; the share directory is visible, continuing dispatch",
						"agent", name, "runtime", runtimeType, "share", shareID, "detail", detail)
					return nil
				}
			}
			if s.config.StorageLayout.Backend.Shared() {
				// The body names the configuration fields, not the path;
				// the path and both checks' detail go to the log only.
				s.agentLifecycleLog.Error("NFS share not visible on the broker; refusing dispatch",
					"agent", name, "runtime", runtimeType, "share", shareID,
					"host_base", s.config.StorageLayout.HostBase, "detail", detail, "visibility_error", visibilityErr)
				return errors.New(scionrt.ProjectShareUnavailableText(scionrt.ProjectShareMountPathField, true))
			}
			s.agentLifecycleLog.Warn("NFS share not mounted on the broker; continuing dispatch, the runtime mounts the export into the agent",
				"agent", name, "runtime", runtimeType, "share", shareID, "detail", detail)
		}
		return nil
	}
	// ctx (the request context) bounds the wait and any mount command.
	// The reconciler's error names the share, its server and export, and
	// the mount point: it goes to the broker log only, and the refusal
	// (written into the response body) names configuration fields.
	if err := r.EnsureShareMounted(ctx, shareID); err != nil {
		s.agentLifecycleLog.Error("NFS share not mounted on the broker; refusing dispatch",
			"agent", name, "runtime", runtimeType, "share", shareID, "error", err)
		// auto_mount is on here (checked above): the mount failed.
		return errors.New(scionrt.ProjectShareMountFailedText(scionrt.ProjectShareMountPathField))
	}
	// nosuid,nodev confirmed from a fresh mount table read, whatever the
	// reconciler's mode (a verify-only reconciler does not require them).
	// The detail (paths, sources) goes to the broker log only.
	if err := r.CheckShareMountFlags(ctx, shareID); err != nil {
		s.agentLifecycleLog.Error("NFS share nosuid,nodev not confirmed; refusing dispatch",
			"agent", name, "runtime", runtimeType, "share", shareID, "error", err)
		return mountFlagsRefusal(err)
	}
	return nil
}

// pathFreeRefusal is a refusal whose text goes into a response body: Error
// returns only text (it names configuration fields, never a path or an NFS
// source), while Unwrap keeps the detailed cause for errors.Is and the log.
type pathFreeRefusal struct {
	text  string
	cause error
}

func (e *pathFreeRefusal) Error() string { return e.text }
func (e *pathFreeRefusal) Unwrap() error { return e.cause }

// mountFlagsRefusal is the refusal of a dispatch, start or restart whose
// workspace share's nosuid,nodev could not be confirmed (cause is
// CheckShareMountFlags' error, which names paths and sources).
func mountFlagsRefusal(cause error) error {
	return &pathFreeRefusal{text: scionrt.ProjectShareMountFlagsText(scionrt.ProjectShareMountPathField), cause: cause}
}

// checkNFSMountFlagsForStart is the NFS check of a start or restart of an
// existing agent. Starts are otherwise not gated on NFS state, but a start
// on a local-container runtime of a project on the nfs workspace backend
// binds the workspace share into a new container, so the share must show
// nosuid and nodev (CheckShareMountFlags: a fresh mount table read, any
// reconciler mode, auto_mount on or off). Kubernetes and Cloud Run starts
// are not checked: the platform mounts the export.
func (s *Server) checkNFSMountFlagsForStart(ctx context.Context, name, projectPath, runtimeType string) error {
	r := s.nfsMountReconciler
	nfsCfg := s.config.NFSConfig
	if r == nil || nfsCfg == nil || len(nfsCfg.Shares) == 0 || NFSWarnOnlyRuntime(runtimeType) {
		return nil
	}
	if !dispatchUsesNFSWorkspace(resolveDispatchProjectDir(projectPath, "")) {
		return nil
	}
	// The nfs workspace backend places workspaces on the first share only.
	shareID := nfsCfg.Shares[0].ID
	if err := r.CheckShareMountFlags(ctx, shareID); err != nil {
		s.agentLifecycleLog.Error("NFS share nosuid,nodev not confirmed; refusing start",
			"agent", name, "runtime", runtimeType, "share", shareID, "error", err)
		return mountFlagsRefusal(err)
	}
	return nil
}

// checkNFSMountFlagsForDispatch is checkNFSForDispatch with auto_mount off.
// The broker does not gate on externally managed mounts (a share that is
// not mounted, or mounted from another source, does not refuse the
// dispatch), with one exception: a dispatch to a local-container runtime of
// a project on the nfs workspace backend is refused unless
// CheckShareMountFlags confirms nosuid and nodev on the workspace share
// from a fresh mount table read (never from a recorded status). The backend
// and runtime are decided first, so other dispatches never touch NFS
// state. It never mounts.
func (s *Server) checkNFSMountFlagsForDispatch(ctx context.Context, name, projectPath, projectSlug, profile string) error {
	r := s.nfsMountReconciler
	nfsCfg := s.config.NFSConfig
	if r == nil || nfsCfg == nil || len(nfsCfg.Shares) == 0 {
		return nil
	}
	projectDir := resolveDispatchProjectDir(projectPath, projectSlug)
	if !dispatchUsesNFSWorkspace(projectDir) {
		return nil
	}
	runtimeType := s.resolveManagerForOpts(api.StartOptions{
		Name:        name,
		ProjectPath: projectDir,
		Profile:     profile,
	}).RuntimeType
	if NFSWarnOnlyRuntime(runtimeType) {
		return nil
	}
	// The nfs workspace backend places workspaces on the first share only.
	shareID := nfsCfg.Shares[0].ID
	if err := r.CheckShareMountFlags(ctx, shareID); err != nil {
		s.agentLifecycleLog.Error("NFS share nosuid,nodev not confirmed; refusing dispatch",
			"agent", name, "runtime", runtimeType, "share", shareID, "error", err)
		return mountFlagsRefusal(err)
	}
	return nil
}

// resolveDispatchProjectDir mirrors buildStartContext's hub-managed project
// path resolution (a slug with no path resolves under the global projects
// directory) followed by config.GetResolvedProjectDir, the directory the
// agent manager loads effective settings from.
func resolveDispatchProjectDir(projectPath, projectSlug string) string {
	if projectPath == "" && projectSlug != "" {
		if globalDir, err := config.GetGlobalDir(); err == nil {
			projectPath = filepath.Join(globalDir, "projects", projectSlug)
		}
	}
	projectDir, _ := config.GetResolvedProjectDir(projectPath)
	return projectDir
}

// dispatchUsesNFSWorkspace reports whether the effective settings for
// projectDir select the nfs workspace backend, the same condition the agent
// manager uses (pkg/agent run.go). If the settings cannot be loaded it
// returns true: the caller only asks when the broker itself is configured
// for NFS, so that is the likely backend.
func dispatchUsesNFSWorkspace(projectDir string) bool {
	vs, _, err := config.LoadEffectiveSettings(projectDir)
	if err != nil || vs == nil {
		return true
	}
	return vs.Server != nil && vs.Server.EffectiveWorkspaceStorage() != nil &&
		vs.Server.EffectiveWorkspaceStorage().Backend == "nfs"
}

// preResolvedHubEndpoint picks the Hub base URL used to absolutize the
// Hub-relative download URLs the Hub emits for local-storage skills in
// PreResolvedSkills: the broker's own connection endpoint when known (the
// address this broker actually reaches the Hub on), else the endpoint the
// Hub advertised in the request.
func preResolvedHubEndpoint(conn *HubConnection, advertised string) string {
	if conn != nil {
		if endpoint := conn.snapshot().HubEndpoint; endpoint != "" {
			return endpoint
		}
	}
	return advertised
}

// envGatherTemplate returns the template env-gather reads (its declared
// secrets and its auth_selectedType), or nil when there is none.
//
// Rule: env-gather reads the same template start will use. A hydrated hub
// template (hydratedTemplatePath, from hydrateTemplate) is used whenever one
// was supplied, so a hub template is never looked up by slug in the broker's
// local project path. The slug fallback applies only when nothing was
// hydrated: no hub connection, no TemplateID/hash, or hydration returned no
// path. In each of those cases buildStartContext also leaves opts.Template
// as the slug and provisioning resolves it locally. A hydration error fails
// the create before this point.
func envGatherTemplate(ctx context.Context, req CreateAgentRequest, hydratedTemplatePath string) *config.Template {
	if hydratedTemplatePath != "" {
		return &config.Template{Name: filepath.Base(hydratedTemplatePath), Path: hydratedTemplatePath}
	}
	if req.Config == nil || req.Config.Template == "" || req.ProjectPath == "" {
		return nil
	}
	tmpl, err := config.FindTemplateInProjectPath(ctx, req.Config.Template, req.ProjectPath)
	if err != nil {
		return nil
	}
	return tmpl
}
