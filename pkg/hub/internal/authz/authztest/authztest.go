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

// Package authztest provides test doubles and helpers for testing consumers of
// authz.Decider without importing pkg/hub. It is a testsupport package and must
// never be imported by production code (enforced by hack/areadag/dag.txt and
// no_hub_import_test.go).
package authztest

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// DefaultDenyReason is returned by FakeAuthorizer when no rule matches.
// Under the D5=C testing rule, every denial assertion in tests should
// configure an explicit WithDeny rule with its own reason rather than relying
// on the default deny.
const DefaultDenyReason = "default deny (authztest.FakeAuthorizer)"

// Request is the normalized decision input passed to FakeAuthorizer matchers.
type Request struct {
	Identity   principal.Identity
	Principal  authzkernel.PrincipalContext
	Credential principal.CredentialContext
	Resource   authzkernel.Resource
	Action     authzkernel.Action
	Permission string
}

// MatchFunc reports whether a FakeAuthorizer rule applies to req.
type MatchFunc func(req Request) bool

// Any matches every request.
func Any() MatchFunc {
	return func(Request) bool { return true }
}

// MatchResource matches requests targeting the given resource type.
func MatchResource(resourceType string) MatchFunc {
	return func(req Request) bool { return req.Resource.Type == resourceType }
}

// MatchAction matches requests with the given action.
func MatchAction(action authzkernel.Action) MatchFunc {
	return func(req Request) bool { return req.Action == action }
}

// MatchPermission matches requests with the given permission ID.
func MatchPermission(permission string) MatchFunc {
	return func(req Request) bool { return req.Permission == permission }
}

// MatchResourceAction matches requests with both the given resource type and action.
func MatchResourceAction(resourceType string, action authzkernel.Action) MatchFunc {
	return func(req Request) bool {
		return req.Resource.Type == resourceType && req.Action == action
	}
}

type rule struct {
	match    MatchFunc
	decision authz.Decision
}

// FakeAuthorizer is a deny-all-by-default test double implementing authz.Decider.
// Rules are evaluated from last-added to first-added so later options override
// earlier broader ones (e.g., WithAllow(Any()) followed by WithDeny(...)).
type FakeAuthorizer struct {
	mu                    sync.RWMutex
	rules                 []rule
	uatMessageGate        func(ctx context.Context, scoped *principal.ScopedUserIdentity, target authzkernel.Resource) *authz.Decision
	ancestorProjectAccess func(ctx context.Context, sender principal.Identity, projectID string, target authzkernel.Resource) (bool, bool)
	projectMembership     func(ctx context.Context, p authzkernel.PrincipalContext, projectID string) (bool, authz.ProjectAccessSource, error)
	catalogReadListScopes func(ctx context.Context, identity principal.Identity, resourceType, readPermissionID string) (authz.ListScopeResult, error)
}

var _ authz.Decider = (*FakeAuthorizer)(nil)

// Option configures a FakeAuthorizer.
type Option func(*FakeAuthorizer)

// NewFakeAuthorizer creates a deny-all-by-default FakeAuthorizer configured
// with opts.
func NewFakeAuthorizer(opts ...Option) *FakeAuthorizer {
	f := &FakeAuthorizer{}
	for _, opt := range opts {
		if opt != nil {
			opt(f)
		}
	}
	return f
}

// WithAllow adds an allow rule for requests matching match. A nil match matches
// nothing (fail closed).
func WithAllow(match MatchFunc) Option {
	return func(f *FakeAuthorizer) {
		if match == nil {
			return
		}
		f.rules = append(f.rules, rule{
			match:    match,
			decision: authz.Decision{Allowed: true, Reason: "allowed by authztest.FakeAuthorizer"},
		})
	}
}

// WithDeny adds an explicit deny rule with reason for requests matching match.
// A nil match matches nothing.
func WithDeny(match MatchFunc, reason string) Option {
	return func(f *FakeAuthorizer) {
		if match == nil {
			return
		}
		f.rules = append(f.rules, rule{
			match:    match,
			decision: authz.Decision{Allowed: false, Reason: reason},
		})
	}
}

