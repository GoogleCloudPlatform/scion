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
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
)

// TestEntityTables_MatchesEntClientFields guards design §6.1 item 1:
// every *XClient field of ent.Client appears in generated ent.EntityTables
// and vice versa, with valid metadata.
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

// TestEntityTables_AllHaveSetID guards design §6.1 item 3:
// every Ent entity's *XCreate builder must expose SetID accepting the entity's
// ID field type. Implicit-ID schemas lack SetID and would fail at migration
// time; declaring field.Int("id").Immutable() (or an explicit typed ID) keeps
// primary keys preserved during copy.
func TestEntityTables_AllHaveSetID(t *testing.T) {
	clientType := reflect.TypeOf(ent.Client{})
	for _, et := range ent.EntityTables {
		f, ok := clientType.FieldByName(et.Client)
		if !ok {
			t.Errorf("%s: no field %q on ent.Client", et.Table, et.Client)
			continue
		}
		createMethod, ok := f.Type.MethodByName("Create")
		if !ok {
			t.Errorf("%s (%s): client type %s has no Create() method", et.Table, et.Client, f.Type)
			continue
		}
		if createMethod.Type.NumOut() != 1 {
			t.Errorf("%s (%s): unexpected Create() signature %s", et.Table, et.Client, createMethod.Type)
			continue
		}
		builderType := createMethod.Type.Out(0) // *ent.XCreate
		setID, ok := builderType.MethodByName("SetID")
		if !ok {
			t.Errorf("%s (%s): builder %s lacks SetID method; declare an explicit id field in pkg/ent/schema",
				et.Table, et.Client, builderType)
			continue
		}
		// Method on type includes receiver as In(0), so 1 arg => NumIn() == 2.
		if setID.Type.NumIn() != 2 || setID.Type.IsVariadic() {
			t.Errorf("%s (%s): unexpected SetID signature %s", et.Table, et.Client, setID.Type)
		}
	}
}

// TestEntityTables_AllFieldsHaveSetters guards against silent column drops:
// for every Ent entity in ent.EntityTables, every exported persisted field on
// ent.X must resolve to a compatible setter on *ent.XCreate via
// resolveFieldSetter (the same helper applyFields uses at runtime).
func TestEntityTables_AllFieldsHaveSetters(t *testing.T) {
	clientType := reflect.TypeOf(ent.Client{})
	for _, et := range ent.EntityTables {
		f, ok := clientType.FieldByName(et.Client)
		if !ok {
			t.Errorf("%s: no field %q on ent.Client", et.Table, et.Client)
			continue
		}
		createMethod, ok := f.Type.MethodByName("Create")
		if !ok || createMethod.Type.NumOut() != 1 {
			t.Errorf("%s (%s): missing Create() on %s", et.Table, et.Client, f.Type)
			continue
		}
		builderType := createMethod.Type.Out(0) // *ent.XCreate

		queryMethod, ok := f.Type.MethodByName("Query")
		if !ok || queryMethod.Type.NumOut() != 1 {
			t.Errorf("%s (%s): missing Query() on %s", et.Table, et.Client, f.Type)
			continue
		}
		allMethod, ok := queryMethod.Type.Out(0).MethodByName("All")
		if !ok || allMethod.Type.NumOut() < 1 {
			t.Errorf("%s (%s): missing Query().All() on %s", et.Table, et.Client, f.Type)
			continue
		}
		// All() returns ([]*ent.X, error) -> Elem() is *ent.X -> Elem() is ent.X.
		entityType := allMethod.Type.Out(0).Elem().Elem()

		for i := 0; i < entityType.NumField(); i++ {
			sf := entityType.Field(i)
			if isIgnoredEntityField(sf) {
				continue
			}
			if _, ok := resolveFieldSetter(builderType, sf); !ok {
				t.Errorf("%s (%s): field %s (%s) has no compatible setter on %s",
					et.Table, et.Client, sf.Name, sf.Type, builderType)
			}
		}
	}
}

