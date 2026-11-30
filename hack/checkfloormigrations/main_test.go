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

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// baseSchema mirrors the layout of the generated pkg/ent/migrate/schema.go.
const baseSchema = `package migrate

var (
	AgentsColumns = []*schema.Column{
		{Name: "id", Type: field.TypeUUID},
		{Name: "name", Type: field.TypeString},
		{Name: "mode", Type: field.TypeEnum, Enums: []string{"none", "project"}, Default: "project"},
		{Name: "project_id", Type: field.TypeUUID, Nullable: true},
	}
	AgentsTable = &schema.Table{
		Name:       "agents",
		Columns:    AgentsColumns,
		PrimaryKey: []*schema.Column{AgentsColumns[0]},
		ForeignKeys: []*schema.ForeignKey{
			{
				Symbol:     "agents_projects_agents",
				Columns:    []*schema.Column{AgentsColumns[3]},
				RefColumns: []*schema.Column{ProjectsColumns[0]},
				OnDelete:   schema.SetNull,
			},
		},
		Indexes: []*schema.Index{
			{
				Name:    "agent_name",
				Unique:  true,
				Columns: []*schema.Column{AgentsColumns[1]},
			},
			{
				Name:    "agent_mode",
				Unique:  false,
				Columns: []*schema.Column{AgentsColumns[2]},
			},
		},
	}
	ProjectsColumns = []*schema.Column{
		{Name: "id", Type: field.TypeUUID},
	}
	ProjectsTable = &schema.Table{
		Name:       "projects",
		Columns:    ProjectsColumns,
		PrimaryKey: []*schema.Column{ProjectsColumns[0]},
	}
)

func init() {
	AgentsTable.ForeignKeys[0].RefTable = ProjectsTable
	AgentsTable.Annotation = &entsql.Annotation{}
	AgentsTable.Annotation.Checks = map[string]string{
		"agents_name_check": "(name <> '')",
	}
}
`

func classify(t *testing.T, after string) []string {
	t.Helper()
	b, err := parseSchema([]byte(baseSchema))
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	a, err := parseSchema([]byte(after))
	if err != nil {
		t.Fatalf("parse after: %v", err)
	}
	return diffSchema(b, a)
}

func edit(t *testing.T, old, new string) string {
	t.Helper()
	if !strings.Contains(baseSchema, old) {
		t.Fatalf("fixture lacks %q", old)
	}
	return strings.Replace(baseSchema, old, new, 1)
}