// WithUatMessageGate overrides FakeAuthorizer.UatMessageGate.
func WithUatMessageGate(fn func(ctx context.Context, scoped *principal.ScopedUserIdentity, target authzkernel.Resource) *authz.Decision) Option {
	return func(f *FakeAuthorizer) { f.uatMessageGate = fn }
}

// WithMessageAncestorProjectAccess overrides FakeAuthorizer.MessageAncestorProjectAccess.
func WithMessageAncestorProjectAccess(fn func(ctx context.Context, sender principal.Identity, projectID string, target authzkernel.Resource) (bool, bool)) Option {
	return func(f *FakeAuthorizer) { f.ancestorProjectAccess = fn }
}

// WithProjectMembershipEvidence overrides FakeAuthorizer.ProjectMembershipEvidence.
func WithProjectMembershipEvidence(fn func(ctx context.Context, p authzkernel.PrincipalContext, projectID string) (bool, authz.ProjectAccessSource, error)) Option {
	return func(f *FakeAuthorizer) { f.projectMembership = fn }
}

// WithResolveCatalogReadListScopes overrides FakeAuthorizer.ResolveCatalogReadListScopes.
func WithResolveCatalogReadListScopes(fn func(ctx context.Context, identity principal.Identity, resourceType, readPermissionID string) (authz.ListScopeResult, error)) Option {
	return func(f *FakeAuthorizer) { f.catalogReadListScopes = fn }
}

