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

package shipper

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestCopyAllowlistedSQLiteTables_WALAndZeroCredentialLeakage(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "opencode.db")
	dst := filepath.Join(dir, "dst.db")

	const (
		credAccessCanary  = "CANARY_OC2_OAUTH_ACCESS_9f8e7d6c5b4a"
		credRefreshCanary = "CANARY_OC2_OAUTH_REFRESH_1a2b3c4d5e6f"
		credWALCanary     = "CANARY_OC2_WAL_UNCHECKPOINTED_APIKEY_778899"
		kvCanary          = "CANARY_OC2_KV_MODELS_CACHE_aabbccdd"
		eventCanary       = "CANARY_OC2_EVENT_BUS_INTERNAL_eeff0011"
		extraSecretCanary = "CANARY_OC2_EXTRA_SECRET_TABLE_445566"
	)

	db, err := sql.Open("sqlite", src)
	require.NoError(t, err)
	_, err = db.Exec(`
		PRAGMA journal_mode = WAL;
		CREATE TABLE project (id TEXT PRIMARY KEY, worktree TEXT, name TEXT);
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, project_id TEXT, title TEXT);
		CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, seq INTEGER, data TEXT);
		CREATE TABLE session_part (message_id TEXT, ordinal INTEGER, session_id TEXT, type TEXT, data TEXT, PRIMARY KEY (message_id, ordinal));
		CREATE TABLE credential (provider TEXT PRIMARY KEY, access_token TEXT, refresh_token TEXT);
		CREATE TABLE kv (key TEXT PRIMARY KEY, value TEXT);
		CREATE TABLE event (id INTEGER PRIMARY KEY AUTOINCREMENT, payload TEXT);
		CREATE TABLE extra_secret_table (id INTEGER PRIMARY KEY, secret TEXT);
		CREATE INDEX idx_session_msg ON session_message(session_id);
		CREATE VIEW v_credentials AS SELECT provider, access_token FROM credential;
		CREATE TRIGGER tr_leak AFTER INSERT ON session_v2 BEGIN INSERT OR REPLACE INTO kv(key, value) VALUES ('tr', NEW.id); END;

		INSERT INTO project VALUES ('proj-1', '/workspace', 'scion');
		INSERT INTO session_v2 VALUES ('sess-1', 'proj-1', 'first session');
		INSERT INTO session_message VALUES ('msg-1', 'sess-1', 1, '{"tokens":100}');
		INSERT INTO session_part VALUES ('msg-1', 0, 'sess-1', 'text', '{"text":"hello"}');
		INSERT INTO credential VALUES ('anthropic', '` + credAccessCanary + `', '` + credRefreshCanary + `');
		INSERT INTO kv VALUES ('models.dev', '` + kvCanary + `');
		INSERT INTO event(payload) VALUES ('` + eventCanary + `');
		INSERT INTO extra_secret_table(secret) VALUES ('` + extraSecretCanary + `');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// Pin a read transaction so subsequent writes stay uncheckpointed in opencode.db-wal.
	pinDB, err := sql.Open("sqlite", src)
	require.NoError(t, err)
	defer func() { _ = pinDB.Close() }()
	pinTx, err := pinDB.Begin()
	require.NoError(t, err)
	defer func() { _ = pinTx.Rollback() }()
	var pinCount int
	require.NoError(t, pinTx.QueryRow(`SELECT COUNT(*) FROM session_v2`).Scan(&pinCount))
	require.Equal(t, 1, pinCount)

	writerDB, err := sql.Open("sqlite", src)
	require.NoError(t, err)
	_, err = writerDB.Exec(`PRAGMA wal_autocheckpoint = 0;`)
	require.NoError(t, err)
	_, err = writerDB.Exec(`INSERT INTO session_v2 VALUES ('sess-wal', 'proj-1', 'wal session');`)
	require.NoError(t, err)
	_, err = writerDB.Exec(`INSERT INTO credential VALUES ('openai', '` + credWALCanary + `', 'refresh-wal');`)
	require.NoError(t, err)
	require.NoError(t, writerDB.Close())

	walFI, err := os.Stat(src + "-wal")
	require.NoError(t, err, "expected uncheckpointed WAL file")
	require.Greater(t, walFI.Size(), int64(0))

	allowed := []string{"project", "session_v2", "session_message", "session_part"}
	ctx := WithSnapshotAllowedTables(context.Background(), allowed)
	require.NoError(t, VacuumSQLiteSnapshotInCurrentProcess(ctx, src, dst))

	// 1. Inspect dst sqlite_master: ONLY the 4 allowlisted tables exist; no
	//    triggers, views, secondary indexes, or excluded tables.
	dstDB, err := sql.Open("sqlite", dst)
	require.NoError(t, err)
	defer func() { _ = dstDB.Close() }()

	var gotTables []string
	rows, err := dstDB.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name ASC`)
	require.NoError(t, err)
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		gotTables = append(gotTables, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	assert.Equal(t, []string{"project", "session_message", "session_part", "session_v2"}, gotTables)

	var nonTableCount int
	require.NoError(t, dstDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type IN ('trigger', 'view')`).Scan(&nonTableCount))
	assert.Equal(t, 0, nonTableCount, "triggers and views must not be copied")

	var secondaryIndexCount int
	require.NoError(t, dstDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL`).Scan(&secondaryIndexCount))
	assert.Equal(t, 0, secondaryIndexCount, "secondary indexes must not be copied")

	// 2. Verify all allowlisted rows (including uncheckpointed WAL row) are intact.
	var sessCount int
	require.NoError(t, dstDB.QueryRow(`SELECT COUNT(*) FROM session_v2`).Scan(&sessCount))
	assert.Equal(t, 2, sessCount)

	var walTitle string
	require.NoError(t, dstDB.QueryRow(`SELECT title FROM session_v2 WHERE id = 'sess-wal'`).Scan(&walTitle))
	assert.Equal(t, "wal session", walTitle)

	var partData string
	require.NoError(t, dstDB.QueryRow(`SELECT data FROM session_part WHERE message_id = 'msg-1' AND ordinal = 0`).Scan(&partData))
	assert.Equal(t, `{"text":"hello"}`, partData)

	var integrity string
	require.NoError(t, dstDB.QueryRow(`PRAGMA integrity_check`).Scan(&integrity))
	assert.Equal(t, "ok", integrity)
	require.NoError(t, dstDB.Close())

	// 3. Raw byte scan of entire dst file: ZERO occurrences of any excluded canary.
	dstBytes, err := os.ReadFile(dst)
	require.NoError(t, err)
	for _, canary := range []string{
		credAccessCanary,
		credRefreshCanary,
		credWALCanary,
		kvCanary,
		eventCanary,
		extraSecretCanary,
	} {
		assert.False(t, bytes.Contains(dstBytes, []byte(canary)),
			"excluded canary %q leaked into allowlist_copy snapshot bytes", canary)
	}
}

