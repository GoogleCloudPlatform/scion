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

//go:build integration

package entc_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requirePostgresTestURL(t *testing.T) string {
	t.Helper()
	baseDSN := os.Getenv("SCION_TEST_POSTGRES_URL")
	if baseDSN == "" {
		baseDSN = os.Getenv("SCION_PG_TEST_DSN")
	}
	if baseDSN == "" {
		t.Skip("SCION_TEST_POSTGRES_URL (or SCION_PG_TEST_DSN) not set; skipping Postgres integration test")
	}
	return baseDSN
}

func TestEnsureChatSearchTrigramIndex_Postgres(t *testing.T) {
	baseDSN := requirePostgresTestURL(t)
	ctx := context.Background()

	dsn := newIsolatedPostgresSchema(t, baseDSN)
	client, err := entc.OpenPostgres(dsn, entc.PoolConfig{MaxOpenConns: 5})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	// Before AutoMigrate, messages table does not exist: safe no-op.
	db := entc.SQLDB(client.Driver())
	require.NotNil(t, db)
	status, err := entc.EnsureChatSearchTrigramIndex(ctx, db, dialect.Postgres, nil)
	require.NoError(t, err)
	assert.Equal(t, entc.TrigramIndexSkippedNoTable, status)

	// Migrate schema, then build the trigram index.
	require.NoError(t, entc.AutoMigrate(ctx, client))

	status, err = entc.EnsureChatSearchTrigramIndex(ctx, db, dialect.Postgres, nil)
	require.NoError(t, err)
	assert.Equal(t, entc.TrigramIndexCreated, status)

	// Confirm the index exists, is valid, uses gin + gin_trgm_ops, and has WHERE channel = 'web'.
	var (
		valid    bool
		indexDef string
	)
	err = db.QueryRowContext(ctx, `
		SELECT i.indisvalid, pg_get_indexdef(i.indexrelid)
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = current_schema()
		  AND c.relname = $1`, entc.ChatSearchTrigramIndexName).Scan(&valid, &indexDef)
	require.NoError(t, err)
	assert.True(t, valid, "index must be valid")
	assert.Contains(t, indexDef, "USING gin")
	assert.Contains(t, indexDef, "gin_trgm_ops")
	assert.Contains(t, indexDef, "channel")
	assert.Contains(t, indexDef, "'web'")

	// Idempotency: applying a second time is a no-op returning TrigramIndexReady.
	status, err = entc.EnsureChatSearchTrigramIndex(ctx, db, dialect.Postgres, nil)
	require.NoError(t, err)
	assert.Equal(t, entc.TrigramIndexReady, status)

	// Ent AutoMigrate compatibility: a subsequent schema diff plans zero changes
	// and AutoMigrate preserves the valid trigram index.
	var plan bytes.Buffer
	require.NoError(t, client.Schema.WriteTo(ctx, &plan, entc.AutoMigrateOptionsForTest(dialect.Postgres)...))
	assert.Empty(t, plan.String(), "trigram index must not cause Ent AutoMigrate drift")
	require.NoError(t, entc.AutoMigrate(ctx, client))

	err = db.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = current_schema()
		  AND c.relname = $1`, entc.ChatSearchTrigramIndexName).Scan(&valid)
	require.NoError(t, err)
	assert.True(t, valid, "AutoMigrate must keep trigram index valid")

	// EXPLAIN check: populate messages and confirm Postgres uses the index for
	// the exact SearchChatMessages predicate with a 3-character term (both
	// custom plan and force_generic_plan for warm pgx prepared statements).
	t.Run("explain_uses_index_for_3char_term", func(t *testing.T) {
		projID := uuid.New()
		_, err := db.ExecContext(ctx, `
			INSERT INTO messages (id, project_id, sender, recipient, msg, type, channel, created)
			SELECT
				gen_random_uuid(),
				$1,
				'user:a',
				'agent:b',
				CASE WHEN g = 2500 THEN 'special xyz deployment note'
				     ELSE 'ordinary chatter message number ' || g || ' padding text' END,
				'chat',
				CASE WHEN g % 5 = 0 THEN 'agent' ELSE 'web' END,
				NOW() - (g || ' seconds')::interval
			FROM generate_series(1, 5000) g`, projID)
		require.NoError(t, err)
		// VACUUM ANALYZE flushes GIN's fastupdate pending list into the main
		// posting tree and updates planner statistics, matching steady-state
		// Postgres after autovacuum.
		_, err = db.ExecContext(ctx, `VACUUM ANALYZE messages`)
		require.NoError(t, err)

		for _, mode := range []string{"auto", "force_generic_plan"} {
			t.Run("plan_cache_mode_"+mode, func(t *testing.T) {
				conn, err := db.Conn(ctx)
				require.NoError(t, err)
				defer func() { _ = conn.Close() }()

				_, err = conn.ExecContext(ctx, "SET plan_cache_mode = "+mode)
				require.NoError(t, err)
				stmtName := "chat_search_plan_" + mode
				_, err = conn.ExecContext(ctx, fmt.Sprintf(`
					PREPARE %s (text, uuid) AS
					SELECT m.id
					FROM messages m
					WHERE m.channel = 'web'
					  AND m.type NOT IN ('reaction', 'reaction_notice')
					  AND m.msg ILIKE '%%' || $1 || '%%' ESCAPE '\'
					  AND m.project_id = $2
					ORDER BY m.created DESC, m.id DESC
					LIMIT 51`, stmtName))
				require.NoError(t, err)
				defer func() { _, _ = conn.ExecContext(ctx, "DEALLOCATE "+stmtName) }()

				rows, err := conn.QueryContext(ctx, fmt.Sprintf(`EXPLAIN (COSTS OFF) EXECUTE %s ('xyz', '%s'::uuid)`, stmtName, projID.String()))
				require.NoError(t, err)
				defer func() { _ = rows.Close() }()

				var lines []string
				for rows.Next() {
					var line string
					require.NoError(t, rows.Scan(&line))
					lines = append(lines, line)
				}
				require.NoError(t, rows.Err())
				planText := strings.Join(lines, "\n")
				assert.Contains(t, planText, entc.ChatSearchTrigramIndexName,
					"expected Postgres to use %s under plan_cache_mode=%s; got plan:\n%s",
					entc.ChatSearchTrigramIndexName, mode, planText)
			})
		}
	})

	// Recovery from an interrupted CONCURRENTLY build (indisvalid = false).
	t.Run("recovers_from_invalid_index", func(t *testing.T) {
		_, err := db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %s`, entc.ChatSearchTrigramIndexName))
		require.NoError(t, err)

		// Hold an open transaction snapshot on messages so CREATE INDEX CONCURRENTLY
		// creates the catalog entry (indisvalid = false) in phase 1 and blocks in
		// phase 2 until its statement_timeout cancels it.
		blockerStarted := make(chan struct{})
		releaseBlocker := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, txErr := db.BeginTx(ctx, nil)
			if txErr != nil {
				return
			}
			defer func() { _ = tx.Rollback() }()
			var cnt int
			_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&cnt)
			close(blockerStarted)
			<-releaseBlocker
		}()
		<-blockerStarted

		var extSchema string
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT n.nspname
			FROM pg_extension e
			JOIN pg_namespace n ON n.oid = e.extnamespace
			WHERE e.extname = 'pg_trgm'`).Scan(&extSchema))

		conn, err := db.Conn(ctx)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, `SET statement_timeout = '250ms'`)
		require.NoError(t, err)
		_, buildErr := conn.ExecContext(ctx, fmt.Sprintf(
			`CREATE INDEX CONCURRENTLY %s ON messages USING gin (msg "%s".gin_trgm_ops) WHERE channel = 'web'`,
			entc.ChatSearchTrigramIndexName, extSchema))
		_, _ = conn.ExecContext(ctx, `RESET statement_timeout`)
		_ = conn.Close()
		close(releaseBlocker)
		wg.Wait()
		require.Error(t, buildErr, "expected timed-out concurrent index build to fail")

		var isValid bool
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT i.indisvalid
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_index i ON i.indexrelid = c.oid
			WHERE n.nspname = current_schema()
			  AND c.relname = $1`, entc.ChatSearchTrigramIndexName).Scan(&isValid))
		require.False(t, isValid, "interrupted build must leave an invalid index")

		// EnsureChatSearchTrigramIndex must drop the invalid index and rebuild it.
		status, err := entc.EnsureChatSearchTrigramIndex(ctx, db, dialect.Postgres, nil)
		require.NoError(t, err)
		assert.Equal(t, entc.TrigramIndexRebuilt, status)

		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT i.indisvalid
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_index i ON i.indexrelid = c.oid
			WHERE n.nspname = current_schema()
			  AND c.relname = $1`, entc.ChatSearchTrigramIndexName).Scan(&isValid))
		assert.True(t, isValid, "rebuilt index must be valid")
	})

	// Concurrent inserts during index build do not block.
	t.Run("does_not_block_concurrent_inserts", func(t *testing.T) {
		_, err := db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %s`, entc.ChatSearchTrigramIndexName))
		require.NoError(t, err)

		projID := uuid.New()
		stopWrites := make(chan struct{})
		writeErrCh := make(chan error, 1)
		maxLatencyCh := make(chan time.Duration, 1)
		go func() {
			var maxLat time.Duration
			for i := 0; ; i++ {
				select {
				case <-stopWrites:
					maxLatencyCh <- maxLat
					writeErrCh <- nil
					return
				default:
				}
				start := time.Now()
				_, wErr := db.ExecContext(ctx, `
					INSERT INTO messages (id, project_id, sender, recipient, msg, type, channel, created)
					VALUES ($1, $2, 'user:w', 'agent:b', $3, 'chat', 'web', NOW())`,
					uuid.New(), projID, fmt.Sprintf("concurrent write %d", i))
				lat := time.Since(start)
				if lat > maxLat {
					maxLat = lat
				}
				if wErr != nil {
					maxLatencyCh <- maxLat
					writeErrCh <- wErr
					return
				}
			}
		}()

		status, err := entc.EnsureChatSearchTrigramIndex(ctx, db, dialect.Postgres, nil)
		close(stopWrites)
		require.NoError(t, err)
		assert.Equal(t, entc.TrigramIndexCreated, status)
		require.NoError(t, <-writeErrCh)
		maxLat := <-maxLatencyCh
		t.Logf("max concurrent insert latency during CONCURRENTLY index build: %v", maxLat)
	})

	// M2 reproduction & regression test: a role- or DSN-level statement_timeout
	// must NOT cancel DROP INDEX CONCURRENTLY or CREATE INDEX CONCURRENTLY, and
	// statement_timeout must be restored on the session afterward.
	t.Run("statement_timeout_overridden_for_ddl_only", func(t *testing.T) {
		_, err := db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %s`, entc.ChatSearchTrigramIndexName))
		require.NoError(t, err)

		timeoutDSN, err := withQueryParam(dsn, "statement_timeout", "150")
		require.NoError(t, err)
		timeoutDB, err := sql.Open("pgx", timeoutDSN)
		require.NoError(t, err)
		defer func() { _ = timeoutDB.Close() }()
		timeoutDB.SetMaxOpenConns(2)

		// Verify the DSN actually enforces a 150ms statement_timeout.
		var gotTimeout string
		require.NoError(t, timeoutDB.QueryRowContext(ctx, `SHOW statement_timeout`).Scan(&gotTimeout))
		require.Equal(t, "150ms", gotTimeout)

		// Hold an open transaction on the separate db handle for 350ms so
		// CREATE INDEX CONCURRENTLY takes longer than the 150ms statement_timeout.
		blockerStarted := make(chan struct{})
		releaseBlocker := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, txErr := db.BeginTx(ctx, nil)
			if txErr != nil {
				return
			}
			defer func() { _ = tx.Rollback() }()
			var cnt int
			_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&cnt)
			close(blockerStarted)
			select {
			case <-releaseBlocker:
			case <-time.After(350 * time.Millisecond):
			}
		}()
		<-blockerStarted
		defer func() {
			select {
			case <-releaseBlocker:
			default:
				close(releaseBlocker)
			}
			wg.Wait()
		}()

		status, err := entc.EnsureChatSearchTrigramIndex(ctx, timeoutDB, dialect.Postgres, nil)
		require.NoError(t, err, "statement_timeout must not cancel CREATE INDEX CONCURRENTLY")
		assert.Equal(t, entc.TrigramIndexCreated, status)

		// Confirm statement_timeout was restored on the pooled connection.
		require.NoError(t, timeoutDB.QueryRowContext(ctx, `SHOW statement_timeout`).Scan(&gotTimeout))
		require.Equal(t, "150ms", gotTimeout, "statement_timeout must be restored after CREATE INDEX CONCURRENTLY")

		// Also verify DROP INDEX CONCURRENTLY + rebuild succeeds under statement_timeout.
		_, err = db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %s`, entc.ChatSearchTrigramIndexName))
		require.NoError(t, err)

		// Leave an invalid index using a timed-out raw CREATE INDEX CONCURRENTLY.
		var extSchema string
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT n.nspname
			FROM pg_extension e
			JOIN pg_namespace n ON n.oid = e.extnamespace
			WHERE e.extname = 'pg_trgm'`).Scan(&extSchema))
		invBlockerStarted := make(chan struct{})
		invReleaseBlocker := make(chan struct{})
		var invWG sync.WaitGroup
		invWG.Add(1)
		go func() {
			defer invWG.Done()
			tx, txErr := db.BeginTx(ctx, nil)
			if txErr != nil {
				return
			}
			defer func() { _ = tx.Rollback() }()
			var cnt int
			_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&cnt)
			close(invBlockerStarted)
			<-invReleaseBlocker
		}()
		<-invBlockerStarted
		_, rawErr := timeoutDB.ExecContext(ctx, fmt.Sprintf(
			`CREATE INDEX CONCURRENTLY %s ON messages USING gin (msg "%s".gin_trgm_ops) WHERE channel = 'web'`,
			entc.ChatSearchTrigramIndexName, extSchema))
		close(invReleaseBlocker)
		invWG.Wait()
		require.Error(t, rawErr, "raw build without timeout override must fail under 150ms statement_timeout")

		// Hold a 350ms blocker again so DROP INDEX CONCURRENTLY exceeds 150ms.
		dropBlockerStarted := make(chan struct{})
		var dropWG sync.WaitGroup
		dropWG.Add(1)
		go func() {
			defer dropWG.Done()
			tx, txErr := db.BeginTx(ctx, nil)
			if txErr != nil {
				return
			}
			defer func() { _ = tx.Rollback() }()
			var cnt int
			_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&cnt)
			close(dropBlockerStarted)
			time.Sleep(350 * time.Millisecond)
		}()
		<-dropBlockerStarted

		status, err = entc.EnsureChatSearchTrigramIndex(ctx, timeoutDB, dialect.Postgres, nil)
		dropWG.Wait()
		require.NoError(t, err, "statement_timeout must not cancel DROP/CREATE INDEX CONCURRENTLY rebuild")
		assert.Equal(t, entc.TrigramIndexRebuilt, status)

		require.NoError(t, timeoutDB.QueryRowContext(ctx, `SHOW statement_timeout`).Scan(&gotTimeout))
		assert.Equal(t, "150ms", gotTimeout, "statement_timeout must be restored after rebuild")
	})

	// M1 regression test: advisory lock and index build share ONE dedicated
	// connection from the pool (InUse == 1, works even on a MaxOpenConns=1 pool),
	// concurrent callers skip cleanly while the lock is held, and the lock is
	// released when the build finishes.
	t.Run("single_connection_with_advisory_lock", func(t *testing.T) {
		_, err := db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %s`, entc.ChatSearchTrigramIndexName))
		require.NoError(t, err)

		const lockKey int64 = 0x5C100042
		poolDB, err := sql.Open("pgx", dsn)
		require.NoError(t, err)
		defer func() { _ = poolDB.Close() }()
		poolDB.SetMaxOpenConns(5)

		blockerStarted := make(chan struct{})
		releaseBlocker := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			tx, txErr := db.BeginTx(ctx, nil)
			if txErr != nil {
				return
			}
			defer func() { _ = tx.Rollback() }()
			var cnt int
			_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&cnt)
			close(blockerStarted)
			<-releaseBlocker
		}()
		<-blockerStarted

		type buildResult struct {
			status entc.TrigramIndexStatus
			err    error
		}
		done := make(chan buildResult, 1)
		go func() {
			st, bErr := entc.EnsureChatSearchTrigramIndexWithAdvisoryLock(ctx, poolDB, dialect.Postgres, lockKey, nil)
			done <- buildResult{status: st, err: bErr}
		}()

		// Wait until CREATE INDEX CONCURRENTLY is actively running in Postgres.
		require.Eventually(t, func() bool {
			var active bool
			qErr := db.QueryRowContext(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM pg_stat_progress_create_index p
					JOIN pg_class c ON c.oid = p.index_relid
					JOIN pg_namespace n ON n.oid = c.relnamespace
					WHERE n.nspname = current_schema()
					  AND c.relname = $1
				)`, entc.ChatSearchTrigramIndexName).Scan(&active)
			return qErr == nil && active
		}, 3*time.Second, 10*time.Millisecond, "expected CREATE INDEX CONCURRENTLY to appear in pg_stat_progress_create_index")

		// While the build is active, the pool must hold only 1 connection (lock + build combined).
		assert.Equal(t, 1, poolDB.Stats().InUse, "advisory lock + index build must hold exactly 1 pool connection")

		// A second replica attempting the same lock key must skip cleanly.
		skipCtx, cancelSkip := context.WithTimeout(ctx, 2*time.Second)
		skipStatus, skipErr := entc.EnsureChatSearchTrigramIndexWithAdvisoryLock(skipCtx, db, dialect.Postgres, lockKey, nil)
		cancelSkip()

		close(releaseBlocker)
		wg.Wait()
		res := <-done

		require.NoError(t, skipErr)
		assert.Equal(t, entc.TrigramIndexSkippedLockHeld, skipStatus)
		require.NoError(t, res.err)
		assert.Equal(t, entc.TrigramIndexCreated, res.status)
		assert.Equal(t, 0, poolDB.Stats().InUse, "build connection must be returned to the pool")

		// Confirm the advisory lock was released.
		var reacquired bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, lockKey).Scan(&reacquired))
		require.True(t, reacquired, "advisory lock must be released after build completes")
		_, _ = db.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, lockKey)

		// Also prove the build succeeds on a 1-connection pool (would deadlock if 2 connections were needed).
		_, err = db.ExecContext(ctx, fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %s`, entc.ChatSearchTrigramIndexName))
		require.NoError(t, err)
		oneConnDB, err := sql.Open("pgx", dsn)
		require.NoError(t, err)
		defer func() { _ = oneConnDB.Close() }()
		oneConnDB.SetMaxOpenConns(1)

		oneCtx, cancelOne := context.WithTimeout(ctx, 5*time.Second)
		defer cancelOne()
		oneStatus, oneErr := entc.EnsureChatSearchTrigramIndexWithAdvisoryLock(oneCtx, oneConnDB, dialect.Postgres, lockKey, nil)
		require.NoError(t, oneErr, "single-connection pool must not deadlock")
		assert.Equal(t, entc.TrigramIndexCreated, oneStatus)
	})
}

