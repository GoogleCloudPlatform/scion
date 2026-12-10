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
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func checkSynthetic(t *testing.T, fileName, src string, allow dispatchRoleAllowLists, checkStale bool) ([]finding, []string) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, fileName, src, 0)
	if err != nil {
		t.Fatalf("parse: %v", err)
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
		t.Fatalf("typecheck: %v", err)
	}
	payloadType, err := resolveDispatchPayloadType(pkg)
	if err != nil {
		t.Fatalf("resolveDispatchPayloadType: %v", err)
	}
	return analyzePackages([]checkedPackage{{
		fset:  fset,
		pkg:   pkg,
		info:  info,
		files: map[string]*ast.File{fileName: file},
	}}, payloadType, allow, checkStale)
}

func TestSelfTest(t *testing.T) {
	if err := runSelfTest(); err != nil {
		t.Fatalf("runSelfTest failed: %v", err)
	}
}

func TestCheckDispatchRole_NegativeControlCatchesPlantedWrite(t *testing.T) {
	const src = `package synthetic

type DispatchAgentEventPayload struct {
	AgentRole       string
	AgentRoleSource string
}

type Server struct{}

func (s *Server) nextDispatchRole(p *DispatchAgentEventPayload) {
	p.AgentRole = "baseline"
	p.AgentRoleSource = "installation_default"
}

func (s *Server) validateForAuthoring(p *DispatchAgentEventPayload) {
	// Planted mutant: bypass nextDispatchRole with a direct write.
	p.AgentRole = "full"
}
`
	allow := dispatchRoleAllowLists{
		writeAllowed: map[string]map[string]bool{
			"action_dispatch_agent.go": {"(*Server).nextDispatchRole": true},
		},
	}
	findings, stale := checkSynthetic(t, "action_dispatch_agent.go", src, allow, true)
	if len(stale) != 0 {
		t.Fatalf("unexpected stale allow-list entries: %v", stale)
	}
	if len(findings) != 1 {
		t.Fatalf("expected 1 finding for planted bypass write, got %d: %v", len(findings), findings)
	}
	if findings[0].declKey != "(*Server).validateForAuthoring" {
		t.Fatalf("expected finding in (*Server).validateForAuthoring, got %q", findings[0].declKey)
	}
}

func TestCheckDispatchRole_CleanPassesAndIgnoresUnrelatedStructs(t *testing.T) {
	const src = `package synthetic

type DispatchAgentEventPayload struct {
	AgentRole       string
	AgentRoleSource string
	Task            string
}

type AgentAppliedConfig struct {
	AgentRole string
}

type Server struct{}

func (s *Server) nextDispatchRole(p *DispatchAgentEventPayload) {
	p.AgentRole = "baseline"
	p.AgentRoleSource = "installation_default"
}

func (s *Server) otherFn(p *DispatchAgentEventPayload, cfg *AgentAppliedConfig) {
	p.Task = "ok"
	cfg.AgentRole = "full"
}
`
	allow := dispatchRoleAllowLists{
		writeAllowed: map[string]map[string]bool{
			"action_dispatch_agent.go": {"(*Server).nextDispatchRole": true},
		},
	}
	findings, stale := checkSynthetic(t, "action_dispatch_agent.go", src, allow, true)
	if len(findings) != 0 || len(stale) != 0 {
		t.Fatalf("expected clean pass, got findings=%v stale=%v", findings, stale)
	}
}

