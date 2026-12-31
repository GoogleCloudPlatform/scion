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

package artifactpacks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

type releaseIndex struct {
	SchemaVersion int                 `json:"schemaVersion"`
	Packs         []releaseIndexEntry `json:"packs"`
}

type releaseIndexEntry struct {
	ID                       string   `json:"id"`
	Version                  string   `json:"version"`
	Kind                     string   `json:"kind"`
	Filename                 string   `json:"filename"`
	ArchiveBytes             int      `json:"archiveBytes"`
	FileCount                int      `json:"fileCount"`
	ArchiveSha256            string   `json:"archiveSha256"`
	CanonicalDigest          string   `json:"canonicalDigest"`
	OfficialHelperRecognized bool     `json:"officialHelperRecognized"`
	ExpectedWarnings         []string `json:"expectedWarnings"`
}

type packScriptOutput struct {
	Clean        bool     `json:"clean"`
	StrictVerify bool     `json:"strictVerify"`
	VerifyOk     bool     `json:"verifyOk"`
	VerifyErrors []string `json:"verifyErrors"`
	Packs        []struct {
		ID              string `json:"id"`
		Filename        string `json:"filename"`
		OutputPath      string `json:"outputPath"`
		ArchiveSha256   string `json:"archiveSha256"`
		CanonicalDigest string `json:"canonicalDigest"`
	} `json:"packs"`
}

func requirePythonForPacks(t *testing.T) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("python3 not found in PATH under CI — artifact build-pack offline checks were NOT run")
		}
		t.Skip("python3 not found in PATH; skipping artifact build-pack offline checks")
	}
	return python
}

func maintainedPacksRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "resources", "artifact-build-packs"))
	if err != nil {
		t.Fatalf("resolve maintained packs root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "release-index.json")); err != nil {
		t.Fatalf("maintained packs root missing release-index.json at %s: %v", root, err)
	}
	return root
}

