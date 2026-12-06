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

// Request-local authorization input reuse.
//
// This file memoizes principal-bound authorization INPUTS — never
// decisions — for one bounded, read-only evaluation phase of one request,
// so that ComputeCapabilitiesBatch and the list handlers do not reload the
// same principal closure, role bindings, role definitions and
// access-constraint table once per (resource, action) decision.
//
// Non-goals, restated because they bound every function below: no decision,
// capability list or kernel result is ever cached; nothing crosses requests
// or principals; the delegation ceiling's delegator side (GetEffectivePermissions,
// ResolveUserDelegatorAuthority/EvaluateUserDelegatorAuthority/UserRelationshipAuthority,
// CheckAgentHoldsPermission, IsSystemAdmin, MigrationSentinelCeiling) is
// untouched and runs on a masked ctx that this memo is invisible to, except
// for delegation edges, which are the one ceiling input shared per phase.
// decide's relationship candidates run with both keys masked, so lookups
// made there for a progeny source user or a source agent's delegation chain
// never see the requester's memo. The one exception is the project-access
// stage (RelationshipProjectAccessStage): it evaluates the requester's own
// project access and reads the requester's memo through the request
// context; every other relationship stage stays masked.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authz/accessconstraint"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// errAuthzInputsOutOfOrder is returned by principalInputs.Bindings or
// .RoleDefs when called before their dependency has been loaded. This is a
// programming error, never a runtime condition, and the caller (decide,
// ResolveListScopes) fails closed on any non-nil error exactly as it does
// for a store failure.
var errAuthzInputsOutOfOrder = errors.New("authz input handle: dependency not loaded")

// PrincipalKey identifies one principal's memo entry: the normalized
// principal type (NormalizePrincipalType(identity.Type())) and its ID. This
// is exactly the pair AuthorizationPrincipals uses to key its group lookup
// (in authz.go; match by name, not line number, since the call site moves
// as unrelated code lands above it), so two
// references to the same principal — the decision's own principal, a
// messageability target, a delegator reached through a different path —
// always land in the same entry, and different principals never collide.
type PrincipalKey struct{ normType, id string }

func NewPrincipalKey(normType, id string) PrincipalKey {
	return PrincipalKey{normType: normType, id: id}
}

// memoEntry holds one principal's memoized, UNFILTERED authorization inputs:
// the full closure from AuthorizationPrincipals, the bindings for exactly
// that closure with (nil, nil) scope filters, and the role definitions for
// exactly those bindings. Each slot is populated at most once per entry
// (first successful store wins); a failed load is never stored. roleDefs is
// read-only once stored — callers must maps.Clone it before mutating.
type memoEntry struct {
	refs   []store.PrincipalRef
	refsOK bool

	bindings   []*store.RoleBinding
	bindingsOK bool

	// scopeIdx lazily partitions bindings by ScopeID for non-explain
	// evaluations (see BindingsForProject). Built at most once after
	// bindingsOK is set; read-only once populated.
	scopeIdx *BindingScopeIndex

	roleDefs   map[string]*authzkernel.RolePermissions
	roleDefsOK bool
}

// Refs returns the memoized principal closure and whether it has been populated.
func (e *memoEntry) Refs() ([]store.PrincipalRef, bool) {
	if e == nil {
		return nil, false
	}
	return e.refs, e.refsOK
}

// Bindings returns the memoized unfiltered role bindings and whether they have
// been populated.
func (e *memoEntry) Bindings() ([]*store.RoleBinding, bool) {
	if e == nil {
		return nil, false
	}
	return e.bindings, e.bindingsOK
}

// RoleDefs returns the memoized role definitions map and whether it has been
// populated.
func (e *memoEntry) RoleDefs() (map[string]*authzkernel.RolePermissions, bool) {
	if e == nil {
		return nil, false
	}
	return e.roleDefs, e.roleDefsOK
}

