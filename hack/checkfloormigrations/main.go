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
//     renamed enum value); a new column that is NOT NULL without a default;
//     a changed primary key; an added, removed or changed unique index; a
//     changed foreign key; an added CHECK; a foreign key added on an existing
//     column, or without ON DELETE CASCADE/SET NULL; a new table whose
//     foreign key to an existing table has no ON DELETE action.
//   - safe: a new table, a new nullable or defaulted column, new enum values
//     on an existing column, an added, removed or changed non-unique index,
//     and a foreign key on new nullable columns with ON DELETE CASCADE or
//     SET NULL.
//
// It cannot see changes to what stored values mean (for example a sentinel
// value older binaries misread); those still rely on the AGENTS.md rule.
//
// It also reports hand-written migrations, which the generated schema does
// not show: any added or modified pkg/ent/entc/migrate_*.go, *_drop.go,
// pkg/artifacts/migrate_*.go, pkg/store/entadapter/premigrate*.go and
// cmd/*data_migration*.go or cmd/server_dm_migration.go; non-comment "drop"
// lines added or removed in pkg/ent/entc/client.go; and destructive SQL
// (DROP, RENAME, ALTER COLUMN, UPDATE ... SET, DELETE FROM, ADD COLUMN ...
// NOT NULL without DEFAULT, ADD CONSTRAINT) added to pkg/artifacts/schema.go;
// steps added to the artifacts migration list in pkg/artifacts/store_sql.go
// (a Go-coded apply step, or SQL constants with such statements, wherever in
// pkg/artifacts they are defined); and DDL of that kind added to the webchat
// stores (pkg/hub/webchannel_store*.go, pkg/hub/webchat_*_store*.go), which
// also hold runtime queries. Paths are relative to the repository root.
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
	fkMeta  map[string]fkMeta // symbol -> fields used by the safe-FK rules
	checks  map[string]string // name -> expression
}

type fkMeta struct {
	columns  []string
	onDelete string // source text, e.g. "schema.Cascade"; "" when unset
	refTable string
}

// onDeleteActs reports whether the action lets an older binary that does not
// know the foreign key keep deleting parent rows.
func (m fkMeta) onDeleteActs() bool {
	return m.onDelete == "schema.Cascade" || m.onDelete == "schema.SetNull"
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

// gitShow returns REV:PATH, or nil when the path is not in REV's tree.
// Existence comes from the tree (no blob needed), so a blob that cannot be
// read (for example a failed on-demand fetch in a blobless clone) is an
// error, never "absent".
func gitShow(rev, path string) ([]byte, error) {
	if out, err := exec.Command("git", "rev-parse", "-q", "--verify", rev+"^{commit}").Output(); err != nil || len(out) == 0 {
		return nil, fmt.Errorf("unknown revision %q", rev)
	}
	tree, err := exec.Command("git", "ls-tree", "--full-tree", "--name-only", rev, "--", path).Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s -- %s: %w", rev, path, err)
	}
	if strings.TrimSpace(string(tree)) == "" {
		return nil, nil
	}
	out, err := exec.Command("git", "show", rev+":"+path).Output()
	if err != nil {
		return nil, fmt.Errorf("git show %s:%s: %w", rev, path, err)
	}
	return out, nil
}

