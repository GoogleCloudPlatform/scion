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

// Command checkdispatchrole enforces the ptone/scion#9837 §8 structural
// invariant over pkg/hub/...: every write to DispatchAgentEventPayload.AgentRole
// or DispatchAgentEventPayload.AgentRoleSource must go through
// (*Server).nextDispatchRole (with explicit allow-list entries only for the
// one-time audited startup backfill and the authoring input-deserialization
// struct literal passed directly into Validate -> nextDispatchRole).
//
// Checked shapes (tripwire scope, type-based via go/packages + go/types):
//  1. Direct assignment, compound assignment, or address-of targeting
//     DispatchAgentEventPayload.AgentRole or .AgentRoleSource (including
//     through embedded wrappers, resolved via go/types info.Selections and
//     Selection.Index(), so unrelated structs with same-named fields are never
//     flagged).
//  2. Whole-struct assignments (`=`) whose LHS type is or contains
//     DispatchAgentEventPayload by value (including embedded wrappers and
//     named-field holders), plus builtin copy() on slices whose element type
//     contains the payload by value.
//  3. Composite literal of type DispatchAgentEventPayload (or alias/defined
//     type with the same underlying struct) setting AgentRole or
//     AgentRoleSource outside the key-scoped allow-list.
//  4. Stale allow-list check when scanning ./pkg/hub/...: every allow-listed
//     (file, declKey[, field]) must match at least one guarded shape.
//
// Explicitly OUT OF SCOPE for this static tripwire (ptone/scion#9837 §8):
//   - Generic helper functions / generic container methods (e.g.
//     `func set[T any](dst *T, v T) { *dst = v }`, generic slice/struct/copy
//     helpers).
//   - Slice backing-array overwrite via `append(ps[:0], q)`.
//   - Reflection, `json.Unmarshal` into a payload, or map/RawMessage edits of
//     marshalled JSON.
//
// Compensating control: the behavioural registry and seeded property tests in
// pkg/hub/trigger_installation_default_role_test.go
// (TestInstallationAgentDefaultRole_PathRegistryInvariant and
// TestInstallationAgentDefaultRole_PropertyPairing).
//
// Exit codes: 0 pass, 1 findings, 2 could not analyse.
package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	hubPkgPath         = "github.com/GoogleCloudPlatform/scion/pkg/hub"
	firepayloadPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"

	// hubStoreFakesPkgPath is excluded from the dispatch-role scan by exact
	// import path only: it is a testsupport-only store wrapper package declared
	// `testsupport internal/hubstorefakes` in hack/areadag/dag.txt, so
	// production imports are forbidden by check-areadag.
	// verifyExcludedTestSupportInAreaDAG checks hack/areadag/dag.txt at runtime
	// so promoting the package out of testsupport immediately fails the guard.
	hubStoreFakesPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	hubStoreFakesDAGRel  = "internal/hubstorefakes"
)

func isExcludedTestSupportPkg(pkgPath string) bool {
	return pkgPath == hubStoreFakesPkgPath
}

