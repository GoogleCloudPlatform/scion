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
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

const scimGroupUpdateMaxAttempts = 3

var (
	errSCIMGroupGovernanceSysRole    = errors.New("group or an ancestor group holds a system-scope role binding and cannot be modified via SCIM")
	errSCIMGroupGovernanceConstraint = errors.New("group or an ancestor group is subject to an access constraint and cannot be modified via SCIM")
	errSCIMGroupLastOwner            = errors.New("cannot remove the last owner of the group")
	errSCIMGroupInvalidMember        = errors.New("referenced group member is invalid or ineligible")
	errRetryGroupMemberReservation   = errors.New("group membership changed concurrently; retry quota reservation outside transaction")
)

func isSCIMEligibleGroup(g *store.Group) bool {
	if g == nil {
		return false
	}
	if g.GroupType != store.GroupTypeExplicit {
		return false
	}
	if store.IsProjectMembersGroup(g) {
		return false
	}
	if g.Slug == "hub-members" || strings.HasPrefix(g.Slug, "project:") {
		return false
	}
	return true
}

func deriveSCIMGroupBaseSlug(displayName, id string) string {
	slug := api.Slugify(displayName)
	if slug == "" {
		slug = "scim-group-" + shortUUID(id)
	}
	if slug == "hub-members" || strings.HasPrefix(slug, "project:") {
		slug = api.Slugify("scim-" + slug)
	}
	return slug
}

func shortUUID(id string) string {
	clean := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(id)), "-", "")
	if len(clean) >= 8 {
		return clean[:8]
	}
	if clean == "" {
		return "group"
	}
	return clean
}

// checkSCIMGroupGovernance inspects groupID PLUS all transitive ancestor groups
// returned by GetParentGroups for:
//  1. Any system-scope role binding on the group or any ancestor;
//  2. Any AccessConstraint targeting the group or any ancestor (via
//     ConstraintSubjectGroupClosure or group ConstraintSubjectPrincipal).
//
// Refuses fail-closed on any match or lookup error.
func checkSCIMGroupGovernance(ctx context.Context, st store.Store, groupID string) error {
	parents, err := st.GetParentGroups(ctx, groupID)
	if err != nil {
		return fmt.Errorf("resolve group ancestors: %w", err)
	}

	groupIDs := make([]string, 0, 1+len(parents))
	groupIDs = append(groupIDs, groupID)
	idSet := make(map[string]struct{}, 1+len(parents))
	idSet[groupID] = struct{}{}
	for _, pid := range parents {
		if _, seen := idSet[pid]; seen {
			continue
		}
		idSet[pid] = struct{}{}
		groupIDs = append(groupIDs, pid)
	}

	principals := make([]store.PrincipalRef, len(groupIDs))
	for i, gid := range groupIDs {
		principals[i] = store.PrincipalRef{
			Type: store.RoleBindingPrincipalGroup,
			ID:   gid,
		}
	}
	bindings, err := st.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		return fmt.Errorf("list role bindings for group closure: %w", err)
	}
	for _, b := range bindings {
		if b.ScopeType == store.RoleScopeSystem {
			return errSCIMGroupGovernanceSysRole
		}
	}

	offset := 0
	for i := 0; i < scimMaxScanPages; i++ {
		constraints, err := st.ListAccessConstraints(ctx, scimStorePageSize, offset)
		if err != nil {
			return fmt.Errorf("list access constraints for group closure: %w", err)
		}
		for _, c := range constraints {
			if c.SubjectKind == store.ConstraintSubjectGroupClosure &&
				c.SubjectGroupID != nil {
				if _, hit := idSet[*c.SubjectGroupID]; hit {
					return errSCIMGroupGovernanceConstraint
				}
			}
			if c.SubjectKind == store.ConstraintSubjectPrincipal &&
				c.SubjectPrincipalType != nil && *c.SubjectPrincipalType == store.RoleBindingPrincipalGroup &&
				c.SubjectPrincipalID != nil {
				if _, hit := idSet[*c.SubjectPrincipalID]; hit {
					return errSCIMGroupGovernanceConstraint
				}
			}
		}
		if len(constraints) < scimStorePageSize {
			break
		}
		offset += len(constraints)
	}

	return nil
}

