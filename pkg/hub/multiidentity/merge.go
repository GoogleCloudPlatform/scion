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

package multiidentity

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/googleid"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const maxMergeBodyBytes = 64 * 1024

func setMergeResponseHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
}

func userRoleRank(role string) int {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case store.UserRoleAdmin:
		return 3
	case store.UserRoleMember:
		return 2
	case store.UserRoleViewer:
		return 1
	default:
		return 0
	}
}

// lockUsersOrdered acquires exclusive row locks on both users in deterministic
// lexicographical ID order to prevent deadlocks on concurrent merges.
func lockUsersOrdered(ctx context.Context, tx store.Store, idA, idB string) error {
	first, second := idA, idB
	if second < first {
		first, second = second, first
	}
	if err := tx.LockUserRow(ctx, first, true); err != nil {
		return err
	}
	if second != first {
		if err := tx.LockUserRow(ctx, second, true); err != nil {
			return err
		}
	}
	return nil
}

// mergePreferencesDisplayAllowlist backfills ONLY explicitly allowlisted
// display-only preferences from source when empty on target (PQ5:
// preserve_safe_defaults). Safety, privacy, and interaction preferences
// (PreselectRecommendedChoices, VoiceMode, VoiceHotwordPhrases,
// VoiceTurnDetection, VoicePresets) are never copied from source.
func mergePreferencesDisplayAllowlist(target, source *store.UserPreferences) *store.UserPreferences {
	if source == nil {
		return nil
	}
	var out store.UserPreferences
	if target != nil {
		out = *target
	}
	changed := false
	if out.Theme == "" && source.Theme != "" {
		out.Theme = source.Theme
		changed = true
	}
	if out.Timezone == "" && source.Timezone != "" {
		out.Timezone = source.Timezone
		changed = true
	}
	if out.DefaultTemplate == "" && source.DefaultTemplate != "" {
		out.DefaultTemplate = source.DefaultTemplate
		changed = true
	}
	if !changed {
		return nil
	}
	return &out
}

type previewHashInput struct {
	SourceID               string                                 `json:"sourceId"`
	SourceRole             string                                 `json:"sourceRole"`
	SourceStatus           string                                 `json:"sourceStatus"`
	SourceEmail            string                                 `json:"sourceEmail"`
	TargetID               string                                 `json:"targetId"`
	TargetRole             string                                 `json:"targetRole"`
	TargetStatus           string                                 `json:"targetStatus"`
	TargetEmail            string                                 `json:"targetEmail"`
	SourceIdentities       []string                               `json:"sourceIdentities"`
	TargetIdentities       []string                               `json:"targetIdentities"`
	SourceRoleBindings     []store.UserMergeRoleBindingDigest     `json:"sourceRoleBindings"`
	TargetRoleBindings     []store.UserMergeRoleBindingDigest     `json:"targetRoleBindings"`
	SourceGroupMemberships []store.UserMergeGroupMembershipDigest `json:"sourceGroupMemberships"`
	TargetGroupMemberships []store.UserMergeGroupMembershipDigest `json:"targetGroupMemberships"`
	Counts                 store.UserMergeCategoryCounts          `json:"counts"`
	KeyConflicts           []store.UserMergeKeyConflict           `json:"keyConflicts"`
	SingleRowConflicts     []store.UserMergeSingleRowConflict     `json:"singleRowConflicts"`
	SourceRunningAgentIDs  []string                               `json:"sourceRunningAgentIds"`
}

func formatIdentityDigests(bindings []*store.ExternalIdentityBinding) []string {
	out := make([]string, 0, len(bindings))
	for _, b := range bindings {
		if b == nil {
			continue
		}
		out = append(out, fmt.Sprintf("%s|%s|%s|%s|%t|%t", b.ID, b.Provider, b.Subject, NormalizeEmail(b.Email), b.EmailVerified, b.IsPrimary))
	}
	sort.Strings(out)
	return out
}

// computePreviewHash returns a deterministic SHA-256 hex digest binding both
// users' role, status, linked-identity sets, role_bindings, group_memberships,
// counts, conflicts, and running agents.
func computePreviewHash(snap *store.UserMergeSnapshot) string {
	in := previewHashInput{
		SourceID:               snap.Source.ID,
		SourceRole:             snap.Source.Role,
		SourceStatus:           snap.Source.Status,
		SourceEmail:            NormalizeEmail(snap.Source.Email),
		TargetID:               snap.Target.ID,
		TargetRole:             snap.Target.Role,
		TargetStatus:           snap.Target.Status,
		TargetEmail:            NormalizeEmail(snap.Target.Email),
		SourceIdentities:       formatIdentityDigests(snap.SourceIdentities),
		TargetIdentities:       formatIdentityDigests(snap.TargetIdentities),
		SourceRoleBindings:     snap.SourceRoleBindings,
		TargetRoleBindings:     snap.TargetRoleBindings,
		SourceGroupMemberships: snap.SourceGroupMemberships,
		TargetGroupMemberships: snap.TargetGroupMemberships,
		Counts:                 snap.Counts,
		KeyConflicts:           snap.KeyConflicts,
		SingleRowConflicts:     snap.SingleRowConflicts,
		SourceRunningAgentIDs:  snap.SourceRunningAgentIDs,
	}
	raw, _ := json.Marshal(in)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// AllowSelfServiceMergeFromStore reads allow_self_service_merge directly from
// the live DB "access" hub_settings row without going through any in-memory
// cache, failing closed on DB errors or malformed JSON.
func AllowSelfServiceMergeFromStore(ctx context.Context, st store.HubSettingStore) (bool, error) {
	if st == nil {
		return false, errors.New("store not configured")
	}
	row, err := st.GetHubSetting(ctx, "access")
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return true, nil
		}
		return false, err
	}
	if row == nil || len(strings.TrimSpace(string(row.Value))) == 0 {
		return true, nil
	}
	var access struct {
		AllowSelfServiceMerge *bool `json:"allow_self_service_merge,omitempty"`
	}
	if err := json.Unmarshal(row.Value, &access); err != nil {
		return false, err
	}
	if access.AllowSelfServiceMerge == nil {
		return true, nil
	}
	return *access.AllowSelfServiceMerge, nil
}