// EdgesSnapshot returns a shallow copy of the memoized delegation edges map.
func (m *AuthzInputMemo) EdgesSnapshot() map[string][]*store.DelegationEdge {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string][]*store.DelegationEdge, len(m.edges))
	for k, v := range m.edges {
		out[k] = v
	}
	return out
}

// ConstraintsSnapshot returns the memoized access-constraint slice and whether
// the slot has been loaded.
func (m *AuthzInputMemo) ConstraintsSnapshot() ([]*store.AccessConstraint, bool) {
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.constraints == nil {
		return nil, false
	}
	return *m.constraints, true
}

// indexedBinding pairs a role binding with its original index in
// memoEntry.bindings so BindingsForProject can merge non-project and matching
// project bindings in their exact original relative order.
type indexedBinding struct {
	origIdx int
	binding *store.RoleBinding
}

// BindingScopeIndex partitions a principal's unfiltered bindings by project
// ScopeID so non-explain Decide() calls hand the kernel only bindings that
// could pass scopeApplies for the target resource's project, while preserving
// exact original relative order and rejected-set non-emptiness.
type BindingScopeIndex struct {
	total int
	// nonProject holds every nil binding and every binding whose ScopeType !=
	// ScopeTypeProject (system-scoped plus any unknown scope type, so
	// behaviour matches the unfiltered list), in original order.
	nonProject []indexedBinding
	// byProject maps ScopeID -> project-scoped bindings for that project,
	// in original order.
	byProject map[string][]indexedBinding
	// firstEmptyScopeProj holds the first project-scoped binding with empty
	// ScopeID, if any (always rejected by scopeApplies).
	firstEmptyScopeProj *store.RoleBinding
	// sampleProj holds the first binding from up to two distinct non-empty
	// project ScopeIDs so that whenever any project binding is dropped for a
	// target projectID, one dropped binding can be picked in O(1).
	sampleProj [2]*store.RoleBinding
	// merged caches the capacity-capped per-project slice (protected by
	// AuthzInputMemo.mu).
	merged map[string][]*store.RoleBinding
}

func BuildBindingScopeIndex(bindings []*store.RoleBinding) *BindingScopeIndex {
	idx := &BindingScopeIndex{
		total:     len(bindings),
		byProject: make(map[string][]indexedBinding),
		merged:    make(map[string][]*store.RoleBinding),
	}
	for i, b := range bindings {
		if b != nil && b.ScopeType == authzkernel.ScopeTypeProject {
			if b.ScopeID == "" {
				if idx.firstEmptyScopeProj == nil {
					idx.firstEmptyScopeProj = b
				}
				continue
			}
			idx.byProject[b.ScopeID] = append(idx.byProject[b.ScopeID], indexedBinding{origIdx: i, binding: b})
			if idx.sampleProj[0] == nil {
				idx.sampleProj[0] = b
			} else if idx.sampleProj[1] == nil && idx.sampleProj[0].ScopeID != b.ScopeID {
				idx.sampleProj[1] = b
			}
			continue
		}
		idx.nonProject = append(idx.nonProject, indexedBinding{origIdx: i, binding: b})
	}
	return idx
}

func (idx *BindingScopeIndex) droppedSentinelFor(projectID string) *store.RoleBinding {
	if idx.firstEmptyScopeProj != nil {
		return idx.firstEmptyScopeProj
	}
	if idx.sampleProj[0] != nil && idx.sampleProj[0].ScopeID != projectID {
		return idx.sampleProj[0]
	}
	if idx.sampleProj[1] != nil && idx.sampleProj[1].ScopeID != projectID {
		return idx.sampleProj[1]
	}
	return nil
}

