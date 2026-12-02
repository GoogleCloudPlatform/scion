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
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPgTableExistsQuery_FiltersCurrentSchema pins, without a database, that
// the Postgres web chat store's table-existence check is limited to one
// schema, passed as a parameter, and that the schema the store passes (and
// names in its qualified statements) comes from current_schema().
func TestPgTableExistsQuery_FiltersCurrentSchema(t *testing.T) {
	q := strings.Join(strings.Fields(pgTableExistsQuery), " ")
	assert.Contains(t, q, "FROM information_schema.tables")
	assert.Contains(t, q, "table_schema = $1")
	assert.Contains(t, q, "table_name = $2")
	cq := strings.Join(strings.Fields(pgColumnExistsQuery), " ")
	assert.Contains(t, cq, "FROM information_schema.columns")
	assert.Contains(t, cq, "table_schema = $1")
	assert.Contains(t, cq, "table_name = $2")
	assert.Contains(t, cq, "column_name = $3")
	assert.Equal(t, "SELECT current_schema()", pgCurrentSchemaQuery)
}

// TestPgWebChatStore_TableExistenceChecksUseHelper pins, without a database,
// that pgTableExistsQuery and pgColumnExistsQuery are the only
// information_schema lookups in the Postgres web chat store, so no call site
// can reintroduce an unfiltered check.
func TestPgWebChatStore_TableExistenceChecksUseHelper(t *testing.T) {
	src, err := os.ReadFile("webchannel_store_postgres.go")
	require.NoError(t, err)
	re := regexp.MustCompile(`(?i)information_schema|pg_catalog|pg_tables|pg_indexes|pg_class|pg_namespace|to_regclass`)
	assert.Len(t, re.FindAllString(string(src), -1), 2,
		"catalog lookups in webchannel_store_postgres.go must go through pgTableExists or pgTableColumnExists")
}

// TestPgWebChatStore_ExternalTablesQualified pins, without a database, that
// every statement in the Postgres web chat store that references messages or
// conversations (tables the Ent migration creates, not the store) names the
// current schema through PgWebChatStore.table. An unqualified reference would
// resolve through the search_path and could reach a same-named table in a
// later schema. SQL keywords in the store are upper case, so lower-case prose
// in comments does not match.
func TestPgWebChatStore_ExternalTablesQualified(t *testing.T) {
	src, err := os.ReadFile("webchannel_store_postgres.go")
	require.NoError(t, err)
	re := regexp.MustCompile(`\b(FROM|JOIN|INTO|UPDATE|ON)\s+(messages|conversations)\b`)
	assert.Empty(t, re.FindAllString(string(src), -1),
		"messages and conversations must be referenced through s.table(ctx, ...) so they resolve in the current schema")
}