func (s *Service) validateMergeEligibility(ctx context.Context, st store.Store, snap *store.UserMergeSnapshot) error {
	if snap == nil || snap.Source == nil || snap.Target == nil {
		return store.ErrNotFound
	}
	if snap.Source.ID == snap.Target.ID {
		return ErrMergeSameUser
	}
	for _, u := range []*store.User{snap.Source, snap.Target} {
		if !u.IsHumanKind() {
			return ErrMergeIneligibleUser
		}
		if u.Status != store.UserStatusActive && u.Status != store.UserStatusInvited {
			return ErrMergeIneligibleUser
		}
		em := NormalizeEmail(u.Email)
		if googleid.IsGoogleServiceAccount(em) || s.deps.IsReservedIdentity(em) {
			return ErrServiceAccountNotAllowed
		}
		if st != nil && em != "" {
			sas, err := st.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{Email: em})
			if err != nil {
				return err
			}
			if len(sas) > 0 {
				return ErrServiceAccountNotAllowed
			}
		}
	}
	if snap.SourceHasActiveDeletion || snap.TargetHasActiveDeletion {
		return ErrMergeIneligibleUser
	}
	if snap.SourceHasFederation && snap.TargetHasFederation {
		return ErrMergeFederationConflict
	}
	return nil
}

func isRoleBindingActiveAt(nb, exp *time.Time, now time.Time) bool {
	if nb != nil && now.Before(*nb) {
		return false
	}
	if exp != nil && !now.Before(*exp) {
		return false
	}
	return true
}

func isRoleBindingNonExpiredAt(exp *time.Time, now time.Time) bool {
	return exp == nil || now.Before(*exp)
}

func (s *Service) collectEffectiveSystemRoleDefs(ctx context.Context, st store.Store, userID string, direct []store.UserMergeRoleBindingDigest, now time.Time, requireActive bool) (map[string]struct{}, error) {
	admit := func(nb, exp *time.Time) bool {
		if requireActive {
			return isRoleBindingActiveAt(nb, exp, now)
		}
		return isRoleBindingNonExpiredAt(exp, now)
	}
	defs := make(map[string]struct{})
	for _, rb := range direct {
		if rb.ScopeType == "system" && rb.RoleDefinitionID != "" && admit(rb.NotBefore, rb.ExpiresAt) {
			defs[rb.RoleDefinitionID] = struct{}{}
		}
	}
	groups, err := st.GetEffectiveGroups(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(groups) > 0 {
		principals := make([]store.PrincipalRef, 0, len(groups))
		for _, grpID := range groups {
			principals = append(principals, store.PrincipalRef{
				Type: store.RoleBindingPrincipalGroup,
				ID:   grpID,
			})
		}
		bindings, err := st.ListRoleBindingsForPrincipals(ctx, principals, []string{store.RoleScopeSystem}, nil)
		if err != nil {
			return nil, err
		}
		for _, rb := range bindings {
			if rb != nil && rb.RoleDefinitionID != "" && admit(rb.NotBefore, rb.ExpiresAt) {
				defs[rb.RoleDefinitionID] = struct{}{}
			}
		}
	}
	return defs, nil
}

// checkSelfServicePolicy enforces SEC-2 (a/b/c), PR3-V2-SEC-1 (group-inherited
// system role bindings), PQ1 (allow project/group role absorption), and PQ2
// (refuse non-authorized domain identity on source for domain_restricted Hubs).
func (s *Service) checkSelfServicePolicy(ctx context.Context, st store.Store, snap *store.UserMergeSnapshot) error {
	// PQ2: On a domain_restricted Hub, refuse self-service merge if source
	// holds any non-authorized-domain identity.
	if s.deps.IsDomainRestrictedHub() {
		emails := make([]string, 0, len(snap.SourceIdentities)+1)
		if em := NormalizeEmail(snap.Source.Email); em != "" {
			emails = append(emails, em)
		}
		for _, b := range snap.SourceIdentities {
			if b != nil && b.Provider == ProviderGoogle {
				if em := NormalizeEmail(b.Email); em != "" {
					emails = append(emails, em)
				}
			}
		}
		for _, em := range emails {
			if denial := s.deps.CheckTargetIdentityDomainPolicy(ctx, em); denial != "" {
				return ErrMergeDomainRestricted
			}
		}
	}

	// SEC-2 (a): Hub role escalation check.
	if userRoleRank(snap.Source.Role) > userRoleRank(snap.Target.Role) {
		return ErrMergePrivilegeEscalation
	}

	// SEC-2 (b): Un-synced or invited admin_emails on source when target is not admin.
	if snap.Target.Role != store.UserRoleAdmin {
		if s.deps.IsAdminEmail(NormalizeEmail(snap.Source.Email)) {
			return ErrMergePrivilegeEscalation
		}
		for _, b := range snap.SourceIdentities {
			if b != nil && b.Provider == ProviderGoogle && b.EmailVerified && s.deps.IsAdminEmail(NormalizeEmail(b.Email)) {
				return ErrMergePrivilegeEscalation
			}
		}
	}

	// SEC-2 (c) + PR3-V2-SEC-1: Extra direct OR group-inherited system-scoped role bindings on source.
	// Source is evaluated conservatively (all non-expired bindings, including future not_before);
	// target is restricted to currently active bindings only.
	now := s.deps.Now()
	srcSysDefs, err := s.collectEffectiveSystemRoleDefs(ctx, st, snap.Source.ID, snap.SourceRoleBindings, now, false)
	if err != nil {
		return err
	}
	if len(srcSysDefs) > 0 {
		tgtSysDefs, err := s.collectEffectiveSystemRoleDefs(ctx, st, snap.Target.ID, snap.TargetRoleBindings, now, true)
		if err != nil {
			return err
		}
		for defID := range srcSysDefs {
			if _, ok := tgtSysDefs[defID]; !ok {
				return ErrMergePrivilegeEscalation
			}
		}
	}

	return nil
}

func (s *Service) wouldPromoteAdmin(snap *store.UserMergeSnapshot) bool {
	if snap == nil || snap.Target == nil || snap.Target.Role == store.UserRoleAdmin {
		return false
	}
	if s.deps.IsAdminEmail(NormalizeEmail(snap.Source.Email)) {
		return true
	}
	for _, b := range snap.SourceIdentities {
		if b != nil && b.Provider == ProviderGoogle && b.EmailVerified && s.deps.IsAdminEmail(NormalizeEmail(b.Email)) {
			return true
		}
	}
	return false
}

func (s *Service) buildPreviewResponse(snap *store.UserMergeSnapshot, adminMode bool, now time.Time) MergePreviewResponse {
	keyConflicts := snap.KeyConflicts
	if keyConflicts == nil {
		keyConflicts = []store.UserMergeKeyConflict{}
	}
	singleRowConflicts := snap.SingleRowConflicts
	if singleRowConflicts == nil {
		singleRowConflicts = []store.UserMergeSingleRowConflict{}
	}
	defaults := make(map[string]string, len(keyConflicts))
	for _, c := range keyConflicts {
		defaults[c.Category+":"+c.Key] = c.DefaultResolution
	}
	resp := MergePreviewResponse{
		Source: MergeUserSummary{
			ID:          snap.Source.ID,
			Email:       snap.Source.Email,
			DisplayName: snap.Source.DisplayName,
			Role:        snap.Source.Role,
			Status:      snap.Source.Status,
		},
		Target: MergeUserSummary{
			ID:          snap.Target.ID,
			Email:       snap.Target.Email,
			DisplayName: snap.Target.DisplayName,
			Role:        snap.Target.Role,
			Status:      snap.Target.Status,
		},
		CountsByCategory:   snap.Counts,
		KeyConflicts:       keyConflicts,
		SingleRowConflicts: singleRowConflicts,
		RunningAgentIDs:    snap.SourceRunningAgentIDs,
		ResolutionDefaults: defaults,
		PreviewHash:        computePreviewHash(snap),
		ExpiresAt:          now.Add(MergePreviewTTL),
	}
	if adminMode {
		resp.AdminPromotionExpected = s.wouldPromoteAdmin(snap)
	}
	return resp
}

func (s *Service) requireSelfServiceMergeAllowed(ctx context.Context, w http.ResponseWriter) bool {
	allowed, err := s.deps.AllowSelfServiceMerge(ctx)
	if err != nil {
		apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError, "failed to verify self-service merge policy", nil)
		return false
	}
	if !allowed {
		apierr.WriteError(w, http.StatusForbidden, ErrCodeSelfServiceMergeDisabled, "self-service account merge is disabled by hub policy", nil)
		return false
	}
	return true
}

func writeMergeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrSelfServiceMergeDisabled):
		apierr.WriteError(w, http.StatusForbidden, ErrCodeSelfServiceMergeDisabled, "self-service account merge is disabled by hub policy", nil)
	case errors.Is(err, ErrMergeBlockedRunningAgents):
		apierr.WriteError(w, http.StatusConflict, ErrCodeMergeBlockedRunningAgents, "cannot merge while source user owns running agents; stop them first", nil)
	case errors.Is(err, ErrMergeFederationConflict):
		apierr.WriteError(w, http.StatusConflict, ErrCodeMergeFederationConflict, "both users hold federation bindings and cannot be merged", nil)
	case errors.Is(err, ErrStaleMergePreview):
		apierr.WriteError(w, http.StatusConflict, ErrCodeStaleMergePreview, "merge preview is stale; re-run preview and confirm", nil)
	case errors.Is(err, ErrMergePrivilegeEscalation):
		apierr.WriteError(w, http.StatusForbidden, ErrCodeMergePrivilegeEscalation, "self-service merge refused to prevent privilege escalation", nil)
	case errors.Is(err, ErrMergeDomainRestricted):
		apierr.WriteError(w, http.StatusForbidden, ErrCodeMergeDomainRestricted, "self-service merge is not allowed when source holds a non-authorized domain identity", nil)
	case errors.Is(err, ErrNoAccountToMerge):
		apierr.WriteError(w, http.StatusNotFound, ErrCodeNoAccountToMerge, "no existing profile found for that identity", nil)
	case errors.Is(err, ErrMergeSameUser):
		apierr.WriteError(w, http.StatusBadRequest, ErrCodeMergeSameUser, "source and target user IDs must differ", nil)
	case errors.Is(err, ErrMergeIneligibleUser):
		apierr.WriteError(w, http.StatusConflict, ErrCodeMergeIneligibleUser, "one or both users are not eligible for merge", nil)
	case errors.Is(err, ErrServiceAccountNotAllowed):
		apierr.WriteError(w, http.StatusForbidden, ErrCodeServiceAccountNotAllowed, "service account or reserved identities cannot be merged", nil)
	case errors.Is(err, ErrInvalidMergeTicket):
		apierr.WriteError(w, http.StatusBadRequest, ErrCodeInvalidMergeTicket, "invalid, expired, or already used merge ticket", nil)
	case errors.Is(err, ErrSessionRevoked):
		apierr.WriteError(w, http.StatusUnauthorized, ErrCodeSessionRevoked, "session or initiating identity is no longer valid", nil)
	default:
		apierr.WriteErrorFromErr(w, err, "")
	}
}

