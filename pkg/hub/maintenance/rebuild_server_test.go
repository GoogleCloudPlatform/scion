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

//go:build linux

package maintenance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/unitdrift"
	"github.com/GoogleCloudPlatform/scion/pkg/preflight"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const testGitRelease = "git-0123456789ab"

// rebuildFixture is a fake checkout plus git, make and go stubs on PATH.
// The go stub writes, at its -o path, a binary that reports the commit
// passed in -ldflags (or reportCommit when set), so VerifyGitBuild sees
// what the real build would stamp.
type rebuildFixture struct {
	repo  string
	calls string
}

func newRebuildFixture(t *testing.T, reportCommit string) *rebuildFixture {
	t.Helper()
	f := &rebuildFixture{
		repo:  t.TempDir(),
		calls: filepath.Join(t.TempDir(), "calls.log"),
	}
	stubs := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("git", fmt.Sprintf(`echo "git $*" >> '%s'
case "$1 $2" in
  "rev-parse HEAD") echo %s ;;
  "rev-parse --abbrev-ref") echo main ;;
  "check-ref-format --branch") echo "$3" ;;
  "version ") echo "git version 2.43.0" ;;
esac
`, f.calls, testCommit))
	write("make", fmt.Sprintf("echo \"make $*\" >> '%s'\n", f.calls))
	write("go", fmt.Sprintf(`echo "go $*" >> '%s'
out=""; ld=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -ldflags) ld="$2"; shift 2 ;;
    *) shift ;;
  esac
done
commit=$(printf '%%s\n' "$ld" | sed -n 's/.*pkg\/version\.Commit=\([0-9a-f]*\).*/\1/p')
report='%s'
[ -n "$report" ] && commit="$report"
{
  echo '#!/bin/sh'
  echo 'if [ "$1" = "server" ] && [ "$2" = "preflight" ]; then'
  echo '  if [ "$3" = "--help" ]; then echo "Usage: scion server preflight --colocated-broker-id"; exit 0; fi'
  echo '  echo "{\"version\":1,\"checks\":[\"settings.profiles\"],\"findings\":[],\"blocking\":0,\"warnings\":0}"'
  echo '  exit 0'
  echo 'fi'
  echo "echo '{\"version\":\"\",\"commit\":\"$commit\"}'"
} > "$out"
chmod 755 "$out"
`, f.calls, reportCommit))
	t.Setenv("PATH", stubs+":"+os.Getenv("PATH"))
	return f
}

func (f *rebuildFixture) callLog(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(f.calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(data)
}

func testReadyColocatedBroker(context.Context) (string, bool, error) {
	return "broker-test", true, nil
}

func (f *rebuildFixture) executor(inst Installer) *RebuildServerExecutor {
	return NewRebuildServerExecutor(RebuildServerOptions{
		RepoPath:       f.repo,
		Installer:      inst,
		CurrentRelease: "nightly-20261022",
		UnitLocator: func(context.Context, string) (unitdrift.UnitInfo, error) {
			return unitdrift.UnitInfo{}, errors.New("no systemd in tests")
		},
		UnitRevision:      func(context.Context, string) (string, error) { return "abc1234", nil },
		ColocatedBrokerID: testReadyColocatedBroker,
		DatabaseDSN:       ":memory:",
		DatabaseDriver:    "sqlite",
	})
}

// symlinkInstallerForRebuild returns a symlink installer over a layout
// whose current release is tags[0] and a counter of restart signals.
func symlinkInstallerForRebuild(t *testing.T, tags ...string) (*symlinkInstaller, string, *int) {
	t.Helper()
	root := installLayout(t, tags...)
	signals := 0
	opts := symlinkOpts(root)
	opts.UID = os.Getuid
	opts.Signal = func() error { signals++; return nil }
	return newSymlinkInstaller(opts), root, &signals
}

func TestRebuildServer_SymlinkInstallsGitRelease(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst, root, signals := symlinkInstallerForRebuild(t, "nightly-20261022")

	var got *PendingRestart
	var log bytes.Buffer
	err := f.executor(inst).RunWithBeforeRestart(context.Background(), &log, nil,
		func(_ context.Context, p PendingRestart) error {
			got = &p
			if *signals != 0 {
				t.Error("restart requested before the hook ran")
			}
			return nil
		})
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, log.String())
	}

	if target := readLink(t, root, currentLinkName); target != filepath.Join(releasesDirName, testGitRelease) {
		t.Fatalf("current -> %q, want releases/%s", target, testGitRelease)
	}
	if target := readLink(t, root, prevLinkName); target != filepath.Join(releasesDirName, "nightly-20261022") {
		t.Fatalf("previous -> %q, want the old release", target)
	}
	out, err := exec.Command(filepath.Join(root, releasesDirName, testGitRelease, binaryName), "version", "--format", "json").Output()
	if err != nil || !strings.Contains(string(out), testCommit) {
		t.Fatalf("installed binary reports %q (%v), want commit %s", out, err, testCommit)
	}
	if *signals != 1 {
		t.Fatalf("restart signals = %d, want 1", *signals)
	}

	want := PendingRestart{From: "nightly-20261022", To: testGitRelease, Strategy: StrategySymlink, Mode: UpdateModeGit, Commit: testCommit}
	if got == nil || *got != want {
		t.Fatalf("hook got %+v, want %+v", got, want)
	}

	calls := f.callLog(t)
	if !strings.Contains(calls, "-ldflags -X github.com/GoogleCloudPlatform/scion/pkg/version.Commit="+testCommit+" -X github.com/GoogleCloudPlatform/scion/pkg/version.BuildTime=") {
		t.Fatalf("go build without the commit/build-time ldflags:\n%s", calls)
	}
	if strings.Contains(calls, "-o "+filepath.Join(f.repo, SudoStagingName)) {
		t.Fatalf("symlink rebuild must not build into the starter-hub staging path:\n%s", calls)
	}
	if strings.Contains(log.String(), "Systemd unit check") {
		t.Fatalf("the starter-hub unit check must not run on the symlink layout:\n%s", log.String())
	}
}

