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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authz/accessconstraint"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ErrCodeManagedByDefaultUserRole is the 409 Conflict error code returned when
// a caller attempts to create, replace, or delete a system-scope RoleBinding
// on the canonical hub-members group via the Role Bindings API.
const ErrCodeManagedByDefaultUserRole = "managed_by_default_user_role"

// writeHubMembersBindingManagedError writes the 409 managed_by_default_user_role
// refusal for Role Bindings API mutations targeting the hub-members group's
// system-scope binding.
func writeHubMembersBindingManagedError(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, ErrCodeManagedByDefaultUserRole,
		"The hub-members system role binding is managed by the Default User Role setting (server.auth.default_user_role). Change it in Admin > Server Config.",
		map[string]interface{}{
			"managed_by":    "server.auth.default_user_role",
			"settings_path": "/admin/server-config",
		})
}

// DefaultUserRoleWarningCode identifies why a configured custom
// server.auth.default_user_role is currently falling back to "member".
const (
	DefaultUserRoleWarningExperimentDisabled = "experiment_disabled"
	DefaultUserRoleWarningRoleNotFound       = "role_not_found"
	DefaultUserRoleWarningRoleIneligible     = "role_ineligible"
	DefaultUserRoleWarningLookupError        = "lookup_error"
)

// DefaultUserRoleWarning describes an active fallback when the configured
// server.auth.default_user_role cannot be applied.
type DefaultUserRoleWarning struct {
	Code           string `json:"code"`
	ConfiguredRole string `json:"configured_role"`
	EffectiveRole  string `json:"effective_role"`
	Message        string `json:"message"`
}

// EligibleDefaultRole is a lightweight summary of a custom system-scope role
// definition that is eligible for server.auth.default_user_role.
type EligibleDefaultRole struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// IneligibleDefaultRole describes a custom system-scope role definition that
// cannot be selected for server.auth.default_user_role, along with the reason
// and any blocking permissions.
type IneligibleDefaultRole struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	Description         string   `json:"description,omitempty"`
	Reason              string   `json:"reason"`
	BlockingPermissions []string `json:"blocking_permissions,omitempty"`
}

// unsupportedDefaultUserRolePermissions lists bare catalog write permissions
// that cannot be carried by a custom system-scope default user role
// (ptone/scion#7779, ptone/scion#8288, ptone/scion#10374). Global-only write
// twins (skill.*_global, template.*_global) and catalog read/list permissions
// (skill.{read,list}, template.{read,list}, harness_config.{read,list} —
// contained to the global catalog by filterHubWideCatalogGrants) are permitted.
var unsupportedDefaultUserRolePermissions = map[string]struct{}{
	"skill.create":          {},
	"skill.update":          {},
	"skill.delete":          {},
	"template.create":       {},
	"template.update":       {},
	"template.delete":       {},
	"harness_config.create": {},
	"harness_config.update": {},
	"harness_config.delete": {},
}

// isBuiltinDefaultUserRole reports whether value is empty or one of the
// canonical built-in default user roles ("member" or "viewer").
func isBuiltinDefaultUserRole(value string) bool {
	return value == "" || value == store.UserRoleMember || value == store.UserRoleViewer
}

