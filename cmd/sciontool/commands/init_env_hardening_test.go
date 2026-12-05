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

package commands

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
)

func TestWriteEnvFile_ShellSafetyRoundTrip(t *testing.T) {
	tmpHome := t.TempDir()
	markerDir := t.TempDir()
	substMarker := filepath.Join(markerDir, "subst-ran")
	backtickMarker := filepath.Join(markerDir, "backtick-ran")

	cases := map[string]string{
		"SCION_TEST_SUBST":    "$(touch " + substMarker + ")",
		"SCION_TEST_BACKTICK": "`touch " + backtickMarker + "`",
		"SCION_TEST_SQUOTE":   "it's a 'quoted' value",
		"SCION_TEST_DQUOTE":   `say "hello" and \"world\"`,
		"SCION_TEST_DOLLAR":   "$HOME ${USER} $PATH",
		"SCION_TEST_NEWLINE":  "line1\nline2\nline3",
		"SCION_TEST_COMBINED": "'$(touch " + substMarker + ")' \"`touch " + backtickMarker + "`\" $HOME\nsecond line",
		"SCION_TEST_EMPTY":    "",
	}
	for k, v := range cases {
		t.Setenv(k, v)
	}
	t.Setenv(state.StartCmdEnvVar, "/home/scion/.scion/start-cmd")

	writeEnvFile(tmpHome, 0, 0)

	envPath := filepath.Join(tmpHome, ".scion", "scion-env")
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read scion-env: %v", err)
	}
	if strings.Contains(string(raw), state.StartCmdEnvVar) {
		t.Fatalf("scion-env must not export %s, got:\n%s", state.StartCmdEnvVar, string(raw))
	}

	// Source scion-env in a clean POSIX shell and verify every variable round-trips
	// verbatim without executing any command substitution or parameter expansion.
	for k, want := range cases {
		cmd := exec.Command("/bin/sh", "-c", `. "$1"; eval "printf '%s' \"\$$2\""`, "sh", envPath, k)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/should-not-expand"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("sourcing scion-env for %s failed: %v\noutput: %s", k, err, out)
		}
		if string(out) != want {
			t.Errorf("%s round-trip mismatch:\n got: %q\nwant: %q", k, string(out), want)
		}
	}

	// Verify SCION_START_CMD is not set after sourcing scion-env.
	cmd := exec.Command("/bin/sh", "-c", `. "$1"; printf '%s' "${SCION_START_CMD:-__UNSET__}"`, "sh", envPath)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sourcing scion-env for SCION_START_CMD check failed: %v\noutput: %s", err, out)
	}
	if string(out) != "__UNSET__" {
		t.Errorf("SCION_START_CMD was exported by scion-env: %q", string(out))
	}

	for _, marker := range []string{substMarker, backtickMarker} {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Errorf("shell command substitution executed during scion-env source (marker %s exists)", marker)
		}
	}
}

func TestFormatEnvFileLines_Validation(t *testing.T) {
	environ := []string{
		"SCION_VALID_1=hello",
		"GITHUB_TOKEN=ghp_abc",
		"SCION_START_CMD=/home/scion/.scion/start-cmd",
		"SCION_BAD-DASH=1",
		"SCION_BAD SPACE=1",
		"SCION_BAD;SEMI=1",
		"SCION_BAD$(id)=1",
		"SCION_BAD.DOT=1",
		"SCION_NUL_VAL=before\x00after",
		"SCION_NUL\x00NAME=val",
		"NOT_SCION=ignored",
		"MALFORMED_NO_EQUALS",
	}

	lines := formatEnvFileLines(environ)
	joined := strings.Join(lines, "\n")

	wantPresent := []string{
		"export SCION_VALID_1='hello'",
		"export GITHUB_TOKEN='ghp_abc'",
	}
	for _, w := range wantPresent {
		if !strings.Contains(joined, w) {
			t.Errorf("expected %q in formatted env lines, got:\n%s", w, joined)
		}
	}

	wantAbsent := []string{
		"SCION_START_CMD",
		"SCION_BAD-DASH",
		"SCION_BAD SPACE",
		"SCION_BAD;SEMI",
		"SCION_BAD$(id)",
		"SCION_BAD.DOT",
		"SCION_NUL_VAL",
		"SCION_NUL",
		"NOT_SCION",
		"MALFORMED_NO_EQUALS",
	}
	for _, bad := range wantAbsent {
		if strings.Contains(joined, bad) {
			t.Errorf("unexpected %q in formatted env lines:\n%s", bad, joined)
		}
	}
}

