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

package entc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	// trigramAdvisoryLockTimeout bounds acquiring/releasing the session-level
	// advisory lock and resetting session GUCs on the dedicated build connection.
	trigramAdvisoryLockTimeout = 5 * time.Second
)

// ChatSearchTrigramIndexName is the PostgreSQL GIN trigram index on
// messages.msg (WHERE channel = 'web') that accelerates web chat substring
// searches of 3 or more characters (ptone/scion#7587).
const ChatSearchTrigramIndexName = "idx_messages_web_msg_trgm"

// TrigramIndexStatus describes the outcome of EnsureChatSearchTrigramIndex.
type TrigramIndexStatus string

const (
	// TrigramIndexReady means the valid trigram index was already present.
	TrigramIndexReady TrigramIndexStatus = "ready"
	// TrigramIndexCreated means the trigram index was newly created.
	TrigramIndexCreated TrigramIndexStatus = "created"
	// TrigramIndexRebuilt means an invalid index left by an interrupted
	// CONCURRENTLY build was dropped and rebuilt cleanly.
	TrigramIndexRebuilt TrigramIndexStatus = "rebuilt"
	// TrigramIndexSkippedDialect means the database is not PostgreSQL (e.g. SQLite).
	TrigramIndexSkippedDialect TrigramIndexStatus = "skipped_dialect"
	// TrigramIndexSkippedNoTable means the messages table does not exist in current_schema().
	TrigramIndexSkippedNoTable TrigramIndexStatus = "skipped_no_table"
	// TrigramIndexSkippedNoExtension means pg_trgm is not installed and could
	// not be enabled (e.g. insufficient privileges); search keeps its bounded fallback.
	TrigramIndexSkippedNoExtension TrigramIndexStatus = "skipped_no_extension"
	// TrigramIndexSkippedLockHeld means another replica already holds the
	// advisory lock for the trigram index build.
	TrigramIndexSkippedLockHeld TrigramIndexStatus = "skipped_lock_held"
)

// EnsureChatSearchTrigramIndex ensures the PostgreSQL pg_trgm extension is
// enabled (when permitted) and creates ChatSearchTrigramIndexName using
// CREATE INDEX CONCURRENTLY outside any transaction so live writes to messages
// are not blocked (ptone/scion#7587).
//
// Behaviour:
//   - Non-Postgres dialects (e.g. SQLite): immediate no-op returning
//     (TrigramIndexSkippedDialect, nil).
//   - Missing messages table in current_schema(): no-op returning
//     (TrigramIndexSkippedNoTable, nil).
//   - Index already exists and is valid (pg_index.indisvalid = true): no-op
//     returning (TrigramIndexReady, nil).
//   - Index exists but is invalid (indisvalid = false, left by an interrupted
//     CONCURRENTLY build): drops it with DROP INDEX CONCURRENTLY IF EXISTS and
//     rebuilds it, returning (TrigramIndexRebuilt, nil).
//   - pg_trgm is not installed and CREATE EXTENSION IF NOT EXISTS pg_trgm is
//     rejected by PostgreSQL (e.g. insufficient privileges on a restricted
//     role): logs one warning and returns (TrigramIndexSkippedNoExtension, nil)
//     so startup is never blocked and chat search keeps its bounded fallback.
func EnsureChatSearchTrigramIndex(ctx context.Context, db *sql.DB, dialectName string, logger *slog.Logger) (TrigramIndexStatus, error) {
	return ensureChatSearchTrigramIndex(ctx, db, dialectName, 0, false, logger)
}

// EnsureChatSearchTrigramIndexWithAdvisoryLock behaves like
// EnsureChatSearchTrigramIndex, but acquires PostgreSQL session advisory lock
// lockKey on the SAME dedicated *sql.Conn used for the index build so the
// background builder holds only one pool connection for the entire build.
// If another replica holds lockKey, it returns (TrigramIndexSkippedLockHeld, nil).
func EnsureChatSearchTrigramIndexWithAdvisoryLock(ctx context.Context, db *sql.DB, dialectName string, lockKey int64, logger *slog.Logger) (TrigramIndexStatus, error) {
	return ensureChatSearchTrigramIndex(ctx, db, dialectName, lockKey, true, logger)
}

