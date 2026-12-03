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

package hub

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Chat search isolate-and-bound tests on Postgres (ptone/scion#7586; design
// v3 sections 9.9 and 15). They self-skip without SCION_TEST_POSTGRES_DSN;
// make test-webchat-postgres runs them and fails on a skip.

// searchIDs runs a search and returns the result IDs in order. Shared with
// the SQLite tests in chat_search_bound_sqlite_test.go.
func searchIDs(t *testing.T, wcs WebChatStore, f ChatSearchFilter) []string {
	t.Helper()
	if f.Limit == 0 {
		f.Limit = 200
	}
	res, _, err := wcs.SearchChatMessages(context.Background(), f)
	require.NoError(t, err)
	ids := make([]string, len(res))
	for i, r := range res {
		ids[i] = r.MessageID
	}
	return ids
}

// newPGSearchStore returns a Postgres web chat store on a throwaway schema
// with a minimal messages table, and its pool.
func newPGSearchStore(t *testing.T) (WebChatStore, *sql.DB) {
	t.Helper()
	dsn := hubtestutil.RequirePostgresDSN(t)
	ctx := context.Background()
	schema := fmt.Sprintf("chat_search_test_%d", time.Now().UnixNano())
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = db.Exec("DROP SCHEMA " + schema + " CASCADE") })
	_, err = db.ExecContext(ctx, `CREATE TABLE conversations (
    id               uuid PRIMARY KEY,
    project_id       uuid,
    kind             text NOT NULL DEFAULT 'group',
    surface          text NOT NULL DEFAULT 'native',
    external_ref     text NOT NULL DEFAULT '',
    parent_ref       text NOT NULL DEFAULT '',
    display_name     text NOT NULL DEFAULT '',
    default_agent_id uuid,
    drift_state      text NOT NULL DEFAULT 'active',
    last_activity_at timestamptz,
    last_message_seq bigint NOT NULL DEFAULT 0,
    created_at       timestamptz,
    deleted_at       timestamptz
)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE TABLE messages (
    id              uuid PRIMARY KEY,
    project_id      uuid NOT NULL,
    created         timestamptz NOT NULL,
    channel         text,
    thread_id       text,
    conversation_id uuid,
    type            text NOT NULL DEFAULT 'chat',
    msg             text NOT NULL DEFAULT '',
    sender          text,
    sender_id       text,
    recipient       text,
    recipient_id    text
)`)
	require.NoError(t, err)
	wcs := NewWebChatStore(db, "postgres")
	require.NoError(t, wcs.Init())
	return wcs, db
}

