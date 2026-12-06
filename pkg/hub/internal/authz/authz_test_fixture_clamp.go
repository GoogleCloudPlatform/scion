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
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// TestFixtureGrantClamp caps the hub-level authority of a hub test identity
// (store.User.Kind == test_fixture) where the authorization service reads
// role bindings, so the cap holds whatever path produced a grant: a direct
// binding, a group the identity was added to, a group that gains a binding
// later, or a group the identity created.
//
// For a binding list that includes a test-fixture user principal, every
// system-scoped binding is dropped except those of the hub-member and
// hub-viewer system roles (the grants syncHubRoleGrants gives a member or
// viewer). Project-scoped bindings are untouched: a test identity works in
// projects like any member. Lists that contain no test-fixture user
// principal pass through unchanged, so no other principal's grants change.
//
// Invariant: the clamp recognizes a test identity only by a USER principal
// present in the same list (it reads that principal's kind whenever the
// list holds a system-scoped binding, before classifying any role). A
// caller that evaluates a group's bindings in a list without the member
// user, and then merges the result into a user's authority outside the
// clamp, bypasses it. Callers must resolve a user's
// authority with the user principal and its groups in one list (as the
// authorization service does), never by merging group-only results.
//
// The clamp is keyed only on the stored kind. It costs nothing for a list
// with no system-scoped binding; otherwise it reads each user principal's
// kind once per process, and classifies system roles (once per role) only
// for a test identity (TestFixtureClampCache). Other principals never cause
// a role-definition read, so request-level memo counts are unaffected.
type TestFixtureGrantClamp struct {
	store.Store
	cache   *TestFixtureClampCache
	callers hubdeps.Callers
}

// Cache returns the shared TestFixtureClampCache for this clamp wrapper.
func (c *TestFixtureGrantClamp) Cache() *TestFixtureClampCache {
	if c == nil {
		return nil
	}
	return c.cache
}

// RoleAllowedCount returns the number of cached role-class entries.
func (c *TestFixtureClampCache) RoleAllowedCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.roleAllowed)
}

// HasFixture reports whether userID is cached in the fixture-kind map.
func (c *TestFixtureClampCache) HasFixture(userID string) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.fixture[userID]
	return ok
}

// Cross-request authz-result cache audit (ptone/scion#8648, design §4.2.3):
// View-as-member clamps bindings per request via ctx, so no cross-request cache
// may store authorization results or binding lists keyed only by user ID.
// Audited all *Cache types in pkg/hub/authz*.go and pkg/hub/auth*.go:
//   - ProjectAdmissionCache (authz_boundary.go), MintEligibilityCache
//     (authz_boundary.go), DelegationCeilingCache (authz_delegation_ceiling.go),
//     and AuthzInputMemo (authz_request_inputs.go) are all request/call-scoped
//     and live inside the clamped request context.
//   - TestFixtureClampCache (below) is process-wide, but caches only immutable
//     metadata (user Kind/ExpiresAt and seeded role-definition classification),
//     never authorization results or user binding lists.