func TestDiffSchema(t *testing.T) {
	cases := []struct {
		name  string
		after string
		want  []string // nil: safe
	}{
		{"identical", baseSchema, nil},
		{
			"new defaulted column appended",
			edit(t, `{Name: "project_id", Type: field.TypeUUID, Nullable: true},
	}`, `{Name: "project_id", Type: field.TypeUUID, Nullable: true},
		{Name: "count", Type: field.TypeInt, Default: 0},
	}`),
			nil,
		},
		{
			"new NOT NULL column without a default",
			edit(t, `{Name: "project_id", Type: field.TypeUUID, Nullable: true},
	}`, `{Name: "project_id", Type: field.TypeUUID, Nullable: true},
		{Name: "owner", Type: field.TypeString},
	}`),
			[]string{"column added NOT NULL without a default: agents.owner"},
		},
		{
			"column made nullable (loosened)",
			edit(t, `{Name: "name", Type: field.TypeString},`, `{Name: "name", Type: field.TypeString, Nullable: true},`),
			[]string{`column changed: agents.name (Type: field.TypeString -> Nullable: true, Type: field.TypeString)`},
		},
		{
			"enum value added",
			edit(t, `[]string{"none", "project"}`, `[]string{"none", "project", "hub"}`),
			nil,
		},
		{
			"enum value renamed",
			edit(t, `[]string{"none", "project"}`, `[]string{"none", "proj"}`),
			[]string{`column changed: agents.mode (Default: "project", Enums: []string{"none", "project"}, Type: field.TypeEnum -> Default: "project", Enums: []string{"none", "proj"}, Type: field.TypeEnum)`},
		},
		{
			"enum value added with a default change",
			edit(t, `Enums: []string{"none", "project"}, Default: "project"`, `Enums: []string{"none", "project", "hub"}, Default: "hub"`),
			[]string{`column changed: agents.mode (Default: "project", Enums: []string{"none", "project"}, Type: field.TypeEnum -> Default: "hub", Enums: []string{"none", "project", "hub"}, Type: field.TypeEnum)`},
		},
		{
			"table removed",
			edit(t, `	ProjectsTable = &schema.Table{
		Name:       "projects",`, `	ProjectsTable = &schema.Table{
		Name:       "projects_v2",`),
			// The foreign key's target table name changes with it.
			[]string{"foreign key changed: agents.agents_projects_agents", "table removed: projects"},
		},
		{
			"new table",
			edit(t, `)

func init()`, `	EventsColumns = []*schema.Column{
		{Name: "id", Type: field.TypeUUID},
	}
	EventsTable = &schema.Table{
		Name:       "events",
		Columns:    EventsColumns,
		PrimaryKey: []*schema.Column{EventsColumns[0]},
	}
)

func init()`),
			nil,
		},
		{
			"non-unique index added, changed and removed",
			edit(t, `Name:    "agent_mode",
				Unique:  false,
				Columns: []*schema.Column{AgentsColumns[2]},`, `Name:    "agent_mode_v2",
				Unique:  false,
				Columns: []*schema.Column{AgentsColumns[2], AgentsColumns[1]},`),
			nil,
		},
		{
			"unique index removed and added under a new name",
			edit(t, `Name:    "agent_name",`, `Name:    "agent_name_v2",`),
			[]string{"unique index removed: agents.agent_name", "unique index added on existing table: agents.agent_name_v2"},
		},
		{
			"index made unique",
			edit(t, `Name:    "agent_mode",
				Unique:  false,`, `Name:    "agent_mode",
				Unique:  true,`),
			[]string{"unique index changed: agents.agent_mode"},
		},
		{
			"foreign key on-delete changed",
			edit(t, `OnDelete:   schema.SetNull,`, `OnDelete:   schema.Cascade,`),
			[]string{"foreign key changed: agents.agents_projects_agents"},
		},
		{
			"foreign key retargeted in init",
			edit(t, `AgentsTable.ForeignKeys[0].RefTable = ProjectsTable`, `AgentsTable.ForeignKeys[0].RefTable = AgentsTable`),
			[]string{"foreign key changed: agents.agents_projects_agents"},
		},
		{
			"CHECK removed",
			edit(t, `		"agents_name_check": "(name <> '')",
`, ``),
			[]string{"CHECK removed: agents.agents_name_check"},
		},
		{
			"CHECK added",
			edit(t, `		"agents_name_check": "(name <> '')",
`, `		"agents_name_check": "(name <> '')",
		"agents_mode_check": "(mode <> 'none')",
`),
			[]string{"CHECK added on existing table: agents.agents_mode_check"},
		},
		{
			"primary key changed",
			edit(t, `PrimaryKey: []*schema.Column{AgentsColumns[0]},`, `PrimaryKey: []*schema.Column{AgentsColumns[0], AgentsColumns[1]},`),
			[]string{"primary key changed: agents (id -> id,name)"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classify(t, tc.after)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %q\nwant %q", got, tc.want)
			}
		})
	}
}

// Generated code renumbers XColumns[i] references when a column is inserted;
// indexes and foreign keys are matched by resolved column name, not position.
func TestInsertedColumnRenumbered(t *testing.T) {
	after := edit(t, `{Name: "id", Type: field.TypeUUID},
		{Name: "name"`, `{Name: "id", Type: field.TypeUUID},
		{Name: "nick", Type: field.TypeString, Nullable: true},
		{Name: "name"`)
	after = strings.NewReplacer(
		"AgentsColumns[1]}", "AgentsColumns[2]}",
		"AgentsColumns[2]}", "AgentsColumns[3]}",
		"AgentsColumns[3]}", "AgentsColumns[4]}",
	).Replace(after)
	if got := classify(t, after); got != nil {
		t.Errorf("got %q, want nothing destructive", got)
	}
}

