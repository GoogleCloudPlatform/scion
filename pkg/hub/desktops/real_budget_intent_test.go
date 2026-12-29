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

package desktops

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// The tests in this file run the REAL brokerbudget ledger (#13031) under the
// real Hub handlers, store and broker manager; nothing about accounting is
// simulated. They read the ledger's own usage view (Ledger.Usage) and the
// reservation rows it writes.

func realCharges(t *testing.T, env *intentEnv) int64 {
	t.Helper()
	return desktopCount(t, env.deps.BudgetLedger(), env.broker.ID)
}

// One allocation and one real ledger charge for a deduplicated create, across
// concurrent same-ID submissions and a lost Hub response retried after a Hub
// restart.
func TestRealBudget_DeduplicatedCreateChargesOnce(t *testing.T) {
	env := newIntentEnv(t, 4)

	var wg sync.WaitGroup
	codes := make(chan int, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Once", RequestID: "req-real-once"})
			codes <- resp.StatusCode
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()
	close(codes)
	created := 0
	for c := range codes {
		if c == http.StatusCreated {
			created++
		} else {
			assert.Equal(t, http.StatusOK, c)
		}
	}
	assert.Equal(t, 1, created, "exactly one submission wins")
	assert.EqualValues(t, 1, realCharges(t, env), "one real budget charge")
	assert.Equal(t, 1, env.effects(t).slots, "one broker allocation")

	// The Hub response was lost: a new Hub process serves the retry.
	env.handler = NewHandlers(env.deps)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Once", RequestID: "req-real-once"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	assert.EqualValues(t, 1, realCharges(t, env), "the retry replays the held charge")
	assert.Equal(t, 1, env.effects(t).slots)
	assert.Equal(t, 1, env.effects(t).dispatches, "a Hub-level replay does not dispatch again")
}

// Initial refusals, an unverified fixed-console source, and a rejected replay
// charge nothing.
func TestRealBudget_RefusalsAndUnverifiedSourceChargeNothing(t *testing.T) {
	env := newIntentEnv(t, 4)

	// A malformed ID fails before any side effect (a missing ID is covered by
	// TestCreateIntent_MissingRequestIDRejected...; the test client injects one).
	for _, id := range []string{"bad id"} {
		resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "X", RequestID: id})
		require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		_ = resp.Body.Close()
	}
	// A changed payload under a used ID is refused, with no second charge.
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "A", RequestID: "req-a"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	_ = resp.Body.Close()
	require.EqualValues(t, 1, realCharges(t, env))
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "B", RequestID: "req-a"})
	require.Equal(t, http.StatusConflict, resp.StatusCode)
	_ = resp.Body.Close()
	assert.EqualValues(t, 1, realCharges(t, env), "a rejected replay adds nothing")

	// An unverified fixed-console broker is refused before any intent,
	// charge or dispatch.
	unverified, umgr := env.seedBroker(t, env.proj.ID, "fixed-console", []string{"desktops"}, []string{"desktops"}, 2)
	env.putBrokerSettings(t, unverified.ID, bigBudget(), false)
	env.adapter.RegisterBroker(unverified.ID, desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: unverified.ID, TargetID: "linux:" + unverified.ID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"}, MaxDesktops: 2,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
		Binding: unverifiedBinding{},
	}))
	_ = umgr
	before := env.effects(t)
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "Console", RequestID: "req-console", BrokerID: unverified.ID})
	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	assert.Equal(t, ErrCodeSourceUnverified, errCode(decodeBody(t, resp)))
	assert.Equal(t, before, env.effects(t), "unverified source: 0 rows, 0 charges, 0 dispatches")
	assert.Zero(t, desktopCount(t, env.deps.BudgetLedger(), unverified.ID))
}

type unverifiedBinding struct{}

func (unverifiedBinding) Admit(string) error   { return nil }
func (unverifiedBinding) Retire() error        { return nil }
func (unverifiedBinding) SourceVerified() bool { return false }