func TestRebuildServer_SymlinkRetention(t *testing.T) {
	f := newRebuildFixture(t, "")
	tags := []string{"nightly-20261022", "nightly-20261016", "nightly-20261017", "nightly-20261018",
		"nightly-20261019", "nightly-20261020", "nightly-20261021"}
	inst, root, _ := symlinkInstallerForRebuild(t, tags...)
	// Oldest first by mtime, current newest.
	base := time.Now().Add(-time.Hour)
	for i, tag := range tags[1:] {
		at := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(filepath.Join(root, releasesDirName, tag), at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.executor(inst).Run(context.Background(), &bytes.Buffer{}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(root, releasesDirName))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != RetainedReleases {
		t.Fatalf("releases after rebuild = %v, want %d retained", names, RetainedReleases)
	}
	for _, keep := range []string{testGitRelease, "nightly-20261022"} {
		if _, err := os.Stat(filepath.Join(root, releasesDirName, keep)); err != nil {
			t.Fatalf("%s pruned: %v (left %v)", keep, err, names)
		}
	}
	if _, err := os.Stat(filepath.Join(root, releasesDirName, "nightly-20261016")); !os.IsNotExist(err) {
		t.Fatalf("oldest release kept: %v (left %v)", err, names)
	}
}

func TestRebuildServer_AlreadyActiveBuildIsNotRebuilt(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst, _, signals := symlinkInstallerForRebuild(t, testGitRelease)
	err := f.executor(inst).Run(context.Background(), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "already the active build") {
		t.Fatalf("Run = %v, want already the active build", err)
	}
	if calls := f.callLog(t); strings.Contains(calls, "go build") || strings.Contains(calls, "make web") {
		t.Fatalf("built although the commit is active:\n%s", calls)
	}
	if *signals != 0 {
		t.Fatal("restart requested")
	}
}

func TestRebuildServer_HookFailureRollsBackSymlink(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst, root, signals := symlinkInstallerForRebuild(t, "nightly-20261022")
	var log bytes.Buffer
	err := f.executor(inst).RunWithBeforeRestart(context.Background(), &log, nil,
		func(context.Context, PendingRestart) error { return errors.New("store down") })
	if err == nil || !strings.Contains(err.Error(), "was rolled back") {
		t.Fatalf("Run = %v, want a rolled-back failure", err)
	}
	if target := readLink(t, root, currentLinkName); target != filepath.Join(releasesDirName, "nightly-20261022") {
		t.Fatalf("current -> %q after the rollback, want the old release", target)
	}
	if *signals != 0 {
		t.Fatal("restart requested after the hook failed")
	}
}

func TestRebuildServer_PreflightFailureBuildsNothing(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst := NewUnsupportedInstaller("no layout", MigrateLayoutHint)
	err := f.executor(inst).Run(context.Background(), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "installer preflight failed") {
		t.Fatalf("Run = %v, want a preflight failure", err)
	}
	if calls := f.callLog(t); calls != "" {
		t.Fatalf("commands ran before the preflight failed:\n%s", calls)
	}
}

func TestRebuildServer_UnverifiedBuildIsNotInstalled(t *testing.T) {
	// The build reports another commit: the ldflags did not take effect.
	f := newRebuildFixture(t, "ffffffffffffffffffffffffffffffffffffffff")
	inst, root, signals := symlinkInstallerForRebuild(t, "nightly-20261022")
	err := f.executor(inst).Run(context.Background(), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "commit mismatch") {
		t.Fatalf("Run = %v, want a commit mismatch", err)
	}
	if _, err := os.Stat(filepath.Join(root, releasesDirName, testGitRelease)); !os.IsNotExist(err) {
		t.Fatalf("unverified build staged: %v", err)
	}
	if *signals != 0 {
		t.Fatal("restart requested")
	}
}

func TestRebuildServer_SudoInstallStarterHub(t *testing.T) {
	f := newRebuildFixture(t, "")
	r := &fakeRunner{allowed: map[string]bool{}}
	for _, a := range []string{ruleInstall, ruleNoBlock} {
		r.allowed[strings.ReplaceAll(a, "$REPO", f.repo)] = true
	}
	inst := newSudoInstaller(DetectOptions{
		RepoPath: f.repo,
		Runner:   r,
	}.withDefaults())

	var got *PendingRestart
	var log bytes.Buffer
	err := f.executor(inst).RunWithBeforeRestart(context.Background(), &log, nil,
		func(_ context.Context, p PendingRestart) error { got = &p; return nil })
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, log.String())
	}
	staged := filepath.Join(f.repo, SudoStagingName)
	out, err := exec.Command(staged, "version", "--format", "json").Output()
	if err != nil || !strings.Contains(string(out), testCommit) {
		t.Fatalf("staged %s reports %q (%v)", staged, out, err)
	}
	// Exactly the starter hub's sudoers commands, preflighted with -l.
	wantRuns := []string{
		"sudo -n -l install -m 755 " + staged + " /usr/local/bin/scion",
		"sudo -n -l systemctl restart --no-block scion-hub",
		"sudo -n install -m 755 " + staged + " /usr/local/bin/scion",
		"sudo -n systemctl restart --no-block scion-hub",
	}
	if strings.Join(r.runs, "\n") != strings.Join(wantRuns, "\n") {
		t.Fatalf("sudo commands =\n%s\nwant\n%s", strings.Join(r.runs, "\n"), strings.Join(wantRuns, "\n"))
	}
	if got == nil || got.To != testGitRelease || got.Mode != UpdateModeGit || got.Strategy != StrategySudoInstall {
		t.Fatalf("hook got %+v", got)
	}
	// The starter-hub unit check still runs, and its report closes the
	// log written before the restart.
	if !strings.Contains(log.String(), "\n==> Systemd unit check\nSystemd unit check skipped: ") {
		t.Fatalf("unit check report missing:\n%s", log.String())
	}
}

func TestRebuildServer_SudoInstallNoBlockSignalAndFailure(t *testing.T) {
	t.Run("SIGTERM during --no-block restart is restart requested, not failed", func(t *testing.T) {
		f := newRebuildFixture(t, "")
		r := &fakeRunner{allowed: map[string]bool{}}
		for _, a := range []string{ruleInstall, ruleNoBlock, rulePlain} {
			r.allowed[strings.ReplaceAll(a, "$REPO", f.repo)] = true
		}
		inst := newSudoInstaller(DetectOptions{
			RepoPath: f.repo,
			Runner:   shellRunRunner{fakeRunner: r, script: "kill -TERM $$"},
		}.withDefaults())

		var got *PendingRestart
		var log bytes.Buffer
		err := f.executor(inst).RunWithBeforeRestart(context.Background(), &log, nil,
			func(_ context.Context, p PendingRestart) error { got = &p; return nil })
		if err != nil {
			t.Fatalf("RunWithBeforeRestart = %v, want nil when restart child receives SIGTERM\n%s", err, log.String())
		}
		if got == nil || got.To != testGitRelease || got.Mode != UpdateModeGit || got.Strategy != StrategySudoInstall {
			t.Fatalf("hook got %+v", got)
		}
		if strings.Contains(log.String(), "cannot be rolled back") {
			t.Fatalf("log unexpectedly mentions rollback inability:\n%s", log.String())
		}
	})

	t.Run("non-zero exit during --no-block restart still fails with no-rollback detail", func(t *testing.T) {
		f := newRebuildFixture(t, "")
		r := &fakeRunner{allowed: map[string]bool{}}
		for _, a := range []string{ruleInstall, ruleNoBlock, rulePlain} {
			r.allowed[strings.ReplaceAll(a, "$REPO", f.repo)] = true
		}
		inst := newSudoInstaller(DetectOptions{
			RepoPath: f.repo,
			Runner:   shellRunRunner{fakeRunner: r, script: "echo 'Failed to restart unit' >&2; exit 1"},
		}.withDefaults())

		hooked := false
		var log bytes.Buffer
		err := f.executor(inst).RunWithBeforeRestart(context.Background(), &log, nil,
			func(context.Context, PendingRestart) error { hooked = true; return nil })
		if err == nil || !strings.Contains(err.Error(), "restarting the hub failed") ||
			!strings.Contains(err.Error(), "cannot be rolled back by the sudo-install installer") {
			t.Fatalf("RunWithBeforeRestart = %v, want restart failure with sudo-install no-rollback note", err)
		}
		if !hooked {
			t.Fatal("before-restart hook did not run")
		}
	})
}

