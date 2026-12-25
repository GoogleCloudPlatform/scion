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

// Package runtimebroker provides the Scion Runtime Broker API server.
package runtimebroker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectkeys"
	scionrt "github.com/GoogleCloudPlatform/scion/pkg/runtime"
	"github.com/google/uuid"
)

// heartbeatAgentKey returns a key that uniquely identifies an agent within the
// broker for deduplication purposes. It combines the agent's slug (name) with
// its project ID so agents that share a slug across different projects are not
// collapsed into one entry. This matches the dedup key used by the agent-list
// handler (see runtimebroker/handlers.go).
func heartbeatAgentKey(a api.AgentInfo) string {
	pid := a.ProjectID
	if pid == "" {
		pid = projectkeys.ProjectIDFromLabels(a.Labels)
	}
	return a.Name + "\x00" + pid
}

const (
	// DefaultHeartbeatInterval is the default interval between heartbeats.
	DefaultHeartbeatInterval = 30 * time.Second
	// MinHeartbeatInterval is the minimum allowed heartbeat interval.
	MinHeartbeatInterval = 5 * time.Second
)

// HeartbeatConfig configures the heartbeat service.
type HeartbeatConfig struct {
	// Interval is the time between heartbeats.
	Interval time.Duration
	// Enabled controls whether heartbeats are sent.
	Enabled bool
}

// DefaultHeartbeatConfig returns the default heartbeat configuration.
func DefaultHeartbeatConfig() HeartbeatConfig {
	return HeartbeatConfig{
		Interval: DefaultHeartbeatInterval,
		Enabled:  true,
	}
}

// HeartbeatService sends periodic heartbeats to the Hub.
type HeartbeatService struct {
	client            hubclient.RuntimeBrokerService
	brokerID          string
	interval          time.Duration
	manager           agent.Manager
	auxiliaryManagers func() []agent.Manager // optional: returns managers for non-default runtimes
	version           string
	projectFilter     func(projectID string) bool // returns true if this project belongs to this hub
	// startsInFlight returns the agent starts running on this broker
	// (Server.startsInFlightSnapshot). Optional: when nil, the heartbeat
	// neither lists starts nor advertises the capability.
	startsInFlight func() []launchKey
	failedStarts   *failedStartTracker
	log            *slog.Logger

	// defaultRuntime is the broker's own default runtime instance, set once
	// by the caller that constructs this service (which already holds it)
	// and kept in sync by SwapRuntime alongside SwapManager. Used only to
	// answer the reported Capabilities.Attach via scionrt.HasAttachSupport —
	// never constructed here.
	defaultRuntime scionrt.Runtime

	// nodeImageRegistry is this broker's SCION_IMAGE_REGISTRY, read once
	// when the service is constructed and reported in every heartbeat's
	// capabilities (StaticCapabilities), so the hub resolves dispatches to
	// this broker with its node env (ptone/scion#3916).
	nodeImageRegistry string

	// listingDeadline bounds how long a heartbeat waits for the agent
	// listing of its runtime targets (default plus auxiliary). A target not
	// listed in time is reported incomplete, so liveness and the other
	// targets' data keep flowing every interval.
	listingDeadline time.Duration

	// workspaceStorage, when set, returns the broker's current workspace
	// storage descriptor, reported on every heartbeat so the hub sees share
	// health changes. Nil omits the field.
	workspaceStorage func() *api.BrokerWorkspaceStorage

	// health, when set, returns the broker's self-reported health
	// (Server.heartbeatHealthReport), sent on every heartbeat so the hub
	// shows a degraded runtime or NFS mount. Nil omits the field.
	health func(ctx context.Context) *api.BrokerHealthReport

	// profileAttach, when set, returns the attach capability of each
	// profile whose attach support the broker currently knows, reported on
	// every heartbeat so the hub's stored per-profile Attach follows
	// runtime changes without a re-registration. Nil omits the field.
	profileAttach func() []hubclient.ProfileAttachState

	// profileSAMappings, when set, returns each Kubernetes profile's GCP
	// service account report, or nil when it cannot be read. The hash of
	// every profile's report is sent on every heartbeat; the full report
	// is sent on the first successful heartbeat, whenever it changes, and
	// when the hub asks for it (BrokerHeartbeatResponse). A hub that does
	// not read hashes (an empty heartbeat response) also gets the unchanged
	// report every saMappingsResendInterval, as before hashes existed.
	profileSAMappings func() []hubclient.ProfileSAMappingsState
	// sentSAMappingsKey is the fingerprint of the last full report the hub
	// accepted, "" before the first or after the hub asked for it, and
	// sentSAMappingsAt when it was accepted. hubReadsSAHashes records
	// whether the last heartbeat response said the hub reads the hashes.
	// All guarded by mu.
	sentSAMappingsKey string
	sentSAMappingsAt  time.Time
	hubReadsSAHashes  bool

	// workloadIdentityTargets, when set, returns the broker's Kubernetes
	// runtime targets that have a Workload Identity pool or opt-in KSA
	// creation, or nil when they cannot be read (ptone/scion#3329 phase 5).
	// Sent on every legacy and flat heartbeat with Capabilities.WITargetsV1.
	workloadIdentityTargets func() []hubclient.WorkloadIdentityTarget

	// defaultProfile, when set, returns the broker's default (active)
	// profile name, reported on every heartbeat. A nil func, or a nil
	// result (unknown), omits the field.
	defaultProfile func() *string

	// flat, when set, makes this the heartbeat of a flat Runtime Broker
	// instance (.design/flat-runtime-brokers-contract.md): it is sent under
	// the instance's own Runtime Broker ID (brokerID), lists only the
	// instance's single runtime target (the default manager), and carries
	// no profile-scoped data: no DefaultProfile, ProfileAttach or
	// ProfileSAMappings, and no per-agent profile.
	flat               bool
	supportedWorkloads []string
	enabledWorkloads   []string

	// presentation is a flat instance's FC4-a presentation
	// (config.PresentInstance(...).API()), computed once: the instance entry
	// is fixed for the process life. Every flat heartbeat carries it in
	// full, with presentationTargetID (the instance's runtime target ID),
	// presentationEpoch (the instance server's start time, Unix
	// nanoseconds) and the next value of nextPresentationSeq (the server's
	// process-wide counter), so the Hub stores it only when this process's
	// fence advances. Nil (legacy) omits all four.
	presentation         *api.RuntimeTargetPresentation
	presentationTargetID string
	presentationEpoch    int64
	nextPresentationSeq  func() int64

	mu          sync.Mutex
	listFailing map[string]bool // target key -> last listing failed (guarded by mu)
	// listings holds the listing in progress for each target key (guarded
	// by mu). A heartbeat joins a listing that is still within its
	// deadline instead of starting another, and starts no new listing for
	// a target whose listing has run past its deadline, so a hung runtime
	// cannot pile up goroutines.
	listings map[string]*targetListing
	// joinedListing, if set, is called with each target key for which a
	// heartbeat joined a listing already in progress. Tests use it.
	joinedListing func(key string)
	stopCh        chan struct{}
	doneCh        chan struct{}
}

