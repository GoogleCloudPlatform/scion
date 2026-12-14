/*
Copyright 2026 The Scion Authors.
*/

package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
)

func TestApplyHardenedContainerSudoHardening(t *testing.T) {
	t.Run("unset SCION_HARDENED is a no-op", func(t *testing.T) {
		origRun := runHardenSudoInRoot
		origEUID := runInitGeteuid
		t.Cleanup(func() {
			runHardenSudoInRoot = origRun
			runInitGeteuid = origEUID
		})

		called := false
		runHardenSudoInRoot = func(string) (bool, bool) {
			called = true
			return false, false
		}
		runInitGeteuid = func() int { return 0 }
		t.Setenv(envpolicy.HardenedEnvVar, "")

		if applyHardenedContainerSudoHardening() {
			t.Fatal("applyHardenedContainerSudoHardening() = true when SCION_HARDENED was unset")
		}
		if called {
			t.Fatal("hardenSudoInRoot was called when SCION_HARDENED was unset")
		}
		if _, present := os.LookupEnv(envpolicy.HardenedEnvVar); present {
			t.Errorf("%s should be unset after applyHardenedContainerSudoHardening", envpolicy.HardenedEnvVar)
		}
	})

	t.Run("non-1 SCION_HARDENED is a no-op and still unsets env unconditionally", func(t *testing.T) {
		origRun := runHardenSudoInRoot
		origEUID := runInitGeteuid
		t.Cleanup(func() {
			runHardenSudoInRoot = origRun
			runInitGeteuid = origEUID
		})

		called := false
		runHardenSudoInRoot = func(string) (bool, bool) {
			called = true
			return false, false
		}
		runInitGeteuid = func() int { return 0 }
		t.Setenv(envpolicy.HardenedEnvVar, "0")

		if applyHardenedContainerSudoHardening() {
			t.Fatal("applyHardenedContainerSudoHardening() = true when SCION_HARDENED=0")
		}
		if called {
			t.Fatal("hardenSudoInRoot was called when SCION_HARDENED=0")
		}
		if _, present := os.LookupEnv(envpolicy.HardenedEnvVar); present {
			t.Errorf("%s should be unset unconditionally even when set to \"0\"", envpolicy.HardenedEnvVar)
		}
	})

	t.Run("SCION_HARDENED=1 as non-root unsets env and skips rootfs mutation", func(t *testing.T) {
		origRun := runHardenSudoInRoot
		origEUID := runInitGeteuid
		t.Cleanup(func() {
			runHardenSudoInRoot = origRun
			runInitGeteuid = origEUID
		})

		called := false
		runHardenSudoInRoot = func(string) (bool, bool) {
			called = true
			return false, false
		}
		runInitGeteuid = func() int { return 1000 }
		t.Setenv(envpolicy.HardenedEnvVar, "1")

		applyHardenedContainerSudoHardening()

		if called {
			t.Fatal("hardenSudoInRoot was called for non-root euid")
		}
		if _, present := os.LookupEnv(envpolicy.HardenedEnvVar); present {
			t.Errorf("%s should be unset after applyHardenedContainerSudoHardening", envpolicy.HardenedEnvVar)
		}
	})

	t.Run("SCION_HARDENED=1 as root invokes setuid strip, removes sudoers grants, and unsets env", func(t *testing.T) {
		origRoot := hardenedSudoRoot
		origEUID := runInitGeteuid
		origStrip := runStripSudoSetuidBits
		t.Cleanup(func() {
			hardenedSudoRoot = origRoot
			runInitGeteuid = origEUID
			runStripSudoSetuidBits = origStrip
		})

		root := t.TempDir()
		sudoersDir := filepath.Join(root, "etc", "sudoers.d")
		if err := os.MkdirAll(sudoersDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range sudoersGrantNames {
			if err := os.WriteFile(filepath.Join(sudoersDir, name), []byte("scion ALL=(ALL) NOPASSWD:ALL\n"), 0o440); err != nil {
				t.Fatal(err)
			}
		}
		unrelated := filepath.Join(sudoersDir, "README")
		if err := os.WriteFile(unrelated, []byte("keep\n"), 0o440); err != nil {
			t.Fatal(err)
		}

		strippedRoot := ""
		runStripSudoSetuidBits = func(r string) bool {
			strippedRoot = r
			return true
		}
		hardenedSudoRoot = root
		runInitGeteuid = func() int { return 0 }
		t.Setenv(envpolicy.HardenedEnvVar, "1")

		applyHardenedContainerSudoHardening()

		if _, present := os.LookupEnv(envpolicy.HardenedEnvVar); present {
			t.Errorf("%s should be unset after applyHardenedContainerSudoHardening", envpolicy.HardenedEnvVar)
		}
		if strippedRoot != root {
			t.Errorf("runStripSudoSetuidBits called with %q, want %q", strippedRoot, root)
		}
		for _, name := range sudoersGrantNames {
			if _, err := os.Stat(filepath.Join(sudoersDir, name)); !os.IsNotExist(err) {
				t.Errorf("/etc/sudoers.d/%s still exists (err=%v)", name, err)
			}
		}
		if _, err := os.Stat(unrelated); err != nil {
			t.Errorf("unrelated file /etc/sudoers.d/README was disturbed: %v", err)
		}
	})

	t.Run("SCION_HARDENED=1 as root strips real setuid sudo binary under trusted root", func(t *testing.T) {
		origRoot := hardenedSudoRoot
		origEUID := runInitGeteuid
		t.Cleanup(func() {
			hardenedSudoRoot = origRoot
			runInitGeteuid = origEUID
		})

		root := trustedTestRoot(t)
		sudoPath := plantSetuidSudo(t, root, "usr/bin")
		if err := dirfd.VerifyRootOwnedExecutable(sudoPath); err != nil {
			t.Skipf("host ancestor path of %s is not trusted by dirfd: %v", sudoPath, err)
		}

		hardenedSudoRoot = root
		runInitGeteuid = func() int { return 0 }
		t.Setenv(envpolicy.HardenedEnvVar, "1")

		applyHardenedContainerSudoHardening()

		info, err := os.Stat(sudoPath)
		if err != nil {
			t.Fatalf("stat sudo binary: %v", err)
		}
		if info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			t.Errorf("sudo special mode bits = %v, want all cleared", info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky))
		}
	})
}

