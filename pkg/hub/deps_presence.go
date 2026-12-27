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
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/durablequeue"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	hubpresence "github.com/GoogleCloudPlatform/scion/pkg/hub/presence"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	trigpresence "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/userpresence"
	"github.com/GoogleCloudPlatform/scion/pkg/rulefacts"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/google/uuid"
)

type presenceStoreProvider interface {
	Presence() *entadapter.PresenceStore
}

type presenceDeps struct {
	s *Server
}

var _ hubpresence.Deps = presenceDeps{}

func (d presenceDeps) Store() store.Store { return d.s.store }

func (d presenceDeps) PresenceStore() store.PresenceStore {
	if p, ok := d.s.store.(presenceStoreProvider); ok {
		return p.Presence()
	}
	return nil
}

func (d presenceDeps) CheckProjectRead(ctx context.Context, identity principal.Identity, proj *store.Project) bool {
	if d.s.authzService == nil || identity == nil || proj == nil {
		return false
	}
	return d.s.authzService.CheckAccess(ctx, identity, projectResource(proj), ActionRead).Allowed
}

func (d presenceDeps) ExperimentEnabled(name string) bool { return d.s.experimentEnabled(name) }

func (d presenceDeps) CallerIdentity(ctx context.Context) principal.Identity {
	return GetIdentityFromContext(ctx)
}

func (d presenceDeps) RequireWriteSession(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool) {
	actor, ok := d.s.requireSessionCredentialFor(w, r.Context(), authzop.ReasonInteractiveState)
	if !ok {
		return nil, false
	}
	if !requireProfileWriter(w, r) {
		return nil, false
	}
	return actor, true
}

func (d presenceDeps) RequireHumanReadSession(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool) {
	return d.s.requireSessionCredentialFor(w, r.Context(), authzop.ReasonInteractiveState)
}

func (d presenceDeps) ValidateWriteOriginAndContentType(r *http.Request) (int, string, string) {
	return checkPresenceWriteOriginAndContentType(r)
}

func (d presenceDeps) PublishProjectPresence(projectID string, evt hubpresence.PresenceEvent) {
	if d.s.events != nil {
		d.s.events.PublishRaw("project."+projectID+".presence", evt)
	}
}

func (d presenceDeps) EnqueuePresenceTriggerEvent(ctx context.Context, built trigpresence.BuiltEvent) error {
	if d.s == nil || d.s.store == nil {
		return nil
	}
	// Do not persist user_presence trigger events in projects with zero active
	// user_presence triggers.
	activeCount, err := d.s.store.CountTriggers(ctx, store.TriggerFilter{
		ProjectID:  built.ProjectID,
		SourceKind: store.TriggerSourceKindUserPresence,
		Status:     store.TriggerStatusActive,
	})
	if err != nil {
		return err
	}
	if activeCount == 0 {
		return nil
	}
	now := time.Now().UTC()
	storeEv := store.TriggerEvent{
		ID:           uuid.NewString(),
		ProjectID:    built.ProjectID,
		SourceKind:   store.TriggerSourceKindUserPresence,
		SourceID:     built.SourceID,
		Type:         built.Type,
		Subject:      built.Subject,
		DedupKey:     built.DedupKey,
		OccurredAt:   built.OccurredAt,
		ReceivedAt:   now,
		Attributes:   built.Attributes,
		Headers:      map[string]string{},
		Payload:      "",
		PayloadBytes: 0,
		Facts:        "",
		Origin:       string(rulefacts.OriginSystem),
		Status:       store.TriggerEventStatusPending,
		CreatedAt:    now,
	}
	queue := d.s.TriggerEventQueue()
	if queue == nil {
		if err := d.s.store.CreateTriggerEvent(ctx, &storeEv); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			return err
		}
		return nil
	}
	if err := d.s.store.WithTx(ctx, func(tx store.Store) error {
		if lErr := tx.LockTriggerQuota(ctx, built.ProjectID); lErr != nil {
			return lErr
		}
		_, eErr := trigger.EnqueueEvent(ctx, tx, tx, queue, &storeEv)
		if errors.Is(eErr, store.ErrAlreadyExists) || errors.Is(eErr, durablequeue.ErrDuplicate) {
			return nil
		}
		return eErr
	}); err != nil {
		return err
	}
	queue.Wake(trigger.EventQueueKind)
	return nil
}

func (d presenceDeps) Now() time.Time { return time.Now().UTC() }

// checkPresenceWriteOriginAndContentType enforces application/json and
// same-origin CSRF checks on presence mutations across all auth modes (SEC-6).
func checkPresenceWriteOriginAndContentType(r *http.Request) (int, string, string) {
	mt, ok := requestMediaType(r)
	if !ok || mt != "application/json" {
		return http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json"
	}
	if requestIsCrossSite(r) {
		return http.StatusForbidden, ErrCodeForbidden, "Cross-site requests are not permitted"
	}
	origin := r.Header.Get("Origin")
	secFetchSite := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	if origin != "" {
		if !originMatchesHost(origin, r.Host) {
			return http.StatusForbidden, ErrCodeForbidden, "Cross-origin requests are not permitted"
		}
		return 0, "", ""
	}
	if strings.EqualFold(secFetchSite, "same-origin") {
		return 0, "", ""
	}
	return http.StatusForbidden, ErrCodeForbidden, "Same-origin Origin header is required"
}

func (s *Server) ensurePresenceInitialized() {
	s.presenceOnce.Do(func() {
		deps := presenceDeps{s: s}
		s.presenceService = hubpresence.NewService(deps)
		s.presenceHandlers = hubpresence.NewHandlers(deps, s.presenceService)
	})
}

// PresenceService returns the server's Scion-wide user presence service.
func (s *Server) PresenceService() *hubpresence.Service {
	s.ensurePresenceInitialized()
	return s.presenceService
}

func (s *Server) presenceArea() *hubpresence.Handlers {
	s.ensurePresenceInitialized()
	return s.presenceHandlers
}

// StartPresenceSweep starts the 30s advisory-locked presence expiry sweeper.
func (s *Server) StartPresenceSweep(ctx context.Context) {
	s.PresenceService().StartSweep(ctx)
}

func (s *Server) stopPresenceService() {
	if s.presenceService != nil {
		s.presenceService.Stop()
	}
}

func (s *Server) handlePresenceUpsert(w http.ResponseWriter, r *http.Request) {
	s.presenceArea().HandleUpsert(w, r)
}

func (s *Server) handlePresenceOffline(w http.ResponseWriter, r *http.Request) {
	s.presenceArea().HandleOffline(w, r)
}

func (s *Server) handleProjectPresence(w http.ResponseWriter, r *http.Request, projectID string) {
	s.presenceArea().HandleProjectPresence(w, r, projectID)
}

// ClearPresenceForLogout implements presenceLogoutHub on *Server.
func (s *Server) ClearPresenceForLogout(ctx context.Context, userID, clientID string) {
	if userID == "" {
		return
	}
	svc := s.PresenceService()
	if clientID != "" && hubpresence.ValidClientID(clientID) {
		_ = svc.ClearClient(ctx, userID, clientID)
		return
	}
	_ = svc.ClearUser(ctx, userID)
}

func (s *Server) publishUserSessionRevoked(_ context.Context, userID string) {
	subject := membershipChangedSubjectFor(userID)
	if s.events == nil || subject == "" {
		return
	}
	s.events.PublishRaw(subject, membershipChangedEvent{
		UserID: userID,
		Reason: membershipChangedReasonSessionRevoked,
	})
}