// Hand-written migrations outside the generated schema. A file match flags
// any added or modified file; a line match flags only matching added or
// removed lines that are not comments.
var (
	migrationFileREs = []*regexp.Regexp{
		regexp.MustCompile(`^pkg/ent/entc/(migrate_[^/]*|[^/]*_drop)\.go$`),
		regexp.MustCompile(`^pkg/artifacts/migrate_[^/]*\.go$`),
		regexp.MustCompile(`^pkg/store/entadapter/premigrate[^/]*\.go$`),
		regexp.MustCompile(`^cmd/([^/]*data_migration[^/]*|server_dm_migration)\.go$`),
		regexp.MustCompile(`^pkg/brokerlayout/apply_unix\.go$`),
	}
	// notMigrationFiles match a migration file pattern but hold no
	// migration: keep each entry's reason next to it. A file listed here
	// that later gains migration logic must be removed from the list.
	notMigrationFiles = map[string]string{
		// Transaction-bound ent client for the SQLite-to-Postgres copy in
		// pkg/servermigrate (GoogleCloudPlatform/scion#5994); no schema or
		// stored-value change.
		"pkg/ent/entc/migrate_copy.go": "ent client helper for server migrate",
	}
	// client.go: added or removed drop logic in AutoMigrate.
	entcClientRE = regexp.MustCompile(`^pkg/ent/entc/client\.go$`)
	dropLineRE   = regexp.MustCompile(`(?i)\bdrop`)
	// Raw-SQL migration ladders: added destructive DDL, plus value rewrites
	// in the artifacts ladder (a pure migration file). The webchat stores mix
	// migrations with runtime queries, so only DDL counts there. Additive
	// steps (CREATE TABLE/INDEX, nullable or defaulted ADD COLUMN) stay quiet.
	ladderFileRE   = regexp.MustCompile(`^pkg/artifacts/schema\.go$`)
	ladderListPath = "pkg/artifacts/store_sql.go"
	ladderEntryRE  = regexp.MustCompile(`^\{\s*name:\s*(\w+)(.*)\}`)
	ladderSQLRefRE = regexp.MustCompile(`\b(?:sqlite|postgres):\s*(\w+)`)
	addConstraint  = regexp.MustCompile(`(?i)\badd\s+constraint\b`)
	ddlFileRE      = regexp.MustCompile(`^pkg/hub/(?:webchat/)?(webchannel_store|webchat_[a-z]+_store)[^/]*\.go$`)
	ddlLineRE      = regexp.MustCompile(`(?i)\b(drop|rename|alter\s+column)\b`)
	rewriteLineRE  = regexp.MustCompile(`(?i)\b(update\s+\w+\s+set|delete\s+from)\b`)
	addColumnRE    = regexp.MustCompile(`(?i)\badd\s+column\b`)
	notNullRE      = regexp.MustCompile(`(?i)\bnot\s+null\b`)
	defaultRE      = regexp.MustCompile(`(?i)\bdefault\b`)
	migrationPaths = []string{"pkg/ent/entc", "pkg/artifacts", "pkg/store/entadapter", "pkg/hub", "cmd", "pkg/brokerlayout"}
)

func handWritten(base, head string) ([]string, error) {
	args := []string{"diff", "--name-status", "--no-renames", base, head, "--"}
	for _, p := range migrationPaths {
		args = append(args, ":(top)"+p)
	}
	out, err := exec.Command("git", args...).Output()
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
		for _, re := range migrationFileREs {
			if _, skip := notMigrationFiles[path]; skip {
				break
			}
			if re.MatchString(path) {
				verb := "modified"
				if status == "A" {
					verb = "added"
				}
				findings = append(findings, fmt.Sprintf("hand-written migration %s: %s", verb, path))
				break
			}
		}
		switch {
		case entcClientRE.MatchString(path) && status == "M":
			hit, err := changedLines(base, head, path, true, func(l string) bool { return dropLineRE.MatchString(l) })
			if err != nil {
				return nil, err
			}
			if hit != "" {
				findings = append(findings, "drop logic changed in "+path+": "+hit)
			}
		case path == ladderListPath && status == "M":
			ladder, err := artifactsLadder(base, head)
			if err != nil {
				return nil, err
			}
			findings = append(findings, ladder...)
		case ladderFileRE.MatchString(path) || ddlFileRE.MatchString(path):
			ladder := ladderFileRE.MatchString(path)
			hit, err := changedLines(base, head, path, false, func(l string) bool { return destructiveSQL(l, ladder) })
			if err != nil {
				return nil, err
			}
			if hit != "" {
				findings = append(findings, "destructive SQL migration step in "+path+": "+hit)
			}
		}
	}
	return findings, nil
}

