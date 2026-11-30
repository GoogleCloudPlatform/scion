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

package shipper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"golang.org/x/sys/unix"
)

// unchownedSentinelUID is returned by simulatedUIDFS for any path that was
// neither explicitly assigned an owner, created via a tracked seam, nor
// chowned. Using a distinct sentinel that cannot equal root (0), homeUID, or
// the test process's euid ensures cross-UID tests fail if production code
// omits an fchown on a newly created file.
const unchownedSentinelUID uint32 = 0x7FFFFFFE

type simInodeKey struct {
	dev uint64
	ino uint64
}

// simulatedUIDFS tracks simulated per-path ownership across root (0) and
// non-root (homeUID) callers so cross-UID sharing and chown behavior can be
// verified deterministically without requiring real root privileges.
type simulatedUIDFS struct {
	mu           sync.Mutex
	euid         int
	owners       map[string]uint32
	inodeOwners  map[simInodeKey]uint32
	chownedPaths map[string]uint32
}

func installSimulatedUIDFS(t *testing.T, homeDir string, homeUID uint32, initialEUID int) *simulatedUIDFS {
	t.Helper()
	if unchownedSentinelUID == homeUID || int(unchownedSentinelUID) == initialEUID || int(unchownedSentinelUID) == os.Geteuid() {
		t.Fatalf("unchownedSentinelUID (%d) collided with test UIDs (homeUID=%d initialEUID=%d processEUID=%d)",
			unchownedSentinelUID, homeUID, initialEUID, os.Geteuid())
	}
	sim := &simulatedUIDFS{
		euid: initialEUID,
		owners: map[string]uint32{
			homeDir: homeUID,
		},
		inodeOwners:  make(map[simInodeKey]uint32),
		chownedPaths: make(map[string]uint32),
	}

	origEUID := geteuidFn
	origStat := statOwnerFn
	origFchown := fchownFD
	origMkdirat := mkdiratFD
	origRenameat := renameatFD

	geteuidFn = func() int {
		sim.mu.Lock()
		defer sim.mu.Unlock()
		return sim.euid
	}
	statOwnerFn = func(path string, st *unix.Stat_t) (uint32, uint32) {
		sim.mu.Lock()
		defer sim.mu.Unlock()
		if uid, ok := sim.owners[path]; ok {
			return uid, uid
		}
		if st != nil {
			if uid, ok := sim.inodeOwners[simInodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}]; ok {
				return uid, uid
			}
		}
		// Never attribute an unknown/un-chowned path to the current observer's
		// euid; return a distinct sentinel UID so missing chowns fail ownership
		// checks instead of appearing owned by the caller.
		return unchownedSentinelUID, unchownedSentinelUID
	}
	fchownFD = func(fd int, uid, _ int, displayPath string) error {
		sim.mu.Lock()
		defer sim.mu.Unlock()
		sim.owners[displayPath] = uint32(uid)
		sim.chownedPaths[displayPath] = uint32(uid)
		var st unix.Stat_t
		if fd >= 0 && unix.Fstat(fd, &st) == nil {
			sim.inodeOwners[simInodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}] = uint32(uid)
		}
		return nil
	}
	mkdiratFD = func(dirfd int, path string, mode uint32) error {
		if err := unix.Mkdirat(dirfd, path, mode); err != nil {
			return err
		}
		var st unix.Stat_t
		if err := unix.Fstatat(dirfd, path, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
			sim.mu.Lock()
			sim.inodeOwners[simInodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}] = uint32(sim.euid)
			sim.mu.Unlock()
		}
		return nil
	}
	renameatFD = func(olddirfd int, oldpath string, newdirfd int, newpath string, oldDisplay, newDisplay string) error {
		if err := unix.Renameat(olddirfd, oldpath, newdirfd, newpath); err != nil {
			return err
		}
		sim.mu.Lock()
		defer sim.mu.Unlock()
		if uid, ok := sim.owners[oldDisplay]; ok {
			sim.owners[newDisplay] = uid
			delete(sim.owners, oldDisplay)
		} else {
			sim.owners[newDisplay] = uint32(sim.euid)
		}
		return nil
	}

	t.Cleanup(func() {
		geteuidFn = origEUID
		statOwnerFn = origStat
		fchownFD = origFchown
		mkdiratFD = origMkdirat
		renameatFD = origRenameat
	})
	return sim
}

