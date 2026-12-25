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

package clireleases

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ValidateArchive verifies that the archive at r (of byte length size) matches
// target.ArchiveFormat and contains strictly a single regular-file entry whose
// exact name equals target.BinaryName ("scion" or "scion.exe"), with no path
// traversal, symlinks, hardlinks, FIFOs, device nodes, or extra entries, and
// with uncompressed size bounded by MaxUncompressedBytes.
func ValidateArchive(r io.ReaderAt, size int64, target Target) error {
	if size <= 0 {
		return fmt.Errorf("%w: archive is empty", ErrInvalidArchive)
	}
	if size > MaxUploadBytes {
		return fmt.Errorf("%w: archive size %d exceeds %d bytes", ErrPayloadTooLarge, size, MaxUploadBytes)
	}
	switch target.ArchiveFormat {
	case "tar.gz":
		return validateTarGz(io.NewSectionReader(r, 0, size), target.BinaryName)
	case "zip":
		return validateZip(r, size, target.BinaryName)
	default:
		return fmt.Errorf("%w: unsupported archive format %q", ErrInvalidArchive, target.ArchiveFormat)
	}
}

func validateEntryName(name, wantBinary string) error {
	if name == "" || strings.ContainsAny(name, "/\\\x00") || strings.Contains(name, "..") {
		return fmt.Errorf("%w: unsafe archive entry path %q", ErrInvalidArchive, name)
	}
	if name != wantBinary {
		return fmt.Errorf("%w: unexpected archive entry %q (want %q)", ErrInvalidArchive, name, wantBinary)
	}
	return nil
}

func validateTarGz(r io.Reader, wantBinary string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("%w: invalid gzip header: %v", ErrInvalidArchive, err)
	}
	defer func() { _ = gz.Close() }()

	// Cap total decompressed bytes across the entire gzip stream so tar padding
	// or trailing bomb blocks cannot exhaust memory or CPU.
	limited := io.LimitReader(gz, MaxUncompressedBytes+1)
	tr := tar.NewReader(limited)

	entries := 0
	var totalDecompressed int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: invalid tar stream: %v", ErrInvalidArchive, err)
		}
		entries++
		if entries > 1 {
			return fmt.Errorf("%w: archive must contain exactly one entry", ErrInvalidArchive)
		}
		// Reject symlinks, hardlinks, FIFOs, char/block devices, directories, etc.
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("%w: archive entry %q has disallowed type %q (regular file required)", ErrInvalidArchive, hdr.Name, string(hdr.Typeflag))
		}
		if err := validateEntryName(hdr.Name, wantBinary); err != nil {
			return err
		}
		if hdr.Size <= 0 {
			return fmt.Errorf("%w: archive entry %q is empty", ErrInvalidArchive, hdr.Name)
		}
		if hdr.Size > MaxUncompressedBytes {
			return fmt.Errorf("%w: archive entry %q uncompressed size %d exceeds %d bytes", ErrInvalidArchive, hdr.Name, hdr.Size, MaxUncompressedBytes)
		}
		n, err := io.Copy(io.Discard, io.LimitReader(tr, MaxUncompressedBytes+1))
		if err != nil {
			return fmt.Errorf("%w: reading archive entry %q: %v", ErrInvalidArchive, hdr.Name, err)
		}
		totalDecompressed += n
		if totalDecompressed > MaxUncompressedBytes {
			return fmt.Errorf("%w: decompressed archive exceeds %d bytes", ErrInvalidArchive, MaxUncompressedBytes)
		}
	}
	if entries != 1 {
		return fmt.Errorf("%w: archive must contain %q (found %d entries)", ErrInvalidArchive, wantBinary, entries)
	}
	// Drain any remaining decompressed tar trailer (up to a small cap) to catch
	// gzip bombs hidden past the tar EOF marker.
	extra, err := io.Copy(io.Discard, limited)
	if err != nil {
		return fmt.Errorf("%w: invalid gzip trailer: %v", ErrInvalidArchive, err)
	}
	if totalDecompressed+extra > MaxUncompressedBytes {
		return fmt.Errorf("%w: decompressed gzip stream exceeds %d bytes", ErrInvalidArchive, MaxUncompressedBytes)
	}
	return nil
}

func validateZip(r io.ReaderAt, size int64, wantBinary string) error {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return fmt.Errorf("%w: invalid zip archive: %v", ErrInvalidArchive, err)
	}
	if len(zr.File) != 1 {
		return fmt.Errorf("%w: zip archive must contain exactly one entry (found %d)", ErrInvalidArchive, len(zr.File))
	}
	f := zr.File[0]
	mode := f.Mode()
	if !mode.IsRegular() {
		return fmt.Errorf("%w: zip entry %q is not a regular file (mode %s)", ErrInvalidArchive, f.Name, mode.String())
	}
	if err := validateEntryName(f.Name, wantBinary); err != nil {
		return err
	}
	if f.UncompressedSize64 == 0 {
		return fmt.Errorf("%w: zip entry %q is empty", ErrInvalidArchive, f.Name)
	}
	if f.UncompressedSize64 > uint64(MaxUncompressedBytes) {
		return fmt.Errorf("%w: zip entry %q uncompressed size %d exceeds %d bytes", ErrInvalidArchive, f.Name, f.UncompressedSize64, MaxUncompressedBytes)
	}
	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("%w: open zip entry %q: %v", ErrInvalidArchive, f.Name, err)
	}
	defer func() { _ = rc.Close() }()

	n, err := io.Copy(io.Discard, io.LimitReader(rc, MaxUncompressedBytes+1))
	if err != nil {
		return fmt.Errorf("%w: read zip entry %q: %v", ErrInvalidArchive, f.Name, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: zip entry %q has zero decompressed bytes", ErrInvalidArchive, f.Name)
	}
	if n > MaxUncompressedBytes {
		return fmt.Errorf("%w: zip entry %q decompressed bytes exceed %d", ErrInvalidArchive, f.Name, MaxUncompressedBytes)
	}
	return nil
}
