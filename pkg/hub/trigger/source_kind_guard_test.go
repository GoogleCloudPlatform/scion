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

package trigger_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"
)

// allowedTriggerSourceKindGitHubFiles lists every non-test Go file under
// pkg/hub and pkg/hub/trigger permitted to reference TriggerSourceKindGitHub.
// Neutral hub and trigger files must dispatch via SourceKindPolicy or hub
// source-kind registries instead of switching on TriggerSourceKindGitHub.
//
// Every entry must be justified and actively reference TriggerSourceKindGitHub
// (stale entries fail the test, mirroring hack/check-project-compat-literals.sh).
var allowedTriggerSourceKindGitHubFiles = map[string]string{
	// GitHub's sole SourceKindPolicy and hub-hook registration file.
	"pkg/hub/github_source_registration.go": "GitHub source-kind policy and hub-hook registration",
	// GitHub-only github.comment action, ackComment hook, and unmatched-command reply.
	"pkg/hub/action_github_comment.go": "GitHub-only comment action and post-fire hooks",
	// GitHub App installation lifecycle webhook handler (pausing/resuming GitHub triggers).
	"pkg/hub/github_app_lifecycle.go": "GitHub App installation lifecycle handler",
	// GitHub App repository routing check for projects with active GitHub triggers.
	"pkg/hub/github_app_repo_routing.go": "GitHub App repo routing helper",
	// GitHub App webhook ingress route wiring (RouteDeps.Kind and ingress logs).
	"pkg/hub/github_webhook_ingress.go": "GitHub App webhook ingress route wiring",
}

// allowedTriggerSourceKindGitHubPrefixes lists provider-owned directory
// prefixes under pkg/hub/trigger permitted to reference TriggerSourceKindGitHub.
var allowedTriggerSourceKindGitHubPrefixes = []string{
	// GitHub's provider implementation package.
	"pkg/hub/trigger/github/",
}

func isAllowedTriggerSourceKindGitHubPath(relSlash string) bool {
	if _, ok := allowedTriggerSourceKindGitHubFiles[relSlash]; ok {
		return true
	}
	for _, prefix := range allowedTriggerSourceKindGitHubPrefixes {
		if strings.HasPrefix(relSlash, prefix) {
			return true
		}
	}
	return false
}

// findTriggerSourceKindGitHubRefs parses src and returns the 1-based line
// numbers of all TriggerSourceKindGitHub identifier references outside comments
// and import specs.
func findTriggerSourceKindGitHubRefs(filename string, src []byte) ([]int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	var lines []int
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.Ident:
			if node.Name == "TriggerSourceKindGitHub" {
				lines = append(lines, fset.Position(node.Pos()).Line)
			}
		}
		return true
	})
	return lines, nil
}

// checkTriggerSourceKindGitHubTree scans non-test .go files under roots
// (relative to repoRoot) and returns disallowed file->lines hits plus any
// stale exact-file allowlist entries that no longer reference the symbol.
func checkTriggerSourceKindGitHubTree(repoRoot string, roots []string) (violations map[string][]int, stale []string, err error) {
	violations = map[string][]int{}
	seenAllowed := map[string]bool{}

	for _, scanRoot := range roots {
		absRoot := filepath.Join(repoRoot, filepath.FromSlash(scanRoot))
		walkErr := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if d.IsDir() {
				return nil
			}
			name := d.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			rel, rErr := filepath.Rel(repoRoot, path)
			if rErr != nil {
				return rErr
			}
			relSlash := filepath.ToSlash(rel)
			src, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			lines, pErr := findTriggerSourceKindGitHubRefs(relSlash, src)
			if pErr != nil {
				return pErr
			}
			if len(lines) == 0 {
				return nil
			}
			if isAllowedTriggerSourceKindGitHubPath(relSlash) {
				seenAllowed[relSlash] = true
				return nil
			}
			violations[relSlash] = lines
			return nil
		})
		if walkErr != nil {
			return nil, nil, walkErr
		}
	}

	for allowed := range allowedTriggerSourceKindGitHubFiles {
		if !seenAllowed[allowed] {
			stale = append(stale, allowed)
		}
	}
	sort.Strings(stale)
	return violations, stale, nil
}

