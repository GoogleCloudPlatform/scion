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

package entc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"modernc.org/sqlite"
)

// openSearchReaderFixture creates a file database through OpenSQLite (the
// hub's main handle, WAL mode) holding rows web messages, and opens the
// search reader on the same file. The main handle stays open, as in the hub.
func openSearchReaderFixture(t *testing.T, rows int) (main *sql.DB, reader *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub.db")
	dsn := "file:" + path + "?cache=shared"
	client, err := OpenSQLite(dsn, PoolConfig{MaxOpenConns: 1})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	main = sqliteDB(t, client)
	_, err = main.Exec(`CREATE TABLE messages (
		id TEXT PRIMARY KEY, channel TEXT NOT NULL, msg TEXT NOT NULL, created INTEGER NOT NULL)`)
	require.NoError(t, err)
	_, err = main.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
		INSERT INTO messages (id, channel, msg, created)
		SELECT printf('m%08d', i), 'web', hex(randomblob(60)), i FROM n`, rows)
	require.NoError(t, err)

	reader, err = OpenSQLiteSearchReader(dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	return main, reader
}

// slowSearchQuery cannot finish within the test's deadline at the fixture
// size: it tests a LIKE pattern that matches nothing against every pair of
// rows. If the driver does not interrupt the statement, the call runs for
// minutes.
const slowSearchQuery = `SELECT count(*) FROM messages a JOIN messages b ON b.id > a.id
	WHERE a.channel = 'web' AND (a.msg || b.msg) LIKE '%' || ? || '%' ESCAPE '\'`

// slowSearchProbeQuery is slowSearchQuery with a non-deterministic per-row
// scalar hook so the test can trigger deadline expiration deterministically
// after SQLite has started stepping the statement, without wall-clock races.
const slowSearchProbeQuery = `SELECT count(*) FROM messages a JOIN messages b ON b.id > a.id
	WHERE a.channel = 'web' AND test_search_step_probe(?, a.id) = 1 AND (a.msg || b.msg) LIKE '%' || ? || '%' ESCAPE '\'`

var (
	registerStepProbeOnce sync.Once
	registerStepProbeErr  error
	stepProbeSeq          atomic.Int64
	stepProbes            sync.Map // token string -> func()
)

func ensureStepProbeRegistered(t *testing.T) {
	t.Helper()
	registerStepProbeOnce.Do(func() {
		registerStepProbeErr = sqlite.RegisterScalarFunction("test_search_step_probe", 2,
			func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				if len(args) > 0 {
					if token, ok := args[0].(string); ok {
						if fn, ok := stepProbes.Load(token); ok {
							fn.(func())()
						}
					}
				}
				return int64(1), nil
			})
	})
	require.NoError(t, registerStepProbeErr)
}

// triggerableDeadlineContext is a context.Context whose deadline expires
// with context.DeadlineExceeded when expire is called, rather than on a
// wall-clock timer.
type triggerableDeadlineContext struct {
	context.Context
	done     chan struct{}
	once     sync.Once
	deadline atomic.Int64
}

func newTriggerableDeadlineContext() *triggerableDeadlineContext {
	return &triggerableDeadlineContext{
		Context: context.Background(),
		done:    make(chan struct{}),
	}
}

func (c *triggerableDeadlineContext) expire() {
	c.once.Do(func() {
		c.deadline.Store(time.Now().UnixNano())
		close(c.done)
	})
}

func (c *triggerableDeadlineContext) Deadline() (time.Time, bool) {
	if ns := c.deadline.Load(); ns != 0 {
		return time.Unix(0, ns), true
	}
	return time.Time{}, false
}

func (c *triggerableDeadlineContext) Done() <-chan struct{} {
	return c.done
}

