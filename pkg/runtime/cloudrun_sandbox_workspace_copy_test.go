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

package runtime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

func TestCopyDirContents_RegularFilesAndSubdirs(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()

	if err := os.WriteFile(filepath.Join(src, "alpha.txt"), []byte("alpha"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "empty.txt"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "subdir", "nested.txt"), []byte("nested"), 0644); err != nil {
		t.Fatal(err)
	}
	// Pre-existing regular file at dst should be replaced cleanly.
	if err := os.WriteFile(filepath.Join(dst, "alpha.txt"), []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}

	if err := copyDirContents(src, dst); err != nil {
		t.Fatalf("copyDirContents() error = %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dst, "alpha.txt"))
	if err != nil {
		t.Fatalf("read copied alpha.txt: %v", err)
	}
	if string(got) != "alpha" {
		t.Errorf("alpha.txt = %q, want %q", string(got), "alpha")
	}

	emptyData, err := os.ReadFile(filepath.Join(dst, "empty.txt"))
	if err != nil {
		t.Fatalf("read copied empty.txt: %v", err)
	}
	if len(emptyData) != 0 {
		t.Errorf("empty.txt length = %d, want 0", len(emptyData))
	}

	if _, err := os.Lstat(filepath.Join(dst, "subdir")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected subdirectory to be skipped, got lstat err = %v", err)
	}
}

func TestCopyDirContents_RefusesSourceSymlink(t *testing.T) {
	t.Run("valid symlink", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		outside := filepath.Join(t.TempDir(), "external.txt")
		if err := os.WriteFile(outside, []byte("external-data"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(src, "link.txt")); err != nil {
			t.Fatal(err)
		}

		err := copyDirContents(src, dst)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrSymlink)
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "link.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected refused symlink not to be created at dst, got statErr = %v", statErr)
		}
	})

	t.Run("dangling symlink", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		if err := os.Symlink(filepath.Join(t.TempDir(), "does-not-exist"), filepath.Join(src, "dangling.txt")); err != nil {
			t.Fatal(err)
		}

		err := copyDirContents(src, dst)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrSymlink)
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "dangling.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected refused dangling symlink not to be created at dst, got statErr = %v", statErr)
		}
	})

	t.Run("symlinked source directory", func(t *testing.T) {
		realSrc := t.TempDir()
		if err := os.WriteFile(filepath.Join(realSrc, "a.txt"), []byte("a"), 0644); err != nil {
			t.Fatal(err)
		}
		srcLink := filepath.Join(t.TempDir(), "src-link")
		if err := os.Symlink(realSrc, srcLink); err != nil {
			t.Fatal(err)
		}
		dst := t.TempDir()

		err := copyDirContents(srcLink, dst)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrSymlink)
		}
	})
}

func TestCopyDirContents_RefusesDestinationSymlink(t *testing.T) {
	t.Run("valid destination symlink does not overwrite target", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		external := filepath.Join(t.TempDir(), "protected.txt")
		if err := os.WriteFile(external, []byte("original-content"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "target.txt"), []byte("new-content"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, filepath.Join(dst, "target.txt")); err != nil {
			t.Fatal(err)
		}

		err := copyDirContents(src, dst)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrSymlink)
		}
		got, readErr := os.ReadFile(external)
		if readErr != nil {
			t.Fatalf("read external file: %v", readErr)
		}
		if string(got) != "original-content" {
			t.Errorf("external file modified: got %q, want %q", string(got), "original-content")
		}
	})

	t.Run("dangling destination symlink does not create target", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		external := filepath.Join(t.TempDir(), "nonexistent.txt")
		if err := os.WriteFile(filepath.Join(src, "target.txt"), []byte("new-content"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, filepath.Join(dst, "target.txt")); err != nil {
			t.Fatal(err)
		}

		err := copyDirContents(src, dst)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrSymlink)
		}
		if _, statErr := os.Lstat(external); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected dangling target not to be created, got statErr = %v", statErr)
		}
	})

	t.Run("symlinked destination directory", func(t *testing.T) {
		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0644); err != nil {
			t.Fatal(err)
		}
		realDst := t.TempDir()
		dstLink := filepath.Join(t.TempDir(), "dst-link")
		if err := os.Symlink(realDst, dstLink); err != nil {
			t.Fatal(err)
		}

		err := copyDirContents(src, dstLink)
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrSymlink)
		}
		if _, statErr := os.Lstat(filepath.Join(realDst, "a.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected file not to be written through symlinked dst dir, got statErr = %v", statErr)
		}
	})
}