// HandleAdminMergePreview handles POST /api/v1/admin/users/merge/preview.
func (s *Service) HandleAdminMergePreview(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	setMergeResponseHeaders(w)
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if rejectCrossSiteMutation(w, r) {
		return
	}
	actor, ok := s.deps.RequireAdminMerge(w, r)
	if !ok {
		return
	}

	var req AdminMergePreviewRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxMergeBodyBytes)).Decode(&req); err != nil {
		apierr.BadRequest(w, "invalid request body")
		return
	}
	if req.SourceUserID == "" || req.TargetUserID == "" {
		apierr.BadRequest(w, "sourceUserId and targetUserId are required")
		return
	}

	ctx := r.Context()
	var snap *store.UserMergeSnapshot
	err := s.deps.Store().WithTx(ctx, func(tx store.Store) error {
		var inspectErr error
		snap, inspectErr = tx.InspectUserMergeState(ctx, req.SourceUserID, req.TargetUserID)
		if inspectErr != nil {
			return inspectErr
		}
		return s.validateMergeEligibility(ctx, tx, snap)
	})
	if err != nil {
		writeMergeError(w, err)
		return
	}

	now := s.deps.Now()
	resp := s.buildPreviewResponse(snap, true, now)
	if evt, err := auditevent.BuildUserMergePreviewedEvent(ctx, auditevent.UserIdentityEventInput{
		TargetUserID: req.TargetUserID,
		Principal:    auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: actor.ID()},
	}, auditevent.UserMergePreviewedPayload{
		SourceUserID:    req.SourceUserID,
		TargetUserID:    req.TargetUserID,
		Mode:            store.UserMergeModeAdmin,
		PreviewHash:     resp.PreviewHash,
		ConflictCount:   len(resp.KeyConflicts) + len(resp.SingleRowConflicts),
		LoginIdentityID: userLoginIdentityID(actor),
		LoginEmail:      userLoginEmail(actor),
	}); err == nil {
		s.deps.EmitAuditEvent(ctx, evt)
	}
	apierr.WriteJSON(w, http.StatusOK, resp)
}

// HandleAdminMergeCommit handles POST /api/v1/admin/users/merge/commit.
func (s *Service) HandleAdminMergeCommit(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	setMergeResponseHeaders(w)
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if rejectCrossSiteMutation(w, r) {
		return
	}
	actor, ok := s.deps.RequireAdminMerge(w, r)
	if !ok {
		return
	}

	now := s.deps.Now()
	if !s.runtime.ipLimiter.Allow(s.deps.ClientIP(r), now) || !s.runtime.userLimiter.Allow(actor.ID(), now) {
		apierr.WriteError(w, http.StatusTooManyRequests, ErrCodeRateLimitExceeded, "too many merge requests; please wait and retry", nil)
		return
	}

	var req AdminMergeCommitRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxMergeBodyBytes)).Decode(&req); err != nil {
		apierr.BadRequest(w, "invalid request body")
		return
	}
	if req.SourceUserID == "" || req.TargetUserID == "" || req.PreviewHash == "" {
		apierr.BadRequest(w, "sourceUserId, targetUserId, and previewHash are required")
		return
	}

	resp, err := s.commitMerge(r.Context(), actor, store.UserMergeModeAdmin, req.SourceUserID, req.TargetUserID, req.PreviewHash, req.ConflictResolutions, "")
	if err != nil {
		writeMergeError(w, err)
		return
	}
	apierr.WriteJSON(w, http.StatusOK, resp)
}

// HandleAdminListMerges handles GET /api/v1/admin/users/merges.
func (s *Service) HandleAdminListMerges(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	setMergeResponseHeaders(w)
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}
	if _, ok := s.deps.RequireAdminRead(w, r); !ok {
		return
	}
	opts := store.ListOptions{
		Cursor: r.URL.Query().Get("cursor"),
		Limit:  50,
	}
	if rawLim := r.URL.Query().Get("limit"); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= 200 {
			opts.Limit = n
		}
	}
	res, err := s.deps.Store().ListUserMerges(r.Context(), opts)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	merges := res.Items
	if merges == nil {
		merges = []store.UserMerge{}
	}
	apierr.WriteJSON(w, http.StatusOK, ListUserMergesResponse{
		Merges:     merges,
		NextCursor: res.NextCursor,
		TotalCount: res.TotalCount,
	})
}

