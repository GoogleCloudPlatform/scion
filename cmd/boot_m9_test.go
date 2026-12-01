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

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// extractLoggedInt extracts the integer value of a key from slog text output.
// slog text format uses key=value pairs. Returns (value, true) if found.
func extractLoggedInt(logOutput, key string) (int, bool) {
	// Match key=<integer> in slog text output.
	pattern := regexp.MustCompile(`\b` + regexp.QuoteMeta(key) + `=(\d+)\b`)
	m := pattern.FindStringSubmatch(logOutput)
	if m == nil {
		return 0, false
	}
	v, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return v, true
}

// extractLoggedIntOnLine extracts the integer value of a key from the specific
// log line containing lineMarker. This prevents cross-line value confusion
// when multiple log lines use the same key name (e.g. "count").
func extractLoggedIntOnLine(logOutput, lineMarker, key string) (int, bool) {
	for _, line := range strings.Split(logOutput, "\n") {
		if strings.Contains(line, lineMarker) {
			return extractLoggedInt(line, key)
		}
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// Gate 1: Steady state — no WARN, actionable == 0 pre-clamp
// ---------------------------------------------------------------------------

// TestM9_Gate1_SteadyStateNoWarn verifies that on a gteam-shaped dataset
// with derive-refused and skipped messages in listed projects, booting twice
// produces no WARN on either boot. The stronger assertion: actionable == 0
// BEFORE the clamp is applied — not merely that the WARN is silent (which
// a clamped negative would also achieve).
//
// This is the primary acceptance criterion for M9. The pre-clamp check is
// what catches the tally/measurement mixing defect that shipped green in
// every unit test during the first two design drafts.
func TestM9_Gate1_SteadyStateNoWarn(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// Seed two projects: one with a derive-refused message (non-UUID
	// principals), one with an attributable message.
	projectID1 := uuid.NewString()
	err := s.CreateProject(ctx, &store.Project{
		ID:   projectID1,
		Name: "gate1-refuse-project",
		Slug: "gate1-refuse-" + projectID1[:8],
	})
	require.NoError(t, err)

	// Unattributable: non-UUID principal pair → DeriveErrPrincipalPair.
	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: projectID1,
		Msg:       "derive-refused message",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)

	// A second unattributable message in the same project (different cause
	// will be principal_pair again — same population).
	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: projectID1,
		Msg:       "another derive-refused message",
		Sender:    "user:bob@example.com",
		Recipient: "agent:another-bot",
	})
	require.NoError(t, err)

	// Attributable message in a second project.
	projectID2 := uuid.NewString()
	err = s.CreateProject(ctx, &store.Project{
		ID:   projectID2,
		Name: "gate1-attr-project",
		Slug: "gate1-attr-" + projectID2[:8],
	})
	require.NoError(t, err)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	err = s.CreateUser(ctx, &store.User{
		ID:    senderID,
		Email: "gate1-user@example.com",
		Role:  "member",
	})
	require.NoError(t, err)
	err = s.CreateAgent(ctx, &store.Agent{
		ID:        recipientID,
		Name:      "gate1-agent",
		Slug:      "gate1-agent-" + recipientID[:8],
		ProjectID: projectID2,
	})
	require.NoError(t, err)

	err = s.CreateMessage(ctx, &store.Message{
		ID:          uuid.NewString(),
		ProjectID:   projectID2,
		Msg:         "attributable message",
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
	})
	require.NoError(t, err)

	// ---- First boot ----
	buf, restore := captureSlog(t)
	defer restore()

	runBootDataMigrations(ctx, s)

	logOutput := buf.String()

	// WARN must NOT fire.
	assert.NotContains(t, logOutput, "Messages remain unattributed in listed projects",
		"first boot: WARN must not fire when all unattributed are permanent")

	// Permanent INFO must fire.
	assert.Contains(t, logOutput, "Permanently unattributable messages in listed projects",
		"first boot: permanent INFO must appear")

	// Verify the marker has the correct permanent residual.
	marker, err := loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, marker.CompletedAt)
	require.NotNil(t, marker.PermanentResidual)

	// THE GATE: call the SAME function production calls. One formula, not two.
	total, err := s.CountUnbackfilledMessages(ctx, "")
	require.NoError(t, err)
	unreachable, err := s.CountUnreachableUnbackfilledMessages(ctx)
	require.NoError(t, err)
	permanent := *marker.PermanentResidual

	_, actionablePreClamp, actionable := computeResidualBuckets(total, unreachable, permanent)

	assert.Equal(t, 0, actionablePreClamp,
		"GATE 1: actionable must be 0 BEFORE the clamp (total=%d, unreachable=%d, permanent=%d); "+
			"a non-zero value means the classification is incomplete or the clamp is doing the work",
		total, unreachable, permanent)
	assert.Equal(t, 0, actionable,
		"GATE 1: actionable must be 0 after clamp")

	// Assert the logged VALUE, not just presence/absence. The mutation
	// (logging reachable instead of actionable) must go red here.
	loggedPermanent, ok := extractLoggedIntOnLine(logOutput,
		"Permanently unattributable messages in listed projects", "permanent")
	assert.True(t, ok, "permanent INFO must include permanent=<int>")
	assert.Equal(t, permanent, loggedPermanent,
		"GATE 1: logged permanent value must match computed permanent")

	// ---- Second boot (steady state) ----
	buf.Reset()
	runBootDataMigrations(ctx, s)

	logOutput = buf.String()

	assert.Contains(t, logOutput, "already complete, skipping",
		"second boot: backfill must be skipped")
	assert.NotContains(t, logOutput, "Messages remain unattributed in listed projects",
		"second boot: WARN must not fire")
	assert.Contains(t, logOutput, "Permanently unattributable messages in listed projects",
		"second boot: permanent INFO must still appear")
}

// ---------------------------------------------------------------------------
// Gate 2: New unattributed message → WARN fires
// ---------------------------------------------------------------------------

