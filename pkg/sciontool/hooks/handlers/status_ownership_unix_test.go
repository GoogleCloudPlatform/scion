//go:build unix

/*
Copyright 2026 The Scion Authors.
*/

package handlers

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	state "github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/stretchr/testify/require"
)

func TestStatusHandler_ChownsTempFdBeforeRenameWhenRoot(t *testing.T) {
	home := t.TempDir()
	statusPath := filepath.Join(home, "agent-info.json")

	var chownCalls []struct{ uid, gid int }
	var existedAtChown bool
	var modeAtChown os.FileMode
	restore := SetStatusChownForTest(
		func() int { return 0 },
		func(fd, uid, gid int) error {
			if _, err := os.Lstat(statusPath); err == nil {
				existedAtChown = true
			}
			var st syscall.Stat_t
			if err := syscall.Fstat(fd, &st); err != nil {
				return err
			}
			modeAtChown = os.FileMode(st.Mode) & 0o777
			chownCalls = append(chownCalls, struct{ uid, gid int }{uid, gid})
			return nil
		},
	)
	t.Cleanup(restore)

	h := &StatusHandler{
		StatusPath: statusPath,
		OwnerUID:   1000,
		OwnerGID:   1001,
	}
	require.NoError(t, h.UpdatePhase(state.PhaseRunning, state.ActivityIdle, ""))

	require.Len(t, chownCalls, 1)
	require.Equal(t, 1000, chownCalls[0].uid)
	require.Equal(t, 1001, chownCalls[0].gid)
	require.False(t, existedAtChown, "fchown must run on the temp fd strictly before RenameAt publishes agent-info.json")
	require.Equal(t, os.FileMode(0o644), modeAtChown)

	fi, err := os.Lstat(statusPath)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), fi.Mode().Perm())
}

func TestStatusHandler_SkipsFchownWhenNonRootOrZeroOwner(t *testing.T) {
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
			called := false
			restore := SetStatusChownForTest(
				func() int { return tc.euid },
				func(fd, uid, gid int) error {
					called = true
					return nil
				},
			)
			t.Cleanup(restore)

			statusPath := filepath.Join(t.TempDir(), "agent-info.json")
			h := &StatusHandler{
				StatusPath: statusPath,
				OwnerUID:   tc.ownerUID,
				OwnerGID:   tc.ownerGID,
			}
			require.NoError(t, h.UpdatePhase(state.PhaseStarting, "", ""))
			require.False(t, called, "fchown should not be called for %s", tc.name)
		})
	}
}

func TestStatusHandler_PropagatesFchownErrorWithoutPublishing(t *testing.T) {
	home := t.TempDir()
	statusPath := filepath.Join(home, "agent-info.json")

	restore := SetStatusChownForTest(
		func() int { return 0 },
		func(fd, uid, gid int) error {
			return errors.New("injected fchown failure")
		},
	)
	t.Cleanup(restore)

	h := &StatusHandler{
		StatusPath: statusPath,
		OwnerUID:   1000,
		OwnerGID:   1001,
	}
	err := h.UpdatePhase(state.PhaseRunning, state.ActivityIdle, "")
	require.Error(t, err)
	require.Contains(t, err.Error(), "injected fchown failure")

	_, statErr := os.Lstat(statusPath)
	require.True(t, os.IsNotExist(statErr), "agent-info.json must not be published when fchown fails")

	entries, readErr := os.ReadDir(home)
	require.NoError(t, readErr)
	for _, e := range entries {
		if e.Name() != "agent-info.json.lock" {
			t.Errorf("unexpected leftover temp file %q after fchown failure", e.Name())
		}
	}
}

func TestStatusHandler_SymlinkAtLeafReplacedWithoutChowningTarget(t *testing.T) {
	home := t.TempDir()
	privTarget := filepath.Join(t.TempDir(), "target")
	require.NoError(t, os.WriteFile(privTarget, []byte("untouched"), 0o600))

	targetFi, err := os.Lstat(privTarget)
	require.NoError(t, err)
	targetIno := targetFi.Sys().(*syscall.Stat_t).Ino

	statusPath := filepath.Join(home, "agent-info.json")
	require.NoError(t, os.Symlink(privTarget, statusPath))

	var chownedIno uint64
	restore := SetStatusChownForTest(
		func() int { return 0 },
		func(fd, uid, gid int) error {
			var st syscall.Stat_t
			if err := syscall.Fstat(fd, &st); err != nil {
				return err
			}
			chownedIno = st.Ino
			return nil
		},
	)
	t.Cleanup(restore)

	h := &StatusHandler{
		StatusPath: statusPath,
		OwnerUID:   1000,
		OwnerGID:   1001,
	}
	require.NoError(t, h.UpdatePhase(state.PhaseRunning, state.ActivityThinking, ""))
	require.NotZero(t, chownedIno)
	require.NotEqual(t, targetIno, chownedIno, "fchown must operate on the new temp file inode, never the symlink target")

	gotTarget, err := os.ReadFile(privTarget)
	require.NoError(t, err)
	require.Equal(t, "untouched", string(gotTarget))

	leafFi, err := os.Lstat(statusPath)
	require.NoError(t, err)
	require.True(t, leafFi.Mode().IsRegular())
}