func TestSudoInstaller_PreflightSudoAbsent(t *testing.T) {
	opts, _ := sudoOpts(t, ruleInstall, ruleNoBlock)
	opts.Runner = missingSudoRunner{}
	err := newSudoInstaller(opts).Preflight(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no sudoers rule allows `install -m 755") {
		t.Fatalf("Preflight = %v, want the install rule reported missing", err)
	}
	inst := Detect(context.Background(), opts)
	if inst.Name() != StrategyUnsupported {
		t.Fatalf("Detect without sudo = %s, want unsupported", inst.Name())
	}
}

// missingSudoRunner fails every command as if sudo were not installed.
type missingSudoRunner struct{}

func (missingSudoRunner) Run(context.Context, string, ...string) ([]byte, error) {
	return nil, exec.ErrNotFound
}

func (missingSudoRunner) Start(string, ...string) (<-chan error, error) {
	return nil, exec.ErrNotFound
}

func TestRebuildServer_RestartFailureRollsBackSymlink(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst, root, _ := symlinkInstallerForRebuild(t, "nightly-20261022")
	inst.signal = func() error { return errors.New("cannot signal") }
	hooked := false
	err := f.executor(inst).RunWithBeforeRestart(context.Background(), &bytes.Buffer{}, nil,
		func(context.Context, PendingRestart) error { hooked = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "restarting the hub failed") || !strings.Contains(err.Error(), "was rolled back") {
		t.Fatalf("Run = %v, want a rolled-back restart failure", err)
	}
	if !hooked {
		t.Fatal("the hook must run before the restart")
	}
	if target := readLink(t, root, currentLinkName); target != filepath.Join(releasesDirName, "nightly-20261022") {
		t.Fatalf("current -> %q after the rollback, want the old release", target)
	}
}

func TestRebuildServer_BuildFailureInstallsNothing(t *testing.T) {
	f := newRebuildFixture(t, "")
	// A failing go build: the stub is replaced by one that exits 1.
	goStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "go")
	if err := os.WriteFile(goStub, []byte("#!/bin/sh\necho 'compile error' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	inst, root, signals := symlinkInstallerForRebuild(t, "nightly-20261022")
	err := f.executor(inst).Run(context.Background(), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "Building server binary failed: compile error") {
		t.Fatalf("Run = %v, want the build failure", err)
	}
	if _, err := os.Stat(filepath.Join(root, releasesDirName, testGitRelease)); !os.IsNotExist(err) {
		t.Fatalf("a failed build was staged: %v", err)
	}
	if target := readLink(t, root, currentLinkName); target != filepath.Join(releasesDirName, "nightly-20261022") {
		t.Fatalf("current -> %q, want unchanged", target)
	}
	if *signals != 0 {
		t.Fatal("restart requested")
	}
}

// datedReleases answers ReleaseByTag with a fixed publish date and counts
// lookups.
type datedReleases struct {
	at      time.Time
	lookups []string
}

func (d *datedReleases) ReleaseByTag(_ context.Context, tag string) (*Release, error) {
	d.lookups = append(d.lookups, tag)
	return &Release{Tag: tag, PublishedAt: d.at}, nil
}

// The boot-failure guard's previous_safe needs a dated preview/stable
// "from"; a Git or nightly "from" is never looked up.
func TestRebuildServer_FromPublishedAtForTheGuard(t *testing.T) {
	published := time.Date(2026, 10, 22, 18, 0, 0, 0, time.UTC)
	cases := []struct {
		current     string
		wantDate    time.Time
		wantLookups int
	}{
		{"v0.3.0-preview.4", published, 1},
		{"v1.0.0", published, 1},
		{"nightly-20261022", time.Time{}, 0},
		{"git-89abcdef0123", time.Time{}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.current, func(t *testing.T) {
			f := newRebuildFixture(t, "")
			src := &datedReleases{at: published}
			e := NewRebuildServerExecutor(RebuildServerOptions{
				RepoPath:          f.repo,
				Installer:         &fakeInstaller{},
				CurrentRelease:    tc.current,
				Releases:          src,
				ColocatedBrokerID: testReadyColocatedBroker,
			})
			var got PendingRestart
			if err := e.RunWithBeforeRestart(context.Background(), &bytes.Buffer{}, nil,
				func(_ context.Context, p PendingRestart) error { got = p; return nil }); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if !got.FromPublishedAt.Equal(tc.wantDate) || len(src.lookups) != tc.wantLookups {
				t.Fatalf("FromPublishedAt = %v (lookups %v), want %v (%d lookups)", got.FromPublishedAt, src.lookups, tc.wantDate, tc.wantLookups)
			}
			// What the boot-failure guard gets from that "from".
			safe := PreviousSafe(tc.current, got.FromPublishedAt, "nightly-20261009")
			if wantSafe := tc.current != "git-89abcdef0123"; safe != wantSafe {
				t.Fatalf("previous_safe for from %s = %v, want %v", tc.current, safe, wantSafe)
			}
		})
	}
}

// unitDriftStore records hub setting deletions.
type unitDriftStore struct {
	store.Store
	deleted []string
}

func (u *unitDriftStore) DeleteHubSetting(_ context.Context, section string) error {
	u.deleted = append(u.deleted, section)
	return nil
}

// On the symlink layout the starter-hub unit check does not run, and a
// drift record left from before is removed, so its banner cannot go stale.
func TestRebuildServer_SymlinkClearsUnitDriftRecord(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst, _, _ := symlinkInstallerForRebuild(t, "nightly-20261022")
	st := &unitDriftStore{}
	e := NewRebuildServerExecutor(RebuildServerOptions{
		RepoPath:          f.repo,
		Installer:         inst,
		CurrentRelease:    "nightly-20261022",
		Store:             st,
		ColocatedBrokerID: testReadyColocatedBroker,
	})
	var log bytes.Buffer
	if err := e.Run(context.Background(), &log, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(st.deleted) != 1 || st.deleted[0] != HubSettingSectionUnitDrift {
		t.Fatalf("deleted = %v, want [%s]", st.deleted, HubSettingSectionUnitDrift)
	}
	if strings.Contains(log.String(), "Checking systemd unit against template") {
		t.Fatalf("the unit check must not run on the symlink layout:\n%s", log.String())
	}
}

// Design D4: a rebuild takes the same pre-update database snapshot as
// update-binary, after the build is verified and before anything is
// installed, and records its path for the pending update.
func TestRebuildServer_SnapshotBeforeActivation(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst := &fakeInstaller{}
	snaps := &fakeDBSnapshotter{calls: &inst.calls}
	e := NewRebuildServerExecutor(RebuildServerOptions{
		RepoPath:          f.repo,
		Installer:         inst,
		CurrentRelease:    "git-89abcdef0123",
		Snapshotter:       snaps,
		ColocatedBrokerID: testReadyColocatedBroker,
	})
	var got PendingRestart
	var log bytes.Buffer
	err := e.RunWithBeforeRestart(context.Background(), &log, nil, func(_ context.Context, p PendingRestart) error {
		inst.calls = append(inst.calls, "hook")
		got = p
		return nil
	})
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, log.String())
	}
	want := []string{"preflight", "snapshot", "stage:" + testGitRelease, "activate:staged-" + testGitRelease, "hook", "restart"}
	if strings.Join(inst.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls = %v, want %v", inst.calls, want)
	}
	wantPath := fakeSnapshotDir + "/hub-git-89abcdef0123-20261029T070000Z.db"
	if got.Snapshot != wantPath {
		t.Fatalf("pending snapshot = %q, want %q", got.Snapshot, wantPath)
	}
	if len(snaps.froms) != 1 || snaps.froms[0] != "git-89abcdef0123" {
		t.Fatalf("snapshot from = %v", snaps.froms)
	}
	if !strings.Contains(log.String(), "\n==> Database snapshot\n") {
		t.Fatalf("missing the snapshot step in the log:\n%s", log.String())
	}
	// The snapshot comes after the build was verified.
	if strings.Index(log.String(), "Build verified") > strings.Index(log.String(), "==> Database snapshot") {
		t.Fatalf("snapshot before the build was verified:\n%s", log.String())
	}
}

func TestRebuildServer_SnapshotFailureInstallsNothing(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst := &fakeInstaller{}
	e := NewRebuildServerExecutor(RebuildServerOptions{
		RepoPath:          f.repo,
		Installer:         inst,
		Snapshotter:       &fakeDBSnapshotter{calls: &inst.calls, err: errors.New("disk full")},
		ColocatedBrokerID: testReadyColocatedBroker,
	})
	hooked := false
	err := e.RunWithBeforeRestart(context.Background(), &bytes.Buffer{}, nil,
		func(context.Context, PendingRestart) error { hooked = true; return nil })
	if err == nil || !strings.Contains(err.Error(), "database snapshot failed, nothing was installed: disk full") {
		t.Fatalf("Run = %v, want the snapshot failure", err)
	}
	if strings.Join(inst.calls, ",") != "preflight,snapshot" || hooked {
		t.Fatalf("calls = %v (hooked %v), want nothing installed after the snapshot", inst.calls, hooked)
	}
}

// Without snapshot support (PostgreSQL) a rebuild goes ahead without one,
// as an upgrade through update-binary does.
func TestRebuildServer_UnsupportedSnapshotStillRebuilds(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst := &fakeInstaller{}
	e := NewRebuildServerExecutor(RebuildServerOptions{
		RepoPath:          f.repo,
		Installer:         inst,
		Snapshotter:       &fakeDBSnapshotter{calls: &inst.calls, unsupported: "PostgreSQL databases are not snapshotted"},
		ColocatedBrokerID: testReadyColocatedBroker,
	})
	var got PendingRestart
	var log bytes.Buffer
	if err := e.RunWithBeforeRestart(context.Background(), &log, nil,
		func(_ context.Context, p PendingRestart) error { got = p; return nil }); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got.Snapshot != "" || strings.Contains(strings.Join(inst.calls, ","), "snapshot") {
		t.Fatalf("snapshot %q, calls %v: want none taken", got.Snapshot, inst.calls)
	}
	if !strings.Contains(log.String(), "No database snapshot taken: PostgreSQL databases are not snapshotted. The rebuild goes ahead without one.\n") ||
		strings.Contains(log.String(), "downgrades") {
		t.Fatalf("missing the rebuild's no-snapshot line:\n%s", log.String())
	}
}

// The required-settings check (upstream #4420) warns only: it is written
// after the installer preflight and before the first checkout step, and
// the rebuild goes on to install.
func TestRebuildServer_SettingsCheckWarnsOnly(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst := &fakeInstaller{}
	calls := 0
	e := NewRebuildServerExecutor(RebuildServerOptions{
		RepoPath:          f.repo,
		RepoBranch:        "main",
		Installer:         inst,
		ColocatedBrokerID: testReadyColocatedBroker,
		SettingsCheck: func() []preflight.Finding {
			calls++
			return unsetTrustedProxiesFinding()
		},
	})
	var log bytes.Buffer
	if err := e.Run(context.Background(), &log, nil); err != nil {
		t.Fatalf("Run: %v\n%s", err, log.String())
	}
	out := log.String()
	if calls != 1 {
		t.Errorf("settings check ran %d times, want 1", calls)
	}
	section := strings.Index(out, "==> Settings check")
	first := strings.Index(out, "==> Fetching latest code")
	pre := strings.Index(out, "Preflight passed.")
	if section < 0 || first < 0 || pre < 0 || section > first || pre > section {
		t.Fatalf("the settings check is not between the preflight and the first step:\n%s", out)
	}
	if !strings.Contains(out, "WARNING ["+preflight.TransportProxyCheckName+".trusted_proxies_not_set]") {
		t.Errorf("log lacks the warning:\n%s", out)
	}
	if !strings.Contains(out, "==> Installing "+testGitRelease) || !strings.Contains(strings.Join(inst.calls, ","), "restart") {
		t.Errorf("the rebuild did not go on to install and restart (calls %v):\n%s", inst.calls, out)
	}

	// Without a settings check there is no section.
	var plain bytes.Buffer
	e2 := NewRebuildServerExecutor(RebuildServerOptions{RepoPath: f.repo, RepoBranch: "main", Installer: &fakeInstaller{}, ColocatedBrokerID: testReadyColocatedBroker})
	if err := e2.Run(context.Background(), &plain, nil); err != nil {
		t.Fatalf("Run: %v\n%s", err, plain.String())
	}
	if strings.Contains(plain.String(), "Settings check") {
		t.Errorf("a section without a settings check:\n%s", plain.String())
	}
}

// detachedGitStub replaces the fixture's git stub with one that reports a
// detached HEAD for rev-parse --abbrev-ref (and the fixture commit for
// rev-parse HEAD), answers the #6987 branch checks as the fixture's stub
// does, and records every call.
func detachedGitStub(t *testing.T, f *rebuildFixture) {
	t.Helper()
	stubs := filepath.SplitList(os.Getenv("PATH"))[0]
	script := fmt.Sprintf(`#!/bin/sh
echo "git $*" >> '%s'
case "$1 $2" in
  "rev-parse HEAD") echo %s ;;
  "rev-parse --abbrev-ref") echo HEAD ;;
  "check-ref-format --branch") echo "$3" ;;
  "version ") echo "git version 2.43.0" ;;
