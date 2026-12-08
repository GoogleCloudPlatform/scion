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

//go:build !no_sqlite

package gcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ptone/scion#4016: --service-account accepts an id, email or display name,
// resolved by one hub-side resolver (ResolveGCPServiceAccountRef) at every
// site that takes a caller-supplied or configured account reference.

// seedResolveSA registers a verified service account with the given scope,
// email and display name.
func seedResolveSA(t *testing.T, s store.Store, scope, scopeID, email, name, createdBy string) *store.GCPServiceAccount {
	t.Helper()
	sa := &store.GCPServiceAccount{
		ID:                 uuid.New().String(),
		Scope:              scope,
		ScopeID:            scopeID,
		Email:              email,
		DisplayName:        name,
		ProjectID:          "gcp-proj",
		CreatedBy:          createdBy,
		Verified:           true,
		VerificationStatus: store.GCPVerificationVerified,
		VerifiedAt:         time.Now(),
		CreatedAt:          time.Now(),
	}
	require.NoError(t, s.CreateGCPServiceAccount(context.Background(), sa))
	return sa
}

func uniqueSAEmail(prefix string) string {
	return fmt.Sprintf("%s-%s@example.com", prefix, uuid.New().String()[:8])
}

func candidateIDs(amb *ErrGCPSAAmbiguous) []string {
	candidates := amb.CandidateList()
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, c.ID)
	}
	return out
}

