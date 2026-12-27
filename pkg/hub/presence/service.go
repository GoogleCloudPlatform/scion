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

package presence

import (
	"context"
	"errors"
	"regexp"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	trigpresence "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/userpresence"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	// ActiveLeaseTTL is the server TTL for an active lease (2.5x 60s heartbeat).
	ActiveLeaseTTL = 150 * time.Second
	// AwayLeaseTTL is the server TTL for an away lease (2.5x 120s heartbeat).
	AwayLeaseTTL = 300 * time.Second
	// MaxLeasesPerUser caps concurrent client leases per user (SEC-6).
	MaxLeasesPerUser = 16
	// SweepInterval is the background expiry sweep period.
	SweepInterval = 30 * time.Second
	// SweepBatchSize caps leases expired per sweep tick.
	SweepBatchSize = 500
	// OnlineEdgeCooldown is the minimum cooldown between consecutive
	// user_presence.online trigger edges (POL-6).
	OnlineEdgeCooldown = 2 * time.Minute
)

var (
	// ErrInvalidClientID indicates a malformed clientId token.
	ErrInvalidClientID = errors.New("invalid clientId")
	// ErrInvalidState indicates a state other than "active" or "away".
	ErrInvalidState = errors.New("invalid presence state")
	// ErrUserNotActive indicates the target user is not in active status.
	ErrUserNotActive = errors.New("user is not active")
	// ErrStoreUnavailable indicates the presence store is not configured.
	ErrStoreUnavailable = errors.New("presence store unavailable")

	clientIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// ValidClientID reports whether id is a valid opaque presence client token.
func ValidClientID(id string) bool {
	return clientIDRe.MatchString(id)
}

// UpsertResult is returned by Service.UpsertLease.
type UpsertResult struct {
	State    string `json:"state"`
	Disabled bool   `json:"-"`
}

// Service coordinates Scion-wide user presence leases, state transitions,
// project-scoped SSE fan-out, and advisory-locked expiry sweeps.
type Service struct {
	deps Deps

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
	started  bool
	mu       sync.Mutex
}

var _ Reader = (*Service)(nil)

// NewService creates a PresenceService wired to deps.
func NewService(deps Deps) *Service {
	return &Service{
		deps:   deps,
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
}

func (s *Service) now() time.Time {
	if s.deps != nil {
		if t := s.deps.Now(); !t.IsZero() {
			return t.UTC()
		}
	}
	return time.Now().UTC()
}

// StartSweep launches the periodic 30s lease-expiry sweep goroutine.
func (s *Service) StartSweep(ctx context.Context) {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()

	go func() {
		defer close(s.doneCh)
		ticker := time.NewTicker(SweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			case <-ticker.C:
				_ = s.SweepOnce(ctx)
			}
		}
	}()
}

// Stop stops the background sweep goroutine if started. Safe to call multiple
// times.
func (s *Service) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if started {
		<-s.doneCh
	}
}

// UpsertLease validates user status and opt-out visibility, atomically upserts
// (userID, clientID), enforces the 16-lease cap, and fans out any coarse state
// transition to the user's active projects. It never updates users.last_seen
// (SEC-2, POL-5) and never logs clientID or heartbeat timelines (SEC-8).
func (s *Service) UpsertLease(ctx context.Context, userID, clientID string, state State, sessionGen int64) (UpsertResult, error) {
	if !ValidClientID(clientID) {
		return UpsertResult{}, ErrInvalidClientID
	}
	if state != store.PresenceStateActive && state != store.PresenceStateAway {
		return UpsertResult{}, ErrInvalidState
	}
	ps := s.deps.PresenceStore()
	st := s.deps.Store()
	if ps == nil || st == nil {
		return UpsertResult{}, ErrStoreUnavailable
	}

	u, err := st.GetUser(ctx, userID)
	if err != nil {
		return UpsertResult{}, err
	}
	if u.Status != store.UserStatusActive {
		return UpsertResult{}, ErrUserNotActive
	}
	vis := store.EffectivePresenceVisibility(u.Preferences)
	if vis == store.PresenceVisibilityHidden {
		// Fail closed: refuse to write a lease and signal disabled to the
		// caller so open tabs stop heartbeating.
		return UpsertResult{State: "disabled", Disabled: true}, nil
	}

	now := s.now()
	ttl := ActiveLeaseTTL
	if state == store.PresenceStateAway {
		ttl = AwayLeaseTTL
	}

	triggerEligible := s.presenceTriggersEnabled() && vis == store.PresenceVisibilitySharedProjects
	tr, err := ps.UpsertPresenceLeaseWithHysteresis(ctx, userID, clientID, state, sessionGen, now, now.Add(ttl), MaxLeasesPerUser, triggerEligible, OnlineEdgeCooldown)
	if err != nil {
		return UpsertResult{}, err
	}

	if tr.Changed {
		s.fanOutUserTransition(ctx, userID, tr.CurrentState)
	}
	if tr.TriggerEdge != nil && triggerEligible {
		if enqErr := s.enqueueTriggerEdge(ctx, *tr.TriggerEdge); enqErr != nil {
			// Leave debounced_online / edge_seq uncommitted so the next
			// heartbeat retries with the same idempotent dedup key.
			return UpsertResult{State: string(tr.CurrentState)}, enqErr
		}
		if cErr := ps.CommitPresenceOnlineEdge(ctx, userID, tr.TriggerEdge.EdgeSeq, now); cErr != nil {
			return UpsertResult{State: string(tr.CurrentState)}, cErr
		}
	}
	return UpsertResult{State: string(tr.CurrentState)}, nil
}