// TestEntityTables_AllColumnsCoveredByExportedFields guards against Ent edges
// declared without .Field(): such edges add a database column to et.Columns
// (and an unexported FK field on ent.X) that applyFields would skip because
// only exported fields are copied. Keying on et.Columns catches any column
// that does not correspond to a persisted exported field with a setter.
func TestEntityTables_AllColumnsCoveredByExportedFields(t *testing.T) {
	clientType := reflect.TypeOf(ent.Client{})
	for _, et := range ent.EntityTables {
		f, ok := clientType.FieldByName(et.Client)
		if !ok {
			t.Errorf("%s: no field %q on ent.Client", et.Table, et.Client)
			continue
		}
		createMethod, ok := f.Type.MethodByName("Create")
		if !ok || createMethod.Type.NumOut() != 1 {
			continue
		}
		builderType := createMethod.Type.Out(0)
		queryMethod, ok := f.Type.MethodByName("Query")
		if !ok || queryMethod.Type.NumOut() != 1 {
			continue
		}
		allMethod, ok := queryMethod.Type.Out(0).MethodByName("All")
		if !ok || allMethod.Type.NumOut() < 1 {
			continue
		}
		entityType := allMethod.Type.Out(0).Elem().Elem()

		// Count exported persisted fields that have a compatible setter, and
		// collect any unexported FK-like fields (which Ent emits for edges
		// without .Field()).
		mappedFields := 0
		var unexportedFKs []string
		for i := 0; i < entityType.NumField(); i++ {
			sf := entityType.Field(i)
			if sf.PkgPath != "" {
				if sf.Name != "config" && sf.Name != "selectValues" {
					unexportedFKs = append(unexportedFKs, sf.Name)
				}
				continue
			}
			if isIgnoredEntityField(sf) {
				continue
			}
			if _, ok := resolveFieldSetter(builderType, sf); ok {
				mappedFields++
			}
		}
		if len(unexportedFKs) > 0 {
			t.Errorf("%s (%s): unexported entity fields %v (likely edge without .Field()); applyFields would silently skip those columns",
				et.Table, et.Client, unexportedFKs)
		}
		if mappedFields != len(et.Columns) {
			t.Errorf("%s (%s): exported mapped fields = %d, want len(et.Columns) = %d (columns=%v)",
				et.Table, et.Client, mappedFields, len(et.Columns), et.Columns)
		}
	}
}

// TestApplyFields_FailsLoudOnUnmappedField verifies that applyFields returns
// an error rather than silently dropping any exported persisted field that has
// no compatible setter on the target builder.
func TestApplyFields_FailsLoudOnUnmappedField(t *testing.T) {
	type syntheticRow struct {
		ID            uuid.UUID
		UnmappedField string
	}
	builder := reflect.ValueOf(ent.NewClient().User.Create())
	row := reflect.ValueOf(syntheticRow{
		ID:            uuid.New(),
		UnmappedField: "must-not-be-silently-dropped",
	})
	err := applyFields(builder, row)
	if err == nil {
		t.Fatal("expected applyFields to fail on unmapped exported field, got nil")
	}
	if !strings.Contains(err.Error(), "UnmappedField") {
		t.Errorf("expected error naming UnmappedField, got: %v", err)
	}
}

// TestRowsPerStmt_WithinPostgresBindParamLimit guards design §6.1 item 5:
// rowsPerStmt * len(Columns) must never exceed PostgreSQL's 65,535 bind
// parameter limit for any Ent entity, even at an unbounded userMax.
func TestRowsPerStmt_WithinPostgresBindParamLimit(t *testing.T) {
	const pgMaxBindParams = 65535
	var foundAgent bool
	for _, et := range ent.EntityTables {
		rows := RowsPerStmt(len(et.Columns), math.MaxInt)
		if rows < 1 {
			t.Errorf("%s: RowsPerStmt returned %d, want >= 1", et.Table, rows)
		}
		if params := rows * len(et.Columns); params > pgMaxBindParams {
			t.Errorf("%s (%d cols): RowsPerStmt=%d produces %d params > %d",
				et.Table, len(et.Columns), rows, params, pgMaxBindParams)
		}
		if et.Table == "agents" {
			foundAgent = true
			defaultRows := RowsPerStmt(len(et.Columns), 0)
			if defaultRows >= DefaultMaxRows && len(et.Columns)*DefaultMaxRows > pgBindParamBudget {
				t.Errorf("agents (%d cols): expected default batch size to clamp below %d, got %d",
					len(et.Columns), DefaultMaxRows, defaultRows)
			}
			if defaultRows*len(et.Columns) > pgBindParamBudget {
				t.Errorf("agents (%d cols): default RowsPerStmt=%d exceeds bindParamBudget %d",
					len(et.Columns), defaultRows, pgBindParamBudget)
			}
		}
	}
	if !foundAgent {
		t.Fatal("agents table not found in ent.EntityTables")
	}
}