func (idx *BindingScopeIndex) BuildForProject(projectID string) []*store.RoleBinding {
	var proj []indexedBinding
	if projectID != "" {
		proj = idx.byProject[projectID]
	}
	kept := len(idx.nonProject) + len(proj)
	var sentinel *store.RoleBinding
	if kept < idx.total {
		// At least one project-scoped binding was dropped; keep one dropped
		// binding (always rejected by scopeApplies and never stripped by
		// ApplyHubWideScopeFilters) so the kernel's rejected set is non-empty
		// whenever the unfiltered one is.
		sentinel = idx.droppedSentinelFor(projectID)
	}
	outCap := kept
	if sentinel != nil {
		outCap++
	}
	out := make([]*store.RoleBinding, 0, outCap)
	// Two-pointer merge preserves the exact original relative order of
	// nonProject and matching project bindings so KernelDecisionToDecision
	// selects the same first granting binding as an unfiltered evaluation.
	ni, pi := 0, 0
	for ni < len(idx.nonProject) && pi < len(proj) {
		if idx.nonProject[ni].origIdx < proj[pi].origIdx {
			out = append(out, idx.nonProject[ni].binding)
			ni++
		} else {
			out = append(out, proj[pi].binding)
			pi++
		}
	}
	for ; ni < len(idx.nonProject); ni++ {
		out = append(out, idx.nonProject[ni].binding)
	}
	for ; pi < len(proj); pi++ {
		out = append(out, proj[pi].binding)
	}
	if sentinel != nil {
		out = append(out, sentinel)
	}
	return slices.Clip(out)
}

// AuthzInputMemo memoizes principal-bound authorization inputs for one
// bounded, read-only evaluation phase of one request. Successful loads
// only. A failed load is returned to the caller and not stored; the next
// decision retries.
//
// The mutex guards map and slot access only; loads run outside the lock and
// there is no single-flight. Every production batch path evaluates
// decisions sequentially today, so concurrent access is defensive, not
// load-bearing — it is exercised by test X2b under -race.
type AuthzInputMemo struct {
	mu sync.Mutex

	principals map[PrincipalKey]*memoEntry

	// constraints is the memoized global access-constraint table. nil means
	// not yet loaded. It is a pointer so that a successfully loaded, empty
	// slice is distinguishable from "not loaded".
	constraints *[]*store.AccessConstraint

	// edges memoizes delegation-edge lookups, keyed by "delegateType:delegateID"
	// (the exact argument pair GetDelegationEdgesForDelegate takes). Success
	// only. This is the ONLY ceiling input this memo ever serves — see
	// MaskAuthzInputs below.
	edges map[string][]*store.DelegationEdge

	// users memoizes users-row lookups for decide's account-status gate
	// (principalStatusGate), requireActiveUser, and ClampTestIdentityBindings,
	// keyed by user ID. A found row and a not-found result are stored; a store
	// fault is not.
	users map[string]memoUser

	// directUserBindings memoizes direct user role bindings for
	// ActiveDirectProjectRoles, keyed by (userID, clamp). Successful loads
	// only; stored capacity-capped so callers cannot mutate the backing array.
	directUserBindings map[directBindingsKey][]*store.RoleBinding

	// roleDefsByID memoizes raw RoleDefinition lookups (by ID) for
	// ActiveDirectProjectRoles. Successful non-nil loads only.
	roleDefsByID map[string]*store.RoleDefinition

	// projectAdmission is a request-local ProjectAdmissionCache shared across
	// Decide calls within the same read-only request phase (step 1 bearer gate
	// and step 9 RelationshipProjectAccessStage). Errors are never cached.
	projectAdmission ProjectAdmissionCache
}

// directBindingsKey keys directUserBindings by user ID and whether the
// bindings were passed through ClampBindingsForUser (vs read from the
// authorization service's already-clamped store).
type directBindingsKey struct {
	userID string
	clamp  bool
}

// memoUser is one memoized users-row lookup: the row, or notFound when the
// store reported store.ErrNotFound.
type memoUser struct {
	user     *store.User
	notFound bool
}