func TestCheckDispatchRole_CatchesEmbeddedWrapperAndWholeStructAssign(t *testing.T) {
	const src = `package synthetic

type DispatchAgentEventPayload struct {
	AgentRole       string
	AgentRoleSource string
	Task            string
}

type wrapper struct {
	DispatchAgentEventPayload
}

type Server struct{}

func (s *Server) nextDispatchRole(p *DispatchAgentEventPayload) {
	p.AgentRole = "baseline"
}

func (s *Server) embeddedWrite(w *wrapper) {
	w.AgentRole = "full"
}

func (s *Server) wholeStructCopy(p, other *DispatchAgentEventPayload) {
	*p = *other
}

func (s *Server) wholeStructZeroLit(p *DispatchAgentEventPayload) {
	*p = DispatchAgentEventPayload{Task: p.Task}
}
`
	allow := dispatchRoleAllowLists{
		writeAllowed: map[string]map[string]bool{
			"action_dispatch_agent.go": {"(*Server).nextDispatchRole": true},
		},
	}
	findings, stale := checkSynthetic(t, "action_dispatch_agent.go", src, allow, true)
	if len(stale) != 0 {
		t.Fatalf("unexpected stale entries: %v", stale)
	}
	if len(findings) != 3 {
		t.Fatalf("expected 3 findings (embedded + 2 whole-struct), got %d: %v", len(findings), findings)
	}
}

func TestCheckDispatchRole_LiteralAllowListScopedToKey(t *testing.T) {
	const src = `package synthetic

type DispatchAgentEventPayload struct {
	AgentRole       string
	AgentRoleSource string
}

type Server struct{}

func (s *Server) authorizeInput() DispatchAgentEventPayload {
	return DispatchAgentEventPayload{AgentRole: "baseline", AgentRoleSource: "explicit"}
}
`
	allow := dispatchRoleAllowLists{
		literalAllowed: map[string]map[string]map[string]bool{
			"trigger_authz.go": {
				"(*Server).authorizeInput": {"AgentRole": true},
			},
		},
	}
	findings, stale := checkSynthetic(t, "trigger_authz.go", src, allow, true)
	if len(stale) != 0 {
		t.Fatalf("unexpected stale entries: %v", stale)
	}
	if len(findings) != 1 {
		t.Fatalf("expected 1 finding for disallowed AgentRoleSource literal key, got %d: %v", len(findings), findings)
	}
}

func TestCheckDispatchRole_CatchesWrapperHolderWholeAssignAndSliceCopy(t *testing.T) {
	const src = `package synthetic

type DispatchAgentEventPayload struct {
	AgentRole       string
	AgentRoleSource string
	Task            string
}

type wrapper struct {
	DispatchAgentEventPayload
}

type holder struct {
	P DispatchAgentEventPayload
}

type Server struct{}

func (s *Server) nextDispatchRole(p *DispatchAgentEventPayload) {
	p.AgentRole = "baseline"
}

func (s *Server) wrapperAssign(w, w2 *wrapper) {
	*w = *w2
}

func (s *Server) wrapperLitAssign(w *wrapper, q DispatchAgentEventPayload) {
	*w = wrapper{q}
}

func (s *Server) holderAssign(h, h2 *holder) {
	*h = *h2
}

func (s *Server) sliceCopy(dst, src []DispatchAgentEventPayload) {
	copy(dst, src)
}
`
	allow := dispatchRoleAllowLists{
		writeAllowed: map[string]map[string]bool{
			"action_dispatch_agent.go": {"(*Server).nextDispatchRole": true},
		},
	}
	findings, stale := checkSynthetic(t, "action_dispatch_agent.go", src, allow, true)
	if len(stale) != 0 {
		t.Fatalf("unexpected stale entries: %v", stale)
	}
	if len(findings) != 4 {
		t.Fatalf("expected 4 findings (wrapper assign, wrapper lit, holder assign, slice copy), got %d: %v", len(findings), findings)
	}
}