// TestMigrationRowFilters_KeysMatchEntityTables guards design §6.1 item 8:
// every key in migrationRowFilters must match an entity in ent.EntityTables,
// and AgentSessionMetrics must retain its NeedsAll deduplication filter.
func TestMigrationRowFilters_KeysMatchEntityTables(t *testing.T) {
	entities := make(map[string]bool, len(ent.EntityTables))
	for _, et := range ent.EntityTables {
		entities[et.Client] = true
	}

	if !entities["AgentSessionMetrics"] {
		t.Fatal("AgentSessionMetrics is missing from ent.EntityTables")
	}
	f, ok := migrationRowFilters["AgentSessionMetrics"]
	if !ok || f.Fn == nil {
		t.Fatal("AgentSessionMetrics has no entry in migrationRowFilters: source rows colliding on its unique (agent_id, session_id, started_at) index would abort the copy")
	}
	if !f.NeedsAll {
		t.Fatal("AgentSessionMetrics row filter must declare NeedsAll: true for cross-row deduplication")
	}

	for name, rf := range migrationRowFilters {
		if !entities[name] {
			t.Errorf("migrationRowFilters has %q, which is not in ent.EntityTables", name)
		}
		if rf.Fn == nil {
			t.Errorf("migrationRowFilters[%q] has nil Fn", name)
		}
	}
}

// TestDedupAgentSessionMetricsRows pins the keep-earliest rule without a
// database: per (agent, session, segment start) the row with the lowest
// created_at wins, ties broken by the lower id; started_at is compared as an
// instant at microsecond precision; distinct segments and distinct sessions
// are all kept.
func TestDedupAgentSessionMetricsRows(t *testing.T) {
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	created := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	lowID := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	highID := uuid.MustParse("00000000-0000-0000-0000-000000000002")

	row := func(id uuid.UUID, session string, startedAt, createdAt time.Time) *ent.AgentSessionMetrics {
		return &ent.AgentSessionMetrics{ID: id, AgentID: "agent-a", SessionID: session, StartedAt: startedAt, CreatedAt: createdAt}
	}
	later := row(uuid.New(), "s1", start, created.Add(time.Minute))
	earliest := row(uuid.New(), "s1", start, created)
	// Same instant as start, in another location: still the same key.
	sameKeyOtherZone := row(uuid.New(), "s1", start.In(time.FixedZone("x", 3600)), created.Add(2*time.Minute))
	tieHigh := row(highID, "s2", start, created)
	tieLow := row(lowID, "s2", start, created)
	otherSegment := row(uuid.New(), "s1", start.Add(time.Hour), created.Add(time.Hour))
	// Starts half a second apart are distinct segments, so a key at second
	// precision would wrongly merge them.
	subSecondA := row(uuid.New(), "s3", start, created)
	subSecondB := row(uuid.New(), "s3", start.Add(500*time.Millisecond), created)
	// Starts that differ only below a microsecond are one key in Postgres:
	// pgx truncates to microseconds, so both become start+1us (rounding would
	// split them into 1us and 2us). The earlier stored row wins.
	subMicroEarlier := row(uuid.New(), "s4", start.Add(1400*time.Nanosecond), created)
	subMicroLater := row(uuid.New(), "s4", start.Add(1600*time.Nanosecond), created.Add(time.Second))

	in := []*ent.AgentSessionMetrics{later, earliest, sameKeyOtherZone, tieHigh, tieLow, otherSegment,
		subSecondA, subSecondB, subMicroLater, subMicroEarlier}
	rows := make([]reflect.Value, len(in))
	for i, m := range in {
		rows[i] = reflect.ValueOf(m)
	}

	out, dropped := dedupAgentSessionMetricsRows(rows)
	if dropped != 4 {
		t.Errorf("dropped = %d, want 4", dropped)
	}
	var got []*ent.AgentSessionMetrics
	for _, rv := range out {
		got = append(got, rv.Interface().(*ent.AgentSessionMetrics))
	}
	want := []*ent.AgentSessionMetrics{earliest, tieLow, otherSegment, subSecondA, subSecondB, subMicroEarlier}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("kept rows = %v, want %v", sessionMetricsIDs(got), sessionMetricsIDs(want))
	}
}

func sessionMetricsIDs(ms []*ent.AgentSessionMetrics) []uuid.UUID {
	out := make([]uuid.UUID, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}
