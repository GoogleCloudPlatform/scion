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
	if !strings.Contains(buf.String(), "6/6 negative controls caught") {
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
	return tx.DeleteTrigger(ctx, id)
}

func (s *Server) allowListedBadIdentity(ctx context.Context, ident Identity, tx store.Store, id string) error {
	_ = ident
	return tx.DeleteTrigger(ctx, id)
}

func (s *Server) allowListedBadRequest(r *http.Request, tx store.Store, id string) error {
	return tx.DeleteTrigger(r.Context(), id)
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
	srvObj := pkgs[0].Types.Scope().Lookup("Server")
	mset := types.NewMethodSet(types.NewPointer(srvObj.Type()))
	gateFunc := mset.Lookup(pkgs[0].Types, "agentAuthoringFlip").Obj().(*types.Func)
	handledConst := pkgs[0].Types.Scope().Lookup("agentAuthoringFlipHandled").(*types.Const)
	tsObj := storePkg.Scope().Lookup("TriggerStore")
	iface := tsObj.Type().Underlying().(*types.Interface)
	sigs := make(map[string]*types.Signature)
	for i := 0; i < iface.NumMethods(); i++ {
		m := iface.Method(i)
		for _, n := range guardedTriggerMutatorNames {
			if m.Name() == n {
				sigs[n] = stripSignatureRecv(m.Type().(*types.Signature))
			}
		}
	}
	targets := triggerFlipTargets{mutatorSigs: sigs, gateFunc: gateFunc, handledConst: handledConst}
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
