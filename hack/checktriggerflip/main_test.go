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
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func repoRootFromTest(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

// TestCheckTriggerFlip_SelfTest runs the embedded negative-control self-test
// (missing gate on Create/Update/UpdateStatus/Delete, non-dominating
// `_ = s.agentAuthoringFlip(...)`, allow-listed function taking *http.Request,
// and positive control).
func TestCheckTriggerFlip_SelfTest(t *testing.T) {
	var buf bytes.Buffer
	rc := runSelfTest(repoRootFromTest(t), &buf)
	if rc != 0 {
		t.Fatalf("runSelfTest exited %d:\n%s", rc, buf.String())
	}
	if !strings.Contains(buf.String(), "14/14 negative controls caught") {
		t.Fatalf("unexpected self-test output:\n%s", buf.String())
	}
}

// TestCheckTriggerFlip_AllowListedSystemActorInvariant pins the architect's
// pre-freeze condition:
//  1. Every function in nonAuthoringTriggerWriteAllowed in the real pkg/hub
//     tree takes NO principal-bearing or HTTP-request parameter.
//  2. Negative control: a sibling allow-listed function taking an Identity or
//     *http.Request parameter MUST fail the check.
func TestCheckTriggerFlip_AllowListedSystemActorInvariant(t *testing.T) {
	root := repoRootFromTest(t)

	// 1. Live tree check: all allow-listed functions pass system-actor check &
	// all pkg/hub trigger write sites pass.
	findings, err := loadAndCheck(root, "./pkg/hub/...", nonAuthoringTriggerWriteAllowed, true)
	if err != nil {
		t.Fatalf("loadAndCheck(pkg/hub/...): %v", err)
	}
	if len(findings) > 0 {
		t.Fatalf("unexpected findings on pkg/hub/...:\n%s", strings.Join(findings, "\n"))
	}

	// 2. Negative control: synthetic sibling functions taking Identity and
	// *http.Request, placed in the allow-list, MUST fail.
	tmpDir := t.TempDir()
	goMod := "module negctrl\n\ngo 1.24\n\nrequire github.com/GoogleCloudPlatform/scion v0.0.0\n\nreplace github.com/GoogleCloudPlatform/scion => " + root + "\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	src := `package negctrl

import (
	"context"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type agentAuthoringFlipOutcome int
const (
	agentAuthoringFlipDirect agentAuthoringFlipOutcome = iota
	agentAuthoringFlipHandled
)

type Identity interface{ ID() string }
type Server struct{}
func (s *Server) agentAuthoringFlip() agentAuthoringFlipOutcome { return agentAuthoringFlipDirect }

func (s *Server) allowListedSystemOK(ctx context.Context, tx store.Store, id string) error {
	return tx.DeleteTrigger(ctx, id, 0)
}

func (s *Server) allowListedBadIdentity(ctx context.Context, ident Identity, tx store.Store, id string) error {
	_ = ident
	return tx.DeleteTrigger(ctx, id, 0)
}

func (s *Server) allowListedBadRequest(r *http.Request, tx store.Store, id string) error {
	return tx.DeleteTrigger(r.Context(), id, 0)
}
`
	srcPath := filepath.Join(tmpDir, "negctrl.go")
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		t.Fatalf("write negctrl.go: %v", err)
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps,
		Dir: tmpDir,
		Env: append(os.Environ(), "GOFLAGS=-mod=mod"),
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	var storePkg *types.Package
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			t.Fatalf("type-check errors: %v", p.Errors)
		}
		packages.Visit([]*packages.Package{p}, func(dep *packages.Package) bool {
			if dep.PkgPath == storePkgPath {
				storePkg = dep.Types
			}
			return true
		}, nil)
	}
	targets, err := resolveTriggerFlipTargets(storePkg, map[string]*types.Package{pkgs[0].PkgPath: pkgs[0].Types}, []triggerFlipGateSpec{
		{
			pkgPath:   pkgs[0].PkgPath,
			typeName:  "Server",
			method:    "agentAuthoringFlip",
			kind:      gateKindMethod,
			constPkg:  pkgs[0].PkgPath,
			constName: "agentAuthoringFlipHandled",
			required:  true,
		},
	})
	if err != nil {
		t.Fatalf("resolveTriggerFlipTargets: %v", err)
	}
	allow := map[string]map[string]bool{
		filepath.ToSlash(srcPath): {
			"(*Server).allowListedSystemOK":    true,
			"(*Server).allowListedBadIdentity": true,
			"(*Server).allowListedBadRequest":  true,
		},
	}
	got := analyzePackages(pkgs, "", targets, allow, true)
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, "allowListedSystemOK") {
		t.Fatalf("system-actor allow-listed function unexpectedly flagged:\n%s", joined)
	}
	if !strings.Contains(joined, "allow-listed (*Server).allowListedBadIdentity takes principal-bearing/request parameter(s)") {
		t.Fatalf("expected Identity negative control to fail, got:\n%s", joined)
	}
	if !strings.Contains(joined, "allow-listed (*Server).allowListedBadRequest takes principal-bearing/request parameter(s)") {
		t.Fatalf("expected *http.Request negative control to fail, got:\n%s", joined)
	}
	if len(got) != 2 {
		t.Fatalf("expected exactly 2 findings, got %d:\n%s", len(got), joined)
	}
}

// TestCheckTriggerFlip_DominanceAndValueEdgeCases verifies CFG dominance and
// method-value/alias edge cases beyond the embedded --self-test fixture:
//   - unreachable-branch gate (`if false { if gate == handled { return nil } }`)
//   - mutator called inside the gate's own true branch (not reached via false edge)
//   - gate with `break` inside a loop (falls through to call after loop)
//   - gate with inner `if` where only one arm returns (falls through)
//   - method value in a composite literal
//   - method expression (`store.TriggerStore.UpdateTrigger`)
//   - package-level var referencing a mutator
//   - positive controls: `os.Exit` / `log.Fatal`, `else` arm after gate, `WithTx` closure after gate
func TestCheckTriggerFlip_DominanceAndValueEdgeCases(t *testing.T) {
	root := repoRootFromTest(t)
	tmpDir := t.TempDir()
	goMod := "module edgecases\n\ngo 1.24\n\nrequire github.com/GoogleCloudPlatform/scion v0.0.0\n\nreplace github.com/GoogleCloudPlatform/scion => " + root + "\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	src := `package edgecases

import (
	"context"
	"log"
	"os"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type agentAuthoringFlipOutcome int

const (
	agentAuthoringFlipDirect agentAuthoringFlipOutcome = iota
	agentAuthoringFlipHandled
)

type Server struct{}

func (s *Server) agentAuthoringFlip() agentAuthoringFlipOutcome { return agentAuthoringFlipDirect }

// Package-level mutator reference must fail.
var badPkgLevelRef = store.TriggerStore.UpdateTrigger // WANT: referenced as a method value/alias

// Unreachable-branch gate mutant from ptone/scion#10675 must fail.
func (s *Server) badUnreachableBranchGate(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if false {
		if s.agentAuthoringFlip() == agentAuthoringFlipHandled {
			return nil
		}
	}
	return tx.UpdateTrigger(ctx, tr, store.TriggerFieldMask{}, 1, nil) // WANT: not dominated (gate at line
}

// Mutator inside the gate's own true branch must fail.
func (s *Server) badMutatorInGateTrueBranch(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if s.agentAuthoringFlip() == agentAuthoringFlipHandled {
		_ = tx.CreateTrigger(ctx, tr) // WANT: not dominated (gate at line
		return nil
	}
	return nil
}

// Gate using break inside a loop does not terminate the function.
func (s *Server) badLoopBreakGate(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	for i := 0; i < 1; i++ {
		if s.agentAuthoringFlip() == agentAuthoringFlipHandled {
			break
		}
	}
	return tx.CreateTrigger(ctx, tr) // WANT: not dominated (gate at line
}

// Gate whose true branch has a one-armed inner if falls through.
func (s *Server) badPartialInnerReturnGate(ctx context.Context, tx store.Store, tr *store.Trigger, cond bool) error {
	if s.agentAuthoringFlip() == agentAuthoringFlipHandled {
		if cond {
			return nil
		}
	}
	return tx.CreateTrigger(ctx, tr) // WANT: not dominated (gate at line
}

type mutHolder struct {
	fn func(context.Context, *store.Trigger) error
}

// Method value inside a composite literal must fail.
func (s *Server) badCompositeLiteralMethodValue(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if s.agentAuthoringFlip() == agentAuthoringFlipHandled {
		return nil
	}
	h := mutHolder{fn: tx.CreateTrigger} // WANT: referenced as a method value/alias
	return h.fn(ctx, tr)
}

// Method expression must fail.
func (s *Server) badMethodExpr(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	f := store.TriggerStore.CreateTrigger // WANT: referenced as a method value/alias
	return f(tx, ctx, tr)
}

// Positive: os.Exit terminates the gate's true branch.
func (s *Server) goodOsExit(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if s.agentAuthoringFlip() == agentAuthoringFlipHandled {
		os.Exit(1)
	}
	return tx.CreateTrigger(ctx, tr)
}

// Positive: log.Fatal terminates the gate's true branch.
func (s *Server) goodLogFatal(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if s.agentAuthoringFlip() == agentAuthoringFlipHandled {
		log.Fatal("handled")
	}
	return tx.CreateTrigger(ctx, tr)
}

// Positive: mutator in the else branch of a terminating gate is dominated.
func (s *Server) goodElseBranch(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if s.agentAuthoringFlip() == agentAuthoringFlipHandled {
		return nil
	} else {
		return tx.CreateTrigger(ctx, tr)
	}
}

// Positive: mutator inside a WithTx closure after a dominating gate is dominated.
func (s *Server) goodWithTxAfterGate(ctx context.Context, st store.Store, tr *store.Trigger) error {
	if s.agentAuthoringFlip() == agentAuthoringFlipHandled {
		return nil
	}
	return st.WithTx(ctx, func(tx store.Store) error {
		return tx.CreateTrigger(ctx, tr)
	})
}
`
	srcPath := filepath.Join(tmpDir, "edgecases.go")
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		t.Fatalf("write edgecases.go: %v", err)
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps,
		Dir: tmpDir,
		Env: append(os.Environ(), "GOFLAGS=-mod=mod"),
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	var storePkg *types.Package
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			t.Fatalf("type-check errors: %v", p.Errors)
		}
		packages.Visit([]*packages.Package{p}, func(dep *packages.Package) bool {
			if dep.PkgPath == storePkgPath {
				storePkg = dep.Types
			}
			return true
		}, nil)
	}
	targets, err := resolveTriggerFlipTargets(storePkg, map[string]*types.Package{pkgs[0].PkgPath: pkgs[0].Types}, []triggerFlipGateSpec{
		{
			pkgPath:   pkgs[0].PkgPath,
			typeName:  "Server",
			method:    "agentAuthoringFlip",
			kind:      gateKindMethod,
			constPkg:  pkgs[0].PkgPath,
			constName: "agentAuthoringFlipHandled",
			required:  true,
		},
	})
	if err != nil {
		t.Fatalf("resolveTriggerFlipTargets: %v", err)
	}
	findings := analyzePackages(pkgs, "", targets, nil, false)
	wantByLine := parseWantMarkers([]byte(src))
	gotByLine := make(map[int][]string)
	for _, f := range findings {
		ln, ok := findingLine(f)
		if !ok {
			t.Fatalf("unparsed finding: %s", f)
		}
		gotByLine[ln] = append(gotByLine[ln], f)
	}
	for ln, wantSubstr := range wantByLine {
		got := gotByLine[ln]
		if len(got) == 0 {
			t.Errorf("line %d: missing expected finding (%q)\nall findings:\n%s", ln, wantSubstr, strings.Join(findings, "\n"))
			continue
		}
		if wantSubstr != "" {
			matched := false
			for _, g := range got {
				if strings.Contains(g, wantSubstr) {
					matched = true
					break
				}
			}
			if !matched {
				t.Errorf("line %d: expected substring %q, got %v", ln, wantSubstr, got)
			}
		}
	}
	for ln, got := range gotByLine {
		if _, ok := wantByLine[ln]; !ok {
			t.Errorf("line %d: unexpected finding(s): %v", ln, got)
		}
	}
}

// TestCheckTriggerFlip_TableGateSpecs verifies the table-driven gate-spec
// contract:
//   - (a) dominating triggerServiceDeps.AgentAuthoringFlip() == AgentAuthoringFlipHandled passes,
//   - (b) non-dominating sibling-branch call flags,
//   - (c) cross-mismatched gate/const pair (even when sharing the same Go type) flags,
//   - (d) missing required iface gate spec exits 2 (fail closed).
func TestCheckTriggerFlip_TableGateSpecs(t *testing.T) {
	root := repoRootFromTest(t)
	tmpDir := t.TempDir()
	goMod := "module gatepair\n\ngo 1.24\n\nrequire github.com/GoogleCloudPlatform/scion v0.0.0\n\nreplace github.com/GoogleCloudPlatform/scion => " + root + "\n"
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	src := `package gatepair

import (
	"context"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Shared outcome type so cross-mismatched comparisons compile and prove
// condMatchesGate pairs each gate with its own handled constant.
type sharedFlipOutcome int

const (
	flipContinue sharedFlipOutcome = iota
	serverFlipHandled
	depsFlipHandled
)

type Server struct{}

func (s *Server) agentAuthoringFlip() sharedFlipOutcome { return flipContinue }

type triggerServiceDeps interface {
	AgentAuthoringFlip() sharedFlipOutcome
}

type triggerService struct {
	d triggerServiceDeps
}

// Positive: dominating iface gate with its own handled const passes.
func (svc triggerService) goodIfaceGate(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if svc.d.AgentAuthoringFlip() == depsFlipHandled {
		return nil
	}
	return tx.CreateTrigger(ctx, tr)
}

// Negative: non-dominating sibling-branch iface gate flags.
func (svc triggerService) badIfaceSiblingBranch(ctx context.Context, tx store.Store, tr *store.Trigger, cond bool) error {
	if cond {
		if svc.d.AgentAuthoringFlip() == depsFlipHandled {
			return nil
		}
	}
	return tx.UpdateTrigger(ctx, tr, store.TriggerFieldMask{}, 1, nil) // WANT: not dominated (gate at line
}

// Negative: cross-mismatch (iface gate compared against server handled const) flags.
func (svc triggerService) badCrossMismatchIfaceWithServerConst(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if svc.d.AgentAuthoringFlip() == serverFlipHandled {
		return nil
	}
	return tx.CreateTrigger(ctx, tr) // WANT: (triggerService).badCrossMismatchIfaceWithServerConst calls CreateTrigger
}

// Negative: cross-mismatch (server gate compared against iface handled const) flags.
func (s *Server) badCrossMismatchServerWithIfaceConst(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if s.agentAuthoringFlip() == depsFlipHandled {
		return nil
	}
	return tx.CreateTrigger(ctx, tr) // WANT: (*Server).badCrossMismatchServerWithIfaceConst calls CreateTrigger
}
`
	srcPath := filepath.Join(tmpDir, "gatepair.go")
	if err := os.WriteFile(srcPath, []byte(src), 0o600); err != nil {
		t.Fatalf("write gatepair.go: %v", err)
	}

	specs := []triggerFlipGateSpec{
		{
			pkgPath:   "gatepair",
			typeName:  "Server",
			method:    "agentAuthoringFlip",
			kind:      gateKindMethod,
			constPkg:  "gatepair",
			constName: "serverFlipHandled",
			required:  true,
		},
		{
			pkgPath:   "gatepair",
			typeName:  "triggerServiceDeps",
			method:    "AgentAuthoringFlip",
			kind:      gateKindIfaceMethod,
			constPkg:  "gatepair",
			constName: "depsFlipHandled",
			required:  true,
		},
	}

	// (a), (b), (c): verify findings match // WANT markers exactly.
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
			packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps,
		Dir: tmpDir,
		Env: append(os.Environ(), "GOFLAGS=-mod=mod"),
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		t.Fatalf("packages.Load: %v", err)
	}
	var storePkg *types.Package
	for _, p := range pkgs {
		if len(p.Errors) > 0 {
			t.Fatalf("type-check errors: %v", p.Errors)
		}
		packages.Visit([]*packages.Package{p}, func(dep *packages.Package) bool {
			if dep.PkgPath == storePkgPath {
				storePkg = dep.Types
			}
			return true
		}, nil)
	}
	targets, err := resolveTriggerFlipTargets(storePkg, map[string]*types.Package{"gatepair": pkgs[0].Types}, specs)
	if err != nil {
		t.Fatalf("resolveTriggerFlipTargets: %v", err)
	}
	findings := analyzePackages(pkgs, "", targets, nil, false)
	wantByLine := parseWantMarkers([]byte(src))
	gotByLine := make(map[int][]string)
	for _, f := range findings {
		ln, ok := findingLine(f)
		if !ok {
			t.Fatalf("unparsed finding: %s", f)
		}
		gotByLine[ln] = append(gotByLine[ln], f)
	}
	for ln, wantSubstr := range wantByLine {
		got := gotByLine[ln]
		if len(got) == 0 {
			t.Errorf("line %d: missing expected finding (%q)\nall findings:\n%s", ln, wantSubstr, strings.Join(findings, "\n"))
			continue
		}
		matched := false
		for _, g := range got {
			if strings.Contains(g, wantSubstr) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("line %d: expected substring %q, got %v", ln, wantSubstr, got)
		}
	}
	for ln, got := range gotByLine {
		if _, ok := wantByLine[ln]; !ok {
			t.Errorf("line %d: unexpected finding(s): %v", ln, got)
		}
	}

	// (d): missing required iface gate spec must fail closed with exit 2.
	missingIfaceSpecs := []triggerFlipGateSpec{
		{
			pkgPath:   hubPkgPath,
			typeName:  "triggerServiceDeps",
			method:    "DoesNotExist",
			kind:      gateKindIfaceMethod,
			constPkg:  hubPkgPath,
			constName: "AgentAuthoringFlipHandled",
			required:  true,
		},
	}
	var stdout, stderr bytes.Buffer
	rc := runWithSpecs(root, "./pkg/hub/...", missingIfaceSpecs, nonAuthoringTriggerWriteAllowed, false, &stdout, &stderr)
	if rc != 2 {
		t.Fatalf("expected exit 2 on missing required iface gate spec, got %d (stderr=%s)", rc, stderr.String())
	}
	if !strings.Contains(stderr.String(), "triggerServiceDeps.DoesNotExist") {
		t.Fatalf("expected stderr to name missing gate spec, got: %s", stderr.String())
	}
}
