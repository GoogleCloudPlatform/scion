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
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

const (
	// pgBindParamBudget leaves ~8% headroom below PostgreSQL's 65,535 bind
	// parameter limit per statement.
	pgBindParamBudget = 60000
	// DefaultMaxRows is the default per-statement row cap when the caller does
	// not specify a positive batch size.
	DefaultMaxRows = 1000
	hardMaxRows    = 10000
)

// RowFilter transforms source rows before they are inserted into the target.
// Filters with NeedsAll set require the full table in memory (for example,
// cross-row deduplication); entities without a NeedsAll filter are streamed
// in PK-ordered keyset pages.
type RowFilter struct {
	NeedsAll bool
	Fn       func(rows []reflect.Value) ([]reflect.Value, int)
}

// migrationRowFilters maps an entity client name (matching ent.EntityTable.Client)
// to a RowFilter that removes source rows which would collide on a unique index
// the destination already has (AutoMigrate creates every index before copying).
// Entities without an entry are copied unfiltered.
var migrationRowFilters = map[string]RowFilter{
	"AgentSessionMetrics": {
		NeedsAll: true,
		Fn:       dedupAgentSessionMetricsRows,
	},
}

// sessionMetricsKey is the unique (agent_id, session_id, started_at) key of
// agent_session_metrics. started_at is held as an instant (UnixNano), so equal
// instants read back in different locations compare equal, as they do in the
// Postgres destination.
type sessionMetricsKey struct {
	agentID   string
	sessionID string
	startedAt int64
}

// sessionMetricsKeyOf returns the unique key of m as the Postgres destination
// sees it. started_at is truncated to whole microseconds because that is what
// reaches Postgres: the pgx binary timestamptz encoding ent uses drops the
// sub-microsecond part (it truncates, it does not round). Two source rows that
// differ only below a microsecond would otherwise both be copied and collide.
func sessionMetricsKeyOf(m *ent.AgentSessionMetrics) sessionMetricsKey {
	return sessionMetricsKey{
		agentID:   m.AgentID,
		sessionID: m.SessionID,
		startedAt: m.StartedAt.Truncate(time.Microsecond).UnixNano(),
	}
}

// dedupAgentSessionMetricsRows keeps one row per (agent_id, session_id,
// started_at). A source written by a Hub from before the unique index existed
// can hold several rows for one key: a retried or resent report of the same
// session segment was stored again. For each key the earliest stored row is
// kept, ordered by created_at and then id, the same ordering rule
// CompositeStore.deduplicateAgentSessionMetrics applies before it adds the
// index, and the same outcome the store gives a repeated report from then on:
// the first one stored wins. started_at and created_at are compared as
// instants, as the Postgres destination does. Kept rows stay in source order.
func dedupAgentSessionMetricsRows(rows []reflect.Value) ([]reflect.Value, int) {
	keep := make(map[sessionMetricsKey]*ent.AgentSessionMetrics, len(rows))
	for _, rv := range rows {
		m := rv.Interface().(*ent.AgentSessionMetrics)
		k := sessionMetricsKeyOf(m)
		if cur, ok := keep[k]; !ok || storedBefore(m.CreatedAt, m.ID, cur.CreatedAt, cur.ID) {
			keep[k] = m
		}
	}
	out := make([]reflect.Value, 0, len(keep))
	for _, rv := range rows {
		m := rv.Interface().(*ent.AgentSessionMetrics)
		k := sessionMetricsKeyOf(m)
		if keep[k] == m {
			out = append(out, rv)
		}
	}
	return out, len(rows) - len(out)
}

