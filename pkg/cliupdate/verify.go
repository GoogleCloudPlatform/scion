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

package cliupdate

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
)

const (
	// emptySHA256 is the SHA-256 of zero bytes; never valid for a real archive.
	emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

var (
	// ErrChecksumMissing indicates SHA256SUMS has no well-formed line for the asset.
	ErrChecksumMissing = errors.New("checksum entry missing")
	// ErrChecksumBad indicates conflicting checksum lines or the empty-file hash.
	ErrChecksumBad = errors.New("bad checksum entry")
	// ErrChecksumMismatch indicates the downloaded archive's SHA-256 did not match.
	ErrChecksumMismatch = errors.New("archive checksum mismatch")
	// ErrArchiveInvalid indicates a malformed or unsafe release archive.
	ErrArchiveInvalid = errors.New("invalid release archive")
	// ErrSelfCheckFailed indicates the staged binary failed `<bin> version --format json`.
	ErrSelfCheckFailed = errors.New("binary self-check failed")
)

var sumsLineRE = regexp.MustCompile(`^([0-9a-fA-F]{64}) [ *](\S.*)$`)

// ExpectedChecksum parses SHA256SUMS using strict sha256sum syntax and returns
// the lowercase hex SHA-256 for assetName. It fails closed on missing entry,
// conflicting duplicate entries, or the empty-file SHA-256.
func ExpectedChecksum(sums []byte, assetName string) (string, error) {
	var found string
	for _, line := range strings.Split(string(sums), "\n") {
		m := sumsLineRE.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil || m[2] != assetName {
			continue
		}
		h := strings.ToLower(m[1])
		if found != "" && found != h {
			return "", fmt.Errorf("%w: conflicting entries for %q in SHA256SUMS", ErrChecksumBad, assetName)
		}
		found = h
	}
	if found == "" {
		return "", fmt.Errorf("%w: no well-formed entry for %q in SHA256SUMS", ErrChecksumMissing, assetName)
	}
	if found == emptySHA256 {
		return "", fmt.Errorf("%w: empty-file hash for %q in SHA256SUMS", ErrChecksumBad, assetName)
	}
	return found, nil
}

// SignatureVerifier is the optional cryptographic signature verification seam.
// Nil in initial delivery (SHA256SUMS only); wired in Phase 5 for Cosign/Sigstore.
type SignatureVerifier interface {
	Verify(ctx context.Context, sums []byte, rel *ResolvedRelease) error
}

// Verifier runs the uniform download, checksum, safe extraction, and pre-swap
// self-check pipeline across all update sources.
type Verifier struct {
	SignatureVerifier SignatureVerifier
	// MaxArchiveBytes overrides MaxArchiveSize when > 0 (for testing).
	MaxArchiveBytes int64
	// SelfCheckFn overrides RunSelfCheck when non-nil (for testing).
	SelfCheckFn func(ctx context.Context, binaryPath, expectedTag string) error
}

func (v *Verifier) maxArchiveBytes() int64 {
	if v != nil && v.MaxArchiveBytes > 0 {
		return v.MaxArchiveBytes
	}
	return MaxArchiveSize
}

func (v *Verifier) runSelfCheck(ctx context.Context, binaryPath, expectedTag string) error {
	if v != nil && v.SelfCheckFn != nil {
		return v.SelfCheckFn(ctx, binaryPath, expectedTag)
	}
	return RunSelfCheck(ctx, binaryPath, expectedTag)
}

// VerifiedArtifact holds the outputs of VerifyAndStage.
type VerifiedArtifact struct {
	ArchiveSHA256    string
	StagedBinaryPath string
	Signed           bool
}

// VerifyAndStage fetches SHA256SUMS and the platform archive into stagingTree
// under stagingRelDir, verifies the checksum, safely extracts the single
// expected binary, and executes the pre-swap self-check.
func (v *Verifier) VerifyAndStage(
	ctx context.Context,
	src UpdateSource,
	rel *ResolvedRelease,
	stagingTree *privatefs.Tree,
	stagingRelDir string,
	expectedBinaryName string,
) (*VerifiedArtifact, error) {
	if err := stagingTree.MkdirAll(stagingRelDir, privatefs.Private); err != nil {
		return nil, fmt.Errorf("create staging directory: %w", err)
	}

	// 1. Fetch and parse SHA256SUMS (max 1 MiB).
	sumsRC, err := src.OpenChecksums(ctx, rel)
	if err != nil {
		return nil, fmt.Errorf("fetch SHA256SUMS: %w", err)
	}
	sumsData, err := io.ReadAll(io.LimitReader(sumsRC, MaxChecksumsSize+1))
	_ = sumsRC.Close()
	if err != nil {
		return nil, fmt.Errorf("read SHA256SUMS: %w", err)
	}
	if int64(len(sumsData)) > MaxChecksumsSize {
		return nil, fmt.Errorf("SHA256SUMS exceeds %d bytes", MaxChecksumsSize)
	}

	expectedSHA, err := ExpectedChecksum(sumsData, rel.AssetName)
	if err != nil {
		return nil, err
	}
	if rel.ExpectedSHA != "" {
		manifestSHA := strings.ToLower(strings.TrimSpace(rel.ExpectedSHA))
		if subtle.ConstantTimeCompare([]byte(expectedSHA), []byte(manifestSHA)) != 1 {
			return nil, fmt.Errorf("%w: manifest SHA-256 disagrees with SHA256SUMS", ErrChecksumMismatch)
		}
	}

	// Optional cryptographic signature seam.
	signed := false
	if v != nil && v.SignatureVerifier != nil {
		if err := v.SignatureVerifier.Verify(ctx, sumsData, rel); err != nil {
			return nil, fmt.Errorf("signature verification failed: %w", err)
		}
		signed = true
	}

	// 2. Stream archive to private staging file while hashing (max 256 MiB).
	if err := pathcanon.ValidName(rel.AssetName); err != nil {
		return nil, fmt.Errorf("invalid asset name %q: %w", rel.AssetName, err)
	}
	archiveRel := filepath.Join(stagingRelDir, rel.AssetName)
	archiveFile, err := stagingTree.Create(archiveRel, true, privatefs.Private)
	if err != nil {
		return nil, fmt.Errorf("create staged archive: %w", err)
	}
	archivePath := archiveFile.Name()

	assetRC, _, err := src.OpenAsset(ctx, rel)
	if err != nil {
		_ = archiveFile.Close()
		return nil, fmt.Errorf("fetch archive: %w", err)
	}

	maxBytes := v.maxArchiveBytes()
	h := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(archiveFile, h), io.LimitReader(assetRC, maxBytes+1))
	_ = assetRC.Close()
	closeErr := archiveFile.Close()
	if copyErr != nil {
		return nil, fmt.Errorf("stream archive: %w", copyErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close staged archive: %w", closeErr)
	}
	if written > maxBytes {
		return nil, fmt.Errorf("archive exceeds size limit of %d bytes", maxBytes)
	}

	actualSHA := hex.EncodeToString(h.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(actualSHA), []byte(expectedSHA)) != 1 {
		return nil, fmt.Errorf("%w: got %s, want %s", ErrChecksumMismatch, actualSHA, expectedSHA)
	}

	// 3. Safe extraction (single regular file matching expectedBinaryName).
	if err := pathcanon.ValidName(expectedBinaryName); err != nil {
		return nil, fmt.Errorf("invalid binary name %q: %w", expectedBinaryName, err)
	}
	binRel := filepath.Join(stagingRelDir, expectedBinaryName)
	stagingRunAbs := filepath.Join(stagingTree.Anchor(), stagingRelDir)
	binAbs := filepath.Join(stagingTree.Anchor(), binRel)
	ok, err := pathcanon.Within(stagingRunAbs, binAbs)
	if err != nil || !ok {
		return nil, fmt.Errorf("staged binary path escapes staging dir")
	}

	switch {
	case strings.HasSuffix(rel.AssetName, ".tar.gz"):
		if err := extractTarGzSingleBinary(archivePath, stagingTree, binRel, expectedBinaryName, maxBytes); err != nil {
			return nil, err
		}
	case strings.HasSuffix(rel.AssetName, ".zip"):
		if err := extractZipSingleBinary(archivePath, stagingTree, binRel, expectedBinaryName, maxBytes); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("%w: unsupported archive format for %q", ErrArchiveInvalid, rel.AssetName)
	}

	if err := makeExecutable(binAbs); err != nil {
		return nil, fmt.Errorf("mark staged binary executable: %w", err)
	}

	// 4. Pre-swap binary self-check.
	if err := v.runSelfCheck(ctx, binAbs, rel.Tag); err != nil {
		return nil, err
	}

	return &VerifiedArtifact{
		ArchiveSHA256:    actualSHA,
		StagedBinaryPath: binAbs,
		Signed:           signed,
	}, nil
}

// validateArchiveEntryName accepts ONLY an exact single-component filename
// matching expectedBinaryName (no directories, "..", absolute paths, or
// separators).
func validateArchiveEntryName(rawName, expectedBinaryName string) error {
	if rawName == "" {
		return fmt.Errorf("%w: empty entry name", ErrArchiveInvalid)
	}
	if strings.ContainsAny(rawName, "/\\") {
		return fmt.Errorf("%w: entry %q contains path separator", ErrArchiveInvalid, StripControlChars(rawName))
	}
	if rawName == "." || rawName == ".." || rawName != expectedBinaryName {
		return fmt.Errorf("%w: unexpected entry %q (want %q)", ErrArchiveInvalid, StripControlChars(rawName), expectedBinaryName)
	}
	return nil
}

func extractTarGzSingleBinary(archivePath string, stagingTree *privatefs.Tree, binRel, expectedBinaryName string, maxBytes int64) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open tar.gz archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("%w: invalid gzip stream: %v", ErrArchiveInvalid, err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(io.LimitReader(gz, maxBytes+(1<<20)))
	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: read tar header: %v", ErrArchiveInvalid, err)
		}
		// Reject any non-regular file entry (symlinks, hardlinks, FIFOs,
		// devices, directories, PAX/GNU headers).
		switch hdr.Typeflag {
		case tar.TypeReg:
		case tar.TypeSymlink, tar.TypeLink:
			return fmt.Errorf("%w: refusing link entry %q", ErrArchiveInvalid, StripControlChars(hdr.Name))
		case tar.TypeFifo:
			return fmt.Errorf("%w: refusing FIFO entry %q", ErrArchiveInvalid, StripControlChars(hdr.Name))
		case tar.TypeChar, tar.TypeBlock:
			return fmt.Errorf("%w: refusing device entry %q", ErrArchiveInvalid, StripControlChars(hdr.Name))
		default:
			return fmt.Errorf("%w: refusing non-regular tar entry %q (type %q)", ErrArchiveInvalid, StripControlChars(hdr.Name), hdr.Typeflag)
		}
		if err := validateArchiveEntryName(hdr.Name, expectedBinaryName); err != nil {
			return err
		}
		if found {
			return fmt.Errorf("%w: archive contains multiple entries", ErrArchiveInvalid)
		}
		if hdr.Size < 0 || hdr.Size > maxBytes {
			return fmt.Errorf("%w: binary entry size %d exceeds limit %d", ErrArchiveInvalid, hdr.Size, maxBytes)
		}

		out, err := stagingTree.Create(binRel, true, privatefs.Private)
		if err != nil {
			return fmt.Errorf("create staged binary: %w", err)
		}
		n, copyErr := io.Copy(out, io.LimitReader(tr, maxBytes+1))
		closeErr := out.Close()
		if copyErr != nil {
			return fmt.Errorf("%w: extract binary: %v", ErrArchiveInvalid, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close staged binary: %w", closeErr)
		}
		if n > maxBytes {
			return fmt.Errorf("%w: extracted binary exceeds size limit of %d bytes", ErrArchiveInvalid, maxBytes)
		}
		if n == 0 {
			return fmt.Errorf("%w: extracted binary is empty", ErrArchiveInvalid)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("%w: archive does not contain %q", ErrArchiveInvalid, expectedBinaryName)
	}
	return nil
}

func extractZipSingleBinary(archivePath string, stagingTree *privatefs.Tree, binRel, expectedBinaryName string, maxBytes int64) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("%w: invalid zip archive: %v", ErrArchiveInvalid, err)
	}
	defer func() { _ = zr.Close() }()

	if len(zr.File) != 1 {
		return fmt.Errorf("%w: zip archive must contain exactly 1 entry (got %d)", ErrArchiveInvalid, len(zr.File))
	}
	entry := zr.File[0]
	mode := entry.Mode()
	if mode&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refusing symlink entry %q in zip", ErrArchiveInvalid, StripControlChars(entry.Name))
	}
	if mode.IsDir() || strings.HasSuffix(entry.Name, "/") || strings.HasSuffix(entry.Name, "\\") {
		return fmt.Errorf("%w: refusing directory entry %q in zip", ErrArchiveInvalid, StripControlChars(entry.Name))
	}
	if mode&os.ModeNamedPipe != 0 || mode&os.ModeDevice != 0 || mode&os.ModeCharDevice != 0 || mode&os.ModeSocket != 0 {
		return fmt.Errorf("%w: refusing special file entry %q in zip", ErrArchiveInvalid, StripControlChars(entry.Name))
	}
	if err := validateArchiveEntryName(entry.Name, expectedBinaryName); err != nil {
		return err
	}
	if entry.UncompressedSize64 > uint64(maxBytes) {
		return fmt.Errorf("%w: zip entry uncompressed size %d exceeds limit %d", ErrArchiveInvalid, entry.UncompressedSize64, maxBytes)
	}

	rc, err := entry.Open()
	if err != nil {
		return fmt.Errorf("%w: open zip entry: %v", ErrArchiveInvalid, err)
	}
	defer func() { _ = rc.Close() }()

	out, err := stagingTree.Create(binRel, true, privatefs.Private)
	if err != nil {
		return fmt.Errorf("create staged binary: %w", err)
	}
	n, copyErr := io.Copy(out, io.LimitReader(rc, maxBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("%w: extract zip binary: %v", ErrArchiveInvalid, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close staged binary: %w", closeErr)
	}
	if n > maxBytes {
		return fmt.Errorf("%w: extracted binary exceeds size limit of %d bytes", ErrArchiveInvalid, maxBytes)
	}
	if n == 0 {
		return fmt.Errorf("%w: extracted binary is empty", ErrArchiveInvalid)
	}
	return nil
}

// BuildSelfCheckEnv constructs a minimal sanitized environment for executing
// `<binary> version --format json`. It forces SCION_CLI_MODE=human and
// explicitly scrubs LD_PRELOAD, LD_*, and DYLD_* variables.
func BuildSelfCheckEnv(baseEnv []string) []string {
	allowedKeys := map[string]bool{
		"PATH":         true,
		"HOME":         true,
		"USERPROFILE":  true,
		"SYSTEMROOT":   true,
		"TEMP":         true,
		"TMP":          true,
		"TMPDIR":       true,
		"LANG":         true,
		"LC_ALL":       true,
		"HOMEDRIVE":    true,
		"HOMEPATH":     true,
		"LOCALAPPDATA": true,
	}
	var out []string
	for _, kv := range baseEnv {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "LD_") || strings.HasPrefix(upper, "DYLD_") {
			continue
		}
		if upper == "SCION_CLI_MODE" {
			continue
		}
		if allowedKeys[upper] {
			out = append(out, kv)
		}
	}
	out = append(out, "SCION_CLI_MODE=human")
	return out
}

// RunSelfCheck executes `<binaryPath> version --format json` with a 5s timeout
// and minimal sanitized environment, verifying that `.version` equals expectedTag.
func RunSelfCheck(ctx context.Context, binaryPath, expectedTag string) error {
	checkCtx, cancel := context.WithTimeout(ctx, SelfCheckTimeout)
	defer cancel()

	cmd := exec.CommandContext(checkCtx, binaryPath, "version", "--format", "json")
	cmd.Env = BuildSelfCheckEnv(os.Environ())
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%w: executing %s version --format json: %v", ErrSelfCheckFailed, filepath.Base(binaryPath), err)
	}

	var payload struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return fmt.Errorf("%w: invalid JSON output from binary: %v", ErrSelfCheckFailed, err)
	}
	if payload.Version != expectedTag {
		return fmt.Errorf("%w: binary reported version %q, want %q", ErrSelfCheckFailed, StripControlChars(payload.Version), expectedTag)
	}
	return nil
}