// destructiveSQL reports whether one line of SQL drops, renames or alters a
// column, adds a constraint, or adds a NOT NULL column without a default;
// with rewrites, also UPDATE ... SET and DELETE FROM.
func destructiveSQL(line string, rewrites bool) bool {
	return ddlLineRE.MatchString(line) || addConstraint.MatchString(line) ||
		(rewrites && rewriteLineRE.MatchString(line)) ||
		(addColumnRE.MatchString(line) && notNullRE.MatchString(line) && !defaultRE.MatchString(line))
}

// artifactsLadder classifies steps added to the artifacts migration list in
// pkg/artifacts/store_sql.go: a Go-coded step (apply:) is a hand-written data
// migration; an SQL step is classified by the text of the constants it
// names, wherever in pkg/artifacts they are defined.
func artifactsLadder(base, head string) ([]string, error) {
	diff, err := exec.Command("git", "diff", "-U0", base, head, "--", ":(top)"+ladderListPath).Output()
	if err != nil {
		return nil, fmt.Errorf("git diff %s: %w", ladderListPath, err)
	}
	var consts map[string]string
	var findings []string
	for _, d := range strings.Split(string(diff), "\n") {
		if !strings.HasPrefix(d, "+") || strings.HasPrefix(d, "+++") {
			continue
		}
		m := ladderEntryRE.FindStringSubmatch(strings.TrimSpace(d[1:]))
		if m == nil {
			continue
		}
		name, rest := m[1], m[2]
		if strings.Contains(rest, "apply:") {
			findings = append(findings, "Go-coded artifacts migration step added: "+name)
		}
		for _, ref := range ladderSQLRefRE.FindAllStringSubmatch(rest, -1) {
			if consts == nil {
				if consts, err = packageConsts(head, "pkg/artifacts"); err != nil {
					return nil, err
				}
			}
			text, ok := consts[ref[1]]
			if !ok {
				return nil, fmt.Errorf("artifacts migration %s: constant %s not found in pkg/artifacts at %s", name, ref[1], head)
			}
			for _, l := range strings.Split(text, "\n") {
				l = strings.TrimSpace(l)
				if l != "" && !strings.HasPrefix(l, "--") && destructiveSQL(l, true) {
					findings = append(findings, fmt.Sprintf("destructive SQL in artifacts migration %s (%s): %s", name, ref[1], l))
					break
				}
			}
		}
	}
	return findings, nil
}

// packageConsts returns the string constants declared in the non-test Go
// files of DIR at REV.
func packageConsts(rev, dir string) (map[string]string, error) {
	out, err := exec.Command("git", "ls-tree", "--full-tree", "--name-only", rev, "--", dir+"/").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s %s: %w", rev, dir, err)
	}
	consts := map[string]string{}
	for _, path := range strings.Fields(string(out)) {
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := gitShow(rev, path)
		if err != nil {
			return nil, err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
		if err != nil {
			return nil, fmt.Errorf("%s at %s: %w", path, rev, err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i >= len(vs.Values) {
						break
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if v, err := strconv.Unquote(lit.Value); err == nil {
							consts[n.Name] = v
						}
					}
				}
			}
		}
	}
	return consts, nil
}

// changedLines returns the first added (and, with removed, removed) line of
// PATH between BASE and HEAD that is not a comment and satisfies match.
func changedLines(base, head, path string, removed bool, match func(string) bool) (string, error) {
	diff, err := exec.Command("git", "diff", "-U0", base, head, "--", ":(top)"+path).Output()
	if err != nil {
		return "", fmt.Errorf("git diff %s: %w", path, err)
	}
	for _, d := range strings.Split(string(diff), "\n") {
		if strings.HasPrefix(d, "+++") || strings.HasPrefix(d, "---") {
			continue
		}
		added := strings.HasPrefix(d, "+")
		if !added && (!removed || !strings.HasPrefix(d, "-")) {
			continue
		}
		body := strings.TrimSpace(d[1:])
		if strings.HasPrefix(body, "//") || strings.HasPrefix(body, "--") || strings.HasPrefix(body, "*") || strings.HasPrefix(body, "/*") {
			continue
		}
		if match(body) {
			if len(body) > 80 {
				body = body[:80] + "..."
			}
			return body, nil
		}
	}
	return "", nil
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
					sym := t.fkOrder[i]
					t.fks[sym] += " RefTable=" + ref.name
					meta := t.fkMeta[sym]
					meta.refTable = ref.name
					t.fkMeta[sym] = meta
				}
			}
		}
	}
	return model, nil
}