func validateSCIMMemberInput(members []scim.Member) ([]string, *scim.ProtocolError) {
	seen := make(map[string]struct{}, len(members))
	out := make([]string, 0, len(members))
	for _, m := range members {
		if t := strings.TrimSpace(m.Type); t != "" && !strings.EqualFold(t, "User") {
			return nil, &scim.ProtocolError{
				Status:   http.StatusBadRequest,
				ScimType: scim.ScimTypeInvalidValue,
				Detail:   "nested group or non-User members are not supported",
			}
		}
		id := strings.TrimSpace(m.Value)
		if id == "" {
			return nil, &scim.ProtocolError{
				Status:   http.StatusBadRequest,
				ScimType: scim.ScimTypeInvalidValue,
				Detail:   "group member value must not be empty",
			}
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func validateSCIMMemberUsersExist(ctx context.Context, st store.Store, userIDs []string) error {
	if len(userIDs) == 0 {
		return nil
	}
	usersByID, err := st.GetUsersByIDs(ctx, userIDs)
	if err != nil {
		return fmt.Errorf("lookup group member users: %w", err)
	}
	for _, uid := range userIDs {
		u, ok := usersByID[uid]
		if !ok || !isSCIMVisibleUser(u) {
			return errSCIMGroupInvalidMember
		}
		if u.Status == store.UserStatusDeleting || u.Status == store.UserStatusInvited {
			return errSCIMGroupInvalidMember
		}
	}
	return nil
}

func (h *SCIMHandlers) buildSCIMGroup(ctx context.Context, st store.Store, g *store.Group, includeMembers bool) (scim.Group, error) {
	scimBase := h.scimBaseURL()
	lastMod := g.Created
	if !g.Updated.IsZero() {
		lastMod = g.Updated
	}
	res := scim.Group{
		Schemas:     []string{scim.SchemaCoreGroup},
		ID:          g.ID,
		ExternalID:  g.SCIMExternalID,
		DisplayName: g.Name,
		Meta: &scim.Meta{
			ResourceType: "Group",
			Created:      g.Created.UTC().Format(time.RFC3339),
			LastModified: lastMod.UTC().Format(time.RFC3339),
			Location:     scim.BuildLocation(scimBase, "Groups", g.ID),
		},
	}

	if includeMembers {
		members, err := st.GetGroupMembers(ctx, g.ID)
		if err != nil {
			return scim.Group{}, err
		}
		userIDs := make([]string, 0, len(members))
		for _, m := range members {
			if m.MemberType == store.GroupMemberTypeUser {
				userIDs = append(userIDs, m.MemberID)
			}
		}
		if len(userIDs) > 0 {
			usersByID, err := st.GetUsersByIDs(ctx, userIDs)
			if err != nil {
				return scim.Group{}, err
			}
			scimMembers := make([]scim.Member, 0, len(userIDs))
			for _, uid := range userIDs {
				u := usersByID[uid]
				if !isSCIMVisibleUser(u) {
					continue
				}
				display := u.DisplayName
				if display == "" {
					display = u.Email
				}
				scimMembers = append(scimMembers, scim.Member{
					Value:   uid,
					Ref:     scim.BuildLocation(scimBase, "Users", uid),
					Display: display,
					Type:    "User",
				})
			}
			res.Members = scimMembers
		}
	}

	return res, nil
}

// HandleListGroups handles GET /scim/v2/Groups.
func (h *SCIMHandlers) HandleListGroups(w http.ResponseWriter, r *http.Request) {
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
		if vErr := ValidateGroupFilter(filterExpr); vErr != nil {
			scim.WriteError(w, vErr)
			return
		}
	}

	st := h.d.Store()
	needMembersForFilter := FilterReferencesAttr(filterExpr, "members")
	needMembersForResp := sel.Includes("members")

	var matched []store.Group

	if kind, val, ok := ExtractSimpleGroupEqFilter(filterExpr); ok && kind == "externalId" && val != "" && strings.TrimSpace(val) == val {
		g, err := st.GetGroupBySCIMExternalID(ctx, val)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to query groups"})
			return
		}
		if isSCIMEligibleGroup(g) {
			candidate, err := h.buildSCIMGroup(ctx, st, g, needMembersForFilter)
			if err != nil {
				scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load group members"})
				return
			}
			okMatch, fErr := EvaluateGroupFilter(filterExpr, candidate)
			if fErr != nil {
				scim.WriteError(w, fErr)
				return
			}
			if okMatch {
				matched = append(matched, *g)
			}
		}
	} else {
		cursor := ""
		for i := 0; i < scimMaxScanPages; i++ {
			res, err := st.ListGroups(ctx, store.GroupFilter{
				GroupType: store.GroupTypeExplicit,
			}, store.ListOptions{
				Limit:          scimStorePageSize,
				Cursor:         cursor,
				SkipTotalCount: true,
			})
			if err != nil {
				scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to list groups"})
				return
			}
			for idx := range res.Items {
				g := res.Items[idx]
				if !isSCIMEligibleGroup(&g) {
					continue
				}
				if filterExpr != nil {
					candidate, err := h.buildSCIMGroup(ctx, st, &g, needMembersForFilter)
					if err != nil {
						scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load group members"})
						return
					}
					okMatch, fErr := EvaluateGroupFilter(filterExpr, candidate)
					if fErr != nil {
						scim.WriteError(w, fErr)
						return
					}
					if !okMatch {
						continue
					}
				}
				matched = append(matched, g)
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
	}

	total := len(matched)
	offset := page.Offset()
	var slice []store.Group
	if page.Count > 0 && offset < total {
		end := offset + page.Count
		if end > total {
			end = total
		}
		slice = matched[offset:end]
	}

	resources := make([]map[string]any, 0, len(slice))
	for idx := range slice {
		g := slice[idx]
		scimGroup, err := h.buildSCIMGroup(ctx, st, &g, needMembersForResp)
		if err != nil {
			scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to build group response"})
			return
		}
		resources = append(resources, scim.ProjectGroup(scimGroup, sel))
	}

	scim.WriteJSON(w, http.StatusOK, scim.NewListResponse(resources, total, page.StartIndex))
}

// HandleGetGroup handles GET /scim/v2/Groups/{id}.
func (h *SCIMHandlers) HandleGetGroup(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	ctx := r.Context()
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "group not found"})
		return
	}
	sel := scim.ParseAttributeSelection(r.URL.Query())
	st := h.d.Store()

	g, err := st.GetGroup(ctx, id)
	if errors.Is(err, store.ErrNotFound) || !isSCIMEligibleGroup(g) {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "group not found"})
		return
	}
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load group"})
		return
	}

	scimGroup, err := h.buildSCIMGroup(ctx, st, g, sel.Includes("members"))
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to build group response"})
		return
	}
	scim.WriteJSON(w, http.StatusOK, scim.ProjectGroup(scimGroup, sel))
}