// authzMemoHolder is the value stored under each of the two context keys
// below. masked=true represents a sticky mask: no memo is visible through
// this key, and the mask cannot be undone by a later WithAuthzInputMemo
// call. When masked is false, memo is the shared *AuthzInputMemo for this
// phase (never nil in that case).
type authzMemoHolder struct {
	memo   *AuthzInputMemo
	masked bool
}

type authzInputsContextKey struct{}
type authzEdgesContextKey struct{}

// WithAuthzInputMemo installs a fresh authorization-input memo for the
// current ctx, unless one (or a mask) is already present, in which case it
// is a no-op — installation is idempotent and the mask is sticky.
//
// Install only where no store write that could change authorization inputs
// happens between the install and the last use of the resulting ctx, and
// never inside CanMintSelector or anything it calls (see MaskAllAuthzMemo).
// The value dies with the call or request: there is no package-level
// variable and no AuthzService field, so nothing here can leak across
// requests or principals.
func WithAuthzInputMemo(ctx context.Context) context.Context {
	if _, ok := ctx.Value(authzInputsContextKey{}).(*authzMemoHolder); ok {
		return ctx
	}
	holder := &authzMemoHolder{memo: &AuthzInputMemo{
		principals:         make(map[PrincipalKey]*memoEntry),
		edges:              make(map[string][]*store.DelegationEdge),
		users:              make(map[string]memoUser),
		directUserBindings: make(map[directBindingsKey][]*store.RoleBinding),
		roleDefsByID:       make(map[string]*store.RoleDefinition),
	}}
	ctx = context.WithValue(ctx, authzInputsContextKey{}, holder)
	ctx = context.WithValue(ctx, authzEdgesContextKey{}, holder)
	return ctx
}

// AuthzInputMemoFromContext returns the principal/constraint memo installed
// by WithAuthzInputMemo, or nil if absent or masked (MaskAuthzInputs,
// MaskAllAuthzMemo). A nil return means every caller must perform today's
// load, exactly as if no memo code existed.
func AuthzInputMemoFromContext(ctx context.Context) *AuthzInputMemo {
	h, ok := ctx.Value(authzInputsContextKey{}).(*authzMemoHolder)
	if !ok || h.masked {
		return nil
	}
	return h.memo
}

// DelegationEdgesMemoFromContext returns the memo's edges slot, or nil if
// absent or masked. This key is left untouched by MaskAuthzInputs, which is
// exactly how the delegation ceiling shares edges across decisions while
// every other ceiling input (the delegator's own closure, bindings, role
// definitions and constraints) stays per-decision and unmemoized. Read only
// by GetCachedDelegationEdges.
func DelegationEdgesMemoFromContext(ctx context.Context) *AuthzInputMemo {
	h, ok := ctx.Value(authzEdgesContextKey{}).(*authzMemoHolder)
	if !ok || h.masked {
		return nil
	}
	return h.memo
}

// MaskAuthzInputs hides the principal/constraint memo (inputsKey) from
// everything reached from the returned ctx, without touching the edges key.
// It is applied in three places: decide wraps the ctx passed into
// CheckDelegationCeiling (the step-10 call site), and the chain walk
// (WalkDelegationChainWithCause) and the execution-project stage
// (ExecutionProjectAdmission) apply it to their own ctx at entry, so every
// current and future caller of either gets it. The delegator side of the
// ceiling — both GetEffectivePermissions calls and their constraint loads,
// IsSystemAdmin, GetUser, ResolveUserDelegatorAuthority/
// EvaluateUserDelegatorAuthority/UserRelationshipAuthority and
// MigrationSentinelCeiling — and the execution source user's project
// admission therefore see no input memo. Only delegation edges remain
// shared under this mask.
//
// decide's relationship-candidate step (step 9) runs under the stronger
// MaskAllAuthzMemo instead, so nothing reached from it — including the
// chain walk via RelationshipSourceDelegationHolds — observes either key,
// except the project-access stage (RelationshipProjectAccessStage), which
// evaluates the requester's own access on the request context and so reads
// the requester's memo.
func MaskAuthzInputs(ctx context.Context) context.Context {
	return context.WithValue(ctx, authzInputsContextKey{}, &authzMemoHolder{masked: true})
}

