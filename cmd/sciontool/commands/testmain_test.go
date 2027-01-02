/*
Copyright 2026 The Scion Authors.
*/

package commands

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hub"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/log"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/metadata"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/substrate"
	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/supervisor"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging/loglevel"
)

// errScionUserLookupDisabledInTests is what scionUserLookup/lookupUserByID
// return by default for the lifetime of this test binary (see TestMain).
var errScionUserLookupDisabledInTests = errors.New("scionUserLookup/lookupUserByID: real user lookups are disabled by TestMain; a test that needs a resolved user must override the var itself (scoped with t.Cleanup)")

// sandboxHomeDir is the throwaway directory TestMain points HOME and the
// XDG base directories at, for the lifetime of this test binary. Tests that
// need to check what did or didn't get written under it (see
// TestGoCachesEscapeSandboxHOME) read this instead of recomputing it.
var sandboxHomeDir string

// realHomeDir is this test binary's own real, original $HOME, captured
// before TestMain redirects HOME to sandboxHomeDir below. A fixture that
// must pass a real root-owned-or-self-owned chain check (e.g.
// dirfd.VerifyRootOwnedExecutable, which trustedTestRoot in
// substrate_rootfs_test.go anchors under this) cannot use t.TempDir() or
// sandboxHomeDir: both resolve under the real, world-writable "/tmp", which
// fails that check on mode alone before the fixture's own content is ever
// reached. The real $HOME (e.g. "/home/scion") is trusted for the same
// reason production's real "/home/scion" is: owned by the user actually
// running this process, not group- or world-writable.
var realHomeDir string

// postTestMainScionEnv snapshots every SCION_* env var still set right after
// TestMain finishes scrubbing and configuring the sandbox, before m.Run().
var postTestMainScionEnv map[string]string

// resolveRealGoCaches finds this machine's real GOCACHE, GOMODCACHE and
// GOPATH before TestMain redirects HOME and XDG_CACHE_HOME to a throwaway
// directory, and exports them explicitly so any child `go` process this
// test binary launches (several tests here build or introspect sciontool
// with `go build`/`go list`) keeps writing to the real caches instead of
// deriving a fresh module cache and build cache under the throwaway
// directory. Go's module cache is written read-only, so a child `go`
// process that populated one there would survive TestMain's own cleanup.
// Each variable is taken from the environment if already set; otherwise
// this runs `go env` once for whichever ones are still missing. If that
// fails, it reports the failure to stderr and leaves the missing variables
// unset, so a child `go` process falls back to deriving its caches from the
// about-to-be-sandboxed HOME/XDG_CACHE_HOME — the pre-existing behaviour —
// rather than aborting the test binary.
func resolveRealGoCaches() {
	names := []string{"GOCACHE", "GOMODCACHE", "GOPATH"}
	var missing []string
	for _, name := range names {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return
	}
	out, err := exec.Command("go", append([]string{"env"}, missing...)...).Output()
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to resolve real %s via `go env`: %v; child go processes may derive caches from the sandboxed HOME instead\n", strings.Join(missing, ", "), err)
		return
	}
	values := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(values) != len(missing) {
		fmt.Fprintf(os.Stderr, "TestMain: unexpected `go env %s` output (%d line(s), want %d); child go processes may derive caches from the sandboxed HOME instead\n", strings.Join(missing, " "), len(values), len(missing))
		return
	}
	for i, name := range missing {
		if values[i] == "" {
			continue
		}
		_ = os.Setenv(name, values[i])
	}
}

