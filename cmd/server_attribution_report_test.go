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
	"bytes"
	"context"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedAttributedMessage creates a message WITH a conversation_id already set,
// simulating a post-dual-write message.
func seedAttributedMessage(t *testing.T, ctx context.Context, s store.Store, projectID string) string {
	t.Helper()
	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	msgID := uuid.NewString()
	convID := uuid.NewString()
	err := s.CreateMessage(ctx, &store.Message{
		ID:             msgID,
		ProjectID:      projectID,
		Sender:         "user:" + senderID,
		SenderID:       senderID,
		Recipient:      "agent:" + recipientID,
		RecipientID:    recipientID,
		Msg:            "attributed message",
		Type:           "instruction",
		ConversationID: convID,
		CreatedAt:      time.Now(),
	})
	require.NoError(t, err)
	return msgID
}

// seedFederatedMessage creates a message whose sender_id is a federated
// identity string (not a UUID), simulating a federated OIDC principal.
func seedFederatedMessage(t *testing.T, ctx context.Context, s store.Store, projectID string) string {
	t.Helper()
	recipientID := uuid.NewString()
	msgID := uuid.NewString()
	federatedID := "https://accounts.google.com:subject123"
	err := s.CreateMessage(ctx, &store.Message{
		ID:          msgID,
		ProjectID:   projectID,
		Sender:      "user:" + federatedID,
		SenderID:    federatedID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "federated message",
		Type:        "instruction",
		CreatedAt:   time.Now(),
	})
	require.NoError(t, err)
	return msgID
}

// seedSlugMessage creates a message whose recipient_id is a non-UUID slug.
func seedSlugMessage(t *testing.T, ctx context.Context, s store.Store, projectID string) string {
	t.Helper()
	senderID := uuid.NewString()
	msgID := uuid.NewString()
	err := s.CreateMessage(ctx, &store.Message{
		ID:          msgID,
		ProjectID:   projectID,
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:my-agent-slug",
		RecipientID: "my-agent-slug",
		Msg:         "slug message",
		Type:        "instruction",
		CreatedAt:   time.Now(),
	})
	require.NoError(t, err)
	return msgID
}

// seedBroadcastMessage creates a broadcasted message without a conversation_id.
func seedBroadcastMessage(t *testing.T, ctx context.Context, s store.Store, projectID string) string {
	t.Helper()
	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	msgID := uuid.NewString()
	err := s.CreateMessage(ctx, &store.Message{
		ID:          msgID,
		ProjectID:   projectID,
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "broadcast message",
		Type:        "instruction",
		Broadcasted: true,
		CreatedAt:   time.Now(),
	})
	require.NoError(t, err)
	return msgID
}

// --------------------------------------------------------------------------
// AC-G-1: mutation guard — the report must be read-only
// --------------------------------------------------------------------------

// TestAttributionReport_MutationGuard verifies that running the attribution
// report does not modify any database rows. It seeds a known set of messages,
// captures their state, runs the report, and asserts the state is identical.
func TestAttributionReport_MutationGuard(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	now := time.Now()

	// Seed a mix of message types.
	var allMsgIDs []string

	// 1. Unattributed with UUID principals (backfillable).
	for i := 0; i < 3; i++ {
		id := seedDMMessage(t, ctx, s, projectID, senderID, recipientID, now.Add(time.Duration(i)*time.Second))
		allMsgIDs = append(allMsgIDs, id)
	}

	// 2. Attributed message.
	id := seedAttributedMessage(t, ctx, s, projectID)
	allMsgIDs = append(allMsgIDs, id)

	// 3. Federated (non-UUID) message.
	id = seedFederatedMessage(t, ctx, s, projectID)
	allMsgIDs = append(allMsgIDs, id)

	// Snapshot: capture the state of every message before the report.
	preMessages, err := s.GetMessagesByIDs(ctx, allMsgIDs)
	require.NoError(t, err)
	require.Len(t, preMessages, len(allMsgIDs))

	// Run the report.
	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)
	require.NotNil(t, report)

	// Post-check: every message must be identical to its pre-run state.
	postMessages, err := s.GetMessagesByIDs(ctx, allMsgIDs)
	require.NoError(t, err)
	require.Len(t, postMessages, len(allMsgIDs))

	for _, msgID := range allMsgIDs {
		pre := preMessages[msgID]
		post := postMessages[msgID]
		require.NotNil(t, pre, "pre-message %s not found", msgID)
		require.NotNil(t, post, "post-message %s not found", msgID)

		// Compare the fields that matter for mutation detection.
		assert.Equal(t, pre.ConversationID, post.ConversationID, "conversation_id mutated on message %s", msgID)
		assert.Equal(t, pre.SenderID, post.SenderID, "sender_id mutated on message %s", msgID)
		assert.Equal(t, pre.RecipientID, post.RecipientID, "recipient_id mutated on message %s", msgID)
		assert.Equal(t, pre.Read, post.Read, "read flag mutated on message %s", msgID)
		assert.Equal(t, pre.Msg, post.Msg, "message content mutated on message %s", msgID)
	}

	// Also verify the unbackfilled count didn't change.
	preCount, err := s.CountUnbackfilledMessages(ctx, projectID)
	require.NoError(t, err)
	// We seeded 3 backfillable + 1 federated = 4 unattributed.
	assert.Equal(t, 4, preCount, "unbackfilled count should be unchanged")
}