esac
`, f.calls, testCommit)
	if err := os.WriteFile(filepath.Join(stubs, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A detached HEAD with no branch configured or requested is refused before
// anything is fetched or reset ("origin/HEAD" would be reset to); a given
// branch still rebuilds.
func TestRebuildServer_DetachedHeadWithoutBranchRefused(t *testing.T) {
	f := newRebuildFixture(t, "")
	detachedGitStub(t, f)
	inst := &fakeInstaller{}
	e := NewRebuildServerExecutor(RebuildServerOptions{RepoPath: f.repo, Installer: inst})
	err := e.Run(context.Background(), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "the checkout is on a detached HEAD; set SCION_MAINTENANCE_REPO_BRANCH (or @branch on SCION_MAINTENANCE_REPO_PATH) or pass the branch parameter") {
		t.Fatalf("Run = %v, want the detached-HEAD refusal naming SCION_MAINTENANCE_REPO_BRANCH", err)
	}
	if strings.Contains(err.Error(), "server.maintenance.repo_branch") {
		t.Fatalf("Run error still names nonexistent settings key: %v", err)
	}
	if calls := f.callLog(t); strings.TrimSpace(calls) != "git rev-parse --abbrev-ref HEAD" {
		t.Fatalf("commands run = %q, want only the branch lookup", calls)
	}
	if strings.Join(inst.calls, ",") != "preflight" {
		t.Fatalf("installer calls = %v, want only the preflight", inst.calls)
	}

	// A requested branch (or a configured one) does not need the lookup.
	inst2 := &fakeInstaller{}
	e2 := NewRebuildServerExecutor(RebuildServerOptions{RepoPath: f.repo, Installer: inst2, ColocatedBrokerID: testReadyColocatedBroker})
	if err := e2.Run(context.Background(), &bytes.Buffer{}, map[string]string{"branch": "main"}); err != nil {
		t.Fatalf("Run with branch=main: %v", err)
	}
	// The stub reports git 2.43, whose reset does not accept
	// --end-of-options, so it is not passed (#6987).
	if !strings.Contains(f.callLog(t), "git reset --hard origin/main\n") {
		t.Fatalf("branch=main did not reset to origin/main:\n%s", f.callLog(t))
	}
}

func TestRebuildWeb_DetachedHeadWithoutBranchRefused(t *testing.T) {
	f := newRebuildFixture(t, "")
	detachedGitStub(t, f)
	err := NewRebuildWebExecutor(RebuildWebOptions{RepoPath: f.repo}).Run(context.Background(), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "rebuild-web: the checkout is on a detached HEAD; set SCION_MAINTENANCE_REPO_BRANCH (or @branch on SCION_MAINTENANCE_REPO_PATH) or pass the branch parameter") {
		t.Fatalf("Run = %v, want the detached-HEAD refusal naming SCION_MAINTENANCE_REPO_BRANCH", err)
	}
	if strings.Contains(err.Error(), "server.maintenance.repo_branch") {
		t.Fatalf("Run error still names nonexistent settings key: %v", err)
	}
	if calls := f.callLog(t); strings.TrimSpace(calls) != "git rev-parse --abbrev-ref HEAD" {
		t.Fatalf("commands run = %q, want only the branch lookup", calls)
	}
}

// binPathInstaller records the binary Stage was given.
type binPathInstaller struct {
	fakeInstaller
	bin string
}

func (b *binPathInstaller) Stage(ctx context.Context, tag, bin string) (string, error) {
	b.bin = bin
	return b.fakeInstaller.Stage(ctx, tag, bin)
}

// The build's temporary directory is removed once the build is installed,
// before the restart is requested (the restart can end the process before
// a deferred cleanup runs).
func TestRebuildServer_TempBuildRemovedBeforeRestart(t *testing.T) {
	f := newRebuildFixture(t, "")
	inst := &binPathInstaller{}
	e := NewRebuildServerExecutor(RebuildServerOptions{RepoPath: f.repo, RepoBranch: "main", Installer: inst, ColocatedBrokerID: testReadyColocatedBroker})
	hooked := false
	err := e.RunWithBeforeRestart(context.Background(), &bytes.Buffer{}, nil, func(context.Context, PendingRestart) error {
		hooked = true
		if inst.bin == "" {
			t.Error("Stage got no binary")
		} else if _, err := os.Stat(filepath.Dir(inst.bin)); !os.IsNotExist(err) {
			t.Errorf("build directory %s still exists at the restart hook (%v)", filepath.Dir(inst.bin), err)
		}
		return nil
	})
	if err != nil || !hooked {
		t.Fatalf("Run = %v (hooked %v)", err, hooked)
	}
}

func TestRunRebuildSteps_ConcurrentStdoutStderrNoRace(t *testing.T) {
	f := newRebuildFixture(t, "")
	makeStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "make")
	const concurrentScript = `#!/bin/sh
