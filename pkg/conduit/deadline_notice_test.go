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

package conduit

import (
	"testing"
	"time"
)

func TestStreamDeadlineNoticeRoundTrip(t *testing.T) {
	loc := time.FixedZone("UTC+2", 2*3600)
	want := time.Date(2026, 12, 2, 22, 15, 30, 0, loc)
	b := EncodeStreamDeadline(want)
	if len(b) == 0 {
		t.Fatal("EncodeStreamDeadline returned empty payload")
	}
	got, ok := DecodeStreamDeadline(b)
	if !ok {
		t.Fatalf("DecodeStreamDeadline(%q) returned !ok", b)
	}
	if !got.Equal(want.UTC()) || got.Location() != time.UTC {
		t.Fatalf("got %v (%s), want %v (UTC)", got, got.Location(), want.UTC())
	}
}

func TestStreamDeadlineNoticeInvalid(t *testing.T) {
	if b := EncodeStreamDeadline(time.Time{}); b != nil {
		t.Fatalf("EncodeStreamDeadline(zero) = %q, want nil", b)
	}
	for _, raw := range [][]byte{
		nil,
		{},
		[]byte("not json"),
		[]byte(`{}`),
		[]byte(`{"authzDeadline":null}`),
		[]byte(`{"authzDeadline":"0001-01-01T00:00:00Z"}`),
		[]byte("eyJhbGciOiJFZERTQSJ9.eyJqdGkiOiIxIn0.sig"),
	} {
		if got, ok := DecodeStreamDeadline(raw); ok || !got.IsZero() {
			t.Fatalf("DecodeStreamDeadline(%q) = (%v, %v), want (zero, false)", raw, got, ok)
		}
	}
}