// TestNoTriggerSourceKindGitHubInNeutralCode enforces the B1 seam discipline
// ruling: no neutral non-test Go file under pkg/hub or pkg/hub/trigger outside
// the explicit GitHub allowlist may reference TriggerSourceKindGitHub.
func TestNoTriggerSourceKindGitHubInNeutralCode(t *testing.T) {
	root := findModuleRoot(t)
	violations, stale, err := checkTriggerSourceKindGitHubTree(root, []string{"pkg/hub"})
	require.NoError(t, err)

	if len(violations) > 0 {
		paths := make([]string, 0, len(violations))
		for p := range violations {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			t.Errorf("neutral file %s references TriggerSourceKindGitHub at lines %v; dispatch via SourceKindPolicy or TriggerSourceHubRegistration instead", p, violations[p])
		}
	}
	for _, s := range stale {
		t.Errorf("stale allowlist entry %q no longer references TriggerSourceKindGitHub; remove it from allowedTriggerSourceKindGitHubFiles", s)
	}
}

// TestNoTriggerSourceKindGitHubInNeutralCode_NegativeControl verifies that the
// guard catches a TriggerSourceKindGitHub reference planted in a neutral file
// and ignores comments.
func TestNoTriggerSourceKindGitHubInNeutralCode_NegativeControl(t *testing.T) {
	t.Run("catches selector reference in neutral file", func(t *testing.T) {
		tmp := t.TempDir()
		neutralPath := filepath.Join(tmp, "pkg", "hub", "neutral_handler.go")
		require.NoError(t, os.MkdirAll(filepath.Dir(neutralPath), 0o755))
		src := []byte("package hub\nimport \"github.com/GoogleCloudPlatform/scion/pkg/store\"\nfunc f(k string) bool { return k == store.TriggerSourceKindGitHub }\n")
		require.NoError(t, os.WriteFile(neutralPath, src, 0o644))

		violations, _, err := checkTriggerSourceKindGitHubTree(tmp, []string{"pkg/hub"})
		require.NoError(t, err)
		assert.Equal(t, map[string][]int{"pkg/hub/neutral_handler.go": {3}}, violations)
	})

	t.Run("ignores comment-only mentions", func(t *testing.T) {
		lines, err := findTriggerSourceKindGitHubRefs("neutral.go", []byte("package hub\n// TriggerSourceKindGitHub is handled via SourceKindPolicy.\nfunc f() {}\n"))
		require.NoError(t, err)
		assert.Empty(t, lines)
	})

	t.Run("allows files under pkg/hub/trigger/github/", func(t *testing.T) {
		assert.True(t, isAllowedTriggerSourceKindGitHubPath("pkg/hub/trigger/github/example.go"))
		assert.False(t, isAllowedTriggerSourceKindGitHubPath("pkg/hub/trigger/signature.go"))
		assert.False(t, isAllowedTriggerSourceKindGitHubPath("pkg/hub/handlers_triggers.go"))
	})
}

// findGitHubRegistrationCalls parses src and counts production calls to
// RegisterSourceKind and RegisterTriggerSourceHub whose first argument
// references TriggerSourceKindGitHub (or literal "github").
func findGitHubRegistrationCalls(filename string, src []byte) (sourceKindLines, hubRegLines []int, err error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, nil, err
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		var fnName string
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			fnName = fun.Name
		case *ast.SelectorExpr:
			fnName = fun.Sel.Name
		default:
			return true
		}
		if fnName != "RegisterSourceKind" && fnName != "RegisterTriggerSourceHub" {
			return true
		}
		isGitHubArg := false
		switch arg := call.Args[0].(type) {
		case *ast.Ident:
			isGitHubArg = arg.Name == "TriggerSourceKindGitHub"
		case *ast.SelectorExpr:
			isGitHubArg = arg.Sel.Name == "TriggerSourceKindGitHub"
		case *ast.BasicLit:
			isGitHubArg = arg.Kind == token.STRING && arg.Value == `"github"`
		}
		if !isGitHubArg {
			return true
		}
		line := fset.Position(call.Pos()).Line
		if fnName == "RegisterSourceKind" {
			sourceKindLines = append(sourceKindLines, line)
		} else {
			hubRegLines = append(hubRegLines, line)
		}
		return true
	})
	return sourceKindLines, hubRegLines, nil
}