(
  i=0
  while [ $i -lt 50 ]; do
    printf 'stdout-line-%d\n' "$i"
    i=$((i + 1))
  done
) &
(
  i=0
  while [ $i -lt 50 ]; do
    printf 'stderr-line-%d\n' "$i" >&2
    i=$((i + 1))
  done
) &
wait
`
	if err := os.WriteFile(makeStub, []byte(concurrentScript), 0o755); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	plan := rebuildPlan{
		repoPath: f.repo,
		bin:      filepath.Join(t.TempDir(), "scion"),
	}
	if err := runRebuildSteps(context.Background(), &logBuf, rebuildBuild, plan); err != nil {
		t.Fatalf("runRebuildSteps: %v", err)
	}

	got := logBuf.String()
	for _, want := range []string{
		"==> Building web assets\n",
		"==> Building server binary\n",
		"stdout-line-0\n",
		"stdout-line-49\n",
		"stderr-line-0\n",
		"stderr-line-49\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rebuild log missing %q", want)
		}
	}

	// Also verify concurrent stdout+stderr on a failing step keeps stderr
	// detail in the returned error without racing on the logger.
	goStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "go")
	if err := os.WriteFile(goStub, []byte(concurrentScript+"exit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var failLog bytes.Buffer
	err := runRebuildSteps(context.Background(), &failLog, rebuildBuild, plan)
	if err == nil {
		t.Fatal("runRebuildSteps succeeded, want build failure")
	}
	if !strings.Contains(err.Error(), "Building server binary failed:") || !strings.Contains(err.Error(), "stderr-line-49") {
		t.Fatalf("runRebuildSteps error = %v, want stderr detail", err)
	}
	if strings.Contains(err.Error(), "stdout-line-") {
		t.Fatalf("runRebuildSteps error leaked stdout: %v", err)
	}
}

func TestRebuildServer_SnapshotConcurrency(t *testing.T) {
	t.Run("concurrent build and snapshot, stage waits for snapshot", func(t *testing.T) {
		f := newRebuildFixture(t, "")
		snapMarker := filepath.Join(t.TempDir(), "snap-started")
		buildDoneMarker := filepath.Join(t.TempDir(), "build-done")
		allowSnapFinish := make(chan struct{})
		stageCalled := make(chan struct{})

		// Override make stub to wait for the snapshot to start concurrently
		// (fails on sequential code) and then signal build progress.
		makeStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "make")
		makeScript := fmt.Sprintf(`#!/bin/sh
i=0
while [ ! -f '%s' ]; do
  i=$((i + 1))
  if [ "$i" -gt 200 ]; then
    echo "timed out waiting for snapshot to start concurrently" >&2
    exit 1
  fi
  sleep 0.01