// ClearClient removes a single (userID, clientID) lease and fans out any
// resulting coarse state transition.
func (s *Service) ClearClient(ctx context.Context, userID, clientID string) error {
	if !ValidClientID(clientID) {
		return ErrInvalidClientID
	}
	ps := s.deps.PresenceStore()
	if ps == nil {
		return ErrStoreUnavailable
	}
	tr, err := ps.DeletePresenceLease(ctx, userID, clientID, s.now())
	if err != nil {
		return err
	}
	if tr.Changed {
		s.fanOutUserTransition(ctx, userID, tr.CurrentState)
	}
	return nil
}

// ClearUser removes all leases for userID across all devices and fans out an
// offline transition if the user was previously active or away (used on
// sign-out without clientId, session revocation, suspension, SCIM deactivate).
func (s *Service) ClearUser(ctx context.Context, userID string) error {
	ps := s.deps.PresenceStore()
	if ps == nil {
		return nil
	}
	tr, err := ps.ClearUserPresence(ctx, userID, s.now(), false)
	if err != nil {
		return err
	}
	if tr.Changed {
		s.fanOutUserTransition(ctx, userID, store.PresenceStateOffline)
	}
	return nil
}

// DisableUser clears all leases for userID, resets reserved trigger hysteresis
// columns silently (emitting zero trigger events), and publishes an offline
// SSE transition so open UIs clear stale indicators without revealing opt-out.
func (s *Service) DisableUser(ctx context.Context, userID string) error {
	ps := s.deps.PresenceStore()
	if ps == nil {
		return nil
	}
	tr, err := ps.ClearUserPresence(ctx, userID, s.now(), true)
	if err != nil {
		return err
	}
	if tr.Changed {
		s.fanOutUserTransition(ctx, userID, store.PresenceStateOffline)
	}
	return nil
}

// ResetTriggerHysteresis silently resets debounced_online and pending_offline_at
// without clearing leases or emitting SSE or trigger events (used when a user
// switches visibility from shared_projects to users_only).
func (s *Service) ResetTriggerHysteresis(ctx context.Context, userID string) error {
	ps := s.deps.PresenceStore()
	if ps == nil || userID == "" {
		return nil
	}
	return ps.ResetUserPresenceHysteresis(ctx, userID, s.now())
}

// NotifyMemberRemoved publishes an offline transition on projectID if userID
// currently has an active or away presence state (SEC-3).
func (s *Service) NotifyMemberRemoved(ctx context.Context, projectID, userID string) error {
	if projectID == "" || userID == "" {
		return nil
	}
	ps := s.deps.PresenceStore()
	if ps == nil {
		return nil
	}
	st, err := ps.GetUserPresenceState(ctx, userID, s.now())
	if err != nil {
		return err
	}
	if st == store.PresenceStateActive || st == store.PresenceStateAway {
		s.deps.PublishProjectPresence(projectID, PresenceEvent{
			UserID: userID,
			State:  store.PresenceStateOffline,
		})
	}
	return nil
}

// SnapshotActiveProjects returns the active project IDs for userID if the user
// currently has an active or away presence state. Callers performing account
// deletion or user merge call this before the cascade deletes role bindings,
// then call PublishOfflineToProjects after commit so open Chat UIs clear any
// indicator immediately.
func (s *Service) SnapshotActiveProjects(ctx context.Context, userID string) []string {
	if userID == "" {
		return nil
	}
	ps := s.deps.PresenceStore()
	if ps == nil {
		return nil
	}
	st, err := ps.GetUserPresenceState(ctx, userID, s.now())
	if err != nil || (st != store.PresenceStateActive && st != store.PresenceStateAway) {
		return nil
	}
	projectIDs, err := ps.ListUserActiveProjectIDs(ctx, userID)
	if err != nil || len(projectIDs) == 0 {
		return nil
	}
	return projectIDs
}

// PublishOfflineToProjects publishes an offline transition for userID on each
// project in projectIDs.
func (s *Service) PublishOfflineToProjects(userID string, projectIDs []string) {
	if userID == "" || len(projectIDs) == 0 {
		return
	}
	evt := PresenceEvent{
		UserID: userID,
		State:  store.PresenceStateOffline,
	}
	for _, pid := range projectIDs {
		s.deps.PublishProjectPresence(pid, evt)
	}
}

