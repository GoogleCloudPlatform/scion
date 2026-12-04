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

package scimserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const (
	scimStorePageSize = 500
	scimMaxScanPages  = 10000
)

var (
	errSCIMNotFound           = errors.New("scim resource not found")
	errSCIMUniqueness         = errors.New("scim resource uniqueness conflict")
	errSCIMDeleting           = errors.New("scim resource deletion in progress")
	errSCIMPrivilegedRefused  = errors.New("scim operation refused on privileged or reserved account")
	errSCIMReactivateAdmin    = errors.New("reactivating a privileged user requires an interactive super-admin")
	errSCIMEmailChangeAdmin   = errors.New("cannot change email of a privileged user via SCIM")
	errSCIMReservedEmail      = errors.New("email address is reserved or managed outside SCIM")
	errSCIMUnauthorizedDomain = errors.New("email domain is not authorized for this hub")
)

func (h *SCIMHandlers) scimProvisionRole() string {
	role := h.d.DefaultUserRole()
	if role == store.UserRoleViewer {
		return store.UserRoleViewer
	}
	return store.UserRoleMember
}

func isSCIMVisibleUser(u *store.User) bool {
	return u != nil && u.IsHumanKind() && u.ID != principal.DevUserID
}

func (h *SCIMHandlers) isTransportIdentity(email string) bool {
	norm := strings.ToLower(strings.TrimSpace(email))
	if norm == "" {
		return false
	}
	return h.d.IsTransportIdentity(norm)
}

func (h *SCIMHandlers) isReservedTransportOrTestEmail(email string) bool {
	norm := strings.ToLower(strings.TrimSpace(email))
	if norm == "" {
		return false
	}
	return h.isTransportIdentity(norm) ||
		store.IsReservedTestIdentityEmail(norm) ||
		store.IsFederatedSyntheticEmail(norm)
}

func (h *SCIMHandlers) isReservedOrPrivilegedEmail(email string) bool {
	norm := strings.ToLower(strings.TrimSpace(email))
	if norm == "" {
		return false
	}
	return h.d.IsAdminEmail(norm) || h.isReservedTransportOrTestEmail(norm)
}

func (h *SCIMHandlers) isPrivilegedUser(ctx context.Context, st store.Store, u *store.User) (bool, error) {
	if u.Role == store.UserRoleAdmin || h.d.IsAdminEmail(u.Email) {
		return true, nil
	}
	return h.d.UserHoldsSystemRoleBinding(ctx, st, u)
}

func (h *SCIMHandlers) buildSCIMUserWithGroups(u *store.User, groups []scim.Member) scim.User {
	active := u.Status == store.UserStatusActive
	scimBase := h.scimBaseURL()

	lastMod := u.Created
	if u.Updated != nil && !u.Updated.IsZero() {
		lastMod = *u.Updated
	}

	return scim.User{
		Schemas:     []string{scim.SchemaCoreUser},
		ID:          u.ID,
		ExternalID:  u.SCIMExternalID,
		UserName:    u.Email,
		DisplayName: u.DisplayName,
		Active:      &active,
		Emails: []scim.Email{
			{
				Value:   u.Email,
				Type:    "work",
				Primary: true,
			},
		},
		Groups: groups,
		Meta: &scim.Meta{
			ResourceType: "User",
			Created:      u.Created.UTC().Format(time.RFC3339),
			LastModified: lastMod.UTC().Format(time.RFC3339),
			Location:     scim.BuildLocation(scimBase, "Users", u.ID),
		},
	}
}

// loadSCIMUserGroupsMap resolves SCIM-eligible direct groups for a batch of
// users using a single batched GetGroupsByIDs store call rather than per-group
// GetGroup queries.
func (h *SCIMHandlers) loadSCIMUserGroupsMap(ctx context.Context, st store.Store, users []store.User) (map[string][]scim.Member, error) {
	if len(users) == 0 {
		return nil, nil
	}
	membershipsByUser := make(map[string][]store.GroupMember, len(users))
	uniqueGroupIDs := make([]string, 0)
	seenGroupIDs := make(map[string]struct{})
	for i := range users {
		uid := users[i].ID
		ms, err := st.GetUserGroups(ctx, uid)
		if err != nil {
			return nil, err
		}
		if len(ms) == 0 {
			continue
		}
		membershipsByUser[uid] = ms
		for _, m := range ms {
			if _, seen := seenGroupIDs[m.GroupID]; !seen {
				seenGroupIDs[m.GroupID] = struct{}{}
				uniqueGroupIDs = append(uniqueGroupIDs, m.GroupID)
			}
		}
	}
	if len(uniqueGroupIDs) == 0 {
		return nil, nil
	}

	groupRows, err := st.GetGroupsByIDs(ctx, uniqueGroupIDs)
	if err != nil {
		return nil, err
	}
	eligibleByID := make(map[string]store.Group, len(groupRows))
	for i := range groupRows {
		if isSCIMEligibleGroup(&groupRows[i]) {
			eligibleByID[groupRows[i].ID] = groupRows[i]
		}
	}

	scimBase := h.scimBaseURL()
	out := make(map[string][]scim.Member, len(membershipsByUser))
	for uid, ms := range membershipsByUser {
		groups := make([]scim.Member, 0, len(ms))
		for _, m := range ms {
			g, ok := eligibleByID[m.GroupID]
			if !ok {
				continue
			}
			groups = append(groups, scim.Member{
				Value:   g.ID,
				Ref:     scim.BuildLocation(scimBase, "Groups", g.ID),
				Display: g.Name,
				Type:    "direct",
			})
		}
		if len(groups) > 0 {
			out[uid] = groups
		}
	}
	return out, nil
}