done
: > '%s'
`, snapMarker, buildDoneMarker)
		if err := os.WriteFile(makeStub, []byte(makeScript), 0o755); err != nil {
			t.Fatal(err)
		}

		inst := &fakeInstaller{}
		wantSnap := fakeSnapshotDir + "/hub-git-89abcdef0123-20261029T070000Z.db"
		e := NewRebuildServerExecutor(RebuildServerOptions{
			RepoPath:          f.repo,
			Installer:         &observingInstaller{Installer: inst, onStage: func() { close(stageCalled) }},
			CurrentRelease:    "git-89abcdef0123",
			ColocatedBrokerID: testReadyColocatedBroker,
			Snapshotter: &hookSnapshotter{
				fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
					if err := os.WriteFile(snapMarker, []byte("started"), 0o600); err != nil {
						return "", err
					}
					select {
					case <-allowSnapFinish:
					case <-ctx.Done():
						return "", ctx.Err()
					}
					return wantSnap, nil
				},
			},
		})

		type result struct {
			got PendingRestart
			log string
			err error
		}
		done := make(chan result, 1)
		go func() {
			var got PendingRestart
			var log bytes.Buffer
			err := e.RunWithBeforeRestart(context.Background(), &log, nil, func(_ context.Context, p PendingRestart) error {
				got = p
				return nil
			})
			done <- result{got: got, log: log.String(), err: err}
		}()

		// Wait for the make step to observe the concurrent snapshot and finish.
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(buildDoneMarker); err == nil {
				break
			}
			select {
			case res := <-done:
				t.Fatalf("Run returned before build completed: err=%v\n%s", res.err, res.log)
			default:
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for build step to observe concurrent snapshot")
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Stage must NOT proceed while the snapshot is still blocked.
		select {
		case <-stageCalled:
			t.Fatal("Stage was called before the snapshot finished")
		case <-time.After(150 * time.Millisecond):
		}

		close(allowSnapFinish)

		var res result
		select {
		case res = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for rebuild Run to finish")
		}
		if res.err != nil {
			t.Fatalf("Run: %v\n%s", res.err, res.log)
		}
		if res.got.Snapshot != wantSnap {
			t.Fatalf("pending snapshot = %q, want %q", res.got.Snapshot, wantSnap)
		}
		wantCalls := []string{"preflight", "stage:" + testGitRelease, "activate:staged-" + testGitRelease, "restart"}
		if !slices.Equal(inst.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", inst.calls, wantCalls)
		}
	})

	t.Run("build failure cancels and cleans in-flight snapshot", func(t *testing.T) {
		f := newRebuildFixture(t, "")
		snapDir := t.TempDir()
		snapMarker := filepath.Join(t.TempDir(), "snap-started")
		snapExited := make(chan struct{})
		var snapSawCancel bool

		makeStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "make")
		makeScript := fmt.Sprintf(`#!/bin/sh
i=0
while [ ! -f '%s' ]; do
  i=$((i + 1))
  if [ "$i" -gt 200 ]; then
    break
  fi
  sleep 0.01
done
echo "web build failed" >&2
exit 1
`, snapMarker)
		if err := os.WriteFile(makeStub, []byte(makeScript), 0o755); err != nil {
			t.Fatal(err)
		}

		inst := &fakeInstaller{}
		e := NewRebuildServerExecutor(RebuildServerOptions{
			RepoPath:          f.repo,
			Installer:         inst,
			CurrentRelease:    "git-89abcdef0123",
			ColocatedBrokerID: testReadyColocatedBroker,
			Snapshotter: &hookSnapshotter{
				fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
					defer close(snapExited)
					target := filepath.Join(snapDir, "hub-git-89abcdef0123-20261029T070000Z.db")
					err := writeAtomically(target, func(_ string) error {
						if werr := os.WriteFile(snapMarker, []byte("started"), 0o600); werr != nil {
							return werr
						}
						<-ctx.Done()
						snapSawCancel = true
						return ctx.Err()
					})
					return "", err
				},
			},
		})

		var log bytes.Buffer
		err := e.RunWithBeforeRestart(context.Background(), &log, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "Building web assets failed") {
			t.Fatalf("err = %v, want build failure", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, should not report spurious context.Canceled", err)
		}
		select {
		case <-snapExited:
		default:
			t.Fatal("snapshot goroutine still running after Run returned")
		}
		if !snapSawCancel {
			t.Fatal("snapshot context was not canceled on build failure")
		}
		entries, rerr := os.ReadDir(snapDir)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if len(entries) != 0 {
			t.Fatalf("leftover files in snapshot dir after cancel: %v", entries)
		}
		if !slices.Equal(inst.calls, []string{"preflight"}) {
			t.Fatalf("calls = %v, want preflight only", inst.calls)
		}
	})

	t.Run("snapshot failure during preflight cancels without spurious BLOCK", func(t *testing.T) {
		f := newRebuildFixture(t, "")
		preflightStarted := make(chan struct{})
		preflightCanceled := make(chan struct{})

		// Make the built binary's `server preflight --help` probe block until
		// buildCtx is canceled by the failing snapshot, exercising the
		// runPreflightStage subprocess cancellation path.
		goStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "go")
		probeMarker := filepath.Join(t.TempDir(), "probe-started")
		goScript := fmt.Sprintf(`#!/bin/sh
out=""; ld=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -ldflags) ld="$2"; shift 2 ;;
    *) shift ;;
  esac
