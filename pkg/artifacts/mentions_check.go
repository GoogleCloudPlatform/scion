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

package artifacts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// FeatureReviewMentions is the server-side experiment that gates Markdown
// review @mentions, POST /api/v1/artifacts/{id}/mentions/check, and mention
// notifications on finalize (ptone/scion#5114).
const FeatureReviewMentions = "hub.artifacts_review_mentions"

// FeatureHTMLReviews is the server-side experiment for HTML artifact reviews
// (ptone/scion#11659), which also reuses POST /mentions/check.
const FeatureHTMLReviews = "hub.artifacts_html_reviews"

const (
	mentionsSegment = "mentions"

	// maxMentionsCheckBytes caps the JSON body of POST /{id}/mentions/check.
	maxMentionsCheckBytes = 16 << 10
	// maxMentionsCheckItems caps handles or principals in one check request.
	maxMentionsCheckItems = 50
	// MaxFinalizeGrants caps explicit grant-at-submit selections on one
	// review finalize request (matching messages.MaxMentionRecipients).
	MaxFinalizeGrants = 10
)

// MentionPrincipalRef names a typed principal in POST /{id}/mentions/check.
type MentionPrincipalRef struct {
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
}

// MentionsCheckRequest is the JSON body of POST /api/v1/artifacts/{id}/mentions/check.
type MentionsCheckRequest struct {
	Handles    []string              `json:"handles,omitempty"`
	Principals []MentionPrincipalRef `json:"principals,omitempty"`
}

// MentionsCheckInput is passed to the host's mentions checker callback after
// the service has verified the experiment gate, caller review authorization,
// rate limit, and caller grant authority.
type MentionsCheckInput struct {
	Artifact       *Artifact
	CallerKind     string
	CallerRef      string
	CallerCanGrant bool
	Handles        []string
	Principals     []MentionPrincipalRef
}

// MentionsCheckRecipient describes one resolved mention target in
// MentionsCheckResponse.
type MentionsCheckRecipient struct {
	Handle                  string   `json:"handle,omitempty"`
	Kind                    string   `json:"kind"`
	Ref                     string   `json:"ref"`
	DisplayName             string   `json:"displayName"`
	AccountStatus           string   `json:"accountStatus,omitempty"`
	Status                  string   `json:"status"`
	CanRead                 bool     `json:"canRead"`
	CanGrant                bool     `json:"canGrant,omitempty"`
	AllowedGrantPermissions []string `json:"allowedGrantPermissions,omitempty"`
	DefaultGrantPermission  string   `json:"defaultGrantPermission,omitempty"`
}

// MentionsCheckResponse is the JSON response of POST /api/v1/artifacts/{id}/mentions/check.
type MentionsCheckResponse struct {
	CanGrant   bool                     `json:"canGrant"`
	Recipients []MentionsCheckRecipient `json:"recipients"`
	Unresolved []string                 `json:"unresolved"`
	Truncated  bool                     `json:"truncated"`
}

// FinalizeGrant requests an explicit grant-at-submit on a review finalize.
// Permission defaults to GrantRead ("read"); GrantReview ("review") is allowed
// for user targets only.
type FinalizeGrant struct {
	Kind       string `json:"kind"`
	Ref        string `json:"ref"`
	Permission string `json:"permission,omitempty"`
}

// SetMentionsChecker sets the host callback for POST /{id}/mentions/check.
func (s *Service) SetMentionsChecker(fn func(context.Context, MentionsCheckInput) MentionsCheckResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mentionsChecker = fn
}

// SetSameProjectTargetChecker sets the host callback that verifies whether a
// grant-at-submit target (kind, ref) is caller-readable, active/non-deleted,
// and belongs to projectID.
func (s *Service) SetSameProjectTargetChecker(fn func(ctx context.Context, projectID, kind, ref string) (bool, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sameProjectTargetChecker = fn
}

// handleMentionsCheck implements POST /api/v1/artifacts/{id}/mentions/check.
func (s *Service) handleMentionsCheck(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	if !s.featureEnabled(ctx, FeatureReviewMentions) && !s.featureEnabled(ctx, FeatureHTMLReviews) {
		writeError(w, http.StatusNotFound, "experiment_disabled", "artifact review mentions are not enabled")
		return
	}
	b, a, access, ok := s.writableArtifact(w, r, id)
	if !ok {
		return
	}
	if !access.allowsKind(VersionKindReview) {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to review this artifact")
		return
	}
	kind, ref, _, _ := s.host.Principal(ctx)
	if !s.chargePrincipal(w, LimitMentionsCheck, kind, ref) {
		return
	}

	req, ok := decodeMentionsCheck(w, r)
	if !ok {
		return
	}
	if !s.featureEnabled(ctx, FeatureReviewMentions) && len(req.Handles) > 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "raw mention handles require Markdown review mentions; use typed principals for HTML reviews")
		return
	}

	authority, err := s.adminAuthorityWith(ctx, a, func() ([]Grant, error) {
		return b.store.ListGrants(ctx, a.ID)
	})
	if err != nil {
		writeGrantsReadFailed(w, r, err)
		return
	}
	callerCanGrant := authority != "" && s.featureEnabled(ctx, FeatureReviewMentions)

	s.mu.RLock()
	checker := s.mentionsChecker
	s.mu.RUnlock()

	var resp MentionsCheckResponse
	if checker != nil {
		resp = checker(ctx, MentionsCheckInput{
			Artifact:       a,
			CallerKind:     kind,
			CallerRef:      ref,
			CallerCanGrant: callerCanGrant,
			Handles:        req.Handles,
			Principals:     req.Principals,
		})
	}
	if resp.Recipients == nil {
		resp.Recipients = []MentionsCheckRecipient{}
	}
	if resp.Unresolved == nil {
		resp.Unresolved = []string{}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, resp)
}

