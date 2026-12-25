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

package cliupdate

import (
	"archive/tar"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEndToEnd_UpdateAndRollback(t *testing.T) {
	binDir := t.TempDir()
	targetPath := filepath.Join(binDir, "scion")
	require.NoError(t, os.WriteFile(targetPath, fakeShellBinary("v1.0.0"), 0o755))

	updateDir := filepath.Join(t.TempDir(), "update")
	assetName, err := AssetNameFor(runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)

	newBin := fakeShellBinary("v1.1.0")
	archiveBytes := buildTarGz(t, []struct {
		hdr  tar.Header
		body []byte
	}{
		{hdr: tar.Header{Name: "scion", Mode: 0o755}, body: newBin},
	})
	sumsBytes := []byte(sha256Hex(archiveBytes) + "  " + assetName + "\n")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/LATEST.json":
			_, _ = w.Write([]byte(`{"channels":{"stable":{"version":"v1.1.0","date":"2026-12-20"}}}`))
		case "/GoogleCloudPlatform/scion/releases/download/v1.1.0/SHA256SUMS":
			_, _ = w.Write(sumsBytes)
		case "/GoogleCloudPlatform/scion/releases/download/v1.1.0/" + assetName:
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	src := &GitHubSource{
		Repo:              DefaultGitHubRepo,
		ManifestURL:       srv.URL + "/LATEST.json",
		DownloadBaseURL:   srv.URL,
		AllowLoopbackHTTP: true,
	}
	cfg := &EffectiveConfig{
		Source:     SourceGitHub,
		Channel:    "stable",
		GitHubRepo: DefaultGitHubRepo,
	}

	// Dry-run must verify without modifying targetPath.
	dryRes, err := Run(context.Background(), UpdateOptions{
		CurrentVersion: "v1.0.0",
		Config:         cfg,
		Source:         src,
		UpdateDir:      updateDir,
		TargetPath:     targetPath,
		DryRun:         true,
		Yes:            true,
	})
	require.NoError(t, err)
	assert.Equal(t, "dry-run", dryRes.Action)
	assert.False(t, dryRes.Applied)
	assert.Equal(t, "sha256", dryRes.Verified)
	assert.False(t, dryRes.Signed)
	require.NoError(t, RunSelfCheck(context.Background(), targetPath, "v1.0.0"))

	// Real update replaces binary and records backup in state.json.
	res, err := Run(context.Background(), UpdateOptions{
		CurrentVersion: "v1.0.0",
		Config:         cfg,
		Source:         src,
		UpdateDir:      updateDir,
		TargetPath:     targetPath,
		Yes:            true,
	})
	require.NoError(t, err)
	assert.True(t, res.Applied)
	assert.Equal(t, "v1.1.0", res.TargetVersion)
	assert.Equal(t, "sha256", res.Verified)
	assert.False(t, res.Signed)
	require.NoError(t, RunSelfCheck(context.Background(), targetPath, "v1.1.0"))

	// Rollback restores v1.0.0.
	rbRes, err := Rollback(context.Background(), UpdateOptions{
		CurrentVersion: "v1.1.0",
		UpdateDir:      updateDir,
		TargetPath:     targetPath,
	})
	require.NoError(t, err)
	assert.True(t, rbRes.Applied)
	assert.Equal(t, "v1.0.0", rbRes.TargetVersion)
	require.NoError(t, RunSelfCheck(context.Background(), targetPath, "v1.0.0"))
}

func TestStaleOldBinaryGuardAndSafeCleanup_RefusesSymlink(t *testing.T) {
	// Regular .old file is removed cleanly.
	dir := t.TempDir()
	oldFile := filepath.Join(dir, "scion.exe.old")
	require.NoError(t, os.WriteFile(oldFile, []byte("old"), 0o600))
	require.NoError(t, CheckStaleOldBinaryGuard(oldFile))
	_, err := os.Stat(oldFile)
	assert.True(t, os.IsNotExist(err))

	// Symlink at .old is refused and target is untouched.
	victim := filepath.Join(t.TempDir(), "victim")
	require.NoError(t, os.WriteFile(victim, []byte("important"), 0o600))
	require.NoError(t, os.Symlink(victim, oldFile))
	err = CheckStaleOldBinaryGuard(oldFile)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink")
	got, rerr := os.ReadFile(victim)
	require.NoError(t, rerr)
	assert.Equal(t, "important", string(got))

	// RemoveDirSafe refuses directory containing a symlink.
	root := t.TempDir()
	sub := filepath.Join(root, "run-1")
	require.NoError(t, os.MkdirAll(sub, 0o700))
	require.NoError(t, os.Symlink(victim, filepath.Join(sub, "link")))
	err = RemoveDirSafe(root, sub)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink")
	got, rerr = os.ReadFile(victim)
	require.NoError(t, rerr)
	assert.Equal(t, "important", string(got))
}

func TestUnixRun_PostSwapSelfCheckFailureRollsBackCleanly(t *testing.T) {
	binDir := t.TempDir()
	targetPath := filepath.Join(binDir, "scion")
	require.NoError(t, os.WriteFile(targetPath, fakeShellBinary("v1.0.0"), 0o755))

	updateDir := filepath.Join(t.TempDir(), "update")
	assetName, err := AssetNameFor(runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)

	archiveBytes := buildTarGz(t, []struct {
		hdr  tar.Header
		body []byte
	}{
		{hdr: tar.Header{Name: "scion", Mode: 0o755}, body: fakeShellBinary("v1.1.0")},
	})
	src := &staticUpdateSource{
		rel: &ResolvedRelease{
			Source:    SourceGitHub,
			Origin:    "github",
			Tag:       "v1.1.0",
			Channel:   "stable",
			AssetName: assetName,
		},
		sums:    []byte(sha256Hex(archiveBytes) + "  " + assetName + "\n"),
		archive: archiveBytes,
	}

	_, err = Run(context.Background(), UpdateOptions{
		CurrentVersion: "v1.0.0",
		Config:         &EffectiveConfig{Source: SourceGitHub, Channel: "stable", GitHubRepo: DefaultGitHubRepo},
		Source:         src,
		UpdateDir:      updateDir,
		TargetPath:     targetPath,
		Yes:            true,
		Verifier: &Verifier{
			SelfCheckFn: func(ctx context.Context, binaryPath, expectedTag string) error {
				// Pass pre-swap on staged binary; fail post-swap on targetPath.
				if binaryPath == targetPath {
					return ErrSelfCheckFailed
				}
				return RunSelfCheck(ctx, binaryPath, expectedTag)
			},
		},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rolled back")

	// Target binary must still report v1.0.0.
	require.NoError(t, RunSelfCheck(context.Background(), targetPath, "v1.0.0"))

	// No .scion.new.* or .scion.rollback.* residue should remain in binDir.
	entries, rerr := os.ReadDir(binDir)
	require.NoError(t, rerr)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".scion.new."), "unexpected temp residue: %s", e.Name())
		assert.False(t, strings.HasPrefix(e.Name(), ".scion.rollback."), "unexpected rollback residue: %s", e.Name())
	}
}

