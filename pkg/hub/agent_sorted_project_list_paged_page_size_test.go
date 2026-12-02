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

package hub

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This file covers the paged branch's page-size bound: the 500 clamp alone
// does not keep every paged request inside the per-request decision ceiling
// at every candidate count n, which needed the P_eff = min(limit,
// floor((4000-n)/pageRowDecisions)) page-size bound (effectivePagedPageSize,
// agent_sorted_project_list.go), using the uniform worst-case per-row cost
// (pageRowDecisions = 8) for every caller.

// --- sorted mode must clamp limit to 500, and the paged page size must
// additionally stay inside the decision ceiling at every candidate count n --

// TestListProjectAgentsSorted_PagedPageSize_BoundedByN_DesignSizes is the
// primary decision-count test for the page-size bound: at limit=500, the
// paged branch's actual page size is P_eff = min(limit, floor((4000-n)/8)),
// not limit itself, so the per-request decision cost never exceeds the
// decision ceiling (sortedProjectDecisionCeiling, 4,005) at any of the n
// values tested here, for any caller token type.
//
// The expected page size and decision count are hard-coded from the
// page-size bound's own worked table here, not derived by calling
// effectivePagedPageSize (the function under test): a self-referential
// expected value cannot catch an over-strict P_eff (only an over-ceiling one,
// via the <=4,005 check). The literal table below is that worked example: at
// n=500, P_eff=437; at n=2,000, P_eff=250.
func TestListProjectAgentsSorted_PagedPageSize_BoundedByN_DesignSizes(t *testing.T) {
	const limit = 500
	// n -> expected P_eff = min(500, floor((4000-n)/8)), hard-coded rather
	// than computed from effectivePagedPageSize.
	wantPEffBySize := map[int]int{
		500:  437, // floor(3500/8)=437 (437*8=3496, 438*8=3504)
		501:  437, // floor(3499/8)=437
		700:  412, // floor(3300/8)=412 (412*8=3296, 413*8=3304)
		1200: 350, // floor(2800/8)=350
		2000: 250, // floor(2000/8)=250
	}
	for n, wantPEff := range wantPEffBySize {
		n, wantPEff := n, wantPEff
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			// Sanity-check the hard-coded table against the function under
			// test and against the decision ceiling itself, so a genuine
			// future change to either the formula or the ceiling constant is
			// caught here too, not just silently diverges from this literal
			// table.
			require.Equal(t, wantPEff, effectivePagedPageSize(limit, n),
				"this test's hard-coded table must track effectivePagedPageSize's actual behavior")
			require.LessOrEqual(t, 5+n+pageRowDecisions*wantPEff, sortedProjectDecisionCeiling,
				"the whole point of the page-size bound: P_eff must keep the paged request inside the decision ceiling")

			f := sortedListSetup(t)
			f.createAgentsBulk(t, n, "e2sz", string(state.PhaseStopped), nil) // nil ownerFor: every agent owned by f.owner, so R=n

			emitter := &recordingDecisionAuditEmitter{}
			f.srv.authzService.SetDecisionAuditEmitter(emitter)

			// No fit: always paged, regardless of n (complete requires hasFit).
			rec := doRequestAsUser(t, f.srv, f.owner, http.MethodGet, f.listPath(fmt.Sprintf("sort=updated&limit=%d", limit)), nil)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			resp := mustDecodeListAgentsResponse(t, rec.Body)

			assert.Len(t, resp.Agents, wantPEff, "the page must hold exactly the worked table's P_eff, not min(limit, n)")
			assert.Equal(t, n, resp.TotalCount, "totalCount is the full readable candidate count, independent of page size")
			if wantPEff < n {
				assert.NotEmpty(t, resp.NextCursor, "fewer items than n were returned, so there must be a next page")
			} else {
				assert.Empty(t, resp.NextCursor, "P_eff consumed every candidate in one page")
			}

			want := 5 + n + 7*wantPEff
			assert.Len(t, emitter.records, want, "decision cost must reflect the worked table's P_eff, not the requested/clamped limit")
			assert.LessOrEqual(t, len(emitter.records), sortedProjectDecisionCeiling)
		})
	}
}