// --------------------------------------------------------------------------
// AC-G-2: non-UUID principal is distinct from unresolvable, and flip-blocking
// --------------------------------------------------------------------------

// TestAttributionReport_BucketClassification verifies that the four
// unattributed buckets are correctly populated and distinct.
func TestAttributionReport_BucketClassification(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	now := time.Now()

	// 1. Attributed message.
	seedAttributedMessage(t, ctx, s, projectID)

	// 2. Backfillable: unattributed, both principals are UUIDs.
	seedDMMessage(t, ctx, s, projectID, senderID, recipientID, now)
	seedDMMessage(t, ctx, s, projectID, senderID, recipientID, now.Add(time.Second))

	// 3. Non-UUID principal: federated identity.
	seedFederatedMessage(t, ctx, s, projectID)

	// 4. Non-UUID principal: slug.
	seedSlugMessage(t, ctx, s, projectID)

	// 5. Broadcast: unattributed, Broadcasted=true.
	seedBroadcastMessage(t, ctx, s, projectID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, 6, report.Total, "total messages")
	assert.Equal(t, 1, report.Attributed, "attributed messages")
	assert.Equal(t, 2, report.Backfillable, "backfillable messages")
	assert.Equal(t, 1, report.BroadcastNotBackfillable, "broadcast messages")
	assert.Equal(t, 2, report.NonUUIDPrincipal, "non-UUID principal messages")
	assert.Equal(t, 0, report.Unresolvable, "unresolvable messages")

	// Verify the buckets are distinct and sum correctly.
	unattributed := report.Backfillable + report.BroadcastNotBackfillable +
		report.NonUUIDPrincipal + report.SurfaceConflict + report.Unresolvable
	assert.Equal(t, report.Total-report.Attributed, unattributed,
		"unattributed buckets must sum to total minus attributed")
}

// TestAttributionReport_FlipBlockingOutput verifies that non-zero non-UUID
// principal or unresolvable counts produce flip-blocking output and enumerate
// the offending principal IDs.
func TestAttributionReport_FlipBlockingOutput(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	// Seed a federated message to trigger non-UUID principal count.
	seedFederatedMessage(t, ctx, s, projectID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)
	require.Equal(t, 1, report.NonUUIDPrincipal)

	// Verify examples capture the offending principal IDs.
	require.Len(t, report.NonUUIDExamples, 1)
	assert.Equal(t, "https://accounts.google.com:subject123", report.NonUUIDExamples[0].SenderID,
		"non-UUID example must capture the federated principal ID")

	// Render the output and check for flip-blocking language.
	var buf bytes.Buffer
	printAttributionReport(&buf, report, projectID)
	output := buf.String()

	assert.Contains(t, output, "BLOCKS FLIP", "output must declare flip-blocking status")
	assert.Contains(t, output, "FLIP BLOCKED", "output must contain flip blocked warning")
	assert.Contains(t, output, "non-UUID principal", "output must name the blocking bucket")
	assert.Contains(t, output, "MUST NOT be enabled", "output must state the switch must not be enabled")

	// The offending principal IDs must appear in the output.
	assert.Contains(t, output, "https://accounts.google.com:subject123",
		"output must print the offending non-UUID principal ID")
	assert.Contains(t, output, "Non-UUID principal IDs",
		"output must have a section header for non-UUID principal IDs")
}

// TestAttributionReport_NoFlipBlockWhenClean verifies that when all messages
// are either attributed or backfillable, no flip-blocking output is produced.
func TestAttributionReport_NoFlipBlockWhenClean(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()

	seedAttributedMessage(t, ctx, s, projectID)
	seedDMMessage(t, ctx, s, projectID, senderID, recipientID, time.Now())

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	var buf bytes.Buffer
	printAttributionReport(&buf, report, projectID)
	output := buf.String()

	assert.NotContains(t, output, "BLOCKS FLIP", "clean report must not mention flip blocking")
	assert.NotContains(t, output, "FLIP BLOCKED", "clean report must not mention flip blocked")
}