func checkProductionGitHubRegistrationSites(repoRoot string) (sourceKindSites, hubRegSites []string, err error) {
	absRoot := filepath.Join(repoRoot, "pkg", "hub")
	walkErr := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return wErr
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, rErr := filepath.Rel(repoRoot, path)
		if rErr != nil {
			return rErr
		}
		relSlash := filepath.ToSlash(rel)
		src, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		skLines, hrLines, pErr := findGitHubRegistrationCalls(relSlash, src)
		if pErr != nil {
			return pErr
		}
		for _, ln := range skLines {
			sourceKindSites = append(sourceKindSites, relSlash+":"+strconv.Itoa(ln))
		}
		for _, ln := range hrLines {
			hubRegSites = append(hubRegSites, relSlash+":"+strconv.Itoa(ln))
		}
		return nil
	})
	sort.Strings(sourceKindSites)
	sort.Strings(hubRegSites)
	return sourceKindSites, hubRegSites, walkErr
}

// TestSingleProductionGitHubSourceRegistration enforces triggers-arch ruling
// (b.4): GitHub's trigger source kind has exactly one production registration
// site (pkg/hub/github_source_registration.go).
func TestSingleProductionGitHubSourceRegistration(t *testing.T) {
	root := findModuleRoot(t)
	skSites, hrSites, err := checkProductionGitHubRegistrationSites(root)
	require.NoError(t, err)
	assert.Len(t, skSites, 1, "expected exactly 1 production RegisterSourceKind(GitHub) call site, got %v", skSites)
	assert.Len(t, hrSites, 1, "expected exactly 1 production RegisterTriggerSourceHub(GitHub) call site, got %v", hrSites)
	if len(skSites) == 1 {
		assert.True(t, strings.HasPrefix(skSites[0], "pkg/hub/github_source_registration.go:"), "unexpected site %s", skSites[0])
	}
	if len(hrSites) == 1 {
		assert.True(t, strings.HasPrefix(hrSites[0], "pkg/hub/github_source_registration.go:"), "unexpected site %s", hrSites[0])
	}
}

func TestSingleProductionGitHubSourceRegistration_NegativeControl(t *testing.T) {
	tmp := t.TempDir()
	hubDir := filepath.Join(tmp, "pkg", "hub")
	require.NoError(t, os.MkdirAll(hubDir, 0o755))
	srcA := []byte("package hub\nfunc a() { trigger.RegisterSourceKind(store.TriggerSourceKindGitHub, p) }\n")
	srcB := []byte("package hub\nfunc b() { trigger.RegisterSourceKind(store.TriggerSourceKindGitHub, p) }\n")
	require.NoError(t, os.WriteFile(filepath.Join(hubDir, "a.go"), srcA, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(hubDir, "b.go"), srcB, 0o644))

	skSites, _, err := checkProductionGitHubRegistrationSites(tmp)
	require.NoError(t, err)
	assert.Len(t, skSites, 2)
}

// allowedAckCommentAfterRecordSites enumerates every permitted production
// reference site in pkg/hub to TriggerSourceAckCommentHook.AfterRecord,
// githubDispatchAgentAckAfterRecord, or (*Server).postDispatchAgentAckComment.
var allowedAckCommentAfterRecordSites = map[string]string{
	// Registration composite literal wiring GitHub's AckComment hook.
	"pkg/hub/github_source_registration.go:registerGitHubTriggerSource": "GitHub AckComment registration literal",
	// Single named D1 exception (app-shaped-source-seams.md §2.1 Amendment):
	// dispatcher AfterRecord ack hook invocation.
	"pkg/hub/action_dispatch_agent.go:(*dispatchAgentAction).fireTriggerDispatchAgent": "single D1-exception AfterRecord ack invocation",
	// Bounded closure calling (*Server).postDispatchAgentAckComment.
	"pkg/hub/github_source_registration.go:githubDispatchAgentAckAfterRecord": "GitHub AfterRecord closure invoking postDispatchAgentAckComment",
	// Function-pointer equality comparison in conflict detector (never invokes AfterRecord).
	"pkg/hub/trigger_source_registry.go:ackCommentHookEqual": "pointer-equality comparison in registration conflict detector",
}

func ackGuardFuncName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return fd.Name.Name
	}
	return fmt.Sprintf("(%s).%s", ackGuardRecvExpr(fd.Recv.List[0].Type), fd.Name.Name)
}