// storedBefore orders rows by created_at, then id, like ORDER BY created_at
// ASC, id ASC. UUIDs compare by their bytes, which matches both the Postgres
// uuid ordering and the SQLite ordering of their canonical text form.
func storedBefore(aCreated time.Time, aID [16]byte, bCreated time.Time, bID [16]byte) bool {
	if !aCreated.Equal(bCreated) {
		return aCreated.Before(bCreated)
	}
	return bytes.Compare(aID[:], bID[:]) < 0
}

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
		userMax = DefaultMaxRows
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
//
// Reads stream in PK-ordered keyset pages of size RowsPerStmt(len(t.Columns),
// maxRows) so memory stays bounded to one page per table, except for entities
// whose RowFilter declares NeedsAll (e.g. cross-row deduplication).
func CopyEntityTable(ctx context.Context, src, dstTx *ent.Client, t ent.EntityTable, maxRows int) (CopyStats, error) {
	var stats CopyStats

	srcClient := reflect.ValueOf(src).Elem().FieldByName(t.Client)
	dstClient := reflect.ValueOf(dstTx).Elem().FieldByName(t.Client)
	if !srcClient.IsValid() || !dstClient.IsValid() {
		return stats, fmt.Errorf("entity %q (%s) not found on ent.Client", t.Client, t.Table)
	}

	batchSize := RowsPerStmt(len(t.Columns), maxRows)
	filter, hasFilter := migrationRowFilters[t.Client]

	if hasFilter && filter.NeedsAll {
		rows, err := queryAll(ctx, srcClient)
		if err != nil {
			return stats, fmt.Errorf("querying source %s: %w", t.Table, err)
		}
		stats.Source = len(rows)
		if filter.Fn != nil {
			rows, stats.Filtered = filter.Fn(rows)
		}
		if len(rows) == 0 {
			return stats, nil
		}
		if err := insertRowsBatched(ctx, dstClient, t.Table, rows, batchSize, 0, &stats); err != nil {
			return stats, err
		}
		return stats, nil
	}

	var (
		hasLast bool
		lastID  any
		rowIdx  int
	)
	for {
		page, err := queryPage(ctx, srcClient, t.PK, batchSize, hasLast, lastID)
		if err != nil {
			return stats, fmt.Errorf("querying source %s (offset %d): %w", t.Table, rowIdx, err)
		}
		if len(page) == 0 {
			break
		}
		stats.Source += len(page)

		lastIDField := page[len(page)-1].Elem().FieldByName("ID")
		if !lastIDField.IsValid() {
			return stats, fmt.Errorf("entity %q (%s) has no ID field for keyset pagination", t.Client, t.Table)
		}
		lastID = lastIDField.Interface()
		hasLast = true

		rowsToInsert := page
		if hasFilter && filter.Fn != nil {
			var filtered int
			rowsToInsert, filtered = filter.Fn(page)
			stats.Filtered += filtered
		}
		if len(rowsToInsert) > 0 {
			if err := insertRowsBatched(ctx, dstClient, t.Table, rowsToInsert, batchSize, rowIdx, &stats); err != nil {
				return stats, err
			}
		}
		rowIdx += len(page)

		if len(page) < batchSize {
			break
		}
	}

	return stats, nil
}

func insertRowsBatched(ctx context.Context, dstClient reflect.Value, table string, rows []reflect.Value, batchSize, baseRowIdx int, stats *CopyStats) error {
	batch := make([]reflect.Value, 0, min(batchSize, len(rows)))
	flush := func(batchStart int) error {
		if len(batch) == 0 {
			return nil
		}
		n, err := createBulk(ctx, dstClient, batch)
		if err != nil {
			return fmt.Errorf("bulk insert %s (rows %d..%d): %w", table, batchStart, batchStart+len(batch)-1, err)
		}
		stats.Inserted += n
		batch = batch[:0]
		return nil
	}

	batchStart := baseRowIdx
	for i, row := range rows {
		if len(batch) == 0 {
			batchStart = baseRowIdx + i
		}
		builder := dstClient.MethodByName("Create").Call(nil)[0]
		if err := applyFields(builder, row.Elem()); err != nil {
			return fmt.Errorf("mapping fields for %s row %d: %w", table, baseRowIdx+i, err)
		}
		batch = append(batch, builder)
		if len(batch) >= batchSize {
			if err := flush(batchStart); err != nil {
				return err
			}
		}
	}
	return flush(batchStart)
}