func TestEnsureChatSearchTrigramIndex_RestrictedRole_Postgres(t *testing.T) {
	baseDSN := requirePostgresTestURL(t)
	ctx := context.Background()

	adminDB, err := sql.Open("pgx", baseDSN)
	require.NoError(t, err)
	defer func() { _ = adminDB.Close() }()

	// Create a disposable database without pg_trgm and a non-superuser role
	// that owns a schema + messages table but cannot install extensions.
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	dbName := "trgm_restrict_" + suffix
	roleName := "trgm_role_" + suffix

	_, err = adminDB.ExecContext(ctx, fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD 'testpass'`, roleName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf(`DROP ROLE IF EXISTS %s`, roleName))
	})

	_, err = adminDB.ExecContext(ctx, fmt.Sprintf(`CREATE DATABASE %s`, dbName))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf(`DROP DATABASE IF EXISTS %s WITH (FORCE)`, dbName))
	})

	// Ensure pg_trgm is NOT installed in the fresh database (template1 might have it),
	// and grant the restricted role its own schema without database-level CREATE
	// privilege so CREATE EXTENSION pg_trgm is denied with SQLSTATE 42501.
	dbAdminDSN, err := withDatabaseName(baseDSN, dbName)
	require.NoError(t, err)
	dbAdmin, err := sql.Open("pgx", dbAdminDSN)
	require.NoError(t, err)
	defer func() { _ = dbAdmin.Close() }()
	_, err = dbAdmin.ExecContext(ctx, `DROP EXTENSION IF EXISTS pg_trgm CASCADE`)
	require.NoError(t, err)
	_, err = dbAdmin.ExecContext(ctx, fmt.Sprintf(`REVOKE CREATE ON DATABASE %s FROM PUBLIC`, dbName))
	require.NoError(t, err)
	_, err = dbAdmin.ExecContext(ctx, fmt.Sprintf(`CREATE SCHEMA app AUTHORIZATION %s`, roleName))
	require.NoError(t, err)
	_, err = dbAdmin.ExecContext(ctx, fmt.Sprintf(`ALTER ROLE %s IN DATABASE %s SET search_path = app, public`, roleName, dbName))
	require.NoError(t, err)

	roleDSN, err := withDatabaseAndUser(baseDSN, dbName, roleName, "testpass")
	require.NoError(t, err)
	roleDB, err := sql.Open("pgx", roleDSN)
	require.NoError(t, err)
	defer func() { _ = roleDB.Close() }()

	_, err = roleDB.ExecContext(ctx, `
		CREATE TABLE messages (
			id uuid PRIMARY KEY,
			project_id uuid NOT NULL,
			channel varchar NOT NULL DEFAULT 'web',
			msg varchar NOT NULL DEFAULT ''
		)`)
	require.NoError(t, err)

	// Capture log output to verify one warning is emitted when pg_trgm cannot be enabled.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	status, err := entc.EnsureChatSearchTrigramIndex(ctx, roleDB, dialect.Postgres, logger)
	require.NoError(t, err, "missing extension privilege must degrade gracefully, never fail startup")
	assert.Equal(t, entc.TrigramIndexSkippedNoExtension, status)
	assert.Contains(t, logBuf.String(), "pg_trgm")
	assert.Equal(t, 1, strings.Count(logBuf.String(), "level=WARN"), "must log exactly one warning")

	// Now have the superuser pre-install pg_trgm; the restricted role must
	// succeed in creating the index without needing CREATE EXTENSION privilege.
	_, err = dbAdmin.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`)
	require.NoError(t, err)

	status, err = entc.EnsureChatSearchTrigramIndex(ctx, roleDB, dialect.Postgres, logger)
	require.NoError(t, err)
	assert.Equal(t, entc.TrigramIndexCreated, status)
}

func withDatabaseName(dsn, dbName string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	u.Path = "/" + dbName
	return u.String(), nil
}

func withDatabaseAndUser(dsn, dbName, user, pass string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	u.Path = "/" + dbName
	u.User = url.UserPassword(user, pass)
	return u.String(), nil
}

func withQueryParam(dsn, key, val string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set(key, val)
	u.RawQuery = q.Encode()
	return u.String(), nil
}