// HandleCreateGroup handles POST /scim/v2/Groups.
func (h *SCIMHandlers) HandleCreateGroup(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	if perr := scim.ValidateContentType(r); perr != nil {
		scim.WriteError(w, perr)
		return
	}
	var req scim.Group
	if perr := scim.DecodeJSON(w, r, &req, scim.MaxBodyBytes); perr != nil {
		scim.WriteError(w, perr)
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: scim.ScimTypeInvalidValue,
			Detail:   "displayName is required",
		})
		return
	}
	memberIDs, perr := validateSCIMMemberInput(req.Members)
	if perr != nil {
		scim.WriteError(w, perr)
		return
	}

	var extID string
	if ptr := scim.NormalizeExternalID(req.ExternalID); ptr != nil {
		extID = *ptr
	}

	ctx := r.Context()
	now := h.nowUTC()
	st := h.d.Store()

	if err := validateSCIMMemberUsersExist(ctx, st, memberIDs); err != nil {
		h.writeGroupMutationError(w, err)
		return
	}

	groupID := uuid.NewString()
	reserved := make([]string, 0, len(memberIDs))
	releaseReserved := func() {
		for _, uid := range reserved {
			h.d.ReleaseGroupMemberSlot(ctx, groupID, store.GroupMemberTypeUser, uid)
		}
	}
	for _, uid := range memberIDs {
		created, err := h.d.ReserveGroupMemberSlot(ctx, groupID, store.GroupMemberTypeUser, uid)
		if err != nil {
			releaseReserved()
			h.writeGroupMutationError(w, err)
			return
		}
		if created {
			reserved = append(reserved, uid)
		}
	}

	var createdGroup *store.Group
	err := st.WithTx(ctx, func(tx store.Store) error {
		if extID != "" {
			if existing, err := tx.GetGroupBySCIMExternalID(ctx, extID); err == nil && existing != nil {
				return errSCIMUniqueness
			} else if err != nil && !errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("check group externalId uniqueness: %w", err)
			}
		}

		if err := validateSCIMMemberUsersExist(ctx, tx, memberIDs); err != nil {
			return err
		}

		slug, err := resolveUniqueSCIMGroupSlug(ctx, tx, displayName, groupID)
		if err != nil {
			return err
		}

		g := &store.Group{
			ID:             groupID,
			Name:           displayName,
			Slug:           slug,
			GroupType:      store.GroupTypeExplicit,
			OwnerID:        "", // SQL NULL: never store a SCIM token ID in User FK.
			CreatedBy:      "scim",
			SCIMExternalID: extID,
			SCIMManaged:    true,
			Created:        now,
		}
		if err := tx.CreateGroup(ctx, g); err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return errSCIMUniqueness
			}
			return fmt.Errorf("create group: %w", err)
		}

		for _, uid := range memberIDs {
			m := &store.GroupMember{
				GroupID:    g.ID,
				MemberType: store.GroupMemberTypeUser,
				MemberID:   uid,
				Role:       store.GroupMemberRoleMember,
				AddedAt:    now,
				AddedBy:    "scim",
			}
			if err := tx.AddGroupMember(ctx, m); err != nil {
				return fmt.Errorf("add initial group member: %w", err)
			}
		}

		afterSummary, _ := json.Marshal(struct {
			Slug        string `json:"slug"`
			MemberCount int    `json:"member_count"`
			SCIMManaged bool   `json:"scim_managed"`
		}{
			Slug:        g.Slug,
			MemberCount: len(memberIDs),
			SCIMManaged: true,
		})
		record := &store.MutationAuditRecord{
			MutationType: AuditTypeGroupCreate,
			TargetType:   "group",
			TargetID:     g.ID,
			AfterSummary: string(afterSummary),
			Timestamp:    now,
		}
		h.d.ApplyAuditActor(ctx, record)
		if err := tx.CreateMutationAudit(ctx, record); err != nil {
			return fmt.Errorf("audit group create: %w", err)
		}

		createdGroup = g
		return nil
	})
	if err != nil {
		releaseReserved()
		h.writeGroupMutationError(w, err)
		return
	}

	if len(memberIDs) > 0 {
		h.d.PublishConduitAuthzChanged("")
		for _, uid := range memberIDs {
			h.d.InvalidatePooledGroupCacheForUser(uid)
		}
	}
	h.d.EmitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:             auditevent.SCIMActionGroupSync,
		Principal:          scimPrincipalFromContext(ctx),
		ResourceID:         createdGroup.ID,
		GroupSyncOperation: auditevent.SCIMGroupSyncCreate,
		SourceIP:           h.d.ClientIP(r),
	})

	sel := scim.ParseAttributeSelection(r.URL.Query())
	scimGroup, err := h.buildSCIMGroup(ctx, st, createdGroup, sel.Includes("members"))
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to build group response"})
		return
	}
	if scimGroup.Meta != nil && scimGroup.Meta.Location != "" {
		w.Header().Set("Location", scimGroup.Meta.Location)
	}
	scim.WriteJSON(w, http.StatusCreated, scim.ProjectGroup(scimGroup, sel))
}

