/*
Copyright 2026 The Scion Authors.
*/

package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// nonRootTestUIDGID returns the process's own uid/gid when running as a
// non-root user, or a synthetic non-zero pair (1000, 1000) when running as
// root (euid/uid == 0) so tests that exercise RequirePrivilegeDrop: true
// still pass under a root test runner. Supervisor.Run's home chown target is
// redirected to TestMain's sandbox directory, so returning (1000, 1000) as
// root never touches real /home/scion.
func nonRootTestUIDGID() (int, int) {
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 || gid == 0 {
		return 1000, 1000
	}
	return uid, gid
}

func TestRootSafety_TestMainSandboxesSystemPaths(t *testing.T) {
	if sandboxHomeDir == "" {
		t.Fatal("sandboxHomeDir was not set by TestMain")
	}
	for name, got := range map[string]string{
		"execContainerMOTDPath":          execContainerMOTDPath,
		"execContainerProfileScriptPath": execContainerProfileScriptPath,
		"terminationLogPath":             terminationLogPath,
		"conduitHostKeyDir":              conduitHostKeyDir,
		"playwrightFfmpegSeedDir":        playwrightFfmpegSeedDir,
	} {
		if !strings.HasPrefix(got, sandboxHomeDir) {
			t.Errorf("%s = %q, want path inside sandboxHomeDir %q", name, got, sandboxHomeDir)
		}
	}
	if strings.HasPrefix(filepath.Clean(runtimeTokenPathForInit), "/run/") {
		t.Errorf("runtimeTokenPathForInit = %q, must not target real /run under tests", runtimeTokenPathForInit)
	}
}

func TestRootSafety_FixupRootfsForScion_RefusesRealRoot(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("fixupRootfsForScion(\"/\", ...) did not panic under go test")
		}
		if !strings.Contains(fmt.Sprint(r), "refusing to mutate real") {
			t.Errorf("panic = %v, want message refusing to mutate real /", r)
		}
	}()
	fixupRootfsForScion("/", t.TempDir(), 1000, 1000)
}

func TestRootSafety_HardenSudoInRoot_RefusesRealRoot(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("hardenSudoInRoot(\"/\") did not panic under go test")
		}
		if !strings.Contains(fmt.Sprint(r), "refusing to mutate real") {
			t.Errorf("panic = %v, want message refusing to mutate real /", r)
		}
	}()
	hardenSudoInRoot("/")
}

func TestRootSafety_FixupEnforcedHooksDirChain_RefusesRealRoot(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("fixupEnforcedHooksDirChain(\"/\") did not panic under go test")
		}
		if !strings.Contains(fmt.Sprint(r), "refusing to mutate real") {
			t.Errorf("panic = %v, want message refusing to mutate real /", r)
		}
	}()
	fixupEnforcedHooksDirChain("/")
}

func TestRootSafety_FixupEnforcedHooksDirChain_ScopesToTempRoot(t *testing.T) {
	root := t.TempDir()
	hooksDir := filepath.Join(root, "run", "scion", "hooks")
	if err := os.MkdirAll(hooksDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hooksDir, 0o777); err != nil {
		t.Fatal(err)
	}

	fixupEnforcedHooksDirChain(root)

	info, err := os.Stat(hooksDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Errorf("hooksDir mode = %o, want 0755 (group/other write stripped under temp root)", got)
	}
}

func TestRootSafety_DirectSetUID_RefusesUnderGoTest(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("directSetUID did not panic under go test")
		}
		if !strings.Contains(fmt.Sprint(r), "directSetUIDAt") {
			t.Errorf("panic = %v, want message pointing to directSetUIDAt", r)
		}
	}()
	_ = directSetUID("scion", "1000", "1000", false)
}

func TestRootSafety_WriteExecContainerMOTD_RefusesRealEtcPaths(t *testing.T) {
	origMOTD, origProfile := execContainerMOTDPath, execContainerProfileScriptPath
	t.Cleanup(func() {
		execContainerMOTDPath, execContainerProfileScriptPath = origMOTD, origProfile
	})
	execContainerMOTDPath = "/etc/motd"
	execContainerProfileScriptPath = "/etc/profile.d/scion-exec-container.sh"

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("writeExecContainerMOTD did not panic when targeting real /etc paths under go test")
		}
		if !strings.Contains(fmt.Sprint(r), "refusing to write real /etc") {
			t.Errorf("panic = %v, want message refusing to write real /etc paths", r)
		}
	}()
	writeExecContainerMOTD()
}