// removeSandboxHome makes every file and directory under dir writable by
// its owner, then removes the tree, and returns whatever os.RemoveAll still
// couldn't clear. A real module cache directory (which resolveRealGoCaches
// exists to prevent from ever being written here, but this is the backstop)
// contains read-only files and directories by design, so a plain
// os.RemoveAll can silently leave them behind. filepath.Walk uses Lstat and
// never descends into a symlink, and the chmod pass never follows one either
// (a symlink's own Lstat mode is always 0o777 on Linux, so the
// mode&0o200==0 guard never fires for one) — a symlink inside dir that
// points outside it is removed as a link, but its target is left untouched.
// The caller decides whether and how to report a non-nil error; this
// function does not print anything itself.
func removeSandboxHome(dir string) error {
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil // best effort; the RemoveAll below reports what's left.
		}
		if info.Mode()&0o200 == 0 {
			_ = os.Chmod(path, info.Mode()|0o200)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// disableGoTelemetry writes the go command's own telemetry mode file
// ("off") under configHome, the directory a child `go` process will use as
// os.UserConfigDir(). In the default "local" mode every `go` invocation
// writes counters under $XDG_CONFIG_HOME/go/telemetry and may start a
// detached helper that recreates that tree after the parent exits — and so
// after TestMain's cleanup, or t.TempDir's, has already removed it.
// GOTELEMETRY is not settable through the environment; the mode file is
// the supported switch (it is what `go telemetry off` writes).
func disableGoTelemetry(configHome string) error {
	dir := filepath.Join(configHome, "go", "telemetry")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "mode"), []byte("off"), 0o644)
}

// selfCheckHelperEnv, when set to any non-empty value, makes this test
// binary behave as a lightweight standalone helper process instead of
// running the test suite: it calls verifySelfBinaryRootOwned() directly
// against its own running location and exits, printing "PASS" or "FAIL: "
// plus the error. This lets a test copy the compiled test binary itself to
// a controlled location (a real self-owned trusted chain, or a real
// world-writable one) and run it as a real subprocess, so
// verifySelfBinaryRootOwned's accept path can be exercised for real without
// needing actual root — unlike a fake "root-owned" fixture, whose ownership
// can't be constructed without CAP_CHOWN, this controls the one thing an
// unprivileged test process CAN control for itself: which directory chain
// its own binary sits under.
const selfCheckHelperEnv = "SUBSTRATE_SELFCHECK_HELPER_TEST"