// verifyExcludedTestSupportInAreaDAG confirms that hack/areadag/dag.txt still
// declares internal/hubstorefakes as testsupport. If the package is ever
// promoted to a production area/leaf or removed from testsupport, the guard
// fails closed rather than silently skipping a production package.
func verifyExcludedTestSupportInAreaDAG(dagPath string) error {
	raw, err := os.ReadFile(dagPath)
	if err != nil {
		return fmt.Errorf("read %s to verify %s testsupport declaration: %w", dagPath, hubStoreFakesDAGRel, err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if idx := strings.IndexByte(line, '#'); idx >= 0 {
			line = line[:idx]
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "testsupport" && fields[1] == hubStoreFakesDAGRel {
			return nil
		}
	}
	return fmt.Errorf("%s is not declared as 'testsupport %s' in %s; remove the hubstorefakes exclusion or restore its testsupport declaration", hubStoreFakesPkgPath, hubStoreFakesDAGRel, dagPath)
}

type dispatchRoleAllowLists struct {
	// writeAllowed lists (relFile -> declKey) permitted to assign or take the
	// address of DispatchAgentEventPayload.AgentRole or .AgentRoleSource (or
	// assign a whole DispatchAgentEventPayload value).
	writeAllowed map[string]map[string]bool
	// literalAllowed lists (relFile -> declKey -> fieldName) permitted to
	// construct a DispatchAgentEventPayload composite literal setting that
	// specific guarded field.
	literalAllowed map[string]map[string]map[string]bool
}

func defaultDispatchRoleAllowLists() dispatchRoleAllowLists {
	return dispatchRoleAllowLists{
		writeAllowed: map[string]map[string]bool{
			"action_dispatch_agent.go":              {"(*Server).nextDispatchRole": true},
			"trigger_installation_role_backfill.go": {"(*Server).BackfillInstallationTriggerAgentRoles": true},
		},
		literalAllowed: map[string]map[string]map[string]bool{
			"trigger_authz.go": {
				"(*Server).authorizeTriggerDispatchAgentAuthoring": {"AgentRole": true},
			},
		},
	}
}

type checkedPackage struct {
	fset  *token.FileSet
	pkg   *types.Package
	info  *types.Info
	files map[string]*ast.File
}

type finding struct {
	pos     string
	declKey string
	detail  string
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	return runInDir(".", args, stdout, stderr)
}

func runInDir(dir string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "--self-test" {
		if err := runSelfTest(); err != nil {
			_, _ = fmt.Fprintf(stderr, "check-dispatch-role --self-test FAILED: %v\n", err)
			return 2
		}
		_, _ = fmt.Fprintln(stdout, "check-dispatch-role --self-test: OK")
		return 0
	}

	patterns := args
	defaultScan := len(patterns) == 0
	checkStale := defaultScan
	if defaultScan {
		dagPath := filepath.Join(dir, "hack", "areadag", "dag.txt")
		if err := verifyExcludedTestSupportInAreaDAG(dagPath); err != nil {
			_, _ = fmt.Fprintf(stderr, "check-dispatch-role: %v\n", err)
			return 2
		}
		patterns = []string{"./pkg/hub/..."}
	}

	relBase := filepath.Join(dir, "pkg", "hub")
	if info, err := os.Stat(relBase); err != nil || !info.IsDir() {
		relBase = dir
	}
	absBase, err := filepath.Abs(relBase)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "check-dispatch-role: resolve base dir: %v\n", err)
		return 2
	}

	cfg := &packages.Config{
		Dir: dir,
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedSyntax |
			packages.NeedTypes |
			packages.NeedTypesInfo |
			packages.NeedImports |
			packages.NeedDeps,
		BuildFlags: []string{"-buildvcs=false"},
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "check-dispatch-role: load error: %v\n", err)
		return 2
	}
	if len(pkgs) == 0 {
		_, _ = fmt.Fprintln(stderr, "check-dispatch-role: no packages matched")
		return 2
	}

	var firepayloadPkg *types.Package
	var hubPkg *types.Package
	var targets []checkedPackage
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			for _, e := range p.Errors {
				_, _ = fmt.Fprintf(stderr, "check-dispatch-role: package %s error: %v\n", p.PkgPath, e)
			}
			return 2
		}
		if firepayloadPkg == nil {
			firepayloadPkg = findPackageTransitively(p, firepayloadPkgPath, map[string]bool{})
		}
		if hubPkg == nil {
			hubPkg = findPackageTransitively(p, hubPkgPath, map[string]bool{})
		}
		if shouldScanPackage(p) {
			files := make(map[string]*ast.File, len(p.Syntax))
			for i, f := range p.Syntax {
				filePath := ""
				if p.Fset != nil {
					if tf := p.Fset.File(f.Pos()); tf != nil {
						filePath = tf.Name()
					}
				}
				if filePath == "" && i < len(p.CompiledGoFiles) {
					filePath = p.CompiledGoFiles[i]
				}
				rel, relErr := filepath.Rel(absBase, filePath)
				if relErr != nil {
					_, _ = fmt.Fprintf(stderr, "check-dispatch-role: rel path for %s: %v\n", filePath, relErr)
					return 2
				}
				files[filepath.ToSlash(rel)] = f
			}
			targets = append(targets, checkedPackage{
				fset:  p.Fset,
				pkg:   p.Types,
				info:  p.TypesInfo,
				files: files,
			})
		}
	}
	if len(targets) == 0 {
		_, _ = fmt.Fprintln(stderr, "check-dispatch-role: no target package matching pkg/hub or importing pkg/hub or pkg/hub/internal/firepayload; nothing was analysed")
		return 2
	}
	payloadType, err := resolveDispatchPayloadTypeFromPackages(firepayloadPkg, hubPkg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "check-dispatch-role: %v\n", err)
		return 2
	}

	allow := defaultDispatchRoleAllowLists()
	findings, stale := analyzePackages(targets, payloadType, allow, checkStale)
	if len(findings) == 0 && len(stale) == 0 {
		_, _ = fmt.Fprintf(stdout, "check-dispatch-role: OK (%d package(s) analysed)\n", len(targets))
		return 0
	}
	for _, f := range findings {
		_, _ = fmt.Fprintf(stdout, "%s: [%s] %s\n", f.pos, f.declKey, f.detail)
	}
	for _, s := range stale {
		_, _ = fmt.Fprintf(stdout, "STALE ALLOW-LIST: %s\n", s)
	}
	return 1
}

