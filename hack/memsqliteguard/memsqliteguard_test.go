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

package memsqliteguard

import (
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// repoRoot is the repository root relative to this package's directory.
const repoRoot = "../.."

// skipDir reports whether the walk should not descend into a directory with
// this name: hidden directories (.git, agent state), Go-ignored directories
// (testdata, _-prefixed) and third-party trees.
func skipDir(name string) bool {
	return strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
		name == "testdata" || name == "vendor" || name == "node_modules"
}

// skipPath reports whether any directory component of a slash-separated path
// should be skipped by skipDir.
func skipPath(slashPath string) bool {
	dir := path.Dir(slashPath)
	if dir == "." {
		return false
	}
	for _, seg := range strings.Split(dir, "/") {
		if skipDir(seg) {
			return true
		}
	}
	return false
}

// envWithoutGit returns os.Environ() with GIT_* variables removed so git
// subprocesses targeting a test directory are not redirected by outer git env.
func envWithoutGit() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "GIT_") {
			out = append(out, kv)
		}
	}
	return out
}

// gitTrackedGoFiles lists tracked *.go files under root via `git ls-files -z`.
// It returns (nil, false) when root is not a git worktree root (no .git file or
// directory), git is unavailable, or git ls-files fails. Checking for .git in
// root prevents git from climbing into an enclosing repository (for example
// when TMPDIR or an exported tree lives inside another checkout).
func gitTrackedGoFiles(root string) ([]string, bool) {
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return nil, false
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil, false
	}
	cmd := exec.Command("git", "-C", root, "ls-files", "-z", "--", "*.go")
	cmd.Env = envWithoutGit()
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	var paths []string
	for _, entry := range strings.Split(string(out), "\x00") {
		if entry != "" {
			paths = append(paths, entry)
		}
	}
	return paths, true
}

// readRepoGoFiles reads Go source files under root. Inside a git worktree it
// reads only tracked files via `git ls-files` so untracked scratch .go files
// (which may have syntax errors) do not fail the guard locally; outside a git
// worktree it falls back to walking root.
func readRepoGoFiles(t *testing.T, root string) (map[string][]byte, bool) {
	t.Helper()
	files := map[string][]byte{}
	if tracked, ok := gitTrackedGoFiles(root); ok {
		for _, rel := range tracked {
			if skipPath(rel) {
				continue
			}
			fullPath := filepath.Join(root, filepath.FromSlash(rel))
			data, err := os.ReadFile(fullPath)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				t.Fatal(err)
			}
			files[rel] = data
		}
		return files, true
	}

	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && skipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files, false
}

// TestRepoMemorySQLiteOpensArePinned is the repository-wide guard: every
// in-memory SQLite open in the tree is pinned to one connection, and pkg/hub
// opens private in-memory databases only through
// hubtestutil.OpenTestMemorySQLite. See the package doc for the rules.
func TestRepoMemorySQLiteOpensArePinned(t *testing.T) {
	files, _ := readRepoGoFiles(t, repoRoot)
	// The sanctioned hub helper must be in the scan; if it is not, the walk
	// started in the wrong place and a clean result would mean nothing.
	if _, ok := files[SanctionedHubOpenerFile]; !ok {
		t.Fatalf("%s not found under %s; the guard is not scanning the repository", SanctionedHubOpenerFile, repoRoot)
	}
	findings, stats, err := Scan(files)
	if err != nil {
		t.Fatal(err)
	}
	if stats.MemoryOpens == 0 {
		t.Fatalf("scanned %d Go files but saw no in-memory SQLite open; the scanner is broken", stats.Files)
	}
	if len(findings) == 0 {
		return
	}
	var b strings.Builder
	for _, f := range findings {
		b.WriteString("\n  " + f.String())
	}
	t.Fatalf("in-memory SQLite opened without pinning the pool to one connection (%s), "+
		"or a raw private in-memory open in pkg/hub (%s).\n"+
		"Fix: pass entc.PoolConfig{MaxOpenConns: 1} to entc.OpenSQLite, call SetMaxOpenConns(1) on a sql.Open handle, "+
		"or use enttest.NewClient (pkg/store/enttest) / hubtestutil.OpenTestMemorySQLite "+
		"(pkg/hub/internal/hubtestutil/memsqlite.go). Background: ptone/scion#2312, ptone/scion#5341.%s",
		RuleUnpinned, RuleHubRaw, b.String())
}

