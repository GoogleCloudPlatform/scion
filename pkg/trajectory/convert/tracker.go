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

package convert

import (
	"bytes"
	"fmt"
	"io"
	"os"
)

// SeekableLineTracker wraps an io.ReadSeeker (such as an *os.File) and tracks
// the high-water byte offset immediately after the last '\n' consumed, while
// implementing io.ReadSeeker so multi-pass converters can seek back to 0 and
// re-read the file.
//
// Both `sciontool internal trajectory-convert` (production) and the convjob
// in-process e2e executor wrap spooled artifact files with SeekableLineTracker
// so tests and production expose identical reader capabilities.
type SeekableLineTracker struct {
	rs             io.ReadSeeker
	baseOffset     int64
	pos            int64
	lastNewlineEnd int64
}

// NewSeekableLineTracker returns a SeekableLineTracker over rs starting at
// logical offset baseOffset.
func NewSeekableLineTracker(rs io.ReadSeeker, baseOffset int64) *SeekableLineTracker {
	return &SeekableLineTracker{
		rs:         rs,
		baseOffset: baseOffset,
	}
}

// Read implements io.Reader, advancing the current position and updating the
// high-water newline offset.
func (t *SeekableLineTracker) Read(p []byte) (int, error) {
	n, err := t.rs.Read(p)
	if n > 0 {
		if idx := bytes.LastIndexByte(p[:n], '\n'); idx >= 0 {
			end := t.baseOffset + t.pos + int64(idx) + 1
			if end > t.lastNewlineEnd {
				t.lastNewlineEnd = end
			}
		}
		t.pos += int64(n)
	}
	return n, err
}

// Seek implements io.Seeker, updating the tracked read position while
// preserving the high-water newline offset across passes.
func (t *SeekableLineTracker) Seek(offset int64, whence int) (int64, error) {
	newPos, err := t.rs.Seek(offset, whence)
	if err != nil {
		return newPos, err
	}
	t.pos = newPos
	return newPos, nil
}

// ParsedOffset returns the high-water byte offset immediately after the last
// '\n' observed, or baseOffset if no newline was read.
func (t *SeekableLineTracker) ParsedOffset() int64 {
	if t.lastNewlineEnd > 0 {
		return t.lastNewlineEnd
	}
	return t.baseOffset
}

// SpooledFileSpec describes a reassembled L0 artifact file on disk to open for
// a Converter invocation.
type SpooledFileSpec struct {
	NativeRelativePath string
	Path               string
	Kind               string
	SnapshotMethod     string
	Generation         int
	Size               int64
	EndOffset          int64
	FileOffsetBase     int64
}

// OpenSpooledFile opens a spooled artifact file on disk, wraps it in a
// SeekableLineTracker, fills in Size via os.Stat when spec.Size <= 0, and
// returns the populated File, its SeekableLineTracker, and the underlying
// *os.File (which the caller must close). Both `sciontool internal
// trajectory-convert` and the convjob in-process e2e executor use this helper
// so production and test wrapping cannot drift.
func OpenSpooledFile(spec SpooledFileSpec) (File, *SeekableLineTracker, *os.File, error) {
	if spec.Path == "" {
		return File{}, nil, nil, fmt.Errorf("artifact %q has empty path", spec.NativeRelativePath)
	}
	f, err := os.Open(spec.Path)
	if err != nil {
		return File{}, nil, nil, fmt.Errorf("open artifact %q (%s): %w", spec.NativeRelativePath, spec.Path, err)
	}
	tracker := NewSeekableLineTracker(f, spec.FileOffsetBase)
	size := spec.Size
	if size <= 0 {
		if info, statErr := f.Stat(); statErr == nil {
			size = info.Size()
		}
	}
	return File{
		NativeRelativePath: spec.NativeRelativePath,
		Kind:               spec.Kind,
		SnapshotMethod:     spec.SnapshotMethod,
		Generation:         spec.Generation,
		Size:               size,
		Reader:             tracker,
		EndOffset:          spec.EndOffset,
	}, tracker, f, nil
}