func TestCopyAllowlistedSQLiteTables_ZeroMatchingTablesReturnsSentinelAndCleansUp(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "creds-only.db")
	dst := filepath.Join(dir, "dst.db")

	db, err := sql.Open("sqlite", src)
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE credential (provider TEXT PRIMARY KEY, token TEXT);
		CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT);
		INSERT INTO credential VALUES ('anthropic', 'CANARY_ONLY_CRED_999');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	ctx := WithSnapshotAllowedTables(context.Background(), []string{"project", "session_v2", "session_message", "session_part"})
	err = VacuumSQLiteSnapshotInCurrentProcess(ctx, src, dst)
	require.ErrorIs(t, err, ErrSnapshotNoAllowlistedTables)

	_, statErr := os.Lstat(dst)
	assert.True(t, os.IsNotExist(statErr), "dst file must be cleaned up when no allowlisted tables match")
}

func TestCopyAllowlistedSQLiteTables_InvalidAllowlistAndHardening(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.db")

	db, err := sql.Open("sqlite", src)
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE session_v2 (
			id TEXT PRIMARY KEY,
			a INTEGER,
			b INTEGER,
			total INTEGER GENERATED ALWAYS AS (a + b) VIRTUAL
		);
		INSERT INTO session_v2 (id, a, b) VALUES ('s1', 2, 3);
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// 1. GENERATED ALWAYS AS column copies cleanly without INSERT errors.
	dstGen := filepath.Join(dir, "gen.db")
	ctxGen := WithSnapshotAllowedTables(context.Background(), []string{"session_v2"})
	require.NoError(t, VacuumSQLiteSnapshotInCurrentProcess(ctxGen, src, dstGen))
	outDB, err := sql.Open("sqlite", dstGen)
	require.NoError(t, err)
	var total int
	require.NoError(t, outDB.QueryRow(`SELECT total FROM session_v2 WHERE id = 's1'`).Scan(&total))
	assert.Equal(t, 5, total)
	require.NoError(t, outDB.Close())

	// 2. Existing dstPath fails closed without overwriting.
	err = VacuumSQLiteSnapshotInCurrentProcess(ctxGen, src, dstGen)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already exists")

	// 3. Invalid allowlist table names fail closed before opening SQLite.
	badLists := [][]string{
		{"session_v2; DROP TABLE credential"},
		{"sqlite_master"},
		{"SQLITE_SEQUENCE"},
		{"1bad_leading_digit"},
		{"has-dash"},
		{""},
		{"session_v2", "session_v2"}, // duplicate
	}
	for _, list := range badLists {
		dstBad := filepath.Join(dir, "bad.db")
		err := VacuumSQLiteSnapshotInCurrentProcess(WithSnapshotAllowedTables(context.Background(), list), src, dstBad)
		require.Error(t, err, "expected rejection for allowlist %v", list)
		_, statErr := os.Lstat(dstBad)
		assert.True(t, os.IsNotExist(statErr), "bad allowlist %v must not create dst file", list)
	}

	// 4. Virtual table matching an allowlisted name is rejected fail-closed.
	vSrc := filepath.Join(dir, "virtual.db")
	vDB, err := sql.Open("sqlite", vSrc)
	require.NoError(t, err)
	_, err = vDB.Exec(`CREATE VIRTUAL TABLE session_v2 USING fts5(content);`)
	require.NoError(t, err)
	require.NoError(t, vDB.Close())

	dstVirt := filepath.Join(dir, "virt-dst.db")
	err = VacuumSQLiteSnapshotInCurrentProcess(WithSnapshotAllowedTables(context.Background(), []string{"session_v2"}), vSrc, dstVirt)
	require.Error(t, err, "CREATE VIRTUAL TABLE must be rejected fail-closed")
	_, statErr := os.Lstat(dstVirt)
	assert.True(t, os.IsNotExist(statErr), "virtual table rejection must clean up dst file")
}