func TestForeignKeyRules(t *testing.T) {
	newTable := func(onDelete string) string {
		after := edit(t, `)

func init() {`, `	EventsColumns = []*schema.Column{
		{Name: "id", Type: field.TypeUUID},
		{Name: "agent_id", Type: field.TypeUUID},
	}
	EventsTable = &schema.Table{
		Name:       "events",
		Columns:    EventsColumns,
		PrimaryKey: []*schema.Column{EventsColumns[0]},
		ForeignKeys: []*schema.ForeignKey{
			{
				Symbol:     "events_agents_events",
				Columns:    []*schema.Column{EventsColumns[1]},
				RefColumns: []*schema.Column{AgentsColumns[0]},`+onDelete+`
			},
		},
	}
)

func init() {
	EventsTable.ForeignKeys[0].RefTable = AgentsTable`)
		return after
	}
	if got := classify(t, newTable("")); !reflect.DeepEqual(got, []string{
		"new table events has a foreign key without ON DELETE CASCADE/SET NULL to existing table agents: events_agents_events",
	}) {
		t.Errorf("new table, NO ACTION: got %q", got)
	}
	if got := classify(t, newTable("\n\t\t\t\tOnDelete:   schema.Cascade,")); got != nil {
		t.Errorf("new table, CASCADE: got %q, want nothing", got)
	}

	addFK := func(column, onDelete string) string {
		after := edit(t, `{Name: "project_id", Type: field.TypeUUID, Nullable: true},
	}`, `{Name: "project_id", Type: field.TypeUUID, Nullable: true},
		{Name: "parent_id", Type: field.TypeUUID, Nullable: true},
	}`)
		return strings.Replace(after, `				OnDelete:   schema.SetNull,
			},
		},`, `				OnDelete:   schema.SetNull,
			},
			{
				Symbol:     "agents_agents_parent",
				Columns:    []*schema.Column{`+column+`},
				RefColumns: []*schema.Column{AgentsColumns[0]},
				OnDelete:   `+onDelete+`,
			},
		},`, 1)
	}
	if got := classify(t, addFK("AgentsColumns[4]", "schema.SetNull")); got != nil {
		t.Errorf("FK on a new nullable column with SET NULL: got %q, want nothing", got)
	}
	want := []string{"foreign key added on existing table: agents.agents_agents_parent"}
	if got := classify(t, addFK("AgentsColumns[4]", "schema.NoAction")); !reflect.DeepEqual(got, want) {
		t.Errorf("FK on a new column with NO ACTION: got %q", got)
	}
	if got := classify(t, addFK("AgentsColumns[1]", "schema.Cascade")); !reflect.DeepEqual(got, want) {
		t.Errorf("FK on an existing column: got %q", got)
	}
}

func TestIndexAnnotationRefsResolved(t *testing.T) {
	withAnnotation := func(i int) string {
		return strings.Replace(baseSchema, `Name:    "agent_name",
				Unique:  true,
				Columns: []*schema.Column{AgentsColumns[1]},`, fmt.Sprintf(`Name:    "agent_name",
				Unique:  true,
				Columns: []*schema.Column{AgentsColumns[1]},
				Annotation: &entsql.IndexAnnotation{
					DescColumns: map[string]bool{
						AgentsColumns[%d].Name: true,
					},
				},`, i), 1)
	}
	b, err := parseSchema([]byte(withAnnotation(1)))
	if err != nil {
		t.Fatal(err)
	}
	// Insert a column before "name" and renumber, as generated code would.
	after := strings.Replace(withAnnotation(2), `{Name: "id", Type: field.TypeUUID},
		{Name: "name"`, `{Name: "id", Type: field.TypeUUID},
		{Name: "nick", Type: field.TypeString, Nullable: true},
		{Name: "name"`, 1)
	after = strings.NewReplacer(
		"AgentsColumns[1]}", "AgentsColumns[2]}",
		"AgentsColumns[2]}", "AgentsColumns[3]}",
		"AgentsColumns[3]}", "AgentsColumns[4]}",
	).Replace(after)
	a, err := parseSchema([]byte(after))
	if err != nil {
		t.Fatal(err)
	}
	if got := diffSchema(b, a); got != nil {
		t.Errorf("got %q, want nothing", got)
	}
}