// TestMain makes this package's tests hermetic against the *real* machine
// they happen to run on, for the whole test binary — not just the tests
// that remember to sandbox themselves. See
// .design/project-log/2026-09-25-substrate-phase1-substrate-serve.md
// ("Privilege drop" and "Test hermeticity") for what motivated each layer
// below.
//
// Layers, all required:
//
//  1. Every SCION_HUB*/token/agent-identity env var, SCION_METADATA_*,
//     GCE_METADATA_HOST/ROOT and SCION_NETWORK_MODE, plus SCION_HOST_UID/GID
//     and SCION_KEEPID_UID, is cleared for the entire process: removes the
//     *input* hub.NewClient()'s own testing.Testing() guard depends on and
//     prevents agent-container metadata settings from leaking into tests,
//     for every test here, not just ones that remember to call
//     testutil.ScrubHubEnv.
//  2. scionUserLookup and lookupUserByID default to "not found" for the
//     whole test binary: no lookup here can resolve a real account, even
//     when a test overrides the var back to a fake one (scoped with
//     t.Cleanup). defaultScionUserLookup/defaultLookupUserByID's own
//     testing.Testing() gate (init.go) is this layer's independent
//     backstop, not a replacement for it.
//  3. The real GOCACHE, GOMODCACHE and GOPATH are resolved and exported
//     before HOME/XDG_CACHE_HOME are redirected (layer 4), so a child `go`
//     process this binary launches keeps using the real caches instead of
//     writing fresh ones under the throwaway sandbox home.
//  4. HOME, the XDG base-directory variables, and SCION_WORKSPACE_PATH are
//     redirected to one per-binary temp directory: every remaining input
//     this package's code uses to derive a real filesystem path when
//     nothing more specific is available.
//  5. startReaper is stubbed to a no-op for the whole test binary: a test
//     driving RunInit must never install the process-wide zombie reaper
//     that steals another test's exec.Command child.
//  6. log.SetLogPath redirects pkg/sciontool/log's own file target to the
//     same per-binary temp directory, before any log call in this binary
//     can lazily Init() itself against the real path.
//  7. GIT_CONFIG_NOSYSTEM=1 keeps every git this binary launches off the
//     machine's system-wide config. GIT_CONFIG_SYSTEM=/dev/null, which some
//     fixtures set, is not enough: Apple's git also reads the gitconfig
//     bundled with Xcode, which sets credential.helper=osxkeychain, and only
//     GIT_CONFIG_NOSYSTEM turns that file off. Layer 4's HOME has no
//     default keychain, so after an authenticated fetch that helper opens a
//     macOS dialog and the test hangs until someone answers.
func TestMain(m *testing.M) {
	if os.Getenv(selfCheckHelperEnv) != "" {
		if err := verifySelfBinaryRootOwned(); err != nil {
			fmt.Printf("FAIL: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("PASS")
		os.Exit(0)
	}

	// Scrub every ambient SCION_* variable from the host/agent container
	// (including SCION_HARNESS, SCION_HARNESS_READY,
	// SCION_HARNESS_DELIVERY_DISABLED, SCION_LAUNCH_ID,
	// SCION_USAGE_HUB_INGEST, SCION_USAGE_SOURCE, SCION_MODEL, telemetry and
	// metadata settings), preserving only explicit test-runner/helper controls.
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || !strings.HasPrefix(key, "SCION_") {
			continue
		}
		if key == "SCION_INTEGRATION_TEST" ||
			key == skipRootfsFixupEnv ||
			strings.HasPrefix(key, "SCION_TEST_") {
			continue
		}
		_ = os.Unsetenv(key)
	}

	// Clear remaining non-SCION_* ambient variables (plus explicit lists as
	// defense in depth).
	envVarsToClear := append(testutil.HubEnvKeys(),
		"SCION_HOST_UID", "SCION_HOST_GID", "SCION_KEEPID_UID",
		"SCION_METADATA_MODE", "SCION_METADATA_PORT", "SCION_METADATA_BIND_ADDRESS",
		"SCION_METADATA_SA_EMAIL", "SCION_METADATA_PROJECT_ID", "SCION_NETWORK_MODE",
		"GCE_METADATA_HOST", "GCE_METADATA_ROOT",
		metadata.InterceptionEnvVar, metadata.InterceptionSourceEnvVar,
		initFirewallEnv,
		// SCION_INITIAL_TASK arms the first-turn watchdog in RunInit, which
		// would capture the real tmux pane 3 minutes in.
		envInitialTask,
		loglevel.EnvLogLevel, loglevel.EnvDebug)
	for _, v := range envVarsToClear {
		_ = os.Unsetenv(v)
	}

	scionUserLookup = func(string) (*user.User, error) {
		return nil, errScionUserLookupDisabledInTests
	}
	lookupUserByID = func(string) (*user.User, error) {
		return nil, errScionUserLookupDisabledInTests
	}
	startReaper = func() {}
	// The real drop would strip CAP_NET_ADMIN from this test binary itself
	// whenever it runs as root with that capability. Tests that check the
	// drop install their own recorder (withRunDropNetAdmin).
	runDropNetAdmin = func() error { return nil }

	// Captured before HOME is redirected below — see realHomeDir's own doc
	// comment for why some fixtures need the real one instead.
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		realHomeDir = home
	}

	resolveRealGoCaches()

	tmpHome, err := os.MkdirTemp("", "sciontool-test-home-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to create sandbox home: %v\n", err)
		os.Exit(1)
	}
	sandboxHomeDir = tmpHome
	conduitHostKeyDir = filepath.Join(tmpHome, "conduit-hostkey")
	playwrightFfmpegSeedDir = filepath.Join(tmpHome, "scion-playwright-ffmpeg")
	execContainerMOTDPath = filepath.Join(tmpHome, "etc", "motd")
	execContainerProfileScriptPath = filepath.Join(tmpHome, "etc", "profile.d", "scion-exec-container.sh")
	terminationLogPath = filepath.Join(tmpHome, "termination-log")
	_ = os.Setenv("HOME", tmpHome)
	_ = os.Setenv("XDG_CONFIG_HOME", filepath.Join(tmpHome, ".config"))
	if err := disableGoTelemetry(filepath.Join(tmpHome, ".config")); err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to disable go telemetry in the sandbox home: %v\n", err)
	}
	_ = os.Setenv("XDG_DATA_HOME", filepath.Join(tmpHome, ".local", "share"))
	_ = os.Setenv("XDG_CACHE_HOME", filepath.Join(tmpHome, ".cache"))
	_ = os.Setenv("XDG_STATE_HOME", filepath.Join(tmpHome, ".local", "state"))
	_ = os.Setenv("SCION_WORKSPACE_PATH", filepath.Join(tmpHome, "workspace"))
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	log.SetLogPath(filepath.Join(tmpHome, "agent.log"))
	// Keep RunInit and hook tests off the container's real harness
	// readiness files under /tmp.
	initRunFilePath = filepath.Join(tmpHome, "scion-init-run")
	harnessReadyFilePath = filepath.Join(tmpHome, "scion-harness-ready")
	turnEventsFilePath = filepath.Join(tmpHome, "scion-turn-events")
	pendingHarnessErrorFilePath = filepath.Join(tmpHome, "scion-last-harness-error.json")
	// Likewise the harness exit-code and pane-tail files RunInit removes
	// before launch and reads at exit.
	harnessExitCodePath = filepath.Join(tmpHome, "scion-harness-exit-code")
	harnessTailPath = filepath.Join(tmpHome, "scion-harness-tail")

	// hub.ReadTokenFile resolves its own home directory independently of
	// $HOME: resolveTokenHome (pkg/sciontool/hub) prefers a real
	// user.Lookup("scion") result over $HOME, so on a machine where
	// "scion" is a real account, redirecting $HOME above does not stop it
	// from reading — or, if a test ever called WriteTokenFile, writing —
	// the real ~/.scion/scion-token. SetTokenHome overrides that resolver
	// directly.
	restoreTokenHome := hub.SetTokenHome(tmpHome)
	// Redirect Supervisor.Run's home-directory chown target away from the
	// container's real /home/<username> so a test running as root with a
	// non-zero target UID never recursively chowns /home/scion.
	restoreSupervisorHomeBase := supervisor.SetHomeBaseDirForTest(filepath.Join(tmpHome, "home"))

	privateTmpBase, err := os.MkdirTemp("", "sciontool-test-private-tmp-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to create private-tmp-dir sandbox: %v\n", err)
		os.Exit(1)
	}
	// A test that spins up a real substrate.Server (e.g. via
	// newSubstrateServeServer) exercises pkg/sciontool/substrate's own
	// ensurePrivateTmpDir, which reads that package's unexported
	// privateRootTmpDir var. Point it at this throwaway directory via the
	// exported test seam instead of the real, root-owned "/run/scion/tmp".
	restorePrivateRootTmpDir := substrate.SetPrivateRootTmpDirForTest(filepath.Join(privateTmpBase, "run", "scion", "tmp"))
	// Keep shell-isolation RunInit tests that run as root off the real
	// /run/sciontool/auth runtime token store.
	runtimeTokenPathForInit = filepath.Join(privateTmpBase, "run", "sciontool", "auth", hub.TokenFile)
	restoreRuntimeTokenStore := hub.SetRuntimeTokenStoreForTest(filepath.Join(privateTmpBase, "run"))

	postTestMainScionEnv = make(map[string]string)
	for _, entry := range os.Environ() {
		if key, val, ok := strings.Cut(entry, "="); ok && strings.HasPrefix(key, "SCION_") {
			postTestMainScionEnv[key] = val
		}
	}

	code := m.Run()
	restoreRuntimeTokenStore()
	restoreTokenHome()
	restoreSupervisorHomeBase()
	restorePrivateRootTmpDir()
	if err := removeSandboxHome(privateTmpBase); err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to remove private-tmp-dir sandbox %s: %v\n", privateTmpBase, err)
	}
	if err := removeSandboxHome(tmpHome); err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: failed to remove sandbox home %s: %v\n", tmpHome, err)
	}
	os.Exit(code)
}