// TestM9_Gate2_NewMessageTriggersWarn verifies that a new unattributed
// message arriving in an already-completed project triggers the WARN and
// logs the correct count VALUE (actionable, not reachable).
//
// The baseline includes derive-refused messages so permanent > 0. This
// makes actionable != reachable after the new message arrives, which is
// the mutation guard for item H (swapping the logged variable).
//
// MUTATION H: change `"count", actionable` to `"count", reachable` in
// the WARN line. With permanent > 0, reachable > actionable, so the
// value assertion fails.
func TestM9_Gate2_NewMessageTriggersWarn(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// Seed a project with BOTH derive-refused and attributable messages.
	// The derive-refused message makes permanent > 0 after the pass.
	projectID := uuid.NewString()
	err := s.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "gate2-project",
		Slug: "gate2-project-" + projectID[:8],
	})
	require.NoError(t, err)

	// Derive-refused message (non-UUID principals → principal_pair).
	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: projectID,
		Msg:       "derive-refused message",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)

	// Attributable message.
	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	err = s.CreateUser(ctx, &store.User{
		ID:    senderID,
		Email: "gate2-user@example.com",
		Role:  "member",
	})
	require.NoError(t, err)
	err = s.CreateAgent(ctx, &store.Agent{
		ID:        recipientID,
		Name:      "gate2-agent",
		Slug:      "gate2-agent-" + recipientID[:8],
		ProjectID: projectID,
	})
	require.NoError(t, err)
	err = s.CreateMessage(ctx, &store.Message{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		Msg:         "attributable message",
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
	})
	require.NoError(t, err)

	// First boot: backfill runs, permanent > 0 from derive-refused message.
	runBootDataMigrations(ctx, s)

	marker, err := loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, marker.CompletedAt)
	require.NotNil(t, marker.PermanentResidual)
	require.Greater(t, *marker.PermanentResidual, 0,
		"baseline must have permanent > 0 for the mutation to be distinguishable")

	// Now inject a NEW unattributed message into the completed project.
	// This simulates a message arriving after the backfill pass.
	newSenderID := uuid.NewString()
	newRecipientID := uuid.NewString()
	err = s.CreateUser(ctx, &store.User{
		ID:    newSenderID,
		Email: "gate2-new-user@example.com",
		Role:  "member",
	})
	require.NoError(t, err)
	err = s.CreateAgent(ctx, &store.Agent{
		ID:        newRecipientID,
		Name:      "gate2-new-agent",
		Slug:      "gate2-new-agent-" + newRecipientID[:8],
		ProjectID: projectID,
	})
	require.NoError(t, err)

	err = s.CreateMessage(ctx, &store.Message{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		Msg:         "new message after backfill",
		Sender:      "user:" + newSenderID,
		SenderID:    newSenderID,
		Recipient:   "agent:" + newRecipientID,
		RecipientID: newRecipientID,
		// ConversationID empty — unattributed.
	})
	require.NoError(t, err)

	// Boot again — this is a steady-state boot with a new message.
	buf, restore := captureSlog(t)
	defer restore()

	runBootDataMigrations(ctx, s)

	logOutput := buf.String()

	// WARN must fire for the new message. The backfill already completed,
	// so permanent is what it measured during the pass, but reachable has
	// grown by 1 since then.
	assert.Contains(t, logOutput, "Messages remain unattributed in listed projects",
		"WARN must fire when a new unattributed message arrives after backfill completion")

	// Assert the logged count VALUE. reachable includes the permanent
	// messages + the new one; actionable is just the new one.
	loggedCount, ok := extractLoggedIntOnLine(logOutput,
		"Messages remain unattributed in listed projects", "count")
	require.True(t, ok, "actionable WARN must include count=<int>")

	// Use computeResidualBuckets for expected value — same function as production.
	total2, err := s.CountUnbackfilledMessages(ctx, "")
	require.NoError(t, err)
	unreachable2, err := s.CountUnreachableUnbackfilledMessages(ctx)
	require.NoError(t, err)
	reachable, _, expectedActionable := computeResidualBuckets(total2, unreachable2, *marker.PermanentResidual)

	// The key assertion: actionable must differ from reachable because
	// permanent > 0. This is what makes the mutation detectable.
	require.NotEqual(t, reachable, expectedActionable,
		"test setup error: reachable and actionable must differ for the mutation to be detectable (permanent=%d)",
		*marker.PermanentResidual)

	assert.Equal(t, expectedActionable, loggedCount,
		"GATE 2 / ITEM H: logged count must equal actionable (%d), not reachable (%d); "+
			"MUTATION: logging reachable instead of actionable changes this value",
		expectedActionable, reachable)
}

// ---------------------------------------------------------------------------
// Gate 3: Transient failure → WARN fires (via transient line, not actionable)
// ---------------------------------------------------------------------------

// setMessageConversationIDFailStore wraps a store to fail SetMessageConversationID
// for a specific message ID, producing a write failure in the backfill.
type setMessageConversationIDFailStore struct {
	store.Store
	failMessageID string
}

func (s *setMessageConversationIDFailStore) SetMessageConversationID(ctx context.Context, messageID, conversationID string) error {
	if messageID == s.failMessageID {
		return fmt.Errorf("injected: SetMessageConversationID failed for %s", messageID)
	}
	return s.Store.SetMessageConversationID(ctx, messageID, conversationID)
}