// HandleSelfServiceMergeStart handles POST /api/v1/users/me/merge/start.
func (s *Service) HandleSelfServiceMergeStart(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	setMergeResponseHeaders(w)
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user, ok := s.deps.RequireSessionCaller(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if !s.requireSelfServiceMergeAllowed(ctx, w) {
		return
	}

	now := s.deps.Now()
	if !s.runtime.ipLimiter.Allow(s.deps.ClientIP(r), now) || !s.runtime.userLimiter.Allow(user.ID(), now) {
		apierr.WriteError(w, http.StatusTooManyRequests, ErrCodeRateLimitExceeded, "too many merge requests; please wait and retry", nil)
		return
	}

	var req SelfServiceMergeStartRequest
	if r.Body != nil {
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			apierr.BadRequest(w, "invalid request body")
			return
		}
	}
	redirectAfter := s.safeRedirectPath(req.RedirectAfter)
	if !s.requireStepUp(w, user, redirectAfter) {
		return
	}

	liveUser, err := s.deps.Store().GetUser(ctx, user.ID())
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if liveUser == nil || liveUser.Status != store.UserStatusActive || !liveUser.IsHumanKind() || s.deps.IsReservedIdentity(liveUser.Email) {
		apierr.Forbidden(w)
		return
	}

	state, err := randomURLSafeToken(32)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	csrfToken, err := randomURLSafeToken(32)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	nonce, err := randomURLSafeToken(32)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	pkceVerifier, err := randomURLSafeToken(32)
	if err != nil {
		apierr.InternalError(w)
		return
	}
	codeChallenge := pkceChallengeS256(pkceVerifier)

	callbackURL := strings.TrimRight(s.deps.WebBaseURL(), "/") + "/auth/merge/callback/google"
	authURL, err := s.deps.BuildGoogleLinkAuthURL(callbackURL, state, nonce, codeChallenge)
	if err != nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, ErrCodeOAuthNotConfigured, "Google OAuth is not configured for account merge", nil)
		return
	}

	_, _ = s.deps.Store().DeleteExpiredIdentityLinkChallenges(ctx, now)

	challenge := &store.IdentityLinkChallenge{
		StateHash:            sha256Hex(state),
		CSRFCookieHash:       sha256Hex(csrfToken),
		UserID:               liveUser.ID,
		InitiatingIdentityID: userLoginIdentityID(user),
		SessionGeneration:    liveUser.SessionGeneration,
		Purpose:              store.IdentityLinkPurposeMergeVerify,
		Provider:             ProviderGoogle,
		Nonce:                nonce,
		PKCEVerifier:         pkceVerifier,
		RedirectAfter:        redirectAfter,
		ExpiresAt:            now.Add(LinkChallengeTTL),
	}
	if err := s.deps.Store().CreateIdentityLinkChallenge(ctx, challenge); err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     MergeCSRFCookieName,
		Value:    csrfToken,
		Path:     MergeCSRFCookiePath,
		MaxAge:   int(LinkChallengeTTL.Seconds()),
		HttpOnly: true,
		Secure:   s.deps.CookieSecure(r),
		SameSite: http.SameSiteLaxMode,
	})
	apierr.WriteJSON(w, http.StatusOK, SelfServiceMergeStartResponse{AuthorizeURL: authURL})
}

// HandleSelfServiceMergeCallback handles GET /auth/merge/callback/google on the WebServer.
func (s *Service) HandleSelfServiceMergeCallback(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	setMergeResponseHeaders(w)
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}

	defer func() {
		http.SetCookie(w, &http.Cookie{
			Name:     MergeCSRFCookieName,
			Value:    "",
			Path:     MergeCSRFCookiePath,
			MaxAge:   -1,
			HttpOnly: true,
			Secure:   s.deps.CookieSecure(r),
			SameSite: http.SameSiteLaxMode,
		})
	}()

	now := s.deps.Now()
	if !s.runtime.ipLimiter.Allow(s.deps.ClientIP(r), now) {
		s.redirectMergeError(w, r, DefaultRedirectAfter, ErrCodeRateLimitExceeded)
		return
	}

	sessUser, ok := s.deps.ActiveWebSessionUser(r)
	if !ok || sessUser.UserID == "" {
		http.Redirect(w, r, "/login?error=session_required", http.StatusFound)
		return
	}
	if !s.runtime.userLimiter.Allow(sessUser.UserID, now) {
		s.redirectMergeError(w, r, DefaultRedirectAfter, ErrCodeRateLimitExceeded)
		return
	}

	q := r.URL.Query()
	if q.Get("error") != "" {
		s.redirectMergeError(w, r, DefaultRedirectAfter, ErrCodeOAuthDenied)
		return
	}
	code := q.Get("code")
	state := q.Get("state")
	csrfCookie, cookieErr := r.Cookie(MergeCSRFCookieName)
	if code == "" || state == "" || cookieErr != nil || csrfCookie == nil || csrfCookie.Value == "" {
		s.redirectMergeError(w, r, DefaultRedirectAfter, ErrCodeInvalidState)
		return
	}

	redirectAfter, ticketID, mergeErr := s.CompleteMergeVerify(r.Context(), sessUser, code, state, csrfCookie.Value)
	if mergeErr != nil {
		s.redirectMergeError(w, r, redirectAfter, mapMergeErrorCode(mergeErr))
		return
	}

	u, err := url.Parse(s.safeRedirectPath(redirectAfter))
	if err != nil {
		http.Redirect(w, r, DefaultRedirectAfter+"?merge_ticket="+url.QueryEscape(ticketID), http.StatusFound)
		return
	}
	params := u.Query()
	params.Set("merge_ticket", ticketID)
	u.RawQuery = params.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