func ensureChatSearchTrigramIndex(ctx context.Context, db *sql.DB, dialectName string, lockKey int64, withLock bool, logger *slog.Logger) (TrigramIndexStatus, error) {
	if !isPostgresDialect(dialectName) {
		return TrigramIndexSkippedDialect, nil
	}
	if db == nil {
		return "", errors.New("ensure chat search trigram index: db is nil")
	}
	if logger == nil {
		logger = slog.Default()
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		return "", fmt.Errorf("acquire connection for trigram index: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if withLock {
		acquireCtx, cancelAcquire := context.WithTimeout(ctx, trigramAdvisoryLockTimeout)
		var acquired bool
		lockErr := conn.QueryRowContext(acquireCtx, `SELECT pg_try_advisory_lock($1)`, lockKey).Scan(&acquired)
		cancelAcquire()
		if lockErr != nil {
			return "", fmt.Errorf("acquire trigram index advisory lock: %w", lockErr)
		}
		if !acquired {
			return TrigramIndexSkippedLockHeld, nil
		}
		defer func() {
			unlockCtx, cancelUnlock := context.WithTimeout(context.Background(), trigramAdvisoryLockTimeout)
			defer cancelUnlock()
			_, _ = conn.ExecContext(unlockCtx, `SELECT pg_advisory_unlock($1)`, lockKey)
		}()
	}

	var currentSchema sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&currentSchema); err != nil {
		return "", fmt.Errorf("resolve current schema: %w", err)
	}
	if !currentSchema.Valid || currentSchema.String == "" {
		return "", errors.New("resolve current schema: current_schema() is NULL")
	}
	schemaName := currentSchema.String

	// Skip cleanly if the messages table has not been created in this schema yet.
	var hasMessages bool
	if err := conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1
			  AND c.relname = 'messages'
			  AND c.relkind IN ('r', 'p')
		)`, schemaName).Scan(&hasMessages); err != nil {
		return "", fmt.Errorf("check messages table existence: %w", err)
	}
	if !hasMessages {
		return TrigramIndexSkippedNoTable, nil
	}

	// Fast path: check whether the index already exists and whether it is valid.
	exists, valid, err := lookupPostgresIndexState(ctx, conn, schemaName, ChatSearchTrigramIndexName)
	if err != nil {
		return "", fmt.Errorf("inspect trigram index state: %w", err)
	}
	if exists && valid {
		return TrigramIndexReady, nil
	}

	// Resolve pg_trgm's schema, installing the extension if it is absent and
	// this role is permitted to do so.
	extSchema, ok, err := ensurePgTrgmExtension(ctx, conn, logger)
	if err != nil {
		return "", err
	}
	if !ok {
		return TrigramIndexSkippedNoExtension, nil
	}

	rebuilt, err := runTrigramIndexDDL(ctx, conn, schemaName, extSchema, exists && !valid, logger)
	if err != nil {
		// If a concurrent replica raced and created the index, verify it is
		// valid before treating 42P07 ("relation already exists") as ready.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P07" {
			nowExists, nowValid, checkErr := lookupPostgresIndexState(ctx, conn, schemaName, ChatSearchTrigramIndexName)
			if checkErr == nil && nowExists && nowValid {
				return TrigramIndexReady, nil
			}
		}
		return "", err
	}

	if rebuilt {
		return TrigramIndexRebuilt, nil
	}
	return TrigramIndexCreated, nil
}

// runTrigramIndexDDL runs DROP INDEX CONCURRENTLY (when dropInvalid is true)
// and CREATE INDEX CONCURRENTLY on conn with session statement_timeout disabled
// for those two DDL statements only, restoring the session default via RESET
// statement_timeout (or discarding conn if RESET fails) before returning.
func runTrigramIndexDDL(ctx context.Context, conn *sql.Conn, schemaName, extSchema string, dropInvalid bool, logger *slog.Logger) (bool, error) {
	if _, err := conn.ExecContext(ctx, `SET statement_timeout = 0`); err != nil {
		return false, fmt.Errorf("disable statement_timeout for trigram index build: %w", err)
	}
	defer func() {
		resetCtx, cancel := context.WithTimeout(context.Background(), trigramAdvisoryLockTimeout)
		defer cancel()
		if _, resetErr := conn.ExecContext(resetCtx, `RESET statement_timeout`); resetErr != nil {
			// Discard the underlying driver connection so the pool never
			// reuses a session left with statement_timeout = 0.
			_ = conn.Raw(func(driverConn any) error {
				if c, ok := driverConn.(driver.Conn); ok {
					_ = c.Close()
				}
				return nil
			})
		}
	}()

	rebuilt := false
	if dropInvalid {
		logger.Warn("chat search: dropping invalid trigram index from an interrupted build before rebuilding",
			"index_name", ChatSearchTrigramIndexName,
			"schema", schemaName,
		)
		dropStmt := fmt.Sprintf(`DROP INDEX CONCURRENTLY IF EXISTS %s`,
			pgx.Identifier{schemaName, ChatSearchTrigramIndexName}.Sanitize())
		if _, err := conn.ExecContext(ctx, dropStmt); err != nil {
			return false, fmt.Errorf("drop invalid trigram index %s: %w", ChatSearchTrigramIndexName, err)
		}
		rebuilt = true
	}

	// Build the partial GIN trigram index concurrently (outside a transaction)
	// so live inserts/updates on messages are not blocked. Qualify gin_trgm_ops
	// with pg_trgm's installed schema so this works even when search_path omits
	// public.
	createStmt := fmt.Sprintf(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON %s USING gin (msg %s.gin_trgm_ops) WHERE channel = 'web'`,
		pgx.Identifier{ChatSearchTrigramIndexName}.Sanitize(),
		pgx.Identifier{schemaName, "messages"}.Sanitize(),
		pgx.Identifier{extSchema}.Sanitize(),
	)
	if _, err := conn.ExecContext(ctx, createStmt); err != nil {
		return rebuilt, fmt.Errorf("create trigram index %s: %w", ChatSearchTrigramIndexName, err)
	}
	return rebuilt, nil
}

