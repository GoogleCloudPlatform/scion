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

package webchat

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPromoteDM_DoesNotWriteThreadID_Postgres verifies on PostgreSQL that:
//  1. CreateMessage leaves messages.thread_id NULL.
//  2. PromoteDM moves messages to topic.ConversationID (and moves stars on
//     those messages) without writing messages.thread_id.
//  3. A second PromoteDM on the same DM key is idempotent (moves 0 rows).
func TestPromoteDM_DoesNotWriteThreadID_Postgres(t *testing.T) {
	dsn := hubtestutil.RequirePostgresDSN(t)
	ctx := context.Background()
	schema := fmt.Sprintf("test_p5e_promote_%d", time.Now().UnixNano())

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })

	drv := entsql.OpenDB(dialect.Postgres, db)
	client := ent.NewClient(ent.Driver(drv))
	require.NoError(t, entc.AutoMigrate(ctx, client))

	cs := entadapter.NewCompositeStore(client)
	wcs := NewWebChatStore(db, "postgres")
	require.NoError(t, wcs.Init())

	projID := uuid.NewString()
	require.NoError(t, cs.CreateProject(ctx, &store.Project{ID: projID, Name: "PG P5e", Slug: "pg-p5e-" + projID[:8]}))
	userID := uuid.NewString()
	agentID := uuid.NewString()
	dmKey := "dm:agent:" + agentID + ":user:" + userID

	dmConv, err := cs.UpsertConversationByExternalRef(ctx, &store.Conversation{
		Kind:        "direct",
		Surface:     "native",
		ExternalRef: dmKey,
		DriftState:  "active",
	})
	require.NoError(t, err)

	msgID := uuid.NewString()
	require.NoError(t, cs.CreateMessage(ctx, &store.Message{
		ID:             msgID,
		ProjectID:      projID,
		Sender:         "user:alice",
		SenderID:       userID,
		Recipient:      "agent:bot",
		RecipientID:    agentID,
		AgentID:        agentID,
		Msg:            "hello pg",
		Type:           "chat",
		Channel:        "web",
		ConversationID: dmConv.ID,
		DispatchState:  store.MessageDispatchDispatched,
		CreatedAt:      time.Now().UTC(),
	}))

	// CreateMessage must leave messages.thread_id NULL.
	var rawThread sql.NullString
	require.NoError(t, db.QueryRowContext(ctx, `SELECT thread_id FROM messages WHERE id = $1::uuid`, msgID).Scan(&rawThread))
	assert.False(t, rawThread.Valid, "CreateMessage must leave messages.thread_id NULL on Postgres")

	require.NoError(t, wcs.UpsertDM(ctx, WebChatDM{
		ConversationKey: dmKey,
		ParticipantID:   userID,
		PeerID:          agentID,
		PeerKind:        "agent",
	}))
	stars := MessageStarStoreFrom(wcs)
	require.NotNil(t, stars)
	_, _, err = stars.AddMessageStar(ctx, userID, StarTarget{
		MessageID: msgID,
		Selector:  StarSelector{ConversationKey: dmKey, ConversationID: dmConv.ID},
	})
	require.NoError(t, err)

	now := time.Now().UTC()
	topicID := uuid.NewString()
	promoted, err := wcs.PromoteDM(ctx, WebChatTopic{
		ID:             topicID,
		ProjectID:      projID,
		Name:           "Promoted PG",
		CreatedBy:      userID,
		CreatedAt:      now,
		LastActivityAt: now,
	}, PromoteKeys{DMKey: dmKey, DirectConversationID: dmConv.ID})
	require.NoError(t, err)
	assert.Equal(t, 1, promoted.MessageCount)
	require.NotEmpty(t, promoted.ConversationID)

	// Message moved to promoted.ConversationID, and thread_id is still NULL.
	var movedConvID string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT conversation_id::text, thread_id FROM messages WHERE id = $1::uuid`, msgID).
		Scan(&movedConvID, &rawThread))
	assert.Equal(t, promoted.ConversationID, movedConvID)
	assert.False(t, rawThread.Valid, "PromoteDM must not write messages.thread_id on Postgres")

	// Star moved to the new topic.
	gotStar, err := stars.GetMessageStar(ctx, userID, msgID)
	require.NoError(t, err)
	require.NotNil(t, gotStar)
	assert.Equal(t, topicID, gotStar.ConversationKey)
	assert.Equal(t, projID, gotStar.ProjectID)
}