// CompleteMergeVerify verifies the single-use merge_verify challenge, checks
// live allow_self_service_merge, verifies the initiating identity still exists,
// exchanges the PKCE code, verifies Google's OIDC id_token + nonce, resolves
// the source profile, enforces eligibility + SEC-2 + PR3-V2-SEC-1 + PQ2, and
// issues a 10m single-use verified merge ticket.
func (s *Service) CompleteMergeVerify(ctx context.Context, sessUser SessionUser, code, state, csrfToken string) (string, string, error) {
	allowed, allowErr := s.deps.AllowSelfServiceMerge(ctx)
	if allowErr != nil {
		return DefaultRedirectAfter, "", allowErr
	}
	if !allowed {
		return DefaultRedirectAfter, "", ErrSelfServiceMergeDisabled
	}

	now := s.deps.Now()
	ch, err := s.deps.Store().ConsumeIdentityLinkChallenge(
		ctx,
		sha256Hex(state),
		sha256Hex(csrfToken),
		sessUser.UserID,
		store.IdentityLinkPurposeMergeVerify,
		now,
	)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return DefaultRedirectAfter, "", ErrInvalidState
		}
		return DefaultRedirectAfter, "", err
	}
	redirectAfter := s.safeRedirectPath(ch.RedirectAfter)

	liveUser, err := s.deps.Store().GetUser(ctx, sessUser.UserID)
	if err != nil {
		return redirectAfter, "", err
	}
	if liveUser == nil || liveUser.Status != store.UserStatusActive || !liveUser.IsHumanKind() {
		return redirectAfter, "", ErrSessionRevoked
	}
	if liveUser.SessionGeneration != ch.SessionGeneration {
		return redirectAfter, "", ErrSessionRevoked
	}
	initID := ch.InitiatingIdentityID
	if initID == "" {
		initID = sessUser.LoginIdentityID
	}
	if err := verifyInitiatingIdentityExists(ctx, s.deps.Store(), initID, sessUser.UserID); err != nil {
		return redirectAfter, "", err
	}

	callbackURL := strings.TrimRight(s.deps.WebBaseURL(), "/") + "/auth/merge/callback/google"
	idToken, clientID, err := s.deps.ExchangeGoogleCodeWithPKCE(ctx, code, callbackURL, ch.PKCEVerifier)
	if err != nil {
		return redirectAfter, "", fmt.Errorf("%s: %w", ErrCodeOAuthExchangeFailed, err)
	}
	validated, err := s.deps.ValidateGoogleIDToken(ctx, idToken, []string{clientID})
	if err != nil {
		if errors.Is(err, googleid.ErrGoogleUnverifiedEmail) {
			return redirectAfter, "", ErrUnverifiedEmail
		}
		return redirectAfter, "", fmt.Errorf("%s: %w", ErrCodeOAuthExchangeFailed, err)
	}
	if !validated.EmailVerified {
		return redirectAfter, "", ErrUnverifiedEmail
	}
	if ch.Nonce == "" || subtle.ConstantTimeCompare([]byte(validated.Nonce), []byte(ch.Nonce)) != 1 {
		return redirectAfter, "", ErrInvalidNonce
	}

	sourceEmail := NormalizeEmail(validated.Email)
	if sourceEmail == "" {
		return redirectAfter, "", ErrUnverifiedEmail
	}
	if validated.IsServiceAccount || googleid.IsGoogleServiceAccount(sourceEmail) {
		return redirectAfter, "", ErrServiceAccountNotAllowed
	}
	if s.deps.IsReservedIdentity(sourceEmail) {
		return redirectAfter, "", ErrReservedIdentity
	}

	// Resolve source Scion profile: subject-first, then email fallback for legacy accounts.
	var sourceUserID string
	if binding, bErr := s.deps.Store().GetExternalIdentity(ctx, ProviderGoogle, googleid.GoogleCanonicalIssuer, validated.Subject); bErr == nil && binding != nil {
		sourceUserID = binding.UserID
	} else if !errors.Is(bErr, store.ErrNotFound) {
		return redirectAfter, "", bErr
	} else {
		u, uErr := ResolveUserByEmail(ctx, s.deps.Store(), sourceEmail)
		if uErr != nil {
			if errors.Is(uErr, store.ErrNotFound) {
				return redirectAfter, "", ErrNoAccountToMerge
			}
			return redirectAfter, "", uErr
		}
		sourceUserID = u.ID
	}

	if sourceUserID == sessUser.UserID {
		return redirectAfter, "", ErrMergeSameUser
	}

	snap, err := s.deps.Store().InspectUserMergeState(ctx, sourceUserID, sessUser.UserID)
	if err != nil {
		return redirectAfter, "", err
	}
	if err := s.validateMergeEligibility(ctx, s.deps.Store(), snap); err != nil {
		return redirectAfter, "", err
	}
	if err := s.checkSelfServicePolicy(ctx, s.deps.Store(), snap); err != nil {
		return redirectAfter, "", err
	}

	// Re-check live setting right before persisting the ticket (PR3-V2-SEC-3).
	if allowed, allowErr := s.deps.AllowSelfServiceMerge(ctx); allowErr != nil {
		return redirectAfter, "", allowErr
	} else if !allowed {
		return redirectAfter, "", ErrSelfServiceMergeDisabled
	}

	if err := s.deps.Store().SetIdentityLinkChallengeTicket(ctx, ch.ID, sessUser.UserID, sourceUserID, validated.Subject, now.Add(MergeTicketTTL)); err != nil {
		return redirectAfter, "", err
	}
	return redirectAfter, ch.ID, nil
}

// HandleSelfServiceMergePreview handles POST /api/v1/users/me/merge/preview (PR3-SEC-6).
func (s *Service) HandleSelfServiceMergePreview(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	setMergeResponseHeaders(w)
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user, ok := s.deps.RequireSessionCaller(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if !s.requireSelfServiceMergeAllowed(ctx, w) {
		return
	}

	now := s.deps.Now()
	if !s.runtime.ipLimiter.Allow(s.deps.ClientIP(r), now) || !s.runtime.userLimiter.Allow(user.ID(), now) {
		apierr.WriteError(w, http.StatusTooManyRequests, ErrCodeRateLimitExceeded, "too many merge requests; please wait and retry", nil)
		return
	}

	var req SelfServiceMergePreviewRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		apierr.BadRequest(w, "invalid request body")
		return
	}
	if req.TicketID == "" {
		apierr.BadRequest(w, "ticketId is required")
		return
	}

	ticket, err := s.deps.Store().GetIdentityLinkChallengeTicket(ctx, req.TicketID, user.ID(), now)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeMergeError(w, ErrInvalidMergeTicket)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	var snap *store.UserMergeSnapshot
	err = s.deps.Store().WithTx(ctx, func(tx store.Store) error {
		liveUser, uErr := tx.GetUser(ctx, user.ID())
		if uErr != nil {
			return uErr
		}
		if liveUser.SessionGeneration != ticket.SessionGeneration {
			return ErrSessionRevoked
		}
		initID := ticket.InitiatingIdentityID
		if initID == "" {
			initID = userLoginIdentityID(user)
		}
		if err := verifyInitiatingIdentityExists(ctx, tx, initID, user.ID()); err != nil {
			return err
		}
		var inspectErr error
		snap, inspectErr = tx.InspectUserMergeState(ctx, ticket.VerifiedSourceUserID, user.ID())
		if inspectErr != nil {
			return inspectErr
		}
		if err := s.validateMergeEligibility(ctx, tx, snap); err != nil {
			return err
		}
		return s.checkSelfServicePolicy(ctx, tx, snap)
	})
	if err != nil {
		writeMergeError(w, err)
		return
	}

	resp := s.buildPreviewResponse(snap, false, now)
	if evt, err := auditevent.BuildUserMergePreviewedEvent(ctx, auditevent.UserIdentityEventInput{
		TargetUserID: user.ID(),
		Principal:    auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: user.ID()},
	}, auditevent.UserMergePreviewedPayload{
		SourceUserID:    ticket.VerifiedSourceUserID,
		TargetUserID:    user.ID(),
		Mode:            store.UserMergeModeSelfService,
		PreviewHash:     resp.PreviewHash,
		ConflictCount:   len(resp.KeyConflicts) + len(resp.SingleRowConflicts),
		LoginIdentityID: userLoginIdentityID(user),
		LoginEmail:      userLoginEmail(user),
	}); err == nil {
		s.deps.EmitAuditEvent(ctx, evt)
	}
	apierr.WriteJSON(w, http.StatusOK, resp)
}