// An ambiguous create keeps its real charge while quarantined and releases it
// exactly once after the provider confirms cleanup.
func TestRealBudget_AmbiguityRetainsChargeAndReleasesOnce(t *testing.T) {
	env := newIntentEnv(t, 4)
	env.fa.loseReply = func() error { return errors.New("broker reply lost") }
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Amb", RequestID: "req-amb"})
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	_ = resp.Body.Close()
	items, err := env.st.ListDesktopsByProject(context.Background(), env.proj.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	d := items[0]
	assert.True(t, d.Quarantined)
	assert.EqualValues(t, 1, realCharges(t, env), "charge retained during ambiguity")

	// Reconciliation during the ambiguity must not release it.
	rep := reconcile(t, env.deps.BudgetLedger(), env.broker.ID)
	assert.Zero(t, rep.Released)
	assert.EqualValues(t, 1, realCharges(t, env))

	// Unconfirmed cleanup (broker restart: empty manager) keeps it.
	env.fa.loseReply = nil
	fresh := desktop.NewBrokerDesktopManager(desktop.BrokerDesktopConfig{
		BrokerID: env.broker.ID, TargetID: "linux:" + env.broker.ID,
		SupportedWorkloads: []string{"desktops"}, EnabledWorkloads: []string{"desktops"}, MaxDesktops: 4,
		SourceFactory: func(ctx context.Context, desktopID, allocationID string) (desktop.CaptureSource, error) {
			return desktop.NewSyntheticCaptureSource(desktop.MakeLiveTestFrame(32, 24, 1, 0x42)), nil
		},
	})
	require.NoError(t, env.mgr.Close())
	env.adapter.RegisterBroker(env.broker.ID, fresh)
	resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	_ = resp.Body.Close()
	assert.EqualValues(t, 1, realCharges(t, env), "an empty manager proves nothing; charge retained")

	// Authoritative confirmation: released once, however often Delete repeats.
	env.fa.absenceFor.Store(d.AllocationID)
	for i := 0; i < 3; i++ {
		resp = env.doJSON(t, http.MethodDelete, "/api/v1/desktops/"+d.ID, "owner-1", store.DesktopPrincipalHuman, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		_ = resp.Body.Close()
	}
	assert.Zero(t, realCharges(t, env))
	c, r, h := env.ledger.snapshot()
	assert.Equal(t, [3]int{1, 1, 0}, [3]int{c, r, h}, "one charge, released exactly once")
}

// SEC-1: a replay answers exactly like the current GET for the same caller
// and only continues for a caller who is still a desktop participant.
// A removed participant is denied (same-payload and changed-payload) with no
// disclosure, no restored grant, no new charge and no dispatch; a participant
// who left and rejoined is served the same desktop without a second grant.
func TestSEC1_ReplayParityWithGetAndRemovedParticipant(t *testing.T) {
	env := newIntentEnv(t, 4)
	resp := env.create(t, "owner-1", CreateDesktopRequest{Name: "Parity", RequestID: "req-sec1"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	first := decodeBody(t, resp)
	id := stringID(t, first)

	// Response parity: the replay and a GET by the same caller carry the same
	// field set (no create-only excess).
	getResp := env.doJSON(t, http.MethodGet, "/api/v1/desktops/"+id, "owner-1", store.DesktopPrincipalHuman, nil)
	require.Equal(t, http.StatusOK, getResp.StatusCode)
	got := decodeBody(t, getResp)
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "Parity", RequestID: "req-sec1"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	replay := decodeBody(t, resp)
	keys := func(m map[string]any) map[string]bool {
		out := map[string]bool{}
		for k := range m {
			if k != "_raw" {
				out[k] = true
			}
		}
		return out
	}
	assert.Equal(t, keys(got), keys(replay), "replay exposes exactly the GET field set")

	want := env.effects(t)
	parts, err := env.st.ListDesktopParticipants(context.Background(), id)
	require.NoError(t, err)
	require.Len(t, parts, 1)

	// Remove the (project-eligible) creator's participant grant.
	require.NoError(t, env.st.DeleteDesktopParticipant(context.Background(), id, "owner-1"))
	for _, req := range []CreateDesktopRequest{
		{Name: "Parity", RequestID: "req-sec1"},
		{Name: "Changed", RequestID: "req-sec1"},
	} {
		resp = env.create(t, "owner-1", req)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
		body := decodeBody(t, resp)
		assert.Equal(t, "participant_not_eligible", errCode(body))
		raw := body["_raw"].(string)
		assert.NotContains(t, raw, id, "denial reveals nothing about the desktop")
		assert.NotContains(t, raw, ErrCodeRequestIDConflict)
	}
	after, err := env.st.ListDesktopParticipants(context.Background(), id)
	require.NoError(t, err)
	assert.Empty(t, after, "no grant is restored by a denied replay")
	assert.Equal(t, want, env.effects(t), "a denied replay adds no charge, dispatch or allocation")

	// Leave and rejoin: a new grant, then the replay is served again without
	// adding a second grant, charge or dispatch.
	require.NoError(t, env.st.UpsertDesktopParticipant(context.Background(), &store.DesktopParticipant{
		DesktopID: id, PrincipalID: "owner-1", PrincipalKind: store.DesktopPrincipalHuman,
		Role: store.DesktopRoleOwner, GrantSource: "creator", ID: uuid.NewString(),
	}))
	resp = env.create(t, "owner-1", CreateDesktopRequest{Name: "Parity", RequestID: "req-sec1"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, id, stringID(t, decodeBody(t, resp)))
	rejoined, err := env.st.ListDesktopParticipants(context.Background(), id)
	require.NoError(t, err)
	assert.Len(t, rejoined, 1)
	assert.Equal(t, want, env.effects(t))
}
