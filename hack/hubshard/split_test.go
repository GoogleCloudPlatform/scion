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

package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestSplitCommonFiles(t *testing.T) {
	// A non-helper common file with a shared helper, a private store.Store
	// wrapper, a private Test* function, a blank-identifier assertion, and a
	// cross-file-referenced Test* function: only the unreferenced private
	// declarations move to the generated split file, with //line directives
	// and pruned imports.
	tree := map[string]string{
		"main_test.go": header + `import "testing"

func TestMain(m *testing.M) {
	sharedHelper()
	_ = TestReferenced
	m.Run()
}
`,
		"shared_test.go": "//go:build !no_sqlite\n\n" + header + `import (
	"fmt"
	"strings"
	"testing"
	"example.com/store"
)

var _ = strings.TrimSpace

func sharedHelper() string {
	return sharedInternal()
}

func sharedInternal() string {
	return strings.TrimSpace("ok")
}

func TestReferenced(t *testing.T) {
	t.Log("referenced by TestMain")
}

type privateFakeStore struct {
	store.Store
}

func (p *privateFakeStore) Custom() string {
	return fmt.Sprintf("custom")
}

func TestPrivateOnly(t *testing.T) {
	var f privateFakeStore
	if f.Custom() == "" {
		t.Fatal("empty")
	}
}
`,
		"other_test.go": header + `import "testing"

func TestOther(t *testing.T) {}
`,
	}

	root, dir := writeFiles(t, tree)
	args := baseArgs(root, dir, "-n", "2")
	files, _ := overlayFiles(t, args)

	commonSrc, ok := files["shared_test.go"]
	if !ok {
		t.Fatalf("expected trimmed shared_test.go in overlay; got %v", sortedKeys(files))
	}
	splitName := splitPrefix + "shared_test.go"
	splitSrc, ok := files[splitName]
	if !ok {
		t.Fatalf("expected %s in overlay; got %v", splitName, sortedKeys(files))
	}

	// Common piece keeps shared helpers, blank var, and referenced Test*,
	// drops privateFakeStore, TestPrivateOnly, and unused imports (fmt, store).
	for _, want := range []string{"//go:build !no_sqlite", "func sharedHelper()", "func sharedInternal()", "func TestReferenced(", "var _ = strings.TrimSpace", `"strings"`, `"testing"`, "//line shared_test.go:"} {
		if !strings.Contains(commonSrc, want) {
			t.Errorf("common piece missing %q:\n%s", want, commonSrc)
		}
	}
	for _, forbid := range []string{"privateFakeStore", "TestPrivateOnly", `"fmt"`, `"example.com/store"`, "!hubshard"} {
		if strings.Contains(commonSrc, forbid) {
			t.Errorf("common piece should not contain %q:\n%s", forbid, commonSrc)
		}
	}

	// Split piece gets privateFakeStore + method + TestPrivateOnly + its
	// imports (fmt, testing, store), tagged with !no_sqlite && (!hubshard || hubshard_K),
	// and drops strings and shared helpers.
	for _, want := range []string{"//go:build !no_sqlite && (!hubshard || hubshard_", "type privateFakeStore struct", "func (p *privateFakeStore) Custom()", "func TestPrivateOnly(", `"fmt"`, `"testing"`, `"example.com/store"`, "//line shared_test.go:"} {
		if !strings.Contains(splitSrc, want) {
			t.Errorf("split piece missing %q:\n%s", want, splitSrc)
		}
	}
	for _, forbid := range []string{"func sharedHelper()", "func TestReferenced(", `"strings"`} {
		if strings.Contains(splitSrc, forbid) {
			t.Errorf("split piece should not contain %q:\n%s", forbid, splitSrc)
		}
	}

	// Parity, -locate, and -skip must all pass on the split tree.
	var out bytes.Buffer
	if err := run(append(args, "-parity"), &out); err != nil {
		t.Fatalf("-parity failed:\n%s\nerr: %v", out.String(), err)
	}
	out.Reset()
	if err := run(append(args, "-locate", "TestPrivateOnly", "TestReferenced"), &out); err != nil {
		t.Fatalf("-locate failed: %v", err)
	}
	if !strings.Contains(out.String(), "TestPrivateOnly ") || !strings.Contains(out.String(), "TestReferenced 1\n") {
		t.Errorf("unexpected -locate output:\n%s", out.String())
	}
	// Shard 2's skip pattern must include TestReferenced (common) and NOT
	// TestPrivateOnly (sharded).
	out.Reset()
	if err := run(append(args, "-skip", "2"), &out); err != nil {
		t.Fatalf("-skip failed: %v", err)
	}
	if !strings.Contains(out.String(), "TestReferenced") || strings.Contains(out.String(), "TestPrivateOnly") {
		t.Errorf("unexpected -skip 2 output: %q", out.String())
	}
}

