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

package transfer

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

func TestManifestJSONOmitsFullPath(t *testing.T) {
	dir := t.TempDir()
	const rel = "src/main.go"
	const content = "package main\n"
	writeReadTestFile(t, dir, rel, content)

	manifest, err := NewManifestBuilder(dir).Build()
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 1 || manifest.Files[0].FullPath != filepath.Join(dir, rel) {
		t.Fatalf("expected one file with its local path, got %+v", manifest.Files)
	}

	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}

	// The wire format carries only the relative path, never the local FullPath.
	want := map[string]any{
		"version":     "1.0",
		"contentHash": ComputeContentHashV2(manifest.Files),
		"files": []any{map[string]any{
			"path": rel,
			"size": float64(len(content)),
			"hash": HashBytes([]byte(content)),
			"mode": manifest.Files[0].Mode,
		}},
	}
	if !reflect.DeepEqual(wire, want) {
		t.Errorf("manifest JSON = %s, want %+v", data, want)
	}
}