func (h *SCIMHandlers) buildSCIMUser(ctx context.Context, st store.Store, u *store.User, includeGroups bool) (scim.User, error) {
	var groups []scim.Member
	if includeGroups {
		groupsMap, err := h.loadSCIMUserGroupsMap(ctx, st, []store.User{*u})
		if err != nil {
			return scim.User{}, err
		}
		groups = groupsMap[u.ID]
	}
	return h.buildSCIMUserWithGroups(u, groups), nil
}

// HandleListUsers handles GET /scim/v2/Users.
func (h *SCIMHandlers) HandleListUsers(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	ctx := r.Context()
	q := r.URL.Query()

	page, perr := scim.ParsePagination(q)
	if perr != nil {
		scim.WriteError(w, perr)
		return
	}
	sel := scim.ParseAttributeSelection(q)

	var filterExpr scim.FilterExpr
	if rawFilter := strings.TrimSpace(q.Get("filter")); rawFilter != "" {
		var fErr *scim.ProtocolError
		filterExpr, fErr = scim.ParseFilter(rawFilter)
		if fErr != nil {
			scim.WriteError(w, fErr)
			return
		}
		if vErr := ValidateUserFilter(filterExpr); vErr != nil {
			scim.WriteError(w, vErr)
			return
		}
	}

	st := h.d.Store()
	needGroupsForFilter := FilterReferencesAttr(filterExpr, "groups")
	needGroupsForResp := sel.Includes("groups")

	var matched []store.User

	// Fast path for indexed single-attribute equality filters (Entra/Okta/Google
	// lookup by userName, emails.value, or externalId).
	if kind, val, ok := ExtractSimpleUserEqFilter(filterExpr); ok && val != "" && strings.TrimSpace(val) == val {
		var u *store.User
		var err error
		switch kind {
		case "externalId":
			u, err = st.GetUserBySCIMExternalID(ctx, val)
		case "email":
			u, err = st.GetUserByEmail(ctx, val)
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to query users"})
			return
		}
		if isSCIMVisibleUser(u) {
			candidate, err := h.buildSCIMUser(ctx, st, u, needGroupsForFilter)
			if err != nil {
				scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load user attributes"})
				return
			}
			okMatch, fErr := EvaluateUserFilter(filterExpr, candidate)
			if fErr != nil {
				scim.WriteError(w, fErr)
				return
			}
			if okMatch {
				matched = append(matched, *u)
			}
		}
	} else {
		cursor := ""
		seenUserIDs := make(map[string]struct{})
		for i := 0; i < scimMaxScanPages; i++ {
			res, err := st.ListUsers(ctx, store.UserFilter{}, store.ListOptions{
				Limit:          scimStorePageSize,
				Cursor:         cursor,
				SkipTotalCount: true,
			})
			if err != nil {
				scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to list users"})
				return
			}

			visiblePage := make([]store.User, 0, len(res.Items))
			for idx := range res.Items {
				u := res.Items[idx]
				if _, dup := seenUserIDs[u.ID]; dup {
					continue
				}
				seenUserIDs[u.ID] = struct{}{}
				if !isSCIMVisibleUser(&u) {
					continue
				}
				visiblePage = append(visiblePage, u)
			}

			var pageGroups map[string][]scim.Member
			if filterExpr != nil && needGroupsForFilter && len(visiblePage) > 0 {
				pageGroups, err = h.loadSCIMUserGroupsMap(ctx, st, visiblePage)
				if err != nil {
					scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load user attributes"})
					return
				}
			}

			for idx := range visiblePage {
				u := visiblePage[idx]
				if filterExpr != nil {
					candidate := h.buildSCIMUserWithGroups(&u, pageGroups[u.ID])
					okMatch, fErr := EvaluateUserFilter(filterExpr, candidate)
					if fErr != nil {
						scim.WriteError(w, fErr)
						return
					}
					if !okMatch {
						continue
					}
				}
				matched = append(matched, u)
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
	}

	total := len(matched)
	offset := page.Offset()
	var slice []store.User
	if page.Count > 0 && offset < total {
		end := offset + page.Count
		if end > total {
			end = total
		}
		slice = matched[offset:end]
	}

	var respGroups map[string][]scim.Member
	if needGroupsForResp && len(slice) > 0 {
		var err error
		respGroups, err = h.loadSCIMUserGroupsMap(ctx, st, slice)
		if err != nil {
			scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to build user response"})
			return
		}
	}

	resources := make([]map[string]any, 0, len(slice))
	for idx := range slice {
		u := slice[idx]
		scimUser := h.buildSCIMUserWithGroups(&u, respGroups[u.ID])
		resources = append(resources, scim.ProjectUser(scimUser, sel))
	}

	scim.WriteJSON(w, http.StatusOK, scim.NewListResponse(resources, total, page.StartIndex))
}

// HandleGetUser handles GET /scim/v2/Users/{id}.
func (h *SCIMHandlers) HandleGetUser(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	ctx := r.Context()
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "user not found"})
		return
	}
	sel := scim.ParseAttributeSelection(r.URL.Query())
	st := h.d.Store()

	u, err := st.GetUser(ctx, id)
	if errors.Is(err, store.ErrNotFound) || !isSCIMVisibleUser(u) {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "user not found"})
		return
	}
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load user"})
		return
	}

	scimUser, err := h.buildSCIMUser(ctx, st, u, sel.Includes("groups"))
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to build user response"})
		return
	}
	scim.WriteJSON(w, http.StatusOK, scim.ProjectUser(scimUser, sel))
}

