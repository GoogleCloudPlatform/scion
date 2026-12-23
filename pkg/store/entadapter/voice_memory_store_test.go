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

package entadapter_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mutationaudit"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicememoryentry"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicememorystate"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/GoogleCloudPlatform/scion/pkg/voicememory"
)

func seedVoiceMemoryUser(t *testing.T, client *ent.Client, email string) uuid.UUID {
	t.Helper()
	u, err := client.User.Create().
		SetEmail(email).
		SetDisplayName("Test User").
		Save(context.Background())
	require.NoError(t, err)
	return u.ID
}

func seedVoiceMemoryProject(t *testing.T, client *ent.Client, slug string) uuid.UUID {
	t.Helper()
	p, err := client.Project.Create().
		SetName("Project " + slug).
		SetSlug(slug).
		Save(context.Background())
	require.NoError(t, err)
	return p.ID
}

func testVoiceMemoryActor(userID uuid.UUID) voicememory.AuditActor {
	return voicememory.AuditActor{
		PrincipalKind: "user",
		PrincipalID:   userID.String(),
		ExecutorKind:  "http",
		ExecutorID:    "voice-memory",
	}
}

func TestVoiceMemoryStore_CRUDAndScopeUniqueness(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := entadapter.NewCompositeStore(client)
	ms := cs.VoiceMemory()

	userA := seedVoiceMemoryUser(t, client, "vm-a@example.com")
	userB := seedVoiceMemoryUser(t, client, "vm-b@example.com")
	proj1 := seedVoiceMemoryProject(t, client, "vm-proj-1")
	proj2 := seedVoiceMemoryProject(t, client, "vm-proj-2")

	// Empty state starts at version 0, not paused.
	st, err := ms.GetVoiceMemoryVersion(ctx, userA.String())
	require.NoError(t, err)
	assert.Equal(t, int64(0), st.MemoryVersion)
	assert.False(t, st.Paused)

	// Timestamp with sub-microsecond nanos must round-trip truncated to microseconds.
	t0 := time.Date(2026, 12, 22, 15, 4, 5, 123456789, time.UTC)
	exp := t0.Add(24 * time.Hour)

	// Create global alias.
	resGlobal, err := ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     userA.String(),
		Kind:            voicememory.KindAlias,
		NormalizedKey:   "release team",
		DisplayText:     "By release team I mean Atlas",
		NormalizedValue: "Atlas",
		RefKind:         voicememory.RefKindNone,
		SourceKind:      voicememory.SourceKindVoiceConfirmed,
		Pinned:          true,
		ExpiresAt:       &exp,
		Actor:           testVoiceMemoryActor(userA),
	}, t0)
	require.NoError(t, err)
	assert.Equal(t, int64(1), resGlobal.MemoryVersion)
	assert.Equal(t, int64(1), resGlobal.Entry.Revision)
	assert.Equal(t, "", resGlobal.Entry.ScopeKey)
	assert.Equal(t, t0.Truncate(time.Microsecond), resGlobal.Entry.CreatedAt)
	require.NotNil(t, resGlobal.Entry.ExpiresAt)
	assert.Equal(t, exp.Truncate(time.Microsecond), *resGlobal.Entry.ExpiresAt)

	// Duplicate global key fails with AlreadyExistsError and does not bump version.
	_, err = ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     userA.String(),
		Kind:            voicememory.KindAlias,
		NormalizedKey:   "release team",
		DisplayText:     "Duplicate global",
		NormalizedValue: "Other",
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           testVoiceMemoryActor(userA),
	}, t0.Add(time.Second))
	var dupErr *voicememory.AlreadyExistsError
	require.ErrorAs(t, err, &dupErr)
	assert.Equal(t, resGlobal.Entry.ID, dupErr.Existing.ID)

	stAfterDup, err := ms.GetVoiceMemoryVersion(ctx, userA.String())
	require.NoError(t, err)
	assert.Equal(t, int64(1), stAfterDup.MemoryVersion, "rolled-back duplicate must not bump memory_version")

	// Same key allowed in Project 1 and Project 2 (scope_key isolates scopes identically on SQLite & Postgres).
	resP1, err := ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     userA.String(),
		ProjectID:       proj1.String(),
		Kind:            voicememory.KindAlias,
		NormalizedKey:   "release team",
		DisplayText:     "Project 1 release team is Hermes",
		NormalizedValue: "Hermes",
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           testVoiceMemoryActor(userA),
	}, t0.Add(2*time.Second))
	require.NoError(t, err)
	assert.Equal(t, int64(2), resP1.MemoryVersion)
	assert.Equal(t, proj1.String(), resP1.Entry.ScopeKey)

	resP2, err := ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     userA.String(),
		ProjectID:       proj2.String(),
		Kind:            voicememory.KindAlias,
		NormalizedKey:   "release team",
		DisplayText:     "Project 2 release team is Apollo",
		NormalizedValue: "Apollo",
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           testVoiceMemoryActor(userA),
	}, t0.Add(3*time.Second))
	require.NoError(t, err)
	assert.Equal(t, int64(3), resP2.MemoryVersion)

	// Duplicate in Project 1 fails.
	_, err = ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     userA.String(),
		ProjectID:       proj1.String(),
		Kind:            voicememory.KindAlias,
		NormalizedKey:   "release team",
		DisplayText:     "Dup proj 1",
		NormalizedValue: "Dup",
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           testVoiceMemoryActor(userA),
	}, t0.Add(4*time.Second))
	require.ErrorIs(t, err, voicememory.ErrAlreadyExists)

	// Strict owner isolation: user B sees 0 entries and cannot mutate user A's entries.
	listB, err := ms.ListVoiceMemory(ctx, userB.String(), t0.Add(5*time.Second))
	require.NoError(t, err)
	assert.Empty(t, listB.Entries)

	_, err = ms.DeleteVoiceMemoryEntry(ctx, userB.String(), resGlobal.Entry.ID, testVoiceMemoryActor(userB), t0.Add(5*time.Second))
	require.ErrorIs(t, err, voicememory.ErrNotFound)

	// List for user A returns all 3 entries with microsecond timestamps matching created values.
	listA, err := ms.ListVoiceMemory(ctx, userA.String(), t0.Add(5*time.Second))
	require.NoError(t, err)
	assert.Equal(t, int64(3), listA.State.MemoryVersion)
	require.Len(t, listA.Entries, 3)
	// Pinned global entry sorts first.
	assert.Equal(t, resGlobal.Entry.ID, listA.Entries[0].ID)
	assert.Equal(t, resGlobal.Entry.CreatedAt, listA.Entries[0].CreatedAt)
	require.NotNil(t, listA.Entries[0].ExpiresAt)
	assert.Equal(t, *resGlobal.Entry.ExpiresAt, *listA.Entries[0].ExpiresAt)
}