func TestStatusHandler_SymlinkInParentRefusedBeforeChown(t *testing.T) {
	realDir := filepath.Join(t.TempDir(), "real")
	require.NoError(t, os.Mkdir(realDir, 0o755))
	linkDir := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(realDir, linkDir))

	called := false
	restore := SetStatusChownForTest(
		func() int { return 0 },
		func(fd, uid, gid int) error {
			called = true
			return nil
		},
	)
	t.Cleanup(restore)

	h := &StatusHandler{
		StatusPath: filepath.Join(linkDir, "agent-info.json"),
		OwnerUID:   1000,
		OwnerGID:   1001,
	}
	err := h.UpdatePhase(state.PhaseRunning, state.ActivityIdle, "")
	require.Error(t, err)
	require.False(t, called, "fchown must not be called when parent path contains a symlink")

	_, statErr := os.Lstat(filepath.Join(realDir, "agent-info.json"))
	require.True(t, os.IsNotExist(statErr), "agent-info.json must not be created through a symlinked parent")
	_, lockStatErr := os.Lstat(filepath.Join(realDir, "agent-info.json.lock"))
	require.True(t, os.IsNotExist(lockStatErr), "agent-info.json.lock must not be created through a symlinked parent")
}

// TestStatusHandler_RealRootOwnershipAndSymlinkSafety exercises real kernel
// fchown when running as root (uid 0): agent-info.json and its sibling lock
// file are owned by OwnerUID:OwnerGID with mode 0644, pre-existing root-owned
// files are healed on restart, and a workload-planted symlink to a root-owned
// target is atomically replaced without modifying or chowning the target.
func TestStatusHandler_RealRootOwnershipAndSymlinkSafety(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root (run targeted binary under sudo -n)")
	}
	const wantUID, wantGID = 1002, 1003

	t.Run("new agent-info.json and lock file owned by target user", func(t *testing.T) {
		home := t.TempDir()
		require.NoError(t, os.Chown(home, wantUID, wantGID))

		statusPath := filepath.Join(home, "agent-info.json")
		h := &StatusHandler{
			StatusPath: statusPath,
			OwnerUID:   wantUID,
			OwnerGID:   wantGID,
		}
		require.NoError(t, h.UpdatePhase(state.PhaseRunning, state.ActivityIdle, ""))

		for _, p := range []string{statusPath, statusPath + ".lock"} {
			fi, err := os.Lstat(p)
			require.NoError(t, err, "lstat %s", p)
			st := fi.Sys().(*syscall.Stat_t)
			if int(st.Uid) != wantUID || int(st.Gid) != wantGID {
				t.Errorf("%s owner = %d:%d, want %d:%d", filepath.Base(p), st.Uid, st.Gid, wantUID, wantGID)
			}
			if fi.Mode().Perm()&0o002 != 0 {
				t.Errorf("%s mode %04o must not be world-writable", filepath.Base(p), fi.Mode().Perm())
			}
		}
		fi, err := os.Lstat(statusPath)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o644), fi.Mode().Perm())
	})

	t.Run("restart heals pre-existing root-owned agent-info.json and lock", func(t *testing.T) {
		home := t.TempDir()
		require.NoError(t, os.Chown(home, wantUID, wantGID))

		statusPath := filepath.Join(home, "agent-info.json")
		require.NoError(t, os.WriteFile(statusPath, []byte(`{"phase":"stopped"}`), 0o644))
		require.NoError(t, os.WriteFile(statusPath+".lock", nil, 0o644))

		h := &StatusHandler{
			StatusPath: statusPath,
			OwnerUID:   wantUID,
			OwnerGID:   wantGID,
		}
		require.NoError(t, h.UpdatePhase(state.PhaseStarting, "", ""))

		for _, p := range []string{statusPath, statusPath + ".lock"} {
			fi, err := os.Lstat(p)
			require.NoError(t, err)
			st := fi.Sys().(*syscall.Stat_t)
			if int(st.Uid) != wantUID || int(st.Gid) != wantGID {
				t.Errorf("restarted %s owner = %d:%d, want %d:%d", filepath.Base(p), st.Uid, st.Gid, wantUID, wantGID)
			}
		}
	})

	t.Run("symlink to privileged target replaced without modifying or chowning target", func(t *testing.T) {
		home := t.TempDir()
		require.NoError(t, os.Chown(home, wantUID, wantGID))

		privDir := t.TempDir()
		privTarget := filepath.Join(privDir, "root-secret")
		require.NoError(t, os.WriteFile(privTarget, []byte("untouched"), 0o600))

		statusPath := filepath.Join(home, "agent-info.json")
		require.NoError(t, os.Symlink(privTarget, statusPath))

		h := &StatusHandler{
			StatusPath: statusPath,
			OwnerUID:   wantUID,
			OwnerGID:   wantGID,
		}
		require.NoError(t, h.UpdatePhase(state.PhaseRunning, state.ActivityThinking, ""))

		// Target must remain untouched, mode 0600, owned by 0:0.
		targetInfo, err := os.Lstat(privTarget)
		require.NoError(t, err)
		targetSt := targetInfo.Sys().(*syscall.Stat_t)
		require.Equal(t, uint32(0), targetSt.Uid)
		require.Equal(t, uint32(0), targetSt.Gid)
		require.Equal(t, os.FileMode(0o600), targetInfo.Mode().Perm())
		targetBytes, err := os.ReadFile(privTarget)
		require.NoError(t, err)
		require.Equal(t, "untouched", string(targetBytes))

		// Leaf must now be a regular file owned by wantUID:wantGID.
		leafInfo, err := os.Lstat(statusPath)
		require.NoError(t, err)
		require.True(t, leafInfo.Mode().IsRegular(), "symlink should be atomically replaced with regular file")
		leafSt := leafInfo.Sys().(*syscall.Stat_t)
		require.Equal(t, uint32(wantUID), leafSt.Uid)
		require.Equal(t, uint32(wantGID), leafSt.Gid)
	})
}
