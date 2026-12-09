//go:build unix

/*
Copyright 2026 The Scion Authors.
*/

package agentinfolock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func withLockChownSeams(t *testing.T, geteuid func() int, fchown func(fd, uid, gid int) error) {
	t.Helper()
	origEuid, origChown := lockGeteuid, lockFchown
	if geteuid != nil {
		lockGeteuid = geteuid
	}
	if fchown != nil {
		lockFchown = fchown
	}
	t.Cleanup(func() {
		lockGeteuid, lockFchown = origEuid, origChown
	})
}

func TestUpdate_FchownNewLockFileWhenRoot(t *testing.T) {
	info := filepath.Join(t.TempDir(), "agent-info.json")
	var calls []struct{ uid, gid int }
	var fdWasRegular bool
	withLockChownSeams(t,
		func() int { return 0 },
		func(fd, uid, gid int) error {
			var st unix.Stat_t
			if err := unix.Fstat(fd, &st); err != nil {
				t.Errorf("Fstat(fd) inside fchown: %v", err)
			} else {
				fdWasRegular = st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink == 1
			}
			calls = append(calls, struct{ uid, gid int }{uid, gid})
			return nil
		},
	)

	var warn logSink
	if err := Update(info, Options{NoFollowParent: true, OwnerUID: 1000, OwnerGID: 1001, Warnf: warn.logf}, func() error {
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if warn.joined() != "" {
		t.Fatalf("unexpected warning: %s", warn.joined())
	}
	if len(calls) != 1 || calls[0].uid != 1000 || calls[0].gid != 1001 {
		t.Fatalf("fchown calls = %+v, want [{uid:1000 gid:1001}]", calls)
	}
	if !fdWasRegular {
		t.Fatalf("fchown fd was not a single-link regular file")
	}
}

func TestUpdate_SkipsFchownWhenNonRootOrZeroOwner(t *testing.T) {
	cases := []struct {
		name     string
		euid     int
		ownerUID int
		ownerGID int
	}{
		{name: "non-root caller", euid: 1000, ownerUID: 1000, ownerGID: 1001},
		{name: "root with zero owner", euid: 0, ownerUID: 0, ownerGID: 1001},
		{name: "root with negative owner", euid: 0, ownerUID: -1, ownerGID: 1001},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := filepath.Join(t.TempDir(), "agent-info.json")
			called := false
			withLockChownSeams(t,
				func() int { return tc.euid },
				func(fd, uid, gid int) error {
					called = true
					return nil
				},
			)
			if err := Update(info, Options{NoFollowParent: true, OwnerUID: tc.ownerUID, OwnerGID: tc.ownerGID}, func() error {
				return nil
			}); err != nil {
				t.Fatalf("Update: %v", err)
			}
			if called {
				t.Fatalf("fchown should not be called for %s", tc.name)
			}
		})
	}
}