// TestAttributionReport_EmptyDatabase verifies the report handles an empty
// database gracefully.
func TestAttributionReport_EmptyDatabase(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, 0, report.Total)
	assert.Equal(t, 0, report.Attributed)
	assert.Equal(t, 0, report.Backfillable)
	assert.Equal(t, 0, report.NonUUIDPrincipal)
	assert.Equal(t, 0, report.Unresolvable)
}

// --------------------------------------------------------------------------
// AC-G-3: no DivergenceMetrics dependency — enforced by test
// --------------------------------------------------------------------------

// TestAttributionReport_NoDivergenceMetricsDependency statically verifies
// that the attribution report source file does not import the
// messaging.DivergenceMetrics symbol or the divergence.go file's types.
// This is enforced by parsing the Go source, not by review.
func TestAttributionReport_NoDivergenceMetricsDependency(t *testing.T) {
	// Parse the attribution report source file.
	fset := token.NewFileSet()
	srcPath := filepath.Join(".", "server_attribution_report.go")

	// Read the source to also check for string references.
	src, err := os.ReadFile(srcPath)
	require.NoError(t, err, "failed to read attribution report source")

	f, err := parser.ParseFile(fset, srcPath, src, parser.ImportsOnly)
	require.NoError(t, err, "failed to parse attribution report source")

	// Check that no import path contains "divergence".
	for _, imp := range f.Imports {
		importPath := imp.Path.Value
		if strings.Contains(importPath, "divergence") {
			t.Fatalf("attribution report must not import a divergence package, found import: %s", importPath)
		}
	}

	// Check that the source text does not reference DivergenceMetrics.
	srcStr := string(src)
	if strings.Contains(srcStr, "DivergenceMetrics") {
		t.Fatal("attribution report source must not reference DivergenceMetrics")
	}
	if strings.Contains(srcStr, "DivergenceCounter") {
		t.Fatal("attribution report source must not reference DivergenceCounter")
	}
}

// --------------------------------------------------------------------------
// Unresolvable bucket test
// --------------------------------------------------------------------------

// TestAttributionReport_UnresolvableMessages verifies that messages with valid
// UUID principals but failing key derivation land in the unresolvable bucket.
func TestAttributionReport_UnresolvableMessages(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	msgID := uuid.NewString()

	// Create a message with a malformed dm: thread_id that has valid UUIDs
	// as sender/recipient but will fail DeriveConversationKey because the
	// dm: prefix triggers parse validation which will fail on the malformed key.
	err := s.CreateMessage(ctx, &store.Message{
		ID:          msgID,
		ProjectID:   projectID,
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "unresolvable message",
		Type:        "instruction",
		CreatedAt:   time.Now(),
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, msgID, "dm:broken:key")

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, 1, report.Total, "total")
	assert.Equal(t, 0, report.Attributed, "attributed")
	assert.Equal(t, 0, report.Backfillable, "backfillable")
	assert.Equal(t, 0, report.NonUUIDPrincipal, "non-UUID principal")
	assert.Equal(t, 1, report.Unresolvable, "unresolvable")

	// Verify examples contain IDs and error but no message content.
	require.Len(t, report.UnresolvableExamples, 1)
	assert.Equal(t, msgID, report.UnresolvableExamples[0].MessageID)
	assert.Equal(t, senderID, report.UnresolvableExamples[0].SenderID)
	assert.Equal(t, recipientID, report.UnresolvableExamples[0].RecipientID)
	assert.NotEmpty(t, report.UnresolvableExamples[0].DeriveError)
	// Content must not leak.
	assert.NotContains(t, report.UnresolvableExamples[0].DeriveError, "unresolvable message")
}

// --------------------------------------------------------------------------
// Production key derivation reuse test
// --------------------------------------------------------------------------

// TestAttributionReport_UsesProductionDerivation verifies that the report
// uses the same key derivation as production (messaging.DeriveConversationKey),
// not a reimplementation.
func TestAttributionReport_UsesProductionDerivation(t *testing.T) {
	// This is a structural test: parse the source and verify it calls
	// messaging.DeriveConversationKey.
	src, err := os.ReadFile(filepath.Join(".", "server_attribution_report.go"))
	require.NoError(t, err)

	srcStr := string(src)
	assert.Contains(t, srcStr, "messaging.DeriveConversationKey",
		"attribution report must use the production DeriveConversationKey function")
}

// --------------------------------------------------------------------------
// Broadcast bucket tests
// --------------------------------------------------------------------------

