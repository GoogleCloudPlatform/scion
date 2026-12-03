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

package txdiag

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
)

// dbMonitors associates each *sql.DB opened through OpenDB with its Monitor
// so raw-SQL BeginTx and Conn callers get lock-wait diagnostics without
// plumbing *Monitor through every raw-SQL store. Entries are removed when
// the Monitor closes (via db.Close -> connector.Close -> Monitor.Close).
var dbMonitors sync.Map // *sql.DB -> *Monitor

// OpenDB opens a *sql.DB on base wrapped with m and registers it so BeginTx
// and Conn attach lock-wait probes for operations on the returned DB.
func OpenDB(base driver.Connector, m *Monitor) *sql.DB {
	db := sql.OpenDB(WrapConnector(base, m))
	m.registerDB(db)
	return db
}

func (m *Monitor) registerDB(db *sql.DB) {
	if m == nil || db == nil {
		return
	}
	m.mu.Lock()
	if m.closed.Load() {
		m.mu.Unlock()
		return
	}
	m.dbs = append(m.dbs, db)
	dbMonitors.Store(db, m)
	m.mu.Unlock()
}

func (m *Monitor) unregisterDBs() {
	m.mu.Lock()
	dbs := m.dbs
	m.dbs = nil
	m.mu.Unlock()
	for _, db := range dbs {
		dbMonitors.Delete(db)
	}
}

func monitorForDB(db *sql.DB) *Monitor {
	if db == nil {
		return nil
	}
	if v, ok := dbMonitors.Load(db); ok {
		return v.(*Monitor)
	}
	return nil
}

// BeginTx starts a transaction on db with lock-wait diagnostics when db was
// opened with OpenDB. When db has no registered Monitor, it calls
// db.BeginTx(ctx, opts) directly.
func BeginTx(ctx context.Context, db *sql.DB, opts *sql.TxOptions) (tx *sql.Tx, err error) {
	m := monitorForDB(db)
	if m == nil {
		return db.BeginTx(ctx, opts)
	}
	ctx, p := m.startProbe(ctx)
	defer func() { m.finishProbe(p, err, reqTx) }()
	return db.BeginTx(ctx, opts)
}

// Conn acquires a dedicated connection from db with lock-wait diagnostics when
// db was opened with OpenDB. When db has no registered Monitor, it calls
// db.Conn(ctx) directly.
func Conn(ctx context.Context, db *sql.DB) (conn *sql.Conn, err error) {
	m := monitorForDB(db)
	if m == nil {
		return db.Conn(ctx)
	}
	ctx, p := m.startProbe(ctx)
	defer func() { m.finishProbe(p, err, reqConn) }()
	conn, err = db.Conn(ctx)
	if err == nil && p != nil {
		// A pool waiter handed a newly opened connection (e.g. after
		// ConnMaxLifetime expiry or ErrBadConn) skips ResetSession and never
		// passes ctx to Connect. Stamp here; no-op if ResetSession stamped.
		p.stamp(m.now())
	}
	return conn, err
}
