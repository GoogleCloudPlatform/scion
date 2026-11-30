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

package servermigrate

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub"
)

func TestCheckEntSourceSchema(t *testing.T) {
	ctx := context.Background()
	c, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = c.Close() }()

	if err := entc.AutoMigrate(ctx, c); err != nil {
		t.Fatalf("auto-migrate: %v", err)
	}
	drv, _ := entc.SQLDriver(c.Driver())
	db := drv.DB()

	plan := &Plan{Tables: make([]TablePlan, 0, len(ent.EntityTables))}
	for _, et := range ent.EntityTables {
		etCopy := et
		plan.Tables = append(plan.Tables, TablePlan{
			Name:     et.Table,
			Strategy: StrategyEntCopy,
			Entity:   &etCopy,
		})
	}

	// Extra legacy column on SQLite must be ignored.
	if _, err := db.ExecContext(ctx, `ALTER TABLE users ADD COLUMN legacy_dropped_col TEXT`); err != nil {
		t.Fatalf("add extra legacy column: %v", err)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := checkEntSourceSchema(ctx, tx, plan); err != nil {
		_ = tx.Rollback()
		t.Fatalf("expected current schema with extra column to pass, got: %v", err)
	}
	_ = tx.Rollback()

	// Missing column in an Ent table must refuse with the required guidance.
	var usersET ent.EntityTable
	for _, et := range ent.EntityTables {
		if et.Table == "users" {
			usersET = et
			break
		}
	}
	usersET.Columns = append(append([]string(nil), usersET.Columns...), "future_required_col")
	missingColPlan := &Plan{
		Tables: []TablePlan{
			{Name: "users", Strategy: StrategyEntCopy, Entity: &usersET},
		},
	}
	tx2, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin tx2: %v", err)
	}
	err = checkEntSourceSchema(ctx, tx2, missingColPlan)
	_ = tx2.Rollback()
	if err == nil {
		t.Fatal("expected error for missing Ent column, got nil")
	}
	for _, want := range []string{"users.future_required_col", "start the Hub once on this SQLite database with this scion version, stop it, then re-run server migrate"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing-column error %q missing %q", err.Error(), want)
		}
	}

	// Missing Ent table must also refuse.
	missingTablePlan := &Plan{
		Tables: []TablePlan{
			{Name: "nonexistent_ent_table", Strategy: StrategyEntCopy, Entity: &ent.EntityTable{Table: "nonexistent_ent_table", Columns: []string{"id"}}},
		},
	}
	tx3, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin tx3: %v", err)
	}
	err = checkEntSourceSchema(ctx, tx3, missingTablePlan)
	_ = tx3.Rollback()
	if err == nil || !strings.Contains(err.Error(), "nonexistent_ent_table") || !strings.Contains(err.Error(), "start the Hub once") {
		t.Fatalf("expected missing-table refusal, got: %v", err)
	}
}