func TestRunInit_HardenedProfileNeutralizesSudoBeforeChild(t *testing.T) {
	origSetup := runSetupHostUser
	origEUID := runInitGeteuid
	origEGID := runInitGetegid
	origHarden := runHardenSudoInRoot
	origRoot := hardenedSudoRoot
	t.Cleanup(func() {
		runSetupHostUser = origSetup
		runInitGeteuid = origEUID
		runInitGetegid = origEGID
		runHardenSudoInRoot = origHarden
		hardenedSudoRoot = origRoot
	})

	t.Setenv("SCION_TELEMETRY_ENABLED", "false")

	t.Run("root with SCION_HARDENED=1 and UID 0 target fails closed without launching child", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			uid, gid int
			rootless bool
		}{
			{"rootless_zero", 0, 0, true},
			{"rootful_zero", 0, 0, false},
			{"zero_gid", 1000, 0, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var setupSawRequireDrop bool
				runSetupHostUser = func(requireDrop bool) (int, int, bool) {
					setupSawRequireDrop = requireDrop
					return tc.uid, tc.gid, tc.rootless
				}
				runInitGeteuid = func() int { return 0 }
				runInitGetegid = func() int { return 0 }
				calledWith := ""
				runHardenSudoInRoot = func(root string) (bool, bool) {
					calledWith = root
					return true, true
				}
				fakeRoot := t.TempDir()
				hardenedSudoRoot = fakeRoot
				t.Setenv(envpolicy.HardenedEnvVar, "1")

				childMarker := filepath.Join(t.TempDir(), "child-ran")
				rc := RunInit([]string{"/bin/sh", "-c", `touch "$1"`, "sh", childMarker}, InitRunOptions{DisableReExec: true})
				if rc != exitCodePrivilegeDropRequired {
					t.Fatalf("RunInit exit code = %d, want exitCodePrivilegeDropRequired (%d)", rc, exitCodePrivilegeDropRequired)
				}
				if !setupSawRequireDrop {
					t.Error("expected runSetupHostUser to receive requirePrivilegeDrop=true when SCION_HARDENED=1 as root")
				}
				if calledWith != fakeRoot {
					t.Errorf("runHardenSudoInRoot called with %q, want %q", calledWith, fakeRoot)
				}
				if _, present := os.LookupEnv(envpolicy.HardenedEnvVar); present {
					t.Errorf("%s should be unset even when hardened init fails closed", envpolicy.HardenedEnvVar)
				}
				if _, err := os.Stat(childMarker); !os.IsNotExist(err) {
					t.Fatalf("child command ran as UID 0 despite hardened mode refusal (stat err=%v)", err)
				}
			})
		}
	})

	t.Run("non-root with SCION_HARDENED=1 unsets env before child and skips root-only sudo mutation", func(t *testing.T) {
		runSetupHostUser = func(bool) (int, int, bool) { return 0, 0, true }
		runInitGeteuid = func() int { return 1000 }
		runInitGetegid = func() int { return 1000 }
		hardenCalled := false
		runHardenSudoInRoot = func(string) (bool, bool) {
			hardenCalled = true
			return false, false
		}
		t.Setenv(envpolicy.HardenedEnvVar, "1")

		markerFile := filepath.Join(t.TempDir(), "child-env.txt")
		rc := RunInit([]string{"/bin/sh", "-c", `printf '%s' "${SCION_HARDENED:-unset}" > "$1"`, "sh", markerFile}, InitRunOptions{DisableReExec: true})
		if rc != 0 {
			t.Fatalf("RunInit exit code = %d, want 0", rc)
		}
		if hardenCalled {
			t.Error("runHardenSudoInRoot must not run when init is already non-root")
		}
		got, err := os.ReadFile(markerFile)
		if err != nil {
			t.Fatalf("read child marker: %v", err)
		}
		if string(got) != "unset" {
			t.Errorf("child saw SCION_HARDENED=%q, want unset", string(got))
		}
	})

	t.Run("SCION_HARDENED=0 unsets env before child and does not invoke sudo hardening", func(t *testing.T) {
		runSetupHostUser = func(bool) (int, int, bool) { return 0, 0, true }
		runInitGeteuid = func() int { return 0 }
		runInitGetegid = func() int { return 0 }
		called := false
		runHardenSudoInRoot = func(string) (bool, bool) {
			called = true
			return false, false
		}
		t.Setenv(envpolicy.HardenedEnvVar, "0")

		markerFile := filepath.Join(t.TempDir(), "child-env.txt")
		rc := RunInit([]string{"/bin/sh", "-c", `printf '%s' "${SCION_HARDENED:-unset}" > "$1"`, "sh", markerFile}, InitRunOptions{DisableReExec: true})
		if rc != 0 {
			t.Fatalf("RunInit exit code = %d, want 0", rc)
		}
		if called {
			t.Fatal("runHardenSudoInRoot must not run when SCION_HARDENED=0")
		}
		got, err := os.ReadFile(markerFile)
		if err != nil {
			t.Fatalf("read child marker: %v", err)
		}
		if string(got) != "unset" {
			t.Errorf("child saw SCION_HARDENED=%q, want unset", string(got))
		}
	})

	t.Run("without SCION_HARDENED does not invoke sudo hardening", func(t *testing.T) {
		runSetupHostUser = func(bool) (int, int, bool) { return 0, 0, true }
		runInitGeteuid = func() int { return 0 }
		runInitGetegid = func() int { return 0 }
		called := false
		runHardenSudoInRoot = func(string) (bool, bool) {
			called = true
			return false, false
		}
		t.Setenv(envpolicy.HardenedEnvVar, "")

		rc := RunInit([]string{"/bin/true"}, InitRunOptions{DisableReExec: true})
		if rc != 0 {
			t.Fatalf("RunInit exit code = %d, want 0", rc)
		}
		if called {
			t.Fatal("runHardenSudoInRoot must not run when SCION_HARDENED is unset")
		}
	})
}