// HandleCreateUser handles POST /scim/v2/Users.
func (h *SCIMHandlers) HandleCreateUser(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	if perr := scim.ValidateContentType(r); perr != nil {
		scim.WriteError(w, perr)
		return
	}
	var req scim.User
	if perr := scim.DecodeJSON(w, r, &req, scim.MaxBodyBytes); perr != nil {
		scim.WriteError(w, perr)
		return
	}

	email := req.PrimaryEmail()
	if email == "" {
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: scim.ScimTypeInvalidValue,
			Detail:   "a valid email address is required in emails or userName",
		})
		return
	}
	if h.isTransportIdentity(email) || h.isReservedOrPrivilegedEmail(email) {
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusForbidden,
			Detail: errSCIMReservedEmail.Error(),
		})
		return
	}
	if !h.d.IsEmailDomainAuthorized(email) {
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: scim.ScimTypeInvalidValue,
			Detail:   errSCIMUnauthorizedDomain.Error(),
		})
		return
	}

	displayName := req.EffectiveDisplayName()
	if displayName == "" {
		displayName = email
	}
	var extID string
	if ptr := scim.NormalizeExternalID(req.ExternalID); ptr != nil {
		extID = *ptr
	}

	status := store.UserStatusActive
	if !req.IsActive() {
		status = store.UserStatusSuspended
	}

	role := h.scimProvisionRole()

	ctx := r.Context()
	now := h.nowUTC()
	st := h.d.Store()

	newUser := &store.User{
		ID:             uuid.NewString(),
		Email:          email,
		DisplayName:    displayName,
		Role:           role,
		Status:         status,
		Kind:           store.UserKindHuman,
		SCIMExternalID: extID,
		SCIMManaged:    true,
		Created:        now,
	}

	err := st.WithTx(ctx, func(tx store.Store) error {
		if existing, err := tx.GetUserByEmail(ctx, email); err == nil && existing != nil {
			return errSCIMUniqueness
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("check user email uniqueness: %w", err)
		}
		if extID != "" {
			if existing, err := tx.GetUserBySCIMExternalID(ctx, extID); err == nil && existing != nil {
				return errSCIMUniqueness
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("check user externalId uniqueness: %w", err)
			}
		}

		if err := tx.CreateUser(ctx, newUser); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return errSCIMUniqueness
			}
			return fmt.Errorf("create user: %w", err)
		}
		if err := h.d.ApplyDefaultUserRoleGrantsTx(ctx, tx, newUser.ID, newUser.Role); err != nil {
			return fmt.Errorf("apply default user role grants: %w", err)
		}

		afterSummary, _ := json.Marshal(struct {
			Role        string `json:"role"`
			Status      string `json:"status"`
			SCIMManaged bool   `json:"scim_managed"`
		}{
			Role:        newUser.Role,
			Status:      newUser.Status,
			SCIMManaged: true,
		})
		record := &store.MutationAuditRecord{
			MutationType: AuditTypeUserProvision,
			TargetType:   "user",
			TargetID:     newUser.ID,
			AfterSummary: string(afterSummary),
			Timestamp:    now,
		}
		h.d.ApplyAuditActor(ctx, record)
		if err := tx.CreateMutationAudit(ctx, record); err != nil {
			return fmt.Errorf("audit user provision: %w", err)
		}
		return nil
	})
	if err != nil {
		h.writeUserMutationError(w, err)
		return
	}

	h.d.EmitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:             auditevent.SCIMActionUserProvision,
		Principal:          scimPrincipalFromContext(ctx),
		ResourceID:         newUser.ID,
		ProvisionOperation: auditevent.SCIMProvisionCreate,
		SourceIP:           h.d.ClientIP(r),
	})

	sel := scim.ParseAttributeSelection(r.URL.Query())
	scimUser, err := h.buildSCIMUser(ctx, st, newUser, sel.Includes("groups"))
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to build user response"})
		return
	}
	if scimUser.Meta != nil && scimUser.Meta.Location != "" {
		w.Header().Set("Location", scimUser.Meta.Location)
	}
	scim.WriteJSON(w, http.StatusCreated, scim.ProjectUser(scimUser, sel))
}

type scimUserUpdatePlan struct {
	setEmail       bool
	newEmail       string
	setDisplayName bool
	newDisplayName string
	setExternalID  bool
	newExternalID  string
	setActive      bool
	targetActive   bool
}

// HandleReplaceUser handles PUT /scim/v2/Users/{id}.
func (h *SCIMHandlers) HandleReplaceUser(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	if perr := scim.ValidateContentType(r); perr != nil {
		scim.WriteError(w, perr)
		return
	}
	var req scim.User
	if perr := scim.DecodeJSON(w, r, &req, scim.MaxBodyBytes); perr != nil {
		scim.WriteError(w, perr)
		return
	}

	email := req.PrimaryEmail()
	if email == "" {
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: scim.ScimTypeInvalidValue,
			Detail:   "a valid email address is required in emails or userName",
		})
		return
	}
	displayName := req.EffectiveDisplayName()
	if displayName == "" {
		displayName = email
	}
	var extID string
	if ptr := scim.NormalizeExternalID(req.ExternalID); ptr != nil {
		extID = *ptr
	}

	plan := scimUserUpdatePlan{
		setEmail:       true,
		newEmail:       email,
		setDisplayName: true,
		newDisplayName: displayName,
		setExternalID:  true,
		newExternalID:  extID,
		setActive:      true,
		targetActive:   req.IsActive(),
	}
	h.applyUserUpdate(w, r, strings.TrimSpace(r.PathValue("id")), plan)
}

