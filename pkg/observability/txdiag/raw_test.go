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

package txdiag_test

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
)

//go:noinline
func waitRawBeginTx(ctx context.Context, db *sql.DB) error {
	tx, err := txdiag.BeginTx(ctx, db, nil)
	if err != nil {
		return err
	}
	return tx.Rollback()
}

//go:noinline
func waitRawConn(ctx context.Context, db *sql.DB) error {
	conn, err := txdiag.Conn(ctx, db)
	if err != nil {
		return err
	}
	return conn.Close()
}

func TestRawBeginTxRecordsLockWaitAndLogsOp(t *testing.T) {
	clk := txdiag.NewFakeClock()
	h := &txdiag.CaptureHandler{}
	rec := &txdiag.FakeRecorder{}
	mon := txdiag.NewMonitor(txdiag.Config{
		HoldWarnThreshold:     5 * time.Second,
		LockWaitWarnThreshold: time.Second,
		Logger:                slog.New(h),
		Now:                   clk.Now,
		Dialect:               txdiag.DialectSQLite,
	})
	mon.SetRecorder(rec)
	db := txdiag.OpenDB(txdiag.NewFakeConnector(), mon)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	holder, err := txdiag.BeginTx(context.Background(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- waitRawBeginTx(context.Background(), db) }()

	deadline := time.Now().Add(5 * time.Second)
	for db.Stats().WaitCount < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for pool waiter (WaitCount=%d)", db.Stats().WaitCount)
		}
		time.Sleep(time.Millisecond)
	}

	clk.Advance(2 * time.Second)
	_ = holder.Rollback()
	if err := <-res; err != nil {
		t.Fatal(err)
	}
	if err := mon.Flush(5 * time.Second); err != nil {
		t.Fatalf("flush: %v", err)
	}

	lines := h.Lines(txdiag.MsgLockWait)
	if len(lines) != 1 {
		t.Fatalf("got %d lock_wait lines, want 1: %+v", len(lines), lines)
	}
	l := lines[0]
	const wantOp = "txdiag_test.waitRawBeginTx"
	if got := l.Str("op"); got != wantOp {
		t.Errorf("op = %q, want %q", got, wantOp)
	}
	if got := l.Str("req"); got != "tx" {
		t.Errorf("req = %q, want %q", got, "tx")
	}
	if got := l.Int("wait_ms"); got != 2000 {
		t.Errorf("wait_ms = %d, want 2000", got)
	}
	wantSitePrefix := fmt.Sprintf("%s raw_test.go:", wantOp)
	if got := l.Str("site"); !strings.HasPrefix(got, wantSitePrefix) {
		t.Errorf("site = %q, want prefix %q", got, wantSitePrefix)
	}
	if got := l.Str("top_holder_op"); got != "txdiag_test.TestRawBeginTxRecordsLockWaitAndLogsOp" {
		t.Errorf("top_holder_op = %q, want holder test op", got)
	}

	_, waits, _ := rec.Snapshot()
	found := false
	for _, w := range waits {
		if w.Op == wantOp && w.Outcome == txdiag.OutcomeAcquired && w.MS >= 2000 {
			found = true
		}
	}
	if !found {
		t.Errorf("RecordLockWait missing %s: %+v", wantOp, waits)
	}
}

func TestRawConnRecordsLockWaitAndLogsOp(t *testing.T) {
	clk := txdiag.NewFakeClock()
	h := &txdiag.CaptureHandler{}
	rec := &txdiag.FakeRecorder{}
	mon := txdiag.NewMonitor(txdiag.Config{
		HoldWarnThreshold:     5 * time.Second,
		LockWaitWarnThreshold: time.Second,
		Logger:                slog.New(h),
		Now:                   clk.Now,
		Dialect:               txdiag.DialectSQLite,
	})
	mon.SetRecorder(rec)
	db := txdiag.OpenDB(txdiag.NewFakeConnector(), mon)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	holder, err := txdiag.BeginTx(context.Background(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- waitRawConn(context.Background(), db) }()

	deadline := time.Now().Add(5 * time.Second)
	for db.Stats().WaitCount < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for pool waiter (WaitCount=%d)", db.Stats().WaitCount)
		}
		time.Sleep(time.Millisecond)
	}

	clk.Advance(1500 * time.Millisecond)
	_ = holder.Rollback()
	if err := <-res; err != nil {
		t.Fatal(err)
	}
	if err := mon.Flush(5 * time.Second); err != nil {
		t.Fatalf("flush: %v", err)
	}

	lines := h.Lines(txdiag.MsgLockWait)
	if len(lines) != 1 {
		t.Fatalf("got %d lock_wait lines, want 1: %+v", len(lines), lines)
	}
	l := lines[0]
	const wantOp = "txdiag_test.waitRawConn"
	if got := l.Str("op"); got != wantOp {
		t.Errorf("op = %q, want %q", got, wantOp)
	}
	if got := l.Str("req"); got != "conn" {
		t.Errorf("req = %q, want %q", got, "conn")
	}
	if got := l.Int("wait_ms"); got != 1500 {
		t.Errorf("wait_ms = %d, want 1500", got)
	}
	wantSitePrefix := fmt.Sprintf("%s raw_test.go:", wantOp)
	if got := l.Str("site"); !strings.HasPrefix(got, wantSitePrefix) {
		t.Errorf("site = %q, want prefix %q", got, wantSitePrefix)
	}
}

