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
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type fixture struct {
	t            *testing.T
	root         string
	baselinePath string
}

func newFixture(t *testing.T, hubFiles map[string]string, baseline string) *fixture {
	t.Helper()
	root := t.TempDir()
	hubDir := filepath.Join(root, "pkg", "hub")
	if err := os.MkdirAll(hubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range hubFiles {
		full := filepath.Join(hubDir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	blPath := filepath.Join(root, "hack", "hub-toplevel-baseline.txt")
	if err := os.MkdirAll(filepath.Dir(blPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if baseline != "" {
		if err := os.WriteFile(blPath, []byte(baseline), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return &fixture{t: t, root: root, baselinePath: blPath}
}

func (f *fixture) run(extraArgs ...string) (int, string, string) {
	f.t.Helper()
	args := append([]string{"-root", f.root, "-baseline", f.baselinePath, "-provenance", "abc1234"}, extraArgs...)
	var out, errOut bytes.Buffer
	rc := run(args, &out, &errOut)
	return rc, out.String(), errOut.String()
}

func baseFiles() map[string]string {
	return map[string]string{
		"server.go": `package hub

type Server struct{}

func (s *Server) Alpha() {}
func (s Server) Beta() {}
func helperFunc() {}
`,
		"helpers.go": `package hub

func pureHelper() int { return 1 }
`,
		"deps_foo.go": `package hub

func (s *Server) ForwardA() int {
	return 1
}
`,
		"zz_alias_foo.go": `package hub

type AliasType = int

func ForwardHelper() int { return 42 }
`,
	}
}

const baseBaseline = `# test header
pkg/hub/helpers.go | 0
pkg/hub/server.go | 2
`

func TestCleanFixturePasses(t *testing.T) {
	fx := newFixture(t, baseFiles(), baseBaseline)
	rc, _, stderr := fx.run()
	if rc != exitOK {
		t.Fatalf("expected exit 0, got %d; stderr:\n%s", rc, stderr)
	}
	if !strings.Contains(stderr, "analysed abc1234, 2 baselined prod files (2 *Server methods), 1 deps_*.go (1 *Server methods), 1 zz_alias_*.go — OK") {
		t.Fatalf("unexpected provenance banner:\n%s", stderr)
	}
}

func TestNewProdFileFails(t *testing.T) {
	files := baseFiles()
	files["new_feature.go"] = "package hub\nfunc (s *Server) NewMethod() {}\n"
	fx := newFixture(t, files, baseBaseline)
	rc, _, stderr := fx.run()
	if rc != exitViolations {
		t.Fatalf("expected exit 1, got %d; stderr:\n%s", rc, stderr)
	}
	if !strings.Contains(stderr, "NEW PROD FILE: pkg/hub/new_feature.go (1 *Server methods)") {
		t.Fatalf("missing NEW PROD FILE diagnostic:\n%s", stderr)
	}
}

func TestServerMethodGrowthFails(t *testing.T) {
	cases := []struct {
		name string
		add  string
	}{
		{"pointer receiver", "\nfunc (s *Server) Gamma() {}\n"},
		{"value receiver", "\nfunc (s Server) Gamma() {}\n"},
		{"unnamed pointer receiver", "\nfunc (*Server) Gamma() {}\n"},
		{"parenthesized receiver", "\nfunc (s *(Server)) Gamma() {}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := baseFiles()
			files["server.go"] += tc.add
			fx := newFixture(t, files, baseBaseline)
			rc, _, stderr := fx.run()
			if rc != exitViolations {
				t.Fatalf("expected exit 1, got %d; stderr:\n%s", rc, stderr)
			}
			if !strings.Contains(stderr, "METHOD GROWTH: pkg/hub/server.go (*Server methods: 2 -> 3, +1)") {
				t.Fatalf("missing METHOD GROWTH diagnostic:\n%s", stderr)
			}
		})
	}
}

func TestStaleBaselineDeletedFileFails(t *testing.T) {
	files := baseFiles()
	delete(files, "helpers.go")
	fx := newFixture(t, files, baseBaseline)
	rc, _, stderr := fx.run()
	if rc != exitViolations {
		t.Fatalf("expected exit 1, got %d; stderr:\n%s", rc, stderr)
	}
	if !strings.Contains(stderr, "STALE BASELINE: pkg/hub/helpers.go (file deleted; remove from baseline)") {
		t.Fatalf("missing STALE BASELINE deleted diagnostic:\n%s", stderr)
	}
}

func TestStaleBaselineLoweredCountFails(t *testing.T) {
	files := baseFiles()
	files["server.go"] = "package hub\ntype Server struct{}\nfunc (s *Server) Alpha() {}\n"
	fx := newFixture(t, files, baseBaseline)
	rc, _, stderr := fx.run()
	if rc != exitViolations {
		t.Fatalf("expected exit 1, got %d; stderr:\n%s", rc, stderr)
	}
	if !strings.Contains(stderr, "STALE BASELINE: pkg/hub/server.go (*Server methods decreased 2 -> 1; run --update)") {
		t.Fatalf("missing STALE BASELINE lowered diagnostic:\n%s", stderr)
	}
}

func TestTopLevelTestFilesIgnored(t *testing.T) {
	files := baseFiles()
	files["brand_new_test.go"] = "package hub\nfunc (s *Server) TestHelperMethod() {}\n"
	fx := newFixture(t, files, baseBaseline)
	rc, _, stderr := fx.run()
	if rc != exitOK {
		t.Fatalf("expected exit 0 when adding *_test.go, got %d; stderr:\n%s", rc, stderr)
	}
}

func TestDepsForwarderCap(t *testing.T) {
	makeMethod := func(lines int) string {
		// 1 line for func header + (lines-2) body lines + 1 closing brace = lines
		var b strings.Builder
		b.WriteString("package hub\n\nfunc (s *Server) Forward() {\n")
		for i := 0; i < lines-2; i++ {
			b.WriteString("\t_ = 1\n")
		}
		b.WriteString("}\n")
		return b.String()
	}

	t.Run("exactly 15 lines passes", func(t *testing.T) {
		files := baseFiles()
		files["deps_foo.go"] = makeMethod(15)
		fx := newFixture(t, files, baseBaseline)
		rc, _, stderr := fx.run()
		if rc != exitOK {
			t.Fatalf("expected exit 0 for 15-line deps method, got %d; stderr:\n%s", rc, stderr)
		}
	})

	t.Run("16 lines fails", func(t *testing.T) {
		files := baseFiles()
		files["deps_foo.go"] = makeMethod(16)
		fx := newFixture(t, files, baseBaseline)
		rc, _, stderr := fx.run()
		if rc != exitViolations {
			t.Fatalf("expected exit 1 for 16-line deps method, got %d; stderr:\n%s", rc, stderr)
		}
		if !strings.Contains(stderr, "DEPS CAP: pkg/hub/deps_foo.go:3 (*Server).Forward is 16 lines (max 15 in deps_*.go)") {
			t.Fatalf("missing DEPS CAP diagnostic:\n%s", stderr)
		}
	})
}

func TestAliasZeroServerMethods(t *testing.T) {
	files := baseFiles()
	files["zz_alias_foo.go"] += "\nfunc (s *Server) Sneaky() {}\n"
	fx := newFixture(t, files, baseBaseline)
	rc, _, stderr := fx.run()
	if rc != exitViolations {
		t.Fatalf("expected exit 1 for *Server method in zz_alias_*.go, got %d; stderr:\n%s", rc, stderr)
	}
	if !strings.Contains(stderr, "ALIAS METHOD: pkg/hub/zz_alias_foo.go:7 zz_alias_*.go must not declare *Server methods (found Sneaky)") {
		t.Fatalf("missing ALIAS METHOD diagnostic:\n%s", stderr)
	}
}

func TestBuildTaggedFilesCounted(t *testing.T) {
	files := baseFiles()
	files["platform_windows.go"] = "//go:build windows\n\npackage hub\n\nfunc (s *Server) WinOnly() {}\n"
	files["platform_unix.go"] = "//go:build unix\n\npackage hub\n\nfunc (s *Server) UnixOnly() {}\n"
	bl := `# header
pkg/hub/helpers.go | 0
pkg/hub/platform_unix.go | 1
pkg/hub/platform_windows.go | 1
pkg/hub/server.go | 2
`
	fx := newFixture(t, files, bl)
	rc, _, stderr := fx.run()
	if rc != exitOK {
		t.Fatalf("expected exit 0 for build-tagged files, got %d; stderr:\n%s", rc, stderr)
	}
}

func TestUpdateRatchetDownAndRefuseGrowth(t *testing.T) {
	t.Run("ratchet down succeeds and preserves header", func(t *testing.T) {
		files := baseFiles()
		delete(files, "helpers.go")
		files["server.go"] = "package hub\ntype Server struct{}\nfunc (s *Server) Alpha() {}\n"
		fx := newFixture(t, files, baseBaseline)

		rc, stdout, stderr := fx.run("-update")
		if rc != exitOK {
			t.Fatalf("expected exit 0 from -update, got %d; stderr:\n%s", rc, stderr)
		}
		if !strings.Contains(stdout, "removed 1, lowered 1, added 0, raised 0") {
			t.Fatalf("unexpected update summary:\n%s", stdout)
		}
		raw, err := os.ReadFile(fx.baselinePath)
		if err != nil {
			t.Fatal(err)
		}
		want := "# test header\npkg/hub/server.go | 1\n"
		if string(raw) != want {
			t.Fatalf("baseline mismatch:\ngot:\n%s\nwant:\n%s", string(raw), want)
		}
		// Re-checking must now pass.
		rc, _, stderr = fx.run()
		if rc != exitOK {
			t.Fatalf("expected exit 0 after ratchet, got %d; stderr:\n%s", rc, stderr)
		}
	})

	t.Run("update without allow-growth refuses new file and leaves baseline untouched", func(t *testing.T) {
		files := baseFiles()
		files["extra.go"] = "package hub\n"
		fx := newFixture(t, files, baseBaseline)

		rc, _, stderr := fx.run("-update")
		if rc != exitViolations {
			t.Fatalf("expected exit 1, got %d; stderr:\n%s", rc, stderr)
		}
		if !strings.Contains(stderr, "--update refused") {
			t.Fatalf("expected refusal message:\n%s", stderr)
		}
		raw, err := os.ReadFile(fx.baselinePath)
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != baseBaseline {
			t.Fatalf("baseline should not have been modified:\n%s", string(raw))
		}
	})

	t.Run("update with allow-growth writes new file and prints warning", func(t *testing.T) {
		files := baseFiles()
		files["extra.go"] = "package hub\nfunc (s *Server) Extra() {}\n"
		fx := newFixture(t, files, baseBaseline)

		rc, stdout, stderr := fx.run("-update", "-allow-growth")
		if rc != exitOK {
			t.Fatalf("expected exit 0, got %d; stderr:\n%s", rc, stderr)
		}
		if !strings.Contains(stderr, "WARNING (--allow-growth") {
			t.Fatalf("expected warning on stderr:\n%s", stderr)
		}
		if !strings.Contains(stdout, "added 1, raised 0") {
			t.Fatalf("expected summary on stdout:\n%s", stdout)
		}
		rc, _, stderr = fx.run()
		if rc != exitOK {
			t.Fatalf("expected exit 0 after allow-growth update, got %d; stderr:\n%s", rc, stderr)
		}
	})
}

func TestFailClosedExitCodes(t *testing.T) {
	t.Run("missing pkg/hub exits 4", func(t *testing.T) {
		root := t.TempDir()
		var out, errOut bytes.Buffer
		rc := run([]string{"-root", root, "-baseline", filepath.Join(root, "b.txt"), "-provenance", "x"}, &out, &errOut)
		if rc != exitNoInput {
			t.Fatalf("expected exit 4, got %d; stderr:\n%s", rc, errOut.String())
		}
	})

	t.Run("zero prod files exits 4", func(t *testing.T) {
		fx := newFixture(t, map[string]string{"only_test.go": "package hub\n"}, baseBaseline)
		rc, _, stderr := fx.run()
		if rc != exitNoInput {
			t.Fatalf("expected exit 4, got %d; stderr:\n%s", rc, stderr)
		}
	})

	t.Run("malformed baseline exits 3", func(t *testing.T) {
		fx := newFixture(t, baseFiles(), "pkg/hub/server.go 2\n")
		rc, _, _ := fx.run()
		if rc != exitToolError {
			t.Fatalf("expected exit 3, got %d", rc)
		}
	})

	t.Run("unsorted baseline exits 3", func(t *testing.T) {
		fx := newFixture(t, baseFiles(), "pkg/hub/server.go | 2\npkg/hub/helpers.go | 0\n")
		rc, _, _ := fx.run()
		if rc != exitToolError {
			t.Fatalf("expected exit 3, got %d", rc)
		}
	})

	t.Run("duplicate baseline path exits 3", func(t *testing.T) {
		fx := newFixture(t, baseFiles(), "pkg/hub/helpers.go | 0\npkg/hub/helpers.go | 0\n")
		rc, _, _ := fx.run()
		if rc != exitToolError {
			t.Fatalf("expected exit 3, got %d", rc)
		}
	})

	t.Run("empty baseline exits 3", func(t *testing.T) {
		fx := newFixture(t, baseFiles(), "# comment only\n\n")
		rc, _, _ := fx.run()
		if rc != exitToolError {
			t.Fatalf("expected exit 3, got %d", rc)
		}
	})

	t.Run("negative count exits 3", func(t *testing.T) {
		fx := newFixture(t, baseFiles(), "pkg/hub/helpers.go | -1\n")
		rc, _, _ := fx.run()
		if rc != exitToolError {
			t.Fatalf("expected exit 3, got %d", rc)
		}
	})

	t.Run("go syntax error exits 3", func(t *testing.T) {
		files := baseFiles()
		files["server.go"] = "package hub\nfunc (s *Server) Broken( {\n"
		fx := newFixture(t, files, baseBaseline)
		rc, _, _ := fx.run()
		if rc != exitToolError {
			t.Fatalf("expected exit 3, got %d", rc)
		}
	})

	t.Run("symlinked go file exits 3", func(t *testing.T) {
		fx := newFixture(t, baseFiles(), baseBaseline)
		target := filepath.Join(fx.root, "pkg", "hub", "helpers.go")
		link := filepath.Join(fx.root, "pkg", "hub", "linked.go")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		rc, _, _ := fx.run()
		if rc != exitToolError {
			t.Fatalf("expected exit 3, got %d", rc)
		}
	})

	t.Run("unknown flag exits 5", func(t *testing.T) {
		var out, errOut bytes.Buffer
		rc := run([]string{"-bogus"}, &out, &errOut)
		if rc != exitUsage {
			t.Fatalf("expected exit 5, got %d", rc)
		}
	})

	t.Run("allow-growth without update exits 5", func(t *testing.T) {
		var out, errOut bytes.Buffer
		rc := run([]string{"-allow-growth"}, &out, &errOut)
		if rc != exitUsage {
			t.Fatalf("expected exit 5, got %d", rc)
		}
	})
}

func TestGitProvenanceDirtyDetection(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a.txt")
	runGit("commit", "-m", "init")

	clean := gitProvenance(dir)
	if clean == "unknown" || strings.HasSuffix(clean, "-dirty") {
		t.Fatalf("expected clean short SHA, got %q", clean)
	}

	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirty := gitProvenance(dir)
	if dirty != clean+"-dirty" {
		t.Fatalf("expected %q, got %q", clean+"-dirty", dirty)
	}
}