// HandleSelfServiceMergeCommit handles POST /api/v1/users/me/merge/commit.
func (s *Service) HandleSelfServiceMergeCommit(w http.ResponseWriter, r *http.Request) {
	if !s.requireExperiment(w) {
		return
	}
	setMergeResponseHeaders(w)
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if rejectCrossSiteMutation(w, r) {
		return
	}
	user, ok := s.deps.RequireSessionCaller(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	if !s.requireSelfServiceMergeAllowed(ctx, w) {
		return
	}

	now := s.deps.Now()
	if !s.runtime.ipLimiter.Allow(s.deps.ClientIP(r), now) || !s.runtime.userLimiter.Allow(user.ID(), now) {
		apierr.WriteError(w, http.StatusTooManyRequests, ErrCodeRateLimitExceeded, "too many merge requests; please wait and retry", nil)
		return
	}

	var req SelfServiceMergeCommitRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxMergeBodyBytes)).Decode(&req); err != nil {
		apierr.BadRequest(w, "invalid request body")
		return
	}
	if req.TicketID == "" || req.PreviewHash == "" {
		apierr.BadRequest(w, "ticketId and previewHash are required")
		return
	}
	if !s.requireStepUp(w, user, DefaultRedirectAfter) {
		return
	}

	// Pre-read ticket to obtain sourceUserID for deterministic dual-lock ordering.
	ticket, err := s.deps.Store().GetIdentityLinkChallengeTicket(ctx, req.TicketID, user.ID(), now)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeMergeError(w, ErrInvalidMergeTicket)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	resp, err := s.commitMerge(ctx, user, store.UserMergeModeSelfService, ticket.VerifiedSourceUserID, user.ID(), req.PreviewHash, req.ConflictResolutions, req.TicketID)
	if err != nil {
		writeMergeError(w, err)
		return
	}
	apierr.WriteJSON(w, http.StatusOK, resp)
}