func resolveUniqueSCIMGroupSlug(ctx context.Context, tx store.Store, displayName, groupID string) (string, error) {
	baseSlug := deriveSCIMGroupBaseSlug(displayName, groupID)
	candidates := []string{
		baseSlug,
		api.SlugifyWithSuffix(baseSlug, shortUUID(groupID)),
	}
	for _, cand := range candidates {
		if cand == "" || cand == "hub-members" || strings.HasPrefix(cand, "project:") {
			continue
		}
		_, err := tx.GetGroupBySlug(ctx, cand)
		if errors.Is(err, store.ErrNotFound) {
			return cand, nil
		}
		if err != nil {
			return "", fmt.Errorf("check group slug uniqueness: %w", err)
		}
	}
	for i := 0; i < 8; i++ {
		cand := api.SlugifyWithSuffix(baseSlug, shortUUID(uuid.NewString()))
		if cand == "" || cand == "hub-members" || strings.HasPrefix(cand, "project:") {
			continue
		}
		_, err := tx.GetGroupBySlug(ctx, cand)
		if errors.Is(err, store.ErrNotFound) {
			return cand, nil
		}
		if err != nil {
			return "", fmt.Errorf("check group slug uniqueness: %w", err)
		}
	}
	return "", fmt.Errorf("unable to derive unique slug for group")
}

type scimGroupMutationSpec struct {
	setDisplayName bool
	displayName    string
	setExternalID  bool
	externalID     string
	replaceMembers bool
	desiredMembers []string
	patchMemberOps *scim.GroupPatch
	syncOp         auditevent.SCIMGroupSyncOperation
}

// HandleReplaceGroup handles PUT /scim/v2/Groups/{id}.
func (h *SCIMHandlers) HandleReplaceGroup(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	if perr := scim.ValidateContentType(r); perr != nil {
		scim.WriteError(w, perr)
		return
	}
	var req scim.Group
	if perr := scim.DecodeJSON(w, r, &req, scim.MaxBodyBytes); perr != nil {
		scim.WriteError(w, perr)
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: scim.ScimTypeInvalidValue,
			Detail:   "displayName is required",
		})
		return
	}
	memberIDs, perr := validateSCIMMemberInput(req.Members)
	if perr != nil {
		scim.WriteError(w, perr)
		return
	}

	var extID string
	if ptr := scim.NormalizeExternalID(req.ExternalID); ptr != nil {
		extID = *ptr
	}

	h.applyGroupUpdate(w, r, strings.TrimSpace(r.PathValue("id")), scimGroupMutationSpec{
		setDisplayName: true,
		displayName:    displayName,
		setExternalID:  true,
		externalID:     extID,
		replaceMembers: true,
		desiredMembers: memberIDs,
		syncOp:         auditevent.SCIMGroupSyncUpdate,
	})
}

// HandlePatchGroup handles PATCH /scim/v2/Groups/{id}.
func (h *SCIMHandlers) HandlePatchGroup(w http.ResponseWriter, r *http.Request) {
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
	patch, perr := scim.NormalizeGroupPatch(req)
	if perr != nil {
		scim.WriteError(w, perr)
		return
	}

	spec := scimGroupMutationSpec{
		syncOp: auditevent.SCIMGroupSyncPatch,
	}
	if patch.DisplayName != nil {
		dn := strings.TrimSpace(*patch.DisplayName)
		if dn == "" {
			scim.WriteError(w, &scim.ProtocolError{
				Status:   http.StatusBadRequest,
				ScimType: scim.ScimTypeInvalidValue,
				Detail:   "displayName must not be empty",
			})
			return
		}
		spec.setDisplayName = true
		spec.displayName = dn
	}
	if patch.ClearExternalID {
		spec.setExternalID = true
		spec.externalID = ""
	} else if patch.ExternalID != nil {
		spec.setExternalID = true
		spec.externalID = strings.TrimSpace(*patch.ExternalID)
	}
	if len(patch.MemberOps) > 0 {
		pCopy := patch
		spec.patchMemberOps = &pCopy
	}

	h.applyGroupUpdate(w, r, strings.TrimSpace(r.PathValue("id")), spec)
}