// TestAttributionReport_BroadcastFlipBlocking verifies that broadcasts with
// no conversation_id are reported as flip-blocking.
func TestAttributionReport_BroadcastFlipBlocking(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	seedBroadcastMessage(t, ctx, s, projectID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, 1, report.Total)
	assert.Equal(t, 0, report.Attributed)
	assert.Equal(t, 0, report.Backfillable)
	assert.Equal(t, 1, report.BroadcastNotBackfillable)
	assert.Equal(t, 0, report.NonUUIDPrincipal)
	assert.Equal(t, 0, report.Unresolvable)

	var buf bytes.Buffer
	printAttributionReport(&buf, report, projectID)
	output := buf.String()

	assert.Contains(t, output, "BLOCKS FLIP", "broadcast must be flip-blocking")
	assert.Contains(t, output, "FLIP BLOCKED", "broadcast must trigger flip blocked warning")
	assert.Contains(t, output, "broadcast", "output must name the broadcast bucket")
	assert.Contains(t, output, "backfill skips broadcasts", "output must explain why broadcasts block")
}

// TestAttributionReport_BroadcastNotInBackfillable verifies that a broadcast
// message does not land in the backfillable bucket, even when its principals
// are valid UUIDs.
func TestAttributionReport_BroadcastNotInBackfillable(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()

	// Seed one backfillable and one broadcast (same UUIDs, only
	// Broadcasted flag differs).
	seedDMMessage(t, ctx, s, projectID, senderID, recipientID, time.Now())
	seedBroadcastMessage(t, ctx, s, projectID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, 1, report.Backfillable, "non-broadcast should be backfillable")
	assert.Equal(t, 1, report.BroadcastNotBackfillable, "broadcast should be in its own bucket")
	assert.Equal(t, 0, report.Unresolvable, "neither should be unresolvable")
}

// --------------------------------------------------------------------------
// Reconciliation test
// --------------------------------------------------------------------------

// TestAttributionReport_ReconciliationMatch verifies that when all projects
// are scanned, the report's unattributed total matches the global
// CountUnbackfilledMessages.
func TestAttributionReport_ReconciliationMatch(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()

	seedAttributedMessage(t, ctx, s, projectID)
	seedDMMessage(t, ctx, s, projectID, senderID, recipientID, time.Now())
	seedFederatedMessage(t, ctx, s, projectID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	reportUnattributed := report.Backfillable + report.BroadcastNotBackfillable +
		report.NonUUIDPrincipal + report.SurfaceConflict + report.Unresolvable

	globalCount, err := s.CountUnbackfilledMessages(ctx, "")
	require.NoError(t, err)

	assert.Equal(t, globalCount, reportUnattributed,
		"report unattributed total must match global CountUnbackfilledMessages")
}

// --------------------------------------------------------------------------
// Multi-project aggregation test
// --------------------------------------------------------------------------

// TestAttributionReport_MultiProject verifies that results are correctly
// aggregated across multiple projects.
func TestAttributionReport_MultiProject(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)

	projectA := seedBackfillProject(t, ctx, s)
	projectB := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	now := time.Now()

	// Project A: 1 attributed, 1 backfillable.
	seedAttributedMessage(t, ctx, s, projectA)
	seedDMMessage(t, ctx, s, projectA, senderID, recipientID, now)

	// Project B: 1 federated, 1 broadcast.
	seedFederatedMessage(t, ctx, s, projectB)
	seedBroadcastMessage(t, ctx, s, projectB)

	// Run for each project separately.
	reportA, err := runAttributionReportForProject(ctx, s, projectA)
	require.NoError(t, err)
	reportB, err := runAttributionReportForProject(ctx, s, projectB)
	require.NoError(t, err)

	// Merge.
	total := &AttributionReport{}
	mergeAttributionReport(total, reportA)
	mergeAttributionReport(total, reportB)

	assert.Equal(t, 4, total.Total)
	assert.Equal(t, 1, total.Attributed)
	assert.Equal(t, 1, total.Backfillable)
	assert.Equal(t, 1, total.BroadcastNotBackfillable)
	assert.Equal(t, 1, total.NonUUIDPrincipal)
	assert.Equal(t, 0, total.Unresolvable)
}

// --------------------------------------------------------------------------
// AC-1496: Read-only store opening (no AutoMigrate)
// --------------------------------------------------------------------------