func TestResolveStartCmdFileArgs(t *testing.T) {
	t.Run("reads regular start command file into sh -c", func(t *testing.T) {
		dir := t.TempDir()
		startPath := filepath.Join(dir, "start-cmd")
		wantCmd := `tmux new-session -d -s scion -n agent sh -c 'echo $(id) ` + "`uname`" + `' \; attach-session -t scion`
		if err := os.WriteFile(startPath, []byte(wantCmd+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		getenv := func(k string) string {
			if k == state.StartCmdEnvVar {
				return startPath
			}
			return ""
		}
		got, err := resolveStartCmdFileArgs([]string{"sh", startPath}, getenv)
		if err != nil {
			t.Fatalf("resolveStartCmdFileArgs: %v", err)
		}
		if len(got) != 3 || got[0] != "sh" || got[1] != "-c" || got[2] != wantCmd {
			t.Errorf("got %q, want [sh -c %q]", got, wantCmd)
		}
	})

	t.Run("refuses symlink at start command file path", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("echo hi\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "start-cmd")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		getenv := func(k string) string {
			if k == state.StartCmdEnvVar {
				return link
			}
			return ""
		}
		if _, err := resolveStartCmdFileArgs([]string{"sh", link}, getenv); err == nil {
			t.Fatal("expected error for symlinked start command file, got nil")
		}
	})

	t.Run("returns error on missing or empty file", func(t *testing.T) {
		dir := t.TempDir()
		missing := filepath.Join(dir, "missing")
		getenvMissing := func(k string) string {
			if k == state.StartCmdEnvVar {
				return missing
			}
			return ""
		}
		if _, err := resolveStartCmdFileArgs([]string{"sh", missing}, getenvMissing); err == nil {
			t.Fatal("expected error for missing start command file, got nil")
		}

		empty := filepath.Join(dir, "empty")
		if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		getenvEmpty := func(k string) string {
			if k == state.StartCmdEnvVar {
				return empty
			}
			return ""
		}
		if _, err := resolveStartCmdFileArgs([]string{"sh", empty}, getenvEmpty); err == nil {
			t.Fatal("expected error for empty start command file, got nil")
		}
	})

	t.Run("leaves non-matching childArgs unchanged", func(t *testing.T) {
		in := []string{"sh", "-c", "echo hi"}
		got, err := resolveStartCmdFileArgs(in, func(string) string { return "/home/scion/.scion/start-cmd" })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(got) != len(in) || got[2] != in[2] {
			t.Errorf("got %q, want %q", got, in)
		}
	})
}

func TestChildRecordsHarnessExitCode_StartCmdFile(t *testing.T) {
	dir := t.TempDir()
	withExit := filepath.Join(dir, "with-exit")
	if err := os.WriteFile(withExit, []byte("tmux new-session ... > "+harnessExitCodePath+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withoutExit := filepath.Join(dir, "without-exit")
	if err := os.WriteFile(withoutExit, []byte("sleep infinity\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fuseArgs := []string{"sh", "-c", `mount-fuse && ` + state.FUSEStartCmdExecSuffix}
	if !childRecordsHarnessExitCode(fuseArgs, func(k string) string {
		if k == state.StartCmdEnvVar {
			return withExit
		}
		return ""
	}) {
		t.Error("expected childRecordsHarnessExitCode=true when SCION_START_CMD file references harnessExitCodePath")
	}
	if childRecordsHarnessExitCode(fuseArgs, func(k string) string {
		if k == state.StartCmdEnvVar {
			return withoutExit
		}
		return ""
	}) {
		t.Error("expected childRecordsHarnessExitCode=false when SCION_START_CMD file does not reference harnessExitCodePath")
	}
}

func TestResolveShellStartCmdArgs_FilePathHandoff(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	startPath := filepath.Join(dir, "start-cmd")
	script := "printf '%s' \"${SCION_START_CMD:-__STRIPPED__}\" > " + posixShellSingleQuote(marker) + "\n"
	if err := os.WriteFile(startPath, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}

	in := []string{"sh", "-c", `true && ` + state.FUSEStartCmdExecSuffix}
	got := resolveShellStartCmdArgs(in, func(k string) string {
		if k == state.StartCmdEnvVar {
			return startPath
		}
		return ""
	})

	want := []string{"sh", "-c", `true && exec sh "$1"`, "sh", startPath}
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if hasUnresolvedScionEnvRef(got) {
		t.Errorf("resolved args still reference SCION_* env var: %q", got)
	}

	// Execute with SCION_* stripped from child env.
	cmd := exec.Command(got[0], got[1:]...)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("resolved FUSE wrapper failed: %v\noutput: %s", err, out)
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("start command script did not execute: %v", err)
	}
	if string(data) != "__STRIPPED__" {
		t.Errorf("child saw SCION_START_CMD=%q, want stripped", string(data))
	}
}