func (h *SCIMHandlers) applyGroupUpdate(w http.ResponseWriter, r *http.Request, id string, spec scimGroupMutationSpec) {
	if id == "" {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "group not found"})
		return
	}

	ctx := r.Context()
	now := h.nowUTC()
	st := h.d.Store()

	var (
		updatedGroup  store.Group
		addedUsers    []string
		removedUsers  []string
		reservedOrder []string
		desktopLosses []DesktopMemberLoss
	)

	releaseSlots := func(groupID string, slots []string, except map[string]struct{}) {
		for _, uid := range slots {
			if except != nil {
				if _, keep := except[uid]; keep {
					continue
				}
			}
			h.d.ReleaseGroupMemberSlot(ctx, groupID, store.GroupMemberTypeUser, uid)
		}
	}

	var committed bool
	for attempt := 0; attempt < scimGroupUpdateMaxAttempts; attempt++ {
		// Pre-tx eligibility, ancestor-aware governance check, and closure pin.
		preGroup, err := st.GetGroup(ctx, id)
		if errors.Is(err, store.ErrNotFound) || !isSCIMEligibleGroup(preGroup) {
			scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "group not found"})
			return
		}
		if err != nil {
			scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load group"})
			return
		}
		if err := checkSCIMGroupGovernance(ctx, st, preGroup.ID); err != nil {
			h.writeGroupMutationError(w, err)
			return
		}
		preClosure, err := h.d.GroupClosureAuthority(ctx, st, preGroup.ID)
		if err != nil {
			scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to evaluate group authority closure"})
			return
		}

		// Pre-compute expected additions so quota reservations ALWAYS happen
		// outside st.WithTx (never calling QuotaService.Reserve on an outer
		// store connection while holding an active tx).
		var preToAdd []string
		if spec.replaceMembers || spec.patchMemberOps != nil {
			preExisting, err := st.GetGroupMembers(ctx, preGroup.ID)
			if err != nil {
				scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load group members"})
				return
			}
			preToAdd, _, err = computeUserMemberDiff(ctx, st, preExisting, spec)
			if err != nil {
				scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to compute group member diff"})
				return
			}
			if err := validateSCIMMemberUsersExist(ctx, st, preToAdd); err != nil {
				h.writeGroupMutationError(w, err)
				return
			}
		}

		reservedSet := make(map[string]struct{}, len(preToAdd))
		attemptReserved := make([]string, 0, len(preToAdd))
		for _, uid := range preToAdd {
			created, err := h.d.ReserveGroupMemberSlot(ctx, preGroup.ID, store.GroupMemberTypeUser, uid)
			if err != nil {
				releaseSlots(preGroup.ID, attemptReserved, nil)
				h.writeGroupMutationError(w, err)
				return
			}
			reservedSet[uid] = struct{}{}
			if created {
				attemptReserved = append(attemptReserved, uid)
			}
		}

		err = st.WithTx(ctx, func(tx store.Store) error {
			if err := tx.LockGroupRow(ctx, id); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return errSCIMNotFound
				}
				return fmt.Errorf("lock group row: %w", err)
			}

			txGroup, err := tx.GetGroup(ctx, id)
			if errors.Is(err, store.ErrNotFound) || !isSCIMEligibleGroup(txGroup) {
				return errSCIMNotFound
			}
			if err != nil {
				return fmt.Errorf("load group in tx: %w", err)
			}

			// Re-verify ancestor-aware governance inside the transaction before writing.
			if err := checkSCIMGroupGovernance(ctx, tx, txGroup.ID); err != nil {
				return err
			}

			if spec.setExternalID {
				newExtID := strings.TrimSpace(spec.externalID)
				if newExtID != "" && newExtID != txGroup.SCIMExternalID {
					if other, err := tx.GetGroupBySCIMExternalID(ctx, newExtID); err == nil && other != nil && other.ID != txGroup.ID {
						return errSCIMUniqueness
					} else if err != nil && !errors.Is(err, store.ErrNotFound) {
						return fmt.Errorf("check group externalId uniqueness: %w", err)
					}
				}
				txGroup.SCIMExternalID = newExtID
			}
			if spec.setDisplayName {
				txGroup.Name = spec.displayName
			}
			txGroup.SCIMManaged = true

			if err := tx.UpdateGroup(ctx, txGroup); err != nil {
				if errors.Is(err, store.ErrAlreadyExists) {
					return errSCIMUniqueness
				}
				return fmt.Errorf("update group: %w", err)
			}

			addedUsers = nil
			removedUsers = nil
			desktopLosses = nil
			if spec.replaceMembers || spec.patchMemberOps != nil {
				txMembers, err := tx.GetGroupMembers(ctx, txGroup.ID)
				if err != nil {
					return fmt.Errorf("load group members in tx: %w", err)
				}
				toAdd, toRemove, err := computeUserMemberDiff(ctx, tx, txMembers, spec)
				if err != nil {
					return fmt.Errorf("compute group member diff in tx: %w", err)
				}

				// If concurrent membership changes require additional quota slots
				// not yet reserved outside the transaction, abort and retry the
				// reservation pass outside WithTx to prevent DB pool / SQLite
				// self-deadlocks.
				for _, uid := range toAdd {
					if _, already := reservedSet[uid]; !already {
						return errRetryGroupMemberReservation
					}
				}

				if err := validateSCIMMemberUsersExist(ctx, tx, toAdd); err != nil {
					return err
				}

				// Last-owner guard: refuse removing the final role="owner" member.
				if len(toRemove) > 0 {
					memberRoleByUser := make(map[string]string, len(txMembers))
					for _, m := range txMembers {
						if m.MemberType == store.GroupMemberTypeUser {
							memberRoleByUser[m.MemberID] = m.Role
						}
					}
					ownersRemoved := 0
					for _, uid := range toRemove {
						if memberRoleByUser[uid] == store.GroupMemberRoleOwner {
							ownersRemoved++
						}
					}
					if ownersRemoved > 0 {
						totalOwners, err := tx.CountGroupMembersByRole(ctx, txGroup.ID, store.GroupMemberRoleOwner)
						if err != nil {
							return fmt.Errorf("count group owners: %w", err)
						}
						if ownersRemoved >= totalOwners {
							return errSCIMGroupLastOwner
						}
					}
				}

				for _, uid := range toAdd {
					m := &store.GroupMember{
						GroupID:    txGroup.ID,
						MemberType: store.GroupMemberTypeUser,
						MemberID:   uid,
						Role:       store.GroupMemberRoleMember,
						AddedAt:    now,
						AddedBy:    "scim",
					}
					if err := tx.AddGroupMember(ctx, m); err != nil && !errors.Is(err, store.ErrAlreadyExists) {
						return fmt.Errorf("add group member: %w", err)
					}
					addedUsers = append(addedUsers, uid)
				}

				for _, uid := range toRemove {
					if err := tx.RemoveGroupMember(ctx, txGroup.ID, store.GroupMemberTypeUser, uid); err != nil && !errors.Is(err, store.ErrNotFound) {
						return fmt.Errorf("remove group member: %w", err)
					}
					removedUsers = append(removedUsers, uid)
				}
				if len(removedUsers) > 0 {
					var dErr error
					desktopLosses, dErr = h.d.RevokeDesktopGrantsOnGroupChangeTx(ctx, tx, removedUsers)
					if dErr != nil {
						return dErr
					}
				}
			}

			// TOCTOU closure re-check AFTER writes (holding write locks) to ensure
			// no concurrent system role binding, parent edge, or access constraint
			// changed the group's closure authority before commit.
			if err := checkSCIMGroupGovernance(ctx, tx, txGroup.ID); err != nil {
				return err
			}
			if err := h.d.RecheckGroupClosureTx(ctx, tx, txGroup.ID, preClosure); err != nil {
				return err
			}

			afterSummary, _ := json.Marshal(struct {
				AddedCount   int `json:"added_count"`
				RemovedCount int `json:"removed_count"`
			}{
				AddedCount:   len(addedUsers),
				RemovedCount: len(removedUsers),
			})
			record := &store.MutationAuditRecord{
				MutationType: AuditTypeGroupUpdate,
				TargetType:   "group",
				TargetID:     txGroup.ID,
				AfterSummary: string(afterSummary),
				Timestamp:    now,
			}
			h.d.ApplyAuditActor(ctx, record)
			if err := tx.CreateMutationAudit(ctx, record); err != nil {
				return fmt.Errorf("audit group update: %w", err)
			}

			updatedGroup = *txGroup
			return nil
		})
		if errors.Is(err, errRetryGroupMemberReservation) {
			releaseSlots(preGroup.ID, attemptReserved, nil)
			continue
		}
		if err != nil {
			releaseSlots(preGroup.ID, attemptReserved, nil)
			h.writeGroupMutationError(w, err)
			return
		}
		reservedOrder = attemptReserved
		committed = true
		break
	}
	if !committed {
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   "group membership changed concurrently; retry the request",
		})
		return
	}

	// Release any pre-reserved slots that were not actually added, plus slots
	// freed by removals.
	actuallyAdded := make(map[string]struct{}, len(addedUsers))
	for _, uid := range addedUsers {
		actuallyAdded[uid] = struct{}{}
	}
	releaseSlots(updatedGroup.ID, reservedOrder, actuallyAdded)
	for _, uid := range removedUsers {
		h.d.ReleaseGroupMemberSlot(ctx, updatedGroup.ID, store.GroupMemberTypeUser, uid)
	}

	if len(removedUsers) > 0 {
		h.d.EnqueueGroupChangeLoss(ctx, removedUsers)
	}
	h.d.NotifyDesktopMemberLosses(ctx, desktopLosses)
	if len(addedUsers) > 0 || len(removedUsers) > 0 {
		h.d.PublishConduitAuthzChanged("")
		for _, uid := range addedUsers {
			h.d.InvalidatePooledGroupCacheForUser(uid)
		}
		for _, uid := range removedUsers {
			h.d.InvalidatePooledGroupCacheForUser(uid)
		}
	}

	h.d.EmitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:             auditevent.SCIMActionGroupSync,
		Principal:          scimPrincipalFromContext(ctx),
		ResourceID:         updatedGroup.ID,
		GroupSyncOperation: spec.syncOp,
		SourceIP:           h.d.ClientIP(r),
	})

	sel := scim.ParseAttributeSelection(r.URL.Query())
	scimGroup, err := h.buildSCIMGroup(ctx, st, &updatedGroup, sel.Includes("members"))
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to build group response"})
		return
	}
	scim.WriteJSON(w, http.StatusOK, scim.ProjectGroup(scimGroup, sel))
}