// targetListing is one runtime target's agent listing, shared by every
// heartbeat that waits for it. Its agents slice is shared by those
// heartbeats, so readers must not modify it or append to it. The listing
// runs under the context of the heartbeat that started it: if that context
// is cancelled, every heartbeat waiting on the listing reports the target
// incomplete.
type targetListing struct {
	done     chan struct{} // closed when agents and err are set
	deadline time.Time
	agents   []api.AgentInfo
	err      error
}

// errListingPending marks a target whose listing did not finish before
// the heartbeat's deadline.
var errListingPending = errors.New("agent listing did not finish before the heartbeat deadline")

// SwapManager replaces the agent manager used by the heartbeat service.
// This is called when the broker's container runtime changes (e.g. via
// Server.SwapRuntime during onboarding) so the heartbeat picks up the
// new runtime without being restarted.
func (s *HeartbeatService) SwapManager(m agent.Manager) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.manager = m
}

// SetDefaultRuntime records the broker's default runtime instance for the
// Capabilities.Attach field reported on every heartbeat.
func (s *HeartbeatService) SetDefaultRuntime(rt scionrt.Runtime) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.defaultRuntime = rt
}

// NewHeartbeatService creates a new heartbeat service.
// The client must be an authenticated hubclient.RuntimeBrokerService.
// The manager is used to gather agent status information.
// The projectFilter, if non-nil, restricts which projects are included in heartbeats.
func NewHeartbeatService(client hubclient.RuntimeBrokerService, brokerID string, interval time.Duration, manager agent.Manager, projectFilter func(string) bool, log *slog.Logger) *HeartbeatService {
	if interval < MinHeartbeatInterval {
		interval = MinHeartbeatInterval
	}

	return &HeartbeatService{
		client:          client,
		brokerID:        brokerID,
		interval:        interval,
		listingDeadline: defaultListingDeadline(interval),
		manager:         manager,
		projectFilter:   projectFilter,
		log:             log,
		// Read once at construction (broker start).
		nodeImageRegistry: config.ImageRegistryFromEnv(),
	}
}

// listingDeadlineFloor is the listing deadline a heartbeat interval gets
// when half the interval would be shorter, as long as it stays below three
// quarters of the interval. It matches the Docker runtime's own bound on a
// listing (dockerListGroupTimeout), so a short interval does not discard
// Docker listings that would have succeeded.
const listingDeadlineFloor = 10 * time.Second