// TestScanDetector checks the rules against the spellings they must catch
// and the ones they must allow. A "// want <rule>" comment marks each line
// that must be reported.
func TestScanDetector(t *testing.T) {
	const common = `
import (
	"database/sql"
	"fmt"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
)
`
	files := map[string]string{
		"pkg/other/probe_test.go": `package other
` + common + `
const memDSN = ":memory:"

const (
	implicitBase = "file:x?mode=memory&cache=shared"
	implicitDSN
)

var pkgDSN = "file:pkgvar?mode=memory&cache=shared"

var pinnedPool = entc.PoolConfig{MaxOpenConns: 1}

func drv() string { return "sqlite" }

func bad(name string) {
	const localDSN = "file:x?mode=memory"
	_, _ = sql.Open("sqlite", ":memory:") // want unpinned
	_, _ = sql.Open("sqlite", memDSN) // want unpinned
	_, _ = sql.Open( // want unpinned
		"sqlite",
		":memory:",
	)
	_, _ = sql.Open(drv(), localDSN) // want unpinned
	_, _ = ent.Open("sqlite", "file::memory:?_fk=1") // want unpinned
	_, _ = entc.OpenSQLite(implicitDSN, entc.PoolConfig{}) // want unpinned
	_, _ = entc.OpenSQLite(pkgDSN, entc.PoolConfig{MaxOpenConns: 2}) // want unpinned
	_, _ = entc.OpenSQLite(fmt.Sprintf("file:%s?mode=memory&cache=shared", name), entc.PoolConfig{}) // want unpinned
	_, _ = entc.OpenSQLite("file:"+name+"?mode=memory&cache=shared", entc.PoolConfig{MaxIdleConns: 1}) // want unpinned
	dsn := "file:" + name
	if name == "" {
		dsn = "file::memory:?cache=shared"
	}
	_, _ = entc.OpenSQLite(dsn, entc.PoolConfig{}) // want unpinned
	side, _ := sql.Open("sqlite", "file:"+name+"?mode=memory&cache=shared") // want unpinned
	side.SetMaxOpenConns(2)
	other, _ := sql.Open("sqlite", ":memory:") // want unpinned
	unrelated.SetMaxOpenConns(1)
	_ = other
	drvr, _ := entsql.Open("sqlite", ":memory:") // want unpinned
	drvr.DB().SetMaxIdleConns(1)
}

func returned() (*sql.DB, error) {
	return sql.Open("sqlite", "file:r?mode=memory&cache=shared") // want unpinned
}

func good(name string, pool entc.PoolConfig) {
	// _, _ = sql.Open("sqlite", ":memory:")
	db, _ := sql.Open("sqlite", ":memory:")
	db.SetMaxOpenConns(1)
	var db2, _ = sql.Open("sqlite", "file:"+name+"?mode=memory&cache=shared")
	db2.SetMaxOpenConns(1)
	d, _ := entsql.Open("sqlite", ":memory:")
	d.DB().SetMaxOpenConns(1)
	_, _ = entc.OpenSQLite("file:"+name+"?mode=memory&cache=shared", entc.PoolConfig{MaxOpenConns: 1})
	_, _ = entc.OpenSQLite(fmt.Sprintf("file:%s?mode=memory&cache=shared", name), pinnedPool)
	local := entc.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 1}
	_, _ = entc.OpenSQLite(implicitBase, local)
	_, _ = sql.Open("sqlite", "/tmp/db.sqlite")
	_, _ = entc.OpenSQLite("file:"+name, pool)
	_, _ = entc.OpenSQLite(name, entc.PoolConfig{})
}
`,
		// Rule hub-raw: pkg/hub subpackages too, and only the sanctioned
		// receiverless helper in pkg/hub/internal/hubtestutil/memsqlite.go may
		// open a private in-memory database, pinned or not.
		"pkg/hub/internal/hubtestutil/memsqlite.go": `package hubtestutil
` + common + `
func OpenTestMemorySQLite() *sql.DB {
	db, _ := sql.Open("sqlite", ":memory:?_timezone=UTC")
	db.SetMaxOpenConns(1)
	return db
}

type helperType struct{}

func (helperType) OpenTestMemorySQLite() *sql.DB {
	db, _ := sql.Open("sqlite", ":memory:?_timezone=UTC") // want hub-raw
	db.SetMaxOpenConns(1)
	return db
}

func other() {
	db, _ := sql.Open("sqlite", ":memory:") // want hub-raw
	db.SetMaxOpenConns(1)
	_, _ = entc.OpenSQLite("file:x?mode=memory&cache=shared", entc.PoolConfig{MaxOpenConns: 1})
}
`,
		// Same function name in a sibling file under hubtestutil is NOT exempt.
		"pkg/hub/internal/hubtestutil/probe.go": `package hubtestutil
` + common + `
func OpenTestMemorySQLite() *sql.DB {
	db, _ := sql.Open("sqlite", ":memory:?_timezone=UTC") // want hub-raw
	db.SetMaxOpenConns(1)
	return db
}
`,
		// Same function name elsewhere under pkg/hub is NOT exempt.
		"pkg/hub/probe_test.go": `package hub
` + common + `
func OpenTestMemorySQLite() *sql.DB {
	db, _ := sql.Open("sqlite", ":memory:") // want hub-raw
	db.SetMaxOpenConns(1)
	return db
}

func openTestMemorySQLite() { _, _ = sql.Open("sqlite", ":memory:") } // want unpinned hub-raw
`,
		// Inside package entc, OpenSQLite is called unqualified.
		"pkg/ent/entc/probe_test.go": `package entc

func probe() {
	_, _ = OpenSQLite("file:x?mode=memory&cache=shared", PoolConfig{}) // want unpinned
	_, _ = OpenSQLite("file:y?mode=memory&cache=shared", PoolConfig{MaxOpenConns: 1})
}
`,
		// A local package named sql that is not database/sql is ignored.
		"pkg/notsql/probe_test.go": `package notsql

import "example.com/sql"

func probe() { _, _ = sql.Open("sqlite", ":memory:") }
`,
	}
	src := map[string][]byte{}
	var want []string
	for name, body := range files {
		src[name] = []byte(body)
		for i, line := range strings.Split(body, "\n") {
			_, rules, ok := strings.Cut(line, "// want ")
			if !ok {
				continue
			}
			for _, r := range strings.Fields(rules) {
				want = append(want, name+":"+strconv.Itoa(i+1)+":"+r)
			}
		}
	}
	findings, stats, err := Scan(src)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range findings {
		got = append(got, f.File+":"+strconv.Itoa(f.Line)+":"+f.Rule)
	}
	sort.Strings(got)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("findings differ\n got:\n  %s\nwant:\n  %s\nfull:\n  %v",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "), findings)
	}
	if stats.Files != len(files) || stats.MemoryOpens == 0 {
		t.Fatalf("stats = %+v, want %d files and some memory opens", stats, len(files))
	}
}