var columnNameRefRE = regexp.MustCompile(`\b(\w+Columns)\[(\d+)\]\.Name\b`)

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
	t := &table{columns: map[string]column{}, indexes: map[string]index{}, fks: map[string]string{}, fkMeta: map[string]fkMeta{}, checks: map[string]string{}}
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
	// rewriteRefs replaces XColumns[i].Name (e.g. in index annotations) with
	// the column name, so renumbering does not look like a change.
	rewriteRefs := func(src string) string {
		return columnNameRefRE.ReplaceAllStringFunc(src, func(m string) string {
			sub := columnNameRefRE.FindStringSubmatch(m)
			cols := columnVars[sub[1]]
			i, err := strconv.Atoi(sub[2])
			if err != nil || i >= len(cols) {
				return m
			}
			return strconv.Quote(cols[i].name)
		})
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
				name, desc, unique, err := describe(fset, el, resolveList, rewriteRefs, "Name")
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
				sym, desc, _, err := describe(fset, el, resolveList, rewriteRefs, "Symbol")
				if err != nil {
					return nil, err
				}
				t.fks[sym] = desc
				t.fkOrder = append(t.fkOrder, sym)
				meta := fkMeta{}
				for _, f := range el.(*ast.CompositeLit).Elts {
					kv := f.(*ast.KeyValueExpr) // describe already checked the shape
					switch exprString(fset, kv.Key) {
					case "OnDelete":
						meta.onDelete = exprString(fset, kv.Value)
					case "Columns":
						cols, err := resolveList(kv.Value)
						if err != nil {
							return nil, err
						}
						meta.columns = strings.Split(cols, ",")
					}
				}
				t.fkMeta[sym] = meta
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
func describe(fset *token.FileSet, e ast.Expr, resolveList func(ast.Expr) (string, error), rewrite func(string) string, keyField string) (string, string, bool, error) {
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
		parts = append(parts, k+"="+rewrite(exprString(fset, kv.Value)))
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
		diffForeignKeys(b, a, add)
		diffNamed(name, "CHECK", b.checks, a.checks, add)
	}
	// A new table whose foreign key to an existing table has no ON DELETE
	// action blocks older binaries from deleting the parent rows.
	for _, name := range sortedKeys(after) {
		if _, existed := before[name]; existed {
			continue
		}
		a := after[name]
		for _, sym := range sortedKeys(a.fkMeta) {
			m := a.fkMeta[sym]
			if _, refExisted := before[m.refTable]; refExisted && !m.onDeleteActs() {
				add("new table %s has a foreign key without ON DELETE CASCADE/SET NULL to existing table %s: %s", name, m.refTable, sym)
			}
		}
	}
	return out
}

// diffForeignKeys reports removed and changed foreign keys, and added ones
// unless they sit only on new nullable columns and act on delete (an older
// binary never writes those columns and can still delete parent rows).
func diffForeignKeys(b, a *table, add func(string, ...any)) {
	for _, sym := range sortedKeys(b.fks) {
		v, ok := a.fks[sym]
		switch {
		case !ok:
			add("foreign key removed: %s.%s", b.name, sym)
		case v != b.fks[sym]:
			add("foreign key changed: %s.%s", b.name, sym)
		}
	}
	for _, sym := range sortedKeys(a.fks) {
		if _, ok := b.fks[sym]; ok {
			continue
		}
		m := a.fkMeta[sym]
		safe := m.onDeleteActs() && len(m.columns) > 0
		for _, c := range m.columns {
			_, existed := b.columns[c]
			if existed || a.columns[c].attrs["Nullable"] != "true" {
				safe = false
			}
		}
		if !safe {
			add("foreign key added on existing table: %s.%s", b.name, sym)
		}
	}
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