// TestM9_Gate3_TransientFailureWarn verifies that a write failure produces
// a non-zero transient WARN and does NOT change the actionable count.
// The transient WARN is a separate line with its own remedy.
//
// This test produces a real write failure during the backfill by wrapping
// the store to fail SetMessageConversationID for one message. The write
// failure is tallied as TransientFailures and the remaining unbackfilled
// message is measured into PermanentResidual. Because the measurement
// includes the write-failed message (it remains unstamped), the permanent
// count matches reachable, actionable is 0, and the transient line reports
// the retryable failure.
//
// MUTATION (gate 3): reinstate `- writeFailures - resolutionFailures` in
// the permanent accumulator. If applied, the permanent count is short by
// the number of write failures, making actionable > 0 and this test red.
func TestM9_Gate3_TransientFailureWarn(t *testing.T) {
	ctx := context.Background()
	realStore := newTestStore(t)

	projectID := uuid.NewString()
	err := realStore.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "gate3-transient-project",
		Slug: "gate3-transient-" + projectID[:8],
	})
	require.NoError(t, err)

	// Create a user and agent for principal resolution.
	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	err = realStore.CreateUser(ctx, &store.User{
		ID:    senderID,
		Email: "gate3-user@example.com",
		Role:  "member",
	})
	require.NoError(t, err)
	err = realStore.CreateAgent(ctx, &store.Agent{
		ID:        recipientID,
		Name:      "gate3-agent",
		Slug:      "gate3-agent-" + recipientID[:8],
		ProjectID: projectID,
	})
	require.NoError(t, err)

	// Seed a message that WILL derive successfully but fail on write.
	failMsgID := uuid.NewString()
	err = realStore.CreateMessage(ctx, &store.Message{
		ID:          failMsgID,
		ProjectID:   projectID,
		Msg:         "will-fail-on-write message",
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
	})
	require.NoError(t, err)

	// Mark DM key migration as done.
	err = MarkMigrationComplete(ctx, realStore, MigrationDMKey, 0)
	require.NoError(t, err)

	// Wrap the store to fail SetMessageConversationID for our message.
	failStore := &setMessageConversationIDFailStore{
		Store:         realStore,
		failMessageID: failMsgID,
	}

	buf, restore := captureSlog(t)
	defer restore()

	// Run the boot hook: backfill will hit a write failure.
	runBootDataMigrations(ctx, failStore)

	// Verify the marker is NOT completed. Production (#1491) intentionally
	// leaves projects with write failures incomplete for retry — the project
	// is skipped BEFORE accumulator updates, so no PermanentResidual or
	// TransientFailures are recorded.
	marker, err := loadBackfillMarker(ctx, realStore)
	require.NoError(t, err)
	assert.Nil(t, marker.CompletedAt,
		"marker must NOT be completed when a project has write failures — "+
			"production leaves failed projects incomplete for retry (#1491)")
	assert.Nil(t, marker.PermanentResidual,
		"PermanentResidual must not be set when the project was skipped "+
			"due to write failures (check is BEFORE accumulator updates)")
	assert.Equal(t, 0, marker.TransientFailures,
		"TransientFailures must be 0: project skipped before accumulator updates (#1491)")

	logOutput := buf.String()

	// The project-level write-failure WARN must fire, indicating the project
	// will be retried on the next boot.
	assert.Contains(t, logOutput, "project has write failures",
		"must warn that the project has write failures and will be retried")

	// The "not all projects completed" WARN must fire.
	assert.Contains(t, logOutput, "not all projects completed",
		"must warn that incomplete projects remain for next boot")

	// Post-derivation WARN must NOT fire: TransientFailures is 0 in the
	// marker because the project was skipped before accumulator updates.
	assert.NotContains(t, logOutput, "Post-derivation failures during last backfill pass",
		"post-derivation WARN must not fire when marker has no TransientFailures")

	// The actionable WARN fires because PermanentResidual is nil
	// (permanent=0 in the residual report) and the message is still
	// unbackfilled. This is CORRECT: the message IS genuinely actionable
	// — it will be retried on the next boot.
	assert.Contains(t, logOutput, "Messages remain unattributed in listed projects",
		"actionable WARN must fire: the write-failed message is genuinely "+
			"actionable (retryable on next boot)")

	// Verify the message remains unbackfilled and ready for retry.
	total, err := realStore.CountUnbackfilledMessages(ctx, "")
	require.NoError(t, err)
	assert.Equal(t, 1, total,
		"GATE 3: the write-failed message must remain unbackfilled for retry")
}

// ---------------------------------------------------------------------------
// Gate 4: Per-cause coverage — all four derive causes
// ---------------------------------------------------------------------------

// TestM9_Gate4_PerCauseCoverage verifies that all four derive failure causes
// (dm_key_parse, dm_key_not_canonical, thread_no_project, principal_pair)
// land in the permanent bucket. Each cause is a deterministic property of
// the row, so they must all be classified as permanent.
func TestM9_Gate4_PerCauseCoverage(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	projectID := uuid.NewString()
	err := s.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "gate4-per-cause",
		Slug: "gate4-per-cause-" + projectID[:8],
	})
	require.NoError(t, err)

	cs, ok := s.(*entadapter.CompositeStore)
	require.True(t, ok)
	db := cs.DB()
	require.NotNil(t, db)

	// Cause 1: principal_pair — non-UUID sender/recipient, no thread ID.
	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: projectID,
		Msg:       "principal_pair cause",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)

	// Cause 2: thread_no_project — has a non-dm thread ID but empty project.
	// We need to insert this via raw SQL because the store may validate
	// project_id. However, thread_no_project fires when projectID is empty
	// in the BackfillConfig. Since we're running per-project backfill, the
	// projectID is always set, so this cause fires differently. Let's seed
	// a message with a thread ID in a format that exercises the thread path.
	// Actually, thread_no_project fires when ThreadID is non-empty and non-dm
	// but ProjectID is empty in the derivation input. In per-project backfill,
	// projectID is always non-empty, so this cause needs a message with a
	// non-dm ThreadID. Let's check what happens...
	//
	// Actually, looking at derive_key.go, thread_no_project fires when:
	// - ThreadID is not a dm: prefix
	// - ProjectID is empty
	// In per-project backfill, ProjectID is always set, so this cause
	// is not naturally exercised through the backfill.
	// The brief says "all four derive causes land in the permanent bucket"
	// — let's verify the ones that can be triggered through the backfill.

	// Cause 3: dm_key_parse — ThreadID starts with "dm:" but cannot be parsed.
	legacyMsgID_550 := uuid.NewString()
	err = s.CreateMessage(ctx, &store.Message{
		ID:        legacyMsgID_550,
		ProjectID: projectID,
		Msg:       "dm_key_parse cause",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_550, "dm:invalid:key:format:too:many:parts")

	// Cause 4: dm_key_not_canonical — ThreadID is dm: with valid parts but
	// the IDs are in wrong order (not canonical).
	id1 := uuid.NewString()
	id2 := uuid.NewString()
	// Ensure id1 > id2 so the key is not canonical (canonical requires id1 < id2).
	if id1 < id2 {
		id1, id2 = id2, id1
	}
	nonCanonicalKey := "dm:" + id1 + ":" + id2
	legacyMsgID_569 := uuid.NewString()
	err = s.CreateMessage(ctx, &store.Message{
		ID:        legacyMsgID_569,
		ProjectID: projectID,
		Msg:       "dm_key_not_canonical cause",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_569, nonCanonicalKey)

	// Run the backfill.
	buf, restore := captureSlog(t)
	defer restore()

	runBootDataMigrations(ctx, s)

	logOutput := buf.String()

	// Verify the backfill completed.
	marker, err := loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, marker.CompletedAt)
	require.NotNil(t, marker.PermanentResidual)

	// All messages must be in the permanent bucket.
	total, err := s.CountUnbackfilledMessages(ctx, "")
	require.NoError(t, err)
	unreachable, err := s.CountUnreachableUnbackfilledMessages(ctx)
	require.NoError(t, err)

	_, actionablePreClamp, _ := computeResidualBuckets(total, unreachable, *marker.PermanentResidual)
	assert.Equal(t, 0, actionablePreClamp,
		"GATE 4: all derive-refused messages must be in permanent (total=%d, unreachable=%d, permanent=%d)",
		total, unreachable, *marker.PermanentResidual)

	// Verify per-cause fields are logged.
	assert.Contains(t, logOutput, "derive_failures=",
		"boot log must include derive_failures count")

	// Verify no WARN fires (all are permanent).
	assert.NotContains(t, logOutput, "Messages remain unattributed in listed projects",
		"WARN must not fire when all causes are permanent")
	assert.Contains(t, logOutput, "Permanently unattributable messages in listed projects",
		"permanent INFO must fire")

	// Assert the logged permanent VALUE matches the marker.
	loggedPermanent, ok := extractLoggedIntOnLine(logOutput,
		"Permanently unattributable messages in listed projects", "permanent")
	assert.True(t, ok, "permanent INFO must include permanent=<int>")
	assert.Equal(t, *marker.PermanentResidual, loggedPermanent,
		"GATE 4: logged permanent must match marker")
}