func (c *triggerableDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// TestSQLiteSearchReaderCancelsOnDeadline is the Phase 1 gate of the chat
// search design (ptone/scion#7586, design sections 6.2 and 14): a search
// whose context deadline passes while SQLite is stepping the statement must
// be interrupted with context.DeadlineExceeded, and the connection must be
// usable afterwards. A timeout that only abandons the Go call while the
// statement keeps running would still hold a search connection and pin the
// WAL.
//
// Each deterministic round triggers deadline expiration from inside SQLite's
// per-row scalar hook, proving the statement was actively stepping when
// interrupted without depending on wall-clock timing windows. A final round
// exercises a standard context.WithTimeout on the same connection.
func TestSQLiteSearchReaderCancelsOnDeadline(t *testing.T) {
	ensureStepProbeRegistered(t)

	_, reader := openSearchReaderFixture(t, 20000)
	reader.SetMaxOpenConns(1) // one connection, so reuse below is the same one

	conn, err := reader.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }() // closed explicitly below; this covers early failures

	for round := 0; round < 3; round++ {
		ctx := newTriggerableDeadlineContext()
		var steps atomic.Int64
		token := fmt.Sprintf("probe-%d", stepProbeSeq.Add(1))
		stepProbes.Store(token, func() {
			steps.Add(1)
			ctx.expire()
		})

		var n int
		err := conn.QueryRowContext(ctx, slowSearchProbeQuery, token, "no-such-term").Scan(&n)
		stepProbes.Delete(token)

		t.Logf("round %d: steps=%d err=%v", round, steps.Load(), err)
		require.ErrorIs(t, err, context.DeadlineExceeded, "round %d", round)
		require.Greater(t, steps.Load(), int64(0),
			"round %d: deadline must expire while SQLite is actively stepping the statement", round)

		// The same connection serves the next statement normally.
		var hits int
		require.NoError(t, conn.QueryRowContext(context.Background(),
			`SELECT count(*) FROM messages WHERE msg LIKE '%' || ? || '%' ESCAPE '\'`, "no-such-term").Scan(&hits),
			"round %d", round)
		require.Equal(t, 0, hits)
	}

	// Also verify a standard wall-clock context.WithTimeout interrupts the
	// uninstrumented slow query and leaves the connection usable.
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var n int
	err = conn.QueryRowContext(timeoutCtx, slowSearchQuery, "no-such-term").Scan(&n)
	require.ErrorIs(t, err, context.DeadlineExceeded, "wall-clock timeout")

	var hits int
	require.NoError(t, conn.QueryRowContext(context.Background(),
		`SELECT count(*) FROM messages WHERE msg LIKE '%' || ? || '%' ESCAPE '\'`, "no-such-term").Scan(&hits),
		"after wall-clock timeout")
	require.Equal(t, 0, hits)

	// The pool hands the connection out again and it works.
	require.NoError(t, conn.Close())
	var total int
	require.NoError(t, reader.QueryRowContext(context.Background(), `SELECT count(*) FROM messages`).Scan(&total))
	require.Equal(t, 20000, total)
}