done
commit=$(printf '%%s\n' "$ld" | sed -n 's/.*pkg\/version\.Commit=\([0-9a-f]*\).*/\1/p')
{
  echo '#!/bin/sh'
  echo 'if [ "$1" = "server" ] && [ "$2" = "preflight" ]; then'
  echo "  : > '%s'"
  echo '  exec sleep 30'
  echo 'fi'
  echo "echo '{\"version\":\"\",\"commit\":\"$commit\"}'"
} > "$out"
chmod 755 "$out"
`, probeMarker)
		if err := os.WriteFile(goStub, []byte(goScript), 0o755); err != nil {
			t.Fatal(err)
		}

		inst := &fakeInstaller{}
		e := NewRebuildServerExecutor(RebuildServerOptions{
			RepoPath:       f.repo,
			Installer:      inst,
			CurrentRelease: "git-89abcdef0123",
			ColocatedBrokerID: func(ctx context.Context) (string, bool, error) {
				close(preflightStarted)
				return "broker-test", true, nil
			},
			Snapshotter: &hookSnapshotter{
				fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
					select {
					case <-preflightStarted:
					case <-ctx.Done():
						return "", ctx.Err()
					}
					deadline := time.Now().Add(5 * time.Second)
					for {
						if _, err := os.Stat(probeMarker); err == nil {
							break
						}
						if time.Now().After(deadline) {
							return "", errors.New("timed out waiting for preflight probe")
						}
						time.Sleep(10 * time.Millisecond)
					}
					close(preflightCanceled)
					return "", errors.New("disk full")
				},
			},
		})

		var log bytes.Buffer
		err := e.RunWithBeforeRestart(context.Background(), &log, nil, nil)
		<-preflightCanceled
		if err == nil || !strings.Contains(err.Error(), "database snapshot failed, nothing was installed: disk full") {
			t.Fatalf("err = %v, want snapshot failure only", err)
		}
		if strings.Contains(log.String(), "[BLOCK]") {
			t.Fatalf("log must not contain spurious [BLOCK] on canceled preflight:\n%s", log.String())
		}
		if e.state.CouldNotRun != nil {
			t.Fatalf("e.state.CouldNotRun = %+v, want nil on canceled preflight", e.state.CouldNotRun)
		}
		if !slices.Equal(inst.calls, []string{"preflight"}) {
			t.Fatalf("calls = %v, want preflight only", inst.calls)
		}
	})

	t.Run("snapshot failure during build step reports only snapshot error", func(t *testing.T) {
		f := newRebuildFixture(t, "")
		makeMarker := filepath.Join(t.TempDir(), "make-started")
		makeStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "make")
		makeScript := fmt.Sprintf("#!/bin/sh\n: > '%s'\nexec sleep 30\n", makeMarker)
		if err := os.WriteFile(makeStub, []byte(makeScript), 0o755); err != nil {
			t.Fatal(err)
		}

		inst := &fakeInstaller{}
		e := NewRebuildServerExecutor(RebuildServerOptions{
			RepoPath:          f.repo,
			Installer:         inst,
			CurrentRelease:    "git-89abcdef0123",
			ColocatedBrokerID: testReadyColocatedBroker,
			Snapshotter: &hookSnapshotter{
				fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
					deadline := time.Now().Add(5 * time.Second)
					for {
						if _, err := os.Stat(makeMarker); err == nil {
							break
						}
						if time.Now().After(deadline) {
							return "", errors.New("timed out waiting for make step to start")
						}
						select {
						case <-ctx.Done():
							return "", ctx.Err()
						case <-time.After(10 * time.Millisecond):
						}
					}
					return "", errors.New("disk full")
				},
			},
		})

		var log bytes.Buffer
		err := e.RunWithBeforeRestart(context.Background(), &log, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "database snapshot failed, nothing was installed: disk full") {
			t.Fatalf("err = %v, want snapshot failure only", err)
		}
		if strings.Contains(err.Error(), "Building web assets failed") || strings.Contains(err.Error(), "signal: killed") {
			t.Fatalf("err = %v, must not include secondary build-step cancellation", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, should not report spurious context.Canceled", err)
		}
		if !slices.Equal(inst.calls, []string{"preflight"}) {
			t.Fatalf("calls = %v, want preflight only", inst.calls)
		}
	})

	t.Run("snapshot failure during verify reports only snapshot error", func(t *testing.T) {
		f := newRebuildFixture(t, "")
		verifyMarker := filepath.Join(t.TempDir(), "verify-started")
		goStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "go")
		goScript := fmt.Sprintf(`#!/bin/sh
