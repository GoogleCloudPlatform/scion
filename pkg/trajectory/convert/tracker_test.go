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

package convert_test

import (
	"bytes"
	"io"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
)

func TestSeekableLineTracker_TwoPassReadAndParsedOffset(t *testing.T) {
	payload := []byte("line1\nline2\npartial")
	tr := convert.NewSeekableLineTracker(bytes.NewReader(payload), 100)

	// Compile-time and runtime io.ReadSeeker check.
	var r io.Reader = tr
	rs, ok := r.(io.ReadSeeker)
	if !ok {
		t.Fatal("SeekableLineTracker does not implement io.ReadSeeker")
	}

	pass1, err := io.ReadAll(rs)
	if err != nil {
		t.Fatalf("pass1 ReadAll: %v", err)
	}
	if !bytes.Equal(pass1, payload) {
		t.Fatalf("pass1 = %q, want %q", pass1, payload)
	}
	// "line1\nline2\n" is 12 bytes + baseOffset 100 = 112 (excludes "partial").
	if got := tr.ParsedOffset(); got != 112 {
		t.Fatalf("after pass1 ParsedOffset() = %d, want 112", got)
	}

	if pos, err := rs.Seek(0, io.SeekStart); err != nil || pos != 0 {
		t.Fatalf("Seek(0, SeekStart) = (%d, %v), want (0, nil)", pos, err)
	}
	pass2, err := io.ReadAll(rs)
	if err != nil {
		t.Fatalf("pass2 ReadAll: %v", err)
	}
	if !bytes.Equal(pass2, payload) {
		t.Fatalf("pass2 = %q, want %q", pass2, payload)
	}
	if got := tr.ParsedOffset(); got != 112 {
		t.Fatalf("after pass2 ParsedOffset() = %d, want 112", got)
	}
}