// computeUserMemberDiff scopes membership diffs strictly to SCIM-visible human
// member_type=="user" rows so non-human users (test_fixture, test_*_admin,
// federated, DevUserID), agent rows, and nested child-group memberships remain
// untouched, and retained users preserve their existing owner/admin/member roles.
func computeUserMemberDiff(ctx context.Context, st store.Store, existing []store.GroupMember, spec scimGroupMutationSpec) (toAdd []string, toRemove []string, err error) {
	if !spec.replaceMembers && spec.patchMemberOps == nil {
		return nil, nil, nil
	}

	rawUserIDs := make([]string, 0, len(existing))
	seenRaw := make(map[string]struct{}, len(existing))
	for _, m := range existing {
		if m.MemberType != store.GroupMemberTypeUser {
			continue
		}
		if _, seen := seenRaw[m.MemberID]; !seen {
			seenRaw[m.MemberID] = struct{}{}
			rawUserIDs = append(rawUserIDs, m.MemberID)
		}
	}

	var usersByID map[string]*store.User
	if len(rawUserIDs) > 0 {
		usersByID, err = st.GetUsersByIDs(ctx, rawUserIDs)
		if err != nil {
			return nil, nil, fmt.Errorf("load existing group member users: %w", err)
		}
	}

	existingUsers := make(map[string]struct{}, len(rawUserIDs))
	currentOrder := make([]string, 0, len(rawUserIDs))
	for _, uid := range rawUserIDs {
		if !isSCIMVisibleUser(usersByID[uid]) {
			continue
		}
		existingUsers[uid] = struct{}{}
		currentOrder = append(currentOrder, uid)
	}
	sort.Strings(currentOrder)

	var desired []string
	if spec.replaceMembers {
		desired = spec.desiredMembers
	} else {
		desired = spec.patchMemberOps.ApplyMembers(currentOrder)
	}

	desiredSet := make(map[string]struct{}, len(desired))
	for _, uid := range desired {
		if _, dup := desiredSet[uid]; dup {
			continue
		}
		desiredSet[uid] = struct{}{}
		if _, exists := existingUsers[uid]; !exists {
			toAdd = append(toAdd, uid)
		}
	}
	for _, uid := range currentOrder {
		if _, keep := desiredSet[uid]; !keep {
			toRemove = append(toRemove, uid)
		}
	}
	return toAdd, toRemove, nil
}