// TestFixtureClampCache holds the clamp's lookups. One cache is shared by
// the server's authorization service and every transaction-bound one
// (Server.authzFor), so each user's kind and each role's class are read
// once.
type TestFixtureClampCache struct {
	mu sync.Mutex
	// kinds caches each user's stored kind and identity expiry, read by
	// KindForPrincipalVia. Both are immutable (pkg/ent/schema/user.go), so
	// an entry never goes stale.
	kinds map[string]PrincipalKind
	// fixture caches whether a user ID is a test fixture. It is derived
	// from kinds (written whenever kinds is) and kept for the member
	// clamp's readers.
	fixture map[string]bool
	// roleAllowed caches, per role definition ID, whether it is the
	// hub-member or hub-viewer system role a test identity may hold. Only
	// successful lookups are cached; a failed lookup is retried on the next
	// read and, meanwhile, its bindings are dropped.
	roleAllowed map[string]bool
	// roleIsSuperAdmin caches, per role definition ID, whether it is the
	// seeded super-admin system role for view-as-member D2 synthesis. Only
	// super-admin is a strict superset of hub-member (hub-admin is additive on
	// top of hub-member and does not include hub-member permissions on its
	// own), so D2 synthesis triggers only when super-admin was dropped and no
	// hub-member/hub-viewer binding remains. Only successful lookups are cached.
	roleIsSuperAdmin map[string]bool
	// hubMemberRoleID caches the seeded system hub-member role definition ID
	// for view-as-member D2 synthesis. Only a successful lookup is cached.
	hubMemberRoleID string
	// adminTier reports whether an admin test identity kind is enabled on
	// this hub (Server.testAdminTierEnabled). Nil means every admin kind is
	// off, so an authorization service built without the server's wiring
	// gives an admin-kind identity no authority.
	adminTier func(kind string) bool
	// now is the clock of the admin-kind expiry checks. Nil means
	// time.Now.
	now func() time.Time
	// policyDenied, when set, is told about every test-admin policy
	// refusal the authorization service makes (decide step 0c: class
	// permission; CanDelegate: class delegation), for
	// Server.recordTestAdminPolicyDenial.
	policyDenied func(ctx context.Context, userID, class, subject string)
}

// PrincipalIsCagedTestAdmin reports whether the user principal userID is
// subject to the test-admin policy: an admin-kind test identity (read
// through KindForPrincipal) while an admin kind is enabled. When the
// service's store is not the clamped store (no kind cache, and so no tier
// switch), the kind is read uncached and every admin-kind identity is
// caged whatever the tier: such an identity holds no authority without
// the tier anyway, so this only fails closed. A read error is returned and
// callers deny. A service without a store has no users to cage.
func (a *AuthzService) PrincipalIsCagedTestAdmin(ctx context.Context, userID string) (bool, error) {
	if a == nil || a.store == nil {
		return false, nil
	}
	if cache := a.KindCache(); cache != nil && !cache.adminTierOn() {
		return false, nil
	}
	k, err := a.KindForPrincipal(ctx, userID)
	if err != nil {
		return true, err
	}
	return k.IsTestAdmin(), nil
}

// ReportTestAdminPolicyDenial passes a test-admin policy refusal to the
// server's audit hook, when one is wired.
func (a *AuthzService) ReportTestAdminPolicyDenial(ctx context.Context, userID, class, subject string) {
	cache := a.KindCache()
	if cache == nil {
		return
	}
	cache.mu.Lock()
	hook := cache.policyDenied
	cache.mu.Unlock()
	if hook != nil {
		hook(ctx, userID, class, subject)
	}
}

// adminTierOn reports whether any admin test identity kind is enabled.
func (c *TestFixtureClampCache) adminTierOn() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	tier := c.adminTier
	c.mu.Unlock()
	return tier != nil && (tier(store.UserKindTestHubAdmin) || tier(store.UserKindTestSuperAdmin))
}

// TestAdminTierHooks provides the server's admin test-identity tier switch and
// clock to the test-identity grant clamp. Zero value fails closed (every admin
// test-identity kind is treated as off).
type TestAdminTierHooks struct {
	Enabled func(kind string) bool
	Now     func() time.Time
}

// TestFixtureClampCacheMax bounds the kind cache; it is reset when full.
const TestFixtureClampCacheMax = 10000

// WrapAuthzStoreWithTestFixtureClampWired wraps s with the clamp and a new
// cache configured at construction with tier, policyDenied, and callers. A nil
// store is returned unchanged. A nil callers on a non-nil store is a
// programming error (the view-as-member clamp could not read its marker) and
// panics rather than building a clamp that skips it.
func WrapAuthzStoreWithTestFixtureClampWired(s store.Store, tier TestAdminTierHooks, policyDenied func(ctx context.Context, userID, class, subject string), callers hubdeps.Callers) store.Store {
	if s == nil {
		return nil
	}
	if callers == nil {
		panic("hub: test fixture clamp requires a Callers seam")
	}
	return &TestFixtureGrantClamp{
		Store: s,
		cache: &TestFixtureClampCache{
			adminTier:    tier.Enabled,
			now:          tier.Now,
			policyDenied: policyDenied,
		},
		callers: callers,
	}
}