// defaultListingDeadline returns the listing deadline for a heartbeat
// interval: half the interval, raised towards listingDeadlineFloor for
// short intervals but never past three quarters of the interval, so the
// heartbeat is still sent within its interval. At the default 30s interval
// this is 15s; at the 5s minimum it is 3.75s, below the Docker listing
// bound, and such a slow listing is then reported incomplete.
func defaultListingDeadline(interval time.Duration) time.Duration {
	deadline := interval / 2
	if floor := min(listingDeadlineFloor, interval*3/4); deadline < floor {
		deadline = floor
	}
	return deadline
}

// SetVersion sets the broker version reported in heartbeats.
func (s *HeartbeatService) SetVersion(version string) {
	s.mu.Lock()
	s.version = version
	s.mu.Unlock()
}

// Start begins sending heartbeats in the background.
// It blocks until Stop is called or the context is cancelled.
// If already started, this is a no-op.
func (s *HeartbeatService) Start(ctx context.Context) {
	s.mu.Lock()
	if s.stopCh != nil {
		s.mu.Unlock()
		return // Already running
	}
	s.stopCh = make(chan struct{})
	s.doneCh = make(chan struct{})
	s.mu.Unlock()

	go s.run(ctx)
}

// Stop signals the heartbeat service to stop and waits for it to finish.
func (s *HeartbeatService) Stop() {
	s.mu.Lock()
	if s.stopCh == nil {
		s.mu.Unlock()
		return // Not running
	}
	close(s.stopCh)
	doneCh := s.doneCh
	s.mu.Unlock()

	// Wait for the run goroutine to finish
	<-doneCh

	s.mu.Lock()
	s.stopCh = nil
	s.doneCh = nil
	s.mu.Unlock()
}

// IsRunning returns true if the heartbeat service is currently running.
func (s *HeartbeatService) IsRunning() bool {
	s.mu.Lock()
	stopCh := s.stopCh
	doneCh := s.doneCh
	s.mu.Unlock()
	if stopCh == nil {
		return false
	}
	if doneCh != nil {
		select {
		case <-doneCh:
			return false
		default:
		}
	}
	return true
}

// run is the main heartbeat loop.
func (s *HeartbeatService) run(ctx context.Context) {
	defer close(s.doneCh)

	// Cancel in-flight work (the agent listing and the heartbeat request)
	// as soon as Stop is called, so Stop never waits on a slow runtime.
	s.mu.Lock()
	stopCh := s.stopCh
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	// Send initial heartbeat immediately
	if err := s.sendHeartbeat(ctx); err != nil {
		if apiclient.IsBrokerDeregisteredError(err) {
			s.log.Error("Broker is deregistered on the Hub; stopping heartbeats. Re-register the broker to reconnect.",
				"broker_id", s.brokerID, "error", err)
			return
		}
		s.log.Error("Initial heartbeat failed", "error", err)
	} else {
		s.log.Info("Initial heartbeat sent to Hub")
	}

	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if err := s.sendHeartbeat(ctx); err != nil {
				if apiclient.IsBrokerDeregisteredError(err) {
					s.log.Error("Broker is deregistered on the Hub; stopping heartbeats. Re-register the broker to reconnect.",
						"broker_id", s.brokerID, "error", err)
					return
				}
				s.log.Error("Failed to send heartbeat", "error", err)
			}
		case <-stopCh:
			s.log.Info("Heartbeat service stopping")
			return
		case <-ctx.Done():
			s.log.Info("Heartbeat service context cancelled")
			return
		}
	}
}

// sendHeartbeat sends a single heartbeat to the Hub.
func (s *HeartbeatService) sendHeartbeat(ctx context.Context) error {
	heartbeat := s.buildHeartbeat(ctx)
	saKey := s.addProfileSAMappings(heartbeat)
	resp, err := s.client.Heartbeat(ctx, s.brokerID, heartbeat)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if saKey != "" {
		s.sentSAMappingsKey = saKey
		s.sentSAMappingsAt = time.Now()
	}
	s.hubReadsSAHashes = resp != nil && resp.ProfileSAMappingsHashes
	if resp != nil && resp.ProfileSAMappingsRequested {
		// The hub's stored report does not match: send it in full next time.
		s.sentSAMappingsKey = ""
	}
	return nil
}

// saMappingsResendInterval is how often an unchanged profile SA report is
// re-sent to a hub that does not read the report hashes.
const saMappingsResendInterval = 10 * time.Minute