func importsPackageTransitively(p *packages.Package, wantPkgPath string, seen map[string]bool) bool {
	if p == nil || seen[p.PkgPath] {
		return false
	}
	seen[p.PkgPath] = true
	if p.PkgPath == wantPkgPath {
		return true
	}
	for _, imp := range p.Imports {
		if importsPackageTransitively(imp, wantPkgPath, seen) {
			return true
		}
	}
	return false
}

func findPackageTransitively(p *packages.Package, wantPkgPath string, seen map[string]bool) *types.Package {
	if p == nil || seen[p.PkgPath] {
		return nil
	}
	seen[p.PkgPath] = true
	if p.PkgPath == wantPkgPath && p.Types != nil {
		return p.Types
	}
	for _, imp := range p.Imports {
		if found := findPackageTransitively(imp, wantPkgPath, seen); found != nil {
			return found
		}
	}
	return nil
}

func shouldScanPackage(p *packages.Package) bool {
	if p == nil || isExcludedTestSupportPkg(p.PkgPath) {
		return false
	}
	return p.PkgPath == hubPkgPath ||
		importsPackageTransitively(p, hubPkgPath, map[string]bool{}) ||
		importsPackageTransitively(p, firepayloadPkgPath, map[string]bool{})
}

func resolveDispatchPayloadTypeFromPackages(firepayloadPkg, hubPkg *types.Package) (types.Type, error) {
	if firepayloadPkg != nil {
		return resolveDispatchPayloadType(firepayloadPkg)
	}
	if hubPkg != nil {
		return resolveDispatchPayloadType(hubPkg)
	}
	return nil, fmt.Errorf("neither %s nor %s found in loaded packages", firepayloadPkgPath, hubPkgPath)
}

func resolveDispatchPayloadType(pkg *types.Package) (types.Type, error) {
	obj := pkg.Scope().Lookup("DispatchAgentEventPayload")
	if obj == nil {
		return nil, fmt.Errorf("DispatchAgentEventPayload not found in %s", pkg.Path())
	}
	return obj.Type(), nil
}

func isDispatchPayloadType(t, target types.Type) bool {
	if t == nil || target == nil {
		return false
	}
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	return types.Identical(t, target) || types.Identical(t.Underlying(), target.Underlying())
}

// containsDispatchPayloadByValue reports whether t is target (by value) or a
// struct/array type that contains target by value (through embedded or named
// fields, recursively). Pointers, slices, and maps are skipped because writes
// through them are checked at their own dereference/index/copy sites.
func containsDispatchPayloadByValue(t, target types.Type, seen map[types.Type]bool) bool {
	if t == nil || target == nil {
		return false
	}
	if _, ok := t.(*types.Pointer); ok {
		return false
	}
	if types.Identical(t, target) || types.Identical(t.Underlying(), target.Underlying()) {
		return true
	}
	if seen == nil {
		seen = map[types.Type]bool{}
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if containsDispatchPayloadByValue(u.Field(i).Type(), target, seen) {
				return true
			}
		}
	case *types.Array:
		return containsDispatchPayloadByValue(u.Elem(), target, seen)
	}
	return false
}

