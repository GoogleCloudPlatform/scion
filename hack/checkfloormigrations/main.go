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

// Command checkfloormigrations reports schema and migration changes between
// two git revisions that an older binary cannot ignore, so the caller
// (scripts/release/check-downgrade-floor-cut.sh) can require a
// pkg/version.DowngradeFloor bump (ptone/scion#9981).
//
// It compares the generated pkg/ent/migrate/schema.go at both revisions:
//
//   - destructive: a removed table, column, foreign key or CHECK; a changed
//     column (type, nullability, default, size, uniqueness, a removed or
//     renamed enum value); a
//     new column that is NOT NULL without a default; a changed primary key;
//     an added, removed or changed unique index; an added or changed
//     foreign key or CHECK.
//   - safe: a new table, a new nullable or defaulted column, new enum values
//     on an existing column, and an added, removed or changed non-unique index.
//
// It cannot see changes to what stored values mean (for example a sentinel
// value older binaries misread); those still rely on the AGENTS.md rule.
//
// It also reports every added or modified hand-written migration
// (pkg/ent/entc/migrate_*.go, pkg/ent/entc/*_drop.go) and any added or
// removed line mentioning "drop" in pkg/ent/entc/client.go, because value
// rewrites and drops there are invisible in the generated schema.
//
// Usage: go run ./hack/checkfloormigrations --base REV --head REV
//
// Exit status: 0 nothing destructive, 1 destructive changes (one per line
// on stdout), 2 usage or read/parse error.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const schemaPath = "pkg/ent/migrate/schema.go"

type column struct {
	name  string
	attrs map[string]string // field -> source text, excluding Name
}

type index struct {
	unique bool
	desc   string // columns plus every other field, for change detection
}

type table struct {
	name    string
	columns map[string]column
	pk      string
	indexes map[string]index
	fks     map[string]string // symbol -> normalized description
	fkOrder []string          // symbols in declaration order (init() uses ForeignKeys[i])
	checks  map[string]string // name -> expression
}

type schemaModel map[string]*table // SQL table name -> table

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr *os.File) int {
	fs := flag.NewFlagSet("checkfloormigrations", flag.ContinueOnError)
	fs.SetOutput(stderr)
	base := fs.String("base", "", "base revision")
	head := fs.String("head", "HEAD", "head revision")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *base == "" || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "usage: checkfloormigrations --base REV [--head REV]")
		return 2
	}
	findings, err := check(*base, *head)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "checkfloormigrations: %v\n", err)
		return 2
	}
	for _, f := range findings {
		_, _ = fmt.Fprintln(stdout, f)
	}
	if len(findings) > 0 {
		return 1
	}
	return 0
}

func check(base, head string) ([]string, error) {
	baseSrc, err := gitShow(base, schemaPath)
	if err != nil {
		return nil, err
	}
	headSrc, err := gitShow(head, schemaPath)
	if err != nil {
		return nil, err
	}
	var findings []string
	if !bytes.Equal(baseSrc, headSrc) {
		before, err := parseSchema(baseSrc)
		if err != nil {
			return nil, fmt.Errorf("%s at %s: %w", schemaPath, base, err)
		}
		after, err := parseSchema(headSrc)
		if err != nil {
			return nil, fmt.Errorf("%s at %s: %w", schemaPath, head, err)
		}
		findings = append(findings, diffSchema(before, after)...)
	}
	mig, err := handWritten(base, head)
	if err != nil {
		return nil, err
	}
	return append(findings, mig...), nil
}

// gitShow returns REV:PATH, or nil when the path does not exist at REV.
func gitShow(rev, path string) ([]byte, error) {
	if out, err := exec.Command("git", "rev-parse", "-q", "--verify", rev+"^{commit}").Output(); err != nil || len(out) == 0 {
		return nil, fmt.Errorf("unknown revision %q", rev)
	}
	out, err := exec.Command("git", "show", rev+":"+path).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, nil
		}
		return nil, err
	}
	return out, nil
}

var (
	migrationFileRE = regexp.MustCompile(`^pkg/ent/entc/(migrate_[^/]*|[^/]*_drop)\.go$`)
	dropLineRE      = regexp.MustCompile(`(?i)\bdrop`)
)