func TestRawConnRecordsLockWaitWhenFreshConnOpenedAfterExpiry(t *testing.T) {
	clk := txdiag.NewFakeClock()
	h := &txdiag.CaptureHandler{}
	rec := &txdiag.FakeRecorder{}
	mon := txdiag.NewMonitor(txdiag.Config{
		HoldWarnThreshold:     5 * time.Second,
		LockWaitWarnThreshold: time.Second,
		Logger:                slog.New(h),
		Now:                   clk.Now,
		Dialect:               txdiag.DialectPostgres,
	})
	mon.SetRecorder(rec)
	db := txdiag.OpenDB(txdiag.NewFakeConnector(), mon)
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(50 * time.Millisecond)
	t.Cleanup(func() { _ = db.Close() })

	holder, err := txdiag.BeginTx(context.Background(), db, nil)
	if err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- waitRawConn(context.Background(), db) }()

	deadline := time.Now().Add(5 * time.Second)
	for db.Stats().WaitCount < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for pool waiter (WaitCount=%d)", db.Stats().WaitCount)
		}
		time.Sleep(time.Millisecond)
	}

	// Let the held connection pass ConnMaxLifetime so database/sql closes it on
	// rollback and hands the waiter a freshly opened connection from
	// connectionOpener (background context, no ResetSession).
	time.Sleep(80 * time.Millisecond)
	clk.Advance(2 * time.Second)
	_ = holder.Rollback()
	if err := <-res; err != nil {
		t.Fatal(err)
	}
	if closed := db.Stats().MaxLifetimeClosed; closed < 1 {
		t.Fatalf("MaxLifetimeClosed = %d, want >= 1 (test did not exercise fresh-connection opener path)", closed)
	}
	if err := mon.Flush(5 * time.Second); err != nil {
		t.Fatalf("flush: %v", err)
	}

	lines := h.Lines(txdiag.MsgLockWait)
	if len(lines) != 1 {
		t.Fatalf("got %d lock_wait lines, want 1: %+v", len(lines), lines)
	}
	l := lines[0]
	const wantOp = "txdiag_test.waitRawConn"
	if got := l.Str("op"); got != wantOp {
		t.Errorf("op = %q, want %q", got, wantOp)
	}
	if got := l.Str("req"); got != "conn" {
		t.Errorf("req = %q, want %q", got, "conn")
	}
	if got := l.Int("wait_ms"); got != 2000 {
		t.Errorf("wait_ms = %d, want 2000", got)
	}
	wantSitePrefix := fmt.Sprintf("%s raw_test.go:", wantOp)
	if got := l.Str("site"); !strings.HasPrefix(got, wantSitePrefix) {
		t.Errorf("site = %q, want prefix %q", got, wantSitePrefix)
	}

	_, waits, _ := rec.Snapshot()
	found := false
	for _, w := range waits {
		if w.Op == wantOp && w.Outcome == txdiag.OutcomeAcquired && w.MS >= 2000 {
			found = true
		}
	}
	if !found {
		t.Errorf("RecordLockWait missing %s: %+v", wantOp, waits)
	}
}

func TestRawHelpersUnregisteredDBFallsThrough(t *testing.T) {
	db := sql.OpenDB(txdiag.NewFakeConnector())
	t.Cleanup(func() { _ = db.Close() })

	tx, err := txdiag.BeginTx(context.Background(), db, nil)
	if err != nil {
		t.Fatalf("BeginTx on unregistered db: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	conn, err := txdiag.Conn(context.Background(), db)
	if err != nil {
		t.Fatalf("Conn on unregistered db: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("Close conn: %v", err)
	}
}