// unsupportedPermissionsForDefaultUserRole returns a sorted, deduplicated list
// of any permissions in perms that are not eligible for a custom default user role.
func unsupportedPermissionsForDefaultUserRole(perms []string) []string {
	var seen map[string]struct{}
	for _, p := range perms {
		if _, bad := unsupportedDefaultUserRolePermissions[p]; bad {
			if seen == nil {
				seen = make(map[string]struct{})
			}
			seen[p] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// checkCustomDefaultUserRoleEligible verifies that rd is a custom system-scope
// role definition containing no unsupported catalog permissions and not
// colliding with reserved built-in default_user_role names.
func checkCustomDefaultUserRoleEligible(rd *store.RoleDefinition) error {
	if rd == nil {
		return errors.New("role definition is nil")
	}
	if isBuiltinDefaultUserRole(rd.Name) || rd.Name == store.UserRoleAdmin {
		return fmt.Errorf("role name %q is reserved and cannot be selected as a custom default user role", rd.Name)
	}
	if rd.ScopeType != store.RoleScopeSystem {
		return fmt.Errorf("role %q has scope %q; must be %q", rd.Name, rd.ScopeType, store.RoleScopeSystem)
	}
	if rd.System {
		return fmt.Errorf("built-in system role %q cannot be selected as a custom default user role", rd.Name)
	}
	if bad := unsupportedPermissionsForDefaultUserRole(rd.Permissions); len(bad) > 0 {
		return fmt.Errorf("role %q contains permissions not supported on default_user_role: %s", rd.Name, strings.Join(bad, ", "))
	}
	return nil
}

// resolvedDefaultUserRole is the result of resolving server.auth.default_user_role.
type resolvedDefaultUserRole struct {
	// BuiltinRole is always store.UserRoleMember or store.UserRoleViewer.
	// When CustomRole is non-nil or a fallback occurred, BuiltinRole is "member".
	BuiltinRole string
	// CustomRole is non-nil only when an eligible custom system-scope role is active.
	CustomRole *store.RoleDefinition
	// Warning is non-nil when a non-built-in configured value fell back to "member".
	Warning *DefaultUserRoleWarning
}

// resolveDefaultUserRole resolves configured against the store when
// customEnabled is true. When logWarning is true (runtime provisioning and
// demotion), any fallback to "member" is logged via slog.Warn; GET handlers
// pass logWarning=false to populate default_user_role_warning without log spam.
func resolveDefaultUserRole(ctx context.Context, st store.Store, configured string, customEnabled, logWarning bool) resolvedDefaultUserRole {
	var res resolvedDefaultUserRole
	switch {
	case configured == "" || configured == store.UserRoleMember:
		res = resolvedDefaultUserRole{BuiltinRole: store.UserRoleMember}
	case configured == store.UserRoleViewer:
		res = resolvedDefaultUserRole{BuiltinRole: store.UserRoleViewer}
	case !customEnabled:
		res = resolvedDefaultUserRole{
			BuiltinRole: store.UserRoleMember,
			Warning: &DefaultUserRoleWarning{
				Code:           DefaultUserRoleWarningExperimentDisabled,
				ConfiguredRole: configured,
				EffectiveRole:  store.UserRoleMember,
				Message:        fmt.Sprintf("Configured default_user_role %q requires experiment %s; falling back to %q.", configured, experiments.CustomDefaultUserRole, store.UserRoleMember),
			},
		}
	case st == nil:
		res = resolvedDefaultUserRole{
			BuiltinRole: store.UserRoleMember,
			Warning: &DefaultUserRoleWarning{
				Code:           DefaultUserRoleWarningRoleNotFound,
				ConfiguredRole: configured,
				EffectiveRole:  store.UserRoleMember,
				Message:        fmt.Sprintf("Configured default_user_role %q could not be resolved; falling back to %q.", configured, store.UserRoleMember),
			},
		}
	default:
		rd, err := st.GetRoleDefinitionByName(ctx, configured, store.RoleScopeSystem)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				res = resolvedDefaultUserRole{
					BuiltinRole: store.UserRoleMember,
					Warning: &DefaultUserRoleWarning{
						Code:           DefaultUserRoleWarningRoleNotFound,
						ConfiguredRole: configured,
						EffectiveRole:  store.UserRoleMember,
						Message:        fmt.Sprintf("Configured default_user_role %q was not found as a system-scope role; falling back to %q.", configured, store.UserRoleMember),
					},
				}
			} else {
				slog.Error("default_user_role store lookup failed; falling back to member",
					"configured_role", configured,
					"error", err)
				res = resolvedDefaultUserRole{
					BuiltinRole: store.UserRoleMember,
					Warning: &DefaultUserRoleWarning{
						Code:           DefaultUserRoleWarningLookupError,
						ConfiguredRole: configured,
						EffectiveRole:  store.UserRoleMember,
						Message:        fmt.Sprintf("Failed to look up configured default_user_role %q; falling back to %q.", configured, store.UserRoleMember),
					},
				}
			}
		} else if eligErr := checkCustomDefaultUserRoleEligible(rd); eligErr != nil {
			res = resolvedDefaultUserRole{
				BuiltinRole: store.UserRoleMember,
				Warning: &DefaultUserRoleWarning{
					Code:           DefaultUserRoleWarningRoleIneligible,
					ConfiguredRole: configured,
					EffectiveRole:  store.UserRoleMember,
					Message:        fmt.Sprintf("Configured default_user_role %q is not eligible (%s); falling back to %q.", configured, eligErr.Error(), store.UserRoleMember),
				},
			}
		} else {
			res = resolvedDefaultUserRole{
				BuiltinRole: store.UserRoleMember,
				CustomRole:  rd,
			}
		}
	}
	if logWarning && res.Warning != nil && res.Warning.Code != DefaultUserRoleWarningLookupError {
		slog.Warn("default_user_role falling back to member",
			"code", res.Warning.Code,
			"configured_role", res.Warning.ConfiguredRole,
			"effective_role", res.Warning.EffectiveRole,
			"message", res.Warning.Message)
	}
	return res
}

// defaultUserRoleValidationError marks a client validation error (HTTP 422)
// as distinct from an internal store lookup error (HTTP 500).
type defaultUserRoleValidationError struct {
	msg string
}

func (e *defaultUserRoleValidationError) Error() string { return e.msg }

// validateDefaultUserRoleSetting validates value for server.auth.default_user_role
// when custom default user roles are enabled. Returns (nil, nil) for built-in
// values ("", "member", "viewer") and the eligible RoleDefinition for custom roles.
func validateDefaultUserRoleSetting(ctx context.Context, st store.Store, value string) (*store.RoleDefinition, error) {
	if isBuiltinDefaultUserRole(value) {
		return nil, nil
	}
	if value == store.UserRoleAdmin {
		return nil, &defaultUserRoleValidationError{
			msg: fmt.Sprintf("invalid server.auth.default_user_role %q: \"admin\" cannot be used as the default user role", value),
		}
	}
	if st == nil {
		return nil, &defaultUserRoleValidationError{
			msg: fmt.Sprintf("invalid server.auth.default_user_role %q: must be \"member\" or \"viewer\"", value),
		}
	}
	rd, err := st.GetRoleDefinitionByName(ctx, value, store.RoleScopeSystem)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &defaultUserRoleValidationError{
				msg: fmt.Sprintf("invalid server.auth.default_user_role %q: system-scope role definition not found", value),
			}
		}
		return nil, fmt.Errorf("lookup role definition %q: %w", value, err)
	}
	if eligErr := checkCustomDefaultUserRoleEligible(rd); eligErr != nil {
		return nil, &defaultUserRoleValidationError{
			msg: fmt.Sprintf("invalid server.auth.default_user_role %q: %s", value, eligErr.Error()),
		}
	}
	return rd, nil
}