// queryPage reads up to limit rows of an entity ordered by pkCol ascending,
// optionally resuming after lastID via WHERE pkCol > lastID.
func queryPage(ctx context.Context, client reflect.Value, pkCol string, limit int, hasLast bool, lastID any) ([]reflect.Value, error) {
	query := client.MethodByName("Query").Call(nil)[0]

	if hasLast {
		whereMethod := query.MethodByName("Where")
		predType := whereMethod.Type().In(0).Elem()
		predFn := func(s *entsql.Selector) {
			s.Where(entsql.GT(s.C(pkCol), lastID))
		}
		predVal := reflect.ValueOf(predFn).Convert(predType)
		query = whereMethod.Call([]reflect.Value{predVal})[0]
	}

	orderMethod := query.MethodByName("Order")
	orderOptType := orderMethod.Type().In(0).Elem()
	orderFn := func(s *entsql.Selector) {
		s.OrderBy(entsql.Asc(s.C(pkCol)))
	}
	orderVal := reflect.ValueOf(orderFn).Convert(orderOptType)
	query = orderMethod.Call([]reflect.Value{orderVal})[0]

	query = query.MethodByName("Limit").Call([]reflect.Value{reflect.ValueOf(limit)})[0]

	out := query.MethodByName("All").Call([]reflect.Value{reflect.ValueOf(ctx)})
	if err := asError(out[1]); err != nil {
		return nil, err
	}
	slice := out[0]
	rows := make([]reflect.Value, slice.Len())
	for i := 0; i < slice.Len(); i++ {
		rows[i] = slice.Index(i)
	}
	return rows, nil
}

// queryAll returns every row of an entity as a slice of *X reflect.Values via
// client.Query().All(ctx). Used for RowFilter entries with NeedsAll set.
func queryAll(ctx context.Context, client reflect.Value) ([]reflect.Value, error) {
	query := client.MethodByName("Query").Call(nil)[0]
	out := query.MethodByName("All").Call([]reflect.Value{reflect.ValueOf(ctx)})
	if err := asError(out[1]); err != nil {
		return nil, err
	}
	slice := out[0]
	rows := make([]reflect.Value, slice.Len())
	for i := 0; i < slice.Len(); i++ {
		rows[i] = slice.Index(i)
	}
	return rows, nil
}

type fieldSetterKind int

const (
	_ fieldSetterKind = iota
	// setterDirect calls m(fv) directly (SetNillable<F>(*T), Set<F>(*T), or Set<F>(T)).
	setterDirect
	// setterDeref calls m(fv.Elem()) when fv (and any underlying slice/map) is non-nil.
	// Covers Ent Optional().Nillable() pointer fields whose generated builder exposes
	// only Set<F>(T) without SetNillable<F>(*T), such as UploadSession.Head (*[]byte).
	setterDeref
)

type resolvedFieldSetter struct {
	methodName string
	kind       fieldSetterKind
}

func isIgnoredEntityField(f reflect.StructField) bool {
	if f.PkgPath != "" { // unexported field
		return true
	}
	switch f.Name {
	case "config", "Edges", "selectValues":
		return true
	}
	return false
}