// ShareTestFixtureClampCache makes dst's clamp use src's cache. Both must
// be clamped stores; otherwise it does nothing. The cache carries the admin
// tier switch and clock, so a transaction-bound service evaluates admin
// kinds exactly like the server's.
func ShareTestFixtureClampCache(dst, src store.Store) {
	d, ok1 := dst.(*TestFixtureGrantClamp)
	s, ok2 := src.(*TestFixtureGrantClamp)
	if ok1 && ok2 && s.cache != nil {
		d.cache = s.cache
	}
}

// PrincipalKind is the stored kind of a user principal, as read by
// KindForPrincipalVia, the one place hub code reads it for an
// authorization or containment decision.
type PrincipalKind struct {
	// Found is false when the user has no row (or the ID is malformed).
	// A principal that was not found is never human: callers that admit
	// only humans refuse it.
	Found bool
	// Kind is one of the store.UserKind* values when Found.
	Kind string
	// ExpiresAt is the identity's immutable expiry (test identity kinds).
	ExpiresAt *time.Time
}

// IsHuman reports whether the principal is an existing human user.
func (k PrincipalKind) IsHuman() bool { return k.Found && k.Kind == store.UserKindHuman }

// IsTestAdmin reports whether the principal is an admin-kind test identity.
func (k PrincipalKind) IsTestAdmin() bool { return k.Found && store.IsTestAdminKind(k.Kind) }

// IsFederated reports whether the principal is a federated account.
func (k PrincipalKind) IsFederated() bool { return k.Found && k.Kind == store.UserKindFederated }

// IsTestIdentity reports whether the principal is any test identity kind.
func (k PrincipalKind) IsTestIdentity() bool {
	return k.Found && (k.Kind == store.UserKindTestFixture || store.IsTestAdminKind(k.Kind))
}

// ErrUnknownPrincipalKind is returned for a user row whose kind this binary
// does not recognize. Callers fail closed on it as on a read error: an
// unknown kind never resolves to human or to full authority.
var ErrUnknownPrincipalKind = errors.New("user principal has an unrecognized kind")

// ClassifyUserKind classifies a user row already read from the store. An
// empty kind reads as human (the column default); any value outside the
// known kinds is ErrUnknownPrincipalKind.
func ClassifyUserKind(u *store.User) (PrincipalKind, error) {
	if u == nil {
		return PrincipalKind{}, nil
	}
	switch u.Kind {
	case "", store.UserKindHuman:
		return PrincipalKind{Found: true, Kind: store.UserKindHuman}, nil
	case store.UserKindTestFixture, store.UserKindTestHubAdmin, store.UserKindTestSuperAdmin:
		return PrincipalKind{Found: true, Kind: u.Kind, ExpiresAt: u.ExpiresAt}, nil
	case store.UserKindFederated:
		return PrincipalKind{Found: true, Kind: u.Kind}, nil
	}
	return PrincipalKind{}, fmt.Errorf("%w: user %s", ErrUnknownPrincipalKind, u.ID)
}