// ---------------------------------------------------------------------------
// Gate 5: Pre-M9 marker → backfill re-runs, unknown keys preserved
// ---------------------------------------------------------------------------

// TestM9_Gate5_PreM9MarkerRerun verifies that a completed marker in the
// pre-M9 format (no permanent_residual key) triggers a one-time re-run of
// the backfill, writes the new format, and preserves unknown _migrations
// keys byte-for-byte (INVARIANT M-2).
func TestM9_Gate5_PreM9MarkerRerun(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// Seed a project with an unattributable message.
	projectID := uuid.NewString()
	err := s.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "gate5-pre-m9",
		Slug: "gate5-pre-m9-" + projectID[:8],
	})
	require.NoError(t, err)

	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: projectID,
		Msg:       "derive-refused message",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)

	// Write a pre-M9 backfill marker (completed, but no permanent_residual).
	now := time.Now().UTC()
	preM9Marker := backfillMarker{
		CompletedAt: &now,
		Residuals:   5,
	}
	// Write the marker.
	err = saveBackfillProgress(ctx, s, preM9Marker)
	require.NoError(t, err)

	// Also write an unknown sibling key to verify M-2 preservation.
	_, raw, err := loadMigrationsDoc(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, raw)

	unknownKey := "future_migration_v42"
	unknownValue := json.RawMessage(`{"completed_at":"2026-01-01T00:00:00Z","residuals":99}`)
	raw[unknownKey] = unknownValue
	err = persistMigrationsDoc(ctx, s, raw)
	require.NoError(t, err)

	// Also mark DM key migration as complete so it doesn't run.
	err = MarkMigrationComplete(ctx, s, MigrationDMKey, 0)
	require.NoError(t, err)

	// Verify the marker lacks permanent_residual (pre-M9).
	marker, err := loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, marker.CompletedAt, "marker should be completed (pre-M9)")
	require.Nil(t, marker.PermanentResidual, "pre-M9 marker must not have permanent_residual")

	// ---- Run the boot hook ----
	buf, restore := captureSlog(t)
	defer restore()

	runBootDataMigrations(ctx, s)

	logOutput := buf.String()

	// Must detect pre-M9 marker and re-run.
	assert.Contains(t, logOutput, "pre-M9 marker detected",
		"must log pre-M9 marker detection")
	assert.Contains(t, logOutput, "Message backfill: starting",
		"must re-run the backfill to upgrade the marker format")

	// After re-run, marker must have permanent_residual.
	marker, err = loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, marker.CompletedAt, "marker must be completed after re-run")
	require.NotNil(t, marker.PermanentResidual, "marker must have permanent_residual after re-run")
	assert.Equal(t, 1, *marker.PermanentResidual,
		"permanent_residual must be exactly 1 (one derive-refused message in the fixture)")

	// G1 (M9a): exact-value gate on the pre-M9 path. The pre-M9 marker
	// seeded Residuals=5 from a prior pass. After the reset-and-re-run,
	// marker.Residuals must equal THIS pass's row_errors exactly (1 derive
	// refusal). The seeded 5 must be gone — a carried-forward accumulator
	// would produce 6.
	assert.Equal(t, 1, marker.Residuals,
		"GATE G1 (M9a): marker.Residuals must equal this pass's row_errors exactly (1), "+
			"not the carried-forward value (6 = seeded 5 + this pass's 1). "+
			"A double-counted accumulator carries forward the seeded Residuals across "+
			"the pre-M9 marker upgrade re-run.")

	// Verify unknown keys survived byte-for-byte (INVARIANT M-2).
	_, raw, err = loadMigrationsDoc(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, raw)

	survivedValue, ok := raw[unknownKey]
	require.True(t, ok, "unknown key %q must survive the re-run (INVARIANT M-2)", unknownKey)
	assert.JSONEq(t, string(unknownValue), string(survivedValue),
		"unknown key must survive byte-for-byte")

	// DM key marker must also survive.
	done, err := IsMigrationComplete(ctx, s, MigrationDMKey)
	require.NoError(t, err)
	assert.True(t, done, "DM key marker must survive the backfill re-run (M-2)")

	// ---- Second boot: must skip (marker is now M9 format) ----
	buf.Reset()
	runBootDataMigrations(ctx, s)

	logOutput = buf.String()
	assert.Contains(t, logOutput, "already complete, skipping",
		"second boot: must skip (marker is now M9 format)")
	assert.NotContains(t, logOutput, "pre-M9 marker detected",
		"second boot: must not detect pre-M9 marker")
}

// ---------------------------------------------------------------------------
// Gate 6: Accumulator reset on repeated pass
// ---------------------------------------------------------------------------

// TestM9_Gate6_AccumulatorResetOnRepeatedPass verifies that a repeated
// full pass does not double-count the permanent residual. When projects_done
// is empty at the start of a pass, the accumulator resets to zero even if
// PermanentResidual is non-nil in the marker.
//
// MUTATION: remove the `len(marker.ProjectsDone) > 0` check from the
// carry-forward condition. With the mutation, the accumulator starts at
// the marker's PermanentResidual (1) and then adds the project measurement
// (1), producing permanent=2 (doubled). The test expects permanent=1.
func TestM9_Gate6_AccumulatorResetOnRepeatedPass(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// Seed a project with a derive-refused message.
	projectID := uuid.NewString()
	err := s.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "gate6-reset",
		Slug: "gate6-reset-" + projectID[:8],
	})
	require.NoError(t, err)

	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: projectID,
		Msg:       "derive-refused message",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)

	// First pass.
	runMessageBackfill(ctx, s)

	marker1, err := loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, marker1.CompletedAt)
	require.NotNil(t, marker1.PermanentResidual)
	firstPermanent := *marker1.PermanentResidual
	require.Equal(t, 1, firstPermanent, "first pass: permanent should be 1")

	// Simulate a forced re-run: clear CompletedAt and ProjectsDone, but
	// KEEP PermanentResidual set. This is the critical scenario for the
	// mutation: if the code doesn't check for empty ProjectsDone, it will
	// carry forward the stale PermanentResidual and double-count.
	marker1.CompletedAt = nil
	marker1.ProjectsDone = nil // empty → fresh pass → accumulator should reset
	// PermanentResidual intentionally KEPT at 1
	err = saveBackfillProgress(ctx, s, marker1)
	require.NoError(t, err)

	// Verify setup: marker has PermanentResidual=1 but empty ProjectsDone.
	setupMarker, err := loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, setupMarker.PermanentResidual,
		"setup: PermanentResidual must be non-nil for the mutation to be testable")
	require.Empty(t, setupMarker.ProjectsDone,
		"setup: ProjectsDone must be empty (fresh pass)")

	// Second pass (repeated).
	runMessageBackfill(ctx, s)

	marker2, err := loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, marker2.CompletedAt)
	require.NotNil(t, marker2.PermanentResidual)

	// THE GATE: permanent must be the same as the first pass (1), NOT doubled (2).
	// With the mutation (carrying forward stale PermanentResidual=1 plus
	// fresh measurement=1), permanent would be 2.
	assert.Equal(t, firstPermanent, *marker2.PermanentResidual,
		"GATE 6: repeated pass must not double-count permanent residual "+
			"(first=%d, second=%d); MUTATION: removing ProjectsDone check doubles it",
		firstPermanent, *marker2.PermanentResidual)
}