// TestSQLiteSearchReaderIsReadOnly checks the search reader's connection
// settings: query_only and busy_timeout on every connection, and a write is
// refused.
func TestSQLiteSearchReaderIsReadOnly(t *testing.T) {
	ctx := context.Background()
	main, reader := openSearchReaderFixture(t, 10)
	reader.SetMaxOpenConns(2)
	for i := 0; i < 2; i++ {
		c, err := reader.Conn(ctx)
		require.NoError(t, err)
		var qo, bt int
		require.NoError(t, c.QueryRowContext(ctx, "PRAGMA query_only").Scan(&qo))
		require.Equal(t, 1, qo)
		require.NoError(t, c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&bt))
		require.Equal(t, 2000, bt)
		_, err = c.ExecContext(ctx, `INSERT INTO messages (id, channel, msg, created) VALUES ('w', 'web', 'x', 0)`)
		require.Error(t, err, "connection %d: a write must be refused", i)
		require.NoError(t, c.Close())
	}

	// mode=ro holds on its own: with query_only turned off on one reader
	// connection, a write still fails as a read-only database (round-2 item
	// R2-05; query_only alone would hide a dropped mode=ro).
	c, err := reader.Conn(ctx)
	require.NoError(t, err)
	_, err = c.ExecContext(ctx, "PRAGMA query_only = 0")
	require.NoError(t, err)
	var qo int
	require.NoError(t, c.QueryRowContext(ctx, "PRAGMA query_only").Scan(&qo))
	require.Equal(t, 0, qo, "fixture: query_only is off on this connection")
	_, err = c.ExecContext(ctx, `INSERT INTO messages (id, channel, msg, created) VALUES ('ro', 'web', 'x', 0)`)
	require.Error(t, err, "mode=ro must refuse the write without query_only")
	assert.Contains(t, strings.ToLower(err.Error()), "readonly")
	// Discard this connection rather than return it with query_only off.
	require.ErrorIs(t, c.Raw(func(any) error { return driver.ErrBadConn }), driver.ErrBadConn)
	require.ErrorIs(t, c.Close(), sql.ErrConnDone)

	// The reader sees rows the main handle commits.
	_, err = main.Exec(`INSERT INTO messages (id, channel, msg, created) VALUES ('new', 'web', 'fresh', 99)`)
	require.NoError(t, err)
	var n int
	require.NoError(t, reader.QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE id = 'new'`).Scan(&n))
	require.Equal(t, 1, n)
}

// TestSQLiteSearchReaderDoesNotBlockWriter checks that a read in progress on
// the search reader does not block a write on the main handle. With a shared
// cache the writer would fail with SQLITE_LOCKED; with a private cache and
// WAL the read keeps its snapshot and the write commits.
func TestSQLiteSearchReaderDoesNotBlockWriter(t *testing.T) {
	ctx := context.Background()
	main, reader := openSearchReaderFixture(t, 100)
	tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	var before int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&before))

	_, err = main.ExecContext(ctx, `INSERT INTO messages (id, channel, msg, created) VALUES ('w', 'web', 'x', 0)`)
	require.NoError(t, err, "a write must not wait for or fail on the search reader's open read")

	var during int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM messages`).Scan(&during))
	require.Equal(t, before, during, "the read keeps its snapshot")
}

func TestSQLiteDSNIsMemory(t *testing.T) {
	for dsn, want := range map[string]bool{
		":memory:":                            true,
		"file::memory:?cache=shared":          true,
		"file:hub?mode=memory&cache=shared":   true,
		"":                                    true,
		"file:/var/lib/scion/hub.db":          false,
		"/var/lib/scion/hub.db?cache=shared":  false,
		"file:/var/lib/scion/hub.db?mode=rwc": false,
	} {
		require.Equal(t, want, SQLiteDSNIsMemory(dsn), dsn)
	}
}

func TestOpenSQLiteSearchReaderRefusesMemoryDSN(t *testing.T) {
	_, err := OpenSQLiteSearchReader("file::memory:?cache=shared")
	require.Error(t, err)
}

func TestWithSQLiteURIParams(t *testing.T) {
	got, err := withSQLiteURIParams("/data/hub.db?cache=shared&_timezone=UTC",
		map[string]string{"mode": "ro", "cache": "private"})
	require.NoError(t, err)
	require.Equal(t, "file:/data/hub.db?_timezone=UTC&cache=private&mode=ro", got)
}

// TestOpenSQLiteSearchReaderRefusesUnparsableDSN checks round-3 item R3-03:
// a DSN query that cannot be parsed is refused, so the reader never opens
// without mode=ro and cache=private.
func TestOpenSQLiteSearchReaderRefusesUnparsableDSN(t *testing.T) {
	_, err := withSQLiteURIParams("/data/hub.db?bad=%zz", map[string]string{"mode": "ro"})
	require.Error(t, err)
	db, err := OpenSQLiteSearchReader(filepath.Join(t.TempDir(), "hub.db") + "?bad=%zz")
	require.Error(t, err)
	assert.Nil(t, db)
}