// writeDefaultUserRoleExperimentDisabled writes the 412 experiment_disabled
// refusal when saving a custom server.auth.default_user_role while
// hub.custom_default_user_role is off.
func writeDefaultUserRoleExperimentDisabled(w http.ResponseWriter) {
	writeError(w, http.StatusPreconditionFailed, ErrCodeExperimentDisabled,
		"custom server.auth.default_user_role is not enabled on this Hub (experiment "+experiments.CustomDefaultUserRole+" is off): enable it, or use \"member\" or \"viewer\"",
		map[string]interface{}{"experiment": experiments.CustomDefaultUserRole})
}

// validateDefaultUserRoleSave enforces the experiment gate, custom-role
// eligibility, and CanDelegate check for PUT /api/v1/admin/server-config in
// both file and DB modes. Returns true if the save may proceed; otherwise it
// has already written the HTTP error response.
func (s *Server) validateDefaultUserRoleSave(w http.ResponseWriter, r *http.Request, candidate, stored string) bool {
	if isBuiltinDefaultUserRole(candidate) {
		return true
	}
	// Echoing an already-stored custom value passes whether the experiment is
	// off or on, so saving other settings on the page is never blocked.
	if candidate == stored {
		return true
	}
	if !s.experimentEnabled(experiments.CustomDefaultUserRole) {
		writeDefaultUserRoleExperimentDisabled(w)
		return false
	}
	rd, err := validateDefaultUserRoleSetting(r.Context(), s.store, candidate)
	if err != nil {
		var valErr *defaultUserRoleValidationError
		if errors.As(err, &valErr) {
			writeSettingsFieldError(w, "server.auth.default_user_role", valErr.Error())
			return false
		}
		slog.Error("PUT server-config: failed to validate default_user_role", "role", candidate, "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to validate default_user_role", nil)
		return false
	}
	if rd != nil && s.authzService != nil {
		user := GetUserIdentityFromContext(r.Context())
		if user == nil {
			writeForbidden(w, "cannot set server.auth.default_user_role: unauthenticated")
			return false
		}
		decision := s.authzService.CanDelegate(r.Context(), user, GrantDescriptor{
			Type:                  GrantTypeCustomRole,
			CustomRolePermissions: rd.Permissions,
			ScopeType:             store.RoleScopeSystem,
		})
		if !decision.Allowed {
			writeForbidden(w, "cannot set server.auth.default_user_role: "+decision.Reason)
			return false
		}
	}
	return true
}

