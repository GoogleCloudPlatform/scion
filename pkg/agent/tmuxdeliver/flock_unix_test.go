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

package tmuxdeliver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadRegularFileBounded_RejectsHostileFiles(t *testing.T) {
	dir := t.TempDir()

	t.Run("FIFO fails fast without blocking", func(t *testing.T) {
		fifoPath := filepath.Join(dir, "pipe")
		if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		done := make(chan bool, 1)
		go func() {
			_, ok := ReadRegularFileBounded(fifoPath, 4096)
			done <- ok
		}()
		select {
		case ok := <-done:
			if ok {
				t.Fatal("readRegularFileBounded accepted a FIFO")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("readRegularFileBounded blocked on a FIFO")
		}
	})

	t.Run("symlink to /dev/zero fails fast", func(t *testing.T) {
		linkPath := filepath.Join(dir, "zero-link")
		if err := os.Symlink("/dev/zero", linkPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, ok := ReadRegularFileBounded(linkPath, 4096); ok {
			t.Fatal("readRegularFileBounded followed symlink to /dev/zero")
		}
	})

	t.Run("symlink to regular file is rejected", func(t *testing.T) {
		target := filepath.Join(dir, "real.txt")
		if err := os.WriteFile(target, []byte("secret"), 0o644); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(dir, "real-link")
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, ok := ReadRegularFileBounded(linkPath, 4096); ok {
			t.Fatal("readRegularFileBounded followed symlink to regular file")
		}
	})

	t.Run("oversize regular file is rejected", func(t *testing.T) {
		bigPath := filepath.Join(dir, "big.txt")
		if err := os.WriteFile(bigPath, []byte(strings.Repeat("a", 129)), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, ok := ReadRegularFileBounded(bigPath, 128); ok {
			t.Fatal("readRegularFileBounded accepted oversize file")
		}
	})

	t.Run("regular file within bound succeeds", func(t *testing.T) {
		okPath := filepath.Join(dir, "ok.txt")
		if err := os.WriteFile(okPath, []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		got, ok := ReadRegularFileBounded(okPath, 128)
		if !ok || got != "hello" {
			t.Fatalf("got (%q, %t), want (%q, true)", got, ok, "hello")
		}
	})
}

func TestDeliverLock_RespectsDeadline(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "deliver.lock")

	holder, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("holder flock: %v", err)
	}
	defer func() { _ = syscall.Flock(int(holder.Fd()), syscall.LOCK_UN) }()

	clk := newFakeClock(time.Unix(1700000000, 0))
	deadline := clk.Now().Add(200 * time.Millisecond)
	_, err = acquireDeliverLock(context.Background(), lockPath, 0, 0, deadline, clk.Now, clk.Sleep)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := clk.Now().Sub(time.Unix(1700000000, 0)); elapsed != 200*time.Millisecond {
		t.Fatalf("elapsed = %s, want 200ms", elapsed)
	}
}

func TestDeliverLockAndWriteFile_RootChownsToOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root privileges to test fchown")
	}
	dir := t.TempDir()
	const wantUID, wantGID = 1000, 1000

	lockPath := filepath.Join(dir, "deliver.lock")
	f, err := openDeliverLockFile(lockPath, wantUID, wantGID)
	if err != nil {
		t.Fatalf("openDeliverLockFile: %v", err)
	}
	_ = f.Close()
	fi, err := os.Lstat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != wantUID || st.Gid != wantGID {
		t.Fatalf("lock owner = %d:%d, want %d:%d", st.Uid, st.Gid, wantUID, wantGID)
	}

	memoPath := filepath.Join(dir, "ready-timedout")
	if err := writeFileNoFollow(memoPath, []byte("nonce=abcd\n"), 0o644, wantUID, wantGID); err != nil {
		t.Fatalf("writeFileNoFollow: %v", err)
	}
	fi, err = os.Lstat(memoPath)
	if err != nil {
		t.Fatal(err)
	}
	st, ok = fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != wantUID || st.Gid != wantGID {
		t.Fatalf("memo owner = %d:%d, want %d:%d", st.Uid, st.Gid, wantUID, wantGID)
	}
}
