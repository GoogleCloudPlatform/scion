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

//go:build integration

package servermigrate

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	entschema "entgo.io/ent/dialect/sql/schema"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/migrate"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// seedAllRemainingEntTables reflectively seeds at least one row into every Ent
// table in ent.EntityTables that is not already present in seededPKs, in
// topological FK order. Any field type it cannot synthesize fails the test,
// acting as a CI guard when new entities or field types are added (§6.2).
func seedAllRemainingEntTables(t *testing.T, ctx context.Context, c *ent.Client, seededPKs map[string]any, now time.Time) {
	t.Helper()

	entByTable := make(map[string]ent.EntityTable, len(ent.EntityTables))
	for _, et := range ent.EntityTables {
		entByTable[et.Table] = et
	}

	migrateByTable := make(map[string]*entschema.Table, len(migrate.Tables))
	names := make([]string, 0, len(ent.EntityTables))
	deps := make(map[string]map[string]struct{}, len(ent.EntityTables))
	for _, mt := range migrate.Tables {
		migrateByTable[mt.Name] = mt
		if _, isEnt := entByTable[mt.Name]; !isEnt {
			continue
		}
		names = append(names, mt.Name)
		for _, fk := range mt.ForeignKeys {
			if fk.RefTable == nil {
				continue
			}
			if deps[mt.Name] == nil {
				deps[mt.Name] = make(map[string]struct{})
			}
			deps[mt.Name][fk.RefTable.Name] = struct{}{}
		}
	}

	ordered, err := topoSort(names, deps)
	if err != nil {
		t.Fatalf("topoSort Ent tables for reflective seeder: %v", err)
	}

	clientVal := reflect.ValueOf(c).Elem()
	for _, tbl := range ordered {
		if _, already := seededPKs[tbl]; already {
			continue
		}
		et := entByTable[tbl]
		mt := migrateByTable[tbl]
		pk := seedOneEntRow(t, ctx, clientVal, et, mt, seededPKs, now)
		seededPKs[tbl] = pk
	}
}

func seedOneEntRow(
	t *testing.T,
	ctx context.Context,
	clientVal reflect.Value,
	et ent.EntityTable,
	mt *entschema.Table,
	seededPKs map[string]any,
	now time.Time,
) any {
	t.Helper()

	colMeta := make(map[string]*entschema.Column, len(mt.Columns))
	for _, col := range mt.Columns {
		colMeta[col.Name] = col
	}
	fkRef := make(map[string]string, len(mt.ForeignKeys))
	for _, fk := range mt.ForeignKeys {
		if fk.RefTable != nil && len(fk.Columns) == 1 {
			fkRef[fk.Columns[0].Name] = fk.RefTable.Name
		}
	}

	entityClient := clientVal.FieldByName(et.Client)
	if !entityClient.IsValid() {
		t.Fatalf("reflective seeder: ent.Client has no field %q (%s)", et.Client, et.Table)
	}
	builder := entityClient.MethodByName("Create").Call(nil)[0]
	builderType := builder.Type()

	// Derive entity struct type from Query().All() return type ([]*ent.X, error).
	queryType := entityClient.Type().MethodByName
	qm, ok := queryType("Query")
	if !ok {
		t.Fatalf("reflective seeder: %s has no Query()", et.Client)
	}
	allM, ok := qm.Type.Out(0).MethodByName("All")
	if !ok {
		t.Fatalf("reflective seeder: %s Query has no All()", et.Client)
	}
	entityType := allM.Type.Out(0).Elem().Elem()

	// Table-specific field overrides to satisfy cross-column SQL CHECK
	// constraints and required non-nullable pointer JSON fields declared in
	// pkg/ent/schema.
	checkOverrides := map[string]map[string]any{
		"agent_delegation_grants": {
			"boundary_kind": "hub",
		},
		"message_policies": {
			"chain": store.MessagePolicyChain{
				Version: store.MessagePolicyChainVersion,
				Steps: []store.MessagePolicyStep{
					{
						ID:      "v1",
						Role:    store.MessagePolicyStepRoleViolation,
						Dialect: store.MessagePolicyStepDialectCEL,
						Expr:    "false",
					},
				},
			},
		},
		"user_access_tokens": {
			"boundary_kind": "hub",
		},
		"mcp_oauth_grants": {
			"boundary_kind": "hub",
		},
		"mcp_oauth_access_tokens": {
			"boundary_kind": "hub",
		},
		"scheduled_exec_runs": {
			"fire_id": nil,
		},
	}

	for i := 0; i < entityType.NumField(); i++ {
		sf := entityType.Field(i)
		if sf.PkgPath != "" || sf.Name == "Edges" || sf.Name == "config" || sf.Name == "selectValues" {
			continue
		}

		colName := inferColumnName(sf, et.PK, colMeta)
		col := colMeta[colName]

		if tblOverrides, ok := checkOverrides[et.Table]; ok {
			if ov, ok := tblOverrides[colName]; ok {
				if ov != nil {
					callSetter(t, builder, builderType, sf, ov)
				}
				continue
			}
		}

		// Satisfy FK columns using the parent's seeded PK.
		if refTable, isFK := fkRef[colName]; isFK {
			parentPK, ok := seededPKs[refTable]
			if !ok {
				t.Fatalf("reflective seeder: %s.%s references %s which has no seeded PK", et.Table, colName, refTable)
			}
			callSetter(t, builder, builderType, sf, parentPK)
			continue
		}

		// Optional pointer fields (other than FKs handled above) can remain nil.
		if sf.Type.Kind() == reflect.Pointer {
			continue
		}

		// If the column has a DB/Ent default and is not an Increment PK, let Ent
		// apply its own default unless it's a required non-default field.
		if col != nil && col.Default != nil && !col.Increment && sf.Name != "ID" {
			continue
		}

		val := synthesizeFieldValue(t, et.Table, sf, col, now)
		callSetter(t, builder, builderType, sf, val)
	}

	out := builder.MethodByName("Save").Call([]reflect.Value{reflect.ValueOf(ctx)})
	if !out[1].IsNil() {
		err := out[1].Interface().(error)
		t.Fatalf("reflective seeder: saving %s (%s): %v", et.Table, et.Client, err)
	}
	saved := out[0].Elem()
	return saved.FieldByName("ID").Interface()
}