// resolveFieldSetter finds the generated create-builder setter method on
// builderType (*ent.XCreate) for an exported persisted entity field f.
func resolveFieldSetter(builderType reflect.Type, f reflect.StructField) (resolvedFieldSetter, bool) {
	isPtr := f.Type.Kind() == reflect.Pointer
	var candidates []string
	if isPtr {
		candidates = []string{"SetNillable" + f.Name, "Set" + f.Name}
	} else {
		candidates = []string{"Set" + f.Name}
	}

	// Pass 1: direct assignment (SetNillable<F>(*T), Set<F>(*T), or Set<F>(T)).
	for _, mName := range candidates {
		m, ok := builderType.MethodByName(mName)
		if !ok {
			continue
		}
		// Method on reflect.Type includes receiver as In(0), so 1 arg => NumIn() == 2.
		if m.Type.NumIn() != 2 || m.Type.IsVariadic() {
			continue
		}
		if f.Type.AssignableTo(m.Type.In(1)) {
			return resolvedFieldSetter{methodName: mName, kind: setterDirect}, true
		}
	}

	// Pass 2: pointer field dereferenced into Set<F>(T) when no SetNillable<F> exists
	// (e.g. UploadSession.Head *[]byte -> SetHead([]byte)).
	if isPtr {
		mName := "Set" + f.Name
		if m, ok := builderType.MethodByName(mName); ok && m.Type.NumIn() == 2 && !m.Type.IsVariadic() {
			if f.Type.Elem().AssignableTo(m.Type.In(1)) {
				return resolvedFieldSetter{methodName: mName, kind: setterDeref}, true
			}
		}
	}

	return resolvedFieldSetter{}, false
}

// applyFields copies every persisted field from a source entity struct (rowElem,
// the dereferenced *X) onto a create builder by calling the matching generated
// setter via reflection. Pointer fields use SetNillable<Field> when available
// (scalar optionals), fall back to Set<Field>(*T) (JSON pointer fields), or
// dereference into Set<Field>(T) when non-nil (e.g. *[]byte). Any exported
// persisted field with no compatible setter fails loud so no column can be
// silently dropped. The relationship FK columns (e.g. ProjectID, OwnerID) are
// ordinary fields and are copied the same way, preserving edges.
func applyFields(builder, rowElem reflect.Value) error {
	builderType := builder.Type()
	t := rowElem.Type()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if isIgnoredEntityField(f) {
			continue
		}
		rs, ok := resolveFieldSetter(builderType, f)
		if !ok {
			return fmt.Errorf("no compatible setter found for %s.%s (%s)", t.Name(), f.Name, f.Type)
		}
		fv := rowElem.Field(i)
		switch rs.kind {
		case setterDirect:
			builder.MethodByName(rs.methodName).Call([]reflect.Value{fv})
		case setterDeref:
			if fv.IsNil() {
				continue
			}
			elem := fv.Elem()
			// Ent's scanner for nillable []byte (e.g. UploadSession.Head)
			// allocates new([]byte), leaving a non-nil pointer to a nil slice
			// when the SQL column is NULL. Leave the field unset so the target
			// receives SQL NULL rather than an empty value.
			if (elem.Kind() == reflect.Slice || elem.Kind() == reflect.Map) && elem.IsNil() {
				continue
			}
			builder.MethodByName(rs.methodName).Call([]reflect.Value{elem})
		}
	}
	return nil
}

// createBulk runs client.CreateBulk(builders...).Save(ctx) and returns the
// number of rows written.
func createBulk(ctx context.Context, client reflect.Value, builders []reflect.Value) (int, error) {
	if len(builders) == 0 {
		return 0, nil
	}
	builderType := builders[0].Type() // *XCreate
	slice := reflect.MakeSlice(reflect.SliceOf(builderType), len(builders), len(builders))
	for i, b := range builders {
		slice.Index(i).Set(b)
	}
	bulk := client.MethodByName("CreateBulk").CallSlice([]reflect.Value{slice})[0]
	out := bulk.MethodByName("Save").Call([]reflect.Value{reflect.ValueOf(ctx)})
	if err := asError(out[1]); err != nil {
		return 0, err
	}
	return out[0].Len(), nil
}

// asError converts a reflect.Value holding an error interface to a Go error.
func asError(v reflect.Value) error {
	if v.IsNil() {
		return nil
	}
	return v.Interface().(error)
}