func (s *simulatedUIDFS) setEUID(uid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.euid = uid
}

func (s *simulatedUIDFS) setOwner(path string, uid uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.owners[path] = uid
}

func TestSimulatedUIDFS_UnchownedFileReturnsSentinel(t *testing.T) {
	const homeUID uint32 = 1000
	home := t.TempDir()
	sim := installSimulatedUIDFS(t, home, homeUID, 0)

	untracked := filepath.Join(home, "never-chowned.lock")
	if uid, gid := statOwnerFn(untracked, nil); uid != unchownedSentinelUID || gid != unchownedSentinelUID {
		t.Fatalf("untracked path as euid=0: got (%d,%d), want sentinel %d", uid, gid, unchownedSentinelUID)
	}

	// Switching to homeUID must still report the sentinel, never homeUID.
	sim.setEUID(int(homeUID))
	if uid, gid := statOwnerFn(untracked, nil); uid != unchownedSentinelUID || gid != unchownedSentinelUID {
		t.Fatalf("untracked path as euid=%d: got (%d,%d), want sentinel %d", homeUID, uid, gid, unchownedSentinelUID)
	}
	if unchownedSentinelUID == 0 || unchownedSentinelUID == homeUID || int(unchownedSentinelUID) == os.Geteuid() {
		t.Fatalf("sentinel %d must not equal 0, homeUID=%d, or process euid=%d", unchownedSentinelUID, homeUID, os.Geteuid())
	}

	// Once chowned, statOwnerFn reflects the target UID.
	if err := fchownFD(-1, int(homeUID), int(homeUID), untracked); err != nil {
		t.Fatalf("fchownFD: %v", err)
	}
	if uid, _ := statOwnerFn(untracked, nil); uid != homeUID {
		t.Fatalf("after fchownFD: got uid=%d, want %d", uid, homeUID)
	}

	// A directory created via mkdiratFD as root retains owner 0 after euid switch
	// until explicitly chowned.
	sim.setEUID(0)
	homeFD, err := unix.Open(home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open home: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(homeFD) })
	if err := mkdiratFD(homeFD, "root-dir", 0o700); err != nil {
		t.Fatalf("mkdiratFD: %v", err)
	}
	dirPath := filepath.Join(home, "root-dir")
	var st unix.Stat_t
	if err := unix.Stat(dirPath, &st); err != nil {
		t.Fatalf("stat root-dir: %v", err)
	}
	sim.setEUID(int(homeUID))
	if uid, _ := statOwnerFn(dirPath, &st); uid != 0 {
		t.Fatalf("mkdiratFD dir after euid switch: got uid=%d, want 0", uid)
	}
}