func TestCopyDirContents_RefusesHardLinks(t *testing.T) {
	t.Run("source hard link", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		external := filepath.Join(t.TempDir(), "peer.txt")
		if err := os.WriteFile(external, []byte("peer-data"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(external, filepath.Join(src, "linked.txt")); err != nil {
			t.Fatal(err)
		}

		err := copyDirContents(src, dst)
		if !errors.Is(err, scionfs.ErrHardLinked) {
			t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrHardLinked)
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "linked.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected hard-linked source file not to be copied, got statErr = %v", statErr)
		}
	})

	t.Run("destination hard link", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		external := filepath.Join(t.TempDir(), "peer.txt")
		if err := os.WriteFile(external, []byte("original-peer"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(external, filepath.Join(dst, "linked.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "linked.txt"), []byte("replacement"), 0644); err != nil {
			t.Fatal(err)
		}

		err := copyDirContents(src, dst)
		if !errors.Is(err, scionfs.ErrHardLinked) {
			t.Fatalf("copyDirContents() error = %v, want %v", err, scionfs.ErrHardLinked)
		}
		got, readErr := os.ReadFile(external)
		if readErr != nil {
			t.Fatalf("read external peer: %v", readErr)
		}
		if string(got) != "original-peer" {
			t.Errorf("external hard-linked peer modified: got %q, want %q", string(got), "original-peer")
		}
	})
}

func TestCopyDirContents_EnforcesPerFileByteLimit(t *testing.T) {
	const (
		maxFile  int64 = 64
		maxTotal int64 = 256
	)

	t.Run("within limit", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		payload := bytes.Repeat([]byte("a"), int(maxFile))
		if err := os.WriteFile(filepath.Join(src, "exact.bin"), payload, 0644); err != nil {
			t.Fatal(err)
		}

		if err := copyDirContentsWithLimits(src, dst, maxFile, maxTotal); err != nil {
			t.Fatalf("copyDirContentsWithLimits() error = %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dst, "exact.bin"))
		if err != nil {
			t.Fatalf("read copied file: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Errorf("copied payload mismatch: len=%d, want %d", len(got), len(payload))
		}
	})

	t.Run("exceeds per-file limit", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		payload := bytes.Repeat([]byte("b"), int(maxFile)+1)
		if err := os.WriteFile(filepath.Join(src, "oversize.bin"), payload, 0644); err != nil {
			t.Fatal(err)
		}

		err := copyDirContentsWithLimits(src, dst, maxFile, maxTotal)
		if !errors.Is(err, scionfs.ErrTooLarge) {
			t.Fatalf("copyDirContentsWithLimits() error = %v, want %v", err, scionfs.ErrTooLarge)
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "oversize.bin")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected oversize file not to be written to dst, got statErr = %v", statErr)
		}
	})
}

func TestCopyDirContents_EnforcesTotalByteLimit(t *testing.T) {
	const (
		maxFile  int64 = 64
		maxTotal int64 = 100
	)

	t.Run("within total limit", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "a.bin"), bytes.Repeat([]byte("a"), 50), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "b.bin"), bytes.Repeat([]byte("b"), 50), 0644); err != nil {
			t.Fatal(err)
		}

		if err := copyDirContentsWithLimits(src, dst, maxFile, maxTotal); err != nil {
			t.Fatalf("copyDirContentsWithLimits() error = %v", err)
		}
		for _, name := range []string{"a.bin", "b.bin"} {
			if _, err := os.Stat(filepath.Join(dst, name)); err != nil {
				t.Errorf("expected %s to be copied: %v", name, err)
			}
		}
	})

	t.Run("exceeds total limit", func(t *testing.T) {
		src := t.TempDir()
		dst := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "a.bin"), bytes.Repeat([]byte("a"), 60), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "b.bin"), bytes.Repeat([]byte("b"), 41), 0644); err != nil {
			t.Fatal(err)
		}

		err := copyDirContentsWithLimits(src, dst, maxFile, maxTotal)
		if !errors.Is(err, scionfs.ErrTooLarge) {
			t.Fatalf("copyDirContentsWithLimits() error = %v, want %v", err, scionfs.ErrTooLarge)
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "b.bin")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected file exceeding total limit not to be written, got statErr = %v", statErr)
		}
	})
}