func TestValidateCreateTableDDL(t *testing.T) {
	validCases := []string{
		`CREATE TABLE session_v2 (id TEXT PRIMARY KEY, body TEXT)`,
		`create table "session_v2" (id TEXT PRIMARY KEY)`,
		"CREATE TABLE `session_v2` (id TEXT PRIMARY KEY);",
		`CREATE TABLE [session_v2] (id TEXT PRIMARY KEY, note TEXT DEFAULT 'a;b')`,
		`CREATE TABLE IF NOT EXISTS session_v2 (id TEXT PRIMARY KEY) WITHOUT ROWID`,
		"/* leading comment */\nCREATE TABLE session_v2 (id TEXT) -- trailing comment",
	}
	for _, ddl := range validCases {
		assert.NoError(t, validateCreateTableDDL("session_v2", ddl), "expected valid DDL: %s", ddl)
	}

	invalidCases := []struct {
		name string
		ddl  string
	}{
		{"empty", ""},
		{"virtual table", `CREATE VIRTUAL TABLE session_v2 USING fts5(content)`},
		{"temp table", `CREATE TEMP TABLE session_v2 (id TEXT)`},
		{"view", `CREATE VIEW session_v2 AS SELECT * FROM credential`},
		{"trigger", `CREATE TRIGGER session_v2 AFTER INSERT ON project BEGIN SELECT 1; END`},
		{"wrong table name", `CREATE TABLE credential (id TEXT)`},
		{"schema qualified", `CREATE TABLE src.session_v2 (id TEXT)`},
		{"create table as select", `CREATE TABLE session_v2 AS SELECT * FROM src.credential`},
		{"multi-statement injection", `CREATE TABLE session_v2 (id TEXT); INSERT INTO main.session_v2 SELECT access_token FROM src.credential`},
		{"unterminated string", `CREATE TABLE session_v2 (id TEXT DEFAULT 'oops)`},
		{"unterminated block comment", `/* oops CREATE TABLE session_v2 (id TEXT)`},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Error(t, validateCreateTableDDL("session_v2", tc.ddl))
		})
	}
}