// KindForPrincipalVia is the one kind read behind every kind-driven site:
// the member and admin grant clamps, the JWT row block, CanDelegate's
// grantee refusal, the issuer refusal, the access-token create refusal,
// super-admin reconciliation and the creation-time provenance stamp. It
// reads through users and caches each successful read of an existing row
// in cache (nil means uncached). It fails closed: a store error other than
// a missing user, or an unrecognized kind, is returned and never cached,
// and callers deny on it. A missing or malformed user ID reports
// Found=false with no error and is not cached.
func KindForPrincipalVia(ctx context.Context, users store.UserStore, cache *TestFixtureClampCache, userID string) (PrincipalKind, error) {
	if cache != nil {
		cache.mu.Lock()
		k, ok := cache.kinds[userID]
		cache.mu.Unlock()
		if ok {
			return k, nil
		}
	}
	k, _, err := KindAndRowForPrincipal(ctx, users, userID)
	if err != nil || !k.Found {
		return k, err
	}
	if cache != nil {
		cache.mu.Lock()
		if cache.kinds == nil || len(cache.kinds) >= TestFixtureClampCacheMax {
			cache.kinds = make(map[string]PrincipalKind)
			cache.fixture = make(map[string]bool)
		}
		if cache.fixture == nil {
			cache.fixture = make(map[string]bool)
		}
		cache.kinds[userID] = k
		cache.fixture[userID] = k.Kind == store.UserKindTestFixture
		cache.mu.Unlock()
	}
	return k, nil
}

// KindAndRowForPrincipal is KindForPrincipalVia's uncached read, for the
// callers that also need the row's other immutable test identity fields
// (the provenance stamp needs issued_by). Same fail-closed contract.
func KindAndRowForPrincipal(ctx context.Context, users store.UserStore, userID string) (PrincipalKind, *store.User, error) {
	u, found, err := lookupUserForKind(ctx, users, userID)
	if err != nil || !found {
		return PrincipalKind{}, nil, err
	}
	k, err := ClassifyUserKind(u)
	if err != nil {
		return PrincipalKind{}, nil, err
	}
	return k, u, nil
}

// LookupUserKind reports whether a user is a member-tier test identity
// (kind test_fixture), and whether the user row exists, through
// KindForPrincipalVia (uncached). It fails closed: a store error other
// than a missing user, or an unrecognized kind, returns the error, and
// callers must treat that as "clamp or deny", never as an ordinary user. A
// missing or malformed user ID has no row and so no grants to clamp; it
// reports isFixture=false, found=false.
func LookupUserKind(ctx context.Context, users store.UserStore, userID string) (isFixture, found bool, err error) {
	k, err := KindForPrincipalVia(ctx, users, nil, userID)
	if err != nil || !k.Found {
		return false, k.Found, err
	}
	return k.Kind == store.UserKindTestFixture, true, nil
}

// lookupUserForKind is the user-row read behind KindForPrincipalVia. It has
// the same fail-closed contract: a missing or malformed user ID reports
// found=false with no error; any other store error is returned.
func lookupUserForKind(ctx context.Context, users store.UserStore, userID string) (u *store.User, found bool, err error) {
	u, err = users.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return u, true, nil
}

// allowedRoles reports, for each role definition ID in ids, whether it is
// the hub-member or hub-viewer system role. IDs it cannot classify (a
// lookup failed or the role is missing) are reported false, so their
// bindings are dropped; only successful lookups are cached.
func (c *TestFixtureGrantClamp) allowedRoles(ctx context.Context, ids []string) map[string]bool {
	out := make(map[string]bool, len(ids))
	var missing []string
	c.cache.mu.Lock()
	for _, id := range ids {
		if v, ok := c.cache.roleAllowed[id]; ok {
			out[id] = v
		} else {
			missing = append(missing, id)
		}
	}
	c.cache.mu.Unlock()
	if len(missing) == 0 {
		return out
	}
	defs, err := c.GetRoleDefinitionsByIDs(ctx, missing)
	if err != nil {
		return out
	}
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()
	if c.cache.roleAllowed == nil || len(c.cache.roleAllowed) >= TestFixtureClampCacheMax {
		c.cache.roleAllowed = make(map[string]bool)
		c.cache.roleIsSuperAdmin = make(map[string]bool)
	}
	if c.cache.roleIsSuperAdmin == nil {
		c.cache.roleIsSuperAdmin = make(map[string]bool)
	}
	for _, id := range missing {
		rd, ok := defs[id]
		if !ok || rd == nil {
			continue
		}
		// Only the seeded (System) hub-member and hub-viewer roles count.
		v := rd.System && rd.ScopeType == store.RoleScopeSystem && (rd.Name == store.SystemRoleHubMember || rd.Name == store.SystemRoleHubViewer)
		c.cache.roleAllowed[id] = v
		c.cache.roleIsSuperAdmin[id] = rd.System && rd.ScopeType == store.RoleScopeSystem && rd.Name == store.SystemRoleSuperAdmin
		out[id] = v
	}
	return out
}