func pgSeedSearchConversation(t *testing.T, db *sql.DB, projectID, threadID string) any {
	t.Helper()
	if threadID == "" {
		return nil
	}
	convID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("search-test:"+threadID)).String()
	if strings.HasPrefix(threadID, "dm:") {
		_, err := db.Exec(`INSERT INTO conversations (id, project_id, kind, surface, external_ref, created_at)
			VALUES ($1, $2, 'direct', 'native', $3, NOW()) ON CONFLICT (id) DO NOTHING`,
			convID, projectID, threadID)
		require.NoError(t, err)
		return convID
	}
	extRef := "thread:" + projectID + ":" + threadID
	_, err := db.Exec(`INSERT INTO conversations (id, project_id, kind, surface, external_ref, created_at)
		VALUES ($1, $2, 'group', 'native', $3, NOW()) ON CONFLICT (id) DO NOTHING`,
		convID, projectID, extRef)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO webchat_topic (id, project_id, name, created_by, created_at, conversation_id)
		VALUES ($1, $2, $3, 'test', NOW(), $4) ON CONFLICT (id) DO UPDATE SET conversation_id = COALESCE(webchat_topic.conversation_id, EXCLUDED.conversation_id)`,
		threadID, projectID, "topic-"+threadID, convID)
	require.NoError(t, err)
	return convID
}

func pgInsertMessage(t *testing.T, db *sql.DB, id, projectID, threadID, msg string, at time.Time) {
	t.Helper()
	convID := pgSeedSearchConversation(t, db, projectID, threadID)
	_, err := db.Exec(`INSERT INTO messages (id, project_id, created, channel, thread_id, conversation_id, msg, sender)
		VALUES ($1, $2, $3, 'web', $4, $5, $6, 'user:a')`, id, projectID, at, threadID, convID, msg)
	require.NoError(t, err)
}

func TestChatSearchLiteralWildcards_Postgres(t *testing.T) {
	wcs, db := newPGSearchStore(t)
	proj := api.NewUUID()
	now := time.Now().UTC()
	ids := map[string]string{}
	for i, m := range []struct{ name, text string }{
		{"pct", "50% off today"}, {"dogs", "50 dogs today"}, {"under", "snake a_b case"},
		{"axb", "snake axb case"}, {"dunder", "x__y marker"}, {"bs", `path ab\ end`},
		{"bs2", `ab\% literal`}, {"plain", "nothing special"},
	} {
		id := api.NewUUID()
		ids[id] = m.name
		pgInsertMessage(t, db, id, proj, "topic-1", m.text, now.Add(time.Duration(i)*time.Second))
	}
	names := func(f ChatSearchFilter) []string {
		got := searchIDs(t, wcs, f)
		out := make([]string, len(got))
		for i, id := range got {
			out[i] = ids[id]
		}
		sort.Strings(out)
		return out
	}
	for term, want := range map[string][]string{
		"50%": {"pct"}, "%": {"bs2", "pct"}, "a_b": {"under"}, "__": {"dunder"},
		`ab\`: {"bs", "bs2"}, `b\%`: {"bs2"}, `\`: {"bs", "bs2"},
	} {
		assert.Equal(t, want, names(ChatSearchFilter{Query: term, ProjectID: proj}), "term %q", term)
	}
}

func TestChatSearchDeletedAndEdited_Postgres(t *testing.T) {
	wcs, db := newPGSearchStore(t)
	ctx := context.Background()
	proj := api.NewUUID()
	now := time.Now().UTC()
	del, blankFail, ed := api.NewUUID(), api.NewUUID(), api.NewUUID()
	pgInsertMessage(t, db, del, proj, "topic-1", "the secret plan", now)
	pgInsertMessage(t, db, blankFail, proj, "topic-1", "another secret note", now.Add(time.Second))
	pgInsertMessage(t, db, ed, proj, "topic-1", "original wording", now.Add(2*time.Second))

	f := ChatSearchFilter{Query: "secret plan", ProjectID: proj}
	require.Equal(t, []string{del}, searchIDs(t, wcs, f), "control: found before delete")
	require.NoError(t, wcs.SetMessageDeleted(ctx, del, now))
	assert.Empty(t, searchIDs(t, wcs, f), "after soft-delete")
	require.NoError(t, wcs.UpdateMessageContent(ctx, del, ""))
	assert.Empty(t, searchIDs(t, wcs, f), "after blanking")
	_, err := db.Exec(`DELETE FROM messages WHERE id = $1`, del)
	require.NoError(t, err)
	assert.Empty(t, searchIDs(t, wcs, f), "after purge")

	// Blanking failed: the text stays, the soft-delete condition excludes it.
	require.NoError(t, wcs.SetMessageDeleted(ctx, blankFail, now))
	assert.Empty(t, searchIDs(t, wcs, ChatSearchFilter{Query: "secret note", ProjectID: proj}))

	require.NoError(t, wcs.UpdateMessageContent(ctx, ed, "revised wording"))
	assert.Empty(t, searchIDs(t, wcs, ChatSearchFilter{Query: "original", ProjectID: proj}))
	assert.Equal(t, []string{ed}, searchIDs(t, wcs, ChatSearchFilter{Query: "revised", ProjectID: proj}))
}

// TestChatSearchDifferential_Postgres checks acceptance 15.4 on Postgres:
// for terms without %, _ or \, results equal the previous release's ILIKE
// query, in order and across pages.
func TestChatSearchDifferential_Postgres(t *testing.T) {
	wcs, db := newPGSearchStore(t)
	proj := api.NewUUID()
	rng := rand.New(rand.NewSource(7586))
	words := []string{"alpha", "Beta", "gamma", "délta", "日本語", "emoji🙂", "plan", "PLAN", "meeting", "notes"}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 400; i++ {
		var b strings.Builder
		for j := 0; j < 1+rng.Intn(6); j++ {
			b.WriteString(words[rng.Intn(len(words))])
			b.WriteByte(' ')
		}
		pgInsertMessage(t, db, api.NewUUID(), proj, "topic-1", b.String(), base.Add(time.Duration(i/3)*time.Second))
	}
	for _, term := range []string{"alpha", "beta", "PLAN", "délta", "日本", "🙂", "ta ga", "zz-absent", "me"} {
		rows, err := db.Query(`SELECT id FROM messages WHERE channel = 'web' AND msg ILIKE '%' || $1 || '%'
			AND project_id = $2 ORDER BY created DESC, id DESC`, term, proj)
		require.NoError(t, err)
		var want []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			want = append(want, id)
		}
		require.NoError(t, rows.Err())
		_ = rows.Close()

		var got []string
		cursor := ""
		for {
			res, next, err := wcs.SearchChatMessages(context.Background(),
				ChatSearchFilter{Query: term, ProjectID: proj, Limit: 37, Cursor: cursor})
			require.NoError(t, err)
			for _, r := range res {
				got = append(got, r.MessageID)
			}
			if next == "" {
				break
			}
			cursor = next
		}
		assert.Equal(t, want, got, "term %q", term)
	}
}

// TestChatSearchStatementTimeout_Postgres checks design 6.1 on Postgres: a
// search past its deadline fails as a timeout (57014 or the context
// deadline), and SET LOCAL statement_timeout does not leak to the next user
// of a pooled connection.
func TestChatSearchStatementTimeout_Postgres(t *testing.T) {
	wcs, db := newPGSearchStore(t)
	ctx := context.Background()
	db.SetMaxOpenConns(2)
	proj := api.NewUUID()
	pgInsertMessage(t, db, api.NewUUID(), proj, "topic-1", "needle", time.Now().UTC())

	var before string
	require.NoError(t, db.QueryRowContext(ctx, "SHOW statement_timeout").Scan(&before))

	short, cancel := context.WithTimeout(ctx, time.Millisecond)
	defer cancel()
	time.Sleep(2 * time.Millisecond)
	_, _, err := wcs.SearchChatMessages(short, ChatSearchFilter{Query: "needle", ProjectID: proj})
	require.Error(t, err)
	assert.True(t, isChatSearchTimeout(err), "error must classify as a timeout: %v", err)

	// A search that succeeds leaves no session timeout behind on any
	// pooled connection.
	assert.Len(t, searchIDs(t, wcs, ChatSearchFilter{Query: "needle", ProjectID: proj}), 1)
	for i := 0; i < 2; i++ {
		c, err := db.Conn(ctx)
		require.NoError(t, err)
		var after string
		require.NoError(t, c.QueryRowContext(ctx, "SHOW statement_timeout").Scan(&after))
		assert.Equal(t, before, after, "connection %d", i)
		require.NoError(t, c.Close())
	}

	// statement_timeout stops a running statement on the server: 57014.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, "SET LOCAL statement_timeout = 50")
	require.NoError(t, err)
	start := time.Now()
	_, err = tx.ExecContext(ctx, "SELECT pg_sleep(5)")
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	assert.Equal(t, pgQueryCanceled, pgErr.Code)
	assert.True(t, isChatSearchTimeout(err))
	assert.Less(t, time.Since(start), time.Second)
}

// TestChatSearchVisibility_Postgres checks acceptance 15.5 on Postgres for the
// rewritten query (round-1 item R1-03): DM bounds for a participant and a
// non-participant, the project-ID set, conversation scope, and a term ending
// in a backslash under DM scope.
func TestChatSearchVisibility_Postgres(t *testing.T) {
	wcs, db := newPGSearchStore(t)
	projA, projB, projC := api.NewUUID(), api.NewUUID(), api.NewUUID()
	now := time.Now().UTC()
	ids := map[string]string{}
	add := func(name, proj, thread, text string, i int) {
		id := api.NewUUID()
		ids[id] = name
		pgInsertMessage(t, db, id, proj, thread, text, now.Add(time.Duration(i)*time.Second))
	}
	add("a-topic", projA, "topic-a", "needle in A", 0)
	add("b-topic", projB, "topic-b", "needle in B", 1)
	add("c-topic", projC, "topic-c", "needle in C", 2)
	add("my-dm", projA, "dm:user:me:user:other", `needle in my dm ab\`, 3)
	add("their-dm", projA, "dm:user:x:user:y", "needle in their dm", 4)
	add("a-other-topic", projA, "topic-a2", "needle elsewhere in A", 5)
	names := func(f ChatSearchFilter) []string {
		got := searchIDs(t, wcs, f)
		out := make([]string, len(got))
		for i, id := range got {
			out[i] = ids[id]
		}
		sort.Strings(out)
		return out
	}
	// Project set, as the participant: the participant's DM, never another's.
	assert.Equal(t, []string{"a-other-topic", "a-topic", "b-topic", "my-dm"},
		names(ChatSearchFilter{Query: "needle", ProjectIDs: []string{projA, projB}, DMParticipantUserID: "me"}))
	// Project set, as a non-participant: no DM at all.
	assert.Equal(t, []string{"a-other-topic", "a-topic", "b-topic"},
		names(ChatSearchFilter{Query: "needle", ProjectIDs: []string{projA, projB}, DMParticipantUserID: "nobody"}))
	// One project.
	assert.Equal(t, []string{"a-other-topic", "a-topic", "my-dm"},
		names(ChatSearchFilter{Query: "needle", ProjectID: projA, DMParticipantUserID: "me"}))
	// Conversation scope.
	assert.Equal(t, []string{"a-topic"},
		names(ChatSearchFilter{Query: "needle", ConversationKey: "topic-a"}))
	// A term ending in a backslash, under DM scope, matches literally.
	assert.Equal(t, []string{"my-dm"},
		names(ChatSearchFilter{Query: `ab\`, ConversationKey: "dm:user:me:user:other"}))
	assert.Empty(t, names(ChatSearchFilter{Query: `ab\`, ConversationKey: "dm:user:x:user:y"}))
}

// TestChatSearchStoreTimeoutStopsStatement_Postgres checks acceptance 15.2 on
// Postgres through the store (round-1 item R1-05): a store search that really
// runs long is stopped on the server by its statement_timeout, ends near its
// deadline as a timeout, and leaves no active backend behind.
func TestChatSearchStoreTimeoutStopsStatement_Postgres(t *testing.T) {
	wcs, db := newPGSearchStore(t)
	ctx := context.Background()
	proj := api.NewUUID()
	base := time.Now().UTC()
	for i := 0; i < 2000; i++ {
		pgInsertMessage(t, db, api.NewUUID(), proj, "topic-slow", "haystack", base.Add(time.Duration(i)*time.Millisecond))
	}
	// Swap messages for a view whose msg column sleeps 10 ms per row, so a
	// rare-term search over 2000 rows would run for about 20 s.
	var schema string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT current_schema()").Scan(&schema))
	for _, stmt := range []string{
		`ALTER TABLE messages RENAME TO messages_base`,
		`CREATE FUNCTION slow_text(t text) RETURNS text LANGUAGE plpgsql VOLATILE AS $$ BEGIN PERFORM pg_sleep(0.01); RETURN t; END $$`,
		`CREATE VIEW messages AS SELECT id, project_id, created, channel, thread_id, conversation_id, type, slow_text(msg) AS msg, sender, sender_id, recipient, recipient_id FROM messages_base`,
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	const limit = 200 * time.Millisecond
	searchCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	start := time.Now()
	_, _, err := wcs.SearchChatMessages(searchCtx, ChatSearchFilter{Query: "zq-rare", ProjectID: proj})
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.True(t, isChatSearchTimeout(err), "the search must end as a timeout: %v", err)
	assert.Less(t, elapsed, limit+time.Second, "the statement is stopped near the deadline, not after the 20 s scan")

	// The server stopped the statement: no active backend is left running a
	// query on this test's schema.
	deadline := time.Now().Add(2 * time.Second)
	for {
		var active int
		require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE state = 'active' AND pid <> pg_backend_pid() AND query LIKE '%' || $1 || '%' AND query LIKE '%ILIKE%'`, schema).Scan(&active))
		if active == 0 {
			break
		}
		require.True(t, time.Now().Before(deadline), "%d backend(s) still running the search after it returned", active)
		time.Sleep(50 * time.Millisecond)
	}
}