func inferColumnName(sf reflect.StructField, pkCol string, colMeta map[string]*entschema.Column) string {
	if sf.Name == "ID" {
		return pkCol
	}
	if tag := sf.Tag.Get("json"); tag != "" && tag != "-" {
		name := strings.Split(tag, ",")[0]
		if _, ok := colMeta[name]; ok {
			return name
		}
	}
	snake := camelToSnake(sf.Name)
	if _, ok := colMeta[snake]; ok {
		return snake
	}
	return snake
}

func camelToSnake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if i > 0 && r >= 'A' && r <= 'Z' {
			prev := rune(s[i-1])
			nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
			if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || nextLower {
				b.WriteByte('_')
			}
		}
		if r >= 'A' && r <= 'Z' {
			b.WriteRune(r - 'A' + 'a')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func callSetter(t *testing.T, builder reflect.Value, builderType reflect.Type, sf reflect.StructField, val any) {
	t.Helper()
	rv := reflect.ValueOf(val)
	if sf.Type.Kind() == reflect.Pointer {
		if m, ok := builderType.MethodByName("SetNillable" + sf.Name); ok && m.Type.NumIn() == 2 {
			ptr := reflect.New(sf.Type.Elem())
			ptr.Elem().Set(convertAssignable(t, sf, rv, sf.Type.Elem()))
			builder.MethodByName("SetNillable" + sf.Name).Call([]reflect.Value{ptr})
			return
		}
		if m, ok := builderType.MethodByName("Set" + sf.Name); ok && m.Type.NumIn() == 2 {
			argType := m.Type.In(1)
			if argType.Kind() == reflect.Pointer {
				ptr := reflect.New(argType.Elem())
				ptr.Elem().Set(convertAssignable(t, sf, rv, argType.Elem()))
				builder.MethodByName("Set" + sf.Name).Call([]reflect.Value{ptr})
			} else {
				builder.MethodByName("Set" + sf.Name).Call([]reflect.Value{convertAssignable(t, sf, rv, argType)})
			}
			return
		}
		t.Fatalf("reflective seeder: no setter for pointer field %s (%s) on %s", sf.Name, sf.Type, builderType)
	}
	m, ok := builderType.MethodByName("Set" + sf.Name)
	if !ok || m.Type.NumIn() != 2 {
		t.Fatalf("reflective seeder: no Set%s on %s", sf.Name, builderType)
	}
	builder.MethodByName("Set" + sf.Name).Call([]reflect.Value{convertAssignable(t, sf, rv, m.Type.In(1))})
}

func convertAssignable(t *testing.T, sf reflect.StructField, rv reflect.Value, target reflect.Type) reflect.Value {
	t.Helper()
	if rv.Type().AssignableTo(target) {
		return rv
	}
	if rv.Type().ConvertibleTo(target) {
		return rv.Convert(target)
	}
	if target.Kind() == reflect.String {
		if s, ok := rv.Interface().(fmt.Stringer); ok {
			return reflect.ValueOf(s.String()).Convert(target)
		}
	}
	t.Fatalf("reflective seeder: cannot assign %s to %s for field %s", rv.Type(), target, sf.Name)
	return reflect.Value{}
}

var (
	uuidType       = reflect.TypeOf(uuid.UUID{})
	timeType       = reflect.TypeOf(time.Time{})
	rawMessageType = reflect.TypeOf(json.RawMessage{})
)

func synthesizeFieldValue(t *testing.T, table string, sf reflect.StructField, col *entschema.Column, now time.Time) any {
	t.Helper()

	if col != nil && len(col.Enums) > 0 {
		return reflect.ValueOf(col.Enums[0]).Convert(sf.Type).Interface()
	}

	switch sf.Type {
	case uuidType:
		return uuid.New()
	case timeType:
		return now
	case rawMessageType:
		return json.RawMessage(`{"seeded":true}`)
	}

	switch sf.Type.Kind() {
	case reflect.String:
		s := fmt.Sprintf("seed-%s-%s", table, strings.ToLower(sf.Name))
		if col != nil && col.Size > 0 && int64(len(s)) > col.Size {
			s = s[:col.Size]
		}
		return reflect.ValueOf(s).Convert(sf.Type).Interface()
	case reflect.Bool:
		return true
	case reflect.Int:
		if col != nil && col.Increment {
			return 10
		}
		return 1
	case reflect.Int32:
		return int32(1)
	case reflect.Int64:
		if col != nil && col.Increment {
			return int64(10)
		}
		return int64(1)
	case reflect.Uint:
		return uint(1)
	case reflect.Uint32:
		return uint32(1)
	case reflect.Uint64:
		return uint64(1)
	case reflect.Float32:
		return float32(1.5)
	case reflect.Float64:
		return float64(1.5)
	case reflect.Slice:
		if sf.Type.Elem().Kind() == reflect.Uint8 {
			return []byte("seed-bytes")
		}
		if sf.Type.Elem().Kind() == reflect.String {
			return []string{"seed"}
		}
		return reflect.MakeSlice(sf.Type, 0, 0).Interface()
	case reflect.Map:
		if sf.Type.Key().Kind() == reflect.String && sf.Type.Elem().Kind() == reflect.String {
			return map[string]string{"seed": "ok"}
		}
		if sf.Type.Key().Kind() == reflect.String && sf.Type.Elem().Kind() == reflect.Interface {
			return map[string]any{"seed": true}
		}
		return reflect.MakeMap(sf.Type).Interface()
	case reflect.Struct:
		return reflect.New(sf.Type).Elem().Interface()
	default:
		t.Fatalf("reflective seeder: unsupported field type %s on %s.%s", sf.Type, table, sf.Name)
		return nil
	}
}

// TestReflectiveSeeder_AllEntTables_SQLite exercises seedAllTablesSQLiteSource
// without requiring PostgreSQL so every Ent table (including required pointer
// JSON fields such as message_policies.chain) is verified to seed cleanly.
func TestReflectiveSeeder_AllEntTables_SQLite(t *testing.T) {
	ctx := context.Background()
	srcPath := t.TempDir() + "/seed.db"
	_ = seedAllTablesSQLiteSource(t, ctx, srcPath)

	c, err := entc.OpenSQLiteReadOnly("file:" + srcPath + "?cache=shared")
	if err != nil {
		t.Fatalf("open seeded sqlite: %v", err)
	}
	defer func() { _ = c.Close() }()

	pols, err := c.MessagePolicy.Query().All(ctx)
	if err != nil {
		t.Fatalf("query message_policies: %v", err)
	}
	if len(pols) != 1 {
		t.Fatalf("expected 1 seeded message_policies row, got %d", len(pols))
	}
	if pols[0].Chain == nil || pols[0].Chain.Version != store.MessagePolicyChainVersion || len(pols[0].Chain.Steps) != 1 {
		t.Fatalf("expected valid step-based chain on seeded message_policy, got %+v", pols[0].Chain)
	}
}