// HandleDeleteGroup handles DELETE /scim/v2/Groups/{id}.
func (h *SCIMHandlers) HandleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "group not found"})
		return
	}

	ctx := r.Context()
	now := h.nowUTC()
	st := h.d.Store()

	preGroup, err := st.GetGroup(ctx, id)
	if errors.Is(err, store.ErrNotFound) || !isSCIMEligibleGroup(preGroup) {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusNotFound, Detail: "group not found"})
		return
	}
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to load group"})
		return
	}
	if err := checkSCIMGroupGovernance(ctx, st, preGroup.ID); err != nil {
		h.writeGroupMutationError(w, err)
		return
	}
	preClosure, err := h.d.GroupClosureAuthority(ctx, st, preGroup.ID)
	if err != nil {
		scim.WriteError(w, &scim.ProtocolError{Status: http.StatusInternalServerError, Detail: "failed to evaluate group authority closure"})
		return
	}

	var (
		deletedMembers []store.GroupMember
		lossUserIDs    []string
		desktopLosses  []DesktopMemberLoss
	)
	err = st.WithTx(ctx, func(tx store.Store) error {
		desktopLosses = nil
		if err := tx.LockGroupRow(ctx, id); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errSCIMNotFound
			}
			return fmt.Errorf("lock group row: %w", err)
		}

		txGroup, err := tx.GetGroup(ctx, id)
		if errors.Is(err, store.ErrNotFound) || !isSCIMEligibleGroup(txGroup) {
			return errSCIMNotFound
		}
		if err != nil {
			return fmt.Errorf("load group in tx: %w", err)
		}

		if err := checkSCIMGroupGovernance(ctx, tx, txGroup.ID); err != nil {
			return err
		}
		if err := h.d.RecheckGroupClosureTx(ctx, tx, txGroup.ID, preClosure); err != nil {
			return err
		}

		members, err := tx.GetGroupMembers(ctx, txGroup.ID)
		if err != nil {
			return fmt.Errorf("load group members before delete: %w", err)
		}
		deletedMembers = members

		// Resolve direct and transitive child-group user members before the
		// delete cascades edges, matching interactive deleteGroup.
		lossUserIDs, err = h.d.TransitiveGroupMemberUsersTx(ctx, tx, txGroup.ID)
		if err != nil {
			return fmt.Errorf("resolve transitive group members before delete: %w", err)
		}

		if err := tx.DeleteGroup(ctx, txGroup.ID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return errSCIMNotFound
			}
			return fmt.Errorf("delete group: %w", err)
		}
		if len(lossUserIDs) > 0 {
			var dErr error
			desktopLosses, dErr = h.d.RevokeDesktopGrantsOnGroupChangeTx(ctx, tx, lossUserIDs)
			if dErr != nil {
				return dErr
			}
		}

		beforeSummary, _ := json.Marshal(struct {
			Slug        string `json:"slug"`
			MemberCount int    `json:"member_count"`
		}{
			Slug:        txGroup.Slug,
			MemberCount: len(deletedMembers),
		})
		record := &store.MutationAuditRecord{
			MutationType:  AuditTypeGroupDelete,
			TargetType:    "group",
			TargetID:      txGroup.ID,
			BeforeSummary: string(beforeSummary),
			Timestamp:     now,
		}
		h.d.ApplyAuditActor(ctx, record)
		if err := tx.CreateMutationAudit(ctx, record); err != nil {
			return fmt.Errorf("audit group delete: %w", err)
		}
		return nil
	})
	if err != nil {
		h.writeGroupMutationError(w, err)
		return
	}

	// Release quota slots for every deleted membership row (user, agent, group).
	for _, m := range deletedMembers {
		h.d.ReleaseGroupMemberSlot(ctx, id, m.MemberType, m.MemberID)
	}
	if len(lossUserIDs) > 0 {
		h.d.EnqueueGroupChangeLoss(ctx, lossUserIDs)
	}
	h.d.NotifyDesktopMemberLosses(ctx, desktopLosses)
	h.d.InvalidatePooledGroupCacheAll()
	h.d.PublishConduitAuthzChanged("")

	h.d.EmitSCIMAuditEvent(ctx, auditevent.SCIMEventInput{
		Action:             auditevent.SCIMActionGroupSync,
		Principal:          scimPrincipalFromContext(ctx),
		ResourceID:         id,
		GroupSyncOperation: auditevent.SCIMGroupSyncDelete,
		SourceIP:           h.d.ClientIP(r),
	})

	w.WriteHeader(http.StatusNoContent)
}