func handWritten(base, head string) ([]string, error) {
	out, err := exec.Command("git", "diff", "--name-status", "--no-renames", base, head, "--", "pkg/ent/entc").Output()
	if err != nil {
		return nil, fmt.Errorf("git diff %s %s: %w", base, head, err)
	}
	var findings []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		status, path := fields[0], fields[1]
		if strings.HasSuffix(path, "_test.go") || (status != "A" && status != "M") {
			continue
		}
		if migrationFileRE.MatchString(path) {
			verb := "modified"
			if status == "A" {
				verb = "added"
			}
			findings = append(findings, fmt.Sprintf("hand-written migration %s: %s", verb, path))
		}
		if path == "pkg/ent/entc/client.go" && status == "M" {
			diff, err := exec.Command("git", "diff", "-U0", base, head, "--", path).Output()
			if err != nil {
				return nil, fmt.Errorf("git diff %s: %w", path, err)
			}
			for _, d := range strings.Split(string(diff), "\n") {
				if (strings.HasPrefix(d, "+") || strings.HasPrefix(d, "-")) &&
					!strings.HasPrefix(d, "+++") && !strings.HasPrefix(d, "---") && dropLineRE.MatchString(d) {
					findings = append(findings, "drop logic changed in pkg/ent/entc/client.go")
					break
				}
			}
		}
	}
	return findings, nil
}

// --- Parsing the generated schema ------------------------------------------

func parseSchema(src []byte) (schemaModel, error) {
	model := schemaModel{}
	if src == nil {
		return model, nil
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, schemaPath, src, 0)
	if err != nil {
		return nil, err
	}
	columnVars := map[string][]column{} // XColumns -> ordered columns
	tableVars := map[string]*table{}    // XTable -> table
	type pendingTable struct {
		varName string
		lit     *ast.CompositeLit
	}
	var tables []pendingTable

	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			if len(vs.Names) != 1 || len(vs.Values) != 1 {
				continue
			}
			name := vs.Names[0].Name
			switch v := vs.Values[0].(type) {
			case *ast.CompositeLit:
				if strings.HasSuffix(name, "Columns") {
					cols, err := parseColumns(fset, v)
					if err != nil {
						return nil, fmt.Errorf("%s: %w", name, err)
					}
					columnVars[name] = cols
				}
			case *ast.UnaryExpr:
				if lit, ok := v.X.(*ast.CompositeLit); ok && strings.HasSuffix(name, "Table") {
					tables = append(tables, pendingTable{name, lit})
				}
			}
		}
	}

	for _, pt := range tables {
		t, err := parseTable(fset, pt.lit, columnVars)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", pt.varName, err)
		}
		if _, dup := model[t.name]; dup {
			return nil, fmt.Errorf("duplicate table %q", t.name)
		}
		model[t.name] = t
		tableVars[pt.varName] = t
	}

	// init(): CHECK constraints and foreign-key target tables.
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "init" || fn.Body == nil {
			continue
		}
		for _, stmt := range fn.Body.List {
			as, ok := stmt.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
				continue
			}
			lhs := exprString(fset, as.Lhs[0])
			if strings.HasSuffix(lhs, ".Annotation.Checks") {
				t := tableVars[strings.TrimSuffix(lhs, ".Annotation.Checks")]
				lit, ok := as.Rhs[0].(*ast.CompositeLit)
				if t == nil || !ok {
					continue
				}
				for _, elt := range lit.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					t.checks[unquote(fset, kv.Key)] = unquote(fset, kv.Value)
				}
			}
			if m := fkRefRE.FindStringSubmatch(lhs); m != nil {
				t := tableVars[m[1]]
				ref := tableVars[exprString(fset, as.Rhs[0])]
				if t == nil || ref == nil {
					continue
				}
				if i, err := strconv.Atoi(m[2]); err == nil && i < len(t.fkOrder) {
					t.fks[t.fkOrder[i]] += " RefTable=" + ref.name
				}
			}
		}
	}
	return model, nil
}

var fkRefRE = regexp.MustCompile(`^(\w+)\.ForeignKeys\[(\d+)\]\.RefTable$`)

func parseColumns(fset *token.FileSet, lit *ast.CompositeLit) ([]column, error) {
	var cols []column
	for _, elt := range lit.Elts {
		cl, ok := elt.(*ast.CompositeLit)
		if !ok {
			return nil, fmt.Errorf("unexpected column element %s", exprString(fset, elt))
		}
		c := column{attrs: map[string]string{}}
		for _, f := range cl.Elts {
			kv, ok := f.(*ast.KeyValueExpr)
			if !ok {
				return nil, fmt.Errorf("unexpected column field %s", exprString(fset, f))
			}
			key := exprString(fset, kv.Key)
			if key == "Name" {
				c.name = unquote(fset, kv.Value)
				continue
			}
			c.attrs[key] = exprString(fset, kv.Value)
		}
		if c.name == "" {
			return nil, errors.New("column without Name")
		}
		cols = append(cols, c)
	}
	return cols, nil
}