func (s *Service) commitMerge(
	ctx context.Context,
	actor principal.UserIdentity,
	mode string,
	sourceUserID, targetUserID, expectedPreviewHash string,
	conflictResolutions map[string]string,
	ticketID string,
) (*MergeCommitResponse, error) {
	now := s.deps.Now()
	presenceProjects := s.deps.SnapshotPresenceProjects(ctx, sourceUserID)
	var (
		mergeRec      *store.UserMerge
		execRes       *store.UserMergeExecResult
		conflictCount int
		adminPromoted bool
	)

	err := s.deps.Store().WithTx(ctx, func(tx store.Store) error {
		if err := lockUsersOrdered(ctx, tx, sourceUserID, targetUserID); err != nil {
			return err
		}

		if mode == store.UserMergeModeSelfService {
			// Re-check live DB allow_self_service_merge inside the commit lock using tx.
			allowed, allowErr := AllowSelfServiceMergeFromStore(ctx, tx)
			if allowErr != nil {
				return allowErr
			}
			if !allowed {
				return ErrSelfServiceMergeDisabled
			}
			ticket, tErr := tx.ConsumeIdentityLinkChallengeTicket(ctx, ticketID, targetUserID, now)
			if tErr != nil {
				if errors.Is(tErr, store.ErrNotFound) {
					return ErrInvalidMergeTicket
				}
				return tErr
			}
			if ticket.VerifiedSourceUserID != sourceUserID {
				return ErrInvalidMergeTicket
			}
			liveTarget, uErr := tx.GetUser(ctx, targetUserID)
			if uErr != nil {
				return uErr
			}
			if liveTarget.SessionGeneration != ticket.SessionGeneration {
				return ErrSessionRevoked
			}
			initID := ticket.InitiatingIdentityID
			if initID == "" {
				initID = userLoginIdentityID(actor)
			}
			if err := verifyInitiatingIdentityExists(ctx, tx, initID, targetUserID); err != nil {
				return err
			}
		}

		snap, err := tx.InspectUserMergeState(ctx, sourceUserID, targetUserID)
		if err != nil {
			return err
		}
		if err := s.validateMergeEligibility(ctx, tx, snap); err != nil {
			return err
		}
		if len(snap.SourceRunningAgentIDs) > 0 {
			return ErrMergeBlockedRunningAgents
		}
		if mode == store.UserMergeModeSelfService {
			if err := s.checkSelfServicePolicy(ctx, tx, snap); err != nil {
				return err
			}
		}

		liveHash := computePreviewHash(snap)
		if subtle.ConstantTimeCompare([]byte(liveHash), []byte(expectedPreviewHash)) != 1 {
			return ErrStaleMergePreview
		}
		conflictCount = len(snap.KeyConflicts) + len(snap.SingleRowConflicts)

		mergedPrefs := mergePreferencesDisplayAllowlist(snap.Target.Preferences, snap.Source.Preferences)

		execRes, err = tx.ExecuteUserMergeTx(ctx, store.UserMergeExecParams{
			SourceUserID:        sourceUserID,
			TargetUserID:        targetUserID,
			ConflictResolutions: conflictResolutions,
			MergedPreferences:   mergedPrefs,
		})
		if err != nil {
			return err
		}

		// PQ4: Admin merge runs SyncUserAdminRoleTx inside the commit transaction.
		if mode == store.UserMergeModeAdmin {
			wasAdmin := snap.Target.Role == store.UserRoleAdmin
			reloadedTarget, gErr := tx.GetUser(ctx, targetUserID)
			if gErr != nil {
				return gErr
			}
			if _, syncErr := s.deps.SyncUserAdminRoleTx(ctx, tx, reloadedTarget); syncErr != nil {
				return syncErr
			}
			if !wasAdmin && reloadedTarget.Role == store.UserRoleAdmin {
				adminPromoted = true
			}
		}

		manifestBytes, mErr := json.Marshal(execRes)
		if mErr != nil {
			return mErr
		}
		mergeRec = &store.UserMerge{
			ID:                    uuid.NewString(),
			SourceUserID:          sourceUserID,
			TargetUserID:          targetUserID,
			InitiatedByUserID:     actor.ID(),
			InitiatedByIdentityID: userLoginIdentityID(actor),
			Mode:                  mode,
			Status:                store.UserMergeStatusCompleted,
			SourceEmailSnapshot:   NormalizeEmail(snap.Source.Email),
			TargetEmailSnapshot:   NormalizeEmail(snap.Target.Email),
			PreviewHash:           liveHash,
			ManifestJSON:          string(manifestBytes),
			MergedAt:              now,
		}
		return tx.CreateUserMerge(ctx, mergeRec)
	})
	if err != nil {
		return nil, err
	}

	// Post-commit cleanup & stream invalidation (PR3-SEC-1, PR3-SEC-3, PR3-SEC-5, SEC-4).
	s.deps.CleanupMergedSourcePostCommit(ctx, sourceUserID, execRes.DroppedSecretKeys)
	s.deps.PublishUserMerged(sourceUserID)
	s.deps.PublishPresenceOffline(sourceUserID, presenceProjects)
	s.deps.PublishConduitAuthzChanged(sourceUserID)
	s.deps.InvalidatePooledGroupCacheForUser(sourceUserID)
	s.deps.InvalidatePooledGroupCacheForUser(targetUserID)

	if evt, err := auditevent.BuildUserMergeCommittedEvent(ctx, auditevent.UserIdentityEventInput{
		TargetUserID: targetUserID,
		Principal:    auditevent.IdentityRef{Kind: auditevent.IdentityUser, ID: actor.ID()},
	}, auditevent.UserMergeCommittedPayload{
		MergeID:         mergeRec.ID,
		SourceUserID:    sourceUserID,
		TargetUserID:    targetUserID,
		Mode:            mode,
		PreviewHash:     mergeRec.PreviewHash,
		ConflictCount:   conflictCount,
		AdminPromoted:   adminPromoted,
		LoginIdentityID: userLoginIdentityID(actor),
		LoginEmail:      userLoginEmail(actor),
	}); err == nil {
		s.deps.EmitAuditEvent(ctx, evt)
	}

	return &MergeCommitResponse{
		MergeID:       mergeRec.ID,
		SourceUserID:  sourceUserID,
		TargetUserID:  targetUserID,
		Mode:          mode,
		PreviewHash:   mergeRec.PreviewHash,
		AdminPromoted: adminPromoted,
		Manifest:      execRes,
		MergedAt:      mergeRec.MergedAt,
	}, nil
}

func (s *Service) redirectMergeError(w http.ResponseWriter, r *http.Request, redirectAfter, errCode string) {
	u, err := url.Parse(s.safeRedirectPath(redirectAfter))
	if err != nil {
		http.Redirect(w, r, DefaultRedirectAfter+"?merge_error="+url.QueryEscape(errCode), http.StatusFound)
		return
	}
	q := u.Query()
	q.Set("merge_error", errCode)
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func mapMergeErrorCode(err error) string {
	switch {
	case errors.Is(err, ErrSelfServiceMergeDisabled):
		return ErrCodeSelfServiceMergeDisabled
	case errors.Is(err, ErrMergePrivilegeEscalation):
		return ErrCodeMergePrivilegeEscalation
	case errors.Is(err, ErrMergeDomainRestricted):
		return ErrCodeMergeDomainRestricted
	case errors.Is(err, ErrNoAccountToMerge):
		return ErrCodeNoAccountToMerge
	case errors.Is(err, ErrMergeSameUser):
		return ErrCodeMergeSameUser
	case errors.Is(err, ErrMergeIneligibleUser):
		return ErrCodeMergeIneligibleUser
	case errors.Is(err, ErrMergeFederationConflict):
		return ErrCodeMergeFederationConflict
	case errors.Is(err, ErrInvalidNonce):
		return ErrCodeInvalidNonce
	case errors.Is(err, ErrUnverifiedEmail):
		return ErrCodeUnverifiedEmail
	case errors.Is(err, ErrServiceAccountNotAllowed):
		return ErrCodeServiceAccountNotAllowed
	case errors.Is(err, ErrReservedIdentity):
		return ErrCodeReservedIdentity
	case errors.Is(err, ErrSessionRevoked):
		return ErrCodeSessionRevoked
	case errors.Is(err, ErrInvalidState):
		return ErrCodeInvalidState
	default:
		return ErrCodeOAuthExchangeFailed
	}
}
