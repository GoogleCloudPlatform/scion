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

package authz

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authz/accessconstraint"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Account-status rule outside decide.
//
// CheckUserAccount loads a user principal's users row and applies
// ActiveUserPredicate, the rule decide's account-status gate
// (principalStatusGate) applies. The checks below call it, so they cannot
// drift from decide:
//   - requireActiveUser (project access) and the dev_local ceiling checks;
//   - UnifiedAuthMiddleware, when it accepts a hub user token or a
//     development token, so that the development user is held to the same
//     rule as any other user with a record, on every request, whichever
//     handler serves it;
//   - the user access token checks (ValidateToken, bearerStillValid);
//   - the live-connection checks (conduitUserStatus, relayUserIdentity,
//     conduitRenewalIdentity);
//   - the deferred-fire principal check (scheduledUserAccount, called by
//     resolveFireUser).
//
// For the checks listed above, CheckUserAccount is the one implementation
// of the rule: none of them reads the account status itself. Callers that
// already hold a *store.User row (for example inside a transaction or after
// loading the row to inspect other fields) call UserAccountActive instead of
// comparing user.Status inline, which delegates to the same
// ActiveUserPredicate.
//
// The rule: an existing users row with status active passes. A missing row
// denies a local user (user, dev); a federated user with no row passes
// through to the binding check. Every other status (suspended, invited,
// pending, or any status added later) denies. A lookup fault denies and is
// reported as such (IsProjectAccessLookupFault), never as an inactive user.

// UserRowReader is the users-row lookup CheckUserAccount needs.
type UserRowReader interface {
	GetUser(ctx context.Context, id string) (*store.User, error)
}

// CheckUserAccount loads principal's users row through users and applies
// ActiveUserPredicate to it. It returns the row when the lookup found one
// (even when the rule denies it, so a caller can tell a suspended account
// from another refusal) and the predicate's error. A nil users reader, and
// a lookup that returns neither a row nor an error, is a lookup fault; the
// latter also wraps ErrUserLookupNoRow. Principals that are not users pass
// with no lookup.
func CheckUserAccount(ctx context.Context, users UserRowReader, principal authzkernel.PrincipalContext) (*store.User, error) {
	if accessconstraint.NormalizePrincipalType(string(principal.Kind)) != store.RoleBindingPrincipalUser {
		return nil, nil
	}
	if IsNilUserRowReader(users) {
		return nil, projectAccessLookupFault(fmt.Errorf("%w: user lookup failed: no user store", ErrProjectAccessDenied))
	}
	user, err := users.GetUser(ctx, principal.ID)
	if err == nil && user == nil {
		// Neither a row nor an error: a store inconsistency, not a
		// decision about the account.
		return nil, projectAccessLookupFault(fmt.Errorf("%w: %w", ErrProjectAccessDenied, ErrUserLookupNoRow))
	}
	if err != nil {
		user = nil
	}
	return user, ActiveUserPredicate(principal, user, err)
}

// ErrUserLookupNoRow is wrapped by CheckUserAccount's fault for a lookup
// that returned neither a row nor an error.
var ErrUserLookupNoRow = errors.New("user lookup returned no user")

// IsNilUserRowReader reports whether r is nil, including a typed nil
// pointer (or other nilable value) held in the interface. Comparing the
// interface, or an interface it is asserted to, with nil does not detect a
// typed nil, because the interface still carries the dynamic type; the
// readers passed here are of arbitrary concrete types, so reflection is
// used rather than a list of known types. reflect.ValueOf yields the
// dynamic (concrete) kind, never reflect.Interface, so that kind is not
// listed.
func IsNilUserRowReader(r UserRowReader) bool {
	if r == nil {
		return true
	}
	v := reflect.ValueOf(r)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	}
	return false
}

// AccountRefusal classifies CheckUserAccount's result.
type AccountRefusal int

const (
	// AccountAllowed: the rule passed.
	AccountAllowed AccountRefusal = iota
	// AccountLookupFault: the users row could not be read.
	AccountLookupFault
	// AccountMissing: no users row (store.ErrNotFound) for a local user.
	AccountMissing
	// AccountSuspended: the row's status is suspended.
	AccountSuspended
	// AccountNotActive: the row exists with any other non-active status.
	AccountNotActive
)

// ClassifyUserAccount maps CheckUserAccount's (user, err) to an
// AccountRefusal.
func ClassifyUserAccount(user *store.User, err error) AccountRefusal {
	switch {
	case err == nil:
		return AccountAllowed
	case IsProjectAccessLookupFault(err):
		return AccountLookupFault
	case user == nil:
		return AccountMissing
	case user.Status == store.UserStatusSuspended:
		return AccountSuspended
	default:
		return AccountNotActive
	}
}

// AccountRefusalReason is a short, stable cause for logs and conduit
// verdicts. It never carries an email or a user id.
func AccountRefusalReason(r AccountRefusal) string {
	switch r {
	case AccountLookupFault:
		return "user lookup failed"
	case AccountMissing:
		return "user not found"
	case AccountSuspended:
		return "user suspended"
	case AccountNotActive:
		return "user not active"
	default:
		return ""
	}
}

// DevUserPrincipal is the principal CheckUserAccount evaluates for the
// development user.
func DevUserPrincipal() authzkernel.PrincipalContext {
	return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindDev, ID: principal.DevUserID}
}

// UserAccountActive reports whether an already-loaded users row satisfies
// ActiveUserPredicate (the shared account-status rule). A nil row returns
// false. Use this when the caller already holds a *store.User row (for
// example inside a transaction or after loading the row to inspect other
// fields); use CheckUserAccount when looking up the row by principal ID.
func UserAccountActive(user *store.User) bool {
	if user == nil {
		return false
	}
	return ActiveUserPredicate(authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindUser, ID: user.ID}, user, nil) == nil
}