func TestVoiceMemoryStore_AtomicCapAndReplacement(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	ms := entadapter.NewCompositeStore(client).VoiceMemory()

	user := seedVoiceMemoryUser(t, client, "vm-cap@example.com")
	base := time.Date(2026, 12, 22, 16, 0, 0, 0, time.UTC)

	var entries []voicememory.Entry
	for i := 0; i < voicememory.MaxSavedEntries; i++ {
		res, err := ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
			OwnerUserID:     user.String(),
			Kind:            voicememory.KindFact,
			NormalizedKey:   fmt.Sprintf("fact %02d", i),
			DisplayText:     fmt.Sprintf("Saved fact %02d", i),
			NormalizedValue: fmt.Sprintf("val %02d", i),
			SourceKind:      voicememory.SourceKindWebManual,
			Pinned:          i == 0,
			Actor:           testVoiceMemoryActor(user),
		}, base.Add(time.Duration(i)*time.Second))
		require.NoError(t, err)
		entries = append(entries, res.Entry)
	}

	// 21st entry without replacement fails with MemoryLimitReachedError.
	_, err := ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		Kind:            voicememory.KindFact,
		NormalizedKey:   "fact 20",
		DisplayText:     "Overflow fact",
		NormalizedValue: "overflow",
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           testVoiceMemoryActor(user),
	}, base.Add(30*time.Second))
	var limitErr *voicememory.MemoryLimitReachedError
	require.ErrorAs(t, err, &limitErr)
	assert.Equal(t, voicememory.MaxSavedEntries, limitErr.Limit)
	assert.Len(t, limitErr.Candidates, voicememory.MaxSavedEntries)

	// Missing replace_revision fails immediately.
	target := entries[5]
	_, err = ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		Kind:            voicememory.KindFact,
		NormalizedKey:   "fact 20",
		DisplayText:     "Replacement without rev",
		NormalizedValue: "v20",
		SourceKind:      voicememory.SourceKindWebManual,
		ReplaceEntryID:  target.ID,
		Actor:           testVoiceMemoryActor(user),
	}, base.Add(31*time.Second))
	require.ErrorIs(t, err, voicememory.ErrReplaceRevisionRequired)

	// Stale replace_revision rolls back atomically and returns VersionConflictError with candidates.
	staleRev := int64(99)
	_, err = ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		Kind:            voicememory.KindFact,
		NormalizedKey:   "fact 20",
		DisplayText:     "Replacement stale rev",
		NormalizedValue: "v20",
		SourceKind:      voicememory.SourceKindWebManual,
		ReplaceEntryID:  target.ID,
		ReplaceRevision: &staleRev,
		Actor:           testVoiceMemoryActor(user),
	}, base.Add(32*time.Second))
	var conflictErr *voicememory.VersionConflictError
	require.ErrorAs(t, err, &conflictErr)
	require.NotNil(t, conflictErr.CurrentEntry)
	assert.Equal(t, target.ID, conflictErr.CurrentEntry.ID)
	assert.Len(t, conflictErr.Candidates, voicememory.MaxSavedEntries)

	// Non-existent replace target returns ReplaceTargetNotFoundError with candidates.
	rev1 := int64(1)
	_, err = ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		Kind:            voicememory.KindFact,
		NormalizedKey:   "fact 20",
		DisplayText:     "Replacement missing",
		NormalizedValue: "v20",
		SourceKind:      voicememory.SourceKindWebManual,
		ReplaceEntryID:  uuid.NewString(),
		ReplaceRevision: &rev1,
		Actor:           testVoiceMemoryActor(user),
	}, base.Add(33*time.Second))
	var notFoundErr *voicememory.ReplaceTargetNotFoundError
	require.ErrorAs(t, err, &notFoundErr)
	assert.Len(t, notFoundErr.Candidates, voicememory.MaxSavedEntries)

	// Valid replacement succeeds atomically; count stays 20 and target is gone.
	replaced, err := ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		Kind:            voicememory.KindFact,
		NormalizedKey:   "fact 20",
		DisplayText:     "Replaced fact 05",
		NormalizedValue: "v20",
		SourceKind:      voicememory.SourceKindWebManual,
		ReplaceEntryID:  target.ID,
		ReplaceRevision: &target.Revision,
		Actor:           testVoiceMemoryActor(user),
	}, base.Add(34*time.Second))
	require.NoError(t, err)
	assert.Equal(t, int64(1), replaced.Entry.Revision)

	listed, err := ms.ListVoiceMemory(ctx, user.String(), base.Add(35*time.Second))
	require.NoError(t, err)
	assert.Len(t, listed.Entries, voicememory.MaxSavedEntries)
	for _, e := range listed.Entries {
		assert.NotEqual(t, target.ID, e.ID)
	}
}