func ackGuardRecvExpr(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + ackGuardRecvExpr(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return ackGuardRecvExpr(e.X) + "." + e.Sel.Name
	default:
		return fmt.Sprintf("%T", expr)
	}
}

// scanAckCommentAfterRecordReferences loads pkg/hub with full type information
// and returns every production reference site ("pkg/hub/<file>:<func>") to:
//   - the struct field TriggerSourceAckCommentHook.AfterRecord (via Selections or Uses)
//   - the function githubDispatchAgentAckAfterRecord
//   - the method (*Server).postDispatchAgentAckComment
//
// Because it inspects types.Info.Selections and types.Info.Uses rather than
// syntax shapes, it catches aliased variables (`h := reg.AckComment; h.AfterRecord(...)`),
// method/field values (`f := reg.AckComment.AfterRecord; f(...)`), and direct
// calls to githubDispatchAgentAckAfterRecord or postDispatchAgentAckComment.
func scanAckCommentAfterRecordReferences(t *testing.T, repoRoot string, overlay map[string][]byte) map[string][]string {
	t.Helper()

	cfg := &packages.Config{
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:     repoRoot,
		Tests:   false,
		Overlay: overlay,
	}
	pkgs, err := packages.Load(cfg, "./pkg/hub")
	require.NoError(t, err, "packages.Load ./pkg/hub")
	require.Equal(t, 0, packages.PrintErrors(pkgs), "package load errors for ./pkg/hub")
	require.Len(t, pkgs, 1)

	pkg := pkgs[0]
	require.NotNil(t, pkg.Types)
	require.NotNil(t, pkg.TypesInfo)

	// Locate target types.Objects.
	hookObj := pkg.Types.Scope().Lookup("TriggerSourceAckCommentHook")
	require.NotNil(t, hookObj, "TriggerSourceAckCommentHook not found in pkg/hub")
	hookStruct, ok := hookObj.Type().Underlying().(*types.Struct)
	require.True(t, ok, "TriggerSourceAckCommentHook must be a struct")
	var afterRecordField *types.Var
	for i := 0; i < hookStruct.NumFields(); i++ {
		if f := hookStruct.Field(i); f.Name() == "AfterRecord" {
			afterRecordField = f
			break
		}
	}
	require.NotNil(t, afterRecordField, "TriggerSourceAckCommentHook.AfterRecord field not found")

	ghAfterRecordObj := pkg.Types.Scope().Lookup("githubDispatchAgentAckAfterRecord")
	require.NotNil(t, ghAfterRecordObj, "githubDispatchAgentAckAfterRecord not found in pkg/hub")

	srvObj := pkg.Types.Scope().Lookup("Server")
	require.NotNil(t, srvObj, "Server not found in pkg/hub")
	postAckMethod, _, _ := types.LookupFieldOrMethod(types.NewPointer(srvObj.Type()), true, pkg.Types, "postDispatchAgentAckComment")
	require.NotNil(t, postAckMethod, "(*Server).postDispatchAgentAckComment not found in pkg/hub")

	isTargetObj := func(obj types.Object) bool {
		return obj != nil && (obj == afterRecordField || obj == ghAfterRecordObj || obj == postAckMethod)
	}

	sites := make(map[string][]string)
	for _, f := range pkg.Syntax {
		inspectNode := func(node ast.Node, enclosing string) {
			ast.Inspect(node, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					if sel := pkg.TypesInfo.Selections[x]; sel != nil && isTargetObj(sel.Obj()) {
						pos := pkg.Fset.Position(x.Pos())
						rel := "pkg/hub/" + filepath.Base(pos.Filename)
						key := rel + ":" + enclosing
						sites[key] = append(sites[key], fmt.Sprintf("%s:%d", rel, pos.Line))
						return false // avoid double-counting x.Sel in *ast.Ident
					}
				case *ast.Ident:
					if used := pkg.TypesInfo.Uses[x]; isTargetObj(used) {
						pos := pkg.Fset.Position(x.Pos())
						rel := "pkg/hub/" + filepath.Base(pos.Filename)
						key := rel + ":" + enclosing
						sites[key] = append(sites[key], fmt.Sprintf("%s:%d", rel, pos.Line))
					}
				}
				return true
			})
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Body != nil {
					inspectNode(d.Body, ackGuardFuncName(d))
				}
			case *ast.GenDecl:
				inspectNode(d, "<package-init>")
			}
		}
	}
	return sites
}

