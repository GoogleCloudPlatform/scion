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

package entadapter

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/mcpauth"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestMCPAuthAttempt(ownerID, requestID string, mode mcpauth.Mode, now time.Time) *store.MCPAuthAttempt {
	return &store.MCPAuthAttempt{
		ProjectID:       uuid.NewString(),
		AgentID:         uuid.NewString(),
		OwnerUserID:     ownerID,
		ServerName:      mcpauth.ApprovedServerName,
		Mode:            mode,
		BrokerID:        "broker-1",
		ContainerID:     "run:r1",
		AgentGeneration: 1,
		ConfigSHA256:    mcpauth.ComputeConfigSHA256(mcpauth.ServerFingerprintInput{ServerName: "auth-probe", Transport: "http", URL: "https://fixture.test/mcp"}),
		RequestID:       requestID,
		ProcessNonce:    uuid.NewString(),
		CallbackPort:    18541,
		CreatedAt:       now,
		ExpiresAt:       now.Add(mcpauth.AttemptTTL),
	}
}

func TestMCPAuthAttemptStore_CreateIdempotencyAndCAS(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewMCPAuthAttemptStore(client)

	now := time.Now().UTC().Truncate(time.Microsecond)
	ownerID := uuid.NewString()
	reqID := uuid.NewString()

	// Create login attempt -> starting, version 1.
	in := newTestMCPAuthAttempt(ownerID, reqID, mcpauth.ModeLogin, now)
	row, created, err := s.CreateMCPAuthAttempt(ctx, in)
	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, mcpauth.StateStarting, row.State)
	assert.Equal(t, int64(1), row.Version)
	assert.Equal(t, int64(0), row.BrokerEventSeq)

	// Duplicate (owner_user_id, request_id) returns existing row, created=false.
	dupIn := newTestMCPAuthAttempt(ownerID, reqID, mcpauth.ModeCheck, now)
	existing, created2, err := s.CreateMCPAuthAttempt(ctx, dupIn)
	require.NoError(t, err)
	assert.False(t, created2)
	assert.Equal(t, row.ID, existing.ID)
	assert.Equal(t, mcpauth.ModeLogin, existing.Mode)

	// CAS transition starting -> awaiting_authorization with seq=1.
	seq1 := int64(1)
	updated, err := s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:                    row.ID,
		ExpectedVersion:       1,
		AllowedFrom:           []mcpauth.State{mcpauth.StateStarting},
		ToState:               mcpauth.StateAwaitingAuthorization,
		ExpectedProcessNonce:  row.ProcessNonce,
		ExpectedContainerID:   row.ContainerID,
		ExpectedConfigSHA256:  row.ConfigSHA256,
		RequireSeqGreaterThan: true,
		NewBrokerEventSeq:     &seq1,
		Now:                   now.Add(time.Second),
	})
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAwaitingAuthorization, updated.State)
	assert.Equal(t, int64(2), updated.Version)
	assert.Equal(t, int64(1), updated.BrokerEventSeq)

	// Delayed/duplicate seq=1 must fail CAS with ErrVersionConflict.
	_, err = s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:                    row.ID,
		ExpectedVersion:       2,
		AllowedFrom:           []mcpauth.State{mcpauth.StateAwaitingAuthorization},
		ToState:               mcpauth.StateAuthorized,
		RequireSeqGreaterThan: true,
		NewBrokerEventSeq:     &seq1,
		Now:                   now.Add(2 * time.Second),
	})
	assert.True(t, errors.Is(err, store.ErrVersionConflict))

	// Stale version must fail CAS with ErrVersionConflict.
	seq2 := int64(2)
	_, err = s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:                    row.ID,
		ExpectedVersion:       1,
		AllowedFrom:           []mcpauth.State{mcpauth.StateAwaitingAuthorization},
		ToState:               mcpauth.StateAuthorized,
		RequireSeqGreaterThan: true,
		NewBrokerEventSeq:     &seq2,
		Now:                   now.Add(2 * time.Second),
	})
	assert.True(t, errors.Is(err, store.ErrVersionConflict))

	// Advance to authorized -> checking -> ready.
	updated, err = s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:                    row.ID,
		ExpectedVersion:       2,
		AllowedFrom:           []mcpauth.State{mcpauth.StateAwaitingAuthorization},
		ToState:               mcpauth.StateAuthorized,
		RequireSeqGreaterThan: true,
		NewBrokerEventSeq:     &seq2,
		Now:                   now.Add(3 * time.Second),
	})
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateAuthorized, updated.State)

	updated, err = s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:              row.ID,
		ExpectedVersion: 3,
		AllowedFrom:     []mcpauth.State{mcpauth.StateAuthorized},
		ToState:         mcpauth.StateChecking,
		Now:             now.Add(4 * time.Second),
	})
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateChecking, updated.State)

	verifiedAt := now.Add(5 * time.Second)
	seq3 := int64(3)
	updated, err = s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:                    row.ID,
		ExpectedVersion:       4,
		AllowedFrom:           []mcpauth.State{mcpauth.StateChecking},
		ToState:               mcpauth.StateReady,
		RequireSeqGreaterThan: true,
		NewBrokerEventSeq:     &seq3,
		VerifiedAt:            &verifiedAt,
		Now:                   verifiedAt,
	})
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateReady, updated.State)
	require.NotNil(t, updated.VerifiedAt)
	require.NotNil(t, updated.TerminalAt)

	// Late cancel against terminal ready must fail CAS.
	cancelCode := mcpauth.ErrCancelled
	_, err = s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:              row.ID,
		ExpectedVersion: 5,
		AllowedFrom:     []mcpauth.State{mcpauth.StateStarting, mcpauth.StateAwaitingAuthorization, mcpauth.StateAuthorized, mcpauth.StateChecking},
		ToState:         mcpauth.StateCancelled,
		ErrorCode:       &cancelCode,
		Now:             now.Add(6 * time.Second),
	})
	assert.True(t, errors.Is(err, store.ErrVersionConflict))
}