// MaskAllAuthzMemo hides both the principal/constraint memo and the edges
// memo. CanMintSelector calls this at entry, defensively: it has no
// production caller today, only tests, but never installing
// AuthzInputMemo inside CanMintSelector or its callees is an invariant, and
// this makes it true even if a caller is added later or an outer memo is
// already present in the ctx. The mask is sticky (WithAuthzInputMemo is a
// no-op under it), so nothing reached underneath can re-enable a memo
// (see TestParity_X6_MaskStickinessUnit).
func MaskAllAuthzMemo(ctx context.Context) context.Context {
	holder := &authzMemoHolder{masked: true}
	ctx = context.WithValue(ctx, authzInputsContextKey{}, holder)
	ctx = context.WithValue(ctx, authzEdgesContextKey{}, holder)
	return ctx
}

// EntryFor returns (creating if necessary) the memo entry for key.
func (m *AuthzInputMemo) EntryFor(key PrincipalKey) *memoEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.principals[key]
	if !ok {
		e = &memoEntry{}
		m.principals[key] = e
	}
	return e
}

// memoUserRowReader adapts a UserRowReader through an AuthzInputMemo so
// CheckUserAccount preserves its exact nil-row, error, and predicate behavior
// while sharing successful user lookups across a request phase.
type memoUserRowReader struct {
	memo  *AuthzInputMemo
	users UserRowReader
}

func (r memoUserRowReader) GetUser(ctx context.Context, id string) (*store.User, error) {
	return r.memo.getUser(ctx, r.users, id)
}

// getUser loads the users row for id through users, sharing successful rows
// and store.ErrNotFound across the memo's request phase. Store faults (and
// other errors such as ErrInvalidInput, or a nil-row/nil-error inconsistency)
// are returned and never stored.
func (m *AuthzInputMemo) getUser(ctx context.Context, users UserRowReader, id string) (*store.User, error) {
	if m == nil || ctx.Err() != nil {
		return users.GetUser(ctx, id)
	}
	m.mu.Lock()
	cached, ok := m.users[id]
	m.mu.Unlock()
	if ok {
		if cached.notFound {
			return nil, store.ErrNotFound
		}
		return cached.user, nil
	}
	user, err := users.GetUser(ctx, id)
	switch {
	case err == nil && user != nil:
		m.mu.Lock()
		if _, exists := m.users[id]; !exists {
			m.users[id] = memoUser{user: user}
		}
		m.mu.Unlock()
	case errors.Is(err, store.ErrNotFound):
		m.mu.Lock()
		if _, exists := m.users[id]; !exists {
			m.users[id] = memoUser{notFound: true}
		}
		m.mu.Unlock()
	}
	return user, err
}

// lookupDirectUserBindings returns the memoized direct role bindings for
// (userID, clamp), if already loaded in this request phase.
func (m *AuthzInputMemo) lookupDirectUserBindings(userID string, clamp bool) ([]*store.RoleBinding, bool) {
	if m == nil {
		return nil, false
	}
	key := directBindingsKey{userID: userID, clamp: clamp}
	m.mu.Lock()
	bindings, ok := m.directUserBindings[key]
	m.mu.Unlock()
	return bindings, ok
}

// storeDirectUserBindings stores successfully loaded (and clamped) direct
// role bindings for (userID, clamp). First store wins.
func (m *AuthzInputMemo) storeDirectUserBindings(userID string, clamp bool, bindings []*store.RoleBinding) {
	if m == nil {
		return
	}
	key := directBindingsKey{userID: userID, clamp: clamp}
	clipped := slices.Clip(bindings)
	m.mu.Lock()
	if _, exists := m.directUserBindings[key]; !exists {
		m.directUserBindings[key] = clipped
	}
	m.mu.Unlock()
}