func disallowedAckCommentSites(sites map[string][]string) []string {
	var bad []string
	for site := range sites {
		if _, ok := allowedAckCommentAfterRecordSites[site]; !ok {
			bad = append(bad, site)
		}
	}
	sort.Strings(bad)
	return bad
}

// TestAckCommentAfterRecordHookCallSiteGuard enforces triggers-arch ruling (c)
// and app-shaped-source-seams.md §2.1 Amendment via type-checked analysis:
// every reference to TriggerSourceAckCommentHook.AfterRecord,
// githubDispatchAgentAckAfterRecord, or (*Server).postDispatchAgentAckComment
// must come from the explicit allowlist.
func TestAckCommentAfterRecordHookCallSiteGuard(t *testing.T) {
	root := findModuleRoot(t)
	sites := scanAckCommentAfterRecordReferences(t, root, nil)

	for _, bad := range disallowedAckCommentSites(sites) {
		t.Errorf("disallowed AckComment AfterRecord reference at %s (%v)", bad, sites[bad])
	}
	for allowed := range allowedAckCommentAfterRecordSites {
		assert.NotEmpty(t, sites[allowed], "stale allowlist entry %q no longer references AckComment AfterRecord", allowed)
	}
}

// TestAckCommentAfterRecordHookCallSiteGuard_NegativeControls verifies that
// aliased-variable, field-value, direct-function, and direct-method bypass
// shapes are all caught by the type-aware guard.
func TestAckCommentAfterRecordHookCallSiteGuard_NegativeControls(t *testing.T) {
	root := findModuleRoot(t)
	// Attach a virtual rogue file into pkg/hub via packages.Config.Overlay on
	// an existing file path (append to trigger_source_registry.go in memory).
	regPath := filepath.Join(root, "pkg", "hub", "trigger_source_registry.go")
	baseSrc, err := os.ReadFile(regPath)
	require.NoError(t, err)

	rogueAppendix := `
func rogueAliasedAckCall(srv *Server, req hubfire.FireRequest, da *dispatchAgentAuthorized) func(context.Context) {
	reg, _ := LookupTriggerSourceHub("github")
	if h := reg.AckComment; h != nil && h.AfterRecord != nil {
		return h.AfterRecord(srv, req, da, nil)
	}
	return nil
}

func rogueMethodValueAckCall(srv *Server, req hubfire.FireRequest, da *dispatchAgentAuthorized) func(context.Context) {
	reg, _ := LookupTriggerSourceHub("github")
	fn := reg.AckComment.AfterRecord
	return fn(srv, req, da, nil)
}

func rogueDirectFuncAckCall(srv *Server, req hubfire.FireRequest, da *dispatchAgentAuthorized) func(context.Context) {
	return githubDispatchAgentAckAfterRecord(srv, req, da, nil)
}

func rogueDirectMethodAckCall(ctx context.Context, srv *Server, req hubfire.FireRequest, da *dispatchAgentAuthorized) {
	srv.postDispatchAgentAckComment(ctx, req, da, nil)
}
`
	overlay := map[string][]byte{
		regPath: append(append([]byte(nil), baseSrc...), []byte(rogueAppendix)...),
	}
	sites := scanAckCommentAfterRecordReferences(t, root, overlay)
	bad := disallowedAckCommentSites(sites)
	assert.Contains(t, bad, "pkg/hub/trigger_source_registry.go:rogueAliasedAckCall")
	assert.Contains(t, bad, "pkg/hub/trigger_source_registry.go:rogueMethodValueAckCall")
	assert.Contains(t, bad, "pkg/hub/trigger_source_registry.go:rogueDirectFuncAckCall")
	assert.Contains(t, bad, "pkg/hub/trigger_source_registry.go:rogueDirectMethodAckCall")
}