func decodeMentionsCheck(w http.ResponseWriter, r *http.Request) (MentionsCheckRequest, bool) {
	var req MentionsCheckRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMentionsCheckBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "could not read the request body")
		return req, false
	}
	if len(body) > maxMentionsCheckBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "the request body is too large")
		return req, false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeError(w, http.StatusBadRequest, "bad_request", `the body must be a JSON object with "handles" and/or "principals"`)
		return req, false
	}
	if len(req.Handles) > maxMentionsCheckItems || len(req.Principals) > maxMentionsCheckItems {
		writeError(w, http.StatusBadRequest, "bad_request", "too many handles or principals in one check request")
		return req, false
	}
	return req, true
}

// validatedFinalizeGrant is a normalized grant-at-submit entry verified before
// committing a review version.
type validatedFinalizeGrant struct {
	subjectRef string
	permission string
}

// validateFinalizeGrants enforces all grant-at-submit invariants before
// ClaimFinalize:
//   - gated by hub.artifacts_review_mentions or hub.artifacts_html_reviews;
//   - only allowed on review versions;
//   - caller must hold adminAuthorityWith (canManage / canShare);
//   - artifact must be project-scoped (no unhomed grant-at-submit);
//   - permission is "read" (default) or "review" (users only);
//   - every target must pass sameProjectTargetChecker (same project, caller-readable, active/non-deleted);
//   - never downgrades an existing unexpired equal-or-higher principal grant;
//   - pre-checks MaxGrantsPerArtifact before committing the review version.
func (s *Service) validateFinalizeGrants(
	w http.ResponseWriter,
	r *http.Request,
	b backend,
	a *Artifact,
	v *Version,
	grants []FinalizeGrant,
) ([]validatedFinalizeGrant, *Actor, string, bool) {
	if len(grants) == 0 {
		return nil, nil, "", true
	}
	ctx := r.Context()
	if !s.featureEnabled(ctx, FeatureReviewMentions) {
		writeError(w, http.StatusNotFound, "experiment_disabled", "artifact review mentions are not enabled")
		return nil, nil, "", false
	}
	if v.Kind != VersionKindReview {
		writeError(w, http.StatusBadRequest, "bad_request", "grant-at-submit applies only to review versions")
		return nil, nil, "", false
	}
	if len(grants) > MaxFinalizeGrants {
		writeError(w, http.StatusBadRequest, "bad_request", "too many grants in one review finalize request")
		return nil, nil, "", false
	}
	existingGrants, err := b.store.ListGrants(ctx, a.ID)
	if err != nil {
		writeGrantsReadFailed(w, r, err)
		return nil, nil, "", false
	}
	authority, err := s.adminAuthorityWith(ctx, a, func() ([]Grant, error) {
		return existingGrants, nil
	})
	if err != nil {
		writeGrantsReadFailed(w, r, err)
		return nil, nil, "", false
	}
	if authority == "" {
		s.logRefusal(r, logActionShare, s.adminRefusalReason(ctx, a), a)
		writeError(w, http.StatusForbidden, "forbidden", "not allowed to grant access to this artifact")
		return nil, nil, "", false
	}
	if a.ScopeKind != ScopeKindProject || a.ScopeRef == "" {
		writeError(w, http.StatusForbidden, "forbidden", "grant-at-submit is only available for project-scoped artifacts")
		return nil, nil, "", false
	}

	s.mu.RLock()
	sameProject := s.sameProjectTargetChecker
	s.mu.RUnlock()

	actor := s.callerActor(ctx, a, authority)
	now := s.now()
	existingBySubject := make(map[string]Grant, len(existingGrants))
	for _, eg := range existingGrants {
		if eg.SubjectKind == SubjectPrincipal {
			existingBySubject[eg.SubjectRef] = eg
		}
	}

	seen := make(map[string]bool, len(grants))
	validated := make([]validatedFinalizeGrant, 0, len(grants))
	netNew := 0
	for _, g := range grants {
		tk := strings.TrimSpace(g.Kind)
		tr := strings.TrimSpace(g.Ref)
		if (tk != PrincipalKindUser && tk != PrincipalKindAgent) || !validSubjectID(tr) {
			writeError(w, http.StatusBadRequest, "bad_request", `each grant requires kind ("user" or "agent") and a valid ref`)
			return nil, nil, "", false
		}
		perm := strings.TrimSpace(g.Permission)
		if perm == "" {
			perm = GrantRead
		}
		if perm != GrantRead && perm != GrantReview {
			writeError(w, http.StatusBadRequest, "bad_request", `grant-at-submit permission must be "read" or "review"`)
			return nil, nil, "", false
		}
		if perm == GrantReview && tk != PrincipalKindUser {
			writeError(w, http.StatusBadRequest, "bad_request", `permission "review" may only be given to a user`)
			return nil, nil, "", false
		}
		subjRef := PrincipalRef(tk, tr)
		if seen[subjRef] {
			continue
		}
		seen[subjRef] = true

		if sameProject == nil {
			writeError(w, http.StatusForbidden, "forbidden", "grant-at-submit target must belong to the same project as the artifact")
			return nil, nil, "", false
		}
		okTarget, cerr := sameProject(ctx, a.ScopeRef, tk, tr)
		if cerr != nil {
			slog.ErrorContext(ctx, "artifacts: same-project grant-at-submit check failed",
				"artifact_id", a.ID, "target_kind", tk, "target_ref", tr, "error", cerr)
			writeError(w, http.StatusInternalServerError, "internal", "could not verify grant target")
			return nil, nil, "", false
		}
		if !okTarget {
			writeError(w, http.StatusForbidden, "forbidden", "grant-at-submit is restricted to members and agents in the artifact's project")
			return nil, nil, "", false
		}
		if ex, exists := existingBySubject[subjRef]; exists {
			unexpired := ex.ExpiresAt == nil || now.Before(*ex.ExpiresAt)
			if unexpired && grantRank(ex.Permission) >= grantRank(perm) {
				continue
			}
		} else {
			netNew++
		}
		validated = append(validated, validatedFinalizeGrant{
			subjectRef: subjRef,
			permission: perm,
		})
	}
	if len(existingGrants)+netNew > MaxGrantsPerArtifact {
		writeError(w, http.StatusConflict, "too_many_grants",
			"the artifact already has "+strconv.Itoa(MaxGrantsPerArtifact)+" grants; remove one first")
		return nil, nil, "", false
	}
	return validated, actor, authority, true
}