func TestResolveGCPServiceAccountRef(t *testing.T) {
	ctx := context.Background()
	const proj, other = "resolve-proj", "resolve-other"

	setup := func(t *testing.T) (*Service, store.Store) {
		t.Helper()
		deps := newTestDeps(t)
		svc := New(deps)
		return &svc, deps.Store()
	}

	t.Run("a UUID matches the id", func(t *testing.T) {
		svc, s := setup(t)
		sa := seedResolveSA(t, s, store.ScopeProject, proj, uniqueSAEmail("id"), "by-id", "u")
		got, err := svc.ResolveGCPServiceAccountRef(ctx, proj, sa.ID)
		require.NoError(t, err)
		assert.Equal(t, sa.ID, got.ID)
	})

	t.Run("a UUID is returned whatever its scope; the caller checks reachability", func(t *testing.T) {
		svc, s := setup(t)
		sa := seedResolveSA(t, s, store.ScopeProject, other, uniqueSAEmail("id-other"), "x", "u")
		got, err := svc.ResolveGCPServiceAccountRef(ctx, proj, sa.ID)
		require.NoError(t, err)
		assert.False(t, got.ReachableFromProject(proj))
	})

	t.Run("an email matches the project's account", func(t *testing.T) {
		svc, s := setup(t)
		email := uniqueSAEmail("em")
		sa := seedResolveSA(t, s, store.ScopeProject, proj, email, "em", "u")
		got, err := svc.ResolveGCPServiceAccountRef(ctx, proj, email)
		require.NoError(t, err)
		assert.Equal(t, sa.ID, got.ID)
	})

	t.Run("an email matches a hub-scoped account", func(t *testing.T) {
		svc, s := setup(t)
		email := uniqueSAEmail("em-hub")
		sa := seedResolveSA(t, s, store.ScopeHub, "some-hub", email, "em-hub", "u")
		got, err := svc.ResolveGCPServiceAccountRef(ctx, proj, email)
		require.NoError(t, err)
		assert.Equal(t, sa.ID, got.ID)
	})

	t.Run("on an email match the project-scoped account wins over the hub-scoped one", func(t *testing.T) {
		svc, s := setup(t)
		email := uniqueSAEmail("em-both")
		seedResolveSA(t, s, store.ScopeHub, "some-hub", email, "hub copy", "u")
		projSA := seedResolveSA(t, s, store.ScopeProject, proj, email, "project copy", "u")
		got, err := svc.ResolveGCPServiceAccountRef(ctx, proj, email)
		require.NoError(t, err)
		assert.Equal(t, projSA.ID, got.ID)
	})

	t.Run("two hub-scoped accounts with one email are ambiguous", func(t *testing.T) {
		// Hub-scoped uniqueness is per hub instance id, which can change.
		svc, s := setup(t)
		email := uniqueSAEmail("em-hub2")
		a := seedResolveSA(t, s, store.ScopeHub, "hub-a", email, "a", "u")
		b := seedResolveSA(t, s, store.ScopeHub, "hub-b", email, "b", "u")
		_, err := svc.ResolveGCPServiceAccountRef(ctx, proj, email)
		var amb *ErrGCPSAAmbiguous
		require.ErrorAs(t, err, &amb)
		assert.ElementsMatch(t, []string{a.ID, b.ID}, candidateIDs(amb))
	})

	t.Run("a display name matches", func(t *testing.T) {
		svc, s := setup(t)
		sa := seedResolveSA(t, s, store.ScopeProject, proj, uniqueSAEmail("dn"), "builder", "u")
		got, err := svc.ResolveGCPServiceAccountRef(ctx, proj, "builder")
		require.NoError(t, err)
		assert.Equal(t, sa.ID, got.ID)
	})

	t.Run("a duplicate display name across scopes is ambiguous", func(t *testing.T) {
		svc, s := setup(t)
		hubSA := seedResolveSA(t, s, store.ScopeHub, "some-hub", uniqueSAEmail("dup-h"), "dup", "u")
		projSA := seedResolveSA(t, s, store.ScopeProject, proj, uniqueSAEmail("dup-p"), "dup", "u")
		_, err := svc.ResolveGCPServiceAccountRef(ctx, proj, "dup")
		var amb *ErrGCPSAAmbiguous
		require.ErrorAs(t, err, &amb)
		// Project-scoped candidates are listed first.
		assert.Equal(t, []GcpSACandidate{
			{ID: projSA.ID, Scope: store.ScopeProject},
			{ID: hubSA.ID, Scope: store.ScopeHub},
		}, amb.CandidateList())
		assert.Contains(t, amb.Error(), projSA.ID)
		assert.Contains(t, amb.Error(), hubSA.ID)
	})

	t.Run("a duplicate display name within the project is ambiguous", func(t *testing.T) {
		svc, s := setup(t)
		seedResolveSA(t, s, store.ScopeProject, proj, uniqueSAEmail("dup2-a"), "twin", "u")
		seedResolveSA(t, s, store.ScopeProject, proj, uniqueSAEmail("dup2-b"), "twin", "u")
		_, err := svc.ResolveGCPServiceAccountRef(ctx, proj, "twin")
		var amb *ErrGCPSAAmbiguous
		require.ErrorAs(t, err, &amb)
		assert.Len(t, amb.CandidateList(), 2)
	})

	t.Run("another project's accounts are never matched by email or name", func(t *testing.T) {
		svc, s := setup(t)
		email := uniqueSAEmail("elsewhere")
		seedResolveSA(t, s, store.ScopeProject, other, email, "elsewhere", "u")
		// Nor do they make a reachable match ambiguous.
		mine := seedResolveSA(t, s, store.ScopeProject, proj, uniqueSAEmail("mine"), "shared-name", "u")
		seedResolveSA(t, s, store.ScopeProject, other, uniqueSAEmail("theirs"), "shared-name", "u")

		for _, ref := range []string{email, "elsewhere"} {
			_, err := svc.ResolveGCPServiceAccountRef(ctx, proj, ref)
			assert.True(t, errors.Is(err, store.ErrNotFound), "ref %q: %v", ref, err)
		}
		got, err := svc.ResolveGCPServiceAccountRef(ctx, proj, "shared-name")
		require.NoError(t, err)
		assert.Equal(t, mine.ID, got.ID)
	})

	t.Run("no match is ErrNotFound", func(t *testing.T) {
		svc, _ := setup(t)
		for _, ref := range []string{"", "  ", uuid.New().String(), "nobody@example.com", "no such name"} {
			_, err := svc.ResolveGCPServiceAccountRef(ctx, proj, ref)
			assert.True(t, errors.Is(err, store.ErrNotFound), "ref %q: %v", ref, err)
		}
	})
}