// getRoleDefinition loads the raw RoleDefinition for id through st, sharing
// successful non-nil definitions across the memo's request phase. Errors and
// nil definitions are returned and never stored.
func (m *AuthzInputMemo) getRoleDefinition(ctx context.Context, st store.Store, id string) (*store.RoleDefinition, error) {
	if m == nil || ctx.Err() != nil {
		return st.GetRoleDefinition(ctx, id)
	}
	m.mu.Lock()
	rd, ok := m.roleDefsByID[id]
	m.mu.Unlock()
	if ok {
		return rd, nil
	}
	rd, err := st.GetRoleDefinition(ctx, id)
	if err == nil && rd != nil {
		m.mu.Lock()
		if _, exists := m.roleDefsByID[id]; !exists {
			m.roleDefsByID[id] = rd
		}
		m.mu.Unlock()
	}
	return rd, err
}

// principalInputs is a per-decision handle over one principal's UNFILTERED
// authorization inputs, returned by AuthzService.InputsFor. It serves no
// store query shape other than the one AuthorizationPrincipals / decide steps
// 2-4 use: the full closure, its bindings with (nil, nil) scope filters, and
// role definitions for exactly those bindings. Non-explain Decide() calls may
// read an in-memory scope-filtered view of those already-loaded unfiltered
// bindings via BindingsForProject (which lazily indexes entry.bindings by
// project ScopeID without issuing any scope-filtered store query). Callers
// that filter by scope at the store or query a different ref set —
// authz_candelegate.go, authz_boundary.go's project-scoped grant resolvers,
// hasActiveSystemRole, GetEffectivePermissions — must NOT use it; they keep
// their own direct loads, which this design does not touch.
// ProjectMembershipEvidence uses it (via inputsForPrincipal) because it issues
// exactly this unfiltered closure-plus-bindings query.
//
// A handle is used for exactly one decision (or one ResolveListScopes call)
// and must not be reused across decisions or shared between goroutines.
type principalInputs struct {
	ctx      context.Context
	identity principal.Identity
	a        *AuthzService
	memo     *AuthzInputMemo // nil when no memo is in ctx. ctx doneness is checked per call, not at construction.
	key      PrincipalKey

	principalsLoaded bool
	principalsVal    []store.PrincipalRef
	principalsErr    error
	// principalsEntry is the memo entry this handle's Principals() value was
	// served from or stored into. nil means "no entry to consume from" —
	// either there is no memo, the principal type isn't memoized, the ctx
	// was done, or this handle lost the first-store race (detached; see
	// Principals).
	principalsEntry *memoEntry

	bindingsLoaded bool
	bindingsVal    []*store.RoleBinding
	bindingsErr    error
	bindingsEntry  *memoEntry // consumable by RoleDefs only if non-nil
}

// InputsFor returns a handle over identity's authorization inputs for ctx.
// See principalInputs for what it may and may not be used for.
func (a *AuthzService) InputsFor(ctx context.Context, identity principal.Identity) *principalInputs {
	h := &principalInputs{ctx: ctx, identity: identity, a: a}
	if identity != nil {
		h.key = NewPrincipalKey(accessconstraint.NormalizePrincipalType(identity.Type()), identity.ID())
	}
	h.memo = AuthzInputMemoFromContext(ctx)
	return h
}

// inputsForPrincipal returns a memo-backed handle for principal, or nil when
// no memo is visible in ctx, principal carries no Identity, the principal
// type is not memoized, or principal.Identity does not resolve to the same
// PrincipalKey as principal.Kind/ID. A nil return means the caller keeps its
// own direct load. Used by ProjectMembershipEvidence (authz_boundary.go),
// whose closure and unscoped-bindings query is the same shape this memo
// serves for decide.
func (a *AuthzService) inputsForPrincipal(ctx context.Context, principal authzkernel.PrincipalContext) *principalInputs {
	if principal.Identity == nil || AuthzInputMemoFromContext(ctx) == nil {
		return nil
	}
	h := a.InputsFor(ctx, principal.Identity)
	want := NewPrincipalKey(accessconstraint.NormalizePrincipalType(string(principal.Kind)), principal.ID)
	if h.key != want || !h.memoEligible() {
		return nil
	}
	return h
}

