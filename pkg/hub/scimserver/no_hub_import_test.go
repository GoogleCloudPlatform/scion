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

package scimserver_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const (
	hubPkgPath   = "github.com/GoogleCloudPlatform/scion/pkg/hub"
	hubPkgPrefix = hubPkgPath + "/"
)

// TestNoHubImport enforces that pkg/hub/scimserver remains a self-contained
// area package with no dependency on pkg/hub (it receives Hub capabilities
// strictly through SCIMDeps).
func TestNoHubImport(t *testing.T) {
	// scan-coverage:exempt inspects only pkg/hub/scimserver imports, not pkg/hub
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		checked++
		f, err := parser.ParseFile(fset, filepath.Clean(entry.Name()), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", entry.Name(), err)
		}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatalf("unquote import %s in %s: %v", imp.Path.Value, entry.Name(), err)
			}
			if p == hubPkgPath {
				t.Errorf("%s imports %q; pkg/hub/scimserver must not import pkg/hub", entry.Name(), p)
			}
			// Only declared leaf packages may be imported from pkg/hub/*.
			if strings.HasPrefix(p, hubPkgPrefix) {
				sub := strings.TrimPrefix(p, hubPkgPrefix)
				switch sub {
				case "scim", "auditevent", "authctx", "internal/principal":
					// Allowed leaf dependencies.
				default:
					t.Errorf("%s imports disallowed pkg/hub subpackage %q", entry.Name(), p)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no production Go files found in pkg/hub/scimserver")
	}
}