// An email typed in a different case still matches; a display name stays
// exact.
func TestResolveGCPServiceAccountRef_EmailIgnoresCase(t *testing.T) {
	ctx := context.Background()
	deps := newTestDeps(t)
	svc := New(deps)
	s := deps.Store()
	const proj = "resolve-case-proj"
	sa := seedResolveSA(t, s, store.ScopeProject, proj, "Mixed.Case-Agent@Example.com", "Case Name", "u")

	for _, ref := range []string{"mixed.case-agent@example.com", "MIXED.CASE-AGENT@EXAMPLE.COM", sa.Email} {
		got, err := svc.ResolveGCPServiceAccountRef(ctx, proj, ref)
		require.NoError(t, err, "ref %q", ref)
		assert.Equal(t, sa.ID, got.ID, "ref %q", ref)
	}
	_, err := svc.ResolveGCPServiceAccountRef(ctx, proj, "case name")
	assert.True(t, errors.Is(err, store.ErrNotFound), "display names match exactly: %v", err)

	// Case-folding does not weaken precedence: a hub-scoped account whose
	// email differs only in case still loses to the project's own.
	seedResolveSA(t, s, store.ScopeHub, "some-hub", "mixed.case-agent@example.com", "hub copy", "u")
	got, err := svc.ResolveGCPServiceAccountRef(ctx, proj, "MIXED.case-agent@example.com")
	require.NoError(t, err)
	assert.Equal(t, sa.ID, got.ID)
}

var errSALookupFault = fmt.Errorf("injected service-account lookup failure: %w", store.ErrVersionConflict)

// A store failure while resolving a default is an internal error (500), not
// the not-available 400 that tells the operator to fix the default. A
// reference that matches nothing still gets the 400.
func TestDefaultSAAssignment_StoreErrorIs500(t *testing.T) {
	ctx := context.Background()
	fault := &hubtestutil.StoreFaultSwitch{}
	deps := newTestDeps(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.Fault = fault
		h.OnGetGCPServiceAccount = func(context.Context, string) (*store.GCPServiceAccount, error) {
			return nil, errSALookupFault
		}
		h.OnListGCPServiceAccounts = func(context.Context, store.GCPServiceAccountFilter) ([]store.GCPServiceAccount, error) {
			return nil, errSALookupFault
		}
	}))
	svc := New(deps)
	s := deps.Store()
	const proj = "default-fault-proj"
	sa := seedResolveSA(t, s, store.ScopeProject, proj, uniqueSAEmail("fault"), "fault account", "u")

	resolve := func(ref string) (int, string) {
		rec := httptest.NewRecorder()
		_, ok := svc.ResolveDefaultSAAssignment(ctx, rec, nil, proj, ref, "project-default", DefaultTierProject)
		require.False(t, ok)
		return rec.Code, rec.Body.String()
	}

	// Unarmed: a reference that matches nothing is the not-available 400.
	for _, ref := range []string{uuid.New().String(), "nobody@example.com", "no such name"} {
		code, body := resolve(ref)
		require.Equal(t, http.StatusBadRequest, code, "ref %q: %s", ref, body)
		assert.Contains(t, body, "not available", "ref %q", ref)
	}

	fault.Arm()
	for _, ref := range []string{sa.ID, sa.Email, sa.DisplayName} {
		code, body := resolve(ref)
		require.Equal(t, http.StatusInternalServerError, code, "ref %q: %s", ref, body)
		assert.Contains(t, body, apierr.ErrCodeInternalError, "ref %q", ref)
		assert.NotContains(t, body, "injected", "internal error detail is not echoed")
		assert.NotContains(t, body, "not available", "a store failure must not read as an unusable default")
	}

	// The core returns the store error itself, so the scheduled-dispatch
	// path does not report it as an unusable default either.
	_, err := svc.ResolveDefaultSAAssignmentCore(ctx, nil, proj, sa.Email, "project-default", DefaultTierProject)
	assert.ErrorIs(t, err, errSALookupFault)
	var unusable *DefaultSAUnusableError
	assert.False(t, errors.As(err, &unusable))
}