// allowedTriggerGitHubImportFiles lists every non-test Go file under pkg/hub
// (outside pkg/hub/trigger/github/) permitted to import pkg/hub/trigger/github.
var allowedTriggerGitHubImportFiles = map[string]string{
	"pkg/hub/action_github_comment.go":           "GitHub-only comment action and post-fire hooks",
	"pkg/hub/github_source_registration.go":      "GitHub source-kind and preset catalog registration",
	"pkg/hub/github_source_seams.go":             "GitHub implementations of pkg/hub/trigger/source seams",
	"pkg/hub/github_trigger_enrichment.go":       "GitHub PR-comment trigger enricher",
	"pkg/hub/githubapp/githubapp.go":             "GitHub App webhook signature verification helper",
	"pkg/hub/handlers_project_github_options.go": "GitHub-only project preset options endpoint",
}

func checkTriggerGitHubImports(repoRoot string) (violations []string, stale []string, err error) {
	seen := map[string]bool{}
	absHub := filepath.Join(repoRoot, "pkg", "hub")
	walkErr := filepath.WalkDir(absHub, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return wErr
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, rErr := filepath.Rel(repoRoot, path)
		if rErr != nil {
			return rErr
		}
		relSlash := filepath.ToSlash(rel)
		if strings.HasPrefix(relSlash, "pkg/hub/trigger/github/") {
			return nil
		}
		fset := token.NewFileSet()
		f, pErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if pErr != nil {
			return pErr
		}
		for _, impSpec := range f.Imports {
			imp, uErr := strconv.Unquote(impSpec.Path.Value)
			if uErr != nil {
				return uErr
			}
			if imp == triggerGitHubPkgPath || strings.HasPrefix(imp, triggerGitHubPkgPath+"/") {
				if _, ok := allowedTriggerGitHubImportFiles[relSlash]; ok {
					seen[relSlash] = true
				} else {
					violations = append(violations, relSlash+":"+strconv.Itoa(fset.Position(impSpec.Pos()).Line))
				}
			}
		}
		return nil
	})
	for allowed := range allowedTriggerGitHubImportFiles {
		if !seen[allowed] {
			stale = append(stale, allowed)
		}
	}
	sort.Strings(violations)
	sort.Strings(stale)
	return violations, stale, walkErr
}

// TestNoTriggerGitHubImportInNeutralHubFiles enforces O5: non-allowlisted
// neutral files under pkg/hub must not import pkg/hub/trigger/github.
func TestNoTriggerGitHubImportInNeutralHubFiles(t *testing.T) {
	root := findModuleRoot(t)
	violations, stale, err := checkTriggerGitHubImports(root)
	require.NoError(t, err)
	for _, v := range violations {
		t.Errorf("neutral file %s imports %s; dispatch via SourceKindPolicy or TriggerSourceHubRegistration instead", v, triggerGitHubPkgPath)
	}
	for _, s := range stale {
		t.Errorf("stale allowlist entry %q no longer imports %s", s, triggerGitHubPkgPath)
	}
}

func findRegisterTestCalls(relSlash string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relSlash, src, 0)
	if err != nil {
		return nil, err
	}
	var hits []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		var fnName string
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			fnName = fun.Name
		case *ast.SelectorExpr:
			fnName = fun.Sel.Name
		default:
			return true
		}
		switch fnName {
		case "RegisterTestSourceKind", "RegisterTestActionPolicy", "RegisterTestTriggerSourceHub":
			hits = append(hits, relSlash+":"+strconv.Itoa(fset.Position(call.Pos()).Line)+":"+fnName)
		}
		return true
	})
	return hits, nil
}

// TestNoRegisterTestCallsInProductionCode enforces O5: test-only registration
// helpers (RegisterTestSourceKind, RegisterTestActionPolicy,
// RegisterTestTriggerSourceHub) must never be called from non-_test.go files.
func TestNoRegisterTestCallsInProductionCode(t *testing.T) {
	root := findModuleRoot(t)
	absHub := filepath.Join(root, "pkg", "hub")
	var hits []string
	err := filepath.WalkDir(absHub, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return wErr
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, rErr := filepath.Rel(root, path)
		if rErr != nil {
			return rErr
		}
		src, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		fileHits, pErr := findRegisterTestCalls(filepath.ToSlash(rel), src)
		if pErr != nil {
			return pErr
		}
		hits = append(hits, fileHits...)
		return nil
	})
	require.NoError(t, err)
	assert.Empty(t, hits, "production code must not call RegisterTest* helpers")
}

