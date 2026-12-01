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

package maintenance

import (
	"strings"
	"testing"
)

func TestSnapshotSourceDSN(t *testing.T) {
	got := snapshotSourceDSN("/data/a b/hub?#%.db")
	want := "file:/data/a%20b/hub%3F%23%25.db?mode=ro&cache=private&_pragma=busy_timeout(5000)"
	if got != want {
		t.Fatalf("DSN = %q, want %q", got, want)
	}
	// Never in the hub's shared cache, and never writable.
	if strings.Contains(got, "cache=shared") || strings.Contains(got, "mode=rw") {
		t.Fatalf("DSN = %q", got)
	}
	if rel := snapshotSourceDSN("hub.db"); !strings.HasPrefix(rel, "file:/") {
		t.Fatalf("relative path not made absolute: %q", rel)
	}
}