// TestAttributionReport_ReadOnlyStoreOpening verifies that the attribution
// report can open a database without running schema migrations.
func TestAttributionReport_ReadOnlyStoreOpening(t *testing.T) {
	ctx := context.Background()

	// Create a temporary SQLite database with a known schema.
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	// Open the database normally (with AutoMigrate) and seed data.
	client, err := entc.OpenSQLite("file:"+dbPath+"?cache=shared", entc.PoolConfig{})
	require.NoError(t, err)
	require.NoError(t, entc.AutoMigrate(ctx, client))
	seedStore := entadapter.NewCompositeStore(client)

	projectID := seedBackfillProject(t, ctx, seedStore)
	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	seedDMMessage(t, ctx, seedStore, projectID, senderID, recipientID, time.Now())

	// Close the seeded store.
	require.NoError(t, seedStore.Close())

	// Now open the database in read-only mode by calling openBackfillStore
	// with readOnly=true. This simulates what the attribution-report command does.
	// Set backfillDB to point to our test database.
	savedDB := backfillDB
	backfillDB = dbPath
	t.Cleanup(func() { backfillDB = savedDB })

	// Call openBackfillStore with readOnly=true.
	readOnlyStore, err := openBackfillStore(ctx, true)
	require.NoError(t, err, "opening database in read-only mode should succeed")
	require.NotNil(t, readOnlyStore)
	defer func() { _ = readOnlyStore.Close() }()

	// Verify the store works for reads.
	messages, err := readOnlyStore.ListMessages(ctx, store.MessageFilter{
		ProjectID: projectID,
	}, store.ListOptions{Limit: 100})
	require.NoError(t, err)
	assert.Len(t, messages.Items, 1, "should be able to read messages")

	// Verify the project exists.
	project, err := readOnlyStore.GetProject(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, projectID, project.ID)
}

// TestAttributionReport_OpenBackfillStoreDefaultRunsMigrations verifies that
// openBackfillStore without the readOnly parameter (the backfill command's
// path) still runs AutoMigrate as before.
func TestAttributionReport_OpenBackfillStoreDefaultRunsMigrations(t *testing.T) {
	ctx := context.Background()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "test.db")

	// Open with default behavior (should run migrations).
	savedDB := backfillDB
	backfillDB = dbPath
	t.Cleanup(func() { backfillDB = savedDB })

	s, err := openBackfillStore(ctx) // no readOnly parameter
	require.NoError(t, err, "opening database with default behavior should succeed")
	require.NotNil(t, s)
	defer func() { _ = s.Close() }()

	// Verify the store is usable (schema was created by AutoMigrate).
	projectID := seedBackfillProject(t, ctx, s)
	project, err := s.GetProject(ctx, projectID)
	require.NoError(t, err)
	assert.Equal(t, projectID, project.ID)
}

// --------------------------------------------------------------------------
// G1-c: Behavioral production derivation test
// --------------------------------------------------------------------------

// TestAttributionReport_DerivationBehavioral verifies that the report's
// classification tracks the success and failure of the production
// messaging.DeriveConversationKey function. This is a behavioural guard:
// inputs known to fail derivation must land in unresolvable, and inputs
// known to succeed must land in backfillable.
func TestAttributionReport_DerivationBehavioral(t *testing.T) {
	// First, confirm our test inputs against production DeriveConversationKey
	// to establish the ground truth.
	validSender := uuid.NewString()
	validRecipient := uuid.NewString()

	// Table of inputs and expected derivation outcomes.
	cases := []struct {
		name        string
		threadID    string
		senderKind  string
		senderID    string
		recipKind   string
		recipID     string
		wantSuccess bool
	}{
		{
			name:        "valid DM — no thread",
			senderKind:  "user",
			senderID:    validSender,
			recipKind:   "agent",
			recipID:     validRecipient,
			wantSuccess: true,
		},
		{
			name:        "malformed dm: prefix",
			threadID:    "dm:broken:key",
			senderKind:  "user",
			senderID:    validSender,
			recipKind:   "agent",
			recipID:     validRecipient,
			wantSuccess: false,
		},
		{
			name:        "dm: key with non-canonical UUID",
			threadID:    "dm:user:" + strings.ToUpper(validSender) + ":agent:" + validRecipient,
			senderKind:  "user",
			senderID:    validSender,
			recipKind:   "agent",
			recipID:     validRecipient,
			wantSuccess: false,
		},
		{
			name:        "unknown kind in dm: key",
			threadID:    "dm:bot:" + validSender + ":user:" + validRecipient,
			senderKind:  "user",
			senderID:    validSender,
			recipKind:   "agent",
			recipID:     validRecipient,
			wantSuccess: false,
		},
	}

	// Verify our ground truth: confirm each case behaves as expected
	// against the production DeriveConversationKey.
	for _, tc := range cases {
		_, _, _, err := messaging.DeriveConversationKey(messaging.KeyInputs{
			ThreadID:      tc.threadID,
			ProjectID:     uuid.NewString(),
			SenderKind:    tc.senderKind,
			SenderID:      tc.senderID,
			RecipientKind: tc.recipKind,
			RecipientID:   tc.recipID,
		})
		if tc.wantSuccess {
			require.NoError(t, err, "ground truth: %s should succeed", tc.name)
		} else {
			require.Error(t, err, "ground truth: %s should fail", tc.name)
		}
	}

	// Now run each case through the report's classifier and verify the
	// bucket assignment matches.
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	for _, tc := range cases {
		msgID := uuid.NewString()
		err := s.CreateMessage(ctx, &store.Message{
			ID:          msgID,
			ProjectID:   projectID,
			Sender:      tc.senderKind + ":" + tc.senderID,
			SenderID:    tc.senderID,
			Recipient:   tc.recipKind + ":" + tc.recipID,
			RecipientID: tc.recipID,
			Msg:         "test",
			Type:        "instruction",
			CreatedAt:   time.Now().Add(time.Duration(len(tc.name)) * time.Millisecond),
		})
		require.NoError(t, err, "seeding message for %s", tc.name)
		setLegacyMessageThreadID(t, s, msgID, tc.threadID)
	}

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	// 1 success case → backfillable, 3 failure cases → unresolvable.
	assert.Equal(t, 4, report.Total, "total")
	assert.Equal(t, 1, report.Backfillable,
		"exactly the case where DeriveConversationKey succeeds must be backfillable")
	assert.Equal(t, 3, report.Unresolvable,
		"all cases where DeriveConversationKey fails must be unresolvable")
	assert.Equal(t, 0, report.NonUUIDPrincipal,
		"all principals are valid UUIDs")
	assert.Equal(t, 0, report.BroadcastNotBackfillable,
		"no broadcasts in this test")
}