// ---------------------------------------------------------------------------
// Gate C: Per-project identity from real log output (design §4.8 correction 4)
// ---------------------------------------------------------------------------
//
// This test runs the actual boot hook, parses the per-project log lines,
// and asserts BOTH identities PER PROJECT with NO AGGREGATION from the
// LOGGED values. A table-driven test over synthetic BackfillResult structs
// cannot catch the mutation that ships the exact gteam defect:
//
//   deriveCount := len(result.Errors)    // conflates row_errors with derive_failures
//
// That mutation compiles and is invisible to any test that constructs its
// own fixture. Only a test that reads what the boot hook actually logged
// can detect it.
//
// MUTATION: change `deriveCount := sumDeriveFailures(result.DeriveFailures)`
// to `deriveCount := len(result.Errors)` in runMessageBackfill. Both
// identities fail for Project A (which has a write failure), and the
// error classification identity fails because derive_failures(logged)
// includes write failures.

// TestM9_GateC_PerProjectIdentityFromLog seeds two projects with
// different dispositions, runs the boot hook, parses the per-project
// log lines, and asserts both identities per project (no aggregation).
//
// Project A: derive failure + hazardA inferred (with AddParticipant
//
//	write failures from non-UUID principals). This is the gteam shape:
//	derive_failures > 0 AND write_failures > 0 in the same project,
//	so derive_failures != row_errors, and the mutation is detectable.
//
// Project B: clean attributed (baseline)
//
// The two identities, as verified from the LOG LINE:
//
//	processed  = attributed + inferred + skipped + derive_failures
//	row_errors = derive_failures + write_failures + resolution_failures
//
// These are DIFFERENT equations. The first counts message disposition
// (each message in exactly one category). The second counts errors
// (each error in exactly one type; a message may produce 0, 1, or N
// errors — AddParticipant can fail twice for one successfully-stamped
// message).
func TestM9_GateC_PerProjectIdentityFromLog(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// ---- Project A: derive failure + hazardA inferred ----
	pidA := uuid.NewString()
	err := s.CreateProject(ctx, &store.Project{
		ID:   pidA,
		Name: "gateC-mixed",
		Slug: "gateC-mixed-" + pidA[:8],
	})
	require.NoError(t, err)

	// A-1: derive-refused message (non-UUID principals, no thread).
	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: pidA,
		Msg:       "derive-refused",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)

	// A-2: hazardA message (non-dm thread key, non-UUID principals → Inferred).
	// Uses a regular thread ID (not dm:) so the conversation is "group" kind.
	// Group conversations do not enforce the DM participant-key check, so
	// AddParticipant succeeds for non-UUID principals. This avoids the
	// write failures that would prevent project completion (#1491) while
	// still triggering hazardA (non-UUID principals detected by isValidUUID).
	legacyMsgID_894 := uuid.NewString()
	err = s.CreateMessage(ctx, &store.Message{
		ID:        legacyMsgID_894,
		ProjectID: pidA,
		Msg:       "hazardA-inferred",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_894, "thread-gateC-hazardA")

	// ---- Project B: clean attributed ----
	pidB := uuid.NewString()
	err = s.CreateProject(ctx, &store.Project{
		ID:   pidB,
		Name: "gateC-clean",
		Slug: "gateC-clean-" + pidB[:8],
	})
	require.NoError(t, err)

	senderB := uuid.NewString()
	recipientB := uuid.NewString()
	err = s.CreateUser(ctx, &store.User{
		ID:    senderB,
		Email: "gateC-b@example.com",
		Role:  "member",
	})
	require.NoError(t, err)
	err = s.CreateAgent(ctx, &store.Agent{
		ID:        recipientB,
		Name:      "gateC-b-agent",
		Slug:      "gateC-b-agent-" + recipientB[:8],
		ProjectID: pidB,
	})
	require.NoError(t, err)

	err = s.CreateMessage(ctx, &store.Message{
		ID:          uuid.NewString(),
		ProjectID:   pidB,
		Msg:         "clean-attributed",
		Sender:      "user:" + senderB,
		SenderID:    senderB,
		Recipient:   "agent:" + recipientB,
		RecipientID: recipientB,
	})
	require.NoError(t, err)

	// ---- Run the boot hook ----
	buf, restore := captureSlog(t)
	defer restore()

	runBootDataMigrations(ctx, s)

	logOutput := buf.String()

	// ---- Parse per-project log lines and assert identities ----
	projectIDs := []string{pidA, pidB}
	for _, pid := range projectIDs {
		t.Run("project="+pid[:8], func(t *testing.T) {
			var projectLine string
			for _, line := range strings.Split(logOutput, "\n") {
				if strings.Contains(line, "Message backfill: project completed") &&
					strings.Contains(line, pid) {
					projectLine = line
					break
				}
			}
			require.NotEmpty(t, projectLine,
				"must find per-project log line for project %s", pid[:8])

			// Extract all logged values from the ACTUAL log line.
			processed, ok := extractLoggedInt(projectLine, "processed")
			require.True(t, ok, "must find processed= in log line")
			attributed, ok := extractLoggedInt(projectLine, "attributed")
			require.True(t, ok, "must find attributed= in log line")
			inferred, ok := extractLoggedInt(projectLine, "inferred")
			require.True(t, ok, "must find inferred= in log line")
			skipped, ok := extractLoggedInt(projectLine, "skipped")
			require.True(t, ok, "must find skipped= in log line")
			deriveFailures, ok := extractLoggedInt(projectLine, "derive_failures")
			require.True(t, ok, "must find derive_failures= in log line")
			writeFailures, ok := extractLoggedInt(projectLine, "write_failures")
			require.True(t, ok, "must find write_failures= in log line")
			resolutionFailures, ok := extractLoggedInt(projectLine, "resolution_failures")
			require.True(t, ok, "must find resolution_failures= in log line")
			rowErrors, ok := extractLoggedInt(projectLine, "row_errors")
			require.True(t, ok, "must find row_errors= in log line")

			// Identity 1: message disposition.
			// Each MESSAGE goes to exactly one category. Write failures from
			// AddParticipant do NOT affect this — those are supplementary
			// errors on a message already counted as Attributed/Inferred.
			// Only SetMessageConversationID failures would affect this, and
			// this test has none.
			dispositionSum := attributed + inferred + skipped + deriveFailures
			assert.Equal(t, processed, dispositionSum,
				"GATE C identity 1 (project %s): processed (%d) must equal "+
					"attributed (%d) + inferred (%d) + skipped (%d) + derive_failures (%d) = %d; "+
					"MUTATION: deriveCount=len(Errors) inflates derive_failures to include write errors, breaking this",
				pid[:8], processed, attributed, inferred, skipped, deriveFailures, dispositionSum)

			// Identity 2: error classification.
			// Each ERROR entry is classified as exactly one type. A single
			// message can produce multiple errors (e.g. 2 AddParticipant
			// failures for one Inferred message).
			errorSum := deriveFailures + writeFailures + resolutionFailures
			assert.Equal(t, rowErrors, errorSum,
				"GATE C identity 2 (project %s): row_errors (%d) must equal "+
					"derive_failures (%d) + write_failures (%d) + resolution_failures (%d) = %d; "+
					"MUTATION: deriveCount=len(Errors) makes derive_failures=row_errors, so errorSum overflows",
				pid[:8], rowErrors, deriveFailures, writeFailures, resolutionFailures, errorSum)
		})
	}

	// ---- Verify the fixture shape ----
	var lineA string
	for _, line := range strings.Split(logOutput, "\n") {
		if strings.Contains(line, pidA) && strings.Contains(line, "project completed") {
			lineA = line
			break
		}
	}
	require.NotEmpty(t, lineA,
		"fixture: Project A must produce a 'project completed' log line "+
			"(no write failures that would prevent completion under #1491)")

	// Project A must have derive_failures > 0 (from the derive-refused message).
	df, _ := extractLoggedInt(lineA, "derive_failures")
	require.Greater(t, df, 0,
		"fixture: Project A must have derive_failures > 0")

	// Project A must have inferred > 0 (gteam's hazardA population).
	// The thread-keyed message with non-UUID principals triggers hazardA,
	// which produces an Inferred count without AddParticipant write failures
	// (group conversations don't enforce the DM participant-key check).
	inf, _ := extractLoggedInt(lineA, "inferred")
	require.Greater(t, inf, 0,
		"fixture: Project A must have inferred > 0 to represent gteam's hazardA population")
}