// profileSAMappingsHash returns the hash of one profile's report: the hex
// SHA-256 of its JSON encoding. The broker builds the report in a fixed
// order (entries and ambiguous GSAs sorted), so equal reports hash equally.
func profileSAMappingsHash(state hubclient.ProfileSAMappingsState) string {
	b, err := json.Marshal(state)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// addProfileSAMappings sets heartbeat.ProfileSAMappingsHashes on every
// heartbeat, and heartbeat.ProfileSAMappings when the report differs from
// the last one the hub accepted (always on the first heartbeat, and after
// the hub asked for it). For a hub that does not read the hashes, an
// unchanged report is also re-sent once saMappingsResendInterval has
// passed. It returns the report's fingerprint when the full report was
// added, else "".
func (s *HeartbeatService) addProfileSAMappings(heartbeat *hubclient.BrokerHeartbeat) string {
	if s.flat || s.profileSAMappings == nil {
		return ""
	}
	mappings := s.profileSAMappings()
	if mappings == nil {
		return ""
	}
	hashes := make([]hubclient.ProfileSAMappingsHash, 0, len(mappings))
	var key strings.Builder
	for _, m := range mappings {
		h := profileSAMappingsHash(m)
		if h == "" {
			return ""
		}
		hashes = append(hashes, hubclient.ProfileSAMappingsHash{Name: m.Name, Hash: h})
		key.WriteString(m.Name)
		key.WriteByte('=')
		key.WriteString(h)
		key.WriteByte(';')
	}
	if len(hashes) > 0 {
		heartbeat.ProfileSAMappingsHashes = hashes
	}
	k := key.String()
	if k == "" {
		// No Kubernetes profiles. The empty report and hashes are dropped
		// from the wire (omitempty), so nothing reaches the hub and its
		// stored reports are left as they are (a known limit, as in phase
		// 2). The non-empty key only keeps the state machine uniform.
		k = "-"
	}
	s.mu.Lock()
	skip := k == s.sentSAMappingsKey && (s.hubReadsSAHashes || time.Since(s.sentSAMappingsAt) < saMappingsResendInterval)
	s.mu.Unlock()
	if skip {
		return ""
	}
	heartbeat.ProfileSAMappings = mappings
	return k
}

// buildHeartbeat constructs the heartbeat payload from current state.
func (s *HeartbeatService) buildHeartbeat(ctx context.Context) *hubclient.BrokerHeartbeat {
	status := "online"

	s.mu.Lock()
	defaultRuntime := s.defaultRuntime
	brokerVersion := s.version
	s.mu.Unlock()

	heartbeat := &hubclient.BrokerHeartbeat{
		Status: status,
		// The build token refreshes the stored broker version on the Hub
		// (ptone/scion#5972).
		Version: brokerVersion,
		HostOS:  runtime.GOOS,
		// Design §3.4 Amendment A2.2(b): report capabilities on every heartbeat so the hub's
		// `scion reincarnate` gate is never stuck on a stale join-time
		// snapshot for an already-registered broker. The same static set is
		// sent at registration (StaticCapabilities), plus TemplateTiers below.
		Capabilities: heartbeatCapabilitiesWithWorkloads(defaultRuntime, s.nodeImageRegistry, s.supportedWorkloads, s.enabledWorkloads),
	}
	if s.workspaceStorage != nil {
		heartbeat.WorkspaceStorage = s.workspaceStorage()
	}
	if s.health != nil {
		heartbeat.Health = s.health(ctx)
	}
	if s.profileAttach != nil && !s.flat {
		heartbeat.ProfileAttach = s.profileAttach()
	}
	if s.flat && s.presentation != nil && s.nextPresentationSeq != nil {
		heartbeat.RuntimeTargetPresentation = s.presentation
		heartbeat.PresentationTargetID = s.presentationTargetID
		heartbeat.PresentationEpoch = s.presentationEpoch
		heartbeat.PresentationSeq = s.nextPresentationSeq()
	}
	if s.workloadIdentityTargets != nil {
		// A nil list (settings unreadable) is sent as null and keeps the
		// hub's stored targets; the capability tells the hub that an empty
		// list means "no pool configured".
		heartbeat.WorkloadIdentityTargets = s.workloadIdentityTargets()
		heartbeat.Capabilities.WITargetsV1 = true
	}

	// Starts in flight are read BEFORE the agents are listed: a start that
	// finishes between the two reads is then either still listed here or
	// its container is in the agent list, so the hub never sees neither.
	var startsBefore []launchKey
	if s.startsInFlight != nil {
		heartbeat.Capabilities.StartsInFlight = true
		startsBefore = s.startsInFlight()
		for _, k := range startsBefore {
			if s.projectFilter != nil && !s.projectFilter(k.ProjectID) {
				continue
			}
			heartbeat.StartsInFlight = append(heartbeat.StartsInFlight, hubclient.StartInFlight{ProjectID: k.ProjectID, Slug: k.Slug})
		}
	}

	// Gather per-project agent counts. gatherProjectAgents snapshots the
	// current manager under its own lock and handles nil, so no separate
	// nil check is needed here. It returns within listingDeadline; a target
	// not listed by then is reported incomplete, so the Hub keeps the
	// broker online and draws no conclusion about that target's agents.
	projectAgents, inventory := s.gatherProjectAgents(ctx, startsBefore)
	if len(projectAgents) > 0 {
		heartbeat.Projects = projectAgents
	}
	heartbeat.Inventory = inventory

	return heartbeat
}

// listTarget is one runtime target a heartbeat lists.
type listTarget struct {
	key         string // listing and log key; unique within one heartbeat
	id          string // inventory target ID ("" when unidentified)
	runtimeName string
	mgr         agent.Manager
}

// listTargets lists every target concurrently and waits until all have
// finished, deadline passes, or ctx is done. It returns, per target, the
// agents and the listing error; a target not listed in time gets
// errListingPending.
//
// A target whose listing (started by this or an earlier heartbeat) is still
// within its own deadline is joined rather than listed again. A target
// whose listing has run past its deadline and not returned is reported
// pending without starting another. A listing that returns after its own
// deadline counts as failed, so its result is never reported.
func (s *HeartbeatService) listTargets(ctx context.Context, targets []listTarget, deadline time.Time) ([][]api.AgentInfo, []error) {
	now := time.Now()
	listings := make([]*targetListing, len(targets))
	var joined []string
	s.mu.Lock()
	onJoin := s.joinedListing
	if s.listings == nil {
		s.listings = make(map[string]*targetListing)
	}
	for i, t := range targets {
		if l, ok := s.listings[t.key]; ok {
			if now.Before(l.deadline) {
				listings[i] = l
				if onJoin != nil {
					joined = append(joined, t.key)
				}
			}
			continue
		}
		l := &targetListing{done: make(chan struct{}), deadline: deadline}
		s.listings[t.key] = l
		listings[i] = l
		go s.runListing(ctx, t.key, t.mgr, l)
	}
	s.mu.Unlock()
	for _, key := range joined {
		onJoin(key)
	}

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	expired := false
	agents := make([][]api.AgentInfo, len(targets))
	errs := make([]error, len(targets))
	for i, l := range listings {
		if l == nil {
			errs[i] = errListingPending
			continue
		}
		if !expired {
			select {
			case <-l.done:
			case <-timer.C:
				expired = true
			case <-ctx.Done():
				expired = true
			}
		}
		select {
		case <-l.done:
			agents[i], errs[i] = l.agents, l.err
		default:
			errs[i] = errListingPending
		}
	}
	return agents, errs
}

// runListing lists one target for l, bounded by l.deadline, then publishes
// the result and removes l from the listings in progress.
func (s *HeartbeatService) runListing(ctx context.Context, key string, mgr agent.Manager, l *targetListing) {
	listCtx, cancel := context.WithDeadline(ctx, l.deadline)
	// The heartbeat is the one caller that also gets entries for
	// Kubernetes agent pods removed by a preemption or eviction before any
	// listing saw them terminal, so the hub can record that reason.
	agents, err := mgr.List(agent.WithHeartbeatList(scionrt.WithVanishedPodReports(listCtx)), nil)
	if err == nil {
		// Returned only after its deadline passed (or ctx ended): too old
		// to report. Check the clock too: listCtx's own timer may not have
		// fired yet when List returns just after the deadline.
		if err = listCtx.Err(); err == nil && !time.Now().Before(l.deadline) {
			err = context.DeadlineExceeded
		}
		if err != nil {
			agents = nil
		}
	}
	cancel()
	l.agents, l.err = agents, err
	s.mu.Lock()
	if s.listings[key] == l {
		delete(s.listings, key)
	}
	s.mu.Unlock()
	close(l.done)
}

// runtimeNamer is implemented by agent managers that can name the runtime
// they list (agent.AgentManager does).
type runtimeNamer interface {
	RuntimeName() string
}

// runtimeTargetNamer lets a manager other than agent.AgentManager (tests)
// supply its inventory target ID directly.
type runtimeTargetNamer interface {
	runtimeTargetID() string
}

// heartbeatTargetOf returns the inventory target ID and runtime name for a
// manager, or empty strings when the manager cannot be identified. The ID is
// the same identity the broker keys its auxiliary runtimes by
// (auxiliaryRuntimeIdentity), so a Kubernetes target includes its cluster
// context and namespace.
func heartbeatTargetOf(m agent.Manager) (id, runtimeName string) {
	if am, ok := m.(*agent.AgentManager); ok {
		if am.Runtime == nil {
			return "", ""
		}
		return auxiliaryRuntimeIdentity(am.Runtime), am.Runtime.Name()
	}
	if n, ok := m.(runtimeNamer); ok {
		runtimeName = n.RuntimeName()
	}
	if t, ok := m.(runtimeTargetNamer); ok && t.runtimeTargetID() != "" {
		return t.runtimeTargetID(), runtimeName
	}
	return runtimeName, runtimeName
}

// noteListResult records whether listing a target failed and logs the
// failure at Warn only when the target's state changes (first failure, or
// failure after success); repeated failures are logged at Debug, and a
// recovery is logged once at Info.
func (s *HeartbeatService) noteListResult(key string, err error) {
	s.mu.Lock()
	if s.listFailing == nil {
		s.listFailing = make(map[string]bool)
	}
	wasFailing := s.listFailing[key]
	s.listFailing[key] = err != nil
	s.mu.Unlock()

	switch {
	case err != nil && !wasFailing:
		s.log.Warn("Runtime target agent listing failed for heartbeat; target reported incomplete",
			"target", key, "error", err)
	case err != nil:
		s.log.Debug("Runtime target agent listing still failing for heartbeat",
			"target", key, "error", err)
	case wasFailing:
		s.log.Info("Runtime target agent listing recovered for heartbeat", "target", key)
	}
}

// gatherProjectAgents collects agent information grouped by project, and
// reports per runtime target whether that information is the target's
// complete inventory. A target is complete only when its listing succeeded
// and it can be identified; a failed listing (for example one forbidden by
// the cluster) marks only that target incomplete. Each reported agent
// carries the ID of the target whose listing reported it.
//
// startsBefore are the starts in flight read before the listing; see
// dropVanishedPodReportsForStarts.
func (s *HeartbeatService) gatherProjectAgents(ctx context.Context, startsBefore []launchKey) ([]hubclient.ProjectHeartbeat, *hubclient.BrokerInventory) {
	// Snapshot the current manager under the lock so that a concurrent
	// SwapManager call (triggered by Server.SwapRuntime) is picked up
	// on the next heartbeat tick rather than racing with this one.
	s.mu.Lock()
	mgr := s.manager
	s.mu.Unlock()

	inventory := &hubclient.BrokerInventory{}
	if mgr == nil {
		return nil, inventory
	}

	targetIndex := make(map[string]int)
	addTarget := func(id, runtimeName string, complete bool) {
		if id == "" {
			return
		}
		if i, ok := targetIndex[id]; ok {
			// The same target listed twice is complete only if both
			// listings succeeded.
			inventory.Targets[i].Complete = inventory.Targets[i].Complete && complete
			return
		}
		targetIndex[id] = len(inventory.Targets)
		inventory.Targets = append(inventory.Targets, hubclient.InventoryTarget{ID: id, Runtime: runtimeName, Complete: complete})
	}

	// agentTargets maps heartbeatAgentKey to the target that reported it.
	agentTargets := make(map[string]string)

	// Collect the targets: the default runtime first, then the auxiliary
	// runtimes (e.g. Kubernetes). Unidentified managers get a positional
	// key; a key seen twice in one heartbeat gets its position appended so
	// the two listings stay separate.
	var targets []listTarget
	seenKeys := make(map[string]bool)
	addListTarget := func(m agent.Manager, fallbackKey string) {
		id, runtimeName := heartbeatTargetOf(m)
		key := id
		if key == "" {
			key = fallbackKey
		}
		if seenKeys[key] {
			key = fmt.Sprintf("%s#%d", key, len(targets))
		}
		seenKeys[key] = true
		targets = append(targets, listTarget{key: key, id: id, runtimeName: runtimeName, mgr: m})
	}
	addListTarget(mgr, "default")
	// A flat instance serves exactly one runtime target: its own manager.
	if s.auxiliaryManagers != nil && !s.flat {
		for i, auxMgr := range s.auxiliaryManagers() {
			addListTarget(auxMgr, fmt.Sprintf("auxiliary-%d", i))
		}
	}

	s.mu.Lock()
	listingDeadline := s.listingDeadline
	s.mu.Unlock()
	if listingDeadline <= 0 {
		listingDeadline = defaultListingDeadline(s.interval)
	}
	listed, listErrs := s.listTargets(ctx, targets, time.Now().Add(listingDeadline))
	for i, t := range targets {
		s.noteListResult(t.key, listErrs[i])
		addTarget(t.id, t.runtimeName, listErrs[i] == nil)
	}

	// The default runtime's agents. If its listing failed (e.g. its runtime
	// binary is missing or it was too slow), continue — auxiliary runtimes
	// may still work.
	// Listing results may be shared with concurrent heartbeats and are
	// read-only: copy before appending the auxiliary agents.
	var agents []api.AgentInfo
	if listErrs[0] == nil {
		agents = slices.Clone(listed[0])
	}
	for _, ag := range agents {
		agentTargets[heartbeatAgentKey(ag)] = targets[0].id
	}

	// Also include agents from auxiliary runtimes.
	// Dedup by name+projectID (not name alone) to prevent collision across
	// projects while still deduplicating the same agent found on multiple
	// runtimes. Keying by name alone would drop an auxiliary-runtime agent
	// whenever a different project has a default-runtime agent with the same
	// slug — that agent would then never be reported in heartbeats and its
	// status on the Hub would go stale (e.g. stuck at "starting"). This
	// mirrors the dedup key used by the agent-list handler.
	//
	// An entry dropped by this dedup is still reported, with its target and
	// run label, as one of the reported agent's OtherEntries, so the Hub
	// sees every entry's run (ptone/scion#3661).
	seen := make(map[string]bool)
	for _, ag := range agents {
		seen[heartbeatAgentKey(ag)] = true
	}
	otherEntries := make(map[string][]hubclient.AgentRuntimeEntry)
	for i := 1; i < len(targets); i++ {
		if listErrs[i] != nil {
			continue
		}
		for _, ag := range listed[i] {
			k := heartbeatAgentKey(ag)
			if !seen[k] {
				seen[k] = true
				agents = append(agents, ag)
				agentTargets[k] = targets[i].id
			} else {
				otherEntries[k] = append(otherEntries[k], hubclient.AgentRuntimeEntry{RuntimeTarget: targets[i].id, RunID: ag.RunID})
			}
		}
	}
	// The report covers every entry's label only when every target was
	// listed and can be identified: a failed or unidentified listing may
	// hold entries the report does not show.
	inventory.RunLabels = true
	for i, t := range targets {
		if t.id == "" || listErrs[i] != nil {
			inventory.RunLabels = false
		}
	}

	agents = s.dropVanishedPodReportsForStarts(agents, startsBefore)

	// A project filter (multi-hub mode) drops projects whose ownership is
	// inferred from local settings, so the reported list is not a reliable
	// complete inventory of any target for any one hub: claim nothing.
	if s.projectFilter != nil {
		inventory.Targets = nil
	}

	// Group agents by project
	projectMap := make(map[string][]hubclient.AgentHeartbeat)
	for _, ag := range agents {
		projectID := ag.ProjectID
		if projectID == "" {
			projectID = ag.Project
		}
		if projectID == "" {
			projectID = "default"
		}

		failedStart := s.failedStarts.confirmed(ag.ProjectID, heartbeatAgentID(ag), ag.RunID) &&
			ag.Phase != string(state.PhaseRunning) && !strings.EqualFold(ag.ContainerStatus, "running") &&
			!strings.HasPrefix(strings.ToLower(ag.ContainerStatus), "up")
		if failedStart {
			ag.Phase = string(state.PhaseError)
			ag.Activity = ""
		}

		// Compute legacy Status using DisplayStatus logic:
		// if running with an activity, show the activity; otherwise show the phase.
		as := state.AgentState{Phase: state.Phase(ag.Phase), Activity: state.Activity(ag.Activity)}
		agentHB := hubclient.AgentHeartbeat{
			Slug:            ag.Name, // Use Name as the slug identifier
			Status:          as.DisplayStatus(),
			Phase:           ag.Phase,
			Activity:        ag.Activity,
			InitRunID:       ag.InitRunID,
			ContainerStatus: ag.ContainerStatus,
			HarnessAuth:     ag.HarnessAuth,
			Profile:         heartbeatAgentProfile(ag, s.flat),
			ExitCode:        ag.ExitCode,
			ExitReason:      ag.ExitReason,
			StartFailed:     failedStart,
			RuntimeTarget:   agentTargets[heartbeatAgentKey(ag)],
			RunID:           ag.RunID,
			AgentID:         heartbeatAgentID(ag),
			// The resolved agent config, for a create the Hub kept after
			// an unknown dispatch outcome (ptone/scion#4987).
			Template:            ag.Template,
			HarnessConfig:       ag.HarnessConfig,
			HarnessConfigSource: ag.HarnessConfigSource,
			Image:               ag.Image,
			Runtime:             ag.Runtime,
		}
		// The other entries go with the first reported entry of the key.
		if more := otherEntries[heartbeatAgentKey(ag)]; len(more) > 0 {
			agentHB.OtherEntries = more
			delete(otherEntries, heartbeatAgentKey(ag))
		}
		if ag.Detail != nil && ag.Detail.Message != "" && heartbeatShouldIncludeDetailMessage(ag) {
			agentHB.Message = ag.Detail.Message
		}
		projectMap[projectID] = append(projectMap[projectID], agentHB)
	}

	// Convert to slice, applying project filter
	var projects []hubclient.ProjectHeartbeat
	for projectID, agentList := range projectMap {
		if s.projectFilter != nil && !s.projectFilter(projectID) {
			continue
		}
		projects = append(projects, hubclient.ProjectHeartbeat{
			ProjectID:  projectID,
			AgentCount: len(agentList),
			Agents:     agentList,
		})
	}

	return projects, inventory
}

// heartbeatShouldIncludeDetailMessage reports whether ag's local
// detail.message should be relayed on a runtime broker heartbeat.
// Terminal/unknown phases, failure activities, and AUTH_LOST notices rely on
// the heartbeat relay; healthy running states omit detail.message so a stale
// refusal or error left in agent-info.json by an older sciontool is not
// re-injected into the Hub (ptone/scion#11061).
func heartbeatShouldIncludeDetailMessage(ag api.AgentInfo) bool {
	if ag.Detail == nil || ag.Detail.Message == "" {
		return false
	}
	if strings.HasPrefix(ag.Detail.Message, "AUTH_LOST:") {
		return true
	}
	switch state.Phase(ag.Phase) {
	case state.PhaseError, state.PhaseStopped, "":
		return true
	}
	switch state.Activity(ag.Activity) {
	case state.ActivityHarnessError,
		state.ActivityQuotaExhausted,
		state.ActivityDegenerateOutput,
		state.ActivityLimitsExceeded,
		state.ActivityCrashed:
		return true
	}
	return false
}

// heartbeatAgentID returns the Hub agent ID of a listed entry: the ID the
// runtime reports, else its agent_id label, else "", in canonical UUID form. A value that is not a
// UUID (a legacy container labels its name) is not an ID and gives "".
func heartbeatAgentID(ag api.AgentInfo) string {
	id := ag.ID
	if id == "" {
		id = ag.Labels[api.LabelAgentID]
	}
	u, err := uuid.Parse(id)
	if err != nil {
		return ""
	}
	return u.String() // canonical form
}

// dropVanishedPodReportsForStarts removes the entries a Kubernetes runtime
// reports for agent pods already removed by a preemption or eviction
// (scionrt.IsVanishedPodReport) when a start for that agent is in flight,
// read before the listing (startsBefore) or after it. The start is creating
// a new generation of the agent; reporting the previous pod's terminal state
// would move the new generation to stopped or error. The hub already knows
// the start is in flight from the heartbeat's StartsInFlight.
func (s *HeartbeatService) dropVanishedPodReportsForStarts(agents []api.AgentInfo, startsBefore []launchKey) []api.AgentInfo {
	hasReport := false
	for _, ag := range agents {
		if scionrt.IsVanishedPodReport(ag) {
			hasReport = true
			break
		}
	}
	if !hasReport {
		return agents
	}
	starting := make(map[launchKey]bool, len(startsBefore))
	for _, k := range startsBefore {
		starting[k] = true
	}
	if s.startsInFlight != nil {
		for _, k := range s.startsInFlight() {
			starting[k] = true
		}
	}
	if len(starting) == 0 {
		return agents
	}
	kept := agents[:0:0]
	for _, ag := range agents {
		if scionrt.IsVanishedPodReport(ag) && starting[launchKey{ProjectID: ag.ProjectID, Slug: ag.Name}] {
			s.log.Debug("Dropping a vanished-pod report for an agent with a start in flight",
				"agent", ag.Name, "project_id", ag.ProjectID)
			continue
		}
		kept = append(kept, ag)
	}
	return kept
}

// heartbeatAgentProfile is the profile reported for an agent: none for a
// flat instance, which never resolves profiles.
func heartbeatAgentProfile(ag api.AgentInfo, flat bool) string {
	if flat {
		return ""
	}
	return ag.Profile
}

// ForceHeartbeat sends an immediate heartbeat, bypassing the interval.
// This can be used when significant state changes occur.
func (s *HeartbeatService) ForceHeartbeat(ctx context.Context) error {
	return s.sendHeartbeat(ctx)
}

// heartbeatCapabilities is the capability set a heartbeat reports: the
// static set (StaticCapabilities, also sent at registration) plus
// TemplateTiers, which only the heartbeat and the info endpoint report.
func heartbeatCapabilities(rt scionrt.Runtime, nodeImageRegistry string) *hubclient.BrokerCapabilities {
	c := StaticCapabilities(rt, nodeImageRegistry)
	// This broker applies hub telemetry defaults and policy as separate
	// tiers (ptone/scion#4218).
	c.TemplateTiers = true
	return c
}

func heartbeatCapabilitiesWithWorkloads(rt scionrt.Runtime, nodeImageRegistry string, supported, enabled []string) *hubclient.BrokerCapabilities {
	c := heartbeatCapabilities(rt, nodeImageRegistry)
	if supported != nil {
		c.SupportedWorkloads = slices.Clone(supported)
	}
	if enabled != nil {
		c.EnabledWorkloads = slices.Clone(enabled)
	}
	return c
}