// kindResolver resolves the PrincipalKind for a single user ID during binding
// clamping. Existing store-wrap paths use defaultKindResolver (cached
// KindForPrincipalVia); the N-principal preload path supplies an in-memory
// resolver over already-fetched user rows so it issues zero GetUser queries.
type kindResolver func(ctx context.Context, userID string) (PrincipalKind, error)

func (c *TestFixtureGrantClamp) defaultKindResolver(ctx context.Context, userID string) (PrincipalKind, error) {
	return KindForPrincipalVia(ctx, c.Store, c.cache, userID)
}

// isSuperAdminRole reports whether roleDefID is the cached seeded super-admin
// system role (populated by allowedRoles).
func (c *TestFixtureGrantClamp) isSuperAdminRole(roleDefID string) bool {
	if c.cache == nil {
		return false
	}
	c.cache.mu.Lock()
	v := c.cache.roleIsSuperAdmin[roleDefID]
	c.cache.mu.Unlock()
	return v
}

// clampWith drops the system-scoped bindings a test identity may not hold when
// principals include a test-fixture user. When a list has a system-scoped
// binding it reads each user principal's kind (cached per user); only for a
// test identity does it classify the system roles (cached per role), so
// any other principal costs at most one cached kind read and no role
// lookup, and its bindings are returned unchanged. If a user's kind cannot
// be read it returns the error: every caller then fails closed (the request
// is denied), so an unreadable kind never leaves grants unclamped.
func (c *TestFixtureGrantClamp) clampWith(ctx context.Context, principals []store.PrincipalRef, bindings []*store.RoleBinding, kindOf kindResolver) ([]*store.RoleBinding, error) {
	var systemRoleIDs []string
	for _, b := range bindings {
		if b != nil && b.ScopeType == store.RoleScopeSystem {
			systemRoleIDs = append(systemRoleIDs, b.RoleDefinitionID)
		}
	}
	if len(systemRoleIDs) == 0 {
		return bindings, nil
	}
	fixture := false
	for _, p := range principals {
		if p.Type != store.RoleBindingPrincipalUser {
			continue
		}
		k, err := kindOf(ctx, p.ID)
		if err != nil {
			// Fail closed by design: on a cold cache, an unreadable kind
			// denies this request for ANY principal whose binding list has
			// a system-scoped binding (members and viewers included, since
			// the kind is read before roles are classified), not only for
			// test identities.
			return nil, err
		}
		if k.Found && k.Kind == store.UserKindTestFixture {
			fixture = true
			break
		}
	}
	if !fixture {
		return bindings, nil
	}
	allowed := c.allowedRoles(ctx, systemRoleIDs)
	out := make([]*store.RoleBinding, 0, len(bindings))
	for _, b := range bindings {
		if b != nil && b.ScopeType == store.RoleScopeSystem && !allowed[b.RoleDefinitionID] {
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

// adminTierEnabled reports whether the admin test identity kind is enabled,
// per the cache's wiring. Unwired means off.
func (c *TestFixtureClampCache) adminTierEnabled(kind string) bool {
	c.mu.Lock()
	fn := c.adminTier
	c.mu.Unlock()
	return fn != nil && fn(kind)
}

// clock returns the cache's clock, or time.Now.
func (c *TestFixtureClampCache) clock() time.Time {
	c.mu.Lock()
	fn := c.now
	c.mu.Unlock()
	if fn == nil {
		return time.Now()
	}
	return fn()
}

// ClampTestAdmin is the admin-kind sibling of clamp, applied at the same
// store-wrap point to every binding list the authorization service reads
// (ptone/scion#4240, admin tier). It changes nothing for a list without an
// admin-kind (test_hub_admin or test_super_admin) user principal. For a
// list with one it applies the decide-time checks:
//
//   - the identity's kind is not enabled on this hub (the startup gate is
//     off, for example after a restart without the flag): every binding is
//     dropped, so the identity has no authority, even on a path that did
//     not run the JWT row block;
//   - the identity has no expiry, or has expired: every binding is dropped;
//   - a system-scoped binding held directly by the identity with no expiry,
//     an expiry after the identity's, or outside its activation window
//     (IsBindingActive) is dropped. The issuance binding carries the
//     identity's expiry, so it stays until then.
//
// Group and project-scoped bindings of a live, enabled identity pass
// through: the identity is faithful to a human of its role there. Like
// clamp, it reads each user principal's kind (cached) and fails closed on a
// read error or an unrecognized kind. It shares clamp's invariant: it sees
// an admin-kind identity only through a USER principal in the same list,
// so callers must evaluate a user's group bindings in one list with the
// user principal.
func (c *TestFixtureGrantClamp) ClampTestAdmin(ctx context.Context, principals []store.PrincipalRef, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return c.clampTestAdminWith(ctx, principals, bindings, c.defaultKindResolver)
}

func (c *TestFixtureGrantClamp) clampTestAdminWith(ctx context.Context, principals []store.PrincipalRef, bindings []*store.RoleBinding, kindOf kindResolver) ([]*store.RoleBinding, error) {
	if len(bindings) == 0 {
		return bindings, nil
	}
	var admins map[string]PrincipalKind
	for _, p := range principals {
		if p.Type != store.RoleBindingPrincipalUser {
			continue
		}
		k, err := kindOf(ctx, p.ID)
		if err != nil {
			return nil, err
		}
		if k.IsTestAdmin() {
			if admins == nil {
				admins = make(map[string]PrincipalKind, 1)
			}
			admins[p.ID] = k
		}
	}
	if len(admins) == 0 {
		return bindings, nil
	}
	now := c.cache.clock()
	for _, k := range admins {
		if !c.cache.adminTierEnabled(k.Kind) || k.ExpiresAt == nil || !now.Before(*k.ExpiresAt) {
			return []*store.RoleBinding{}, nil
		}
	}
	out := make([]*store.RoleBinding, 0, len(bindings))
	for _, b := range bindings {
		if b == nil {
			continue
		}
		if b.ScopeType == store.RoleScopeSystem && b.PrincipalType == store.RoleBindingPrincipalUser {
			if k, ok := admins[b.PrincipalID]; ok {
				if b.ExpiresAt == nil || b.ExpiresAt.After(*k.ExpiresAt) || !IsBindingActive(b, now) {
					continue
				}
			}
		}
		out = append(out, b)
	}
	return out, nil
}

// containsUserPrincipal reports whether principals includes the given user ID.
func containsUserPrincipal(principals []store.PrincipalRef, userID string) bool {
	for _, p := range principals {
		if p.Type == store.RoleBindingPrincipalUser && p.ID == userID {
			return true
		}
	}
	return false
}

// hubMemberRoleDefID returns the seeded system hub-member role definition ID,
// caching a successful lookup on c.cache. Returns "" if not found or on error.
func (c *TestFixtureGrantClamp) hubMemberRoleDefID(ctx context.Context) string {
	if c.cache != nil {
		c.cache.mu.Lock()
		id := c.cache.hubMemberRoleID
		c.cache.mu.Unlock()
		if id != "" {
			return id
		}
	}
	rd, err := c.GetRoleDefinitionByName(ctx, store.SystemRoleHubMember, store.RoleScopeSystem)
	if err != nil || rd == nil || !rd.System || rd.ID == "" {
		return ""
	}
	if c.cache != nil {
		c.cache.mu.Lock()
		c.cache.hubMemberRoleID = rd.ID
		c.cache.mu.Unlock()
	}
	return rd.ID
}

// ClampViewAsMember drops every system-scoped binding whose role is not
// hub-member or hub-viewer when ctx carries the view-as-member marker for a
// user present in principals (ptone/scion#8648). Project-scoped bindings pass
// through untouched.
//
// Decision D2: when at least one system-scoped binding was dropped and no
// hub-member or hub-viewer system binding remains, an in-memory hub-member
// system binding is synthesized for the user so an admin who holds only
// super-admin sees a faithful member view. Because hub-member permissions are
// a strict subset of the dropped admin roles, this never exceeds real
// authority.
func (c *TestFixtureGrantClamp) ClampViewAsMember(ctx context.Context, principals []store.PrincipalRef, bindings []*store.RoleBinding) []*store.RoleBinding {
	if c.callers == nil {
		// Unreachable through the constructor; grant nothing rather than skip
		// the clamp.
		return nil
	}
	uid, ok := c.callers.ViewAsMember(ctx)
	if !ok || !containsUserPrincipal(principals, uid) {
		return bindings
	}
	var systemRoleIDs []string
	for _, b := range bindings {
		if b != nil && b.ScopeType == store.RoleScopeSystem {
			systemRoleIDs = append(systemRoleIDs, b.RoleDefinitionID)
		}
	}
	if len(systemRoleIDs) == 0 {
		return bindings
	}
	allowed := c.allowedRoles(ctx, systemRoleIDs)
	out := make([]*store.RoleBinding, 0, len(bindings))
	droppedSuperAdmin := false
	hasAllowedSystem := false
	for _, b := range bindings {
		if b != nil && b.ScopeType == store.RoleScopeSystem {
			if !allowed[b.RoleDefinitionID] {
				if c.isSuperAdminRole(b.RoleDefinitionID) {
					droppedSuperAdmin = true
				}
				continue
			}
			hasAllowedSystem = true
		}
		out = append(out, b)
	}
	if droppedSuperAdmin && !hasAllowedSystem {
		if hubMemberID := c.hubMemberRoleDefID(ctx); hubMemberID != "" {
			out = append(out, &store.RoleBinding{
				ID:               "synthetic:view-as-member:hub-member:" + uid,
				PrincipalType:    store.RoleBindingPrincipalUser,
				PrincipalID:      uid,
				RoleDefinitionID: hubMemberID,
				ScopeType:        store.RoleScopeSystem,
				ScopeID:          "",
			})
		}
	}
	return out
}

// ClampAllWith applies the member clamp, its admin-kind sibling, and the
// view-as-member session clamp using kindOf to classify user principals.
// Callers MUST pass a single user's principal list — never a multi-user batch —
// because one test identity would clamp the entire list and an expired/disabled
// test admin would empty it.
func (c *TestFixtureGrantClamp) ClampAllWith(ctx context.Context, principals []store.PrincipalRef, bindings []*store.RoleBinding, kindOf kindResolver) ([]*store.RoleBinding, error) {
	bindings, err := c.clampWith(ctx, principals, bindings, kindOf)
	if err != nil {
		return nil, err
	}
	bindings, err = c.clampTestAdminWith(ctx, principals, bindings, kindOf)
	if err != nil {
		return nil, err
	}
	return c.ClampViewAsMember(ctx, principals, bindings), nil
}

// clampAll applies the member clamp, its admin-kind sibling, and the
// view-as-member session clamp.
func (c *TestFixtureGrantClamp) clampAll(ctx context.Context, principals []store.PrincipalRef, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return c.ClampAllWith(ctx, principals, bindings, c.defaultKindResolver)
}

func (c *TestFixtureGrantClamp) ListRoleBindingsForPrincipals(ctx context.Context, principals []store.PrincipalRef, scopeTypes []string, scopeIDs []string) ([]*store.RoleBinding, error) {
	bindings, err := c.Store.ListRoleBindingsForPrincipals(ctx, principals, scopeTypes, scopeIDs)
	if err != nil {
		return bindings, err
	}
	return c.clampAll(ctx, principals, bindings)
}

func (c *TestFixtureGrantClamp) ListRoleBindingsForPrincipal(ctx context.Context, principalType, principalID string) ([]*store.RoleBinding, error) {
	bindings, err := c.Store.ListRoleBindingsForPrincipal(ctx, principalType, principalID)
	if err != nil {
		return bindings, err
	}
	return c.clampAll(ctx, []store.PrincipalRef{{Type: principalType, ID: principalID}}, bindings)
}

// ClampTestIdentityBindings applies the test identity grant clamps (member
// and admin kind) to bindings read through st, a store handle other than
// the authorization service's (for example a governance check reading
// inside its own transaction). The admin tier switch and clock come from
// authz's clamp, so an admin-kind identity is evaluated exactly as the
// authorization service evaluates it; a nil authz, or one without the
// wiring, leaves every admin kind off. Kind reads go through st, reusing the
// request-local AuthzInputMemo in ctx when present and unmasked (and uncached
// otherwise). principals must be the list the bindings were read for. A
// kind-read error is returned.
func ClampTestIdentityBindings(ctx context.Context, st store.Store, authz *AuthzService, principals []store.PrincipalRef, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	// The view-as-member marker is read through the service's own Callers
	// seam. A nil authz or a service without the seam grants nothing (the
	// clamp fails closed); a hub caller with no service passes its Callers
	// explicitly through ClampTestIdentityBindingsWith.
	var callers hubdeps.Callers
	if authz != nil {
		callers = authz.callers
	}
	return ClampTestIdentityBindingsWith(ctx, st, callers, authz, principals, bindings)
}

// ClampTestIdentityBindingsWith is ClampTestIdentityBindings with the Callers
// seam supplied by the caller. A nil callers grants nothing.
func ClampTestIdentityBindingsWith(ctx context.Context, st store.Store, callers hubdeps.Callers, authz *AuthzService, principals []store.PrincipalRef, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	cache := &TestFixtureClampCache{}
	if src := authz.KindCache(); src != nil {
		src.mu.Lock()
		cache.adminTier, cache.now = src.adminTier, src.now
		src.mu.Unlock()
	}
	c := &TestFixtureGrantClamp{Store: st, cache: cache, callers: callers}
	if memo := AuthzInputMemoFromContext(ctx); memo != nil && ctx.Err() == nil {
		return c.ClampAllWith(ctx, principals, bindings, func(ctx context.Context, userID string) (PrincipalKind, error) {
			u, err := memo.getUser(ctx, st, userID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
					return PrincipalKind{}, nil
				}
				return PrincipalKind{}, err
			}
			return ClassifyUserKind(u)
		})
	}
	return c.clampAll(ctx, principals, bindings)
}

// ClampBindingsForUser applies the test identity clamps (member and admin
// kind) to bindings read for userID outside the authorization service:
// the user's direct bindings, or the bindings of the user's groups read in
// a separate list. The user principal is passed to the clamps explicitly,
// so a group-only read is still evaluated with its member user (the
// clamps' invariant). authz supplies the admin tier wiring (see
// ClampTestIdentityBindings). A kind-read error is returned; callers fail
// closed.
func ClampBindingsForUser(ctx context.Context, st store.Store, authz *AuthzService, userID string, bindings []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return ClampTestIdentityBindings(ctx, st, authz, []store.PrincipalRef{{Type: store.RoleBindingPrincipalUser, ID: userID}}, bindings)
}