func parseTable(fset *token.FileSet, lit *ast.CompositeLit, columnVars map[string][]column) (*table, error) {
	t := &table{columns: map[string]column{}, indexes: map[string]index{}, fks: map[string]string{}, checks: map[string]string{}}
	resolve := func(e ast.Expr) (string, error) {
		ie, ok := e.(*ast.IndexExpr)
		if !ok {
			return "", fmt.Errorf("unexpected column reference %s", exprString(fset, e))
		}
		cols, ok := columnVars[exprString(fset, ie.X)]
		if !ok {
			return "", fmt.Errorf("unknown columns %s", exprString(fset, ie.X))
		}
		i, err := strconv.Atoi(exprString(fset, ie.Index))
		if err != nil || i < 0 || i >= len(cols) {
			return "", fmt.Errorf("bad column index %s", exprString(fset, e))
		}
		return cols[i].name, nil
	}
	resolveList := func(e ast.Expr) (string, error) {
		cl, ok := e.(*ast.CompositeLit)
		if !ok {
			return "", fmt.Errorf("unexpected column list %s", exprString(fset, e))
		}
		names := make([]string, 0, len(cl.Elts))
		for _, el := range cl.Elts {
			n, err := resolve(el)
			if err != nil {
				return "", err
			}
			names = append(names, n)
		}
		return strings.Join(names, ","), nil
	}
	for _, f := range lit.Elts {
		kv, ok := f.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		switch exprString(fset, kv.Key) {
		case "Name":
			t.name = unquote(fset, kv.Value)
		case "Columns":
			cols, ok := columnVars[exprString(fset, kv.Value)]
			if !ok {
				return nil, fmt.Errorf("unknown columns %s", exprString(fset, kv.Value))
			}
			for _, c := range cols {
				t.columns[c.name] = c
			}
		case "PrimaryKey":
			pk, err := resolveList(kv.Value)
			if err != nil {
				return nil, err
			}
			t.pk = pk
		case "Indexes":
			list, ok := kv.Value.(*ast.CompositeLit)
			if !ok {
				return nil, errors.New("unexpected Indexes")
			}
			for _, el := range list.Elts {
				name, desc, unique, err := describe(fset, el, resolveList, "Name")
				if err != nil {
					return nil, err
				}
				t.indexes[name] = index{unique: unique, desc: desc}
			}
		case "ForeignKeys":
			list, ok := kv.Value.(*ast.CompositeLit)
			if !ok {
				return nil, errors.New("unexpected ForeignKeys")
			}
			for _, el := range list.Elts {
				sym, desc, _, err := describe(fset, el, resolveList, "Symbol")
				if err != nil {
					return nil, err
				}
				t.fks[sym] = desc
				t.fkOrder = append(t.fkOrder, sym)
			}
		}
	}
	if t.name == "" {
		return nil, errors.New("table without Name")
	}
	return t, nil
}

// describe flattens an index or foreign-key literal into its key field and a
// stable description of every other field, resolving column references.
func describe(fset *token.FileSet, e ast.Expr, resolveList func(ast.Expr) (string, error), keyField string) (string, string, bool, error) {
	cl, ok := e.(*ast.CompositeLit)
	if !ok {
		return "", "", false, fmt.Errorf("unexpected element %s", exprString(fset, e))
	}
	var key string
	var unique bool
	var parts []string
	for _, f := range cl.Elts {
		kv, ok := f.(*ast.KeyValueExpr)
		if !ok {
			return "", "", false, fmt.Errorf("unexpected field %s", exprString(fset, f))
		}
		k := exprString(fset, kv.Key)
		switch k {
		case keyField:
			key = unquote(fset, kv.Value)
			continue
		case "Columns", "RefColumns":
			v, err := resolveList(kv.Value)
			if err != nil {
				return "", "", false, err
			}
			parts = append(parts, k+"="+v)
			continue
		case "Unique":
			unique = exprString(fset, kv.Value) == "true"
		}
		parts = append(parts, k+"="+exprString(fset, kv.Value))
	}
	if key == "" {
		return "", "", false, fmt.Errorf("element without %s", keyField)
	}
	sort.Strings(parts)
	return key, strings.Join(parts, " "), unique, nil
}