// applyFinalizeGrants persists the validated grant-at-submit selections with
// notify=false before mention notifications are evaluated. It verifies the
// artifact did not move to another project concurrently and never downgrades
// an existing unexpired equal-or-higher grant.
func (s *Service) applyFinalizeGrants(
	r *http.Request,
	b backend,
	a *Artifact,
	origScopeRef string,
	grants []validatedFinalizeGrant,
	actor *Actor,
	authority string,
) {
	if len(grants) == 0 {
		return
	}
	if a == nil || a.ScopeKind != ScopeKindProject || a.ScopeRef == "" || a.ScopeRef != origScopeRef {
		return
	}
	ctx := r.Context()
	now := s.now()
	currentBySubject := make(map[string]Grant)
	if currentGrants, err := b.store.ListGrants(ctx, a.ID); err == nil {
		for _, cg := range currentGrants {
			if cg.SubjectKind == SubjectPrincipal {
				currentBySubject[cg.SubjectRef] = cg
			}
		}
	}
	crossScope := s.crossScopeAllowed(ctx)
	for _, vg := range grants {
		if ex, exists := currentBySubject[vg.subjectRef]; exists {
			unexpired := ex.ExpiresAt == nil || now.Before(*ex.ExpiresAt)
			if unexpired && grantRank(ex.Permission) >= grantRank(vg.permission) {
				continue
			}
		}
		g := &Grant{
			ID:           uuid.NewString(),
			ArtifactID:   a.ID,
			SubjectKind:  SubjectPrincipal,
			SubjectRef:   vg.subjectRef,
			Permission:   vg.permission,
			CreatedByRef: PrincipalRef(actor.Kind, actor.Ref),
			CreatedAt:    time.Now().UTC(),
		}
		res, err := b.store.PutGrantNotify(ctx, g, MaxGrantsPerArtifact, crossScope, actor, false)
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				slog.WarnContext(ctx, "artifacts: grant-at-submit write failed",
					"artifact_id", a.ID, "subject_ref", vg.subjectRef, "permission", vg.permission, "error", err)
			}
			continue
		}
		s.logGrantPut(r, a, g, res.Put, authority)
	}
}