// HandlePatchUser handles PATCH /scim/v2/Users/{id}.
func (h *SCIMHandlers) HandlePatchUser(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	if perr := scim.ValidateContentType(r); perr != nil {
		scim.WriteError(w, perr)
		return
	}
	var req scim.PatchRequest
	if perr := scim.DecodeJSON(w, r, &req, scim.MaxBodyBytes); perr != nil {
		scim.WriteError(w, perr)
		return
	}
	patch, perr := scim.NormalizeUserPatch(req)
	if perr != nil {
		scim.WriteError(w, perr)
		return
	}

	plan, perr := buildUserPatchPlan(patch)
	if perr != nil {
		scim.WriteError(w, perr)
		return
	}
	h.applyUserUpdate(w, r, strings.TrimSpace(r.PathValue("id")), plan)
}

func buildUserPatchPlan(patch scim.UserPatch) (scimUserUpdatePlan, *scim.ProtocolError) {
	var plan scimUserUpdatePlan

	// Email resolution: PrimaryEmail/WorkEmail/Emails (already reconciled into
	// patch.Email) take precedence over userName. Clearing email without a
	// replacement is rejected because Scion users require a valid email.
	switch {
	case patch.Email != nil:
		plan.setEmail = true
		plan.newEmail = *patch.Email
	case patch.UserName != nil:
		norm := (scim.User{UserName: *patch.UserName}).PrimaryEmail()
		if norm == "" {
			return scimUserUpdatePlan{}, &scim.ProtocolError{
				Status:   http.StatusBadRequest,
				ScimType: scim.ScimTypeInvalidValue,
				Detail:   "userName must be a valid email address",
			}
		}
		plan.setEmail = true
		plan.newEmail = norm
	case patch.ClearEmails || patch.ClearWorkEmail || patch.ClearPrimaryEmail || (patch.EmailsReplaced && len(patch.Emails) == 0):
		return scimUserUpdatePlan{}, &scim.ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: scim.ScimTypeInvalidValue,
			Detail:   "cannot clear primary email without providing a replacement email",
		}
	}

	// DisplayName resolution: displayName -> name.formatted -> givenName+familyName -> clear.
	switch {
	case patch.DisplayName != nil:
		plan.setDisplayName = true
		plan.newDisplayName = strings.TrimSpace(*patch.DisplayName)
	case patch.NameFormatted != nil:
		plan.setDisplayName = true
		plan.newDisplayName = strings.TrimSpace(*patch.NameFormatted)
	case patch.NameGivenName != nil || patch.NameFamilyName != nil:
		var given, family string
		if patch.NameGivenName != nil {
			given = strings.TrimSpace(*patch.NameGivenName)
		}
		if patch.NameFamilyName != nil {
			family = strings.TrimSpace(*patch.NameFamilyName)
		}
		plan.setDisplayName = true
		plan.newDisplayName = strings.TrimSpace(given + " " + family)
	case patch.ClearDisplayName || patch.ClearName:
		plan.setDisplayName = true
		plan.newDisplayName = ""
	}

	if patch.ClearExternalID {
		plan.setExternalID = true
		plan.newExternalID = ""
	} else if patch.ExternalID != nil {
		plan.setExternalID = true
		plan.newExternalID = strings.TrimSpace(*patch.ExternalID)
	}

	if patch.Active != nil {
		plan.setActive = true
		plan.targetActive = *patch.Active
	}

	return plan, nil
}

