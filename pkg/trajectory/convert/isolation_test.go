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
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestConverterNotImportedByHubOrBroker enforces AC8: harness converter code
// under pkg/trajectory/convert must never be imported by pkg/hub or
// pkg/runtimebroker.
func TestConverterNotImportedByHubOrBroker(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	forbiddenPrefix := "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	fset := token.NewFileSet()

	for _, relDir := range []string{"pkg/hub", "pkg/runtimebroker"} {
		dir := filepath.Join(repoRoot, relDir)
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, imp := range f.Imports {
				val := strings.Trim(imp.Path.Value, `"`)
				if val == forbiddenPrefix || strings.HasPrefix(val, forbiddenPrefix+"/") {
					t.Errorf("%s imports forbidden package %q (AC8: hub/broker must not import converters)", path, val)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", relDir, err)
		}
	}
}
