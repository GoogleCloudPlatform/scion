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

package authzop

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// mutationSite represents a single discovered call or value reference to a
// symbol in SecurityMutationSymbols.
type mutationSite struct {
	file     string
	function string
	symbol   string
}

// scanRepoForMutationSites walks pkg/hub, pkg/store, and pkg/secret under
// repoRoot and returns every discovered call or value reference to a symbol in
// SecurityMutationSymbols. Missing scan roots are skipped so temporary test
// fixtures can populate only a subset of the roots.
func scanRepoForMutationSites(t *testing.T, repoRoot string, reportParseErr bool) []mutationSite {
	t.Helper()

	var sites []mutationSite
	scanRoots := mutationScanRoots(repoRoot)
	fset := token.NewFileSet()

	for _, root := range scanRoots {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			if !strings.HasSuffix(info.Name(), ".go") || strings.HasSuffix(info.Name(), "_test.go") {
				return nil
			}
			f, parseErr := parser.ParseFile(fset, path, nil, 0)
			if parseErr != nil {
				if reportParseErr {
					t.Errorf("parse error in %s: %v", path, parseErr)
				}
				return nil
			}
			relPath, _ := filepath.Rel(repoRoot, path)
			sites = append(sites, scanFileForMutationSites(fset, f, filepath.ToSlash(relPath), SecurityMutationSymbols)...)
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("cannot walk %s: %v", root, err)
		}
	}

	return sites
}

// scanFileForMutationSites scans one parsed Go file for calls and non-call
// value references to symbols in symbols.
//
// What the scanner catches:
//   - Direct calls: s.Decrypt(...), pkg.DecodeStoredValue(...),
//     DecodeStoredValue(...), and parenthesized calls like (s.Decrypt)(...).
//   - Method values: f := s.Decrypt, run(s.Decrypt), return s.Decrypt,
//     struct/map/slice literals holding s.Decrypt.
//   - Method expressions: f := (*secret.ValueCipher).Decrypt,
//     (*secret.ValueCipher).Decrypt(c, x).
//   - Aliased references:
//   - package import aliases (import sec ".../pkg/secret"; sec.DecodeStoredValue)
//   - dot-imported or same-package function values (f := DecodeStoredValue)
//   - type aliases (type C = secret.ValueCipher; c.Decrypt / C.Decrypt)
//   - embedded fields (wrapper.Decrypt / f := wrapper.Decrypt)
//   - interface values where the method name matches (d.DecryptAuthenticated /
//     f := d.DecryptAuthenticated)
//
// Known limitations of this syntactic (go/parser, no go/types) scanner:
//   - Dynamic dispatch via reflection (reflect.ValueOf(s).MethodByName("Decrypt"))
//     passes the symbol name as a string literal and is not detected.
//   - Wrapper functions in unscanned packages (outside pkg/hub, pkg/store,
//     pkg/secret) that expose a listed symbol under a different name are outside
//     the scan boundary; wrappers inside the scan roots are caught at their own
//     internal call/reference sites and must be classified.
//   - Name-only matching without go/types is conservatively receiver-agnostic:
//     a selector or function value whose identifier matches a symbol in
//     SecurityMutationSymbols is reported regardless of receiver type. Non-call
//     declaration/type/label/LHS-assignment positions and local variables that
//     shadow a listed symbol name are excluded to prevent false positives.
func scanFileForMutationSites(fset *token.FileSet, f *ast.File, relPath string, symbols map[string]string) []mutationSite {
	var sites []mutationSite
	var stack []ast.Node
	recorded := make(map[ast.Node]bool)

	record := func(pos token.Pos, sym string) {
		sites = append(sites, mutationSite{
			file:     relPath,
			function: findEnclosingFunc(fset, f, pos),
			symbol:   sym,
		})
	}

	ast.Inspect(f, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		stack = append(stack, n)
		var parent ast.Node
		if len(stack) >= 2 {
			parent = stack[len(stack)-2]
		}

		switch node := n.(type) {
		case *ast.CallExpr:
			fn := unwrapParens(node.Fun)
			switch target := fn.(type) {
			case *ast.SelectorExpr:
				if _, ok := symbols[target.Sel.Name]; ok {
					record(node.Pos(), target.Sel.Name)
					recorded[target] = true
					recorded[target.Sel] = true
				}
			case *ast.Ident:
				if _, ok := symbols[target.Name]; ok && !isShadowedNonFuncIdent(target) {
					record(node.Pos(), target.Name)
					recorded[target] = true
				}
			}

		case *ast.SelectorExpr:
			if recorded[node] {
				return true
			}
			if _, ok := symbols[node.Sel.Name]; !ok {
				return true
			}
			// Mark Sel so the bare-ident branch does not revisit it.
			recorded[node.Sel] = true
			if isNonReferenceSelector(node, parent, stack) {
				return true
			}
			record(node.Pos(), node.Sel.Name)
			recorded[node] = true

		case *ast.Ident:
			if recorded[node] {
				return true
			}
			if _, ok := symbols[node.Name]; !ok {
				return true
			}
			if isNonReferenceIdent(node, parent, stack) {
				return true
			}
			record(node.Pos(), node.Name)
			recorded[node] = true
		}
		return true
	})

	return sites
}