func (h *SCIMHandlers) applyUserUpdate(w http.ResponseWriter, r *http.Request, id string, plan scimUserUpdatePlan) {
	if id == "" {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "user not found"})
		return
	}

	ctx := r.Context()
	now := h.nowUTC()
	st := h.d.Store()

	var (
		updatedUser  store.User
		oldEmail     string
		newEmail     string
		emailChanged bool
		deactivating bool
	)

	err := st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockUserRow(ctx, id, true); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errSCIMNotFound
			}
			return fmt.Errorf("lock user row: %w", err)
		}

		txUser, err := tx.GetUser(ctx, id)
		if errors.Is(err, store.ErrNotFound) || !isSCIMVisibleUser(txUser) {
			return errSCIMNotFound
		}
		if err != nil {
			return fmt.Errorf("load user: %w", err)
		}
		if txUser.Status == store.UserStatusDeleting {
			return errSCIMDeleting
		}
		if h.isReservedTransportOrTestEmail(txUser.Email) {
			return errSCIMPrivilegedRefused
		}

		privileged, err := h.isPrivilegedUser(ctx, tx, txUser)
		if err != nil {
			return fmt.Errorf("check privileged user status: %w", err)
		}

		oldEmail = strings.ToLower(strings.TrimSpace(txUser.Email))
		newEmail = oldEmail
		emailChanged = false
		if plan.setEmail {
			candidate := strings.ToLower(strings.TrimSpace(plan.newEmail))
			if candidate != oldEmail {
				if h.isReservedOrPrivilegedEmail(candidate) {
					return errSCIMReservedEmail
				}
				if !h.d.IsEmailDomainAuthorized(candidate) {
					return errSCIMUnauthorizedDomain
				}
				if privileged {
					return errSCIMEmailChangeAdmin
				}
				if other, err := tx.GetUserByEmail(ctx, candidate); err == nil && other != nil && other.ID != txUser.ID {
					return errSCIMUniqueness
				} else if err != nil && !errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("check user email uniqueness: %w", err)
				}
				newEmail = candidate
				emailChanged = true
			}
		}

		newExtID := txUser.SCIMExternalID
		if plan.setExternalID {
			newExtID = strings.TrimSpace(plan.newExternalID)
			if newExtID != "" && newExtID != txUser.SCIMExternalID {
				if other, err := tx.GetUserBySCIMExternalID(ctx, newExtID); err == nil && other != nil && other.ID != txUser.ID {
					return errSCIMUniqueness
				} else if err != nil && !errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("check user externalId uniqueness: %w", err)
				}
			}
		}

		beforeStatus := txUser.Status
		desiredStatus := beforeStatus
		if plan.setActive {
			if plan.targetActive {
				desiredStatus = store.UserStatusActive
			} else {
				desiredStatus = store.UserStatusSuspended
			}
		}

		// Refuse SCIM activation/reactivation of any privileged user (must be
		// performed by an interactive super-admin).
		if privileged && beforeStatus != store.UserStatusActive && desiredStatus == store.UserStatusActive {
			return errSCIMReactivateAdmin
		}

		deactivating = desiredStatus == store.UserStatusSuspended && beforeStatus != store.UserStatusSuspended
		if deactivating {
			if err := h.d.CheckLastSuperAdminTx(ctx, tx, txUser.ID); err != nil {
				return err
			}
			if err := h.d.CheckUserRemovalAdminLockoutTx(ctx, tx, now, txUser.ID, false); err != nil {
				return err
			}
		}

		leavingInvited := beforeStatus == store.UserStatusInvited && desiredStatus != store.UserStatusInvited

		txUser.Email = newEmail
		if plan.setDisplayName {
			txUser.DisplayName = plan.newDisplayName
		}
		txUser.SCIMExternalID = newExtID
		txUser.SCIMManaged = true
		txUser.Status = desiredStatus

		if err := tx.UpdateUser(ctx, txUser); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return errSCIMUniqueness
			}
			if errors.Is(err, store.ErrUserDeleting) {
				return errSCIMDeleting
			}
			return fmt.Errorf("update user: %w", err)
		}

		if leavingInvited {
			roleForGrants := txUser.Role
			if roleForGrants != store.UserRoleMember && roleForGrants != store.UserRoleViewer {
				roleForGrants = h.scimProvisionRole()
			}
			if err := h.d.ApplyDefaultUserRoleGrantsTx(ctx, tx, txUser.ID, roleForGrants); err != nil {
				return fmt.Errorf("apply default user role grants: %w", err)
			}
		}

		// Hardened offboarding on deactivation: revoke all sessions and PATs
		// atomically inside the same transaction while preserving group
		// memberships (.design/hosted/auth/groups-design.md §8.5).
		if deactivating {
			if err := tx.IncrementSessionGeneration(ctx, txUser.ID); err != nil {
				return fmt.Errorf("increment session generation: %w", err)
			}
			if _, err := h.d.RevokeUserAccessTokensForUserTx(ctx, tx, txUser.ID); err != nil {
				return fmt.Errorf("revoke user access tokens: %w", err)
			}
		} else if emailChanged {
			if err := tx.IncrementSessionGeneration(ctx, txUser.ID); err != nil {
				return fmt.Errorf("increment session generation on email change: %w", err)
			}
		}

		beforeSummary, _ := json.Marshal(struct {
			Status string `json:"status"`
		}{Status: beforeStatus})
		afterSummary, _ := json.Marshal(struct {
			Status       string `json:"status"`
			EmailChanged bool   `json:"email_changed,omitempty"`
		}{Status: txUser.Status, EmailChanged: emailChanged})
		record := &store.MutationAuditRecord{
			MutationType:  AuditTypeUserUpdate,
			TargetType:    "user",
			TargetID:      txUser.ID,
			BeforeSummary: string(beforeSummary),
			AfterSummary:  string(afterSummary),
			Timestamp:     now,
		}
		if deactivating {
			record.MutationType = AuditTypeUserDeactivate
		}
		h.d.ApplyAuditActor(ctx, record)
		if err := tx.CreateMutationAudit(ctx, record); err != nil {
			return fmt.Errorf("audit user update: %w", err)
		}

		updatedUser = *txUser
		return nil
	})
	if err != nil {
		h.writeUserMutationError(w, err)
		return
	}

	// Post-commit revocations, cache invalidations, and audit envelopes.
	if deactivating {
		h.d.PublishConduitAuthzChanged(updatedUser.ID)
		h.d.RevokeAgentDelegationGrantsForSuspendedUser(ctx, updatedUser.ID)
		if emailChanged {
			h.d.InvalidateProxyUserCache(oldEmail, newEmail)
		} else {
			h.d.InvalidateProxyUserCache(oldEmail)
		}
		h.d.EmitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
			Action:     auditevent.SCIMActionUserDeactivate,
			Principal:  scimPrincipalFromContext(ctx),
			ResourceID: updatedUser.ID,
			SourceIP:   h.d.ClientIP(r),
		})
	} else {
		if emailChanged {
			h.d.PublishConduitAuthzChanged(updatedUser.ID)
			h.d.InvalidateProxyUserCache(oldEmail, newEmail)
		}
		h.d.EmitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
			Action:     auditevent.SCIMActionUserUpdate,
			Principal:  scimPrincipalFromContext(ctx),
			ResourceID: updatedUser.ID,
			SourceIP:   h.d.ClientIP(r),
		})
	}

	sel := scim.ParseAttributeSelection(r.URL.Query())
	scimUser, err := h.buildSCIMUser(ctx, st, &updatedUser, sel.Includes("groups"))
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to build user response"})
		return
	}
	scim.WriteJSON(w, http.StatusOK, scim.ProjectUser(scimUser, sel))
}