// listDefaultRoles partitions all custom system-scope role definitions into
// eligible and ineligible lists for server.auth.default_user_role, each sorted
// by name. Built-in system roles and non-system-scope roles are excluded from
// both lists.
func listDefaultRoles(ctx context.Context, st store.Store) ([]EligibleDefaultRole, []IneligibleDefaultRole) {
	if st == nil {
		return nil, nil
	}
	defs, err := st.ListRoleDefinitions(ctx)
	if err != nil {
		slog.Warn("GET server-config: failed to list role definitions for default_user_role", "error", err)
		return nil, nil
	}
	var eligible []EligibleDefaultRole
	var ineligible []IneligibleDefaultRole
	for _, rd := range defs {
		if rd == nil || rd.ScopeType != store.RoleScopeSystem || rd.System {
			continue
		}
		if isBuiltinDefaultUserRole(rd.Name) || rd.Name == store.UserRoleAdmin {
			ineligible = append(ineligible, IneligibleDefaultRole{
				ID:          rd.ID,
				Name:        rd.Name,
				Description: rd.Description,
				Reason:      fmt.Sprintf("role name %q is reserved and cannot be selected as a custom default user role", rd.Name),
			})
			continue
		}
		if bad := unsupportedPermissionsForDefaultUserRole(rd.Permissions); len(bad) > 0 {
			ineligible = append(ineligible, IneligibleDefaultRole{
				ID:                  rd.ID,
				Name:                rd.Name,
				Description:         rd.Description,
				Reason:              fmt.Sprintf("contains unsupported permissions: %s", strings.Join(bad, ", ")),
				BlockingPermissions: bad,
			})
			continue
		}
		eligible = append(eligible, EligibleDefaultRole{
			ID:          rd.ID,
			Name:        rd.Name,
			Description: rd.Description,
		})
	}
	sort.Slice(eligible, func(i, j int) bool {
		return eligible[i].Name < eligible[j].Name
	})
	sort.Slice(ineligible, func(i, j int) bool {
		return ineligible[i].Name < ineligible[j].Name
	})
	return eligible, ineligible
}

// populateDefaultUserRoleView attaches default_user_role_warning (when a
// fallback is active) and eligible_default_roles / ineligible_default_roles
// (when the experiment is enabled) to a GET /api/v1/admin/server-config response.
func (s *Server) populateDefaultUserRoleView(ctx context.Context, resp *ServerConfigResponse) {
	if resp == nil {
		return
	}
	customEnabled := s.experimentEnabled(experiments.CustomDefaultUserRole)
	configured := ""
	if resp.Server != nil && resp.Server.Auth != nil {
		configured = resp.Server.Auth.DefaultUserRole
	}
	res := resolveDefaultUserRole(ctx, s.store, configured, customEnabled, false)
	resp.DefaultUserRoleWarning = res.Warning
	if customEnabled && s.store != nil {
		resp.EligibleDefaultRoles, resp.IneligibleDefaultRoles = listDefaultRoles(ctx, s.store)
	}
}