func unwrapParens(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

func isShadowedNonFuncIdent(id *ast.Ident) bool {
	return id.Obj != nil && id.Obj.Kind != ast.Fun
}

// isNonReferenceSelector reports whether sel is in an AST position that cannot
// be a method value, method expression, or package function value (such as the
// LHS of an assignment or a pure type annotation).
func isNonReferenceSelector(sel *ast.SelectorExpr, parent ast.Node, stack []ast.Node) bool {
	switch p := parent.(type) {
	case *ast.AssignStmt:
		if slices.Contains(p.Lhs, ast.Expr(sel)) {
			return true
		}
	case *ast.IncDecStmt:
		if p.X == sel {
			return true
		}
	case *ast.BinaryExpr:
		if (p.Op == token.EQL || p.Op == token.NEQ) && (isNilIdent(p.X) || isNilIdent(p.Y)) {
			return true
		}
	}
	return isTypePosition(stack)
}

func isNilIdent(e ast.Expr) bool {
	id, ok := unwrapParens(e).(*ast.Ident)
	return ok && id.Name == "nil"
}

// isNonReferenceIdent reports whether id is in a declaration, selector, label,
// composite-literal field key, LHS-assignment, type-only, or shadowed local
// variable position rather than a function-value reference.
func isNonReferenceIdent(id *ast.Ident, parent ast.Node, stack []ast.Node) bool {
	if isShadowedNonFuncIdent(id) {
		return true
	}
	switch p := parent.(type) {
	case *ast.SelectorExpr:
		if p.Sel == id {
			return true
		}
	case *ast.FuncDecl:
		if p.Name == id {
			return true
		}
	case *ast.Field:
		if slices.Contains(p.Names, id) {
			return true
		}
	case *ast.TypeSpec:
		if p.Name == id {
			return true
		}
	case *ast.ImportSpec:
		if p.Name == id {
			return true
		}
	case *ast.ValueSpec:
		if slices.Contains(p.Names, id) {
			return true
		}
	case *ast.AssignStmt:
		if slices.Contains(p.Lhs, ast.Expr(id)) {
			return true
		}
	case *ast.RangeStmt:
		if p.Key == id || p.Value == id {
			return true
		}
	case *ast.KeyValueExpr:
		if p.Key == id {
			return true
		}
	case *ast.LabeledStmt:
		if p.Label == id {
			return true
		}
	case *ast.BranchStmt:
		if p.Label == id {
			return true
		}
	case *ast.File:
		if p.Name == id {
			return true
		}
	case *ast.IncDecStmt:
		if p.X == id {
			return true
		}
	case *ast.BinaryExpr:
		if (p.Op == token.EQL || p.Op == token.NEQ) && (isNilIdent(p.X) || isNilIdent(p.Y)) {
			return true
		}
	}
	return isTypePosition(stack)
}

// isTypePosition reports whether the node at the top of stack sits inside a
// pure type syntax context (for example a TypeSpec, Field.Type, or
// TypeAssertExpr.Type) without crossing back into a value expression.
func isTypePosition(stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 1; i-- {
		child := stack[i]
		parent := stack[i-1]
		switch p := parent.(type) {
		case *ast.TypeSpec:
			if p.Type == child {
				return true
			}
		case *ast.Field:
			if p.Type == child {
				return true
			}
		case *ast.TypeAssertExpr:
			if p.Type == child {
				return true
			}
		case *ast.CompositeLit:
			if p.Type == child {
				return true
			}
		case *ast.ValueSpec:
			if p.Type == child {
				return true
			}
		case *ast.StarExpr, *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.Ellipsis, *ast.ParenExpr:
			// Continue walking up: *T could be a pointer type or a dereference
			// expression, and (*T).Method is a method expression (not a pure
			// type position).
			continue
		default:
			return false
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Fixture and guard tests for pkg/secret symbols and reference forms
// (ptone/scion#11382)
// ---------------------------------------------------------------------------

func writePlantedGoFile(t *testing.T, root, relPath, src string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestMutationScan_NewPkgSecretSymbols verifies positive and negative fixtures
// for each pkg/secret symbol added to SecurityMutationSymbols in #11382.
func TestMutationScan_NewPkgSecretSymbols(t *testing.T) {
	newSymbols := []string{
		"Decrypt",
		"DecryptAuthenticated",
		"DecryptValue",
		"DecryptForMigration",
		"DecryptWriter",
		"AccessSecretVersion",
		"AddSecretVersion",
		"DisableSecretVersion",
		"UpdateSecretRefIfMatches",
		"UpdateSecretRefAndClearValueIfMatches",
	}

	classified := mutationClassificationCounts(MutationClassifications)

	for _, sym := range newSymbols {
		t.Run(sym, func(t *testing.T) {
			if _, ok := SecurityMutationSymbols[sym]; !ok {
				t.Fatalf("symbol %q missing from SecurityMutationSymbols", sym)
			}

			// Positive fixture: direct call in pkg/secret must be discovered
			// and flagged as unclassified by findUnclassifiedMutations.
			posRoot := t.TempDir()
			posRel := "pkg/secret/zz_planted_pos.go"
			posSrc := "package secret\n\nfunc zzPlantedCaller(x any) { x." + sym + "(nil) }\n"
			writePlantedGoFile(t, posRoot, posRel, posSrc)

			wantKey := posRel + ":zzPlantedCaller:" + sym
			discovered := discoverMutationCounts(t, posRoot)
			if discovered[wantKey] != 1 {
				t.Errorf("positive fixture: expected %s count=1, got discovered=%v", wantKey, discovered)
			}
			unclassified := findUnclassifiedMutations(discovered, classified)
			if !slices.Contains(unclassified, wantKey) {
				t.Errorf("positive fixture: expected %s in unclassified, got %v", wantKey, unclassified)
			}

			// Negative fixture: comments, string literals, method/interface/field
			// declarations, composite-literal keys, nil checks, LHS assignments,
			// local variable shadowing, and unrelated calls must not match.
			negRoot := t.TempDir()
			negRel := "pkg/secret/zz_planted_neg.go"
			negSrc := `package secret

// ` + sym + ` mentioned in a comment.
type negIface interface {
	` + sym + `()
}

type negStruct struct {
	` + sym + ` func()
}

func (negStruct) ` + sym + `Method() {}

func zzNeg(s *negStruct, ` + sym + ` bool) string {
	_ = "` + sym + `"
	_ = negStruct{` + sym + `: nil}
	if s.` + sym + ` != nil {
		s.` + sym + ` = nil
	}
	if ` + sym + ` {
		return "ok"
	}
	return s.UnrelatedHelper()
}
`
			writePlantedGoFile(t, negRoot, negRel, negSrc)
			negDiscovered := discoverMutationCounts(t, negRoot)
			if len(negDiscovered) != 0 {
				t.Errorf("negative fixture for %s: expected 0 sites, got %v", sym, negDiscovered)
			}
		})
	}
}

// TestMutationScan_ReferenceForms verifies positive and negative fixtures for
// method values, method expressions, parenthesized calls, package import
// aliases, unqualified/dot-imported function values, type aliases, embedded
// fields, interface values, and package-level variable initializers.
func TestMutationScan_ReferenceForms(t *testing.T) {
	tests := []struct {
		name    string
		relPath string
		posSrc  string
		wantPos map[string]int
		negSrc  string
	}{
		{
			name:    "method_value_assign",
			relPath: "pkg/hub/zz_mv_assign.go",
			posSrc: `package hub
func zzMV(s any) {
	f := s.Decrypt
	f("")
}
`,
			wantPos: map[string]int{"pkg/hub/zz_mv_assign.go:zzMV:Decrypt": 1},
			negSrc: `package hub
func zzMV(s any) {
	f := s.Encrypt
	f("")
}
`,
		},
		{
			name:    "method_value_arg",
			relPath: "pkg/hub/zz_mv_arg.go",
			posSrc: `package hub
func zzMVArg(s any) {
	run(s.AccessSecretVersion)
}
`,
			wantPos: map[string]int{"pkg/hub/zz_mv_arg.go:zzMVArg:AccessSecretVersion": 1},
			negSrc: `package hub
func zzMVArg(s any) {
	run(s.ListSecrets)
}
`,
		},
		{
			name:    "method_value_return",
			relPath: "pkg/hub/zz_mv_ret.go",
			posSrc: `package hub
func zzMVRet(s any) any {
	return s.AddSecretVersion
}
`,
			wantPos: map[string]int{"pkg/hub/zz_mv_ret.go:zzMVRet:AddSecretVersion": 1},
			negSrc: `package hub
func zzMVRet(s any) any {
	return s.GetSecret
}
`,
		},
		{
			name:    "method_value_composite_literals",
			relPath: "pkg/hub/zz_mv_lit.go",
			posSrc: `package hub
type holder struct { fn any }
func zzMVLit(s any) {
	_ = map[string]any{"d": s.Decrypt}
	_ = holder{fn: s.UpdateSecretRefIfMatches}
}
`,
			wantPos: map[string]int{
				"pkg/hub/zz_mv_lit.go:zzMVLit:Decrypt":                  1,
				"pkg/hub/zz_mv_lit.go:zzMVLit:UpdateSecretRefIfMatches": 1,
			},
			negSrc: `package hub
type holder struct { Decrypt any }
func zzMVLit(s any) {
	_ = map[string]any{"d": s.Encrypt}
	_ = holder{Decrypt: nil}
}
`,
		},
		{
			name:    "method_expression",
			relPath: "pkg/hub/zz_mexpr.go",
			posSrc: `package hub
func zzMExpr(c *ValueCipher) {
	(*ValueCipher).Decrypt(c, "")
	f := (*ValueCipher).DecryptAuthenticated
	_ = f
}
`,
			wantPos: map[string]int{
				"pkg/hub/zz_mexpr.go:zzMExpr:Decrypt":              1,
				"pkg/hub/zz_mexpr.go:zzMExpr:DecryptAuthenticated": 1,
			},
			negSrc: `package hub
func zzMExpr(c *ValueCipher) {
	(*ValueCipher).Encrypt(c, "")
	f := (*ValueCipher).Enabled
	_ = f
}
`,
		},
		{
			name:    "parenthesized_call",
			relPath: "pkg/secret/zz_paren.go",
			posSrc: `package secret
func zzParen(c *ValueCipher) {
	(c.Decrypt)("")
	(DecodeStoredValue)(c, "", "")
}
`,
			wantPos: map[string]int{
				"pkg/secret/zz_paren.go:zzParen:Decrypt":           1,
				"pkg/secret/zz_paren.go:zzParen:DecodeStoredValue": 1,
			},
			negSrc: `package secret
func zzParen(c *ValueCipher) {
	(c.Encrypt)("")
}
`,
		},
		{
			name:    "package_import_alias",
			relPath: "pkg/hub/zz_pkg_alias.go",
			posSrc: `package hub
import sec "github.com/GoogleCloudPlatform/scion/pkg/secret"
func zzPkgAliasCall(c *sec.ValueCipher) {
	sec.DecodeStoredValue(c, "", "")
}
func zzPkgAliasVal() any {
	return sec.DecodeStoredValue
}
`,
			wantPos: map[string]int{
				"pkg/hub/zz_pkg_alias.go:zzPkgAliasCall:DecodeStoredValue": 1,
				"pkg/hub/zz_pkg_alias.go:zzPkgAliasVal:DecodeStoredValue":  1,
			},
			negSrc: `package hub
import sec "github.com/GoogleCloudPlatform/scion/pkg/secret"
func zzPkgAliasNeg(c *sec.ValueCipher) {
	_ = sec.DecryptFailureKind(nil)
}
`,
		},
		{
			name:    "unqualified_function_value_and_dot_import",
			relPath: "pkg/hub/zz_dot_import.go",
			posSrc: `package hub
import . "github.com/GoogleCloudPlatform/scion/pkg/secret"
func zzDotVal() any {
	fn := DecodeStoredValue
	return fn
}
`,
			wantPos: map[string]int{
				"pkg/hub/zz_dot_import.go:zzDotVal:DecodeStoredValue": 1,
			},
			negSrc: `package hub
func zzShadow(DecodeStoredValue int) int {
	return DecodeStoredValue
}
`,
		},
		{
			name:    "type_alias",
			relPath: "pkg/hub/zz_type_alias.go",
			posSrc: `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/secret"
type AliasCipher = secret.ValueCipher
func zzAliasCall(c *AliasCipher) {
	c.Decrypt("")
}
func zzAliasMV(c *AliasCipher) any {
	return c.Decrypt
}
func zzAliasMExpr() any {
	return (*AliasCipher).Decrypt
}
`,
			wantPos: map[string]int{
				"pkg/hub/zz_type_alias.go:zzAliasCall:Decrypt":  1,
				"pkg/hub/zz_type_alias.go:zzAliasMV:Decrypt":    1,
				"pkg/hub/zz_type_alias.go:zzAliasMExpr:Decrypt": 1,
			},
			negSrc: `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/secret"
type AliasCipher = secret.ValueCipher
func zzAliasNeg(c *AliasCipher) {
	c.Encrypt("")
}
`,
		},
		{
			name:    "embedded_field",
			relPath: "pkg/hub/zz_embedded.go",
			posSrc: `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/secret"
type cipherWrap struct { *secret.ValueCipher }
func zzEmbedCall(w cipherWrap) {
	w.Decrypt("")
}
func zzEmbedMV(w cipherWrap) any {
	fn := w.Decrypt
	return fn
}
`,
			wantPos: map[string]int{
				"pkg/hub/zz_embedded.go:zzEmbedCall:Decrypt": 1,
				"pkg/hub/zz_embedded.go:zzEmbedMV:Decrypt":   1,
			},
			negSrc: `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/secret"
type cipherWrap struct { *secret.ValueCipher }
func zzEmbedNeg(w cipherWrap) {
	w.Encrypt("")
}
`,
		},
		{
			name:    "interface_value",
			relPath: "pkg/hub/zz_iface.go",
			posSrc: `package hub
type localRefStore interface {
	UpdateSecretRefAndClearValueIfMatches()
}
func zzIfaceCall(s localRefStore) {
	s.UpdateSecretRefAndClearValueIfMatches()
}
func zzIfaceMV(s localRefStore) any {
	fn := s.UpdateSecretRefAndClearValueIfMatches
	return fn
}
`,
			wantPos: map[string]int{
				"pkg/hub/zz_iface.go:zzIfaceCall:UpdateSecretRefAndClearValueIfMatches": 1,
				"pkg/hub/zz_iface.go:zzIfaceMV:UpdateSecretRefAndClearValueIfMatches":   1,
			},
			negSrc: `package hub
type localRefStore interface {
	UpdateSecretRefAndClearValueIfMatches()
}
func zzIfaceNeg(s localRefStore) {
	_ = s
}
`,
		},
		{
			name:    "package_level_var_init",
			relPath: "pkg/hub/zz_pkgvar.go",
			posSrc: `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/secret"
var zzGlobalDecrypt = (*secret.ValueCipher).Decrypt
`,
			wantPos: map[string]int{
				"pkg/hub/zz_pkgvar.go:?:Decrypt": 1,
			},
			negSrc: `package hub
import "github.com/GoogleCloudPlatform/scion/pkg/secret"
var zzGlobalEncrypt = (*secret.ValueCipher).Encrypt
`,
		},
	}

	classified := mutationClassificationCounts(MutationClassifications)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			posRoot := t.TempDir()
			writePlantedGoFile(t, posRoot, tc.relPath, tc.posSrc)
			gotPos := discoverMutationCounts(t, posRoot)
			if len(gotPos) != len(tc.wantPos) {
				t.Errorf("positive fixture: got %v, want %v", gotPos, tc.wantPos)
			}
			unclassified := findUnclassifiedMutations(gotPos, classified)
			for key, wantCount := range tc.wantPos {
				if gotPos[key] != wantCount {
					t.Errorf("positive fixture: key %s count=%d, want %d", key, gotPos[key], wantCount)
				}
				if !slices.Contains(unclassified, key) {
					t.Errorf("positive fixture: key %s not flagged as unclassified (%v)", key, unclassified)
				}
			}

			negRoot := t.TempDir()
			writePlantedGoFile(t, negRoot, tc.relPath, tc.negSrc)
			gotNeg := discoverMutationCounts(t, negRoot)
			if len(gotNeg) != 0 {
				t.Errorf("negative fixture: expected 0 discovered sites, got %v", gotNeg)
			}
		})
	}
}

// TestMutationScan_UnclassifiedCallerForEverySymbolFailsDrift proves that a
// new unclassified caller for any symbol in SecurityMutationSymbols is
// discovered and flagged by findUnclassifiedMutations.
func TestMutationScan_UnclassifiedCallerForEverySymbolFailsDrift(t *testing.T) {
	root := t.TempDir()
	rel := "pkg/hub/zz_all_symbols_planted.go"

	var src strings.Builder
	src.WriteString("package hub\n\n")
	symbols := slices.Sorted(func(yield func(string) bool) {
		for sym := range SecurityMutationSymbols {
			if !yield(sym) {
				return
			}
		}
	})
	for _, sym := range symbols {
		src.WriteString("func zzCall_" + sym + "(x any) { x." + sym + "() }\n")
	}
	writePlantedGoFile(t, root, rel, src.String())

	discovered := discoverMutationCounts(t, root)
	unclassified := findUnclassifiedMutations(discovered, mutationClassificationCounts(MutationClassifications))
	for _, sym := range symbols {
		wantKey := rel + ":zzCall_" + sym + ":" + sym
		if discovered[wantKey] != 1 {
			t.Errorf("symbol %s: expected discovered count 1 for %s, got %d", sym, wantKey, discovered[wantKey])
		}
		if !slices.Contains(unclassified, wantKey) {
			t.Errorf("symbol %s: expected %s in unclassified list", sym, wantKey)
		}
	}
}
