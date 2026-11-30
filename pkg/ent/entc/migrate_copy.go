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
	"fmt"
	"reflect"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

const (
	// pgBindParamBudget leaves ~8% headroom below PostgreSQL's 65,535 bind
	// parameter limit per statement.
	pgBindParamBudget = 60000
	defaultMaxRows    = 1000
	hardMaxRows       = 10000
)

// txDriver adapts a caller-owned *sql.Tx to Ent's dialect.Driver interface.
// Exec and Query run directly on the transaction; Tx returns a no-op wrapper
// so Ent operations participate in the caller's single transaction without
// committing or rolling it back.
type txDriver struct {
	entsql.Conn
	dialect string
}

func (d *txDriver) Tx(context.Context) (dialect.Tx, error) {
	return dialect.NopTx(d), nil
}

func (d *txDriver) Close() error {
	return nil
}

func (d *txDriver) Dialect() string {
	return d.dialect
}

// ClientOnTx wraps an existing *sql.Tx in an *ent.Client bound to that
// transaction, registering the standard entc hook set (UTCTimeHook,
// ClearLaunchResumePhaseHook, ClearSuspendReasonHook). The launch/suspend
// hooks act only on updates, so CreateBulk migration copies remain pure data
// transfers while preserving the entc constructor invariant.
func ClientOnTx(tx *sql.Tx, dialectName string) *ent.Client {
	drv := &txDriver{
		Conn:    entsql.Conn{ExecQuerier: tx},
		dialect: dialectName,
	}
	client := ent.NewClient(ent.Driver(drv))
	client.Use(UTCTimeHook, ClearLaunchResumePhaseHook, ClearSuspendReasonHook)
	return client
}

// CopyStats records the row counts observed while copying a single Ent entity
// table.
type CopyStats struct {
	Source   int
	Filtered int
	Inserted int
}

// RowsPerStmt computes the safe maximum number of rows per multi-row INSERT
// statement for a table with colCount columns, respecting PostgreSQL's bind
// parameter limit.
func RowsPerStmt(colCount, userMax int) int {
	if userMax <= 0 {
		userMax = defaultMaxRows
	}
	if colCount <= 0 {
		colCount = 1
	}
	byBudget := pgBindParamBudget / colCount
	n := min(userMax, byBudget, hardMaxRows)
	if n < 1 {
		return 1
	}
	return n
}

// CopyEntityTable copies all rows of entity table t from src into dstTx using
// Ent's generated clients and reflection. Both src and dstTx are expected to
// be bound to transactions (via ClientOnTx) so reads share a single snapshot
// and writes share a single migration transaction. The destination table must
// already be empty.
func CopyEntityTable(ctx context.Context, src, dstTx *ent.Client, t ent.EntityTable, maxRows int) (CopyStats, error) {
	var stats CopyStats

	srcClient := reflect.ValueOf(src).Elem().FieldByName(t.Client)
	dstClient := reflect.ValueOf(dstTx).Elem().FieldByName(t.Client)
	if !srcClient.IsValid() || !dstClient.IsValid() {
		return stats, fmt.Errorf("entity %q (%s) not found on ent.Client", t.Client, t.Table)
	}

	rows, err := queryAll(ctx, srcClient)
	if err != nil {
		return stats, fmt.Errorf("querying source %s: %w", t.Table, err)
	}
	stats.Source = len(rows)

	if filter, ok := migrationRowFilters[t.Client]; ok {
		rows, stats.Filtered = filter(rows)
	}
	if len(rows) == 0 {
		return stats, nil
	}

	batchSize := RowsPerStmt(len(t.Columns), maxRows)
	batch := make([]reflect.Value, 0, batchSize)
	flush := func(batchStart int) error {
		if len(batch) == 0 {
			return nil
		}
		n, err := createBulk(ctx, dstClient, batch)
		if err != nil {
			return fmt.Errorf("bulk insert %s (rows %d..%d): %w", t.Table, batchStart, batchStart+len(batch)-1, err)
		}
		stats.Inserted += n
		batch = batch[:0]
		return nil
	}

	batchStart := 0
	for i, row := range rows {
		if len(batch) == 0 {
			batchStart = i
		}
		builder := dstClient.MethodByName("Create").Call(nil)[0]
		if err := applyFields(builder, row.Elem()); err != nil {
			return stats, fmt.Errorf("mapping fields for %s row %d: %w", t.Table, i, err)
		}
		batch = append(batch, builder)
		if len(batch) >= batchSize {
			if err := flush(batchStart); err != nil {
				return stats, err
			}
		}
	}
	if err := flush(batchStart); err != nil {
		return stats, err
	}

	return stats, nil
}
