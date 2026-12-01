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

	"golang.org/x/tools/go/packages"
)

const hubPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub"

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
	if len(args) == 1 && args[0] == "--self-test" {
		if err := runSelfTest(); err != nil {
			_, _ = fmt.Fprintf(stderr, "check-dispatch-role --self-test FAILED: %v\n", err)
			return 2
		}
		_, _ = fmt.Fprintln(stdout, "check-dispatch-role --self-test: OK")
		return 0
	}

	patterns := args
	checkStale := false
	if len(patterns) == 0 {
		patterns = []string{"./pkg/hub/..."}
		checkStale = true
	}

	cfg := &packages.Config{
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

	var hubPkg *types.Package
	var targets []checkedPackage
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			for _, e := range p.Errors {
				_, _ = fmt.Fprintf(stderr, "check-dispatch-role: package %s error: %v\n", p.PkgPath, e)
			}
			return 2
		}
		if p.PkgPath == hubPkgPath {
			hubPkg = p.Types
		} else if imp, ok := p.Imports[hubPkgPath]; ok && hubPkg == nil {
			hubPkg = imp.Types
		}
		if p.PkgPath == hubPkgPath || importsHub(p) {
			files := make(map[string]*ast.File, len(p.Syntax))
			for i, f := range p.Syntax {
				name := filepath.Base(p.CompiledGoFiles[i])
				files[name] = f
			}
			targets = append(targets, checkedPackage{
				fset:  p.Fset,
				pkg:   p.Types,
				info:  p.TypesInfo,
				files: files,
			})
		}
	}
	if hubPkg == nil {
		_, _ = fmt.Fprintln(stderr, "check-dispatch-role: github.com/GoogleCloudPlatform/scion/pkg/hub not found in loaded packages")
		return 2
	}
	payloadType, err := resolveDispatchPayloadType(hubPkg)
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

func importsHub(p *packages.Package) bool {
	if p == nil {
		return false
	}
	_, ok := p.Imports[hubPkgPath]
	return ok
}

func resolveDispatchPayloadType(hubPkg *types.Package) (types.Type, error) {
	obj := hubPkg.Scope().Lookup("DispatchAgentEventPayload")
	if obj == nil {
		return nil, fmt.Errorf("DispatchAgentEventPayload not found in %s", hubPkg.Path())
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

// runSelfTest type-checks a synthetic in-memory package with planted violations
// and confirms the checker catches every guarded shape while ignoring unrelated
// structs.
func runSelfTest() error {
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
	payloadType, err := resolveDispatchPayloadType(pkg)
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