func isGuardedField(name string) bool {
	return name == "AgentRole" || name == "AgentRoleSource"
}

func declKeyForFunc(fn *ast.FuncDecl) string {
	if fn == nil {
		return "<pkg-init>"
	}
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return "(" + exprTypeName(fn.Recv.List[0].Type) + ")." + fn.Name.Name
}

func exprTypeName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return "*" + exprTypeName(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.IndexExpr:
		return exprTypeName(x.X)
	case *ast.IndexListExpr:
		return exprTypeName(x.X)
	default:
		return fmt.Sprintf("%T", e)
	}
}

func analyzePackages(
	pkgs []checkedPackage,
	payloadType types.Type,
	allow dispatchRoleAllowLists,
	checkStale bool,
) ([]finding, []string) {
	var findings []finding
	matchedWrite := map[string]bool{}
	matchedLiteral := map[string]bool{}

	for _, cp := range pkgs {
		fileNames := make([]string, 0, len(cp.files))
		for name := range cp.files {
			fileNames = append(fileNames, name)
		}
		sort.Strings(fileNames)

		for _, fileName := range fileNames {
			f := cp.files[fileName]
			for _, decl := range f.Decls {
				declKey := "<pkg-level>"
				if fn, ok := decl.(*ast.FuncDecl); ok {
					declKey = declKeyForFunc(fn)
				}
				inspectDecl(cp.fset, cp.info, payloadType, fileName, declKey, decl, allow, matchedWrite, matchedLiteral, &findings)
			}
		}
	}

	var stale []string
	if checkStale {
		for file, decls := range allow.writeAllowed {
			for d := range decls {
				key := file + "::" + d
				if !matchedWrite[key] {
					stale = append(stale, fmt.Sprintf("writeAllowed %s (%s) matched no guarded write", file, d))
				}
			}
		}
		for file, decls := range allow.literalAllowed {
			for d, fields := range decls {
				for field := range fields {
					key := file + "::" + d + "::" + field
					if !matchedLiteral[key] {
						stale = append(stale, fmt.Sprintf("literalAllowed %s (%s.%s) matched no guarded literal", file, d, field))
					}
				}
			}
		}
		sort.Strings(stale)
	}
	return findings, stale
}

func inspectDecl(
	fset *token.FileSet,
	info *types.Info,
	payloadType types.Type,
	fileName, declKey string,
	decl ast.Decl,
	allow dispatchRoleAllowLists,
	matchedWrite, matchedLiteral map[string]bool,
	findings *[]finding,
) {
	isWriteAllowed := allow.writeAllowed[fileName][declKey]
	allowedLiteralFields := allow.literalAllowed[fileName][declKey]

	recordWrite := func(pos token.Pos, field string) {
		if isWriteAllowed {
			matchedWrite[fileName+"::"+declKey] = true
			return
		}
		*findings = append(*findings, finding{
			pos:     fset.Position(pos).String(),
			declKey: declKey,
			detail:  fmt.Sprintf("direct write/address-of DispatchAgentEventPayload.%s outside (*Server).nextDispatchRole", field),
		})
	}

	recordLiteral := func(pos token.Pos, field string) {
		isFieldLiteralAllowed := allowedLiteralFields[field]
		if isFieldLiteralAllowed || isWriteAllowed {
			if isFieldLiteralAllowed {
				matchedLiteral[fileName+"::"+declKey+"::"+field] = true
			}
			if isWriteAllowed {
				matchedWrite[fileName+"::"+declKey] = true
			}
			return
		}
		*findings = append(*findings, finding{
			pos:     fset.Position(pos).String(),
			declKey: declKey,
			detail:  fmt.Sprintf("DispatchAgentEventPayload composite literal sets %s outside allow-list", field),
		})
	}

	checkGuardedSelector := func(expr ast.Expr) (string, bool) {
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok || !isGuardedField(sel.Sel.Name) {
			return "", false
		}
		if s, ok := info.Selections[sel]; ok && s != nil {
			owner := s.Recv()
			idx := s.Index()
			if len(idx) > 1 {
				for _, step := range idx[:len(idx)-1] {
					if ptr, ok := owner.(*types.Pointer); ok {
						owner = ptr.Elem()
					}
					st, ok := owner.Underlying().(*types.Struct)
					if !ok || step < 0 || step >= st.NumFields() {
						return "", false
					}
					owner = st.Field(step).Type()
				}
			}
			if isDispatchPayloadType(owner, payloadType) {
				return sel.Sel.Name, true
			}
		}
		return "", false
	}

	ast.Inspect(decl, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				if field, ok := checkGuardedSelector(lhs); ok {
					recordWrite(lhs.Pos(), field)
					continue
				}
				if node.Tok == token.ASSIGN && containsDispatchPayloadByValue(info.TypeOf(lhs), payloadType, nil) {
					recordWrite(lhs.Pos(), "<whole-struct>")
				}
			}
		case *ast.CallExpr:
			if ident, ok := node.Fun.(*ast.Ident); ok && len(node.Args) >= 1 {
				if b, ok := info.Uses[ident].(*types.Builtin); ok && b.Name() == "copy" {
					if dstType := info.TypeOf(node.Args[0]); dstType != nil {
						if sl, ok := dstType.Underlying().(*types.Slice); ok && containsDispatchPayloadByValue(sl.Elem(), payloadType, nil) {
							recordWrite(node.Pos(), "<slice-copy>")
						}
					}
				}
			}
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				if field, ok := checkGuardedSelector(node.X); ok {
					recordWrite(node.Pos(), field)
				}
			}
		case *ast.CompositeLit:
			litType := info.TypeOf(node)
			if !isDispatchPayloadType(litType, payloadType) {
				return true
			}
			for _, elt := range node.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					// Unkeyed DispatchAgentEventPayload literal is always forbidden outside allow-list.
					recordLiteral(elt.Pos(), "<unkeyed>")
					continue
				}
				if key, ok := kv.Key.(*ast.Ident); ok && isGuardedField(key.Name) {
					recordLiteral(kv.Pos(), key.Name)
				}
			}
		}
		return true
	})
}