// configuredCustomDefaultUserRole returns the configured custom default user
// role name, or "" when server.auth.default_user_role is unset or names a
// built-in/reserved role ("member", "viewer", "admin").
func (s *Server) configuredCustomDefaultUserRole() string {
	configured := s.DefaultUserRole()
	if isBuiltinDefaultUserRole(configured) || configured == store.UserRoleAdmin {
		return ""
	}
	return configured
}

// roleIsBoundToHubMembers reports whether roleDefID is currently bound to the
// canonical hub-members group at system scope. Used by updateRoleDefinition to
// keep the #7779 unsupported-permission guard active even if the role is
// renamed away from server.auth.default_user_role.
func roleIsBoundToHubMembers(ctx context.Context, st store.Store, roleDefID string) (bool, error) {
	if st == nil {
		return false, nil
	}
	group, err := st.GetGroupBySlug(ctx, hubMembersSlug)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("lookup hub-members group: %w", err)
	}
	bindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalGroup, group.ID)
	if err != nil {
		return false, fmt.Errorf("list hub-members role bindings: %w", err)
	}
	for _, b := range bindings {
		if b.ScopeType == store.RoleScopeSystem && b.RoleDefinitionID == roleDefID {
			return true, nil
		}
	}
	return false, nil
}

// resolveHubMembersTargetRole resolves the system-scope RoleDefinition that the
// canonical hub-members group should hold for the given default_user_role
// setting and hub.custom_default_user_role experiment state.
//   - When configured resolves to an eligible custom role, returns that role.
//   - On transient store lookup error, returns an error so callers do not
//     clobber the existing group binding.
//   - Otherwise ("", "member", "viewer", experiment disabled, or missing /
//     ineligible custom role fallback), returns the built-in hub-member role.
func resolveHubMembersTargetRole(ctx context.Context, st store.Store, configured string, customEnabled, logWarning bool) (*store.RoleDefinition, error) {
	res := resolveDefaultUserRole(ctx, st, configured, customEnabled, logWarning)
	if res.Warning != nil && res.Warning.Code == DefaultUserRoleWarningLookupError {
		return nil, fmt.Errorf("resolve custom default user role %q: %s", configured, res.Warning.Message)
	}
	if res.CustomRole != nil {
		return res.CustomRole, nil
	}
	rd, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	if err != nil {
		return nil, fmt.Errorf("hub-member role definition lookup: %w", err)
	}
	return rd, nil
}