func (h *SCIMHandlers) writeGroupMutationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errSCIMNotFound):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusNotFound,
			Detail: "group not found",
		})
	case errors.Is(err, errSCIMUniqueness):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeUniqueness,
			Detail:   "a group with that externalId already exists",
		})
	case errors.Is(err, errSCIMGroupGovernanceSysRole):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusForbidden,
			Detail: errSCIMGroupGovernanceSysRole.Error(),
		})
	case errors.Is(err, errSCIMGroupGovernanceConstraint):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusForbidden,
			Detail: errSCIMGroupGovernanceConstraint.Error(),
		})
	case errors.Is(err, ErrGroupClosureChanged):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   "group authority closure changed concurrently; retry the request",
		})
	case errors.Is(err, errSCIMGroupLastOwner):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusConflict,
			ScimType: scim.ScimTypeMutability,
			Detail:   errSCIMGroupLastOwner.Error(),
		})
	case errors.Is(err, errSCIMGroupInvalidMember):
		scim.WriteError(w, &scim.ProtocolError{
			Status:   http.StatusBadRequest,
			ScimType: scim.ScimTypeInvalidValue,
			Detail:   errSCIMGroupInvalidMember.Error(),
		})
	case errors.Is(err, ErrQuotaExceeded):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusTooManyRequests,
			Detail: "group member quota exceeded",
		})
	case errors.Is(err, ErrQuotaLockContention):
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusTooManyRequests,
			Detail: "group member quota temporarily unavailable; retry shortly",
		})
	default:
		scim.WriteError(w, &scim.ProtocolError{
			Status: http.StatusInternalServerError,
			Detail: "internal server error",
		})
	}
}