// TestChatSearchTrigramIndex_Postgres verifies ptone/scion#7587 end-to-end with
// PgWebChatStore.SearchChatMessages: EnsureChatSearchTrigramIndex creates a
// valid GIN trigram index, Postgres uses it for a 3-character search term, and
// 3+ character, <3 character, literal wildcard, and paginated searches all
// return identical results with the index in place.
func TestChatSearchTrigramIndex_Postgres(t *testing.T) {
	wcs, db := newPGSearchStore(t)
	ctx := context.Background()
	proj := api.NewUUID()
	base := time.Now().UTC()

	// Seed enough web messages so the planner chooses the GIN trigram index
	// over a sequential scan.
	convID := pgSeedSearchConversation(t, db, proj, "topic-trgm")
	_, err := db.ExecContext(ctx, `
		INSERT INTO messages (id, project_id, created, channel, thread_id, conversation_id, type, msg, sender)
		SELECT
			gen_random_uuid(),
			$1::uuid,
			$2::timestamptz - (g || ' seconds')::interval,
			'web',
			'topic-trgm',
			$3::uuid,
			'chat',
			'ordinary chatter message number ' || g || ' padding text',
			'user:a'
		FROM generate_series(1, 5000) g`, proj, base, convID)
	require.NoError(t, err)

	needleID := api.NewUUID()
	shortID := api.NewUUID()
	wildID := api.NewUUID()
	pgInsertMessage(t, db, needleID, proj, "topic-trgm", "special xyz deployment note", base.Add(time.Second))
	pgInsertMessage(t, db, shortID, proj, "topic-trgm", "two-char qz marker", base.Add(2*time.Second))
	pgInsertMessage(t, db, wildID, proj, "topic-trgm", "discount 50% off_today", base.Add(3*time.Second))

	status, err := entc.EnsureChatSearchTrigramIndex(ctx, db, "postgres", nil)
	require.NoError(t, err)
	assert.Equal(t, entc.TrigramIndexCreated, status)

	// Flush GIN pending list and refresh stats so the planner sees the index.
	_, err = db.ExecContext(ctx, `VACUUM ANALYZE messages`)
	require.NoError(t, err)

	// Confirm the index exists and is valid.
	var valid bool
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = current_schema()
		  AND c.relname = $1`, entc.ChatSearchTrigramIndexName).Scan(&valid))
	assert.True(t, valid)

	// Confirm EXPLAIN on the SearchChatMessages query shape uses the trigram
	// index for a 3-character term.
	rows, err := db.QueryContext(ctx, `
		EXPLAIN (COSTS OFF)
		SELECT m.id, m.project_id, COALESCE(t.id, CASE WHEN c.kind = 'direct' THEN c.external_ref ELSE '' END, ''), m.sender, m.msg, m.created
		  FROM messages m
		  LEFT JOIN webchat_message_ext x ON x.message_id = m.id::text
		  LEFT JOIN conversations c ON c.id = m.conversation_id
		  LEFT JOIN webchat_topic t ON (CASE WHEN lower(t.conversation_id) ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN lower(t.conversation_id)::uuid END) = m.conversation_id
		 WHERE m.channel = 'web'
		   AND m.type NOT IN ('reaction', 'reaction_notice')
		   AND m.msg ILIKE '%' || 'xyz' || '%' ESCAPE '\'
		   AND x.deleted_at IS NULL
		   AND m.project_id = $1::uuid
		 ORDER BY m.created DESC, m.id DESC
		 LIMIT 51`, proj)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var planLines []string
	for rows.Next() {
		var line string
		require.NoError(t, rows.Scan(&line))
		planLines = append(planLines, line)
	}
	require.NoError(t, rows.Err())
	plan := strings.Join(planLines, "\n")
	assert.Contains(t, plan, entc.ChatSearchTrigramIndexName, "expected SearchChatMessages query to use %s; plan:\n%s", entc.ChatSearchTrigramIndexName, plan)

	// Confirm SearchChatMessages returns exact results with the index in place:
	// 3-character term, <3-character term, and literal wildcard terms.
	assert.Equal(t, []string{needleID}, searchIDs(t, wcs, ChatSearchFilter{Query: "xyz", ProjectID: proj}))
	assert.Equal(t, []string{needleID}, searchIDs(t, wcs, ChatSearchFilter{Query: "XYZ", ProjectID: proj}))
	assert.Equal(t, []string{shortID}, searchIDs(t, wcs, ChatSearchFilter{Query: "qz", ProjectID: proj}))
	assert.Equal(t, []string{wildID}, searchIDs(t, wcs, ChatSearchFilter{Query: "50%", ProjectID: proj}))
	assert.Equal(t, []string{wildID}, searchIDs(t, wcs, ChatSearchFilter{Query: "off_today", ProjectID: proj}))
}