// HandleDeleteUser handles DELETE /scim/v2/Users/{id}.
func (h *SCIMHandlers) HandleDeleteUser(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "user not found"})
		return
	}

	effCfg := h.d.EffectiveSCIMConfig()
	if effCfg.DeleteMode == opsettings.SCIMDeleteModeDeactivate {
		h.handleDeleteUserDeactivateMode(w, r, id)
		return
	}
	h.handleDeleteUserSafeDeleteMode(w, r, id)
}

func (h *SCIMHandlers) handleDeleteUserDeactivateMode(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	now := h.nowUTC()
	st := h.d.Store()

	// Pre-check outside transaction: SCIM DELETE unconditionally refuses
	// privileged users (Role=="admin", server.admin_emails, or any direct
	// system-scope role binding) in BOTH delete modes; break-glass deactivation
	// of non-last admins is only permitted via PATCH active=false.
	preUser, err := st.GetUser(ctx, id)
	if errors.Is(err, store.ErrNotFound) || !isSCIMVisibleUser(preUser) {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "user not found"})
		return
	}
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load user"})
		return
	}
	if preUser.Status == store.UserStatusDeleting {
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   "user deletion is already in progress",
		})
		return
	}
	if h.isReservedTransportOrTestEmail(preUser.Email) {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusForbidden, Detail: errSCIMPrivilegedRefused.Error()})
		return
	}
	privileged, err := h.isPrivilegedUser(ctx, st, preUser)
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to verify user privilege state"})
		return
	}
	if privileged {
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusForbidden,
			Detail: "privileged users cannot be deleted via SCIM",
		})
		return
	}

	var userEmail string
	err = st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockUserRow(ctx, id, true); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errSCIMNotFound
			}
			return fmt.Errorf("lock user row: %w", err)
		}
		txUser, err := tx.GetUser(ctx, id)
		if errors.Is(err, store.ErrNotFound) || !isSCIMVisibleUser(txUser) {
			return errSCIMNotFound
		}
		if err != nil {
			return fmt.Errorf("load user: %w", err)
		}
		if txUser.Status == store.UserStatusDeleting {
			return errSCIMDeleting
		}
		if h.isReservedTransportOrTestEmail(txUser.Email) {
			return errSCIMPrivilegedRefused
		}
		txPrivileged, err := h.isPrivilegedUser(ctx, tx, txUser)
		if err != nil {
			return fmt.Errorf("check privileged user in tx: %w", err)
		}
		if txPrivileged {
			return errSCIMPrivilegedRefused
		}

		userEmail = strings.ToLower(strings.TrimSpace(txUser.Email))
		beforeStatus := txUser.Status

		if beforeStatus != store.UserStatusSuspended {
			if err := h.d.CheckLastSuperAdminTx(ctx, tx, txUser.ID); err != nil {
				return err
			}
			if err := h.d.CheckUserRemovalAdminLockoutTx(ctx, tx, now, txUser.ID, false); err != nil {
				return err
			}
		}

		txUser.Status = store.UserStatusSuspended
		txUser.SCIMManaged = true
		if err := tx.UpdateUser(ctx, txUser); err != nil {
			if errors.Is(err, store.ErrUserDeleting) {
				return errSCIMDeleting
			}
			return fmt.Errorf("suspend user on delete: %w", err)
		}
		if beforeStatus == store.UserStatusInvited {
			roleForGrants := txUser.Role
			if roleForGrants != store.UserRoleMember && roleForGrants != store.UserRoleViewer {
				roleForGrants = h.scimProvisionRole()
			}
			if err := h.d.ApplyDefaultUserRoleGrantsTx(ctx, tx, txUser.ID, roleForGrants); err != nil {
				return fmt.Errorf("apply default user role grants: %w", err)
			}
		}
		if err := tx.IncrementSessionGeneration(ctx, txUser.ID); err != nil {
			return fmt.Errorf("increment session generation: %w", err)
		}
		if _, err := h.d.RevokeUserAccessTokensForUserTx(ctx, tx, txUser.ID); err != nil {
			return fmt.Errorf("revoke user access tokens: %w", err)
		}

		beforeSummary, _ := json.Marshal(struct {
			Status string `json:"status"`
		}{Status: beforeStatus})
		afterSummary, _ := json.Marshal(struct {
			Status string `json:"status"`
			Mode   string `json:"delete_mode"`
		}{Status: store.UserStatusSuspended, Mode: opsettings.SCIMDeleteModeDeactivate})
		record := &store.MutationAuditRecord{
			MutationType:  AuditTypeUserDeactivate,
			TargetType:    "user",
			TargetID:      txUser.ID,
			BeforeSummary: string(beforeSummary),
			AfterSummary:  string(afterSummary),
			Timestamp:     now,
		}
		h.d.ApplyAuditActor(ctx, record)
		if err := tx.CreateMutationAudit(ctx, record); err != nil {
			return fmt.Errorf("audit user delete-deactivate: %w", err)
		}
		return nil
	})
	if err != nil {
		h.writeUserMutationError(w, err)
		return
	}

	h.d.PublishConduitAuthzChanged(id)
	h.d.RevokeAgentDelegationGrantsForSuspendedUser(ctx, id)
	h.d.InvalidateProxyUserCache(userEmail)
	h.d.EmitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:     auditevent.SCIMActionUserDelete,
		Principal:  scimPrincipalFromContext(ctx),
		ResourceID: id,
		DeleteMode: auditevent.SCIMDeleteModeDeactivate,
		SourceIP:   h.d.ClientIP(r),
	})

	w.WriteHeader(http.StatusNoContent)
}