func TestColumnRemoved(t *testing.T) {
	after := edit(t, `		{Name: "name", Type: field.TypeString},
`, ``)
	// Generated code would renumber the references; mimic it.
	after = strings.NewReplacer(
		"AgentsColumns[1]}", "AgentsColumns[0]}",
		"AgentsColumns[2]}", "AgentsColumns[1]}",
		"AgentsColumns[3]}", "AgentsColumns[2]}",
	).Replace(after)
	got := classify(t, after)
	want := []string{"column removed: agents.name", "unique index changed: agents.agent_name"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestParseErrorsFailClosed(t *testing.T) {
	for name, src := range map[string]string{
		"syntax":           "package migrate\nvar (",
		"unknown columns":  strings.Replace(baseSchema, "Columns:    AgentsColumns,", "Columns:    MissingColumns,", 1),
		"bad column index": strings.Replace(baseSchema, "AgentsColumns[3]}", "AgentsColumns[9]}", 1),
		"column without name": strings.Replace(baseSchema, `{Name: "id", Type: field.TypeUUID},
		{Name: "name"`, `{Type: field.TypeUUID},
		{Name: "name"`, 1),
	} {
		if _, err := parseSchema([]byte(src)); err == nil {
			t.Errorf("%s: parseSchema succeeded, want an error", name)
		}
	}
}

func TestParseRealSchema(t *testing.T) {
	root := filepath.Join("..", "..")
	src, err := os.ReadFile(filepath.Join(root, schemaPath))
	if err != nil {
		t.Skipf("no generated schema: %v", err)
	}
	m, err := parseSchema(src)
	if err != nil {
		t.Fatalf("parse %s: %v", schemaPath, err)
	}
	if len(m) < 50 {
		t.Fatalf("parsed only %d tables", len(m))
	}
	if got := diffSchema(m, m); got != nil {
		t.Fatalf("self-diff not empty: %q", got)
	}
}

// gitRepo returns a scratch repository with a git helper and a file writer.
func gitRepo(t *testing.T) (dir string, git func(...string) string, write func(path, content string)) {
	t.Helper()
	dir = t.TempDir()
	git = func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write = func(path, content string) {
		t.Helper()
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	return dir, git, write
}

func chdir(t *testing.T, dir string) {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(wd) })
}

func TestHandWritten(t *testing.T) {
	dir, git, write := gitRepo(t)
	write("pkg/ent/entc/client.go", "package entc\n// keep\n")
	write("pkg/ent/entc/migrate_old.go", "package entc\n")
	write("pkg/ent/entc/old_drop.go", "package entc\n")
	write("pkg/artifacts/schema.go", "package artifacts\nconst s1 = `CREATE TABLE a (x TEXT)`\n")
	write("pkg/artifacts/migrate_review_ladder.go", "package artifacts\n")
	write("pkg/hub/webchat/webchannel_store.go", "package webchat\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	base := git("rev-parse", "HEAD")

	write("pkg/ent/entc/migrate_new.go", "package entc\n")
	write("pkg/ent/entc/migrate_new_test.go", "package entc\n")
	write("pkg/ent/entc/old_drop.go", "package entc\n// changed\n")
	write("pkg/ent/entc/client.go", "package entc\n// keep\n// CloudSQL drops idle connections\nvar q = \"DROP TABLE legacy\"\n")
	if err := os.Remove(filepath.Join(dir, "pkg/ent/entc/migrate_old.go")); err != nil {
		t.Fatal(err)
	}
	write("pkg/ent/entc/fk_reconcile.go", "package entc\n")
	write("pkg/artifacts/schema.go", "package artifacts\nconst s1 = `CREATE TABLE a (x TEXT)`\n"+
		"const s2 = `CREATE INDEX IF NOT EXISTS a_x ON a (x)`\n"+
		"// DROP nothing here\n"+
		"const s3 = `ALTER TABLE a ALTER COLUMN x DROP NOT NULL`\n")
	write("pkg/artifacts/migrate_review_ladder.go", "package artifacts\n// step 0015\n")
	write("pkg/hub/webchat/webchannel_store.go", "package webchat\nconst w = `ALTER TABLE w ADD COLUMN y TEXT NOT NULL`\n"+
		"const q = `UPDATE conversations SET title = ? WHERE id = ?`\n")
	write("pkg/hub/webchat/webchat_star_store.go", "package webchat\nconst d = `DELETE FROM stars WHERE id = ?`\n")
	write("pkg/store/entadapter/premigrate.go", "package entadapter\n")
	write("cmd/boot_data_migrations.go", "package cmd\n")
	write("cmd/server_dm_migration.go", "package cmd\n")
	git("add", "-A")
	git("commit", "-q", "-m", "head")
	chdir(t, dir)

	got, err := handWritten(base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"hand-written migration added: cmd/boot_data_migrations.go",
		"hand-written migration added: cmd/server_dm_migration.go",
		"hand-written migration modified: pkg/artifacts/migrate_review_ladder.go",
		"destructive SQL migration step in pkg/artifacts/schema.go: const s3 = `ALTER TABLE a ALTER COLUMN x DROP NOT NULL`",
		`drop logic changed in pkg/ent/entc/client.go: var q = "DROP TABLE legacy"`,
		"hand-written migration added: pkg/ent/entc/migrate_new.go",
		"hand-written migration modified: pkg/ent/entc/old_drop.go",
		"destructive SQL migration step in pkg/hub/webchat/webchannel_store.go: const w = `ALTER TABLE w ADD COLUMN y TEXT NOT NULL`",
		"hand-written migration added: pkg/store/entadapter/premigrate.go",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}

	// A missing schema.go at both revisions is neither an error nor destructive.
	findings, err := check(base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(findings, want) {
		t.Errorf("check: got %q", findings)
	}
}

func TestAdditiveSQLStepsStayQuiet(t *testing.T) {
	dir, git, write := gitRepo(t)
	write("pkg/artifacts/schema.go", "package artifacts\n")
	write("pkg/ent/entc/client.go", "package entc\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	base := git("rev-parse", "HEAD")
	write("pkg/artifacts/schema.go", "package artifacts\n"+
		"// Purely additive: no DowngradeFloor bump\n"+
		"const s = `CREATE INDEX IF NOT EXISTS a_x ON a (x)`\n"+
		"const t = `ALTER TABLE a ADD COLUMN y TEXT NOT NULL DEFAULT ''`\n"+
		"const u = `ALTER TABLE a ADD COLUMN z TEXT`\n")
	write("pkg/ent/entc/client.go", "package entc\n// CloudSQL drops idle connections\n")
	git("add", "-A")
	git("commit", "-q", "-m", "head")
	chdir(t, dir)
	got, err := handWritten(base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Errorf("got %q, want nothing", got)
	}
}

// R1 (rm-mig-rev): a schema.go present in the tree but unreadable must be an
// error, not "absent" (which would make every table look new and pass).
func TestUnreadableSchemaBlobFailsClosed(t *testing.T) {
	dir, git, write := gitRepo(t)
	write(schemaPath, baseSchema)
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	base := git("rev-parse", "HEAD")
	blob := git("rev-parse", base+":"+schemaPath)
	write(schemaPath, baseSchema+"\n// touched\n")
	git("add", "-A")
	git("commit", "-q", "-m", "head")
	if err := os.Remove(filepath.Join(dir, ".git", "objects", blob[:2], blob[2:])); err != nil {
		t.Fatalf("remove base blob: %v", err)
	}
	chdir(t, dir)
	if _, err := check(base, "HEAD"); err == nil {
		t.Fatal("check succeeded with an unreadable base blob, want an error")
	}
	if rc := run([]string{"--base", base, "--head", "HEAD"}, os.Stdout, os.Stderr); rc != 2 {
		t.Fatalf("run exit %d, want 2", rc)
	}
}

// R2-residual (rm-mig-rev r2): artifacts ladder steps whose SQL lives in
// store_*.go and is registered in store_sql.go.
func TestArtifactsLadder(t *testing.T) {
	dir, git, write := gitRepo(t)
	list := func(entries ...string) string {
		return "package artifacts\n\nvar migrations = []migration{\n" +
			"\t{name: migrationInitial, sqlite: sqliteSchema, postgres: postgresSchema},\n" +
			strings.Join(entries, "") + "}\n"
	}
	write("pkg/artifacts/schema.go", "package artifacts\nconst sqliteSchema = `CREATE TABLE a (x TEXT)`\nconst postgresSchema = sqliteSchema\n")
	write("pkg/artifacts/store_sql.go", list())
	write("pkg/artifacts/store_grants.go", "package artifacts\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	base := git("rev-parse", "HEAD")

	write("pkg/artifacts/store_review_requests.go", "package artifacts\n"+
		"const migrationReviewRequests = \"0015_review_requests\"\n"+
		"const sqliteReviewRequests = `\n-- drop nothing in a comment\nALTER TABLE artifact_review_request DROP COLUMN note;\n`\n"+
		"const postgresReviewRequests = `ALTER TABLE artifact_review_request DROP COLUMN note`\n"+
		"const migrationSessions = \"0013_sessions\"\n"+
		"const sqliteSessions = `CREATE TABLE IF NOT EXISTS s (id TEXT PRIMARY KEY)`\n"+
		"const postgresSessions = `CREATE TABLE IF NOT EXISTS s (id TEXT PRIMARY KEY)`\n")
	write("pkg/artifacts/store_grants.go", "package artifacts\nimport \"fmt\"\nvar errDrop = fmt.Errorf(\"artifacts: drop grants: %w\", nil)\n")
	write("pkg/artifacts/store_sql.go", list(
		"\t{name: migrationSessions, sqlite: sqliteSessions, postgres: postgresSessions},\n",
		"\t{name: migrationLadder, apply: applyLadder},\n",
		"\t{name: migrationReviewRequests, sqlite: sqliteReviewRequests, postgres: postgresReviewRequests},\n",
	))
	git("add", "-A")
	git("commit", "-q", "-m", "head")
	chdir(t, dir)
	got, err := handWritten(base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"Go-coded artifacts migration step added: migrationLadder",
		"destructive SQL in artifacts migration migrationReviewRequests (sqliteReviewRequests): ALTER TABLE artifact_review_request DROP COLUMN note;",
		"destructive SQL in artifacts migration migrationReviewRequests (postgresReviewRequests): ALTER TABLE artifact_review_request DROP COLUMN note",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}

	// A step naming a constant that does not exist fails closed.
	write("pkg/artifacts/store_sql.go", list("\t{name: migrationGhost, sqlite: sqliteGhost, postgres: postgresGhost},\n"))
	git("add", "-A")
	git("commit", "-q", "-m", "ghost")
	if _, err := handWritten(base, "HEAD"); err == nil || !strings.Contains(err.Error(), "sqliteGhost") {
		t.Errorf("missing constant: err = %v, want a not-found error", err)
	}
}

func TestLadderRewriteAndRemovedLines(t *testing.T) {
	dir, git, write := gitRepo(t)
	write("pkg/artifacts/schema.go", "package artifacts\nconst old = `UPDATE a SET x = 1`\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	base := git("rev-parse", "HEAD")
	chdir(t, dir)

	// Removing a destructive line is not itself destructive.
	write("pkg/artifacts/schema.go", "package artifacts\n")
	git("add", "-A")
	git("commit", "-q", "-m", "remove")
	if got, err := handWritten(base, "HEAD"); err != nil || got != nil {
		t.Errorf("removed line: got %q, %v; want nothing", got, err)
	}

	write("pkg/artifacts/schema.go", "package artifacts\nconst rw = `UPDATE artifact_grant SET permission = ?`\nconst ck = `ALTER TABLE artifact_grant ADD CONSTRAINT p CHECK (permission <> '')`\n")
	git("add", "-A")
	git("commit", "-q", "-m", "rewrite")
	got, err := handWritten(base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"destructive SQL migration step in pkg/artifacts/schema.go: const rw = `UPDATE artifact_grant SET permission = ?`"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("UPDATE ... SET: got %q", got)
	}
	write("pkg/artifacts/schema.go", "package artifacts\nconst ck = `ALTER TABLE artifact_grant ADD CONSTRAINT p CHECK (permission <> '')`\n")
	git("add", "-A")
	git("commit", "-q", "-m", "constraint")
	if got, err := handWritten(base, "HEAD"); err != nil || len(got) != 1 || !strings.Contains(got[0], "ADD CONSTRAINT") {
		t.Errorf("ADD CONSTRAINT: got %q, %v", got, err)
	}
}

// O5 (rm-mig-rev r2): running from a subdirectory must see the same changes.
func TestRunFromSubdirectory(t *testing.T) {
	dir, git, write := gitRepo(t)
	write(schemaPath, baseSchema)
	write("pkg/ent/entc/client.go", "package entc\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	base := git("rev-parse", "HEAD")
	write(schemaPath, strings.Replace(baseSchema, `{Name: "name", Type: field.TypeString},`, `{Name: "name", Type: field.TypeString, Nullable: true},`, 1))
	write("pkg/ent/entc/migrate_x.go", "package entc\n")
	git("add", "-A")
	git("commit", "-q", "-m", "head")

	chdir(t, dir)
	fromRoot, err := check(base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if len(fromRoot) == 0 {
		t.Fatal("no findings from the root")
	}
	chdir(t, filepath.Join(dir, "pkg", "ent"))
	fromSub, err := check(base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromSub, fromRoot) {
		t.Errorf("from a subdirectory: got %q, want %q", fromSub, fromRoot)
	}
}

// O7 (rm-mig-rev r2): the existing-column and nullable conditions of the
// added-FK rule, tested independently, and FKs between new tables.
func TestForeignKeyConditionsIndependent(t *testing.T) {
	withFK := func(newCol, column, onDelete string) string {
		after := baseSchema
		if newCol != "" {
			after = edit(t, `{Name: "project_id", Type: field.TypeUUID, Nullable: true},
	}`, `{Name: "project_id", Type: field.TypeUUID, Nullable: true},
		`+newCol+`,
	}`)
		}
		return strings.Replace(after, `				OnDelete:   schema.SetNull,
			},
		},`, `				OnDelete:   schema.SetNull,
			},
			{
				Symbol:     "agents_fk_extra",
				Columns:    []*schema.Column{`+column+`},
				RefColumns: []*schema.Column{AgentsColumns[0]},
				OnDelete:   `+onDelete+`,
			},
		},`, 1)
	}
	want := []string{"foreign key added on existing table: agents.agents_fk_extra"}
	// Existing column that is nullable, with CASCADE: older binaries may
	// already write values that violate it.
	if got := classify(t, withFK("", "AgentsColumns[3]", "schema.Cascade")); !reflect.DeepEqual(got, want) {
		t.Errorf("existing nullable column: got %q", got)
	}
	// New NOT NULL column with a default, with CASCADE: older binaries insert
	// the default, which may violate it.
	if got := classify(t, withFK(`{Name: "owner_id", Type: field.TypeUUID, Default: "00000000-0000-0000-0000-000000000000"}`, "AgentsColumns[4]", "schema.Cascade")); !reflect.DeepEqual(got, want) {
		t.Errorf("new defaulted NOT NULL column: got %q", got)
	}

	// A new table's FK to another new table is safe whatever its action.
	after := edit(t, `)

func init() {`, `	ParentsColumns = []*schema.Column{
		{Name: "id", Type: field.TypeUUID},
	}
	ParentsTable = &schema.Table{
		Name:       "parents",
		Columns:    ParentsColumns,
		PrimaryKey: []*schema.Column{ParentsColumns[0]},
	}
	ChildrenColumns = []*schema.Column{
		{Name: "id", Type: field.TypeUUID},
		{Name: "parent_id", Type: field.TypeUUID},
	}
	ChildrenTable = &schema.Table{
		Name:       "children",
		Columns:    ChildrenColumns,
		PrimaryKey: []*schema.Column{ChildrenColumns[0]},
		ForeignKeys: []*schema.ForeignKey{
			{
				Symbol:     "children_parents_children",
				Columns:    []*schema.Column{ChildrenColumns[1]},
				RefColumns: []*schema.Column{ParentsColumns[0]},
			},
		},
	}
)

func init() {
	ChildrenTable.ForeignKeys[0].RefTable = ParentsTable`)
	if got := classify(t, after); got != nil {
		t.Errorf("FK between new tables: got %q, want nothing", got)
	}
}

// GoogleCloudPlatform/scion#5994 added pkg/ent/entc/migrate_copy.go, an ent
// client helper that matches the migrate_*.go pattern but holds no migration.
func TestNotMigrationFilesSkipped(t *testing.T) {
	dir, git, write := gitRepo(t)
	write("pkg/ent/entc/client.go", "package entc\n")
	git("add", "-A")
	git("commit", "-q", "-m", "base")
	base := git("rev-parse", "HEAD")
	write("pkg/ent/entc/migrate_copy.go", "package entc\n")
	write("pkg/ent/entc/migrate_real.go", "package entc\n")
	git("add", "-A")
	git("commit", "-q", "-m", "head")
	chdir(t, dir)
	got, err := handWritten(base, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"hand-written migration added: pkg/ent/entc/migrate_real.go"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	for path := range notMigrationFiles {
		matched := false
		for _, re := range migrationFileREs {
			matched = matched || re.MatchString(path)
		}
		if !matched {
			t.Errorf("notMigrationFiles entry %s matches no migration pattern; remove it", path)
		}
	}
}