// TestGoCachesEscapeSandboxHOME proves resolveRealGoCaches works: a child
// `go` process launched under this test binary's own sandboxed
// HOME/XDG_CACHE_HOME still reports the real machine's GOCACHE and
// GOMODCACHE, not paths under the throwaway sandbox home TestMain created
// and will remove. It also checks the sandbox home directly, so a cache
// that got written there by some other path (not just this test's own `go
// env` call) is still caught.
func TestGoCachesEscapeSandboxHOME(t *testing.T) {
	if sandboxHomeDir == "" {
		t.Fatal("sandboxHomeDir was not set by TestMain")
	}

	// HOME and XDG_CONFIG_HOME stay exactly what TestMain set them to:
	// GOMODCACHE/GOPATH default to paths under $HOME, and TestMain's
	// disableGoTelemetry seed under $XDG_CONFIG_HOME is what keeps this
	// child's own telemetry out of the sandbox home (checked below).
	cmd := exec.Command("go", "env", "GOCACHE", "GOMODCACHE")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go env GOCACHE GOMODCACHE: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("go env GOCACHE GOMODCACHE: got %d line(s), want 2: %q", len(lines), out)
	}
	for name, path := range map[string]string{"GOCACHE": lines[0], "GOMODCACHE": lines[1]} {
		if path == "" {
			t.Errorf("child go process reports an empty %s", name)
			continue
		}
		if strings.HasPrefix(path, sandboxHomeDir) {
			t.Errorf("child go process's %s = %q is inside the sandbox home %q; the real cache was not exported to it", name, path, sandboxHomeDir)
		}
	}

	for _, rel := range []string{filepath.Join(".cache", "go-build"), filepath.Join("go", "pkg", "mod"), filepath.Join(".config", "go", "telemetry", "local")} {
		if _, err := os.Stat(filepath.Join(sandboxHomeDir, rel)); err == nil {
			t.Errorf("sandbox home contains %s after a child go invocation; the child go process wrote there instead of outside the sandbox", rel)
		}
	}
}