func TestReadRepoGoFiles_TrackedOnlyAndFallback(t *testing.T) {
	writeFile := func(t *testing.T, root, rel, content string) {
		t.Helper()
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	const cleanGo = "package ok\n\nfunc f() {}\n"
	const unpinnedGo = "package bad\n\nimport \"database/sql\"\n\nfunc f() { _, _ = sql.Open(\"sqlite\", \":memory:\") }\n"
	const brokenGo = "package broken\n\nfunc (\n"

	t.Run("git_ignores_untracked_syntax_error_and_catches_tracked", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not available in PATH")
		}
		tmpRepo := t.TempDir()
		runGit := func(args ...string) {
			t.Helper()
			cmd := exec.Command("git", append([]string{"-C", tmpRepo}, args...)...)
			cmd.Env = envWithoutGit()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}

		runGit("init", "-q")
		writeFile(t, tmpRepo, "pkg/ok/ok.go", cleanGo)
		runGit("add", "pkg/ok/ok.go")

		// Tracked files under skipped directories (testdata) must be excluded.
		writeFile(t, tmpRepo, "pkg/ok/testdata/broken.go", brokenGo)
		runGit("add", "pkg/ok/testdata/broken.go")

		// Untracked scratch files — both syntactically invalid and unpinned —
		// must not fail the guard when git ls-files is active.
		writeFile(t, tmpRepo, "scratch_broken.go", brokenGo)
		writeFile(t, tmpRepo, "pkg/other/scratch_unpinned.go", unpinnedGo)

		files, usedGit := readRepoGoFiles(t, tmpRepo)
		if !usedGit {
			t.Fatal("expected git ls-files path in git repository")
		}
		if len(files) != 1 || string(files["pkg/ok/ok.go"]) != cleanGo {
			t.Fatalf("unexpected tracked file set: %v", files)
		}
		findings, _, err := Scan(files)
		if err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if len(findings) != 0 {
			t.Fatalf("expected 0 findings, got %v", findings)
		}

		// Once a bad file is tracked, the guard must catch it.
		writeFile(t, tmpRepo, "pkg/other/bad.go", unpinnedGo)
		runGit("add", "pkg/other/bad.go")

		files, usedGit = readRepoGoFiles(t, tmpRepo)
		if !usedGit {
			t.Fatal("expected git ls-files path in git repository")
		}
		findings, _, err = Scan(files)
		if err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if len(findings) != 1 || findings[0].File != "pkg/other/bad.go" || findings[0].Rule != RuleUnpinned {
			t.Fatalf("expected 1 %s finding in pkg/other/bad.go, got %v", RuleUnpinned, findings)
		}

		// A tracked file deleted from disk (not yet git-rm'd) must not fail readRepoGoFiles.
		if err := os.Remove(filepath.Join(tmpRepo, "pkg", "other", "bad.go")); err != nil {
			t.Fatal(err)
		}
		files, usedGit = readRepoGoFiles(t, tmpRepo)
		if !usedGit {
			t.Fatal("expected git ls-files path in git repository")
		}
		if _, ok := files["pkg/other/bad.go"]; ok {
			t.Fatal("deleted tracked file should not be present in returned map")
		}
	})

	t.Run("fallback_walks_tree_outside_git_repo", func(t *testing.T) {
		tmpDir := t.TempDir()
		writeFile(t, tmpDir, "pkg/other/bad.go", unpinnedGo)
		writeFile(t, tmpDir, ".scratch/broken.go", brokenGo)

		files, usedGit := readRepoGoFiles(t, tmpDir)
		if usedGit {
			t.Fatal("expected WalkDir fallback outside a git repository")
		}
		findings, _, err := Scan(files)
		if err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if len(findings) != 1 || findings[0].File != "pkg/other/bad.go" || findings[0].Rule != RuleUnpinned {
			t.Fatalf("expected 1 %s finding in pkg/other/bad.go, got %v", RuleUnpinned, findings)
		}
	})

	t.Run("fallback_walks_nested_untracked_dir_inside_outer_git_repo", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not available in PATH")
		}
		outer := t.TempDir()
		cmd := exec.Command("git", "-C", outer, "init", "-q")
		cmd.Env = envWithoutGit()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		nested := filepath.Join(outer, "nested-export")
		writeFile(t, nested, "pkg/other/bad.go", unpinnedGo)

		files, usedGit := readRepoGoFiles(t, nested)
		if usedGit {
			t.Fatal("expected WalkDir fallback when root has no .git even inside an outer git repo")
		}
		findings, _, err := Scan(files)
		if err != nil {
			t.Fatalf("Scan failed: %v", err)
		}
		if len(findings) != 1 || findings[0].File != "pkg/other/bad.go" || findings[0].Rule != RuleUnpinned {
			t.Fatalf("expected 1 %s finding in pkg/other/bad.go, got %v", RuleUnpinned, findings)
		}
	})
}