func TestNoRegisterTestCallsInProductionCode_NegativeControl(t *testing.T) {
	hits, err := findRegisterTestCalls(
		"pkg/hub/rogue.go",
		[]byte("package hub\nfunc bad() { trigger.RegisterTestSourceKind(nil, \"x\", p); RegisterTestTriggerSourceHub(nil, \"x\", r) }\n"),
	)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"pkg/hub/rogue.go:2:RegisterTestSourceKind",
		"pkg/hub/rogue.go:2:RegisterTestTriggerSourceHub",
	}, hits)
}

// findStringLiteralLines parses src and returns 1-based line numbers of all
// Go string literals whose unquoted value equals target (outside import specs).
func findStringLiteralLines(filename string, src []byte, target string) ([]int, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	wantQuoted := `"` + target + `"`
	wantRaw := "`" + target + "`"
	var lines []int
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.BasicLit:
			if node.Kind == token.STRING && (node.Value == wantQuoted || node.Value == wantRaw) {
				lines = append(lines, fset.Position(node.Pos()).Line)
			}
		}
		return true
	})
	return lines, nil
}

// TestCredentialInjectorNeutralDispatchGuard enforces triggers-arch's B1 part 2
// ruling:
//  1. Neutral dispatch files (credential_injector.go, httpdispatcher.go,
//     personal_git_token.go) contain no "github" provider string literal.
//  2. RegisterCredentialInjector has exactly one production call site
//     (pkg/hub/github_token_delivery.go).
//  3. deliverGitHubToken is never called directly in production code outside
//     pkg/hub/github_token_delivery.go.
func TestCredentialInjectorNeutralDispatchGuard(t *testing.T) {
	root := findModuleRoot(t)

	neutralFiles := []string{
		"pkg/hub/credential_injector.go",
		"pkg/hub/httpdispatcher.go",
		"pkg/hub/personal_git_token.go",
	}
	for _, rel := range neutralFiles {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		require.NoError(t, err)
		lines, err := findStringLiteralLines(rel, src, "github")
		require.NoError(t, err)
		assert.Empty(t, lines, "neutral dispatch file %s must not contain literal \"github\" (lines %v)", rel, lines)
	}

	var registerSites []string
	var directDeliverSites []string
	absHub := filepath.Join(root, "pkg", "hub")
	err := filepath.WalkDir(absHub, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() {
			return wErr
		}
		name := d.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, rErr := filepath.Rel(root, path)
		if rErr != nil {
			return rErr
		}
		relSlash := filepath.ToSlash(rel)
		src, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		fset := token.NewFileSet()
		file, pErr := parser.ParseFile(fset, relSlash, src, 0)
		if pErr != nil {
			return pErr
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var fnName string
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				fnName = fun.Name
			case *ast.SelectorExpr:
				fnName = fun.Sel.Name
			default:
				return true
			}
			line := strconv.Itoa(fset.Position(call.Pos()).Line)
			if fnName == "RegisterCredentialInjector" {
				registerSites = append(registerSites, relSlash+":"+line)
			}
			if fnName == "deliverGitHubToken" && relSlash != "pkg/hub/github_token_delivery.go" {
				directDeliverSites = append(directDeliverSites, relSlash+":"+line)
			}
			return true
		})
		return nil
	})
	require.NoError(t, err)
	sort.Strings(registerSites)
	sort.Strings(directDeliverSites)

	assert.Len(t, registerSites, 1, "expected exactly 1 production RegisterCredentialInjector call site, got %v", registerSites)
	if len(registerSites) == 1 {
		assert.True(t, strings.HasPrefix(registerSites[0], "pkg/hub/github_token_delivery.go:"), "unexpected registration site %s", registerSites[0])
	}
	assert.Empty(t, directDeliverSites, "production code outside pkg/hub/github_token_delivery.go must not call deliverGitHubToken directly; use runCredentialInjectors")
}

func TestCredentialInjectorNeutralDispatchGuard_NegativeControl(t *testing.T) {
	lines, err := findStringLiteralLines(
		"pkg/hub/httpdispatcher.go",
		[]byte("package hub\nfunc f(r CredentialInjectionRunResult) string { return r.OwnProjectToken(\"github\") }\n"),
		"github",
	)
	require.NoError(t, err)
	assert.Equal(t, []int{2}, lines)
}