func (h *SCIMHandlers) handleDeleteUserSafeDeleteMode(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()
	now := h.nowUTC()
	st := h.d.Store()

	// Pre-check outside transaction to fail fast on missing/privileged users.
	preUser, err := st.GetUser(ctx, id)
	if errors.Is(err, store.ErrNotFound) || !isSCIMVisibleUser(preUser) {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "user not found"})
		return
	}
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load user"})
		return
	}
	if preUser.Status == store.UserStatusDeleting {
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   "user deletion is already in progress",
		})
		return
	}
	if h.isReservedTransportOrTestEmail(preUser.Email) {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusForbidden, Detail: errSCIMPrivilegedRefused.Error()})
		return
	}
	privileged, err := h.isPrivilegedUser(ctx, st, preUser)
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to verify user privilege state"})
		return
	}
	if privileged {
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusForbidden,
			Detail: "privileged users cannot be deleted via SCIM",
		})
		return
	}

	var userEmail string
	err = st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockUserRow(ctx, id, true); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errSCIMNotFound
			}
			return fmt.Errorf("lock user row: %w", err)
		}
		txUser, err := tx.GetUser(ctx, id)
		if errors.Is(err, store.ErrNotFound) || !isSCIMVisibleUser(txUser) {
			return errSCIMNotFound
		}
		if err != nil {
			return fmt.Errorf("load user in tx: %w", err)
		}
		if txUser.Status == store.UserStatusDeleting {
			return errSCIMDeleting
		}
		if h.isReservedTransportOrTestEmail(txUser.Email) {
			return errSCIMPrivilegedRefused
		}
		txPrivileged, err := h.isPrivilegedUser(ctx, tx, txUser)
		if err != nil {
			return fmt.Errorf("check privileged user in tx: %w", err)
		}
		if txPrivileged {
			return errSCIMPrivilegedRefused
		}

		userEmail = strings.ToLower(strings.TrimSpace(txUser.Email))

		if err := h.d.CheckLastSuperAdminTx(ctx, tx, txUser.ID); err != nil {
			return err
		}
		if err := h.d.CheckUserRemovalAdminLockoutTx(ctx, tx, now, txUser.ID, true); err != nil {
			return err
		}
		if err := h.d.DeleteUserRowCascadeTx(ctx, tx, txUser.ID, now); err != nil {
			return err
		}

		beforeSummary, _ := json.Marshal(struct {
			Role   string `json:"role"`
			Status string `json:"status"`
		}{Role: txUser.Role, Status: txUser.Status})
		record := &store.MutationAuditRecord{
			MutationType:  AuditTypeUserDelete,
			TargetType:    "user",
			TargetID:      txUser.ID,
			BeforeSummary: string(beforeSummary),
			Timestamp:     now,
		}
		h.d.ApplyAuditActor(ctx, record)
		if err := tx.CreateMutationAudit(ctx, record); err != nil {
			return fmt.Errorf("audit user delete: %w", err)
		}
		return nil
	})
	if err != nil {
		// Fail-safe offboarding (ADV-06): if deletion is blocked SOLELY by
		// active agents/delegations or sole project ownership (never by admin,
		// system-binding, lockout, or deletion-in-progress refusals),
		// atomically suspend the account and revoke all sessions/PATs before
		// returning a sanitized 409 mutability error. Never claim the account
		// was suspended unless the fail-safe suspension actually succeeded (or
		// the account was already suspended).
		if errors.Is(err, ErrDeleteBlockedByAgents) || errors.Is(err, ErrDeleteBlockedByProjectOwner) {
			outcome, fsErr := h.failSafeSuspendBlockedUser(ctx, r, id, now)
			if fsErr != nil {
				if !errors.Is(fsErr, errSCIMNotFound) &&
					!errors.Is(fsErr, errSCIMDeleting) &&
					!errors.Is(fsErr, errSCIMPrivilegedRefused) &&
					!errors.Is(fsErr, ErrLastSuperAdmin) &&
					!errors.Is(fsErr, ErrAdminLockout) {
					slog.ErrorContext(ctx, "SCIM fail-safe offboarding suspend failed", "user_id", id, "error", fsErr)
				}
				h.writeUserMutationError(w, fsErr)
				return
			}
			if outcome.suspended || outcome.alreadySuspended {
				scim.WriteError(w, &scim.ProtocolError{
					Status:   http.StatusConflict,
					ScimType: scim.ScimTypeMutability,
					Detail:   "user cannot be deleted while active workloads or sole project ownership depend on this account; account has been suspended",
				})
				return
			}
			scim.WriteError(w, &scim.ProtocolError{
				Status: http.StatusInternalServerError,
				Detail: "internal server error",
			})
			return
		}
		h.writeUserMutationError(w, err)
		return
	}

	h.d.AfterUserDeleted(ctx, id)
	h.d.InvalidateProxyUserCache(userEmail)
	h.d.EmitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:     auditevent.SCIMActionUserDelete,
		Principal:  scimPrincipalFromContext(ctx),
		ResourceID: id,
		DeleteMode: auditevent.SCIMDeleteModeSafeDelete,
		SourceIP:   h.d.ClientIP(r),
	})

	w.WriteHeader(http.StatusNoContent)
}

type failSafeSuspendOutcome struct {
	suspended        bool
	alreadySuspended bool
}