// memoEligible reports whether this handle's principal type is one that
// AuthorizationPrincipals actually resolves groups for. Every other type
// (e.g. "group", "system", "broker") makes no store call today
// (authz.go, match by name, not line number), so the handle passes it
// straight through unmemoized rather than paying for entry bookkeeping
// that would never be read twice.
func (h *principalInputs) memoEligible() bool {
	return h.key.normType == "user" || h.key.normType == "agent"
}

// Principals loads the principal's closure (step 2). It must be called
// before Bindings.
func (h *principalInputs) Principals() ([]store.PrincipalRef, error) {
	if h.principalsLoaded {
		return h.principalsVal, h.principalsErr
	}
	h.principalsLoaded = true

	// Done ctx: once the request context has ended, the closure is not
	// resolved at all, memo or no memo (ptone/scion#6012). The error wraps
	// ctx.Err(), so every caller fails closed exactly as for a store
	// failure, and since ctx.Err() is sticky, every later decision of the
	// request stops here too without a store call. Nothing is stored.
	if err := h.ctx.Err(); err != nil {
		h.principalsErr = fmt.Errorf("authorization principals: %w", err)
		return nil, h.principalsErr
	}

	if h.memo == nil || !h.memoEligible() {
		h.principalsVal, h.principalsErr = h.a.AuthorizationPrincipals(h.ctx, h.identity)
		return h.principalsVal, h.principalsErr
	}

	entry := h.memo.EntryFor(h.key)

	h.memo.mu.Lock()
	if entry.refsOK {
		refs := entry.refs
		h.memo.mu.Unlock()
		h.principalsVal = refs
		h.principalsEntry = entry
		return refs, nil
	}
	h.memo.mu.Unlock()

	refs, err := h.a.AuthorizationPrincipals(h.ctx, h.identity)
	if err != nil {
		h.principalsErr = err
		return nil, err
	}

	h.memo.mu.Lock()
	if entry.refsOK {
		// Lost the first-store race: use our own freshly loaded value for
		// this decision, but do not consume or overwrite the winner's slot.
		// This handle is now detached for its dependent steps.
		h.memo.mu.Unlock()
		h.principalsVal = refs
		h.principalsEntry = nil
		return refs, nil
	}
	entry.refs = refs
	entry.refsOK = true
	h.memo.mu.Unlock()

	h.principalsVal = refs
	h.principalsEntry = entry
	return refs, nil
}

// Bindings loads the role bindings for exactly the closure this handle's
// Principals() produced (step 3). Calling it before Principals is a
// programming error and fails closed.
func (h *principalInputs) Bindings() ([]*store.RoleBinding, error) {
	if !h.principalsLoaded {
		return nil, errAuthzInputsOutOfOrder
	}
	if h.bindingsLoaded {
		return h.bindingsVal, h.bindingsErr
	}
	h.bindingsLoaded = true

	if h.principalsErr != nil {
		h.bindingsErr = h.principalsErr
		return nil, h.principalsErr
	}

	// Bypass whenever there is nothing to consume from (no memo, principal
	// type not memoized, this handle detached on Principals) or the ctx is
	// done.
	if h.memo == nil || h.principalsEntry == nil || h.ctx.Err() != nil {
		h.bindingsVal, h.bindingsErr = h.a.store.ListRoleBindingsForPrincipals(h.ctx, h.principalsVal, nil, nil)
		return h.bindingsVal, h.bindingsErr
	}

	entry := h.principalsEntry
	memo := h.memo

	memo.mu.Lock()
	if entry.bindingsOK {
		bindings := entry.bindings
		memo.mu.Unlock()
		h.bindingsVal = bindings
		h.bindingsEntry = entry
		return bindings, nil
	}
	memo.mu.Unlock()

	bindings, err := h.a.store.ListRoleBindingsForPrincipals(h.ctx, h.principalsVal, nil, nil)
	if err != nil {
		h.bindingsErr = err
		return nil, err
	}

	memo.mu.Lock()
	if entry.bindingsOK {
		memo.mu.Unlock()
		h.bindingsVal = bindings
		h.bindingsEntry = nil
		return bindings, nil
	}
	entry.bindings = bindings
	entry.bindingsOK = true
	memo.mu.Unlock()

	h.bindingsVal = bindings
	h.bindingsEntry = entry
	return bindings, nil
}