// TestWebChatStore_Postgres_MessagesInOtherSchema checks that the store's
// messages and conversations tables are the ones in the current schema, even
// when same-named tables exist in another schema, including one later on the
// search_path. The store names the current schema in its statements on those
// tables, and a failed existence check is an error. Requires
// SCION_TEST_POSTGRES_DSN. Each run uses its own throwaway schemas, and each
// subtest has its own current schema so the subtests can run on their own.
func TestWebChatStore_Postgres_MessagesInOtherSchema(t *testing.T) {
	dsn := hubtestutil.RequirePostgresDSN(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	other := fmt.Sprintf("wc_schema_other_%d", suffix)

	baseCfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	openWithSearchPath := func(t *testing.T, searchPath string) *sql.DB {
		cfg := baseCfg.Copy()
		cfg.RuntimeParams["search_path"] = searchPath
		db := stdlib.OpenDB(*cfg)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	// createSchema registers the drop before creating, so a failed create
	// later in the test never leaves a schema behind.
	admin := openWithSearchPath(t, other)
	createSchema := func(t *testing.T, schema string) {
		t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE") })
		_, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema)
		require.NoError(t, err)
	}

	const messagesDDL = `CREATE TABLE %s.messages (
    id uuid PRIMARY KEY, created timestamptz NOT NULL, channel text, thread_id text,
    conversation_id uuid, conversation_seq bigint, type text NOT NULL DEFAULT 'chat',
    project_id text, msg text, sender text, sender_id text, recipient text, recipient_id text)`
	// The columns the store's conversation statements use (the real table
	// is created by the Ent migration).
	const conversationsDDL = `CREATE TABLE %s.conversations (
    id uuid PRIMARY KEY, project_id uuid, kind text, surface text, external_ref text,
    parent_ref text, display_name text, default_agent_id uuid, drift_state text,
    last_activity_at timestamptz, last_message_seq bigint NOT NULL DEFAULT 0, created_at timestamptz, deleted_at timestamptz)`
	const foreignID = "00000000-0000-4000-8000-000000000001"
	const ownID = "00000000-0000-4000-8000-000000000002"

	createSchema(t, other)
	// A row the thread_id backfill would rewrite if it ran against this table.
	_, err = admin.ExecContext(ctx, fmt.Sprintf(messagesDDL, other))
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `INSERT INTO `+other+`.messages
		(id, created, channel, thread_id, project_id, msg, sender, sender_id, recipient, recipient_id)
		VALUES ($1, now(), 'web', 'agent:agent-a', 'project-1', 'schema-needle foreign', 'agent:agent-a', 'agent-a', 'user:user-1', 'user-1')`,
		foreignID)
	require.NoError(t, err)

	foreignThreadID := func(t *testing.T) string {
		var tid string
		require.NoError(t, admin.QueryRowContext(ctx,
			`SELECT thread_id FROM `+other+`.messages WHERE id = $1`, foreignID).Scan(&tid))
		return tid
	}
	indexCount := func(t *testing.T, schema string) int {
		var n int
		require.NoError(t, admin.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM pg_indexes WHERE schemaname = $1 AND indexname = 'idx_messages_thread_id'`,
			schema).Scan(&n))
		return n
	}
	search := func(t *testing.T, db *sql.DB) []ChatSearchResult {
		res, _, err := NewWebChatStore(db, "postgres").SearchChatMessages(ctx, ChatSearchFilter{
			Query: "schema-needle", ProjectID: "project-1",
		})
		require.NoError(t, err)
		return res
	}

	t.Run("other schema not on search_path", func(t *testing.T) {
		own := fmt.Sprintf("wc_schema_own1_%d", suffix)
		createSchema(t, own)
		db := openWithSearchPath(t, own)
		require.NoError(t, NewWebChatStore(db, "postgres").Init())
		assert.Empty(t, search(t, db))
	})

	t.Run("other schema later on search_path", func(t *testing.T) {
		own := fmt.Sprintf("wc_schema_own2_%d", suffix)
		createSchema(t, own)
		db := openWithSearchPath(t, own+","+other)
		require.NoError(t, NewWebChatStore(db, "postgres").Init())

		assert.Equal(t, "agent:agent-a", foreignThreadID(t), "backfill must not touch another schema's messages")
		assert.Zero(t, indexCount(t, other), "thread_id index must not be created in another schema")
		assert.Empty(t, search(t, db), "search must not read another schema's messages")

		// Once the current schema has its own messages and conversations tables, the store uses them.
		const ownConvID = "00000000-0000-4000-8000-000000000003"
		_, err := admin.ExecContext(ctx, fmt.Sprintf(conversationsDDL, own))
		require.NoError(t, err)
		_, err = admin.ExecContext(ctx, `INSERT INTO `+own+`.conversations
			(id, kind, surface, external_ref, drift_state, created_at)
			VALUES ($1, 'group', 'native', 'thread:project-1:topic-1', 'active', now())`, ownConvID)
		require.NoError(t, err)
		_, err = admin.ExecContext(ctx, fmt.Sprintf(messagesDDL, own))
		require.NoError(t, err)
		_, err = admin.ExecContext(ctx, `INSERT INTO `+own+`.messages
			(id, created, channel, thread_id, conversation_id, project_id, msg, sender, sender_id, recipient, recipient_id)
			VALUES ($1, now(), 'web', 'topic:topic-1', $2, 'project-1', 'schema-needle own', 'user:user-1', 'user-1', 'agent:agent-a', 'agent-a')`,
			ownID, ownConvID)
		require.NoError(t, err)
		res := search(t, db)
		require.Len(t, res, 1)
		assert.Equal(t, ownID, res[0].MessageID)
	})

	// Statements on tables the store does not create (messages and
	// conversations) name the current schema, so with the tables missing
	// there they fail instead of reading or writing the later schema's
	// same-named tables.
	t.Run("statements do not reach another schema later on search_path", func(t *testing.T) {
		own := fmt.Sprintf("wc_schema_own3_%d", suffix)
		createSchema(t, own)
		_, err := admin.ExecContext(ctx, fmt.Sprintf(conversationsDDL, other))
		require.NoError(t, err)
		db := openWithSearchPath(t, own+","+other)
		store := NewWebChatStore(db, "postgres")
		require.NoError(t, store.Init())

		_, err = store.CountMessages(ctx, "agent:agent-a")
		require.Error(t, err, "CountMessages must not count another schema's messages")
		_, err = store.UpdateThreadID(ctx, "agent:agent-a", "moved")
		require.Error(t, err, "UpdateThreadID must not re-key another schema's messages")
		require.Error(t, store.UpdateMessageContent(ctx, foreignID, "rewritten"),
			"UpdateMessageContent must not edit another schema's messages")
		assert.Equal(t, "agent:agent-a", foreignThreadID(t))
		var msg string
		require.NoError(t, admin.QueryRowContext(ctx,
			`SELECT msg FROM `+other+`.messages WHERE id = $1`, foreignID).Scan(&msg))
		assert.Equal(t, "schema-needle foreign", msg)

		err = store.CreateTopic(ctx, WebChatTopic{
			ID: "00000000-0000-4000-8000-000000000010", ProjectID: "00000000-0000-4000-8000-000000000011",
			Name: "t", CreatedBy: "user-1", CreatedAt: time.Now(), LastActivityAt: time.Now(),
		})
		require.Error(t, err, "CreateTopic must not mint its conversation in another schema")
		var convs int
		require.NoError(t, admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+other+`.conversations`).Scan(&convs))
		assert.Zero(t, convs, "no conversation may be written to another schema")
	})

	// A failed table-existence query is an error, not "table absent". A
	// cancelled context makes the existence query fail against a real server
	// (the current schema is already resolved and cached by Init).
	t.Run("failed existence query is an error", func(t *testing.T) {
		own := fmt.Sprintf("wc_schema_own4_%d", suffix)
		createSchema(t, own)
		db := openWithSearchPath(t, own)
		store := NewWebChatStore(db, "postgres")
		require.NoError(t, store.Init())

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		_, _, err := store.SearchChatMessages(cancelled, ChatSearchFilter{Query: "schema-needle", ProjectID: "project-1"})
		require.ErrorIs(t, err, context.Canceled)
	})

	// With no existing schema on the search_path, current_schema() is NULL
	// and Init fails rather than running unqualified statements.
	t.Run("no schema on search_path", func(t *testing.T) {
		db := openWithSearchPath(t, fmt.Sprintf("wc_schema_missing_%d", suffix))
		err := NewWebChatStore(db, "postgres").Init()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "current_schema() is NULL")
	})
}

// openPGThreadMigrationSchema opens a pool whose search_path is a new
// throwaway schema (dropped on cleanup) and returns it with the schema name.
// Like TestUnreadMentionKeys_Postgres, it sets search_path on every pooled
// connection rather than pinning the pool to one connection, because Init
// holds one connection for the migration advisory lock.
func openPGThreadMigrationSchema(t *testing.T, prefix string) (*sql.DB, string) {
	t.Helper()
	dsn := hubtestutil.RequirePostgresDSN(t)
	schema := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() { _, _ = db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE") })
	_, err = db.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	return db, schema
}

// pgThreadMigrationMessagesDDL carries the messages columns the thread_id
// backfill reads and writes (the real table is created by the Ent migration).
const pgThreadMigrationMessagesDDL = `CREATE TABLE messages (
    id uuid PRIMARY KEY, created timestamptz NOT NULL, channel text, thread_id text,
    sender text, sender_id text, recipient text, recipient_id text)`

// insertLegacyAgentThreadMessage inserts a web message in the legacy
// "agent:<id>" thread format that the thread_id backfill rewrites.
func insertLegacyAgentThreadMessage(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO messages
		(id, created, channel, thread_id, sender, sender_id, recipient, recipient_id)
		VALUES ($1, now(), 'web', 'agent:agent-a', 'agent:agent-a', 'agent-a', 'user:user-1', 'user-1')`, id)
	require.NoError(t, err)
}

func pgMessageThreadID(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var tid string
	require.NoError(t, db.QueryRow(`SELECT thread_id FROM messages WHERE id = $1`, id).Scan(&tid))
	return tid
}

func pgMigrationRecords(t *testing.T, db *sql.DB, name string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_migrations WHERE name = $1`, name).Scan(&n))
	return n
}

// TestWebChatStore_Postgres_ThreadMigrationsWaitForMessagesTable checks that
// when the store starts before the Ent migration has created messages, the
// thread_id backfill and thread_id index migrations are not recorded as
// completed, and that they run on the next Init once the table exists.
// Requires SCION_TEST_POSTGRES_DSN; runs in its own throwaway schema.
func TestWebChatStore_Postgres_ThreadMigrationsWaitForMessagesTable(t *testing.T) {
	db, _ := openPGThreadMigrationSchema(t, "wc_thread_mig_late")
	const legacyID = "00000000-0000-4000-8000-0000000000a1"

	require.NoError(t, NewWebChatStore(db, "postgres").Init())
	assert.Zero(t, pgMigrationRecords(t, db, "thread_id_backfill"),
		"backfill must not be recorded while messages does not exist")
	assert.Zero(t, pgMigrationRecords(t, db, "thread_id_index"),
		"index migration must not be recorded while messages does not exist")

	// The Ent migration creates messages later; it holds a legacy row.
	_, err := db.Exec(pgThreadMigrationMessagesDDL)
	require.NoError(t, err)
	insertLegacyAgentThreadMessage(t, db, legacyID)
	require.False(t, pgIndexExists(db, "idx_messages_thread_id"))

	// The next store start runs both migrations and records them.
	require.NoError(t, NewWebChatStore(db, "postgres").Init())
	assert.Equal(t, "dm:agent:agent-a:user:user-1", pgMessageThreadID(t, db, legacyID),
		"backfill must run once messages exists")
	assert.True(t, pgIndexExists(db, "idx_messages_thread_id"),
		"thread_id index must be created once messages exists")
	assert.Equal(t, 1, pgMigrationRecords(t, db, "thread_id_backfill"))
	assert.Equal(t, 1, pgMigrationRecords(t, db, "thread_id_index"))
}

// TestWebChatStore_Postgres_ThreadMigrationsRunOnce checks that with messages
// present the thread_id migrations run on the first Init and are recorded,
// and that a later Init does not run them again. Requires
// SCION_TEST_POSTGRES_DSN; runs in its own throwaway schema.
func TestWebChatStore_Postgres_ThreadMigrationsRunOnce(t *testing.T) {
	db, _ := openPGThreadMigrationSchema(t, "wc_thread_mig_once")
	const firstID = "00000000-0000-4000-8000-0000000000b1"
	const laterID = "00000000-0000-4000-8000-0000000000b2"

	_, err := db.Exec(pgThreadMigrationMessagesDDL)
	require.NoError(t, err)
	insertLegacyAgentThreadMessage(t, db, firstID)

	require.NoError(t, NewWebChatStore(db, "postgres").Init())
	assert.Equal(t, "dm:agent:agent-a:user:user-1", pgMessageThreadID(t, db, firstID))
	assert.True(t, pgIndexExists(db, "idx_messages_thread_id"))
	assert.Equal(t, 1, pgMigrationRecords(t, db, "thread_id_backfill"))
	assert.Equal(t, 1, pgMigrationRecords(t, db, "thread_id_index"))

	// A recorded migration does not run again: a legacy row written after
	// the first Init is left as it is, and nothing is recorded twice.
	insertLegacyAgentThreadMessage(t, db, laterID)
	require.NoError(t, NewWebChatStore(db, "postgres").Init())
	assert.Equal(t, "agent:agent-a", pgMessageThreadID(t, db, laterID),
		"a recorded backfill must not run again")
	assert.Equal(t, 1, pgMigrationRecords(t, db, "thread_id_backfill"))
	assert.Equal(t, 1, pgMigrationRecords(t, db, "thread_id_index"))
}

// sqliteThreadMigrationMessagesDDL carries the messages columns the SQLite
// thread_id backfill reads and writes (the real table is created by the Ent
// migration).
const sqliteThreadMigrationMessagesDDL = `CREATE TABLE messages (
    id TEXT PRIMARY KEY, created TEXT NOT NULL, channel TEXT, thread_id TEXT,
    sender TEXT, sender_id TEXT, recipient TEXT, recipient_id TEXT)`

// insertSQLiteLegacyAgentThreadMessage inserts a web message in the legacy
// "agent:<id>" thread format that the thread_id backfill rewrites.
func insertSQLiteLegacyAgentThreadMessage(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO messages
		(id, created, channel, thread_id, sender, sender_id, recipient, recipient_id)
		VALUES (?, '2026-01-01T00:00:00Z', 'web', 'agent:agent-a', 'agent:agent-a', 'agent-a', 'user:user-1', 'user-1')`, id)
	require.NoError(t, err)
}