func (h *SCIMHandlers) failSafeSuspendBlockedUser(ctx context.Context, r *http.Request, id string, now time.Time) (failSafeSuspendOutcome, error) {
	st := h.d.Store()
	var (
		userEmail string
		outcome   failSafeSuspendOutcome
	)
	err := st.WithTx(ctx, func(tx store.Store) error {
		if err := tx.LockUserRow(ctx, id, true); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errSCIMNotFound
			}
			return err
		}
		txUser, err := tx.GetUser(ctx, id)
		if errors.Is(err, store.ErrNotFound) || !isSCIMVisibleUser(txUser) {
			return errSCIMNotFound
		}
		if err != nil {
			return err
		}
		if txUser.Status == store.UserStatusDeleting {
			return errSCIMDeleting
		}
		if h.isReservedTransportOrTestEmail(txUser.Email) {
			return errSCIMPrivilegedRefused
		}
		txPrivileged, err := h.isPrivilegedUser(ctx, tx, txUser)
		if err != nil {
			return err
		}
		if txPrivileged {
			return errSCIMPrivilegedRefused
		}

		beforeStatus := txUser.Status
		if beforeStatus != store.UserStatusSuspended {
			if err := h.d.CheckLastSuperAdminTx(ctx, tx, txUser.ID); err != nil {
				return err
			}
			if err := h.d.CheckUserRemovalAdminLockoutTx(ctx, tx, now, txUser.ID, false); err != nil {
				return err
			}
		}

		userEmail = strings.ToLower(strings.TrimSpace(txUser.Email))
		txUser.Status = store.UserStatusSuspended
		txUser.SCIMManaged = true
		if err := tx.UpdateUser(ctx, txUser); err != nil {
			if errors.Is(err, store.ErrUserDeleting) {
				return errSCIMDeleting
			}
			return err
		}
		if beforeStatus == store.UserStatusInvited {
			roleForGrants := txUser.Role
			if roleForGrants != store.UserRoleMember && roleForGrants != store.UserRoleViewer {
				roleForGrants = h.scimProvisionRole()
			}
			if err := h.d.ApplyDefaultUserRoleGrantsTx(ctx, tx, txUser.ID, roleForGrants); err != nil {
				return err
			}
		}
		if err := tx.IncrementSessionGeneration(ctx, txUser.ID); err != nil {
			return err
		}
		if _, err := h.d.RevokeUserAccessTokensForUserTx(ctx, tx, txUser.ID); err != nil {
			return err
		}

		beforeSummary, _ := json.Marshal(struct {
			Status string `json:"status"`
		}{Status: beforeStatus})
		afterSummary, _ := json.Marshal(struct {
			Status   string `json:"status"`
			FailSafe bool   `json:"fail_safe_offboard"`
		}{Status: store.UserStatusSuspended, FailSafe: true})
		record := &store.MutationAuditRecord{
			MutationType:  AuditTypeUserDeactivate,
			TargetType:    "user",
			TargetID:      txUser.ID,
			BeforeSummary: string(beforeSummary),
			AfterSummary:  string(afterSummary),
			Timestamp:     now,
		}
		h.d.ApplyAuditActor(ctx, record)
		if err := tx.CreateMutationAudit(ctx, record); err != nil {
			return err
		}
		if beforeStatus == store.UserStatusSuspended {
			outcome.alreadySuspended = true
		} else {
			outcome.suspended = true
		}
		return nil
	})
	if err != nil {
		return failSafeSuspendOutcome{}, err
	}
	if outcome.suspended || outcome.alreadySuspended {
		h.d.PublishConduitAuthzChanged(id)
		h.d.RevokeAgentDelegationGrantsForSuspendedUser(ctx, id)
		h.d.InvalidateProxyUserCache(userEmail)
		h.d.EmitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
			Action:     auditevent.SCIMActionUserDeactivate,
			Principal:  scimPrincipalFromContext(ctx),
			ResourceID: id,
			SourceIP:   h.d.ClientIP(r),
		})
	}
	return outcome, nil
}

func (h *SCIMHandlers) writeUserMutationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errSCIMNotFound), errors.Is(err, ErrDeleteTargetMissing):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusNotFound,
			Detail: "user not found",
		})
	case errors.Is(err, errSCIMUniqueness):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeUniqueness,
			Detail:   "a user with that email or externalId already exists",
		})
	case errors.Is(err, errSCIMDeleting), errors.Is(err, ErrDeleteInProgress):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   "user deletion is already in progress",
		})
	case errors.Is(err, errSCIMReservedEmail):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusForbidden,
			Detail: errSCIMReservedEmail.Error(),
		})
	case errors.Is(err, errSCIMUnauthorizedDomain):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: scim.ScimTypeInvalidValue,
			Detail:   errSCIMUnauthorizedDomain.Error(),
		})
	case errors.Is(err, errSCIMPrivilegedRefused):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusForbidden,
			Detail: "privileged users cannot be modified or deleted in this manner via SCIM",
		})
	case errors.Is(err, errSCIMEmailChangeAdmin):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusForbidden,
			Detail: errSCIMEmailChangeAdmin.Error(),
		})
	case errors.Is(err, errSCIMReactivateAdmin):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusForbidden,
			Detail: errSCIMReactivateAdmin.Error(),
		})
	case errors.Is(err, ErrLastSuperAdmin):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   "cannot deactivate or remove the last active super-admin",
		})
	case errors.Is(err, ErrAdminLockout):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   "cannot deactivate or remove the last active access constraint administrator",
		})
	case errors.Is(err, ErrBindingStateDrift):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   "user role bindings changed concurrently; operation refused",
		})
	case errors.Is(err, ErrDeleteBlockedByAgents), errors.Is(err, ErrDeleteBlockedByProjectOwner):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   "user cannot be deleted while active workloads or sole project ownership depend on this account",
		})
	default:
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusInternalServerError,
			Detail: "internal server error",
		})
	}
}