func TestCrossUIDStateSharingRootAndHomeOwner(t *testing.T) {
	const homeUID uint32 = 1000

	t.Run("root creates state then home-owner runs WithLockedState and RunRound", func(t *testing.T) {
		home := t.TempDir()
		sim := installSimulatedUIDFS(t, home, homeUID, 0)

		rel := ".claude/projects/-workspace/sess-cross1.jsonl"
		artPath := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(artPath), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		line1 := "{\"seq\":1}\n"
		if err := os.WriteFile(artPath, []byte(line1), 0o644); err != nil {
			t.Fatalf("write line1: %v", err)
		}
		sim.setOwner(artPath, homeUID)

		// Root (euid=0) initializes baseline and ships appended line2.
		up := &noopUploader{}
		sRoot, err := New(Config{HomeDir: home, RunID: "run-1", Uploader: up})
		if err != nil {
			t.Fatalf("New root: %v", err)
		}
		if _, err := sRoot.Baseline(context.Background()); err != nil {
			t.Fatalf("Baseline as root: %v", err)
		}
		line2 := "{\"seq\":2}\n"
		f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatalf("open append: %v", err)
		}
		_, _ = f.WriteString(line2)
		_ = f.Close()

		r1, err := sRoot.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		if err != nil {
			t.Fatalf("RunRound as root: %v", err)
		}
		if r1.SegmentsShipped != 1 {
			t.Fatalf("root RunRound SegmentsShipped=%d, want 1", r1.SegmentsShipped)
		}

		// Verify chown was called with homeUID on every created directory/file.
		wantChowned := []string{
			filepath.Join(home, ".scion"),
			StateDir(home),
			LockPath(home),
		}
		for _, p := range wantChowned {
			if got, ok := sim.chownedPaths[p]; !ok || got != homeUID {
				t.Fatalf("expected %s to be chowned to %d, got ok=%v uid=%d", p, homeUID, ok, got)
			}
		}
		foundTmpChown := false
		for p, uid := range sim.chownedPaths {
			if strings.HasPrefix(filepath.Base(p), "state-") && strings.HasSuffix(p, ".tmp") && uid == homeUID {
				foundTmpChown = true
				break
			}
		}
		if !foundTmpChown {
			t.Fatalf("expected temp state file to be chowned to %d; chownedPaths=%v", homeUID, sim.chownedPaths)
		}

		// Switch to home owner (euid=1000): WithLockedState and RunRound must
		// succeed and see the exact watermark committed by root.
		sim.setEUID(int(homeUID))
		var seenOffset int64
		err = WithLockedState(context.Background(), home, 0, func(st *State) (bool, error) {
			seenOffset = st.Artifacts[rel].RawCommittedOffset
			st.Artifacts[rel].ParsedOffset = seenOffset
			return true, nil
		})
		if err != nil {
			t.Fatalf("WithLockedState as home owner: %v", err)
		}
		wantOffset := int64(len(line1) + len(line2))
		if seenOffset != wantOffset {
			t.Fatalf("home owner saw offset %d, want %d", seenOffset, wantOffset)
		}

		line3 := "{\"seq\":3}\n"
		f2, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatalf("open append 2: %v", err)
		}
		_, _ = f2.WriteString(line3)
		_ = f2.Close()

		sAgent, err := New(Config{HomeDir: home, RunID: "run-1", Uploader: up})
		if err != nil {
			t.Fatalf("New agent: %v", err)
		}
		r2, err := sAgent.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		if err != nil {
			t.Fatalf("RunRound as home owner: %v", err)
		}
		if r2.SegmentsShipped != 1 || r2.GenerationBumps != 0 {
			t.Fatalf("home owner RunRound unexpected: %+v", r2)
		}
	})

	t.Run("home-owner creates state then root runs RunRound", func(t *testing.T) {
		home := t.TempDir()
		sim := installSimulatedUIDFS(t, home, homeUID, int(homeUID))

		rel := ".claude/projects/-workspace/sess-cross2.jsonl"
		artPath := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(artPath), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		line1 := "{\"seq\":1}\n"
		if err := os.WriteFile(artPath, []byte(line1), 0o644); err != nil {
			t.Fatalf("write line1: %v", err)
		}
		sim.setOwner(artPath, homeUID)

		// Home owner (euid=1000) baselines and ships line2.
		up := &noopUploader{}
		sAgent, err := New(Config{HomeDir: home, RunID: "run-1", Uploader: up})
		if err != nil {
			t.Fatalf("New agent: %v", err)
		}
		if _, err := sAgent.Baseline(context.Background()); err != nil {
			t.Fatalf("Baseline as home owner: %v", err)
		}
		// Non-root Baseline creates state.lock via unix.Openat (not a seam) and
		// legitimately does not call fchownFD; record its creating UID in the
		// simulated FS so subsequent opens do not see unchownedSentinelUID.
		sim.setOwner(LockPath(home), homeUID)
		line2 := "{\"seq\":2}\n"
		f, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatalf("open append: %v", err)
		}
		_, _ = f.WriteString(line2)
		_ = f.Close()
		if _, err := sAgent.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic}); err != nil {
			t.Fatalf("RunRound as home owner: %v", err)
		}

		// Switch to root (euid=0): RunRound must accept home-owner state, ship
		// line3, and keep state.json chowned to homeUID so home owner can read it back.
		sim.setEUID(0)
		line3 := "{\"seq\":3}\n"
		f2, err := os.OpenFile(artPath, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatalf("open append 2: %v", err)
		}
		_, _ = f2.WriteString(line3)
		_ = f2.Close()

		sRoot, err := New(Config{HomeDir: home, RunID: "run-1", Uploader: up})
		if err != nil {
			t.Fatalf("New root: %v", err)
		}
		rRoot, err := sRoot.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		if err != nil {
			t.Fatalf("RunRound as root: %v", err)
		}
		if rRoot.SegmentsShipped != 1 || rRoot.GenerationBumps != 0 {
			t.Fatalf("root RunRound unexpected: %+v", rRoot)
		}

		// Home owner can still read the state written by root.
		sim.setEUID(int(homeUID))
		st, ok, err := LoadState(home)
		if err != nil || !ok {
			t.Fatalf("LoadState as home owner after root write: ok=%v err=%v", ok, err)
		}
		wantOffset := int64(len(line1) + len(line2) + len(line3))
		if st.Artifacts[rel].RawCommittedOffset != wantOffset {
			t.Fatalf("RawCommittedOffset=%d, want %d", st.Artifacts[rel].RawCommittedOffset, wantOffset)
		}
	})

	t.Run("root creates lock once then home-owner locks immediately with no intervening root call", func(t *testing.T) {
		home := t.TempDir()
		sim := installSimulatedUIDFS(t, home, homeUID, 0)

		sRoot, err := New(Config{HomeDir: home, RunID: "run-1"})
		if err != nil {
			t.Fatalf("New root: %v", err)
		}
		// Baseline acquires state.lock once (creating it) and does not reopen it.
		if _, err := sRoot.Baseline(context.Background()); err != nil {
			t.Fatalf("Baseline as root: %v", err)
		}
		if got, ok := sim.chownedPaths[LockPath(home)]; !ok || got != homeUID {
			t.Fatalf("expected newly created lock %s to be chowned to %d right after root Baseline, got ok=%v uid=%d",
				LockPath(home), homeUID, ok, got)
		}
		if got := sim.owners[LockPath(home)]; got != homeUID {
			t.Fatalf("expected simulated owner of %s to be %d, got %d", LockPath(home), homeUID, got)
		}

		// Immediately switch to home owner with no second root lock open:
		// this independently pins the fchownFD on newly created state.lock.
		sim.setEUID(int(homeUID))
		called := false
		if err := WithLockedState(context.Background(), home, 0, func(st *State) (bool, error) {
			called = true
			return false, nil
		}); err != nil {
			t.Fatalf("WithLockedState as home owner right after root lock create: %v", err)
		}
		if !called {
			t.Fatalf("expected WithLockedState callback to run")
		}
	})

	t.Run("root-squashed filesystem chown EPERM returns ErrRootSquashChownRefused", func(t *testing.T) {
		home := t.TempDir()
		_ = installSimulatedUIDFS(t, home, homeUID, 0)
		fchownFD = func(_ int, _, _ int, _ string) error {
			return unix.EPERM
		}

		sRoot, err := New(Config{HomeDir: home, RunID: "run-1"})
		if err != nil {
			t.Fatalf("New root: %v", err)
		}
		_, err = sRoot.Baseline(context.Background())
		if !errors.Is(err, ErrRootSquashChownRefused) {
			t.Fatalf("expected ErrRootSquashChownRefused on root-squashed EPERM, got %v", err)
		}
		if !errors.Is(err, unix.EPERM) {
			t.Fatalf("expected underlying EPERM to remain wrapped, got %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(home, ".scion")); !os.IsNotExist(statErr) {
			t.Fatalf("expected just-created .scion dir to be removed on root-squash fchown failure, got statErr=%v", statErr)
		}
	})

	t.Run("root-squashed filesystem mkdirat EACCES returns ErrRootSquashChownRefused", func(t *testing.T) {
		home := t.TempDir()
		_ = installSimulatedUIDFS(t, home, homeUID, 0)
		origMkdirat := mkdiratFD
		t.Cleanup(func() { mkdiratFD = origMkdirat })
		mkdiratFD = func(_ int, _ string, _ uint32) error {
			return unix.EACCES
		}

		sRoot, err := New(Config{HomeDir: home, RunID: "run-1"})
		if err != nil {
			t.Fatalf("New root: %v", err)
		}
		_, err = sRoot.Baseline(context.Background())
		if !errors.Is(err, ErrRootSquashChownRefused) {
			t.Fatalf("expected ErrRootSquashChownRefused on root-squashed mkdirat EACCES, got %v", err)
		}
		if !errors.Is(err, unix.EACCES) {
			t.Fatalf("expected underlying EACCES to remain wrapped, got %v", err)
		}
	})
}