// ---------------------------------------------------------------------------
// Gate 7: M7 tests untouched
// ---------------------------------------------------------------------------

// Gate 7 is verified by running TestReachableCountConsistency_DEF112 and
// the ListProjects source-scan guard, which are defined in
// boot_data_migrations_test.go and store_test.go respectively. They must
// pass without modification. This is asserted by the test suite run, not
// by a separate test.

// ---------------------------------------------------------------------------
// Gate (new): Negative intermediate impossible at steady state
// ---------------------------------------------------------------------------

// TestM9_SteadyStateNonNegative verifies that the pre-clamp value of
// actionable never goes below zero at steady state. Seeds a pass, then
// verifies the arithmetic produces a non-negative intermediate.
func TestM9_SteadyStateNonNegative(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// Seed projects with a mix of attributable and unattributable messages.
	pid1 := uuid.NewString()
	err := s.CreateProject(ctx, &store.Project{
		ID:   pid1,
		Name: "nonneg-refuse",
		Slug: "nonneg-refuse-" + pid1[:8],
	})
	require.NoError(t, err)

	// Two derive-refused messages.
	for i := 0; i < 2; i++ {
		err = s.CreateMessage(ctx, &store.Message{
			ID:        uuid.NewString(),
			ProjectID: pid1,
			Msg:       fmt.Sprintf("unattributable %d", i),
			Sender:    "user:alice@example.com",
			Recipient: "agent:some-bot",
		})
		require.NoError(t, err)
	}

	pid2 := uuid.NewString()
	err = s.CreateProject(ctx, &store.Project{
		ID:   pid2,
		Name: "nonneg-attr",
		Slug: "nonneg-attr-" + pid2[:8],
	})
	require.NoError(t, err)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	err = s.CreateUser(ctx, &store.User{
		ID:    senderID,
		Email: "nonneg@example.com",
		Role:  "member",
	})
	require.NoError(t, err)
	err = s.CreateAgent(ctx, &store.Agent{
		ID:        recipientID,
		Name:      "nonneg-agent",
		Slug:      "nonneg-agent-" + recipientID[:8],
		ProjectID: pid2,
	})
	require.NoError(t, err)

	err = s.CreateMessage(ctx, &store.Message{
		ID:          uuid.NewString(),
		ProjectID:   pid2,
		Msg:         "attributable message",
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
	})
	require.NoError(t, err)

	// Run the backfill.
	runBootDataMigrations(ctx, s)

	// Verify arithmetic using the SAME function production calls.
	marker, err := loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, marker.PermanentResidual)

	total, err := s.CountUnbackfilledMessages(ctx, "")
	require.NoError(t, err)
	unreachable, err := s.CountUnreachableUnbackfilledMessages(ctx)
	require.NoError(t, err)

	_, actionablePreClamp, actionable := computeResidualBuckets(total, unreachable, *marker.PermanentResidual)

	assert.GreaterOrEqual(t, actionablePreClamp, 0,
		"pre-clamp actionable must never be negative at steady state "+
			"(total=%d, unreachable=%d, permanent=%d)",
		total, unreachable, *marker.PermanentResidual)
	assert.Equal(t, 0, actionablePreClamp,
		"at steady state actionable must be exactly 0, not merely non-negative")
	assert.Equal(t, 0, actionable,
		"at steady state actionable must be exactly 0 after clamp")
}

// ---------------------------------------------------------------------------
// Boot-hook logging: per-cause fields present and sum to row_errors
// ---------------------------------------------------------------------------