func TestVoiceMemoryStore_OptimisticConcurrencyAndExpiry(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	ms := entadapter.NewCompositeStore(client).VoiceMemory()

	user := seedVoiceMemoryUser(t, client, "vm-cas@example.com")
	t0 := time.Date(2026, 12, 22, 17, 0, 0, 0, time.UTC)
	exp := t0.Add(10 * time.Minute)

	created, err := ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		Kind:            voicememory.KindPreference,
		NormalizedKey:   "answer style",
		DisplayText:     "Keep answers concise",
		NormalizedValue: "concise",
		SourceKind:      voicememory.SourceKindWebManual,
		ExpiresAt:       &exp,
		Actor:           testVoiceMemoryActor(user),
	}, t0)
	require.NoError(t, err)

	// Valid update bumps revision 1 -> 2.
	updated, err := ms.UpdateVoiceMemoryEntry(ctx, voicememory.UpdateInput{
		ID:               created.Entry.ID,
		OwnerUserID:      user.String(),
		ExpectedRevision: 1,
		HasDisplayText:   true,
		DisplayText:      "Keep answers under two sentences",
		HasValue:         true,
		NormalizedValue:  "two sentences",
		HasPinned:        true,
		Pinned:           true,
		Actor:            testVoiceMemoryActor(user),
	}, t0.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, int64(2), updated.Entry.Revision)
	assert.Equal(t, int64(2), updated.MemoryVersion)
	assert.True(t, updated.Entry.Pinned)

	// Stale revision 1 returns VersionConflictError with current_entry at revision 2.
	_, err = ms.UpdateVoiceMemoryEntry(ctx, voicememory.UpdateInput{
		ID:               created.Entry.ID,
		OwnerUserID:      user.String(),
		ExpectedRevision: 1,
		HasDisplayText:   true,
		DisplayText:      "Stale overwrite",
		Actor:            testVoiceMemoryActor(user),
	}, t0.Add(2*time.Minute))
	var conflictErr *voicememory.VersionConflictError
	require.ErrorAs(t, err, &conflictErr)
	require.NotNil(t, conflictErr.CurrentEntry)
	assert.Equal(t, int64(2), conflictErr.CurrentEntry.Revision)
	assert.Equal(t, "Keep answers under two sentences", conflictErr.CurrentEntry.DisplayText)

	// After expiry, ListVoiceMemory hides it immediately, Update returns ErrNotFound,
	// and Create opportunistically purges it allowing key reuse.
	afterExp := exp.Add(time.Second)
	listed, err := ms.ListVoiceMemory(ctx, user.String(), afterExp)
	require.NoError(t, err)
	assert.Empty(t, listed.Entries)

	_, err = ms.UpdateVoiceMemoryEntry(ctx, voicememory.UpdateInput{
		ID:               created.Entry.ID,
		OwnerUserID:      user.String(),
		ExpectedRevision: 2,
		HasPinned:        true,
		Pinned:           false,
		Actor:            testVoiceMemoryActor(user),
	}, afterExp)
	require.ErrorIs(t, err, voicememory.ErrNotFound)

	recreated, err := ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		Kind:            voicememory.KindPreference,
		NormalizedKey:   "answer style",
		DisplayText:     "Fresh preference after expiry",
		NormalizedValue: "bullets",
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           testVoiceMemoryActor(user),
	}, afterExp)
	require.NoError(t, err)
	assert.NotEqual(t, created.Entry.ID, recreated.Entry.ID)
}