// TestMaintainedBuildPacksOfflineValidation packages all five maintained build
// packs via packaging/pack.py --strict-verify into a temporary directory, then
// runs the production ReadArchive reader and validator on every output and
// verifies ID, version, canonical digest, kind, official helper recognition,
// expected warnings, and rejection of corrupted archives.
func TestMaintainedBuildPacksOfflineValidation(t *testing.T) {
	python := requirePythonForPacks(t)
	root := maintainedPacksRoot(t)
	packPy := filepath.Join(root, "packaging", "pack.py")
	indexPath := filepath.Join(root, "release-index.json")

	indexRaw, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatalf("read release-index.json: %v", err)
	}
	var idx releaseIndex
	if err := json.Unmarshal(indexRaw, &idx); err != nil {
		t.Fatalf("parse release-index.json: %v", err)
	}
	if len(idx.Packs) != 5 {
		t.Fatalf("expected 5 maintained packs in release-index.json, got %d", len(idx.Packs))
	}

	outDir := filepath.Join(t.TempDir(), "packs-out")
	cmd := exec.Command(
		python,
		packPy,
		"--root", root,
		"--all",
		"--out", outDir,
		"--verify-index", indexPath,
		"--strict-verify",
		"--json",
	)
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	stdout, err := cmd.Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		t.Fatalf("pack.py --strict-verify failed: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}

	var scriptOut packScriptOutput
	if err := json.Unmarshal(stdout, &scriptOut); err != nil {
		t.Fatalf("parse pack.py JSON stdout: %v\nraw:\n%s", err, stdout)
	}
	if !scriptOut.Clean || !scriptOut.StrictVerify || !scriptOut.VerifyOk || len(scriptOut.VerifyErrors) != 0 {
		t.Fatalf("pack.py strict verify reported failure: %+v", scriptOut)
	}
	if len(scriptOut.Packs) != len(idx.Packs) {
		t.Fatalf("pack.py packaged %d packs, want %d", len(scriptOut.Packs), len(idx.Packs))
	}

	for _, want := range idx.Packs {
		t.Run(want.ID, func(t *testing.T) {
			archivePath := filepath.Join(outDir, want.Filename)
			raw, err := os.ReadFile(archivePath)
			if err != nil {
				t.Fatalf("read generated archive %s: %v", archivePath, err)
			}
			if len(raw) != want.ArchiveBytes {
				t.Errorf("archive bytes = %d, want %d", len(raw), want.ArchiveBytes)
			}
			sum := sha256.Sum256(raw)
			if got := hex.EncodeToString(sum[:]); got != want.ArchiveSha256 {
				t.Errorf("archiveSha256 = %s, want %s", got, want.ArchiveSha256)
			}

			parsed, err := ReadArchive(raw)
			if err != nil {
				t.Fatalf("ReadArchive(%s) failed: %v", want.Filename, err)
			}
			if parsed.Manifest.ID != want.ID {
				t.Errorf("Manifest.ID = %q, want %q", parsed.Manifest.ID, want.ID)
			}
			if parsed.Manifest.Version != want.Version {
				t.Errorf("Manifest.Version = %q, want %q", parsed.Manifest.Version, want.Version)
			}
			if parsed.Digest != want.CanonicalDigest {
				t.Errorf("Digest = %q, want %q", parsed.Digest, want.CanonicalDigest)
			}
			if string(parsed.Manifest.Kind) != want.Kind {
				t.Errorf("Manifest.Kind = %q, want %q", parsed.Manifest.Kind, want.Kind)
			}
			if parsed.OfficialHelper != want.OfficialHelperRecognized {
				t.Errorf("OfficialHelper = %v, want %v", parsed.OfficialHelper, want.OfficialHelperRecognized)
			}
			if len(parsed.OrderedFiles) != want.FileCount {
				t.Errorf("len(OrderedFiles) = %d, want %d", len(parsed.OrderedFiles), want.FileCount)
			}

			gotWarnings := make([]string, 0, len(parsed.Warnings))
			for _, w := range parsed.Warnings {
				gotWarnings = append(gotWarnings, w.Code)
			}
			if !slices.Equal(gotWarnings, want.ExpectedWarnings) {
				t.Errorf("warning codes = %v, want %v", gotWarnings, want.ExpectedWarnings)
			}
		})
	}

	t.Run("corrupted_archive_rejected", func(t *testing.T) {
		archivePath := filepath.Join(outDir, idx.Packs[0].Filename)
		baselineBytes, err := os.ReadFile(archivePath)
		if err != nil {
			t.Fatalf("read baseline archive %s: %v", archivePath, err)
		}
		if len(baselineBytes) < 32 {
			t.Fatal("baseline archive too small")
		}
		corrupted := slices.Clone(baselineBytes)
		corrupted[len(corrupted)/2] ^= 0xff
		if _, err := ReadArchive(corrupted); err == nil {
			t.Fatal("ReadArchive accepted a byte-corrupted archive; expected error")
		}
		if _, err := ReadArchive(baselineBytes[:len(baselineBytes)/2]); err == nil {
			t.Fatal("ReadArchive accepted a truncated archive; expected error")
		}
	})
}

// TestMaintainedBuildPacksPackerPythonUnit runs the Python unittest suite for
// resources/artifact-build-packs/packaging/pack.py (empty PATH, Git tracked
// archives, standalone outside checkout, and strict-verify negative cases).
func TestMaintainedBuildPacksPackerPythonUnit(t *testing.T) {
	python := requirePythonForPacks(t)
	root := maintainedPacksRoot(t)
	packagingDir := filepath.Join(root, "packaging")

	cmd := exec.Command(python, "-m", "unittest", "test_pack", "-v")
	cmd.Dir = packagingDir
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python3 -m unittest test_pack failed:\n%s", out)
	}
	t.Logf("python3 -m unittest test_pack output:\n%s", out)
}