func TestOwnerUIDRuleTable(t *testing.T) {
	const (
		homeUID  uint32 = 1000
		otherUID uint32 = 2000
	)

	tests := []struct {
		name     string
		euid     int
		scionUID uint32
		wantErr  bool
	}{
		{
			name:     "root with agent-owned .scion accepted",
			euid:     0,
			scionUID: homeUID,
			wantErr:  false,
		},
		{
			name:     "root with third-UID .scion refused",
			euid:     0,
			scionUID: otherUID,
			wantErr:  true,
		},
		{
			name:     "non-root with own dirs accepted",
			euid:     int(homeUID),
			scionUID: homeUID,
			wantErr:  false,
		},
		{
			name:     "non-root with foreign-owned dir refused",
			euid:     int(homeUID),
			scionUID: otherUID,
			wantErr:  true,
		},
		{
			name:     "non-root with root-owned dir refused",
			euid:     int(homeUID),
			scionUID: 0,
			wantErr:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			scionDir := filepath.Join(home, ".scion")
			if err := os.MkdirAll(scionDir, 0o700); err != nil {
				t.Fatalf("mkdir .scion: %v", err)
			}

			sim := installSimulatedUIDFS(t, home, homeUID, tc.euid)
			sim.setOwner(scionDir, tc.scionUID)

			s, err := New(Config{HomeDir: home, RunID: "run-1"})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = s.Baseline(context.Background())
			if tc.wantErr {
				if !errors.Is(err, privatefs.ErrNotPrivate) {
					t.Fatalf("expected ErrNotPrivate, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// TestAuditRegression_LockHardlinkRefused pins security audit finding M-1:
// when running as root (euid == 0), a pre-existing hard-linked state.lock
// pointing to a root-owned inode must be refused with ErrHardLinkRefused and
// must never trigger fchownFD.
func TestAuditRegression_LockHardlinkRefused(t *testing.T) {
	home := t.TempDir()
	sys := t.TempDir()
	victim := filepath.Join(sys, "sciontool-binary")
	if err := os.WriteFile(victim, []byte("ELF"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(StateDir(home), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(victim, LockPath(home)); err != nil {
		t.Fatal(err)
	}

	var chowned []string
	origEUID, origStat, origFchown := geteuidFn, statOwnerFn, fchownFD
	t.Cleanup(func() { geteuidFn, statOwnerFn, fchownFD = origEUID, origStat, origFchown })
	geteuidFn = func() int { return 0 }
	statOwnerFn = func(p string, _ *unix.Stat_t) (uint32, uint32) {
		if filepath.Base(p) == LockFileName {
			return 0, 0
		}
		return 1000, 1000
	}
	fchownFD = func(_ int, _, _ int, p string) error {
		chowned = append(chowned, p)
		return nil
	}

	lock, err := acquireStateLock(context.Background(), home, 0)
	if lock != nil {
		lock.Unlock()
	}
	if !errors.Is(err, ErrHardLinkRefused) {
		t.Fatalf("expected ErrHardLinkRefused for hard-linked state.lock, got %v", err)
	}
	if len(chowned) != 0 {
		t.Fatalf("expected zero fchown calls on hard-linked state.lock, got %v", chowned)
	}
}

// TestAuditRegression_StateHardlinkAndRootOwnedRefused pins security audit
// finding M-2: when running as root (euid == 0), readStateFile must refuse both
// a hard-linked state.json (ErrHardLinkRefused) and a single-link root-owned
// state.json when homeUID != 0 (privatefs.ErrNotPrivate).
func TestAuditRegression_StateHardlinkAndRootOwnedRefused(t *testing.T) {
	t.Run("hard-linked root JSON refused", func(t *testing.T) {
		home := t.TempDir()
		sys := t.TempDir()
		victim := filepath.Join(sys, "adc.json")
		if err := os.WriteFile(victim, []byte(`{"private_key":"-----BEGIN SECRET-----","artifacts":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(StateDir(home), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(victim, StatePath(home)); err != nil {
			t.Fatal(err)
		}

		origEUID, origStat, origFchown := geteuidFn, statOwnerFn, fchownFD
		t.Cleanup(func() { geteuidFn, statOwnerFn, fchownFD = origEUID, origStat, origFchown })
		geteuidFn = func() int { return 0 }
		statOwnerFn = func(p string, _ *unix.Stat_t) (uint32, uint32) {
			if filepath.Base(p) == StateFileName {
				return 0, 0
			}
			return 1000, 1000
		}
		fchownFD = func(_ int, _, _ int, _ string) error { return nil }

		err := WithLockedState(context.Background(), home, 0, func(st *State) (bool, error) {
			return true, nil
		})
		if !errors.Is(err, ErrHardLinkRefused) {
			t.Fatalf("expected ErrHardLinkRefused for hard-linked state.json, got %v", err)
		}
	})

	t.Run("single-link root-owned state.json refused when home owner is non-root", func(t *testing.T) {
		home := t.TempDir()
		if err := os.MkdirAll(StateDir(home), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(StatePath(home), []byte(`{"private_key":"-----BEGIN SECRET-----","artifacts":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}

		origEUID, origStat := geteuidFn, statOwnerFn
		t.Cleanup(func() { geteuidFn, statOwnerFn = origEUID, origStat })
		geteuidFn = func() int { return 0 }
		statOwnerFn = func(p string, _ *unix.Stat_t) (uint32, uint32) {
			if filepath.Base(p) == StateFileName {
				return 0, 0
			}
			return 1000, 1000
		}

		_, _, err := LoadState(home)
		if !errors.Is(err, privatefs.ErrNotPrivate) {
			t.Fatalf("expected ErrNotPrivate for root-owned state.json under non-root home, got %v", err)
		}
	})
}

// TestAuditRegression_RootArtifactOpenRefusesForeignOwner pins security audit
// finding L-1 (rename variant): when running as root (euid == 0), a single-link
// artifact owned by uid 0 (or any non-home UID) renamed into the harness
// directory must be refused with privatefs.ErrNotPrivate.
func TestAuditRegression_RootArtifactOpenRefusesForeignOwner(t *testing.T) {
	home := t.TempDir()
	projDir := filepath.Join(home, ".claude", "projects", "-workspace")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rel := ".claude/projects/-workspace/renamed-root-secret.jsonl"
	artPath := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.WriteFile(artPath, []byte("{\"root_secret\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	origEUID, origStat := geteuidFn, statOwnerFn
	t.Cleanup(func() { geteuidFn, statOwnerFn = origEUID, origStat })
	geteuidFn = func() int { return 0 }
	statOwnerFn = func(p string, _ *unix.Stat_t) (uint32, uint32) {
		if filepath.Base(p) == "renamed-root-secret.jsonl" {
			return 0, 0 // single-link root-owned file renamed into agent dir
		}
		return 1000, 1000
	}

	f, _, err := openArtifactNoFollow(home, rel)
	if f != nil {
		_ = f.Close()
	}
	if !errors.Is(err, privatefs.ErrNotPrivate) {
		t.Fatalf("expected ErrNotPrivate for root-owned artifact under non-root home, got %v", err)
	}
}

// TestAuditRegression_StateFileSizeCap pins security audit finding L-2:
// LoadState fails closed with ErrStateTooLarge when state.json exceeds
// MaxStateFileBytes.
func TestAuditRegression_StateFileSizeCap(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(StateDir(home), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(StatePath(home), os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxStateFileBytes + 1); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	_, _, err = LoadState(home)
	if !errors.Is(err, ErrStateTooLarge) {
		t.Fatalf("expected ErrStateTooLarge for oversized state.json, got %v", err)
	}
}

// TestOpenTmpFileNoFollow_RefusesSymlinkHardLinkAndWrongOwner verifies every
// root temp-file safety guard in openTmpFileNoFollow:
//  1. symlink swap (O_NOFOLLOW -> privatefs.ErrReparsePoint),
//  2. hard link with nlink > 1 (ErrHardLinkRefused),
//  3. wrong owner UID (privatefs.ErrNotPrivate),
//  4. non-regular file (FIFO).
//
// Runs with real UID 65534 vs 0 under sudo, and via geteuidFn/statOwnerFn
// seams when non-root, so removing any single guard fails in both modes.
func TestOpenTmpFileNoFollow_RefusesSymlinkHardLinkAndWrongOwner(t *testing.T) {
	home := t.TempDir()
	realRoot := os.Geteuid() == 0

	const homeUID, homeGID = 65534, 65534
	if realRoot {
		if err := os.Chmod(home, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(home, homeUID, homeGID); err != nil {
			t.Fatal(err)
		}
	} else {
		origEUID, origStat, origFchown := geteuidFn, statOwnerFn, fchownFD
		t.Cleanup(func() { geteuidFn, statOwnerFn, fchownFD = origEUID, origStat, origFchown })
		geteuidFn = func() int { return 0 }
		fchownFD = func(_ int, _, _ int, _ string) error { return nil }
		statOwnerFn = func(p string, _ *unix.Stat_t) (uint32, uint32) {
			if filepath.Base(p) == "wrong-owner.db" {
				return 0, 0
			}
			return homeUID, homeGID
		}
	}

	tmpDir, err := ensureTmpDir(home)
	if err != nil {
		t.Fatalf("ensureTmpDir: %v", err)
	}

	// Target file outside tmp/ (simulating a root-owned sensitive file).
	secretPath := filepath.Join(t.TempDir(), "root-secret")
	if err := os.WriteFile(secretPath, []byte("TOP_SECRET_DATA"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink swap -> must be refused by O_NOFOLLOW.
	symName := "symlink-swap.db"
	if err := os.Symlink(secretPath, filepath.Join(tmpDir, symName)); err != nil {
		t.Fatal(err)
	}
	if f, _, oerr := openTmpFileNoFollow(home, symName); oerr == nil {
		_ = f.Close()
		t.Fatalf("expected symlink temp file to be refused")
	} else if !errors.Is(oerr, privatefs.ErrReparsePoint) {
		t.Fatalf("expected ErrReparsePoint for symlink temp file, got %v", oerr)
	}

	// 2. Hard link (nlink == 2) -> must be refused by Nlink == 1 check.
	hlTarget := filepath.Join(home, "hl-outside.db")
	if err := os.WriteFile(hlTarget, []byte("hardlink-target"), 0o600); err != nil {
		t.Fatal(err)
	}
	if realRoot {
		if err := os.Chown(hlTarget, homeUID, homeGID); err != nil {
			t.Fatal(err)
		}
	}
	hlName := "hardlink-swap.db"
	if err := os.Link(hlTarget, filepath.Join(tmpDir, hlName)); err != nil {
		t.Fatal(err)
	}
	if f, _, oerr := openTmpFileNoFollow(home, hlName); oerr == nil {
		_ = f.Close()
		t.Fatalf("expected hard-linked temp file (nlink=2) to be refused")
	} else if !errors.Is(oerr, ErrHardLinkRefused) {
		t.Fatalf("expected ErrHardLinkRefused for hard-linked temp file, got %v", oerr)
	}

	// 3. Wrong owner (UID 0 while home is owned by homeUID) -> must be refused by checkOwnerUID.
	wrongOwnerName := "wrong-owner.db"
	wrongOwnerPath := filepath.Join(tmpDir, wrongOwnerName)
	if err := os.WriteFile(wrongOwnerPath, []byte("wrong-owner-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if realRoot {
		if err := os.Chown(wrongOwnerPath, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	if f, _, oerr := openTmpFileNoFollow(home, wrongOwnerName); oerr == nil {
		_ = f.Close()
		t.Fatalf("expected wrong-owner temp file to be refused")
	} else if !errors.Is(oerr, privatefs.ErrNotPrivate) {
		t.Fatalf("expected ErrNotPrivate for wrong-owner temp file, got %v", oerr)
	}

	// 4. Non-regular file (FIFO) -> must be refused by S_IFREG check.
	fifoName := "fifo-swap.db"
	fifoPath := filepath.Join(tmpDir, fifoName)
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if realRoot {
		if err := os.Chown(fifoPath, homeUID, homeGID); err != nil {
			t.Fatal(err)
		}
	}
	if f, _, oerr := openTmpFileNoFollow(home, fifoName); oerr == nil {
		_ = f.Close()
		t.Fatalf("expected FIFO temp file to be refused")
	} else if !strings.Contains(oerr.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file error for FIFO, got %v", oerr)
	}
}
