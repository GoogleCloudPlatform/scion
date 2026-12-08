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

package hubtestutil

import (
	"context"
	"database/sql/driver"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"modernc.org/sqlite"
)

// TestStoreOption configures a test store or client opened by NewTestStore,
// NewTestStoreWithClient, NewTestStoreAt, OpenMigratedTestStore, or
// OpenTestClient.
type TestStoreOption func(*testStoreConfig)

type testStoreConfig struct {
	agentHooks []ent.Hook
}

// WithAgentHook registers one or more Ent hooks on client.Agent for the opened
// test store. Nil hooks are ignored; non-nil hooks run in the order provided.
func WithAgentHook(hooks ...ent.Hook) TestStoreOption {
	return func(cfg *testStoreConfig) {
		for _, h := range hooks {
			if h != nil {
				cfg.agentHooks = append(cfg.agentHooks, h)
			}
		}
	}
}

// testStoreSeq generates unique in-memory database names so each call to
// NewTestStore(t, ":memory:") gets an isolated database.
var testStoreSeq atomic.Int64

// migratedTestStoreSeq names the private in-memory database of each
// OpenMigratedTestStore call.
var migratedTestStoreSeq atomic.Int64

// NewTestStore opens a fresh Ent-backed store for tests, mirroring the
// production single-database layout (see cmd/server_foreground.go:initStore).
// It is a drop-in replacement for the former sqlite.New: pass ":memory:" for an
// isolated in-memory database or a file path for a persistent one. The returned
// store is already migrated. Do not Migrate it again unless data written
// since needs the migration's backfills: Migrate is idempotent, but a re-run
// on a migrated store costs several times a fresh one.
//
// A ":memory:" store is not migrated in place: it gets a private copy of the
// migrate-once template (testStoreTemplate), which holds the result of one
// full Migrate, seeds and backfills included, run once per test binary. A
// file path is migrated in place, because the file may already hold data (a
// test that reopens a store to simulate a restart).
//
// The store is closed in t.Cleanup. A migrated in-memory database holds
// several MiB of SQLite memory until its last connection closes, so a store
// a test forgets to close stays resident for the rest of the package run;
// enough of them tripped the pkg/hub memory guard (mem_guard.go). Closing
// twice is harmless, so callers that close the store themselves (for example
// to reopen a file-backed one) keep working.
func NewTestStore(t testing.TB, url string, opts ...TestStoreOption) (store.Store, error) {
	t.Helper()
	if url != ":memory:" {
		return NewTestStoreAt(t, "file:"+url+"?cache=shared", opts...)
	}
	s, _, err := NewTestStoreWithClient(t, opts...)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// NewTestStoreWithClient is NewTestStore(t, ":memory:", opts...) that also
// returns the raw ent client, for tests that write rows past the store (for
// example a stored document the store would never write).
func NewTestStoreWithClient(t testing.TB, opts ...TestStoreOption) (*entadapter.CompositeStore, *ent.Client, error) {
	t.Helper()
	dsn := fmt.Sprintf("file:hubtest%d?mode=memory&cache=shared", testStoreSeq.Add(1))
	client, err := OpenTestClient(dsn, opts...)
	if err != nil {
		return nil, nil, err
	}
	s := entadapter.NewCompositeStore(client)
	if err := restoreTestStoreTemplate(context.Background(), s); err != nil {
		_ = s.Close()
		return nil, nil, err
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, client, nil
}

// NewTestStoreAt opens a fresh, migrated Ent-backed store on the given SQLite
// DSN. Tests that need a second raw connection to the same database (for
// example to write legacy column text) pick the DSN themselves. It always
// runs the full Migrate on the database, since a caller-chosen DSN may name
// a database that already holds data. Like NewTestStore, it closes the store
// in t.Cleanup.
func NewTestStoreAt(t testing.TB, dsn string, opts ...TestStoreOption) (store.Store, error) {
	t.Helper()
	client, err := OpenTestClient(dsn, opts...)
	if err != nil {
		return nil, err
	}
	s := entadapter.NewCompositeStore(client)
	if err := s.Migrate(context.Background()); err != nil {
		_ = s.Close()
		return nil, err
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, nil
}

// OpenMigratedTestStore opens a fresh Ent-backed store on a private
// shared-cache in-memory SQLite database, runs the full Migrate on it, and
// closes it in t.Cleanup (closing twice is harmless).
//
// Unlike NewTestStore(t, ":memory:", opts...), every call runs the full
// Migrate (schema, backfills and seeds) instead of copying the migrate-once
// template. Pass WithAgentHook when a test needs a default agent owner hook.
//
// The pool is pinned to one connection, as in OpenTestClient and the
// production SQLite pool config.
func OpenMigratedTestStore(t testing.TB, opts ...TestStoreOption) (store.Store, error) {
	t.Helper()
	dsn := fmt.Sprintf("file:hubtestutilmigrated%d?mode=memory&cache=shared", migratedTestStoreSeq.Add(1))
	return NewTestStoreAt(t, dsn, opts...)
}

// OpenTestClient opens the Ent client behind a test store, applying any
// configured options (such as WithAgentHook).
func OpenTestClient(dsn string, opts ...TestStoreOption) (*ent.Client, error) {
	var cfg testStoreConfig
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	// MaxOpenConns must be 1 for SQLite to serialize writes and avoid
	// "database is locked" errors under concurrent access (e.g. the parallel
	// per-agent writes in stop-all). This mirrors the production pool config in
	// cmd/server_foreground.go / pkg/config.
	// Diag runs the test store through the transaction diagnostics
	// wrapper, as in production (output discarded).
	client, err := entc.OpenSQLite(dsn, entc.PoolConfig{MaxOpenConns: 1, Diag: txdiag.QuietConfig()})
	if err != nil {
		return nil, err
	}
	if len(cfg.agentHooks) > 0 {
		client.Agent.Use(cfg.agentHooks...)
	}
	return client, nil
}

// restoreTestStoreTemplate copies the migrate-once template into s's
// (fresh, empty) database. The copy is private: s shares no database or
// connection with the template or with any other test store.
func restoreTestStoreTemplate(ctx context.Context, s *entadapter.CompositeStore) error {
	if err := testStoreTemplate(ctx); err != nil {
		return err
	}
	db := s.DB()
	if db == nil {
		return fmt.Errorf("restore test store template: store exposes no *sql.DB")
	}
	conn, err := txdiag.Conn(ctx, db)
	if err != nil {
		return fmt.Errorf("restore test store template: %w", err)
	}
	defer func() { _ = conn.Close() }()
	return conn.Raw(func(dc any) error {
		// Under the diagnostics wrapper, Raw yields the wrapper's conn;
		// the modernc conn (which has NewRestore) is behind Unwrap.
		if u, ok := dc.(interface{ Unwrap() driver.Conn }); ok {
			dc = u.Unwrap()
		}
		r, ok := dc.(sqliteRestorer)
		if !ok {
			return fmt.Errorf("restore test store template: driver connection %T has no NewRestore", dc)
		}
		b, err := r.NewRestore(testStoreTemplateURI)
		if err != nil {
			return fmt.Errorf("restore test store template: %w", err)
		}
		for {
			more, err := b.Step(-1)
			if err != nil {
				_ = b.Finish()
				return fmt.Errorf("restore test store template: %w", err)
			}
			if !more {
				break
			}
		}
		return b.Finish()
	})
}

// sqliteRestorer is the modernc.org/sqlite connection method that copies a
// whole database into the connection's main database (the SQLite online
// backup API, run in the restore direction).
type sqliteRestorer interface {
	NewRestore(srcURI string) (*sqlite.Backup, error)
}

// testStoreTemplate builds the migrate-once template the first time it is
// called: it runs one full CompositeStore.Migrate (schema, backfills and
// seeds) on the template database. Later calls return the first call's
// error.
func testStoreTemplate(ctx context.Context) error {
	testStoreTemplateOnce.Do(func() {
		holder, err := (&sqlite.Driver{}).Open(testStoreTemplateURI)
		if err != nil {
			testStoreTemplateErr = fmt.Errorf("open test store template: %w", err)
			return
		}
		client, err := OpenTestClient(testStoreTemplateURI)
		if err != nil {
			_ = holder.Close()
			testStoreTemplateErr = fmt.Errorf("open test store template client: %w", err)
			return
		}
		s := entadapter.NewCompositeStore(client)
		err = s.Migrate(ctx)
		_ = s.Close()
		if err != nil {
			_ = holder.Close()
			testStoreTemplateErr = fmt.Errorf("migrate test store template: %w", err)
			return
		}
		testStoreTemplateHolder = holder
	})
	return testStoreTemplateErr
}

// testStoreTemplateURI names the shared-cache in-memory database that holds
// the migrate-once template. testStoreTemplateHolder keeps one raw driver
// connection to it open for the life of the test binary: an in-memory
// database is dropped when its last connection closes. A raw driver
// connection starts no goroutines, so the package-exit leak guard
// (leak_guard.go), which counts database/sql connection openers, does not
// see it.
const testStoreTemplateURI = "file:hubtesttemplate?mode=memory&cache=shared"

var (
	testStoreTemplateOnce sync.Once
	testStoreTemplateErr  error
	//nolint:unused // held for the life of the test binary to keep the in-memory template DB open
	testStoreTemplateHolder driver.Conn
)