func TestSplitRetainsOutsideReferencedTypeAndMethods(t *testing.T) {
	// A type declared in a non-helper common file and referenced only by
	// another file (never by kept functions in the same file) must stay in
	// the common piece together with its methods, while unrelated tests move
	// to the split file.
	tree := map[string]string{
		"main_test.go": header + `import "testing"

func TestMain(m *testing.M) {
	var v sharedType
	_ = v.Value()
	m.Run()
}
`,
		"types_test.go": header + `import "testing"

type sharedType struct{}

func (sharedType) Value() int { return 42 }

func TestTypesPrivate(t *testing.T) {}
`,
		"caller_test.go": header + `import "testing"

func TestCaller(t *testing.T) {
	var p *sharedType = &sharedType{}
	if p.Value() != 42 {
		t.Fatal("unexpected")
	}
}
`,
	}

	root, dir := writeFiles(t, tree)
	args := baseArgs(root, dir, "-n", "2")
	files, _ := overlayFiles(t, args)

	commonSrc, ok := files["types_test.go"]
	if !ok {
		t.Fatalf("expected trimmed types_test.go in overlay; got %v", sortedKeys(files))
	}
	splitName := splitPrefix + "types_test.go"
	splitSrc, ok := files[splitName]
	if !ok {
		t.Fatalf("expected %s in overlay; got %v", splitName, sortedKeys(files))
	}

	for _, want := range []string{"type sharedType struct{}", "func (sharedType) Value() int"} {
		if !strings.Contains(commonSrc, want) {
			t.Errorf("common piece missing %q:\n%s", want, commonSrc)
		}
		if strings.Contains(splitSrc, want) {
			t.Errorf("split piece should not contain %q:\n%s", want, splitSrc)
		}
	}
	if !strings.Contains(splitSrc, "func TestTypesPrivate(") {
		t.Errorf("split piece missing TestTypesPrivate:\n%s", splitSrc)
	}

	var out bytes.Buffer
	if err := run(append(args, "-parity"), &out); err != nil {
		t.Fatalf("-parity failed:\n%s\nerr: %v", out.String(), err)
	}
}