func TestUpdate_SkipsFchownForExistingNonRootLockFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires non-root test runner so pre-existing lock file has st.Uid != 0")
	}
	info := filepath.Join(t.TempDir(), "agent-info.json")
	if err := os.WriteFile(LockPath(info), nil, 0o644); err != nil {
		t.Fatalf("seed existing non-root lock file: %v", err)
	}

	called := false
	withLockChownSeams(t,
		func() int { return 0 },
		func(fd, uid, gid int) error {
			called = true
			return nil
		},
	)
	if err := Update(info, Options{NoFollowParent: true, OwnerUID: 1000, OwnerGID: 1001}, func() error {
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if called {
		t.Fatalf("fchown should not be called for an existing non-root lock file")
	}
}

func TestUpdate_FchownErrorFallsBackToUnlockedAndWarns(t *testing.T) {
	info := filepath.Join(t.TempDir(), "agent-info.json")
	withLockChownSeams(t,
		func() int { return 0 },
		func(fd, uid, gid int) error {
			return unix.EPERM
		},
	)
	var warn logSink
	ran := false
	if err := Update(info, Options{NoFollowParent: true, OwnerUID: 1000, OwnerGID: 1001, Warnf: warn.logf}, func() error {
		ran = true
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !ran {
		t.Fatalf("rmw did not run after fchown error fallback")
	}
	if !strings.Contains(warn.joined(), problemCannotOpen) {
		t.Fatalf("expected warning containing %q, got %q", problemCannotOpen, warn.joined())
	}
	if _, err := os.Lstat(LockPath(info)); !os.IsNotExist(err) {
		t.Fatalf("expected newly created lock file to be unlinked after fchown error, lstat err = %v", err)
	}
}

func TestUpdate_FchownErrorUnlinkDoesNotFollowSwappedSymlink(t *testing.T) {
	dir := t.TempDir()
	outsideDir := t.TempDir()
	outsideTarget := filepath.Join(outsideDir, "keep")
	if err := os.WriteFile(outsideTarget, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	info := filepath.Join(dir, "agent-info.json")
	lockPath := LockPath(info)
	withLockChownSeams(t,
		func() int { return 0 },
		func(fd, uid, gid int) error {
			// Simulate the workload swapping the lock leaf to a symlink to an
			// outside file between O_CREAT|O_EXCL and the error-path Unlinkat.
			if err := os.Remove(lockPath); err != nil {
				t.Errorf("remove lockPath inside fchown seam: %v", err)
			}
			if err := os.Symlink(outsideTarget, lockPath); err != nil {
				t.Errorf("symlink lockPath inside fchown seam: %v", err)
			}
			return unix.EPERM
		},
	)
	var warn logSink
	if err := Update(info, Options{NoFollowParent: true, OwnerUID: 1000, OwnerGID: 1001, Warnf: warn.logf}, func() error {
		return nil
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected swapped symlink leaf to be unlinked, lstat err = %v", err)
	}
	got, err := os.ReadFile(outsideTarget)
	if err != nil {
		t.Fatalf("outside target must not be removed when leaf is swapped to symlink: %v", err)
	}
	if string(got) != "keep" {
		t.Fatalf("outside target content = %q, want %q", got, "keep")
	}
}

func TestUpdate_SymlinkAndHardlinkNeverFchowned(t *testing.T) {
	t.Run("symlink at lock leaf", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		info := filepath.Join(dir, "agent-info.json")
		if err := os.Symlink(target, LockPath(info)); err != nil {
			t.Fatal(err)
		}
		called := false
		withLockChownSeams(t, func() int { return 0 }, func(fd, uid, gid int) error {
			called = true
			return errors.New("must not be called")
		})
		var warn logSink
		if err := Update(info, Options{NoFollowParent: true, OwnerUID: 1000, OwnerGID: 1001, Warnf: warn.logf}, func() error {
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if called {
			t.Fatalf("fchown must never be called on a symlink lock leaf")
		}
	})

	t.Run("hardlink at lock leaf", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		info := filepath.Join(dir, "agent-info.json")
		if err := os.Link(target, LockPath(info)); err != nil {
			t.Fatal(err)
		}
		called := false
		withLockChownSeams(t, func() int { return 0 }, func(fd, uid, gid int) error {
			called = true
			return errors.New("must not be called")
		})
		var warn logSink
		if err := Update(info, Options{NoFollowParent: true, OwnerUID: 1000, OwnerGID: 1001, Warnf: warn.logf}, func() error {
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if called {
			t.Fatalf("fchown must never be called on a hardlinked lock leaf")
		}
		if !strings.Contains(warn.joined(), problemNotRegular) {
			t.Fatalf("expected warning containing %q for hardlinked lock leaf, got %q", problemNotRegular, warn.joined())
		}
	})

	t.Run("symlink in parent dir", func(t *testing.T) {
		realDir := filepath.Join(t.TempDir(), "real")
		if err := os.Mkdir(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		linkDir := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		info := filepath.Join(linkDir, "agent-info.json")
		called := false
		withLockChownSeams(t, func() int { return 0 }, func(fd, uid, gid int) error {
			called = true
			return errors.New("must not be called")
		})
		var warn logSink
		if err := Update(info, Options{NoFollowParent: true, OwnerUID: 1000, OwnerGID: 1001, Warnf: warn.logf}, func() error {
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if called {
			t.Fatalf("fchown must never be called when parent path has symlink")
		}
	})
}

// TestUpdate_RealRootChownsLockFileToTargetOwner exercises real kernel fchown
// when running as root (uid 0): creating a new lock file and healing a
// pre-existing root-owned lock file both leave agent-info.json.lock owned by
// OwnerUID:OwnerGID, while a hardlinked root-owned file is refused and left
// untouched.
func TestUpdate_RealRootChownsLockFileToTargetOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root (run targeted binary under sudo -n)")
	}
	const wantUID, wantGID = 1002, 1003

	t.Run("new lock file chowned to target owner", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chown(dir, wantUID, wantGID); err != nil {
			t.Fatalf("chown temp dir: %v", err)
		}
		info := filepath.Join(dir, "agent-info.json")
		if err := Update(info, Options{NoFollowParent: true, OwnerUID: wantUID, OwnerGID: wantGID}, func() error {
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		fi, err := os.Lstat(LockPath(info))
		if err != nil {
			t.Fatalf("Lstat lock file: %v", err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if int(st.Uid) != wantUID || int(st.Gid) != wantGID {
			t.Fatalf("lock file owner = %d:%d, want %d:%d", st.Uid, st.Gid, wantUID, wantGID)
		}
		if fi.Mode().Perm()&0o002 != 0 {
			t.Fatalf("lock file mode %04o must not be world-writable", fi.Mode().Perm())
		}
	})

	t.Run("pre-existing root-owned lock file healed on restart", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chown(dir, wantUID, wantGID); err != nil {
			t.Fatalf("chown temp dir: %v", err)
		}
		info := filepath.Join(dir, "agent-info.json")
		lockPath := LockPath(info)
		if err := os.WriteFile(lockPath, nil, 0o644); err != nil {
			t.Fatalf("seed root-owned lock file: %v", err)
		}
		if err := Update(info, Options{NoFollowParent: true, OwnerUID: wantUID, OwnerGID: wantGID}, func() error {
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		fi, err := os.Lstat(lockPath)
		if err != nil {
			t.Fatalf("Lstat lock file: %v", err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if int(st.Uid) != wantUID || int(st.Gid) != wantGID {
			t.Fatalf("healed lock file owner = %d:%d, want %d:%d", st.Uid, st.Gid, wantUID, wantGID)
		}
	})

	t.Run("hardlink to root-owned file refused and never chowned", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chown(dir, wantUID, wantGID); err != nil {
			t.Fatalf("chown temp dir: %v", err)
		}
		target := filepath.Join(t.TempDir(), "privileged-target")
		if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write target: %v", err)
		}
		info := filepath.Join(dir, "agent-info.json")
		if err := os.Link(target, LockPath(info)); err != nil {
			t.Fatalf("hardlink: %v", err)
		}
		var warn logSink
		if err := Update(info, Options{NoFollowParent: true, OwnerUID: wantUID, OwnerGID: wantGID, Warnf: warn.logf}, func() error {
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		fi, err := os.Lstat(target)
		if err != nil {
			t.Fatalf("Lstat target: %v", err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if st.Uid != 0 || st.Gid != 0 {
			t.Fatalf("hardlinked target owner changed to %d:%d, want 0:0", st.Uid, st.Gid)
		}
	})

	t.Run("fchown failure on newly created lock file unlinks it", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chown(dir, wantUID, wantGID); err != nil {
			t.Fatalf("chown temp dir: %v", err)
		}
		info := filepath.Join(dir, "agent-info.json")
		withLockChownSeams(t, nil, func(fd, uid, gid int) error {
			return unix.EPERM
		})
		var warn logSink
		if err := Update(info, Options{NoFollowParent: true, OwnerUID: wantUID, OwnerGID: wantGID, Warnf: warn.logf}, func() error {
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if _, err := os.Lstat(LockPath(info)); !os.IsNotExist(err) {
			t.Fatalf("expected newly created root-owned lock file to be unlinked on fchown error, lstat err = %v", err)
		}
	})

	t.Run("fchown failure on pre-existing root-owned lock file does not unlink it", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chown(dir, wantUID, wantGID); err != nil {
			t.Fatalf("chown temp dir: %v", err)
		}
		info := filepath.Join(dir, "agent-info.json")
		lockPath := LockPath(info)
		if err := os.WriteFile(lockPath, nil, 0o644); err != nil {
			t.Fatalf("seed root-owned lock file: %v", err)
		}
		origFI, err := os.Lstat(lockPath)
		if err != nil {
			t.Fatalf("Lstat seeded lock file: %v", err)
		}
		origIno := origFI.Sys().(*syscall.Stat_t).Ino
		withLockChownSeams(t, nil, func(fd, uid, gid int) error {
			return unix.EPERM
		})
		var warn logSink
		if err := Update(info, Options{NoFollowParent: true, OwnerUID: wantUID, OwnerGID: wantGID, Warnf: warn.logf}, func() error {
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		afterFI, err := os.Lstat(lockPath)
		if err != nil {
			t.Fatalf("pre-existing lock file must not be unlinked on fchown error: %v", err)
		}
		if gotIno := afterFI.Sys().(*syscall.Stat_t).Ino; gotIno != origIno {
			t.Fatalf("pre-existing lock file inode changed from %d to %d", origIno, gotIno)
		}
	})

	t.Run("fchown failure with leaf swapped to symlink does not remove outside target", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chown(dir, wantUID, wantGID); err != nil {
			t.Fatalf("chown temp dir: %v", err)
		}
		outsideTarget := filepath.Join(t.TempDir(), "privileged-target")
		if err := os.WriteFile(outsideTarget, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write outside target: %v", err)
		}
		info := filepath.Join(dir, "agent-info.json")
		lockPath := LockPath(info)
		withLockChownSeams(t, nil, func(fd, uid, gid int) error {
			if err := os.Remove(lockPath); err != nil {
				t.Errorf("remove lockPath inside fchown seam: %v", err)
			}
			if err := os.Symlink(outsideTarget, lockPath); err != nil {
				t.Errorf("symlink lockPath inside fchown seam: %v", err)
			}
			return unix.EPERM
		})
		var warn logSink
		if err := Update(info, Options{NoFollowParent: true, OwnerUID: wantUID, OwnerGID: wantGID, Warnf: warn.logf}, func() error {
			return nil
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("expected swapped symlink leaf to be unlinked, lstat err = %v", err)
		}
		fi, err := os.Lstat(outsideTarget)
		if err != nil {
			t.Fatalf("outside target must not be removed: %v", err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if st.Uid != 0 || st.Gid != 0 || fi.Mode().Perm() != 0o600 {
			t.Fatalf("outside target metadata changed: owner=%d:%d mode=%04o, want 0:0 0600", st.Uid, st.Gid, fi.Mode().Perm())
		}
		got, err := os.ReadFile(outsideTarget)
		if err != nil || string(got) != "secret" {
			t.Fatalf("outside target content = %q (err=%v), want %q", got, err, "secret")
		}
	})
}