// TestListProjectAgentsSorted_PagedPageSize_ScopedToken_StaysUnderCeiling
// checks that a scoped token holding agent:list without agent:read and a
// normal caller receive the exact same page size and page items at n=2,000
// (P_eff = min(limit, floor((4000-n)/8)) = 250), while keeping both callers
// within sortedProjectDecisionCeiling (5+n+8*P_eff = 4,005 for the scoped
// token, 5+n+7*P_eff = 3,755 for the normal caller).
func TestListProjectAgentsSorted_PagedPageSize_ScopedToken_StaysUnderCeiling(t *testing.T) {
	const limit, n = 500, 2000
	const wantPEff = 250 // floor((4000-2000)/8) = 250
	require.Equal(t, wantPEff, effectivePagedPageSize(limit, n),
		"this test's hard-coded pEff must track effectivePagedPageSize's actual behavior")

	f := sortedListSetup(t)
	f.createAgentsBulk(t, n, "e2scoped", string(state.PhaseStopped), nil)
	key := mintScopedUAT(t, f.srv, f.owner.ID, f.project.ID, []string{"agent:list"})

	query := f.listPath(fmt.Sprintf("sort=updated&limit=%d", limit))

	emitter := &recordingDecisionAuditEmitter{}
	f.srv.authzService.SetDecisionAuditEmitter(emitter)

	rec := doRequestWithUAT(t, f.srv, key, http.MethodGet, query, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resp := mustDecodeListAgentsResponse(t, rec.Body)

	assert.Len(t, resp.Agents, wantPEff, "a scoped token's page is sized for 8 decisions per row")
	assert.Equal(t, n, resp.TotalCount)
	assert.NotEmpty(t, resp.NextCursor)
	scopedIDs := make([]string, len(resp.Agents))
	for i, a := range resp.Agents {
		scopedIDs[i] = a.ID
		require.NotNil(t, a.Cap)
		assert.NotContains(t, a.Cap.Actions, string(ActionRead), "no read capability without agent:read")
	}

	wantScoped := 5 + n + 8*wantPEff
	assert.Len(t, emitter.records, wantScoped, "decision cost of a scoped-token paged request")
	assert.LessOrEqual(t, len(emitter.records), sortedProjectDecisionCeiling, "the decision ceiling")

	// Normal caller receives the exact same page size and page items.
	normalEmitter := &recordingDecisionAuditEmitter{}
	f.srv.authzService.SetDecisionAuditEmitter(normalEmitter)

	normalRec := doRequestAsUser(t, f.srv, f.owner, http.MethodGet, query, nil)
	require.Equal(t, http.StatusOK, normalRec.Code, normalRec.Body.String())
	normalResp := mustDecodeListAgentsResponse(t, normalRec.Body)

	assert.Len(t, normalResp.Agents, wantPEff, "normal caller gets the same uniform page size")
	assert.Equal(t, n, normalResp.TotalCount)
	assert.NotEmpty(t, normalResp.NextCursor)
	normalIDs := make([]string, len(normalResp.Agents))
	for i, a := range normalResp.Agents {
		normalIDs[i] = a.ID
	}
	assert.Equal(t, scopedIDs, normalIDs, "page items must match across normal and scoped callers")

	wantNormal := 5 + n + 7*wantPEff
	assert.Len(t, normalEmitter.records, wantNormal, "decision cost of a normal-caller paged request")
	assert.LessOrEqual(t, len(normalEmitter.records), sortedProjectDecisionCeiling, "the decision ceiling")
}

// TestListProjectAgentsSorted_PagedWalk_PageSizeBound_AllReadableReturnedOnce
// is the page-size bound's walk test: a limit=500 walk over n=2,000 must
// still return every readable agent exactly once, in order, even though
// P_eff (250 at n=2,000) is well under the requested limit -- both at R=n
// (every page item readable) and at R=400 (a strict readable subset, the
// R<n case).
func TestListProjectAgentsSorted_PagedWalk_PageSizeBound_AllReadableReturnedOnce(t *testing.T) {
	t.Run("R=n", func(t *testing.T) {
		f := sortedListSetup(t)
		const n = 2000
		f.createAgentsBulk(t, n, "e2walk-full", string(state.PhaseStopped), nil)

		want := referenceOrderIDs(t, f.store, f.project.ID, "updated", "desc", n+1)
		require.Len(t, want, n)

		got := walkAllPagesIDs(t, f, "desc", 500)
		assert.Equal(t, want, got, "a limit=500 walk at n=2,000 (R=n) must still concatenate to the full reference order despite P_eff<limit")
	})

	t.Run("R=400", func(t *testing.T) {
		f := sortedListSetup(t)
		caller := &store.User{
			ID: tid("sl-e2walk-caller"), Email: "sl-e2walk@test.com", DisplayName: "Caller",
			Role: store.UserRoleMember, Status: "active",
		}
		require.NoError(t, f.store.CreateUser(context.Background(), caller))
		ensureHubMembership(context.Background(), f.store, caller.ID)
		grantProjectListOnly(t, f.store, caller.ID, f.project.ID, "sl-e2walk-list-only")

		const n, r = 2000, 400
		agents := f.createAgentsBulk(t, n, "e2walk-partial", string(state.PhaseStopped), func(i int) string {
			if i < r {
				return caller.ID // readable to caller via the owner relationship grant
			}
			return f.owner.ID // unreadable to caller: no agent.read permission, no ownership
		})
		readable := make(map[string]bool, r)
		for i := 0; i < r; i++ {
			readable[agents[i].ID] = true
		}

		full := referenceOrderIDs(t, f.store, f.project.ID, "updated", "desc", n+1)
		require.Len(t, full, n)
		var want []string
		for _, id := range full {
			if readable[id] {
				want = append(want, id)
			}
		}
		require.Len(t, want, r)

		got := walkAllPagesIDsAs(t, f, caller, "desc", 500)
		assert.Equal(t, want, got, "a limit=500 walk at n=2,000, R=400 must return every readable agent exactly once, in reference order")
	})
}

// TestListProjectAgentsSorted_PagedRaced_PageSizeBound_StaysUnderRacedCeiling
// is the page-size bound's raced variant: at n=501, limit=500 (so
// P_eff=437, per effectivePagedPageSize), racing every single page item
// still costs exactly 4,002 decisions (5+n+8*P_eff: every raced item costs
// 8, not 7, because the race re-decision redoes all 8 actions including
// read, not just the 7 remaining ones) -- well inside the raced exception to
// the decision ceiling (4,005 + 500 = 4,505).
//
// pEff (and therefore the expected decision count) is hard-coded here, not
// derived by calling effectivePagedPageSize -- see
// PagedPageSize_BoundedByN_DesignSizes's doc comment for why a
// self-referential expected value cannot catch an over-strict P_eff.
func TestListProjectAgentsSorted_PagedRaced_PageSizeBound_StaysUnderRacedCeiling(t *testing.T) {
	f, _, fault := sortedListSetupWithFault(t, newRacingAllMembersStore)
	const n = 501
	const limit = 500
	const wantPEff = 437 // floor((4000-501)/8) = floor(3499/8) = 437
	f.createAgentsBulk(t, n, "e2raced", string(state.PhaseStopped), nil)

	require.Equal(t, wantPEff, effectivePagedPageSize(limit, n),
		"this test's hard-coded pEff must track effectivePagedPageSize's actual behavior")
	require.Less(t, wantPEff, n, "a race on every page item is only interesting if the page doesn't already cover every candidate")

	fault.Arm()

	emitter := &recordingDecisionAuditEmitter{}
	f.srv.authzService.SetDecisionAuditEmitter(emitter)

	rec := doRequestAsUser(t, f.srv, f.owner, http.MethodGet, f.listPath(fmt.Sprintf("sort=updated&limit=%d", limit)), nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resp := mustDecodeListAgentsResponse(t, rec.Body)
	require.Len(t, resp.Agents, wantPEff, "every page item must still be kept: the race only changes Labels, which no filter in this request cares about")

	const want = 5 + n + 8*wantPEff // 5 + 501 + 8*437 = 4,002
	assert.Len(t, emitter.records, want, "every page item raced costs 8 (full re-decision), not 7")
	assert.LessOrEqual(t, want, 4504, "the raced exception to the decision ceiling")
}

// newRacingAllMembersStore is the installStoreFault wrap func for
// racingAllMembersStore.
func newRacingAllMembersStore(inner store.Store, fault *storeFaultSwitch) store.Store {
	return newRacingAllMembersHookStore(inner, fault)
}