func TestPrepareScionLayout_FailsClosedOnWorkspaceCopyRefusal(t *testing.T) {
	t.Run("source workspace symlink refused", func(t *testing.T) {
		rootDir := t.TempDir()
		srcWorkspace := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(srcWorkspace, "ref.txt")); err != nil {
			t.Fatal(err)
		}

		_, err := prepareScionLayout(context.Background(), rootDir, "test-agent", RunConfig{
			Workspace: srcWorkspace,
		})
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("prepareScionLayout() error = %v, want %v", err, scionfs.ErrSymlink)
		}
	})

	t.Run("destination workspace symlink refused without overwriting target", func(t *testing.T) {
		rootDir := t.TempDir()
		srcWorkspace := t.TempDir()
		if err := os.WriteFile(filepath.Join(srcWorkspace, "config.txt"), []byte("new"), 0644); err != nil {
			t.Fatal(err)
		}

		dstWorkspace := filepath.Join(rootDir, "agents", "test-agent", "workspace")
		if err := os.MkdirAll(dstWorkspace, 0755); err != nil {
			t.Fatal(err)
		}
		external := filepath.Join(t.TempDir(), "external.txt")
		if err := os.WriteFile(external, []byte("keep"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, filepath.Join(dstWorkspace, "config.txt")); err != nil {
			t.Fatal(err)
		}

		_, err := prepareScionLayout(context.Background(), rootDir, "test-agent", RunConfig{
			Workspace: srcWorkspace,
		})
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("prepareScionLayout() error = %v, want %v", err, scionfs.ErrSymlink)
		}
		got, readErr := os.ReadFile(external)
		if readErr != nil {
			t.Fatalf("read external file: %v", readErr)
		}
		if string(got) != "keep" {
			t.Errorf("external file modified: got %q, want %q", string(got), "keep")
		}
	})

	t.Run("symlinked workspace anchor refused", func(t *testing.T) {
		rootDir := t.TempDir()
		agentDir := filepath.Join(rootDir, "agents", "test-agent")
		if err := os.MkdirAll(agentDir, 0755); err != nil {
			t.Fatal(err)
		}
		outsideDir := t.TempDir()
		if err := os.Symlink(outsideDir, filepath.Join(agentDir, "workspace")); err != nil {
			t.Fatal(err)
		}

		_, err := prepareScionLayout(context.Background(), rootDir, "test-agent", RunConfig{})
		if !errors.Is(err, scionfs.ErrSymlink) {
			t.Fatalf("prepareScionLayout() error = %v, want %v", err, scionfs.ErrSymlink)
		}
	})

	t.Run("in-workspace shared dir does not follow symlinked .scion-volumes", func(t *testing.T) {
		rootDir := t.TempDir()
		dstWorkspace := filepath.Join(rootDir, "agents", "test-agent", "workspace")
		if err := os.MkdirAll(dstWorkspace, 0755); err != nil {
			t.Fatal(err)
		}
		outsideDir := t.TempDir()
		if err := os.Symlink(outsideDir, filepath.Join(dstWorkspace, ".scion-volumes")); err != nil {
			t.Fatal(err)
		}

		_, err := prepareScionLayout(context.Background(), rootDir, "test-agent", RunConfig{
			SharedDirs: []api.SharedDir{{Name: "scratch", InWorkspace: true}},
		})
		if err != nil {
			t.Fatalf("prepareScionLayout() unexpected error = %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(outsideDir, "scratch")); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected directory not to be created through symlinked .scion-volumes, got statErr = %v", statErr)
		}
	})

	t.Run("absent source workspace directory is non-fatal", func(t *testing.T) {
		rootDir := t.TempDir()
		absentWorkspace := filepath.Join(t.TempDir(), "not-created-yet")

		paths, err := prepareScionLayout(context.Background(), rootDir, "test-agent", RunConfig{
			Workspace: absentWorkspace,
		})
		if err != nil {
			t.Fatalf("prepareScionLayout() unexpected error for absent workspace = %v", err)
		}
		if _, statErr := os.Stat(paths.workspace); statErr != nil {
			t.Errorf("expected destination workspace dir to exist: %v", statErr)
		}
	})
}
