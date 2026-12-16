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

//go:build unix

package runtime

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSplitSbxMounts(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config")
	if err := os.WriteFile(cfgFile, []byte("[core]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := &sbxSpec{Mounts: []sbxMount{
		{Source: dir, Target: "/workspace"},
		{Source: cfgFile, Target: "/repo-root/.git/config", ReadOnly: true},
	}}
	files, err := splitSbxMounts(spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Mounts) != 1 || spec.Mounts[0].Target != "/workspace" {
		t.Errorf("directory mounts = %+v", spec.Mounts)
	}
	if len(files) != 1 || files[0].Target != "/repo-root/.git/config" || string(files[0].Data) != "[core]\n" {
		t.Errorf("file binds = %+v", files)
	}
}

func TestSplitSbxMounts_Refusals(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, bytes.Repeat([]byte("x"), sbxFileBindMax+1), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, m := range map[string]sbxMount{
		"writable file":  {Source: file, Target: "/f"},
		"linked file":    {Source: link, Target: "/f", ReadOnly: true},
		"too large":      {Source: big, Target: "/f", ReadOnly: true},
		"missing source": {Source: filepath.Join(dir, "missing"), Target: "/f", ReadOnly: true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := splitSbxMounts(&sbxSpec{Mounts: []sbxMount{m}}); err == nil {
				t.Fatal("splitSbxMounts accepted it")
			}
		})
	}
	if _, err := splitSbxMounts(&sbxSpec{Mounts: []sbxMount{{Source: file, Target: "/f"}}}); !errors.Is(err, errSbxUnsupported) {
		t.Errorf("a writable single-file bind = %v, want errSbxUnsupported", err)
	}
}

func TestSbxFilesTar(t *testing.T) {
	data, err := sbxFilesTar([]sbxFileBind{{Data: []byte("one")}, {Data: []byte("two!")}})
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(data))
	for i, want := range []string{"one", "two!"} {
		hdr, err := tr.Next()
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		if hdr.Name != []string{"0", "1"}[i] || hdr.Mode != 0o444 || hdr.Uid != 0 || hdr.Gid != 0 || string(body) != want {
			t.Errorf("entry %d = %+v %q", i, hdr, body)
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Errorf("extra entries: %v", err)
	}
}

func TestSbxPrepareScript(t *testing.T) {
	script := sbxPrepareScript("scion",
		[]string{"/workspace/.scion/agents", "/odd path/it's"},
		[]sbxFileBind{{Target: "/repo-root/.git/config"}, {Target: "/repo-root/.git/worktrees/a/gitdir"}},
	)
	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("the script does not parse: %v\n%s\n%s", err, out, script)
	}
	for _, want := range []string{
		"find / -xdev -type f -perm /6000 -exec chmod ug-s {} +",
		`fail "setuid or setgid files remain in the sandbox"`,
		"/var/run/docker.sock",
		"command -v setpriv",
		"command -v getcap >/dev/null 2>&1 && command -v setcap >/dev/null 2>&1 || fail",
		"tar -x -C '/run/scion/sbx-files'",
		"mount --bind '/run/scion/sbx-files/0' '/repo-root/.git/config'",
		"mount -o remount,bind,ro '/repo-root/.git/worktrees/a/gitdir'",
		"mount -t tmpfs -o mode=0755 tmpfs '/workspace/.scion/agents'",
		`mount -t tmpfs -o mode=0755 tmpfs '/odd path/it'\''s'`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q:\n%s", want, script)
		}
	}
	// The confinement runs before any bind or mask.
	if strings.Index(script, "chmod ug-s") > strings.Index(script, "mount --bind") {
		t.Error("binds are mounted before the sandbox is confined")
	}
	if noFiles := sbxPrepareScript("scion", nil, nil); strings.Contains(noFiles, "tar -x") {
		t.Error("the script reads a tar when there are no single-file binds")
	}
}