type mapImporter struct {
	pkgs     map[string]*types.Package
	fallback types.Importer
}

func (m mapImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := m.pkgs[path]; ok {
		return pkg, nil
	}
	return m.fallback.Import(path)
}

func writeTempModuleFile(root, relPath, content string) error {
	full := filepath.Join(root, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	return os.WriteFile(full, []byte(content), 0o600)
}

func setupTempFirepayloadModule() (string, error) {
	tmpDir, err := os.MkdirTemp("", "checkdispatchrole-selftest-*")
	if err != nil {
		return "", err
	}
	files := map[string]string{
		"go.mod": "module github.com/GoogleCloudPlatform/scion\n\ngo 1.24.0\n",
		"pkg/hub/internal/firepayload/fire_payloads.go": `package firepayload

type DispatchAgentEventPayload struct {
	AgentRole       string
	AgentRoleSource string
	Task            string
}
`,
		"pkg/hub/triggerhandlers/action_dispatch_agent.go": `package triggerhandlers

import "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"

type Server struct{}

func (s *Server) nextDispatchRole(p *firepayload.DispatchAgentEventPayload) {
	p.AgentRole = "full"
}

func plantedDirectWrite(p *firepayload.DispatchAgentEventPayload) {
	p.AgentRole = "full"
}
`,
		"pkg/hub/cleansibling/clean.go": `package cleansibling

import "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"

func readOnlyAndTaskWrite(p *firepayload.DispatchAgentEventPayload) string {
	p.Task = "ok"
	return p.AgentRole + ":" + p.AgentRoleSource
}
`,
		"pkg/hub/unrelated/unrelated.go": `package unrelated

func noop() {}
`,
	}
	for rel, content := range files {
		if err := writeTempModuleFile(tmpDir, rel, content); err != nil {
			_ = os.RemoveAll(tmpDir)
			return "", err
		}
	}
	return tmpDir, nil
}

// runSelfTest verifies:
//  1. A synthetic in-memory package with 12 planted violations across all
//     guarded shapes (and unrelated structs ignored).
//  2. A multi-package in-memory check where a sibling package imports only
//     pkg/hub/internal/firepayload (not pkg/hub), including a basename-colliding
//     file named action_dispatch_agent.go that must NOT match pkg/hub's
//     allow-list entry.
//  3. End-to-end packages.Load execution via runInDir in a temporary scion
//     module confirming sibling firepayload importers (without pkg/hub) are
//     scanned, basename collisions are flagged (exit 1), clean siblings pass
//     (exit 0), and unrelated packages fail closed with empty selection (exit 2).
func runSelfTest() error {
	if err := runSyntheticSinglePkgSelfTest(); err != nil {
		return err
	}
	if err := runSyntheticSiblingFirepayloadSelfTest(); err != nil {
		return err
	}
	tmpDir, err := setupTempFirepayloadModule()
	if err != nil {
		return fmt.Errorf("setup temp module for end-to-end self-test: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	var outBuf, errBuf bytes.Buffer
	if got := runInDir(tmpDir, []string{"./pkg/hub/triggerhandlers"}, &outBuf, &errBuf); got != 1 {
		return fmt.Errorf("sibling firepayload fixture gave exit %d, want 1 (stdout=%q stderr=%q)", got, outBuf.String(), errBuf.String())
	}
	out := outBuf.String()
	if !strings.Contains(out, "[plantedDirectWrite]") || !strings.Contains(out, "[(*Server).nextDispatchRole]") {
		return fmt.Errorf("sibling firepayload fixture missing expected findings (direct write + basename collision); got:\n%s", out)
	}

	outBuf.Reset()
	errBuf.Reset()
	if got := runInDir(tmpDir, []string{"./pkg/hub/cleansibling"}, &outBuf, &errBuf); got != 0 {
		return fmt.Errorf("clean sibling fixture gave exit %d, want 0 (stdout=%q stderr=%q)", got, outBuf.String(), errBuf.String())
	}

	outBuf.Reset()
	errBuf.Reset()
	if got := runInDir(tmpDir, []string{"./pkg/hub/unrelated"}, &outBuf, &errBuf); got != 2 {
		return fmt.Errorf("empty selection gave exit %d, want 2 (stdout=%q stderr=%q)", got, outBuf.String(), errBuf.String())
	}
	return nil
}

func runSyntheticSinglePkgSelfTest() error {
	const src = `package synthetic

type DispatchAgentEventPayload struct {
	AgentRole       string
	AgentRoleSource string
	Task            string
}

type UnrelatedConfig struct {
	AgentRole       string
	AgentRoleSource string
}

type EmbeddedWrapper struct {
	DispatchAgentEventPayload
}

type Holder struct {
	P DispatchAgentEventPayload
}

type Server struct{}

func (s *Server) nextDispatchRole(p *DispatchAgentEventPayload) {
	p.AgentRole = "baseline"
	p.AgentRoleSource = "installation_default"
}

func (s *Server) rogueWriter(p, other *DispatchAgentEventPayload, w, w2 *EmbeddedWrapper, h, h2 *Holder, dst, src []DispatchAgentEventPayload) {
	p.AgentRole = "full"
	p.AgentRoleSource = "explicit"
	_ = &p.AgentRole
	w.AgentRole = "full"
	*p = *other
	*p = DispatchAgentEventPayload{Task: p.Task}
	*w = *w2
	*w = EmbeddedWrapper{*other}
	*h = *h2
	copy(dst, src)
}

func (s *Server) rogueLiteral() DispatchAgentEventPayload {
	return DispatchAgentEventPayload{AgentRole: "full"}
}

func (s *Server) partialLiteralAllowed() DispatchAgentEventPayload {
	return DispatchAgentEventPayload{AgentRole: "baseline", AgentRoleSource: "explicit"}
}

func (s *Server) unrelatedWriter(u *UnrelatedConfig) {
	u.AgentRole = "full"
	u.AgentRoleSource = "explicit"
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "action_dispatch_agent.go", src, 0)
	if err != nil {
		return fmt.Errorf("parse synthetic: %w", err)
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	conf := types.Config{Importer: importer.Default()}
	pkg, err := conf.Check("synthetic", fset, []*ast.File{file}, info)
	if err != nil {
		return fmt.Errorf("typecheck synthetic: %w", err)
	}
	payloadType, err := resolveDispatchPayloadTypeFromPackages(nil, pkg)
	if err != nil {
		return err
	}
	allow := dispatchRoleAllowLists{
		writeAllowed: map[string]map[string]bool{
			"action_dispatch_agent.go": {"(*Server).nextDispatchRole": true},
		},
		literalAllowed: map[string]map[string]map[string]bool{
			"action_dispatch_agent.go": {
				"(*Server).partialLiteralAllowed": {"AgentRole": true},
			},
		},
	}
	findings, stale := analyzePackages([]checkedPackage{{
		fset:  fset,
		pkg:   pkg,
		info:  info,
		files: map[string]*ast.File{"action_dispatch_agent.go": file},
	}}, payloadType, allow, true)
	if len(stale) != 0 {
		return fmt.Errorf("unexpected stale entries: %v", stale)
	}
	if len(findings) != 12 {
		return fmt.Errorf("expected 12 planted findings (2 writes + 1 addr-of + 1 embedded + 2 whole-struct + 2 wrapper whole-struct + 1 holder whole-struct + 1 slice copy + 1 rogue literal + 1 disallowed literal key), got %d: %v", len(findings), findings)
	}
	for _, f := range findings {
		if f.declKey == "(*Server).unrelatedWriter" || f.declKey == "(*Server).nextDispatchRole" {
			return fmt.Errorf("false positive in %s: %s", f.declKey, f.detail)
		}
	}
	return nil
}

func runSyntheticSiblingFirepayloadSelfTest() error {
	const firepayloadSrc = `package firepayload

type DispatchAgentEventPayload struct {
	AgentRole       string
	AgentRoleSource string
	Task            string
}
`
	const siblingHandlersSrc = `package triggerhandlers

import "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"

type Service struct{}

func (s *Service) rogueWrite(p *firepayload.DispatchAgentEventPayload) {
	p.AgentRole = "full"
}
`
	const siblingCollisionSrc = `package triggerhandlers

import "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"

type Server struct{}

func (s *Server) nextDispatchRole(p *firepayload.DispatchAgentEventPayload) {
	p.AgentRole = "full"
}
`
	fset := token.NewFileSet()
	fpFile, err := parser.ParseFile(fset, "internal/firepayload/fire_payloads.go", firepayloadSrc, 0)
	if err != nil {
		return fmt.Errorf("parse synthetic firepayload: %w", err)
	}
	fpConf := types.Config{Importer: importer.Default()}
	fpPkg, err := fpConf.Check(firepayloadPkgPath, fset, []*ast.File{fpFile}, nil)
	if err != nil {
		return fmt.Errorf("typecheck synthetic firepayload: %w", err)
	}

	hFile, err := parser.ParseFile(fset, "triggerhandlers/handlers.go", siblingHandlersSrc, 0)
	if err != nil {
		return fmt.Errorf("parse synthetic sibling handlers: %w", err)
	}
	cFile, err := parser.ParseFile(fset, "triggerhandlers/action_dispatch_agent.go", siblingCollisionSrc, 0)
	if err != nil {
		return fmt.Errorf("parse synthetic sibling collision: %w", err)
	}
	sibInfo := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	sibConf := types.Config{
		Importer: mapImporter{
			pkgs:     map[string]*types.Package{firepayloadPkgPath: fpPkg},
			fallback: importer.Default(),
		},
	}
	sibPkg, err := sibConf.Check("github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers", fset, []*ast.File{hFile, cFile}, sibInfo)
	if err != nil {
		return fmt.Errorf("typecheck synthetic sibling: %w", err)
	}

	payloadType, err := resolveDispatchPayloadTypeFromPackages(fpPkg, nil)
	if err != nil {
		return err
	}
	findings, stale := analyzePackages([]checkedPackage{{
		fset: fset,
		pkg:  sibPkg,
		info: sibInfo,
		files: map[string]*ast.File{
			"triggerhandlers/handlers.go":              hFile,
			"triggerhandlers/action_dispatch_agent.go": cFile,
		},
	}}, payloadType, defaultDispatchRoleAllowLists(), false)
	if len(stale) != 0 {
		return fmt.Errorf("unexpected stale entries in sibling self-test: %v", stale)
	}
	if len(findings) != 2 {
		return fmt.Errorf("expected 2 findings in sibling firepayload self-test (rogueWrite + basename-colliding nextDispatchRole), got %d: %v", len(findings), findings)
	}
	return nil
}