// reconcileHubMembersGroupBindingTx converges the canonical hub-members group's
// system-scope role bindings inside an active transaction (tx) to exactly one
// unconditional binding pointing to targetRD.
//
// When replacing an existing binding and gs is non-nil, it delegates to
// GovernanceService.ReplaceRoleBindingTx so the replacement shares the exact
// atomic replace, invited-user guard, constraint-admin lockout check, and
// audit hook path used by POST /api/v1/admin/role-bindings/replace.
func reconcileHubMembersGroupBindingTx(
	ctx context.Context,
	tx store.Store,
	gs *accessconstraint.GovernanceService,
	hubMembersGroupID string,
	targetRD *store.RoleDefinition,
	createdBy string,
	auditHook func(ctx context.Context, tx store.Store, existing, created *store.RoleBinding, oldRD, newRD *store.RoleDefinition) error,
) (bool, error) {
	bindings, err := tx.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalGroup, hubMembersGroupID)
	if err != nil {
		return false, fmt.Errorf("list hub-members role bindings: %w", err)
	}

	var sysBindings []*store.RoleBinding
	for _, b := range bindings {
		if b != nil && b.ScopeType == store.RoleScopeSystem {
			sysBindings = append(sysBindings, b)
		}
	}

	// Fast path: already holds exactly one unconditional binding to targetRD.
	if len(sysBindings) == 1 &&
		sysBindings[0].RoleDefinitionID == targetRD.ID &&
		sysBindings[0].NotBefore == nil &&
		sysBindings[0].ExpiresAt == nil {
		return false, nil
	}

	newBinding := &store.RoleBinding{
		RoleDefinitionID: targetRD.ID,
		PrincipalType:    store.RoleBindingPrincipalGroup,
		PrincipalID:      hubMembersGroupID,
		ScopeType:        store.RoleScopeSystem,
		ScopeID:          "",
		CreatedBy:        createdBy,
	}

	createOne := func() (*store.RoleBinding, error) {
		return tx.CreateRoleBinding(ctx, newBinding)
	}
	deleteOne := func(id string) error {
		if err := tx.DeleteRoleBinding(ctx, id); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	}

	// Zero existing system bindings: create the single binding.
	if len(sysBindings) == 0 {
		created, err := createOne()
		if err != nil {
			if errors.Is(err, store.ErrAlreadyExists) {
				return false, nil
			}
			return false, fmt.Errorf("create hub-members role binding: %w", err)
		}
		if auditHook != nil {
			if err := auditHook(ctx, tx, nil, created, nil, targetRD); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	// If an unconditional binding to targetRD already exists among multiple
	// system bindings (e.g. an older binary re-seeded hub-member alongside a
	// custom binding), keep it and delete all other system bindings.
	var keepID string
	for _, b := range sysBindings {
		if b.RoleDefinitionID == targetRD.ID && b.NotBefore == nil && b.ExpiresAt == nil {
			keepID = b.ID
			break
		}
	}
	if keepID != "" {
		for _, b := range sysBindings {
			if b.ID == keepID {
				continue
			}
			if err := deleteOne(b.ID); err != nil {
				return false, fmt.Errorf("delete extra hub-members role binding %s: %w", b.ID, err)
			}
		}
		return true, nil
	}

	// If a windowed (NotBefore/ExpiresAt) binding to targetRD exists, delete it
	// first because the unique index covers (role, principal, scope) regardless
	// of lifecycle window.
	var remaining []*store.RoleBinding
	for _, b := range sysBindings {
		if b.RoleDefinitionID == targetRD.ID {
			if err := deleteOne(b.ID); err != nil {
				return false, fmt.Errorf("delete windowed hub-members role binding %s: %w", b.ID, err)
			}
			continue
		}
		remaining = append(remaining, b)
	}

	if len(remaining) == 0 {
		created, err := createOne()
		if err != nil {
			return false, fmt.Errorf("create hub-members role binding: %w", err)
		}
		if auditHook != nil {
			if err := auditHook(ctx, tx, nil, created, nil, targetRD); err != nil {
				return false, err
			}
		}
		return true, nil
	}

	// Replace the primary existing binding atomically.
	primary := remaining[0]
	if gs != nil {
		if _, err := gs.ReplaceRoleBindingTx(ctx, tx, primary.ID, newBinding, accessconstraint.ReplaceRoleBindingOptions{
			AuditHook: auditHook,
		}); err != nil {
			return false, err
		}
	} else {
		created, err := createOne()
		if err != nil {
			return false, fmt.Errorf("create replacement hub-members role binding: %w", err)
		}
		if err := deleteOne(primary.ID); err != nil {
			return false, fmt.Errorf("delete old hub-members role binding %s: %w", primary.ID, err)
		}
		if auditHook != nil {
			oldRD, _ := tx.GetRoleDefinition(ctx, primary.RoleDefinitionID)
			if err := auditHook(ctx, tx, primary, created, oldRD, targetRD); err != nil {
				return false, err
			}
		}
	}

	// Delete any additional divergent system bindings so exactly one remains.
	for _, extra := range remaining[1:] {
		if err := deleteOne(extra.ID); err != nil {
			return false, fmt.Errorf("delete extra hub-members role binding %s: %w", extra.ID, err)
		}
	}
	return true, nil
}

// syncHubMembersBindingForDefaultRoleTx reconciles the canonical hub-members
// group's system-scope binding inside an active transaction (tx) to match
// newDefaultRole (custom role when customEnabled is true and eligible,
// otherwise built-in hub-member), writing a role-binding audit record in the
// same transaction.
func (s *Server) syncHubMembersBindingForDefaultRoleTx(
	ctx context.Context,
	tx store.Store,
	newDefaultRole string,
	customEnabled bool,
	actorID string,
) (bool, error) {
	if tx == nil {
		return false, nil
	}
	group, err := tx.GetGroupBySlug(ctx, hubMembersSlug)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("lookup hub-members group: %w", err)
	}
	targetRD, err := resolveHubMembersTargetRole(ctx, tx, newDefaultRole, customEnabled, true)
	if err != nil {
		return false, err
	}
	createdBy := actorID
	if createdBy == "" {
		createdBy = store.AdminAPICreatedBy
	}
	return reconcileHubMembersGroupBindingTx(ctx, tx, s.governanceService, group.ID, targetRD, createdBy,
		func(ctx context.Context, tx store.Store, existing, created *store.RoleBinding, _, _ *store.RoleDefinition) error {
			if existing != nil {
				return s.writeRoleBindingAuditTx(ctx, tx, &store.MutationAuditRecord{
					MutationType:      "role_binding_replace",
					TargetType:        "role_binding",
					TargetID:          created.ID,
					BeforeSummary:     roleBindingSummary(existing),
					AfterSummary:      roleBindingSummary(created),
					CanDelegateResult: "allow",
					CanDelegateReason: "server.auth.default_user_role update",
				})
			}
			return s.writeRoleBindingAuditTx(ctx, tx, &store.MutationAuditRecord{
				MutationType:      "role_binding_create",
				TargetType:        "role_binding",
				TargetID:          created.ID,
				AfterSummary:      roleBindingSummary(created),
				CanDelegateResult: "allow",
				CanDelegateReason: "server.auth.default_user_role update",
			})
		},
	)
}