func TestParityRejectsBadSplit(t *testing.T) {
	// -parity must inspect the post-split overlay graph (genFiles), so a
	// broken split that moves an outside-referenced type or unlinks a method
	// from its kept local type fails parity instead of silently passing.
	tree := map[string]string{
		"main_test.go": header + `import "testing"

func TestMain(m *testing.M) {
	var v sharedType
	_ = v.Value()
	m.Run()
}
`,
		"types_test.go": header + `import "testing"

type sharedType struct{}

func (sharedType) Value() int { return 42 }

func TestTypesPrivate(t *testing.T) {}
`,
		"other_test.go": header + `import "testing"

func TestOther(t *testing.T) {}
`,
	}

	cases := []struct {
		name      string
		commonSrc string
		splitSrc  string
		wantErr   string
	}{
		{
			name:      "outside-referenced type moved to split",
			commonSrc: header,
			splitSrc: header + `import "testing"

type sharedType struct{}

func (sharedType) Value() int { return 42 }

func TestTypesPrivate(t *testing.T) {}
`,
			wantErr: "main_test.go uses " + splitPrefix + "types_test.go",
		},
		{
			name: "method unlinked from kept local type",
			commonSrc: header + `type sharedType struct{}
`,
			splitSrc: header + `import "testing"

func (sharedType) Value() int { return 42 }

func TestTypesPrivate(t *testing.T) {}
`,
			wantErr: "types_test.go uses " + splitPrefix + "types_test.go",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, dir := writeFiles(t, tree)
			files, err := loadFiles(dir)
			if err != nil {
				t.Fatal(err)
			}
			an := analyze(files)
			splitName := splitPrefix + "types_test.go"
			commonInfo, err := parseFile(filepath.Join(dir, "types_test.go"), []byte(tc.commonSrc))
			if err != nil {
				t.Fatal(err)
			}
			splitInfo, err := parseFile(filepath.Join(dir, splitName), []byte(tc.splitSrc))
			if err != nil {
				t.Fatal(err)
			}
			splits := map[string]*splitResult{
				"types_test.go": {
					origName:   "types_test.go",
					commonSrc:  []byte(tc.commonSrc),
					commonInfo: commonInfo,
					pieces: []*splitPiece{
						{
							splitName: splitName,
							groupIdx:  -1,
							splitInfo: splitInfo,
						},
					},
				},
			}
			assign := assignShards(an, files, splits, 2)
			s, err := newSharding(dir, files, an, splits, assign, 2)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err = s.parity(&out)
			if err == nil {
				t.Fatalf("parity succeeded for bad split %q, want error containing %q\n%s", tc.name, tc.wantErr, out.String())
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("parity error = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

func TestStoreEmbedWeightBalancing(t *testing.T) {
	// One large plain file (1,000 lines) and two tiny files with store.Store
	// embeds: line-count-only placement would put plain1 on shard 1 and both
	// tiny embed files on shard 2, whereas storeEmbedLineWeight separates the
	// two embed-heavy files onto different shards.
	tree := map[string]string{
		"embed1_test.go": header + "import \"example.com/store\"\ntype e1 struct { store.Store }\n",
		"embed2_test.go": header + "import \"example.com/store\"\ntype e2 struct { store.Store }\n",
		"plain1_test.go": header + strings.Repeat("// line\n", 1000) + "func TestP1() {}\n",
	}
	root, dir := writeFiles(t, tree)
	files, _ := overlayFiles(t, baseArgs(root, dir, "-n", "2"))
	as := shardOfOverlay(t, files)
	if as["embed1_test.go"] == as["embed2_test.go"] {
		t.Fatalf("embed1 and embed2 landed in the same shard %d; want balanced across shards", as["embed1_test.go"])
	}
}

func TestSplitHelperFileWithStoreEmbeds(t *testing.T) {
	// A *_helpers_test.go file with store.Store embeds:
	// - sharedStore (used by two separate non-common groups) stays in common;
	// - singleGroupStore + singleGroupHelper (used only by groupA_test.go)
	//   moves into a group-tied split file assigned to groupA_test.go's shard;
	// - unusedStore (0 external users) moves into the free split file;
	// - a helper file without store.Store embeds stays unsplit.
	tree := map[string]string{
		"main_test.go": header + `import "testing"

func TestMain(m *testing.M) { m.Run() }
`,
		"plain_helpers_test.go": header + `func plainHelper() {}
`,
		"store_helpers_test.go": "//go:build !no_sqlite\n\n" + header + `import "example.com/store"

type sharedStore struct {
	store.Store
}

func (sharedStore) Shared() {}

type singleGroupStore struct {
	store.Store
}

func (singleGroupStore) OnlyA() {}

func newSingleGroupStore() *singleGroupStore {
	return &singleGroupStore{}
}

type unusedStore struct {
	store.Store
}

func (unusedStore) Unused() {}
`,
		"groupa_test.go": "//go:build !no_sqlite\n\n" + header + `import "testing"

func TestGroupA(t *testing.T) {
	var s sharedStore
	s.Shared()
	newSingleGroupStore().OnlyA()
}
`,
		"groupb_test.go": "//go:build !no_sqlite\n\n" + header + `import "testing"

func TestGroupB(t *testing.T) {
	var s sharedStore
	s.Shared()
}
`,
	}

	root, dir := writeFiles(t, tree)
	args := baseArgs(root, dir, "-n", "2")
	files, _ := overlayFiles(t, args)

	if _, ok := files["plain_helpers_test.go"]; ok {
		t.Errorf("plain_helpers_test.go without store.Store embeds should not be in overlay")
	}

	commonSrc, ok := files["store_helpers_test.go"]
	if !ok {
		t.Fatalf("expected trimmed store_helpers_test.go in overlay; got %v", sortedKeys(files))
	}
	for _, want := range []string{"type sharedStore struct", "func (sharedStore) Shared()"} {
		if !strings.Contains(commonSrc, want) {
			t.Errorf("common piece missing %q:\n%s", want, commonSrc)
		}
	}
	for _, forbid := range []string{"singleGroupStore", "newSingleGroupStore", "unusedStore"} {
		if strings.Contains(commonSrc, forbid) {
			t.Errorf("common piece should not contain %q:\n%s", forbid, commonSrc)
		}
	}

	freeSplitName := splitPrefix + "store_helpers_test.go"
	freeSrc, ok := files[freeSplitName]
	if !ok {
		t.Fatalf("expected %s in overlay; got %v", freeSplitName, sortedKeys(files))
	}
	if !strings.Contains(freeSrc, "type unusedStore struct") || strings.Contains(freeSrc, "singleGroupStore") {
		t.Errorf("unexpected free split piece:\n%s", freeSrc)
	}

	var groupSplitName, groupSrc string
	for name, src := range files {
		if strings.HasPrefix(name, splitPrefix+"g") && strings.HasSuffix(name, "__store_helpers_test.go") {
			groupSplitName = name
			groupSrc = src
			break
		}
	}
	if groupSplitName == "" {
		t.Fatalf("expected group-tied split piece for store_helpers_test.go; got %v", sortedKeys(files))
	}
	for _, want := range []string{"type singleGroupStore struct", "func (singleGroupStore) OnlyA()", "func newSingleGroupStore()"} {
		if !strings.Contains(groupSrc, want) {
			t.Errorf("group split piece missing %q:\n%s", want, groupSrc)
		}
	}

	as := shardOfOverlay(t, files)
	if as[groupSplitName] == 0 || as[groupSplitName] != as["groupa_test.go"] {
		t.Errorf("group split %s landed on shard %d, want same shard as groupa_test.go (%d)", groupSplitName, as[groupSplitName], as["groupa_test.go"])
	}

	var out bytes.Buffer
	if err := run(append(args, "-parity"), &out); err != nil {
		t.Fatalf("-parity failed:\n%s\nerr: %v", out.String(), err)
	}
}

func TestSplitSingleGroupConflictIsDeterministic(t *testing.T) {
	// An unreferenced Test* function in a common file referencing two
	// single-group helpers from different groups must deterministically promote
	// both helpers to common rather than depending on map iteration order.
	tree := map[string]string{
		"main_test.go": header + `import "testing"

func TestMain(m *testing.M) { m.Run() }
`,
		"multi_test.go": header + `import "testing"

func helperA() {}
func helperB() {}

func TestBoth(t *testing.T) {
	helperA()
	helperB()
}
`,
		"user_a_test.go": header + `import "testing"

func TestUserA(t *testing.T) { helperA() }
`,
		"user_b_test.go": header + `import "testing"

func TestUserB(t *testing.T) { helperB() }
`,
	}

	root, dir := writeFiles(t, tree)
	args := baseArgs(root, dir, "-n", "2", "-maxgroupdiv", "100")

	var first bytes.Buffer
	if err := run(append(args, "-parity"), &first); err != nil {
		t.Fatalf("-parity failed:\n%s\nerr: %v", first.String(), err)
	}
	for i := 0; i < 5; i++ {
		var cur bytes.Buffer
		if err := run(append(args, "-parity"), &cur); err != nil {
			t.Fatalf("run %d -parity failed: %v", i, err)
		}
		if cur.String() != first.String() {
			t.Fatalf("non-deterministic output on run %d:\ngot:\n%s\nwant:\n%s", i, cur.String(), first.String())
		}
	}
}