func sqliteMessageThreadID(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	var tid string
	require.NoError(t, db.QueryRow(`SELECT thread_id FROM messages WHERE id = ?`, id).Scan(&tid))
	return tid
}

func sqliteMigrationRecords(t *testing.T, db *sql.DB, name string) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM webchat_migrations WHERE name = ?`, name).Scan(&n))
	return n
}

// TestSQLiteWebChatStore_ThreadMigrationsWaitForMessagesTable checks that
// when the store starts before the Ent migration has created messages, the
// thread_id backfill and thread_id index migrations are not recorded as
// completed, and that they run on the next Init once the table exists.
func TestSQLiteWebChatStore_ThreadMigrationsWaitForMessagesTable(t *testing.T) {
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")
	const legacyID = "msg-legacy-1"

	require.NoError(t, NewWebChatStore(db, "sqlite").Init())
	assert.Zero(t, sqliteMigrationRecords(t, db, "thread_id_backfill"),
		"backfill must not be recorded while messages does not exist")
	assert.Zero(t, sqliteMigrationRecords(t, db, "thread_id_index"),
		"index migration must not be recorded while messages does not exist")

	// The Ent migration creates messages later; it holds a legacy row.
	_, err := db.Exec(sqliteThreadMigrationMessagesDDL)
	require.NoError(t, err)
	insertSQLiteLegacyAgentThreadMessage(t, db, legacyID)
	require.False(t, sqliteIndexExists(db, "idx_messages_thread_id"))

	// The next store start runs both migrations and records them.
	require.NoError(t, NewWebChatStore(db, "sqlite").Init())
	assert.Equal(t, "dm:agent:agent-a:user:user-1", sqliteMessageThreadID(t, db, legacyID),
		"backfill must run once messages exists")
	assert.True(t, sqliteIndexExists(db, "idx_messages_thread_id"),
		"thread_id index must be created once messages exists")
	assert.Equal(t, 1, sqliteMigrationRecords(t, db, "thread_id_backfill"))
	assert.Equal(t, 1, sqliteMigrationRecords(t, db, "thread_id_index"))
}

// TestSQLiteWebChatStore_ThreadMigrationsRunOnce checks that with messages
// present the thread_id migrations run on the first Init and are recorded,
// and that a later Init does not run them again.
func TestSQLiteWebChatStore_ThreadMigrationsRunOnce(t *testing.T) {
	db := hubtestutil.OpenTestMemorySQLite(t, "sqlite")
	const firstID = "msg-first"
	const laterID = "msg-later"

	_, err := db.Exec(sqliteThreadMigrationMessagesDDL)
	require.NoError(t, err)
	insertSQLiteLegacyAgentThreadMessage(t, db, firstID)

	require.NoError(t, NewWebChatStore(db, "sqlite").Init())
	assert.Equal(t, "dm:agent:agent-a:user:user-1", sqliteMessageThreadID(t, db, firstID))
	assert.True(t, sqliteIndexExists(db, "idx_messages_thread_id"))
	assert.Equal(t, 1, sqliteMigrationRecords(t, db, "thread_id_backfill"))
	assert.Equal(t, 1, sqliteMigrationRecords(t, db, "thread_id_index"))

	// A recorded migration does not run again: a legacy row written after
	// the first Init is left as it is, and nothing is recorded twice.
	insertSQLiteLegacyAgentThreadMessage(t, db, laterID)
	require.NoError(t, NewWebChatStore(db, "sqlite").Init())
	assert.Equal(t, "agent:agent-a", sqliteMessageThreadID(t, db, laterID),
		"a recorded backfill must not run again")
	assert.Equal(t, 1, sqliteMigrationRecords(t, db, "thread_id_backfill"))
	assert.Equal(t, 1, sqliteMigrationRecords(t, db, "thread_id_index"))
}

// schemaFaultDriverName is a test-only database/sql driver that wraps the
// production SQLite driver (modernc.org/sqlite, "sqlite") and, while a
// connection's fault is on, fails every statement that reads sqlite_master
// or sqlite_schema. It lets a test make the web chat store's
// table-existence check fail while other statements still work.
const schemaFaultDriverName = "sqlite-schema-fault"

var registerSchemaFaultDriver sync.Once

// errSchemaReadDenied is what a faulted connection returns for a schema read.
var errSchemaReadDenied = errors.New("schema read denied by test fault")

type schemaFaultDriver struct{ inner driver.Driver }

func (d schemaFaultDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &schemaFaultConn{Conn: c}, nil
}

// schemaFaultConn forwards to the wrapped connection. Only the methods
// database/sql uses with modernc.org/sqlite are wrapped; each one checks the
// query text first.
type schemaFaultConn struct {
	driver.Conn
	deny bool
}

func (c *schemaFaultConn) check(query string) error {
	if c.deny && (strings.Contains(query, "sqlite_master") || strings.Contains(query, "sqlite_schema")) {
		return errSchemaReadDenied
	}
	return nil
}

func (c *schemaFaultConn) Prepare(query string) (driver.Stmt, error) {
	if err := c.check(query); err != nil {
		return nil, err
	}
	return c.Conn.Prepare(query)
}

func (c *schemaFaultConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.check(query); err != nil {
		return nil, err
	}
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}

func (c *schemaFaultConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.check(query); err != nil {
		return nil, err
	}
	if q, ok := c.Conn.(driver.QueryerContext); ok {
		return q.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *schemaFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.check(query); err != nil {
		return nil, err
	}
	if e, ok := c.Conn.(driver.ExecerContext); ok {
		return e.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *schemaFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	return c.Conn.Begin() //nolint:staticcheck // fallback for drivers without BeginTx
}

// openSchemaFaultSQLite opens a private in-memory database through the
// schema-fault driver (see openTestMemorySQLite for the pool pinning).
func openSchemaFaultSQLite(t *testing.T) *sql.DB {
	t.Helper()
	registerSchemaFaultDriver.Do(func() {
		// sql.Open does not connect; it only looks up the registered driver.
		probe, err := sql.Open("sqlite", "")
		require.NoError(t, err)
		inner := probe.Driver()
		_ = probe.Close()
		sql.Register(schemaFaultDriverName, schemaFaultDriver{inner: inner})
	})
	return hubtestutil.OpenTestMemorySQLite(t, schemaFaultDriverName)
}

// setSQLiteSchemaReadDenied turns the schema-read fault on (deny=true) or off
// on db's connection, so the table-existence check fails while other
// statements still work. db must come from openSchemaFaultSQLite, whose pool
// is pinned to one connection, so the setting applies to every later query.
func setSQLiteSchemaReadDenied(t *testing.T, db *sql.DB, deny bool) {
	t.Helper()
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer conn.Close() //nolint:errcheck
	require.NoError(t, conn.Raw(func(dc any) error {
		fc, ok := dc.(*schemaFaultConn)
		if !ok {
			return fmt.Errorf("driver connection is %T, want *schemaFaultConn", dc)
		}
		fc.deny = deny
		return nil
	}))
}

// TestSQLiteWebChatStore_TableExistsError_Surfaces checks that a failed
// table-existence query is returned as an error rather than treated as
// "table absent". For the two migrations, treating it as absent would also
// mark the migration completed, so it would never run.
func TestSQLiteWebChatStore_TableExistsError_Surfaces(t *testing.T) {
	newStore := func(t *testing.T) (*SqliteWebChatStore, *sql.DB) {
		db := openSchemaFaultSQLite(t)
		s := &SqliteWebChatStore{db: db}
		require.NoError(t, s.Init())
		// Init on a database without messages records nothing; make sure,
		// so the assertions below see only what the call under test wrote.
		_, err := db.Exec(`DELETE FROM webchat_migrations WHERE name IN ('thread_id_backfill', 'thread_id_index')`)
		require.NoError(t, err)
		setSQLiteSchemaReadDenied(t, db, true)
		return s, db
	}

	t.Run("SearchChatMessages", func(t *testing.T) {
		s, db := newStore(t)
		res, cursor, err := s.SearchChatMessages(context.Background(), ChatSearchFilter{Query: "x", ProjectID: "p"})
		require.Error(t, err, "a failed existence check must be returned, not read as no results")
		assert.Contains(t, err.Error(), "check table messages exists")
		assert.Nil(t, res)
		assert.Empty(t, cursor)
		setSQLiteSchemaReadDenied(t, db, false)
	})

	for name, run := range map[string]func(*SqliteWebChatStore) error{
		"migrateThreadIDs": func(s *SqliteWebChatStore) error { return s.migrateThreadIDs(DefaultMigrationBatchSize) },
		"addThreadIDIndex": func(s *SqliteWebChatStore) error { return s.addThreadIDIndex() },
	} {
		t.Run(name, func(t *testing.T) {
			s, db := newStore(t)
			err := run(s)
			require.Error(t, err, "a failed existence check must be returned")
			assert.Contains(t, err.Error(), "check table messages exists")

			setSQLiteSchemaReadDenied(t, db, false)
			assert.Zero(t, sqliteMigrationRecords(t, db, "thread_id_backfill"),
				"a failed existence check must not mark the migration completed")
			assert.Zero(t, sqliteMigrationRecords(t, db, "thread_id_index"),
				"a failed existence check must not mark the migration completed")
		})
	}
}