func TestRollback_BackupHashMismatchRefused(t *testing.T) {
	binDir := t.TempDir()
	targetPath := filepath.Join(binDir, "scion")
	require.NoError(t, os.WriteFile(targetPath, fakeShellBinary("v1.0.0"), 0o755))

	updateDir := filepath.Join(t.TempDir(), "update")
	assetName, err := AssetNameFor(runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)

	archiveBytes := buildTarGz(t, []struct {
		hdr  tar.Header
		body []byte
	}{
		{hdr: tar.Header{Name: "scion", Mode: 0o755}, body: fakeShellBinary("v1.1.0")},
	})
	src := &staticUpdateSource{
		rel: &ResolvedRelease{
			Source:    SourceGitHub,
			Origin:    "github",
			Tag:       "v1.1.0",
			Channel:   "stable",
			AssetName: assetName,
		},
		sums:    []byte(sha256Hex(archiveBytes) + "  " + assetName + "\n"),
		archive: archiveBytes,
	}

	res, err := Run(context.Background(), UpdateOptions{
		CurrentVersion: "v1.0.0",
		Config:         &EffectiveConfig{Source: SourceGitHub, Channel: "stable", GitHubRepo: DefaultGitHubRepo},
		Source:         src,
		UpdateDir:      updateDir,
		TargetPath:     targetPath,
		Yes:            true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, res.BackupPath)

	// Tamper with the backup file after state.json was recorded.
	require.NoError(t, os.WriteFile(res.BackupPath, fakeShellBinary("v0.0.1"), 0o600))

	_, err = Rollback(context.Background(), UpdateOptions{
		CurrentVersion: "v1.1.0",
		UpdateDir:      updateDir,
		TargetPath:     targetPath,
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrChecksumMismatch)

	// Target binary must still be v1.1.0.
	require.NoError(t, RunSelfCheck(context.Background(), targetPath, "v1.1.0"))
}

func TestRollback_RefusesDifferentTargetPathUnlessForceReplace(t *testing.T) {
	binDirA := t.TempDir()
	binDirB := t.TempDir()
	targetA := filepath.Join(binDirA, "scion")
	targetB := filepath.Join(binDirB, "scion")
	require.NoError(t, os.WriteFile(targetA, fakeShellBinary("v1.0.0"), 0o755))
	require.NoError(t, os.WriteFile(targetB, fakeShellBinary("v1.1.0"), 0o755))

	updateDir := filepath.Join(t.TempDir(), "update")
	assetName, err := AssetNameFor(runtime.GOOS, runtime.GOARCH)
	require.NoError(t, err)

	archiveBytes := buildTarGz(t, []struct {
		hdr  tar.Header
		body []byte
	}{
		{hdr: tar.Header{Name: "scion", Mode: 0o755}, body: fakeShellBinary("v1.1.0")},
	})
	src := &staticUpdateSource{
		rel: &ResolvedRelease{
			Source:    SourceGitHub,
			Origin:    "github",
			Tag:       "v1.1.0",
			Channel:   "stable",
			AssetName: assetName,
		},
		sums:    []byte(sha256Hex(archiveBytes) + "  " + assetName + "\n"),
		archive: archiveBytes,
	}

	_, err = Run(context.Background(), UpdateOptions{
		CurrentVersion: "v1.0.0",
		Config:         &EffectiveConfig{Source: SourceGitHub, Channel: "stable", GitHubRepo: DefaultGitHubRepo},
		Source:         src,
		UpdateDir:      updateDir,
		TargetPath:     targetA,
		Yes:            true,
	})
	require.NoError(t, err)

	// Rollback against targetB sharing updateDir must fail without ForceReplace.
	_, err = Rollback(context.Background(), UpdateOptions{
		CurrentVersion: "v1.1.0",
		UpdateDir:      updateDir,
		TargetPath:     targetB,
		ForceReplace:   false,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match")
	require.NoError(t, RunSelfCheck(context.Background(), targetB, "v1.1.0"))

	// With ForceReplace, rollback against targetB succeeds.
	rbRes, err := Rollback(context.Background(), UpdateOptions{
		CurrentVersion: "v1.1.0",
		UpdateDir:      updateDir,
		TargetPath:     targetB,
		ForceReplace:   true,
	})
	require.NoError(t, err)
	assert.True(t, rbRes.Applied)
	require.NoError(t, RunSelfCheck(context.Background(), targetB, "v1.0.0"))
}

func TestAcquireUpdateLock_RefusesSymlinkedUpdateDir(t *testing.T) {
	realDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "update-link")
	require.NoError(t, os.Symlink(realDir, linkDir))

	tree, lock, err := AcquireUpdateLock(linkDir)
	require.Error(t, err)
	assert.ErrorIs(t, err, scionfs.ErrSymlink)
	assert.Nil(t, tree)
	assert.Nil(t, lock)

	_, statErr := os.Stat(filepath.Join(realDir, lockFilename))
	assert.True(t, os.IsNotExist(statErr), "update.lock must not be created inside symlink target")
}