// reconcileHubMembersDefaultRole converges the canonical hub-members group's
// system-scope role binding to match the server's current effective
// default_user_role and hub.custom_default_user_role experiment state.
//
// It performs a fast read-only check first so unrelated settings applies do not
// open a write transaction. Safe when s.store is nil or hub-members is absent.
func (s *Server) reconcileHubMembersDefaultRole(ctx context.Context) {
	if s == nil {
		return
	}
	defaultRole := s.DefaultUserRole()
	if ops := s.GetOperationalSettings(); ops != nil {
		defaultRole = ops.Snapshot().DefaultUserRole
	}
	s.reconcileHubMembersDefaultRoleFor(ctx, defaultRole)
}

func (s *Server) reconcileHubMembersDefaultRoleFor(ctx context.Context, defaultRole string) {
	if s == nil || s.store == nil {
		return
	}
	group, err := s.store.GetGroupBySlug(ctx, hubMembersSlug)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("reconcile hub-members default role: lookup group failed", "error", err)
		}
		return
	}
	customEnabled := s.experimentEnabled(experiments.CustomDefaultUserRole)
	targetRD, err := resolveHubMembersTargetRole(ctx, s.store, defaultRole, customEnabled, false)
	if err != nil {
		slog.Warn("reconcile hub-members default role: resolve target role failed", "error", err)
		return
	}
	bindings, err := s.store.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalGroup, group.ID)
	if err != nil {
		slog.Warn("reconcile hub-members default role: list bindings failed", "error", err)
		return
	}
	var sysCount int
	var matchesTarget bool
	for _, b := range bindings {
		if b != nil && b.ScopeType == store.RoleScopeSystem {
			sysCount++
			if b.RoleDefinitionID == targetRD.ID && b.NotBefore == nil && b.ExpiresAt == nil {
				matchesTarget = true
			}
		}
	}
	if sysCount == 1 && matchesTarget {
		return
	}

	var changed bool
	if err := s.store.WithTx(ctx, func(tx store.Store) error {
		var txErr error
		changed, txErr = s.syncHubMembersBindingForDefaultRoleTx(ctx, tx, defaultRole, customEnabled, store.SystemReconcileCreatedBy)
		return txErr
	}); err != nil {
		slog.Warn("reconcile hub-members default role: failed to update binding",
			"default_role", defaultRole, "target_role", targetRD.Name, "error", err)
		return
	}
	if changed {
		s.publishConduitAuthzChanged(conduitAuthzMatch{})
		slog.Info("reconciled hub-members role binding after runtime config change",
			"group_id", group.ID, "role", targetRD.Name, "role_definition_id", targetRD.ID)
	}
}