// GetProjectStates returns active/away states for eligible members of
// projectID.
func (s *Service) GetProjectStates(ctx context.Context, projectID string, callerIsAgent bool) (map[string]State, error) {
	ps := s.deps.PresenceStore()
	if ps == nil {
		return nil, ErrStoreUnavailable
	}
	return ps.GetProjectPresenceStates(ctx, projectID, s.now(), callerIsAgent)
}

// GetUserState implements Reader.
func (s *Service) GetUserState(ctx context.Context, userID string) (State, error) {
	ps := s.deps.PresenceStore()
	if ps == nil {
		return store.PresenceStateOffline, ErrStoreUnavailable
	}
	return ps.GetUserPresenceState(ctx, userID, s.now())
}

// SweepOnce runs one advisory-locked expiry sweep batch and fans out any
// resulting transitions.
func (s *Service) SweepOnce(ctx context.Context) error {
	ps := s.deps.PresenceStore()
	if ps == nil {
		return nil
	}
	now := s.now()
	transitions, err := ps.SweepExpiredPresenceLeases(ctx, now, SweepBatchSize)
	if err != nil {
		return err
	}
	st := s.deps.Store()
	for _, tr := range transitions {
		if !tr.Changed {
			continue
		}
		emitState := tr.CurrentState
		if emitState != store.PresenceStateOffline && st != nil {
			u, err := st.GetUser(ctx, tr.UserID)
			if err != nil || u == nil || u.Status != store.UserStatusActive ||
				store.EffectivePresenceVisibility(u.Preferences) == store.PresenceVisibilityHidden {
				emitState = store.PresenceStateOffline
			}
		}
		s.fanOutUserTransition(ctx, tr.UserID, emitState)
	}

	if s.presenceTriggersEnabled() {
		edges, err := ps.ListDuePresenceOfflineEdges(ctx, now, SweepBatchSize)
		if err != nil {
			return err
		}
		var firstErr error
		for _, edge := range edges {
			if st != nil {
				u, uErr := st.GetUser(ctx, edge.UserID)
				if uErr != nil {
					if firstErr == nil {
						firstErr = uErr
					}
					continue
				}
				if u == nil || u.Status != store.UserStatusActive ||
					store.EffectivePresenceVisibility(u.Preferences) != store.PresenceVisibilitySharedProjects {
					// User opted out or became inactive; clear hysteresis
					// silently without emitting an offline trigger event.
					if rErr := ps.ResetUserPresenceHysteresis(ctx, edge.UserID, now); rErr != nil && firstErr == nil {
						firstErr = rErr
					}
					continue
				}
			}
			if enqErr := s.enqueueTriggerEdge(ctx, edge); enqErr != nil {
				// Leave debounced_online / pending_offline_at uncommitted so
				// the next sweep tick retries with the same idempotent dedup key.
				if firstErr == nil {
					firstErr = enqErr
				}
				continue
			}
			if cErr := ps.CommitPresenceOfflineEdge(ctx, edge.UserID, edge.EdgeSeq, now); cErr != nil && firstErr == nil {
				firstErr = cErr
			}
		}
		if firstErr != nil {
			return firstErr
		}
	}
	return nil
}

func (s *Service) presenceTriggersEnabled() bool {
	if s.deps == nil {
		return false
	}
	return s.deps.ExperimentEnabled(experiments.Triggers) &&
		s.deps.ExperimentEnabled(experiments.UserPresence) &&
		s.deps.ExperimentEnabled(experiments.PresenceTriggers)
}

func (s *Service) enqueueTriggerEdge(ctx context.Context, edge store.PresenceTriggerEdge) error {
	ps := s.deps.PresenceStore()
	if ps == nil {
		return nil
	}
	projectIDs, err := ps.ListUserActiveProjectIDs(ctx, edge.UserID)
	if err != nil {
		return err
	}
	if len(projectIDs) == 0 {
		return nil
	}
	for _, pid := range projectIDs {
		built, bErr := trigpresence.BuildEvent(trigpresence.BuildInput{
			ProjectID:  pid,
			UserID:     edge.UserID,
			Edge:       edge.Edge,
			EdgeSeq:    edge.EdgeSeq,
			OccurredAt: edge.OccurredAt,
		})
		if bErr != nil {
			return bErr
		}
		if eErr := s.deps.EnqueuePresenceTriggerEvent(ctx, built); eErr != nil {
			return eErr
		}
	}
	return nil
}

func (s *Service) fanOutUserTransition(ctx context.Context, userID string, state State) {
	ps := s.deps.PresenceStore()
	if ps == nil {
		return
	}
	projectIDs, err := ps.ListUserActiveProjectIDs(ctx, userID)
	if err != nil || len(projectIDs) == 0 {
		return
	}
	evt := PresenceEvent{
		UserID: userID,
		State:  state,
	}
	for _, pid := range projectIDs {
		s.deps.PublishProjectPresence(pid, evt)
	}
}