// mounted() must match targets as /proc/self/mounts writes them, with
// spaces and backslashes octal-escaped.
func TestSbxPrepareScript_MountedMatchesEscapedTargets(t *testing.T) {
	var fn string
	for _, line := range strings.Split(sbxPrepareScript("scion", nil, nil), "\n") {
		if strings.HasPrefix(line, "mounted() {") {
			fn = line
		}
	}
	mounts := filepath.Join(t.TempDir(), "mounts")
	targets := []string{"/plain", "/Users/a/My Projects/repo", `/back\slash`}
	var fixture strings.Builder
	for _, target := range targets {
		fixture.WriteString("tmpfs " + mountsEscape(target) + " tmpfs ro,relatime 0 0\n")
	}
	if err := os.WriteFile(mounts, []byte(fixture.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	fn = strings.Replace(fn, "/proc/self/mounts", shellQuote(mounts), 1)
	check := func(target string) error {
		return exec.Command("sh", "-c", fn+"\nmounted "+shellQuote(mountsEscape(target))+" '^ro(,|$)'").Run()
	}
	for _, target := range targets {
		if err := check(target); err != nil {
			t.Errorf("mounted(%q) = %v", target, err)
		}
	}
	if err := check("/absent"); err == nil {
		t.Error("mounted() matched a target that is not mounted")
	}
}

func TestSbxInitCommand(t *testing.T) {
	cmd := sbxInitCommand("tmux new-session -s scion", "/home/scion/.scion/sbx-init.log", "/home/scion/.scion/sbx-init.exit", 1000, 1001)
	if out, err := exec.Command("sh", "-n", "-c", cmd).CombinedOutput(); err != nil {
		t.Fatalf("the command does not parse: %v\n%s\n%s", err, out, cmd)
	}
	// Both files are opened by the root shell before the agent starts, and
	// the agent tree does not inherit the exit file.
	for _, want := range []string{"exec 3>", "3>&-", "echo $? >&3", "kill -TERM 1", "--no-new-privs", "SCION_HOST_UID=1000 SCION_HOST_GID=1001 setpriv", "PATH=" + sbxRootPath + "; nohup /bin/sh"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("init command lacks %q: %s", want, cmd)
		}
	}
}

func TestParseSbxIDs(t *testing.T) {
	if uid, gid, err := parseSbxIDs("noise\nscion-sbx-ids 1000 1001\n"); err != nil || uid != 1000 || gid != 1001 {
		t.Errorf("parseSbxIDs = %d, %d, %v", uid, gid, err)
	}
	if _, _, err := parseSbxIDs("scion-sbx-ids 0 0\n"); !errors.Is(err, errSbxUnsupported) {
		t.Errorf("a root agent user = %v, want errSbxUnsupported", err)
	}
	for _, out := range []string{"", "scion-sbx-ids x 1\n", "scion-sbx-ids -1 1\n"} {
		if _, _, err := parseSbxIDs(out); err == nil {
			t.Errorf("parseSbxIDs(%q) accepted it", out)
		}
	}
}

func TestPrepareSbxHome(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".scion", "sbx-primary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".scion", "sbx-primary", "left-over"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "broker-file")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Links the agent planted where root in the sandbox will write.
	for _, rel := range []string{sbxInitLogRel, sbxInitExitRel} {
		if err := os.Symlink(target, filepath.Join(home, rel)); err != nil {
			t.Fatal(err)
		}
	}
	if err := prepareSbxHome(home); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{sbxInitLogRel, sbxInitExitRel} {
		if _, err := os.Lstat(filepath.Join(home, rel)); !os.IsNotExist(err) {
			t.Errorf("%s still present: %v", rel, err)
		}
	}
	if data, _ := os.ReadFile(target); string(data) != "keep" {
		t.Errorf("the link target was changed: %q", data)
	}
	entries, err := os.ReadDir(filepath.Join(home, sbxPrimaryRel))
	if err != nil || len(entries) != 0 {
		t.Errorf("primary directory not empty: %v, %v", entries, err)
	}

	// A linked .scion is refused rather than followed.
	linked := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(linked, ".scion")); err != nil {
		t.Fatal(err)
	}
	if err := prepareSbxHome(linked); err == nil {
		t.Error("prepareSbxHome followed a linked .scion")
	}
}

func TestDockerSandboxExec_RunsWithNoNewPrivs(t *testing.T) {
	m := newMockSbx(t, "")
	rt := m.runtime(t)
	id, err := rt.Run(context.Background(), sandboxRunConfig(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := rt.Exec(context.Background(), id, []string{"cat", "/etc/hostname"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if _, err := rt.ExecWithStdin(context.Background(), id, []string{"cat"}, strings.NewReader("in")); err != nil {
		t.Fatalf("ExecWithStdin: %v", err)
	}
	calls := m.calls(t)
	for _, want := range []string{
		"exec -u scion proj--agent1 setpriv --no-new-privs -- cat /etc/hostname",
		"exec -i -u scion proj--agent1 setpriv --no-new-privs -- cat",
	} {
		if callIndex(calls, want) < 0 {
			t.Errorf("no call %q in:\n%s", want, strings.Join(calls, "\n"))
		}
	}
}