func TestCheckDispatchRole_SiblingFirepayloadPackageAndBasenameCollision(t *testing.T) {
	tmpDir, err := setupTempFirepayloadModule()
	if err != nil {
		t.Fatalf("setupTempFirepayloadModule: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	var stdout, stderr bytes.Buffer
	code := runInDir(tmpDir, []string{"./pkg/hub/triggerhandlers"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("expected exit 1 for sibling firepayload package, got %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "[plantedDirectWrite]") {
		t.Fatalf("expected plantedDirectWrite finding in sibling firepayload package, got:\n%s", out)
	}
	if !strings.Contains(out, "[(*Server).nextDispatchRole]") {
		t.Fatalf("expected basename-colliding action_dispatch_agent.go in sibling package to be flagged (not allow-listed), got:\n%s", out)
	}

	stdout.Reset()
	stderr.Reset()
	code = runInDir(tmpDir, []string{"./pkg/hub/cleansibling"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0 for clean sibling package, got %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runInDir(tmpDir, []string{"./pkg/hub/unrelated"}, &stdout, &stderr)
	if code != 2 {
		t.Fatalf("expected exit 2 for unrelated package (empty selection), got %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
	}
}

func TestShouldScanPackage(t *testing.T) {
	fpPkg := &packages.Package{PkgPath: firepayloadPkgPath}
	hubPkg := &packages.Package{
		PkgPath: hubPkgPath,
		Imports: map[string]*packages.Package{firepayloadPkgPath: fpPkg},
	}
	directSibling := &packages.Package{
		PkgPath: "github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers",
		Imports: map[string]*packages.Package{firepayloadPkgPath: fpPkg},
	}
	midPkg := &packages.Package{
		PkgPath: "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/mid",
		Imports: map[string]*packages.Package{firepayloadPkgPath: fpPkg},
	}
	transitiveSibling := &packages.Package{
		PkgPath: "github.com/GoogleCloudPlatform/scion/pkg/hub/transitive",
		Imports: map[string]*packages.Package{midPkg.PkgPath: midPkg},
	}
	fakesPkg := &packages.Package{
		PkgPath: hubStoreFakesPkgPath,
		Imports: map[string]*packages.Package{firepayloadPkgPath: fpPkg},
	}
	unrelatedPkg := &packages.Package{
		PkgPath: "github.com/GoogleCloudPlatform/scion/pkg/hub/permissions",
	}

	cases := []struct {
		name string
		pkg  *packages.Package
		want bool
	}{
		{name: "pkg/hub", pkg: hubPkg, want: true},
		{name: "internal/firepayload itself", pkg: fpPkg, want: true},
		{name: "direct firepayload importer (no hub import)", pkg: directSibling, want: true},
		{name: "transitive firepayload importer (no hub import)", pkg: transitiveSibling, want: true},
		{name: "excluded hubstorefakes", pkg: fakesPkg, want: false},
		{name: "unrelated leaf", pkg: unrelatedPkg, want: false},
		{name: "nil package", pkg: nil, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldScanPackage(tc.pkg); got != tc.want {
				t.Fatalf("shouldScanPackage(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestVerifyExcludedTestSupportInAreaDAG_Tripwire(t *testing.T) {
	if err := verifyExcludedTestSupportInAreaDAG(filepath.Join("..", "areadag", "dag.txt")); err != nil {
		t.Fatalf("real hack/areadag/dag.txt should satisfy tripwire, got: %v", err)
	}

	good := filepath.Join(t.TempDir(), "dag.txt")
	if err := os.WriteFile(good, []byte("# comment\ntestsupport internal/hubstorefakes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyExcludedTestSupportInAreaDAG(good); err != nil {
		t.Fatalf("synthetic testsupport dag.txt should pass, got: %v", err)
	}

	badCases := []struct {
		name    string
		content string
	}{
		{name: "promoted to leaf", content: "leaf internal/hubstorefakes\n"},
		{name: "promoted to area", content: "area internal/hubstorefakes\n"},
		{name: "commented out", content: "# testsupport internal/hubstorefakes\n"},
		{name: "missing", content: "leaf apierr\n"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "dag.txt")
			if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := verifyExcludedTestSupportInAreaDAG(p); err == nil {
				t.Fatalf("expected tripwire failure for %s, got nil", tc.name)
			}
		})
	}
	if err := verifyExcludedTestSupportInAreaDAG(filepath.Join(t.TempDir(), "missing.txt")); err == nil {
		t.Fatal("expected tripwire failure for missing dag.txt, got nil")
	}
}