// TestRemoveSandboxHome_RemovesReadOnlyModuleCacheShapedTree pins
// removeSandboxHome's contract: a tree shaped like a Go module cache
// (read-only directories holding read-only files, which a plain
// os.RemoveAll cannot unlink) is removed completely.
func TestRemoveSandboxHome_RemovesReadOnlyModuleCacheShapedTree(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sandbox")
	modDir := filepath.Join(root, "go", "pkg", "mod", "example.com", "m@v1.0.0")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte("module example.com/m\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{modDir, filepath.Dir(modDir)} {
		if err := os.Chmod(d, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	// If removeSandboxHome fails, restore write access so t.TempDir's own
	// cleanup can still remove the tree.
	t.Cleanup(func() {
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err == nil {
				_ = os.Chmod(p, info.Mode()|0o200)
			}
			return nil
		})
	})

	if err := removeSandboxHome(root); err != nil {
		t.Errorf("removeSandboxHome(%s) = %v, want nil", root, err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Errorf("removeSandboxHome left %s behind (Lstat err = %v); read-only module-cache files must not survive cleanup", root, err)
	}
}

// TestRemoveSandboxHome_ReportsErrorWhenRemovalFails pins the other half of
// removeSandboxHome's contract: when the chmod pass cannot make a directory
// removable — here, a directory with no read or execute bit, which the
// mode|0o200 chmod pass only ever adds a write bit to, never read or
// execute — the underlying os.RemoveAll failure is returned rather than
// swallowed.
func TestRemoveSandboxHome_ReportsErrorWhenRemovalFails(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root bypasses the permission check this test depends on")
	}
	root := filepath.Join(t.TempDir(), "sandbox")
	blocked := filepath.Join(root, "blocked")
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No read or execute bit: removeSandboxHome's chmod pass only ORs in
	// 0o200 (owner-write), so it cannot restore the read+execute access
	// os.RemoveAll needs to list and remove blocked's own contents.
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(blocked, 0o755)
	})

	err := removeSandboxHome(root)
	if err == nil {
		t.Fatal("removeSandboxHome(root) = nil, want a non-nil error because blocked could not be emptied")
	}
	if _, statErr := os.Lstat(blocked); statErr != nil {
		t.Errorf("Lstat(%s) = %v after a failed removeSandboxHome; want the blocked directory to still exist, matching the reported error", blocked, statErr)
	}
}