func exprString(fset *token.FileSet, e ast.Node) string {
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, e); err != nil {
		return fmt.Sprintf("<unprintable %T>", e)
	}
	return strings.Join(strings.Fields(buf.String()), " ")
}

func unquote(fset *token.FileSet, e ast.Expr) string {
	s := exprString(fset, e)
	if u, err := strconv.Unquote(s); err == nil {
		return u
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// --- Classification ----------------------------------------------------------

func diffSchema(before, after schemaModel) []string {
	var out []string
	add := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	for _, name := range sortedKeys(before) {
		b := before[name]
		a, ok := after[name]
		if !ok {
			add("table removed: %s", name)
			continue
		}
		for _, c := range sortedKeys(b.columns) {
			ac, ok := a.columns[c]
			if !ok {
				add("column removed: %s.%s", name, c)
				continue
			}
			if !sameAttrs(b.columns[c].attrs, ac.attrs) && !enumsOnlyGrew(b.columns[c].attrs, ac.attrs) {
				add("column changed: %s.%s (%s -> %s)", name, c, attrString(b.columns[c].attrs), attrString(ac.attrs))
			}
		}
		for _, c := range sortedKeys(a.columns) {
			if _, ok := b.columns[c]; ok {
				continue
			}
			attrs := a.columns[c].attrs
			_, hasDefault := attrs["Default"]
			if attrs["Nullable"] != "true" && !hasDefault {
				add("column added NOT NULL without a default: %s.%s", name, c)
			}
		}
		if b.pk != a.pk {
			add("primary key changed: %s (%s -> %s)", name, b.pk, a.pk)
		}
		for _, i := range sortedKeys(b.indexes) {
			ai, ok := a.indexes[i]
			switch {
			case !ok && b.indexes[i].unique:
				add("unique index removed: %s.%s", name, i)
			case ok && ai.desc != b.indexes[i].desc && (ai.unique || b.indexes[i].unique):
				add("unique index changed: %s.%s", name, i)
			}
		}
		for _, i := range sortedKeys(a.indexes) {
			if _, ok := b.indexes[i]; !ok && a.indexes[i].unique {
				add("unique index added on existing table: %s.%s", name, i)
			}
		}
		diffNamed(name, "foreign key", b.fks, a.fks, add)
		diffNamed(name, "CHECK", b.checks, a.checks, add)
	}
	return out
}

func diffNamed(tableName, kind string, before, after map[string]string, add func(string, ...any)) {
	for _, k := range sortedKeys(before) {
		v, ok := after[k]
		switch {
		case !ok:
			add("%s removed: %s.%s", kind, tableName, k)
		case v != before[k]:
			add("%s changed: %s.%s", kind, tableName, k)
		}
	}
	for _, k := range sortedKeys(after) {
		if _, ok := before[k]; !ok {
			add("%s added on existing table: %s.%s", kind, tableName, k)
		}
	}
}

var quotedRE = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)

// enumsOnlyGrew reports whether the only change is new enum values appended
// or inserted while every old value stays. Older binaries do not validate
// enum values they read, so a pure addition is safe; a removed or renamed
// value is not.
func enumsOnlyGrew(before, after map[string]string) bool {
	if before["Enums"] == "" || after["Enums"] == "" || before["Enums"] == after["Enums"] {
		return false
	}
	strip := func(m map[string]string) map[string]string {
		out := make(map[string]string, len(m))
		for k, v := range m {
			if k != "Enums" {
				out[k] = v
			}
		}
		return out
	}
	if !sameAttrs(strip(before), strip(after)) {
		return false
	}
	have := map[string]bool{}
	for _, m := range quotedRE.FindAllStringSubmatch(after["Enums"], -1) {
		have[m[1]] = true
	}
	for _, m := range quotedRE.FindAllStringSubmatch(before["Enums"], -1) {
		if !have[m[1]] {
			return false
		}
	}
	return true
}

func sameAttrs(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func attrString(m map[string]string) string {
	parts := make([]string, 0, len(m))
	for _, k := range sortedKeys(m) {
		parts = append(parts, k+": "+m[k])
	}
	return strings.Join(parts, ", ")
}