func TestMCPAuthAttemptStore_ConcurrentCASOnlyOneWinner(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewMCPAuthAttemptStore(client)

	now := time.Now().UTC().Truncate(time.Microsecond)
	row, created, err := s.CreateMCPAuthAttempt(ctx, newTestMCPAuthAttempt(uuid.NewString(), uuid.NewString(), mcpauth.ModeLogin, now))
	require.NoError(t, err)
	require.True(t, created)

	var wg sync.WaitGroup
	winners := make(chan mcpauth.State, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		ec := mcpauth.ErrCancelled
		if u, err := s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
			ID:              row.ID,
			ExpectedVersion: 1,
			AllowedFrom:     []mcpauth.State{mcpauth.StateStarting},
			ToState:         mcpauth.StateCancelled,
			ErrorCode:       &ec,
			Now:             now.Add(time.Second),
		}); err == nil {
			winners <- u.State
		}
	}()
	go func() {
		defer wg.Done()
		seq := int64(1)
		if u, err := s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
			ID:                    row.ID,
			ExpectedVersion:       1,
			AllowedFrom:           []mcpauth.State{mcpauth.StateStarting},
			ToState:               mcpauth.StateAwaitingAuthorization,
			RequireSeqGreaterThan: true,
			NewBrokerEventSeq:     &seq,
			Now:                   now.Add(time.Second),
		}); err == nil {
			winners <- u.State
		}
	}()
	wg.Wait()
	close(winners)

	var got []mcpauth.State
	for st := range winners {
		got = append(got, st)
	}
	assert.Len(t, got, 1, "exactly one concurrent CAS writer must win")
}

func TestMCPAuthAttemptStore_ExpireAndPurgeOnlyTerminal(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewMCPAuthAttemptStore(client)

	base := time.Now().UTC().Truncate(time.Microsecond).Add(-26 * time.Hour)
	// Old active attempt (past deadline).
	oldActive, _, err := s.CreateMCPAuthAttempt(ctx, newTestMCPAuthAttempt(uuid.NewString(), uuid.NewString(), mcpauth.ModeLogin, base))
	require.NoError(t, err)

	// Fresh active attempt (not expired).
	freshNow := time.Now().UTC().Truncate(time.Microsecond)
	freshActive, _, err := s.CreateMCPAuthAttempt(ctx, newTestMCPAuthAttempt(uuid.NewString(), uuid.NewString(), mcpauth.ModeLogin, freshNow))
	require.NoError(t, err)

	// Expire sweep at base+10m expires only oldActive.
	expired, err := s.ExpireMCPAuthAttempts(ctx, base.Add(10*time.Minute), 10)
	require.NoError(t, err)
	require.Len(t, expired, 1)
	assert.Equal(t, oldActive.ID, expired[0].ID)
	assert.Equal(t, mcpauth.StateExpired, expired[0].State)
	require.NotNil(t, expired[0].ErrorCode)
	assert.Equal(t, mcpauth.ErrExpired, *expired[0].ErrorCode)

	// Purge terminal rows older than 24h deletes oldActive, preserves freshActive.
	purged, err := s.PurgeTerminalMCPAuthAttempts(ctx, freshNow.Add(-24*time.Hour), 10)
	require.NoError(t, err)
	assert.Equal(t, 1, purged)

	_, err = s.GetMCPAuthAttempt(ctx, oldActive.ID)
	assert.True(t, errors.Is(err, store.ErrNotFound))

	stillThere, err := s.GetMCPAuthAttempt(ctx, freshActive.ID)
	require.NoError(t, err)
	assert.Equal(t, mcpauth.StateStarting, stillThere.State)
}

func TestMCPAuthAttemptStore_ListActiveAcrossAgents(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewMCPAuthAttemptStore(client)
	now := time.Now().UTC().Truncate(time.Microsecond)

	agent1 := uuid.NewString()
	agent2 := uuid.NewString()
	a1, _, err := s.CreateMCPAuthAttempt(ctx, newTestMCPAuthAttempt(agent1, uuid.NewString(), mcpauth.ModeLogin, now))
	require.NoError(t, err)
	a2, _, err := s.CreateMCPAuthAttempt(ctx, newTestMCPAuthAttempt(agent2, uuid.NewString(), mcpauth.ModeLogin, now.Add(time.Second)))
	require.NoError(t, err)
	a3, _, err := s.CreateMCPAuthAttempt(ctx, newTestMCPAuthAttempt(agent2, uuid.NewString(), mcpauth.ModeLogin, now.Add(2*time.Second)))
	require.NoError(t, err)

	// Cancel a3 so it is terminal.
	ec := mcpauth.ErrCancelled
	_, err = s.TransitionMCPAuthAttempt(ctx, store.MCPAuthAttemptTransition{
		ID:              a3.ID,
		ExpectedVersion: a3.Version,
		AllowedFrom:     []mcpauth.State{mcpauth.StateStarting},
		ToState:         mcpauth.StateCancelled,
		ErrorCode:       &ec,
		Now:             now.Add(3 * time.Second),
	})
	require.NoError(t, err)

	allActive, err := s.ListActiveMCPAuthAttempts(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, allActive, 2)
	ids := []string{allActive[0].ID, allActive[1].ID}
	assert.Contains(t, ids, a1.ID)
	assert.Contains(t, ids, a2.ID)
}