func isPostgresDialect(dialectName string) bool {
	switch strings.ToLower(strings.TrimSpace(dialectName)) {
	case dialect.Postgres, "pgx", "postgresql":
		return true
	default:
		return false
	}
}

func lookupPostgresIndexState(ctx context.Context, conn *sql.Conn, schemaName, indexName string) (exists bool, valid bool, err error) {
	err = conn.QueryRowContext(ctx, `
		SELECT i.indisvalid
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_index i ON i.indexrelid = c.oid
		WHERE n.nspname = $1
		  AND c.relname = $2`, schemaName, indexName).Scan(&valid)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, valid, nil
}

func lookupPgTrgmSchema(ctx context.Context, conn *sql.Conn) (string, bool, error) {
	var extSchema string
	err := conn.QueryRowContext(ctx, `
		SELECT n.nspname
		FROM pg_extension e
		JOIN pg_namespace n ON n.oid = e.extnamespace
		WHERE e.extname = 'pg_trgm'`).Scan(&extSchema)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return extSchema, true, nil
}

func ensurePgTrgmExtension(ctx context.Context, conn *sql.Conn, logger *slog.Logger) (string, bool, error) {
	if extSchema, ok, err := lookupPgTrgmSchema(ctx, conn); err != nil {
		return "", false, fmt.Errorf("check pg_trgm extension: %w", err)
	} else if ok {
		return extSchema, true, nil
	}

	if _, err := conn.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS pg_trgm`); err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			logger.Warn("chat search: unable to enable pg_trgm extension; falling back to bounded sequential search",
				"sqlstate", pgErr.Code,
				"error", err,
			)
			return "", false, nil
		}
		return "", false, fmt.Errorf("enable pg_trgm extension: %w", err)
	}

	extSchema, ok, err := lookupPgTrgmSchema(ctx, conn)
	if err != nil {
		return "", false, fmt.Errorf("lookup pg_trgm extension schema after install: %w", err)
	}
	if !ok {
		logger.Warn("chat search: pg_trgm extension not visible after install; falling back to bounded sequential search")
		return "", false, nil
	}
	return extSchema, true, nil
}
