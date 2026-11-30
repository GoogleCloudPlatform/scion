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
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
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