// reconcileHubMembersIfRoleMatchesDefault reconciles the canonical hub-members
// group binding when a system-scope role definition write (create, update,
// duplicate, or import) touches a role whose old or new name matches the
// configured custom server.auth.default_user_role.
func (s *Server) reconcileHubMembersIfRoleMatchesDefault(ctx context.Context, scopeType string, names ...string) {
	if s == nil || scopeType != store.RoleScopeSystem {
		return
	}
	configured := s.DefaultUserRole()
	if ops := s.GetOperationalSettings(); ops != nil {
		configured = ops.Snapshot().DefaultUserRole
	}
	if isBuiltinDefaultUserRole(configured) || configured == store.UserRoleAdmin {
		return
	}
	for _, n := range names {
		if n == configured {
			s.reconcileHubMembersDefaultRole(ctx)
			return
		}
	}
}

// startupDefaultUserRoleConfig determines the effective default_user_role and
// whether hub.custom_default_user_role is enabled during New(), before
// OperationalSettings is attached by cmd/server_foreground.go.
//
// Precedence matches OperationalSettings.Snapshot() (Option 1, ptone/scion#2068):
//   - A node-local SCION_SERVER_AUTH_DEFAULTUSERROLE env override wins over
//     DB rows and bootstrap config on this node.
//   - Otherwise, when the DB "access" section row exists, it is authoritative
//     (even when default_user_role is empty, which resolves to "member"), and
//     wins over bootstrap config.
//   - Only when neither env nor DB "access" row is present does startup fall
//     back to cfgDefaultRole.
//   - For the experiment flag, if OperationalSettings is already attached,
//     srv.experimentEnabled is used; otherwise the DB "experiments" row is
//     parsed via opsettings.ParseExperimentsDoc and resolved through
//     srv.experimentEnabledIn.
func startupDefaultUserRoleConfig(ctx context.Context, st store.Store, srv *Server, cfgDefaultRole string) (string, bool) {
	defaultRole := cfgDefaultRole
	if envK := config.LoadEnvKoanf(); envK != nil && envK.Exists("server.auth.default_user_role") {
		defaultRole = envK.String("server.auth.default_user_role")
	} else if st != nil {
		if row, err := st.GetHubSetting(ctx, "access"); err == nil && row != nil {
			var access opsettings.AccessSettings
			if len(bytes.TrimSpace(row.Value)) == 0 {
				defaultRole = ""
			} else if jsonErr := json.Unmarshal(row.Value, &access); jsonErr == nil {
				defaultRole = access.DefaultUserRole
			}
		}
	}

	customEnabled := false
	if srv != nil {
		if srv.GetOperationalSettings() != nil {
			customEnabled = srv.experimentEnabled(experiments.CustomDefaultUserRole)
		} else if st != nil {
			if row, err := st.GetHubSetting(ctx, "experiments"); err == nil && row != nil {
				doc, malformed := opsettings.ParseExperimentsDoc(row.Value)
				customEnabled = srv.experimentEnabledIn(ExperimentsSnapshot{
					Overrides: doc.Overrides,
					Malformed: malformed,
				}, experiments.CustomDefaultUserRole)
			} else {
				customEnabled = srv.experimentEnabled(experiments.CustomDefaultUserRole)
			}
		} else {
			customEnabled = srv.experimentEnabled(experiments.CustomDefaultUserRole)
		}
	}
	return defaultRole, customEnabled
}
