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

package entc_test

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/user"
)

func TestEntityTables_MatchesEntClientFields(t *testing.T) {
	clientType := reflect.TypeOf(ent.Client{})
	clientFields := make(map[string]bool)
	for i := 0; i < clientType.NumField(); i++ {
		f := clientType.Field(i)
		if f.Type.Kind() == reflect.Pointer && strings.HasSuffix(f.Type.Elem().Name(), "Client") {
			clientFields[f.Name] = true
		}
	}

	seen := make(map[string]bool, len(ent.EntityTables))
	for _, et := range ent.EntityTables {
		if !clientFields[et.Client] {
			t.Errorf("ent.EntityTables entry %q (%s) has no matching *Client field on ent.Client", et.Client, et.Table)
		}
		if et.Table == "" {
			t.Errorf("ent.EntityTables entry %q has empty Table", et.Client)
		}
		if et.PK == "" {
			t.Errorf("ent.EntityTables entry %q has empty PK", et.Client)
		}
		if len(et.Columns) == 0 {
			t.Errorf("ent.EntityTables entry %q has empty Columns", et.Client)
		}
		seen[et.Client] = true
	}

	for name := range clientFields {
		if !seen[name] {
			t.Errorf("ent.Client field %q is missing from ent.EntityTables", name)
		}
	}
}

func TestRowsPerStmt_WithinPostgresBindParamLimit(t *testing.T) {
	const pgMaxBindParams = 65535
	for _, et := range ent.EntityTables {
		rows := entc.RowsPerStmt(len(et.Columns), math.MaxInt)
		if rows < 1 {
			t.Errorf("%s: RowsPerStmt returned %d, want >= 1", et.Table, rows)
		}
		if params := rows * len(et.Columns); params > pgMaxBindParams {
			t.Errorf("%s (%d cols): RowsPerStmt=%d produces %d params > %d",
				et.Table, len(et.Columns), rows, params, pgMaxBindParams)
		}
	}
}

func TestClientOnTx_CopyEntityTable_CommitAndRollback(t *testing.T) {
	ctx := context.Background()

	src, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open src sqlite: %v", err)
	}
	defer func() { _ = src.Close() }()
	if err := entc.AutoMigrate(ctx, src); err != nil {
		t.Fatalf("migrate src: %v", err)
	}

	dst, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open dst sqlite: %v", err)
	}
	defer func() { _ = dst.Close() }()
	if err := entc.AutoMigrate(ctx, dst); err != nil {
		t.Fatalf("migrate dst: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	uID := uuid.New()
	if err := src.User.Create().
		SetID(uID).
		SetEmail("alice@example.com").
		SetDisplayName("Alice").
		SetRole(user.RoleAdmin).
		SetStatus(user.StatusActive).
		SetCreated(now).
		Exec(ctx); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	var usersTable ent.EntityTable
	for _, et := range ent.EntityTables {
		if et.Table == "users" {
			usersTable = et
			break
		}
	}
	if usersTable.Table == "" {
		t.Fatal("users entry not found in ent.EntityTables")
	}

	srcDrv, ok := entc.SQLDriver(src.Driver())
	if !ok {
		t.Fatal("src driver not sql")
	}
	dstDrv, ok := entc.SQLDriver(dst.Driver())
	if !ok {
		t.Fatal("dst driver not sql")
	}

	// Rollback path: copy inside a tx and roll it back; dst must remain empty.
	srcTx, err := srcDrv.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin src tx: %v", err)
	}
	dstTx, err := dstDrv.DB().BeginTx(ctx, nil)
	if err != nil {
		_ = srcTx.Rollback()
		t.Fatalf("begin dst tx: %v", err)
	}

	stats, err := entc.CopyEntityTable(ctx, entc.ClientOnTx(srcTx, dialect.SQLite), entc.ClientOnTx(dstTx, dialect.SQLite), usersTable, 0)
	if err != nil {
		_ = dstTx.Rollback()
		_ = srcTx.Rollback()
		t.Fatalf("CopyEntityTable (rollback case): %v", err)
	}
	if stats.Source != 1 || stats.Inserted != 1 || stats.Filtered != 0 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	if err := dstTx.Rollback(); err != nil {
		t.Fatalf("rollback dst tx: %v", err)
	}
	_ = srcTx.Rollback()

	if n, err := dst.User.Query().Count(ctx); err != nil || n != 0 {
		t.Fatalf("after rollback: dst user count = %d, err = %v; want 0", n, err)
	}

	// Commit path: copy inside a tx and commit; dst must hold the user.
	srcTx, err = srcDrv.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin src tx 2: %v", err)
	}
	defer func() { _ = srcTx.Rollback() }()
	dstTx, err = dstDrv.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin dst tx 2: %v", err)
	}
	stats, err = entc.CopyEntityTable(ctx, entc.ClientOnTx(srcTx, dialect.SQLite), entc.ClientOnTx(dstTx, dialect.SQLite), usersTable, 0)
	if err != nil {
		_ = dstTx.Rollback()
		t.Fatalf("CopyEntityTable (commit case): %v", err)
	}
	if stats.Inserted != 1 {
		t.Fatalf("expected 1 inserted, got %+v", stats)
	}
	if err := dstTx.Commit(); err != nil {
		t.Fatalf("commit dst tx: %v", err)
	}

	got, err := dst.User.Get(ctx, uID)
	if err != nil {
		t.Fatalf("get committed user: %v", err)
	}
	if got.Email != "alice@example.com" || got.Role != user.RoleAdmin {
		t.Errorf("got user (%q, %q), want (alice@example.com, admin)", got.Email, got.Role)
	}
}
