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

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/GoogleCloudPlatform/scion/pkg/observability/txdiag"
)

// waitForSlowLock is a named non-infrastructure caller in package txdiag_test
// so a slow lock_wait WARN must resolve both op and the first site frame to it.
func waitForSlowLock(ctx context.Context, ed *txdiag.EntDriver) error {
	return ed.Exec(ctx, "UPDATE", []any{}, nil)
}

func TestSlowLockWaitLogsExactOpAndSite(t *testing.T) {
	clk := txdiag.NewFakeClock()
	h := &txdiag.CaptureHandler{}
	rec := &txdiag.FakeRecorder{}
	mon := txdiag.NewMonitor(txdiag.Config{
		HoldWarnThreshold:     2 * time.Second,
		LockWaitWarnThreshold: time.Second,
		Logger:                slog.New(h),
		Now:                   clk.Now,
		Dialect:               txdiag.DialectSQLite,
	})
	mon.SetRecorder(rec)
	db := sql.OpenDB(txdiag.WrapConnector(txdiag.NewFakeConnector(), mon))
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	ed := txdiag.WrapEntDriver(entsql.OpenDB(dialect.SQLite, db), mon)
	holder, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- waitForSlowLock(context.Background(), ed) }()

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
		t.Fatalf("got %d lock_wait lines, want 1", len(lines))
	}
	l := lines[0]
	if l.Int("wait_ms") != 2000 {
		t.Errorf("wait_ms = %d, want 2000", l.Int("wait_ms"))
	}
	const wantOp = "txdiag_test.waitForSlowLock"
	if got := l.Str("op"); got != wantOp {
		t.Errorf("op = %q, want %q", got, wantOp)
	}
	siteVal, ok := l.Attrs["site"]
	if !ok {
		t.Fatalf("slow lock_wait line missing site attribute: %+v", l.Attrs)
	}
	wantSitePrefix := fmt.Sprintf("%s lock_wait_site_test.go:", wantOp)
	if got := siteVal.String(); !strings.HasPrefix(got, wantSitePrefix) {
		t.Errorf("site = %q, want prefix %q", got, wantSitePrefix)
	}
}