// TestRemoveSandboxHome_DoesNotTouchSymlinkTargetsOutsideTree pins the
// symlink-safety property removeSandboxHome depends on filepath.Walk and
// os.RemoveAll for: a symlink inside dir that points at a file outside it
// is itself removed, but the file it points at is never chmod'd, its
// content never touched, and it still exists afterward. filepath.Walk's own
// Lstat-based info always reports 0o777 for a symlink regardless of its
// target, so the write-bit guard never fires for one; a change that re-stats
// the path instead (following the link) would defeat that.
func TestRemoveSandboxHome_DoesNotTouchSymlinkTargetsOutsideTree(t *testing.T) {
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "keep-me")
	if err := os.WriteFile(outsideFile, []byte("do not touch"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outsideFile, 0o600) })
	wantMode := os.FileMode(0o400)
	if fi, err := os.Stat(outsideFile); err != nil {
		t.Fatal(err)
	} else {
		wantMode = fi.Mode()
	}

	root := filepath.Join(t.TempDir(), "sandbox")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(root, "escape")
	if err := os.Symlink(outsideFile, escape); err != nil {
		t.Fatal(err)
	}

	if err := removeSandboxHome(root); err != nil {
		t.Fatalf("removeSandboxHome(%s) = %v, want nil", root, err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Errorf("removeSandboxHome left %s behind (Lstat err = %v)", root, err)
	}

	fi, err := os.Stat(outsideFile)
	if err != nil {
		t.Fatalf("the symlink target %s was removed or is unreachable: %v", outsideFile, err)
	}
	if fi.Mode() != wantMode {
		t.Errorf("the symlink target %s has mode %v, want unchanged %v; removeSandboxHome must not chmod through a symlink", outsideFile, fi.Mode(), wantMode)
	}
	raw, err := os.ReadFile(outsideFile)
	if err != nil {
		t.Fatalf("reading the symlink target %s: %v", outsideFile, err)
	}
	if string(raw) != "do not touch" {
		t.Errorf("the symlink target %s content changed to %q", outsideFile, raw)
	}
}

// TestHermetic_AmbientScionEnvCleared pins that TestMain scrubs ambient
// SCION_* variables (such as harness-predicate, launch-ID, and usage-ingest
// variables set by agent containers) while pointing SCION_WORKSPACE_PATH at
// the per-binary sandbox home.
func TestHermetic_AmbientScionEnvCleared(t *testing.T) {
	if postTestMainScionEnv == nil {
		t.Fatal("postTestMainScionEnv was not captured by TestMain")
	}
	for key, val := range postTestMainScionEnv {
		if key == "SCION_WORKSPACE_PATH" {
			want := filepath.Join(sandboxHomeDir, "workspace")
			if val != want {
				t.Errorf("SCION_WORKSPACE_PATH = %q, want %q", val, want)
			}
			continue
		}
		if key == "SCION_INTEGRATION_TEST" ||
			key == skipRootfsFixupEnv ||
			strings.HasPrefix(key, "SCION_TEST_") {
			continue
		}
		t.Errorf("ambient %s is set after TestMain scrub; TestMain must clear it", key)
	}
	for _, key := range []string{
		"SCION_HARNESS",
		"SCION_HARNESS_READY",
		"SCION_HARNESS_DELIVERY_DISABLED",
		"SCION_LAUNCH_ID",
		"SCION_USAGE_HUB_INGEST",
		"SCION_USAGE_SOURCE",
		"SCION_MODEL",
	} {
		if _, set := postTestMainScionEnv[key]; set {
			t.Errorf("%s is set after TestMain scrub; TestMain must clear it", key)
		}
	}
}
