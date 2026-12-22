/*
Copyright 2026 The Scion Authors.
*/

package commands

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/envpolicy"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/dirfd"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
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

	t.Run("SCION_HARDENED=1 as non-root preserves marker for re-exec and skips rootfs mutation", func(t *testing.T) {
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

		if !applyHardenedContainerSudoHardening() {
			t.Fatal("applyHardenedContainerSudoHardening() = false when SCION_HARDENED=1")
		}

		if called {
			t.Fatal("hardenSudoInRoot was called for non-root euid")
		}
		if got := os.Getenv(envpolicy.HardenedEnvVar); got != "1" {
			t.Errorf("%s = %q, want \"1\" preserved until after RunInit re-exec", envpolicy.HardenedEnvVar, got)
		}
	})

	t.Run("SCION_HARDENED=1 as root invokes setuid strip, removes sudoers grants, is idempotent, and preserves marker for re-exec", func(t *testing.T) {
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
		stripCalls := 0
		runStripSudoSetuidBits = func(r string) bool {
			strippedRoot = r
			stripCalls++
			return stripCalls == 1
		}
		hardenedSudoRoot = root
		runInitGeteuid = func() int { return 0 }
		t.Setenv(envpolicy.HardenedEnvVar, "1")

		if !applyHardenedContainerSudoHardening() {
			t.Fatal("Pass 1 applyHardenedContainerSudoHardening() = false, want true")
		}
		if got := os.Getenv(envpolicy.HardenedEnvVar); got != "1" {
			t.Errorf("%s = %q after Pass 1, want \"1\" preserved until after RunInit re-exec", envpolicy.HardenedEnvVar, got)
		}
		// Pass 2 (post-re-exec) is idempotent.
		if !applyHardenedContainerSudoHardening() {
			t.Fatal("Pass 2 applyHardenedContainerSudoHardening() = false, want true")
		}
		if strippedRoot != root {
			t.Errorf("runStripSudoSetuidBits called with %q, want %q", strippedRoot, root)
		}
		if stripCalls != 2 {
			t.Errorf("runStripSudoSetuidBits calls = %d, want 2", stripCalls)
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

	t.Run("SCION_HARDENED=1 survives environ-purge re-exec, enforces RequirePrivilegeDrop on LifecycleManager, and is unset before child and scion-env", func(t *testing.T) {
		home := t.TempDir()
		setupRunInitAsRootlessScion(t, home)
		stubRunInitSideEffects(t)
		setTransportTokenEnv(t)
		t.Cleanup(func() { hub.EnforceTokenFileOwnerChecks(false) })

		// Simulate rootful PID 1 dropping to non-zero workload UID/GID.
		stubUID, stubGID := nonRootTestUIDGID()
		runInitGeteuid = func() int { return 0 }
		runInitGetegid = func() int { return 0 }
		var setupRequireDrops []bool
		runSetupHostUser = func(requireDrop bool) (int, int, bool) {
			setupRequireDrops = append(setupRequireDrops, requireDrop)
			return stubUID, stubGID, true
		}
		var hardenCalls atomic.Int32
		runHardenSudoInRoot = func(string) (bool, bool) {
			n := hardenCalls.Add(1)
			// Pass 1 strips; Pass 2 is an idempotent no-op.
			return n == 1, n == 1
		}

		var reExecCalls atomic.Int32
		var hardenedAtReExec string
		var pass2SawHardened bool
		var pass2LM *hooks.LifecycleManager
		var pass2LMSawRequireDrop bool
		var pass2TokenOwnerChecksArg *bool
		inPass2 := false

		origNewLM := runNewLifecycleManager
		runNewLifecycleManager = func(agentHome string, targetUID, targetGID int, requirePrivilegeDrop bool) (*hooks.LifecycleManager, bool) {
			lm, enforce := origNewLM(agentHome, targetUID, targetGID, requirePrivilegeDrop)
			if inPass2 {
				pass2LM = lm
				pass2LMSawRequireDrop = requirePrivilegeDrop
			}
			return lm, enforce
		}
		t.Cleanup(func() { runNewLifecycleManager = origNewLM })

		origEnforceTokenChecks := runEnforceTokenFileOwnerChecks
		runEnforceTokenFileOwnerChecks = func(enabled bool) {
			if inPass2 {
				v := enabled
				pass2TokenOwnerChecksArg = &v
			}
			origEnforceTokenChecks(enabled)
		}
		t.Cleanup(func() { runEnforceTokenFileOwnerChecks = origEnforceTokenChecks })

		childEnvMarker := filepath.Join(t.TempDir(), "child-env.txt")
		origReExec := reExecWithCleanEnv
		reExecWithCleanEnv = func() error {
			reExecCalls.Add(1)
			hardenedAtReExec = os.Getenv(envpolicy.HardenedEnvVar)
			pass2SawHardened = hardenedAtReExec == "1"
			// Simulate kernel execve replacing Pass 1 with Pass 2 using the
			// exact post-staging environment (transport token cleared,
			// SCION_HARDENED preserved across re-exec).
			inPass2 = true
			_ = RunInit([]string{"/bin/sh", "-c", `printf '%s' "${SCION_HARDENED:-unset}" > "$1"`, "sh", childEnvMarker}, InitRunOptions{
				DisableTermSignalForwarding: true,
			})
			inPass2 = false
			return nil
		}
		t.Cleanup(func() { reExecWithCleanEnv = origReExec })

		t.Setenv(envpolicy.HardenedEnvVar, "1")
		// RunInit's supervisor attempts credential drop for stubUID > 0 which
		// returns EPERM in unprivileged unit tests; ignore exit code here and
		// assert the exact Pass 1 -> Pass 2 security wiring directly.
		_ = RunInit([]string{"/bin/true"}, InitRunOptions{
			DisableTermSignalForwarding: true,
		})
		if reExecCalls.Load() != 1 {
			t.Fatalf("reExecWithCleanEnv calls = %d, want 1", reExecCalls.Load())
		}
		if hardenedAtReExec != "1" {
			t.Errorf("%s at reExecWithCleanEnv = %q, want \"1\" (must survive environ-purge re-exec)", envpolicy.HardenedEnvVar, hardenedAtReExec)
		}
		if !pass2SawHardened {
			t.Error("Pass 2 did not observe SCION_HARDENED=1 across re-exec")
		}
		if hardenCalls.Load() != 2 {
			t.Errorf("runHardenSudoInRoot calls = %d, want 2 (Pass 1 + idempotent Pass 2)", hardenCalls.Load())
		}
		if len(setupRequireDrops) != 2 || !setupRequireDrops[0] || !setupRequireDrops[1] {
			t.Errorf("runSetupHostUser requireDrop across passes = %v, want [true true]", setupRequireDrops)
		}
		if !pass2LMSawRequireDrop {
			t.Error("Pass 2 runNewLifecycleManager received requirePrivilegeDrop=false, want true under SCION_HARDENED=1 with euid=0")
		}
		if pass2LM == nil || !pass2LM.EnforcePrivilegeDrop {
			t.Errorf("Pass 2 LifecycleManager.EnforcePrivilegeDrop = %v (pass2LM=%v), want true so $HOME/.scion/hooks cannot execute as UID 0", pass2LM != nil && pass2LM.EnforcePrivilegeDrop, pass2LM != nil)
		}
		if pass2TokenOwnerChecksArg == nil || *pass2TokenOwnerChecksArg {
			t.Errorf("Pass 2 runEnforceTokenFileOwnerChecks = %v, want false on hardened Docker (Substrate-only check)", pass2TokenOwnerChecksArg)
		}
		if _, present := os.LookupEnv(envpolicy.HardenedEnvVar); present {
			t.Errorf("%s must be unset after Pass 2 RunInit completes", envpolicy.HardenedEnvVar)
		}
		if scionEnvRaw, err := os.ReadFile(filepath.Join(home, ".scion", "scion-env")); err == nil {
			if strings.Contains(string(scionEnvRaw), envpolicy.HardenedEnvVar) {
				t.Errorf("scion-env leaked %s: %s", envpolicy.HardenedEnvVar, string(scionEnvRaw))
			}
		}

		// Also run a rootless Pass 1 -> Pass 2 where the child /bin/sh actually
		// executes and writes its observed SCION_HARDENED value to childEnvMarker.
		homeRootless := t.TempDir()
		setupRunInitAsRootlessScion(t, homeRootless)
		stubRunInitSideEffects(t)
		setTransportTokenEnv(t)
		runInitGeteuid = func() int { return 1000 }
		runInitGetegid = func() int { return 1000 }
		runSetupHostUser = func(bool) (int, int, bool) { return 0, 0, true }
		reExecRootless := false
		reExecWithCleanEnv = func() error {
			reExecRootless = true
			if got := os.Getenv(envpolicy.HardenedEnvVar); got != "1" {
				t.Errorf("rootless Pass 1 reExecWithCleanEnv saw %s=%q, want \"1\"", envpolicy.HardenedEnvVar, got)
			}
			rc2 := RunInit([]string{"/bin/sh", "-c", `printf '%s' "${SCION_HARDENED:-unset}" > "$1"`, "sh", childEnvMarker}, InitRunOptions{
				DisableTermSignalForwarding: true,
			})
			if rc2 != 0 {
				t.Errorf("rootless Pass 2 RunInit exit code = %d, want 0", rc2)
			}
			return nil
		}
		t.Setenv(envpolicy.HardenedEnvVar, "1")
		if rc := RunInit([]string{"/bin/true"}, InitRunOptions{DisableTermSignalForwarding: true}); rc != 0 {
			t.Fatalf("rootless Pass 1 RunInit exit code = %d, want 0", rc)
		}
		if !reExecRootless {
			t.Fatal("expected rootless Pass 1 to invoke reExecWithCleanEnv")
		}
		got, err := os.ReadFile(childEnvMarker)
		if err != nil {
			t.Fatalf("read child env marker: %v", err)
		}
		if string(got) != "unset" {
			t.Errorf("child saw SCION_HARDENED=%q, want unset", string(got))
		}
		if scionEnvRaw, err := os.ReadFile(filepath.Join(homeRootless, ".scion", "scion-env")); err == nil {
			if strings.Contains(string(scionEnvRaw), envpolicy.HardenedEnvVar) {
				t.Errorf("rootless scion-env leaked %s: %s", envpolicy.HardenedEnvVar, string(scionEnvRaw))
			}
		}
	})

	t.Run("hardened Docker preserves project pre-start hook abort-on-failure and leaves token owner checks off", func(t *testing.T) {
		home := t.TempDir()
		setupRunInitAsRootlessScion(t, home)
		stubRunInitSideEffects(t)
		t.Cleanup(func() { hub.EnforceTokenFileOwnerChecks(false) })

		stubUID, stubGID := nonRootTestUIDGID()
		runInitGeteuid = func() int { return 0 }
		runInitGetegid = func() int { return 0 }
		runSetupHostUser = func(bool) (int, int, bool) { return stubUID, stubGID, true }
		runHardenSudoInRoot = func(string) (bool, bool) { return true, true }

		var gotTokenOwnerChecks *bool
		origEnforceTokenChecks := runEnforceTokenFileOwnerChecks
		runEnforceTokenFileOwnerChecks = func(enabled bool) {
			v := enabled
			gotTokenOwnerChecks = &v
			origEnforceTokenChecks(enabled)
		}
		t.Cleanup(func() { runEnforceTokenFileOwnerChecks = origEnforceTokenChecks })

		// Stage a failing Docker project pre-start hook at the standard
		// $HOME/.scion/hooks/pre-start.d/30-project-custom path. Hardened
		// Docker must still detect it as projectHookStaged and abort startup
		// before launching the child (not look only in hooks.EnforcedHooksDir).
		hookPath := resolveProjectHookPath(home, false)
		if err := os.MkdirAll(filepath.Dir(hookPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(hookPath, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}

		// Record whether RunInit reached harness launch (via pre-start failure
		// abort check: when projectHookStaged is true, RunInit returns 1 BEFORE
		// launching harness and writes PhaseError to agent-info.json).
		t.Setenv(envpolicy.HardenedEnvVar, "1")
		childRan := filepath.Join(t.TempDir(), "child-ran")
		rc := RunInit([]string{"/bin/sh", "-c", `touch "$1"`, "sh", childRan}, InitRunOptions{
			DisableReExec:               true,
			DisableTermSignalForwarding: true,
			DisablePortForwarding:       true,
		})
		if rc != 1 {
			t.Fatalf("RunInit exit code = %d, want 1 (failing project pre-start hook must abort hardened Docker startup)", rc)
		}
		if gotTokenOwnerChecks == nil || *gotTokenOwnerChecks {
			t.Errorf("runEnforceTokenFileOwnerChecks = %v, want false on hardened Docker", gotTokenOwnerChecks)
		}
		infoRaw, err := os.ReadFile(filepath.Join(home, "agent-info.json"))
		if err != nil {
			t.Fatalf("expected agent-info.json failure record from pre-start abort: %v", err)
		}
		if !strings.Contains(string(infoRaw), "pre-start") {
			t.Errorf("agent-info.json = %s, want pre-start hook failure reason (not harness launch failure)", string(infoRaw))
		}
	})
}