func TestCheckSourceVersion(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	runCase := func(t *testing.T, rowVersion, currentVer string) (string, error) {
		t.Helper()
		c, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		defer func() { _ = c.Close() }()
		if err := entc.AutoMigrate(ctx, c); err != nil {
			t.Fatalf("auto-migrate: %v", err)
		}
		if rowVersion != "" {
			if err := c.HubInstance.Create().
				SetID("inst-1").
				SetLabel("hub-1").
				SetVersion(rowVersion).
				SetStartedAt(now).
				SetLastSeen(now).
				SetStoppedAt(now).
				Exec(ctx); err != nil {
				t.Fatalf("seed hub_instance: %v", err)
			}
		}
		drv, _ := entc.SQLDriver(c.Driver())
		tx, err := drv.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()
		var logs strings.Builder
		err = checkSourceVersion(ctx, entc.ClientOnTx(tx, dialect.SQLite), currentVer, func(f string, a ...any) {
			logs.WriteString(fmt.Sprintf(f, a...) + "\n")
		})
		return logs.String(), err
	}

	t.Run("older_or_same_allowed", func(t *testing.T) {
		if _, err := runCase(t, "v0.4.0", "v0.5.0"); err != nil {
			t.Fatalf("older source refused: %v", err)
		}
		if _, err := runCase(t, "v0.5.0", "v0.5.0"); err != nil {
			t.Fatalf("same source refused: %v", err)
		}
		if _, err := runCase(t, "nightly-20261129", "nightly-20261130"); err != nil {
			t.Fatalf("older nightly refused: %v", err)
		}
	})

	t.Run("newer_semver_refused", func(t *testing.T) {
		_, err := runCase(t, "v0.6.0", "v0.5.0")
		if err == nil || !strings.Contains(err.Error(), "v0.6.0") || !strings.Contains(err.Error(), "newer scion") {
			t.Fatalf("expected newer-source refusal, got: %v", err)
		}
	})

	t.Run("newer_nightly_refused", func(t *testing.T) {
		_, err := runCase(t, "nightly-20261201", "nightly-20261130")
		if err == nil || !strings.Contains(err.Error(), "nightly-20261201") {
			t.Fatalf("expected newer nightly refusal, got: %v", err)
		}
	})

	t.Run("unparseable_dev_warns_not_refuses", func(t *testing.T) {
		logs, err := runCase(t, "deadbeef1234", "v0.5.0")
		if err != nil {
			t.Fatalf("dev source version should warn, not refuse: %v", err)
		}
		if !strings.Contains(logs, "WARNING") {
			t.Errorf("expected WARNING log for dev version, got %q", logs)
		}
	})
}

func TestCheckSourceLiveness(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	c, err := entc.OpenSQLite(":memory:", entc.PoolConfig{MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = c.Close() }()
	if err := entc.AutoMigrate(ctx, c); err != nil {
		t.Fatalf("auto-migrate: %v", err)
	}
	drv, _ := entc.SQLDriver(c.Driver())

	check := func(override bool) error {
		tx, err := drv.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		defer func() { _ = tx.Rollback() }()
		return checkSourceLiveness(ctx, entc.ClientOnTx(tx, dialect.SQLite), now, override)
	}

	// Stopped instance -> allowed.
	if err := c.HubInstance.Create().
		SetID("inst-stopped").SetLabel("hub-stopped").
		SetStartedAt(now.Add(-time.Hour)).SetLastSeen(now.Add(-5 * time.Second)).SetStoppedAt(now.Add(-5 * time.Second)).
		Exec(ctx); err != nil {
		t.Fatalf("seed stopped instance: %v", err)
	}
	if err := check(false); err != nil {
		t.Fatalf("stopped instance should pass: %v", err)
	}

	// Stale (crashed long ago) instance -> allowed.
	if err := c.HubInstance.Create().
		SetID("inst-stale").SetLabel("hub-stale").
		SetStartedAt(now.Add(-time.Hour)).SetLastSeen(now.Add(-(hub.HubInstanceStaleAfter + 5*time.Second))).
		Exec(ctx); err != nil {
		t.Fatalf("seed stale instance: %v", err)
	}
	if err := check(false); err != nil {
		t.Fatalf("stale instance should pass: %v", err)
	}

	// Live instance within lease -> refused unless override is set.
	if err := c.HubInstance.Create().
		SetID("inst-live").SetLabel("hub-prod-1").
		SetStartedAt(now.Add(-time.Minute)).SetLastSeen(now.Add(-10 * time.Second)).
		Exec(ctx); err != nil {
		t.Fatalf("seed live instance: %v", err)
	}
	err = check(false)
	if err == nil {
		t.Fatal("expected liveness refusal for live hub_instances row")
	}
	for _, want := range []string{"source Hub appears to be running", "hub-prod-1", "10s", "stop it first"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("liveness error %q missing %q", err.Error(), want)
		}
	}

	// --source-running-ok override -> allowed.
	if err := check(true); err != nil {
		t.Fatalf("expected --source-running-ok to override liveness check, got: %v", err)
	}
}