out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
{
  echo '#!/bin/sh'
  echo ": > '%s'"
  echo 'exec sleep 30'
} > "$out"
chmod 755 "$out"
`, verifyMarker)
		if err := os.WriteFile(goStub, []byte(goScript), 0o755); err != nil {
			t.Fatal(err)
		}

		inst := &fakeInstaller{}
		e := NewRebuildServerExecutor(RebuildServerOptions{
			RepoPath:          f.repo,
			Installer:         inst,
			CurrentRelease:    "git-89abcdef0123",
			ColocatedBrokerID: testReadyColocatedBroker,
			Snapshotter: &hookSnapshotter{
				fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
					deadline := time.Now().Add(5 * time.Second)
					for {
						if _, err := os.Stat(verifyMarker); err == nil {
							break
						}
						if time.Now().After(deadline) {
							return "", errors.New("timed out waiting for VerifyGitBuild to start")
						}
						select {
						case <-ctx.Done():
							return "", ctx.Err()
						case <-time.After(10 * time.Millisecond):
						}
					}
					return "", errors.New("disk full")
				},
			},
		})

		var log bytes.Buffer
		err := e.RunWithBeforeRestart(context.Background(), &log, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "database snapshot failed, nothing was installed: disk full") {
			t.Fatalf("err = %v, want snapshot failure only", err)
		}
		if strings.Contains(err.Error(), "verification failed") || strings.Contains(err.Error(), "signal: killed") {
			t.Fatalf("err = %v, must not include secondary verification cancellation", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, should not report spurious context.Canceled", err)
		}
		if !slices.Equal(inst.calls, []string{"preflight"}) {
			t.Fatalf("calls = %v, want preflight only", inst.calls)
		}
	})

	t.Run("independent build and snapshot errors both reported", func(t *testing.T) {
		t.Run("snapshot_cancels_peer_before_build_returns", func(t *testing.T) {
			f := newRebuildFixture(t, "")
			blockReached := make(chan struct{})
			buildCtxCh := make(chan context.Context, 1)
			var cancelObserved bool

			inst := &fakeInstaller{}
			e := NewRebuildServerExecutor(RebuildServerOptions{
				RepoPath:       f.repo,
				Installer:      inst,
				CurrentRelease: "git-89abcdef0123",
				ColocatedBrokerID: func(ctx context.Context) (string, bool, error) {
					select {
					case buildCtxCh <- ctx:
					default:
					}
					// Returning ready=false produces an independent preflight
					// not_ready block error after buildCtx.Err() checks pass.
					return "", false, nil
				},
				Snapshotter: &hookSnapshotter{
					fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
						select {
						case <-blockReached:
						case <-ctx.Done():
							return "", ctx.Err()
						}
						return "", errors.New("disk I/O error")
					},
				},
			})

			var (
				logMu   sync.Mutex
				logBuf  bytes.Buffer
				oneShot sync.Once
			)
			logger := &funcWriter{fn: func(p []byte) (int, error) {
				logMu.Lock()
				n, werr := logBuf.Write(p)
				logMu.Unlock()
				if bytes.Contains(p, []byte("[BLOCK]")) {
					oneShot.Do(func() {
						close(blockReached)
						// Wait until the snapshot failure has already canceled
						// buildCtx before runPreflightStage returns its
						// independent not_ready error. Even with buildCtx
						// canceled, the independent build/preflight error must
						// not be misclassified as a secondary context.Canceled.
						buildCtx := <-buildCtxCh
						select {
						case <-buildCtx.Done():
							cancelObserved = true
						case <-time.After(2 * time.Second):
						}
					})
				}
				return n, werr
			}}

			err := e.RunWithBeforeRestart(context.Background(), logger, nil, nil)
			if !cancelObserved {
				t.Fatal("timed out waiting for snapshot failure to cancel build context before build returned")
			}
			if err == nil {
				t.Fatal("expected error when both build and snapshot fail")
			}
			msg := err.Error()
			if !strings.Contains(msg, "not_ready") || !strings.Contains(msg, "disk I/O error") {
				t.Fatalf("err = %q, want both build/preflight and snapshot errors", msg)
			}
			if !slices.Equal(inst.calls, []string{"preflight"}) {
				t.Fatalf("calls = %v, want preflight only", inst.calls)
			}
		})

		t.Run("build_cancels_snapshot_before_snapshot_returns", func(t *testing.T) {
			f := newRebuildFixture(t, "")
			makeStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "make")
			makeScript := "#!/bin/sh\necho 'web build failed' >&2\nexit 1\n"
			if err := os.WriteFile(makeStub, []byte(makeScript), 0o755); err != nil {
				t.Fatal(err)
			}

			inst := &fakeInstaller{}
			e := NewRebuildServerExecutor(RebuildServerOptions{
				RepoPath:          f.repo,
				Installer:         inst,
				CurrentRelease:    "git-89abcdef0123",
				ColocatedBrokerID: testReadyColocatedBroker,
				Snapshotter: &hookSnapshotter{
					fn: func(ctx context.Context, _ string, _ io.Writer) (string, error) {
						// Wait until the build failure has canceled snapCtx
						// before returning an independent non-cancellation error.
						select {
						case <-ctx.Done():
						case <-time.After(2 * time.Second):
							return "", errors.New("timed out waiting for build failure to cancel snapshot context")
						}
						return "", errors.New("disk I/O error")
					},
				},
			})

			var log bytes.Buffer
			err := e.RunWithBeforeRestart(context.Background(), &log, nil, nil)
			if err == nil {
				t.Fatal("expected error when both build and snapshot fail")
			}
			msg := err.Error()
			if !strings.Contains(msg, "Building web assets failed") || !strings.Contains(msg, "disk I/O error") {
				t.Fatalf("err = %q, want both build and snapshot errors", msg)
			}
			if !slices.Equal(inst.calls, []string{"preflight"}) {
				t.Fatalf("calls = %v, want preflight only", inst.calls)
			}
		})
	})
}

func TestFormatRebuildStepError(t *testing.T) {
	exitErr := errors.New("signal: killed")
	wrappedCancel := fmt.Errorf("cmd wait: %w", context.Canceled)
	normalExit := errors.New("exit status 1")

	tests := []struct {
		name           string
		ctxErr         error
		runErr         error
		errDetail      string
		wantCtxErr     error
		wantRunErr     bool
		wantSubstrings []string
		wantExact      string
	}{
		{
			name:           "canceled_err_already_wraps_ctx_with_stderr",
			ctxErr:         context.Canceled,
			runErr:         context.Canceled,
			errDetail:      "partial stderr",
			wantCtxErr:     context.Canceled,
			wantRunErr:     true,
			wantSubstrings: []string{"Building web assets failed:", "partial stderr", "context canceled"},
		},
		{
			name:           "canceled_wrapped_ctx_err_with_stderr",
			ctxErr:         context.Canceled,
			runErr:         wrappedCancel,
			errDetail:      "partial stderr",
			wantCtxErr:     context.Canceled,
			wantRunErr:     true,
			wantSubstrings: []string{"Building web assets failed:", "partial stderr", "cmd wait: context canceled"},
		},
		{
			name:           "canceled_non_ctx_err_with_stderr",
			ctxErr:         context.Canceled,
			runErr:         exitErr,
			errDetail:      "partial stderr",
			wantCtxErr:     context.Canceled,
			wantRunErr:     true,
			wantSubstrings: []string{"Building web assets failed:", "partial stderr", "signal: killed", "context canceled"},
		},
		{
			name:           "canceled_err_already_wraps_ctx_without_stderr",
			ctxErr:         context.Canceled,
			runErr:         context.Canceled,
			wantCtxErr:     context.Canceled,
			wantRunErr:     true,
			wantSubstrings: []string{"Building web assets failed:", "context canceled"},
		},
		{
			name:           "canceled_non_ctx_err_without_stderr",
			ctxErr:         context.Canceled,
			runErr:         exitErr,
			wantCtxErr:     context.Canceled,
			wantRunErr:     true,
			wantSubstrings: []string{"Building web assets failed:", "signal: killed", "context canceled"},
		},
		{
			name:       "not_canceled_with_stderr",
			runErr:     normalExit,
			errDetail:  "compile failed",
			wantRunErr: false,
			wantExact:  "Building web assets failed: compile failed",
		},
		{
			name:           "not_canceled_without_stderr",
			runErr:         normalExit,
			wantRunErr:     true,
			wantSubstrings: []string{"Building web assets failed:", "exit status 1"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := formatRebuildStepError("Building web assets", tc.ctxErr, tc.runErr, tc.errDetail)
			if got == nil {
				t.Fatal("formatRebuildStepError returned nil")
			}
			if tc.wantCtxErr != nil {
				if !errors.Is(got, tc.wantCtxErr) {
					t.Errorf("errors.Is(%v, %v) = false, want true", got, tc.wantCtxErr)
				}
				if count := strings.Count(got.Error(), tc.wantCtxErr.Error()); count != 1 {
					t.Errorf("got %q: count(%q) = %d, want 1", got.Error(), tc.wantCtxErr.Error(), count)
				}
			} else if errors.Is(got, context.Canceled) || errors.Is(got, context.DeadlineExceeded) {
				t.Errorf("got %v unexpectedly wraps context error", got)
			}
			if tc.wantRunErr && !errors.Is(got, tc.runErr) {
				t.Errorf("errors.Is(%v, %v) = false, want true", got, tc.runErr)
			}
			if tc.wantExact != "" && got.Error() != tc.wantExact {
				t.Errorf("got %q, want %q", got.Error(), tc.wantExact)
			}
			for _, sub := range tc.wantSubstrings {
				if !strings.Contains(got.Error(), sub) {
					t.Errorf("got %q, want substring %q", got.Error(), sub)
				}
			}
		})
	}
}

func TestRunRebuildSteps_CanceledWithStderrWrapsBothErrAndCtx(t *testing.T) {
	f := newRebuildFixture(t, "")
	readyMarker := filepath.Join(t.TempDir(), "make-ready")
	makeStub := filepath.Join(filepath.SplitList(os.Getenv("PATH"))[0], "make")
	makeScript := fmt.Sprintf("#!/bin/sh\necho 'partial build stderr' >&2\n: > '%s'\nexec sleep 30\n", readyMarker)
	if err := os.WriteFile(makeStub, []byte(makeScript), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var logBuf bytes.Buffer
	plan := rebuildPlan{
		repoPath: f.repo,
		bin:      filepath.Join(t.TempDir(), "scion"),
	}
	done := make(chan error, 1)
	go func() {
		done <- runRebuildSteps(ctx, &logBuf, rebuildBuild, plan)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(readyMarker); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("runRebuildSteps returned before ready marker: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for make stub to write stderr")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()

	var err error
	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for runRebuildSteps to return after cancel")
	}
	if err == nil {
		t.Fatal("runRebuildSteps returned nil after cancel, want error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("errors.Is(%v, context.Canceled) = false, want true", err)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Errorf("errors.As(%v, *exec.ExitError) = false, want true", err)
	}
	if !strings.Contains(err.Error(), "partial build stderr") {
		t.Errorf("err = %q, want stderr detail", err.Error())
	}
}

type funcWriter struct {
	fn func([]byte) (int, error)
}

func (w *funcWriter) Write(p []byte) (int, error) {
	return w.fn(p)
}