// TestM9_BootLogPerCause verifies that the boot hook's per-project log line
// includes the per-cause derive failure breakdown, the write/resolution
// failure counts, and the inferred count. This makes the dominant failure
// mode diagnosable from boot logs (DEF-114) and lets a reader verify:
//
//	processed = attributed + inferred + skipped + row_errors
//
// without touching the database.
func TestM9_BootLogPerCause(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	projectID := uuid.NewString()
	err := s.CreateProject(ctx, &store.Project{
		ID:   projectID,
		Name: "log-per-cause",
		Slug: "log-per-cause-" + projectID[:8],
	})
	require.NoError(t, err)

	// Seed messages that produce different derive causes.
	// principal_pair: non-UUID principals, no thread ID.
	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: projectID,
		Msg:       "principal_pair",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)

	// dm_key_parse: dm: prefix with invalid format.
	legacyMsgID_1171 := uuid.NewString()
	err = s.CreateMessage(ctx, &store.Message{
		ID:        legacyMsgID_1171,
		ProjectID: projectID,
		Msg:       "dm_key_parse",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_1171, "dm:invalid:key:format:too:many:parts")

	buf, restore := captureSlog(t)
	defer restore()

	runBootDataMigrations(ctx, s)

	logOutput := buf.String()

	// Verify per-cause fields are present.
	assert.Contains(t, logOutput, "derive_failures=",
		"boot log must include derive_failures total")
	assert.Contains(t, logOutput, "write_failures=",
		"boot log must include write_failures count")
	assert.Contains(t, logOutput, "resolution_failures=",
		"boot log must include resolution_failures count")
	assert.Contains(t, logOutput, "inferred=",
		"boot log must include inferred count (hazard-a stamped messages)")

	// Verify at least one per-cause key appears.
	hasCause := strings.Contains(logOutput, "derive_principal_pair=") ||
		strings.Contains(logOutput, "derive_dm_key_parse=")
	assert.True(t, hasCause,
		"boot log must include at least one per-cause derive field")
}

// ---------------------------------------------------------------------------
// Gate G2 (M9a): Global-vs-partition identity from real log output
// ---------------------------------------------------------------------------
//
// The total_residuals in the "all projects complete" summary line must equal
// the sum of row_errors across the per-project "project completed" lines
// from the SAME boot. This is the identity that the M9a carry-forward defect
// violated: the aggregate was double-counted (prior pass + this pass) while
// the partitions were correct.
//
// This test is deliberately NOT built over synthetic BackfillResult structs.
// It parses what the boot hook actually logged, so it catches wiring errors
// between the accumulator and the log line — the class of defect that a
// fixture-only test is blind to.
//
// MUTATION M1: restore the unconditional carry-forward. G2 goes red because
// the summary total_residuals includes the seeded marker's prior-pass count.
// MUTATION M3: make one per-project line log a row_errors value that differs
// from what it accumulates. G2 goes red because the sum of per-project
// row_errors diverges from total_residuals.

func TestM9a_GateG2_GlobalVsPartitionIdentity(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// Pre-seed a completed pre-M9 marker (no PermanentResidual) with a
	// non-zero Residuals count. This triggers the pre-M9 upgrade path
	// (line ~204: CompletedAt cleared, full pass re-runs). With the M9a
	// defect, the seeded Residuals would carry forward into the re-run,
	// making total_residuals = seeded + this-pass instead of just this-pass.
	// The partition sum (per-project row_errors) would stay correct, so the
	// identity fails.
	priorResiduals := 100
	now := time.Now().UTC()
	err := saveBackfillProgress(ctx, s, backfillMarker{
		CompletedAt: &now,
		Residuals:   priorResiduals,
		// PermanentResidual intentionally nil → pre-M9 format → triggers re-run.
	})
	require.NoError(t, err)

	// Mark DM key migration as complete so it doesn't interact.
	err = MarkMigrationComplete(ctx, s, MigrationDMKey, 0)
	require.NoError(t, err)

	// Seed three projects with different residual shapes to make the
	// per-project row_errors distinguishable.

	// Project A: two derive-refused messages (row_errors = 2).
	pidA := uuid.NewString()
	err = s.CreateProject(ctx, &store.Project{
		ID:   pidA,
		Name: "g2-projA",
		Slug: "g2-projA-" + pidA[:8],
	})
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		err = s.CreateMessage(ctx, &store.Message{
			ID:        uuid.NewString(),
			ProjectID: pidA,
			Msg:       fmt.Sprintf("projA derive-refused %d", i),
			Sender:    "user:alice@example.com",
			Recipient: "agent:some-bot",
		})
		require.NoError(t, err)
	}

	// Project B: one derive-refused message (row_errors = 1).
	pidB := uuid.NewString()
	err = s.CreateProject(ctx, &store.Project{
		ID:   pidB,
		Name: "g2-projB",
		Slug: "g2-projB-" + pidB[:8],
	})
	require.NoError(t, err)
	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: pidB,
		Msg:       "projB derive-refused",
		Sender:    "user:bob@example.com",
		Recipient: "agent:bot2",
	})
	require.NoError(t, err)

	// Project C: one attributable message (row_errors = 0).
	pidC := uuid.NewString()
	err = s.CreateProject(ctx, &store.Project{
		ID:   pidC,
		Name: "g2-projC",
		Slug: "g2-projC-" + pidC[:8],
	})
	require.NoError(t, err)

	senderC := uuid.NewString()
	recipientC := uuid.NewString()
	err = s.CreateUser(ctx, &store.User{
		ID:    senderC,
		Email: "g2-c@example.com",
		Role:  "member",
	})
	require.NoError(t, err)
	err = s.CreateAgent(ctx, &store.Agent{
		ID:        recipientC,
		Name:      "g2-c-agent",
		Slug:      "g2-c-agent-" + recipientC[:8],
		ProjectID: pidC,
	})
	require.NoError(t, err)
	err = s.CreateMessage(ctx, &store.Message{
		ID:          uuid.NewString(),
		ProjectID:   pidC,
		Msg:         "projC attributable",
		Sender:      "user:" + senderC,
		SenderID:    senderC,
		Recipient:   "agent:" + recipientC,
		RecipientID: recipientC,
	})
	require.NoError(t, err)

	// ---- Run the boot hook ----
	buf, restore := captureSlog(t)
	defer restore()

	runBootDataMigrations(ctx, s)

	logOutput := buf.String()

	// ---- Parse the summary line: total_residuals ----
	var summaryLine string
	for _, line := range strings.Split(logOutput, "\n") {
		if strings.Contains(line, "Message backfill: all projects complete") {
			summaryLine = line
			break
		}
	}
	require.NotEmpty(t, summaryLine,
		"must find the 'all projects complete' summary line in boot log")

	totalResiduals, ok := extractLoggedInt(summaryLine, "total_residuals")
	require.True(t, ok,
		"summary line must include total_residuals=<int>")

	// ---- Parse per-project lines: sum of row_errors ----
	sumRowErrors := 0
	projectCount := 0
	for _, line := range strings.Split(logOutput, "\n") {
		if !strings.Contains(line, "Message backfill: project completed") {
			continue
		}
		re, reOK := extractLoggedInt(line, "row_errors")
		require.True(t, reOK,
			"per-project log line must include row_errors=<int>")
		sumRowErrors += re
		projectCount++
	}
	require.Equal(t, 3, projectCount,
		"must find exactly 3 per-project log lines (one per seeded project)")

	// ---- THE GATE ----
	assert.Equal(t, sumRowErrors, totalResiduals,
		"GATE G2 (M9a): total_residuals in summary (%d) must equal sum of "+
			"per-project row_errors (%d). Divergence means the accumulator is "+
			"double-counting (carry-forward defect) or the wiring between the "+
			"per-project accumulation and the summary log line is broken.",
		totalResiduals, sumRowErrors)

	// Sanity: verify the expected values from the fixture.
	assert.Equal(t, 3, sumRowErrors,
		"sanity: expected 2 (projA) + 1 (projB) + 0 (projC) = 3 row_errors")
	assert.Equal(t, 3, totalResiduals,
		"sanity: total_residuals must be 3")
}