func (f *FakeAuthorizer) eval(req Request) authz.Decision {
	if f == nil {
		return authz.Decision{Allowed: false, Reason: DefaultDenyReason}
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	for i := len(f.rules) - 1; i >= 0; i-- {
		if f.rules[i].match(req) {
			return f.rules[i].decision
		}
	}
	return authz.Decision{Allowed: false, Reason: DefaultDenyReason}
}

func (f *FakeAuthorizer) CheckAccess(_ context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action) authz.Decision {
	return f.eval(Request{
		Identity: identity,
		Resource: resource,
		Action:   action,
	})
}

func (f *FakeAuthorizer) CheckAccessWithEvidence(_ context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action, _ authz.TargetScopeEvidence) authz.Decision {
	return f.eval(Request{
		Identity: identity,
		Resource: resource,
		Action:   action,
	})
}

func (f *FakeAuthorizer) Decide(_ context.Context, request authz.AuthzRequest) authz.Decision {
	return f.eval(Request{
		Identity:   request.Principal.Identity,
		Principal:  request.Principal,
		Credential: request.Credential,
		Resource:   request.Resource,
		Action:     request.Action,
		Permission: request.Permission,
	})
}

func (f *FakeAuthorizer) AuthorizeReadBatch(ctx context.Context, identity principal.Identity, resources []authzkernel.Resource) ([]bool, error) {
	out := make([]bool, len(resources))
	for i, res := range resources {
		out[i] = f.CheckAccess(ctx, identity, res, authzkernel.ActionRead).Allowed
	}
	return out, nil
}

func (f *FakeAuthorizer) UatMessageGate(ctx context.Context, scoped *principal.ScopedUserIdentity, target authzkernel.Resource) *authz.Decision {
	if f != nil {
		f.mu.RLock()
		fn := f.uatMessageGate
		f.mu.RUnlock()
		if fn != nil {
			return fn(ctx, scoped, target)
		}
	}
	d := authz.Decision{Allowed: false, Reason: DefaultDenyReason}
	return &d
}

func (f *FakeAuthorizer) MessageAncestorProjectAccess(ctx context.Context, sender principal.Identity, projectID string, target authzkernel.Resource) (bool, bool) {
	if f != nil {
		f.mu.RLock()
		fn := f.ancestorProjectAccess
		f.mu.RUnlock()
		if fn != nil {
			return fn(ctx, sender, projectID, target)
		}
	}
	return false, false
}

func (f *FakeAuthorizer) ProjectMembershipEvidence(ctx context.Context, p authzkernel.PrincipalContext, projectID string) (bool, authz.ProjectAccessSource, error) {
	if f != nil {
		f.mu.RLock()
		fn := f.projectMembership
		f.mu.RUnlock()
		if fn != nil {
			return fn(ctx, p, projectID)
		}
	}
	return false, "", nil
}

func (f *FakeAuthorizer) ResolveCatalogReadListScopes(ctx context.Context, identity principal.Identity, resourceType, readPermissionID string) (authz.ListScopeResult, error) {
	if f != nil {
		f.mu.RLock()
		fn := f.catalogReadListScopes
		f.mu.RUnlock()
		if fn != nil {
			return fn(ctx, identity, resourceType, readPermissionID)
		}
	}
	return authz.ListScopeResult{}, nil
}

// noopCallers is a fail-closed hubdeps.Callers for RealDecider's test-fixture
// store clamp. It never sets or returns any identity or view-as-member user.
type noopCallers struct{}

var _ hubdeps.Callers = noopCallers{}

func (noopCallers) Identity(context.Context) principal.Identity     { return nil }
func (noopCallers) User(context.Context) principal.UserIdentity     { return nil }
func (noopCallers) Broker(context.Context) principal.BrokerIdentity { return nil }
func (noopCallers) ViewAsMember(context.Context) (string, bool)     { return "", false }
func (noopCallers) Route(context.Context) string                    { return "" }

// ErrRealDeciderBatchReadUnsupported is returned by RealAuthzService's
// AuthorizeReadBatch and AuthorizeListReadBatch methods.
//
// RealDecider constructs its underlying *authz.AuthzService via
// authz.NewRealDeciderForTest, which cannot populate the C1-guarded
// AuthzService.callers seam (enforced by pkg/hub/authz_seams_guard_test.go).
// Because AuthzService.AuthorizeReadBatch and AuthorizeListReadBatch resolve
// the caller through a.callers.Identity(ctx), delegating directly would
// silently deny every row with a nil error. RealAuthzService overrides those
// methods to fail loudly instead.
var ErrRealDeciderBatchReadUnsupported = errors.New(
	"authztest.RealDecider: batch read authorization is unsupported because " +
		"no caller identity can be threaded through this test decider without " +
		"the C1 AuthzService.callers seam (use a hub test server or FakeAuthorizer instead)",
)

// RealAuthzService wraps the *authz.AuthzService constructed by RealDecider.
// Single-resource methods (CheckAccess, CheckAccessWithEvidence, Decide,
// SourceEffectCeiling, SeamsConfigured, etc.) delegate to the embedded
// *authz.AuthzService, while batch-read methods (AuthorizeReadBatch,
// AuthorizeListReadBatch) fail loudly with ErrRealDeciderBatchReadUnsupported
// instead of silently denying every row.
type RealAuthzService struct {
	*authz.AuthzService
}

var _ authz.Decider = (*RealAuthzService)(nil)

// AuthorizeReadBatch always returns ErrRealDeciderBatchReadUnsupported rather
// than silently denying every row with a nil error.
func (*RealAuthzService) AuthorizeReadBatch(context.Context, principal.Identity, []authzkernel.Resource) ([]bool, error) {
	return nil, ErrRealDeciderBatchReadUnsupported
}

// AuthorizeListReadBatch always returns ErrRealDeciderBatchReadUnsupported
// rather than silently denying every row with a nil error.
func (*RealAuthzService) AuthorizeListReadBatch(context.Context, principal.Identity, []authzkernel.Resource) ([]bool, error) {
	return nil, ErrRealDeciderBatchReadUnsupported
}

// RealDecider constructs a real *authz.AuthzService over st with no fake
// classifier (native principal-owned and authz-owned classification only),
// wrapped in *RealAuthzService so AuthorizeReadBatch and AuthorizeListReadBatch
// fail loudly instead of silently denying every row.
func RealDecider(st store.Store, logger *slog.Logger) *RealAuthzService {
	return &RealAuthzService{
		AuthzService: authz.NewRealDeciderForTest(st, logger, noopCallers{}),
	}
}