func TestVoiceMemoryStore_PauseClearCascadeAndContentFreeAudit(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	ms := entadapter.NewCompositeStore(client).VoiceMemory()

	user := seedVoiceMemoryUser(t, client, "vm-audit@example.com")
	proj := seedVoiceMemoryProject(t, client, "vm-cascade-proj")
	t0 := time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC)

	const (
		secretKey   = "super-unique-key-9182"
		secretVal   = "super-unique-val-7364"
		secretText  = "super-unique-display-5519"
		updatedText = "super-unique-updated-8842"
	)

	// Create global + project entry.
	gRes, err := ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		Kind:            voicememory.KindAlias,
		NormalizedKey:   secretKey,
		DisplayText:     secretText,
		NormalizedValue: secretVal,
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           testVoiceMemoryActor(user),
	}, t0)
	require.NoError(t, err)

	_, err = ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		ProjectID:       proj.String(),
		Kind:            voicememory.KindFact,
		NormalizedKey:   "project fact",
		DisplayText:     "Project scoped fact",
		NormalizedValue: "projval",
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           testVoiceMemoryActor(user),
	}, t0.Add(time.Second))
	require.NoError(t, err)

	// Update global entry.
	_, err = ms.UpdateVoiceMemoryEntry(ctx, voicememory.UpdateInput{
		ID:               gRes.Entry.ID,
		OwnerUserID:      user.String(),
		ExpectedRevision: 1,
		HasDisplayText:   true,
		DisplayText:      updatedText,
		Actor:            testVoiceMemoryActor(user),
	}, t0.Add(2*time.Second))
	require.NoError(t, err)

	// Pause blocks creates without bumping version.
	pRes, err := ms.SetVoiceMemoryPaused(ctx, user.String(), true, testVoiceMemoryActor(user), t0.Add(3*time.Second))
	require.NoError(t, err)
	assert.True(t, pRes.Paused)
	require.NotNil(t, pRes.PausedAt)
	assert.Equal(t, int64(4), pRes.MemoryVersion)

	_, err = ms.CreateVoiceMemoryEntry(ctx, voicememory.CreateInput{
		OwnerUserID:     user.String(),
		Kind:            voicememory.KindFact,
		NormalizedKey:   "blocked while paused",
		DisplayText:     "Should not save",
		NormalizedValue: "nope",
		SourceKind:      voicememory.SourceKindWebManual,
		Actor:           testVoiceMemoryActor(user),
	}, t0.Add(4*time.Second))
	require.True(t, errors.Is(err, voicememory.ErrMemoryPaused))

	// Resume re-enables writes.
	rRes, err := ms.SetVoiceMemoryPaused(ctx, user.String(), false, testVoiceMemoryActor(user), t0.Add(5*time.Second))
	require.NoError(t, err)
	assert.False(t, rRes.Paused)
	assert.Nil(t, rRes.PausedAt)

	// Project delete cascades to project-scoped entries only.
	require.NoError(t, client.Project.DeleteOneID(proj).Exec(ctx))
	afterProjDel, err := ms.ListVoiceMemory(ctx, user.String(), t0.Add(6*time.Second))
	require.NoError(t, err)
	require.Len(t, afterProjDel.Entries, 1)
	assert.Equal(t, gRes.Entry.ID, afterProjDel.Entries[0].ID)

	// Clear deletes remaining entry.
	cRes, err := ms.ClearVoiceMemory(ctx, user.String(), testVoiceMemoryActor(user), t0.Add(7*time.Second))
	require.NoError(t, err)
	assert.Equal(t, 1, cRes.DeletedCount)

	// Assert every voice_memory MutationAuditRecord is strictly content-free.
	audits, err := client.MutationAudit.Query().
		Where(mutationaudit.TargetTypeEQ("voice_memory")).
		All(ctx)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(audits), 6)
	for _, a := range audits {
		for _, forbidden := range []string{secretKey, secretVal, secretText, updatedText} {
			assert.NotContains(t, a.BeforeSummary, forbidden, "audit before_summary must be content-free")
			assert.NotContains(t, a.AfterSummary, forbidden, "audit after_summary must be content-free")
		}
	}

	// User delete cascades to voice_memory_states and voice_memory_entries.
	require.NoError(t, client.User.DeleteOneID(user).Exec(ctx))
	stateCount, err := client.VoiceMemoryState.Query().Where(voicememorystate.OwnerUserIDEQ(user)).Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, stateCount)
	entryCount, err := client.VoiceMemoryEntry.Query().Where(voicememoryentry.OwnerUserIDEQ(user)).Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, entryCount)
}