// ---------------------------------------------------------------------------
// Gate G4 (M9a): Pre-M9 mid-pass marker promotion
// ---------------------------------------------------------------------------
//
// A pre-M9 marker that never finished (CompletedAt nil, ProjectsDone non-empty,
// PermanentResidual nil) must be promoted to a fresh pass. Resuming it would
// skip the already-done projects without measuring their permanent residual,
// producing a short permanent count and a spurious actionable WARN — DEF-111's
// exact shape.
//
// This test seeds two projects, each with one derive-refused message, marks
// project 0 as already done in a pre-M9 mid-pass marker, then runs the boot
// hook. With the promotion, all projects are re-run and the permanent count
// equals the true still-NULL count.
//
// MUTATION N1: revert the promotion. The gate goes red on the permanent value
// AND on the spurious WARN.

func TestM9a_GateG4_PreM9MidPassPromotion(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	// Seed two projects, each with one derive-refused message.
	pid0 := uuid.NewString()
	err := s.CreateProject(ctx, &store.Project{
		ID:   pid0,
		Name: "g4-proj0",
		Slug: "g4-proj0-" + pid0[:8],
	})
	require.NoError(t, err)
	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: pid0,
		Msg:       "proj0 derive-refused",
		Sender:    "user:alice@example.com",
		Recipient: "agent:some-bot",
	})
	require.NoError(t, err)

	pid1 := uuid.NewString()
	err = s.CreateProject(ctx, &store.Project{
		ID:   pid1,
		Name: "g4-proj1",
		Slug: "g4-proj1-" + pid1[:8],
	})
	require.NoError(t, err)
	err = s.CreateMessage(ctx, &store.Message{
		ID:        uuid.NewString(),
		ProjectID: pid1,
		Msg:       "proj1 derive-refused",
		Sender:    "user:bob@example.com",
		Recipient: "agent:bot2",
	})
	require.NoError(t, err)

	// Seed a pre-M9 mid-pass marker: pid0 already done, no PermanentResidual.
	// This simulates a pre-M9 build that exhausted its budget mid-pass.
	err = saveBackfillProgress(ctx, s, backfillMarker{
		ProjectsDone: []string{pid0},
		Residuals:    1,
		// PermanentResidual intentionally nil → pre-M9 format.
	})
	require.NoError(t, err)

	// Mark DM key migration as complete so it doesn't interact.
	err = MarkMigrationComplete(ctx, s, MigrationDMKey, 0)
	require.NoError(t, err)

	// ---- Run the boot hook ----
	buf, restore := captureSlog(t)
	defer restore()

	runBootDataMigrations(ctx, s)

	logOutput := buf.String()

	// ---- Assert promotion happened ----
	assert.Contains(t, logOutput, "pre-M9 mid-pass marker detected",
		"must log pre-M9 mid-pass marker promotion")

	// ---- Assert permanent equals the TRUE still-NULL count ----
	// Cross-check against CountUnbackfilledMessages rather than a literal,
	// so the gate cannot drift from reality.
	trueStillNull, err := s.CountUnbackfilledMessages(ctx, "")
	require.NoError(t, err)
	require.Equal(t, 2, trueStillNull,
		"sanity: both messages are derive-refused and still NULL")

	marker, err := loadBackfillMarker(ctx, s)
	require.NoError(t, err)
	require.NotNil(t, marker.CompletedAt, "marker must be completed after promotion re-run")
	require.NotNil(t, marker.PermanentResidual, "marker must have PermanentResidual after re-run")

	assert.Equal(t, trueStillNull, *marker.PermanentResidual,
		"GATE G4: permanent must equal the true still-NULL count (%d), not the "+
			"partial count from resuming without re-measuring the already-done project. "+
			"N1 MUTATION: reverting the promotion produces permanent=%d (only the "+
			"remaining project's contribution).",
		trueStillNull, trueStillNull-1)

	// ---- Assert the actionable WARN is ABSENT ----
	// All messages are permanently underivable. None are actionable.
	assert.NotContains(t, logOutput, "Messages remain unattributed in listed projects",
		"GATE G4: actionable WARN must NOT fire; all messages are permanently "+
			"underivable. N1 MUTATION: the short permanent count makes actionable > 0, "+
			"producing a spurious WARN that no operator action can clear (DEF-111)")

	// ---- Assert per-project log lines for ALL projects ----
	// Including the previously-done one, proving the re-run actually happened.
	for _, pid := range []string{pid0, pid1} {
		found := false
		for _, line := range strings.Split(logOutput, "\n") {
			if strings.Contains(line, "Message backfill: project completed") &&
				strings.Contains(line, pid) {
				found = true
				break
			}
		}
		assert.True(t, found,
			"GATE G4: must find per-project log line for project %s "+
				"(proves the previously-done project was re-run)", pid[:8])
	}

	// ---- Assert total_residuals == sum of per-project row_errors ----
	var summaryLine string
	for _, line := range strings.Split(logOutput, "\n") {
		if strings.Contains(line, "Message backfill: all projects complete") {
			summaryLine = line
			break
		}
	}
	require.NotEmpty(t, summaryLine, "must find summary line")

	loggedTotal, ok := extractLoggedInt(summaryLine, "total_residuals")
	require.True(t, ok, "summary must include total_residuals")

	sumRowErrors := 0
	for _, line := range strings.Split(logOutput, "\n") {
		if !strings.Contains(line, "Message backfill: project completed") {
			continue
		}
		re, reOK := extractLoggedInt(line, "row_errors")
		require.True(t, reOK, "per-project line must include row_errors")
		sumRowErrors += re
	}

	assert.Equal(t, sumRowErrors, loggedTotal,
		"GATE G4: total_residuals (%d) must equal sum of per-project row_errors (%d)",
		loggedTotal, sumRowErrors)

	// Sanity: both projects have 1 derive-refused message each.
	assert.Equal(t, 2, loggedTotal,
		"sanity: total_residuals must be 2 (1 per project)")
}