// BindingsForProject returns the subset of h.Bindings() that could pass
// scopeApplies for a target resource with authoritative projectID, in the
// exact relative order of h.Bindings(). Only project-scoped bindings for other
// projects (or with empty ScopeID) are omitted; whenever at least one binding
// is omitted, one omitted project-scoped binding is retained so the kernel's
// rejected set remains non-empty even if ApplyHubWideScopeFilters removes
// system-scoped candidates.
//
// Intended for non-explain Decide() calls where InactiveGrants are stripped.
// Returned slices are capacity-capped so callers cannot mutate shared memo
// backing arrays. When no memo is active, returns the full bindings slice
// directly without indexing overhead.
func (h *principalInputs) BindingsForProject(projectID string) ([]*store.RoleBinding, error) {
	bindings, err := h.Bindings()
	if err != nil || len(bindings) == 0 {
		return bindings, err
	}
	if h.memo == nil || h.bindingsEntry == nil || h.ctx.Err() != nil {
		return bindings, nil
	}

	entry := h.bindingsEntry
	memo := h.memo

	memo.mu.Lock()
	idx := entry.scopeIdx
	if idx == nil {
		idx = BuildBindingScopeIndex(entry.bindings)
		entry.scopeIdx = idx
	}
	if cached, ok := idx.merged[projectID]; ok {
		memo.mu.Unlock()
		return cached, nil
	}
	out := idx.BuildForProject(projectID)
	idx.merged[projectID] = out
	memo.mu.Unlock()
	return out, nil
}

// RoleDefs loads the role definitions for exactly the bindings this handle's
// Bindings() produced (step 4), keyed by the definition IDs those bindings
// reference. Calling it before Bindings is a programming error and fails
// closed. The returned map is always a fresh maps.Clone when served from the
// memo, because decide writes synthetic roles into its own copy
// (in authz.go; match by name, not line number)
// and the memo's stored map must stay pristine for every other decision
// that reads it.
func (h *principalInputs) RoleDefs() (map[string]*authzkernel.RolePermissions, error) {
	if !h.bindingsLoaded {
		return nil, errAuthzInputsOutOfOrder
	}
	if h.bindingsErr != nil {
		return nil, h.bindingsErr
	}

	if h.memo == nil || h.bindingsEntry == nil || h.ctx.Err() != nil {
		roleDefIDs := CollectRoleDefinitionIDs(h.bindingsVal)
		return h.a.loadRoleDefinitions(h.ctx, roleDefIDs)
	}

	entry := h.bindingsEntry
	memo := h.memo

	memo.mu.Lock()
	if entry.roleDefsOK {
		rd := entry.roleDefs
		memo.mu.Unlock()
		return maps.Clone(rd), nil
	}
	memo.mu.Unlock()

	roleDefIDs := CollectRoleDefinitionIDs(h.bindingsVal)
	defs, err := h.a.loadRoleDefinitions(h.ctx, roleDefIDs)
	if err != nil {
		return nil, err
	}

	memo.mu.Lock()
	if !entry.roleDefsOK {
		entry.roleDefs = defs
		entry.roleDefsOK = true
	}
	stored := entry.roleDefs
	memo.mu.Unlock()

	return maps.Clone(stored), nil
}