// --------------------------------------------------------------------------
// Divergence 1: Thread messages with non-UUID principals (#1495)
// --------------------------------------------------------------------------

// TestAttributionReport_ThreadMessageNonUUIDPrincipal verifies that a thread
// message whose principals are non-UUID is classified as Backfillable (via
// thread identity / Case 2 of DeriveConversationKey), not as NonUUIDPrincipal.
//
// Before the fix, the report checked !senderIsUUID || !recipientIsUUID BEFORE
// attempting DeriveConversationKey, rejecting thread messages with non-UUID
// principals as permanently unattributable. The production backfill, however,
// successfully stamps them through thread key derivation.
func TestAttributionReport_ThreadMessageNonUUIDPrincipal(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	federatedSender := "https://accounts.google.com:subject123"
	recipientID := uuid.NewString()
	threadID := "some-thread-id" // non-dm: thread → Case 2 in DeriveConversationKey

	// Verify ground truth: DeriveConversationKey succeeds for this input
	// via Case 2 (thread key), despite non-UUID sender.
	_, _, _, err := messaging.DeriveConversationKey(messaging.KeyInputs{
		ThreadID:      threadID,
		ProjectID:     projectID,
		SenderKind:    "user",
		SenderID:      federatedSender,
		RecipientKind: "agent",
		RecipientID:   recipientID,
	})
	require.NoError(t, err, "ground truth: thread message with non-UUID principal must succeed derivation")

	// Seed the thread message with non-UUID sender.
	msgID := uuid.NewString()
	err = s.CreateMessage(ctx, &store.Message{
		ID:          msgID,
		ProjectID:   projectID,
		Sender:      "user:" + federatedSender,
		SenderID:    federatedSender,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "thread message with federated sender",
		Type:        "instruction",
		CreatedAt:   time.Now(),
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, msgID, threadID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, 1, report.Total, "total")
	assert.Equal(t, 0, report.Attributed, "attributed")
	assert.Equal(t, 1, report.Backfillable,
		"thread message with non-UUID principal must be backfillable via thread identity")
	assert.Equal(t, 0, report.NonUUIDPrincipal,
		"thread message must NOT be classified as NonUUIDPrincipal — it is backfillable through thread identity")
	assert.Equal(t, 0, report.Unresolvable, "unresolvable")
	assert.Equal(t, 0, report.SurfaceConflict, "surface conflict")

	// Verify no misleading examples.
	assert.Empty(t, report.NonUUIDExamples,
		"thread message with non-UUID principal must not appear as a NonUUIDExample")
}

// TestAttributionReport_ThreadlessNonUUIDPrincipal verifies that a threadless
// message with non-UUID principals is still classified as NonUUIDPrincipal
// (DeriveConversationKey Case 3 / principal-pair fails for non-UUIDs).
func TestAttributionReport_ThreadlessNonUUIDPrincipal(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	// Seed a threadless message with federated sender (no ThreadID).
	seedFederatedMessage(t, ctx, s, projectID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, 1, report.Total, "total")
	assert.Equal(t, 0, report.Backfillable, "backfillable")
	assert.Equal(t, 1, report.NonUUIDPrincipal,
		"threadless message with non-UUID principal must be NonUUIDPrincipal")
}

// --------------------------------------------------------------------------
// Divergence 2: Surface conflict modeling (#1495 / #1493)
// --------------------------------------------------------------------------

// TestAttributionReport_SurfaceConflict verifies that messages in the same
// conversation group that disagree on channel are NOT counted as Backfillable.
// The production backfill refuses such groups (DEF-156 P3 / #1493).
func TestAttributionReport_SurfaceConflict(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	threadID := "conflict-thread"

	// Seed two messages in the same thread but with different channels.
	// Channel "" maps to surface "native"; channel "discord" maps to "discord".
	// These conflict, and the backfill would refuse the entire group.
	legacyMsgID_873 := uuid.NewString()
	err := s.CreateMessage(ctx, &store.Message{
		ID:          legacyMsgID_873,
		ProjectID:   projectID,
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "message 1 native channel",
		Type:        "instruction",
		Channel:     "", // maps to "native"
		CreatedAt:   time.Now(),
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_873, threadID)

	legacyMsgID_888 := uuid.NewString()
	err = s.CreateMessage(ctx, &store.Message{
		ID:          legacyMsgID_888,
		ProjectID:   projectID,
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "message 2 discord channel",
		Type:        "instruction",
		Channel:     "discord", // maps to "discord" — conflicts with "native"
		CreatedAt:   time.Now().Add(time.Second),
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_888, threadID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, 2, report.Total, "total")
	assert.Equal(t, 0, report.Backfillable,
		"surface-conflict messages must NOT be counted as backfillable")
	assert.Equal(t, 2, report.SurfaceConflict,
		"both messages in the conflicting group must be counted as surface conflicts")
	assert.Equal(t, 0, report.Unresolvable, "unresolvable")
	assert.Equal(t, 0, report.NonUUIDPrincipal, "non-UUID principal")
}

// TestAttributionReport_SameChannelNoConflict verifies that messages in the
// same group with compatible channels (e.g. "" and "web" both map to "native")
// are correctly counted as Backfillable.
func TestAttributionReport_SameChannelNoConflict(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	threadID := "compat-thread"

	// "" and "web" both map to surface "native" — should not conflict.
	legacyMsgID_928 := uuid.NewString()
	err := s.CreateMessage(ctx, &store.Message{
		ID:          legacyMsgID_928,
		ProjectID:   projectID,
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "message 1 empty channel",
		Type:        "instruction",
		Channel:     "", // maps to "native"
		CreatedAt:   time.Now(),
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_928, threadID)

	legacyMsgID_943 := uuid.NewString()
	err = s.CreateMessage(ctx, &store.Message{
		ID:          legacyMsgID_943,
		ProjectID:   projectID,
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "message 2 web channel",
		Type:        "instruction",
		Channel:     "web", // also maps to "native"
		CreatedAt:   time.Now().Add(time.Second),
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_943, threadID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, 2, report.Total, "total")
	assert.Equal(t, 2, report.Backfillable,
		"compatible channels must be counted as backfillable")
	assert.Equal(t, 0, report.SurfaceConflict,
		"compatible channels must not be surface conflicts")
}

// --------------------------------------------------------------------------
// Dry-run parity: report buckets match execute outcomes (#1495)
// --------------------------------------------------------------------------

// TestAttributionReport_DryRunParity verifies that the report's Backfillable
// count matches what BackfillService.Run(DryRun:true) produces. This is the
// acceptance criterion: "share a non-mutating classification/planning path
// with the production backfill."
func TestAttributionReport_DryRunParity(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	now := time.Now()

	// Seed a diverse population:
	// 1. Backfillable DM (UUID principals, no thread).
	seedDMMessage(t, ctx, s, projectID, senderID, recipientID, now)

	// 2. Thread message with non-UUID principal (backfillable via thread key).
	legacyMsgID_990 := uuid.NewString()
	err := s.CreateMessage(ctx, &store.Message{
		ID:          legacyMsgID_990,
		ProjectID:   projectID,
		Sender:      "user:federated@example.com",
		SenderID:    "federated@example.com",
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "thread with federated sender",
		Type:        "instruction",
		CreatedAt:   now.Add(time.Second),
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_990, "parity-thread")

	// 3. Threadless message with non-UUID principal (not backfillable).
	seedFederatedMessage(t, ctx, s, projectID)

	// 4. Broadcast (skipped by backfill).
	seedBroadcastMessage(t, ctx, s, projectID)

	// 5. Attributed message.
	seedAttributedMessage(t, ctx, s, projectID)

	// Run the report.
	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	// Run a separate dry-run backfill for comparison.
	svc := messaging.NewBackfillService(s, s, s)
	dryRun, err := svc.Run(ctx, messaging.BackfillConfig{
		ProjectID: projectID,
		DryRun:    true,
	})
	require.NoError(t, err)

	// Report's Backfillable must match dry-run's Attributed + Inferred.
	assert.Equal(t, dryRun.Attributed+dryRun.Inferred, report.Backfillable,
		"report Backfillable must match dry-run Attributed + Inferred")

	// Verify the population breakdown.
	assert.Equal(t, 5, report.Total, "total")
	assert.Equal(t, 1, report.Attributed, "attributed")
	assert.Equal(t, 2, report.Backfillable,
		"DM + thread-with-non-UUID should be backfillable")
	assert.Equal(t, 1, report.NonUUIDPrincipal,
		"threadless federated message should be NonUUIDPrincipal")
	assert.Equal(t, 1, report.BroadcastNotBackfillable, "broadcasts")
	assert.Equal(t, 0, report.Unresolvable, "unresolvable")
	assert.Equal(t, 0, report.SurfaceConflict, "surface conflict")

	// Verify buckets sum correctly.
	unattributed := report.Backfillable + report.BroadcastNotBackfillable +
		report.NonUUIDPrincipal + report.SurfaceConflict + report.Unresolvable
	assert.Equal(t, report.Total-report.Attributed, unattributed,
		"unattributed buckets must sum to total minus attributed")
}

// TestAttributionReport_SurfaceConflictFlipBlocking verifies that the surface
// conflict bucket produces flip-blocking output.
func TestAttributionReport_SurfaceConflictFlipBlocking(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, s)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	threadID := "conflict-output-thread"

	// Seed two messages with conflicting channels.
	legacyMsgID_1059 := uuid.NewString()
	err := s.CreateMessage(ctx, &store.Message{
		ID:          legacyMsgID_1059,
		ProjectID:   projectID,
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "native msg",
		Type:        "instruction",
		Channel:     "",
		CreatedAt:   time.Now(),
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_1059, threadID)

	legacyMsgID_1074 := uuid.NewString()
	err = s.CreateMessage(ctx, &store.Message{
		ID:          legacyMsgID_1074,
		ProjectID:   projectID,
		Sender:      "user:" + senderID,
		SenderID:    senderID,
		Recipient:   "agent:" + recipientID,
		RecipientID: recipientID,
		Msg:         "slack msg",
		Type:        "instruction",
		Channel:     "slack",
		CreatedAt:   time.Now().Add(time.Second),
	})
	require.NoError(t, err)
	setLegacyMessageThreadID(t, s, legacyMsgID_1074, threadID)

	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	require.Equal(t, 2, report.SurfaceConflict)

	var buf bytes.Buffer
	printAttributionReport(&buf, report, projectID)
	output := buf.String()

	assert.Contains(t, output, "surface conflict", "output must name the surface conflict bucket")
	assert.Contains(t, output, "BLOCKS FLIP", "surface conflict must be flip-blocking")
	assert.Contains(t, output, "FLIP BLOCKED", "surface conflict must trigger flip blocked warning")
	assert.Contains(t, output, "channel conflicts", "output must explain channel conflicts")
}

// countingReportStore records whether each ListMessages call asked the store
// for a total count.
type countingReportStore struct {
	store.Store
	calls        int
	countedCalls int
}

func (c *countingReportStore) ListMessages(ctx context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error) {
	c.calls++
	if !opts.SkipTotalCount {
		c.countedCalls++
	}
	return c.Store.ListMessages(ctx, filter, opts)
}

// TestAttributionReport_NoPerPageTotalCount checks that the report's message
// scans (the pre-scan and the dry-run backfill) do not ask the store for a
// total count on any page. Nothing reads the count, and the store runs a
// COUNT over every message in the project for it on each page.
func TestAttributionReport_NoPerPageTotalCount(t *testing.T) {
	ctx := context.Background()
	base := newTestStore(t)
	projectID := seedBackfillProject(t, ctx, base)

	senderID := uuid.NewString()
	recipientID := uuid.NewString()
	now := time.Now()
	// One more than two report batches (500), so each scan takes at least 3 pages.
	const n = 1001
	for i := 0; i < n; i++ {
		seedDMMessage(t, ctx, base, projectID, senderID, recipientID, now.Add(time.Duration(i)*time.Millisecond))
	}

	s := &countingReportStore{Store: base}
	report, err := runAttributionReportForProject(ctx, s, projectID)
	require.NoError(t, err)

	assert.Equal(t, n, report.Total, "total messages")
	// Not exact: the store clamps each page to 200 rows (entadapter maxListLimit).
	assert.GreaterOrEqual(t, s.calls, 6, "both scans must page at least 3 times")
	assert.Equal(t, 0, s.countedCalls, "no page should request a total count")
}
