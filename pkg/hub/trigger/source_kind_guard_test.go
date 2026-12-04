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
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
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

// triggerNeutralGitHubLiteralFiles lists the explicit set of neutral trigger
// files under pkg/hub checked for any string literal "github" or any
// *types.Const whose string value is "github" (O2). All non-test .go files
// directly in pkg/hub/trigger/ are also scanned.
//
// handlers_github_trigger_settings.go is excluded because its neutral router
// (handleProjectTriggerSourcesRoutes) was moved to trigger_source_registry.go;
// the remaining code in handlers_github_trigger_settings.go is GitHub-specific.
var triggerNeutralGitHubLiteralFiles = map[string]bool{
	"pkg/hub/action_dispatch_agent.go":     true,
	"pkg/hub/credential_injector.go":       true,
	"pkg/hub/firecore_schedule_adapter.go": true,
	"pkg/hub/handlers_trigger_presets.go":  true,
	"pkg/hub/handlers_trigger_simulate.go": true,
	"pkg/hub/handlers_triggers.go":         true,
	"pkg/hub/trigger_authz.go":             true,
	"pkg/hub/trigger_dispatch.go":          true,
	"pkg/hub/trigger_metrics.go":           true,
	"pkg/hub/trigger_source_registry.go":   true,
	"pkg/hub/trigger_source_sink.go":       true,
}

func isTriggerNeutralGitHubLiteralTarget(relSlash string) bool {
	if triggerNeutralGitHubLiteralFiles[relSlash] {
		return true
	}
	return strings.HasPrefix(relSlash, "pkg/hub/trigger/") &&
		!strings.Contains(strings.TrimPrefix(relSlash, "pkg/hub/trigger/"), "/")
}

var (
	cachedHubTriggerPkgsOnce sync.Once
	cachedHubTriggerPkgs     []*packages.Package
	cachedHubTriggerPkgsErr  error
)

func loadHubAndTriggerPackages(t *testing.T, repoRoot string, overlay map[string][]byte) []*packages.Package {
	t.Helper()
	if len(overlay) == 0 {
		cachedHubTriggerPkgsOnce.Do(func() {
			cfg := &packages.Config{
				Mode:  packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
				Dir:   repoRoot,
				Tests: false,
			}
			cachedHubTriggerPkgs, cachedHubTriggerPkgsErr = packages.Load(cfg, "./pkg/hub", "./pkg/hub/trigger")
		})
		require.NoError(t, cachedHubTriggerPkgsErr, "packages.Load ./pkg/hub ./pkg/hub/trigger")
		require.Equal(t, 0, packages.PrintErrors(cachedHubTriggerPkgs), "package load errors")
		return cachedHubTriggerPkgs
	}
	cfg := &packages.Config{
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:     repoRoot,
		Tests:   false,
		Overlay: overlay,
	}
	pkgs, err := packages.Load(cfg, "./pkg/hub", "./pkg/hub/trigger")
	require.NoError(t, err, "packages.Load with overlay")
	require.Equal(t, 0, packages.PrintErrors(pkgs), "package load errors with overlay")
	return pkgs
}

// scanGitHubConstOrLiteralRefs type-checks pkg/hub and pkg/hub/trigger and
// returns violations in trigger-neutral files (triggerNeutralGitHubLiteralFiles
// plus all non-test pkg/hub/trigger/*.go files) referencing either:
//   - any string literal equal to "github" (outside import specs and struct tags), or
//   - any *types.Const whose constant string value equals "github" (catching
//     store.TriggerSourceKindGitHub, triggithub.SourceKind, and any alias const).
func scanGitHubConstOrLiteralRefs(t *testing.T, repoRoot string, overlay map[string][]byte) map[string][]int {
	t.Helper()
	pkgs := loadHubAndTriggerPackages(t, repoRoot, overlay)
	violations := map[string][]int{}

	for _, pkg := range pkgs {
		if pkg.TypesInfo == nil {
			continue
		}
		for _, f := range pkg.Syntax {
			posFile := pkg.Fset.File(f.Pos())
			if posFile == nil {
				continue
			}
			rel, err := filepath.Rel(repoRoot, posFile.Name())
			require.NoError(t, err)
			relSlash := filepath.ToSlash(rel)
			if !isTriggerNeutralGitHubLiteralTarget(relSlash) {
				continue
			}

			var lines []int
			ast.Inspect(f, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.ImportSpec:
					return false
				case *ast.Field:
					for _, name := range node.Names {
						ast.Inspect(name, func(sub ast.Node) bool { return true })
					}
					if node.Type != nil {
						ast.Inspect(node.Type, func(sub ast.Node) bool { return true })
					}
					return false
				case *ast.BasicLit:
					if node.Kind == token.STRING {
						if unq, uerr := strconv.Unquote(node.Value); uerr == nil && unq == "github" {
							lines = append(lines, pkg.Fset.Position(node.Pos()).Line)
						}
					}
				case *ast.Ident:
					if used := pkg.TypesInfo.Uses[node]; used != nil {
						if c, ok := used.(*types.Const); ok && c.Val() != nil && c.Val().Kind() == constant.String && constant.StringVal(c.Val()) == "github" {
							lines = append(lines, pkg.Fset.Position(node.Pos()).Line)
						}
					}
				}
				return true
			})
			if len(lines) > 0 {
				violations[relSlash] = lines
			}
		}
	}

	return violations
}

// TestNoTriggerSourceKindGitHubInNeutralCode enforces the B1 seam discipline
// ruling (extended per review round 2 O2): no neutral non-test Go file under
// pkg/hub or pkg/hub/trigger outside the explicit allowlist may reference
// TriggerSourceKindGitHub, any string literal "github", or any *types.Const
// whose value is "github" (including aliases declared in allowlisted files).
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

	typedViolations := scanGitHubConstOrLiteralRefs(t, root, nil)
	if len(typedViolations) > 0 {
		paths := make([]string, 0, len(typedViolations))
		for p := range typedViolations {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			t.Errorf("trigger-neutral file %s references string literal or const \"github\" at lines %v; dispatch via SourceKindPolicy or TriggerSourceHubRegistration instead", p, typedViolations[p])
		}
	}
}

// TestNoTriggerSourceKindGitHubInNeutralCode_NegativeControl verifies that the
// guard catches direct TriggerSourceKindGitHub references, bare "github"
// literals (M2), and alias constants declared in allowlisted files (M3), while
// ignoring comments.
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

	t.Run("catches M2 literal github and M3 alias const in neutral files", func(t *testing.T) {
		root := findModuleRoot(t)
		handlersPath := filepath.Join(root, "pkg", "hub", "handlers_triggers.go")
		ingressPath := filepath.Join(root, "pkg", "hub", "github_webhook_ingress.go")
		metricsPath := filepath.Join(root, "pkg", "hub", "trigger_metrics.go")

		handlersSrc, err := os.ReadFile(handlersPath)
		require.NoError(t, err)
		ingressSrc, err := os.ReadFile(ingressPath)
		require.NoError(t, err)
		metricsSrc, err := os.ReadFile(metricsPath)
		require.NoError(t, err)

		overlay := map[string][]byte{
			// M2: bare "github" literal in neutral handlers_triggers.go.
			handlersPath: append(append([]byte(nil), handlersSrc...), []byte("\nfunc zzM2LiteralCheck(k string) bool { return k == \"github\" }\n")...),
			// M3: alias const declared in allowlisted github_webhook_ingress.go and used in neutral trigger_metrics.go.
			ingressPath: append(append([]byte(nil), ingressSrc...), []byte("\nconst zzM3GitHubAlias = store.TriggerSourceKindGitHub\n")...),
			metricsPath: append(append([]byte(nil), metricsSrc...), []byte("\nfunc zzM3AliasUse(k string) bool { return k == zzM3GitHubAlias }\n")...),
		}

		violations := scanGitHubConstOrLiteralRefs(t, root, overlay)
		assert.Contains(t, violations, "pkg/hub/handlers_triggers.go", "M2 literal \"github\" in neutral file must be caught")
		assert.Contains(t, violations, "pkg/hub/trigger_metrics.go", "M3 alias const from allowlisted file must be caught")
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

	pkgs := loadHubAndTriggerPackages(t, repoRoot, overlay)
	var pkg *packages.Package
	for _, p := range pkgs {
		if p.PkgPath == hubPkgPath {
			pkg = p
			break
		}
	}
	require.NotNil(t, pkg, "pkg/hub not found in loaded packages")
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
	"pkg/hub/githubapp/comments.go":              "GitHub App comment body length limit constant",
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
		case "RegisterTestSourceKind", "RegisterTestActionPolicy", "RegisterTestTriggerSourceHub", "RegisterTestCredentialInjector":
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
		[]byte("package hub\nfunc bad() { trigger.RegisterTestSourceKind(nil, \"x\", p); RegisterTestTriggerSourceHub(nil, \"x\", r); RegisterTestCredentialInjector(nil, c) }\n"),
	)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"pkg/hub/rogue.go:2:RegisterTestSourceKind",
		"pkg/hub/rogue.go:2:RegisterTestTriggerSourceHub",
		"pkg/hub/rogue.go:2:RegisterTestCredentialInjector",
	}, hits)
}

type credentialInjectorGuardScan struct {
	neutralProviderConsts  map[string][]string
	registerFnRefs         map[string][]string
	registryRegisterRefs   map[string][]string
	deliverGitHubRefs      map[string][]string
	deliverJiraRefs        map[string][]string
	githubInjectorTypeRefs map[string][]string
	jiraInjectorTypeRefs   map[string][]string
}

var neutralCredentialDispatchFiles = map[string]bool{
	"pkg/hub/credential_injector.go": true,
	"pkg/hub/httpdispatcher.go":      true,
	"pkg/hub/personal_git_token.go":  true,
}

var forbiddenNeutralCredentialProviders = map[string]bool{
	"github": true,
	"jira":   true,
}

var (
	allowedRegisterCredentialInjectorSites = map[string]bool{
		"pkg/hub/github_token_delivery.go:init": true,
		"pkg/hub/jira_token_delivery.go:init":   true,
	}
	allowedRegistryRegisterSites = map[string]bool{
		"pkg/hub/credential_injector.go:RegisterCredentialInjector": true,
	}
	allowedDeliverGitHubTokenSites = map[string]bool{
		"pkg/hub/github_token_delivery.go:(githubCredentialInjector).Inject": true,
	}
	allowedDeliverJiraSites = map[string]bool{
		"pkg/hub/jira_token_delivery.go:(jiraCredentialInjector).Inject": true,
	}
	allowedGitHubInjectorTypeSites = map[string]bool{
		"pkg/hub/github_token_delivery.go:init":                                true,
		"pkg/hub/github_token_delivery.go:(githubCredentialInjector).Provider": true,
		"pkg/hub/github_token_delivery.go:(githubCredentialInjector).Inject":   true,
	}
	allowedJiraInjectorTypeSites = map[string]bool{
		"pkg/hub/jira_token_delivery.go:init":                              true,
		"pkg/hub/jira_token_delivery.go:(jiraCredentialInjector).Provider": true,
		"pkg/hub/jira_token_delivery.go:(jiraCredentialInjector).Inject":   true,
	}
)

// scanCredentialInjectorGuard loads pkg/hub with full type information and
// scans production files for:
//  1. Any constant expression (string literal or *types.Const, including
//     githubCredentialProvider, jiraCredentialProvider, or any alias)
//     evaluating to "github" or "jira" in the neutral dispatch files
//     (credential_injector.go, httpdispatcher.go, personal_git_token.go).
//  2. Every reference to RegisterCredentialInjector or
//     (*credentialInjectorRegistry).Register (via TypesInfo.Selections or Uses).
//  3. Every reference to (*HTTPAgentDispatcher).deliverGitHubToken or
//     (*HTTPAgentDispatcher).deliverJira (via TypesInfo.Selections or Uses),
//     catching method values, method expressions, and direct calls alike.
//  4. Every reference to the githubCredentialInjector or jiraCredentialInjector
//     types (via TypesInfo.Uses), preventing direct provider injector
//     instantiation (e.g. githubCredentialInjector{}.Inject(...)) outside their
//     provider-owned delivery files (rev-3 O2).
func scanCredentialInjectorGuard(t *testing.T, repoRoot string, overlay map[string][]byte) credentialInjectorGuardScan {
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

	// Structural check: CredentialInjectionRunResult must not expose
	// provider-keyed lookup (OwnProjectToken / OwnProjectTokens), eliminating
	// M1 at compile time.
	runResObj := pkg.Types.Scope().Lookup("CredentialInjectionRunResult")
	require.NotNil(t, runResObj, "CredentialInjectionRunResult not found in pkg/hub")
	ownTokObj, _, _ := types.LookupFieldOrMethod(runResObj.Type(), true, pkg.Types, "OwnProjectToken")
	assert.Nil(t, ownTokObj, "CredentialInjectionRunResult must not expose OwnProjectToken")
	ownToksObj, _, _ := types.LookupFieldOrMethod(runResObj.Type(), true, pkg.Types, "OwnProjectTokens")
	assert.Nil(t, ownToksObj, "CredentialInjectionRunResult must not expose OwnProjectTokens")

	regFnObj := pkg.Types.Scope().Lookup("RegisterCredentialInjector")
	require.NotNil(t, regFnObj, "RegisterCredentialInjector not found in pkg/hub")

	regTypeObj := pkg.Types.Scope().Lookup("credentialInjectorRegistry")
	require.NotNil(t, regTypeObj, "credentialInjectorRegistry not found in pkg/hub")
	registryRegisterMethod, _, _ := types.LookupFieldOrMethod(types.NewPointer(regTypeObj.Type()), true, pkg.Types, "Register")
	require.NotNil(t, registryRegisterMethod, "(*credentialInjectorRegistry).Register not found in pkg/hub")

	dispObj := pkg.Types.Scope().Lookup("HTTPAgentDispatcher")
	require.NotNil(t, dispObj, "HTTPAgentDispatcher not found in pkg/hub")
	deliverGitHubMethod, _, _ := types.LookupFieldOrMethod(types.NewPointer(dispObj.Type()), true, pkg.Types, "deliverGitHubToken")
	require.NotNil(t, deliverGitHubMethod, "(*HTTPAgentDispatcher).deliverGitHubToken not found in pkg/hub")
	deliverJiraMethod, _, _ := types.LookupFieldOrMethod(types.NewPointer(dispObj.Type()), true, pkg.Types, "deliverJira")
	require.NotNil(t, deliverJiraMethod, "(*HTTPAgentDispatcher).deliverJira not found in pkg/hub")

	githubInjectorTypeObj := pkg.Types.Scope().Lookup("githubCredentialInjector")
	require.NotNil(t, githubInjectorTypeObj, "githubCredentialInjector not found in pkg/hub")
	jiraInjectorTypeObj := pkg.Types.Scope().Lookup("jiraCredentialInjector")
	require.NotNil(t, jiraInjectorTypeObj, "jiraCredentialInjector not found in pkg/hub")

	out := credentialInjectorGuardScan{
		neutralProviderConsts:  make(map[string][]string),
		registerFnRefs:         make(map[string][]string),
		registryRegisterRefs:   make(map[string][]string),
		deliverGitHubRefs:      make(map[string][]string),
		deliverJiraRefs:        make(map[string][]string),
		githubInjectorTypeRefs: make(map[string][]string),
		jiraInjectorTypeRefs:   make(map[string][]string),
	}

	record := func(m map[string][]string, pos token.Position, enclosing string) {
		rel := "pkg/hub/" + filepath.Base(pos.Filename)
		key := rel + ":" + enclosing
		m[key] = append(m[key], fmt.Sprintf("%s:%d", rel, pos.Line))
	}

	isForbiddenProviderConst := func(tv types.TypeAndValue) bool {
		return tv.Value != nil && tv.Value.Kind() == constant.String &&
			forbiddenNeutralCredentialProviders[constant.StringVal(tv.Value)]
	}

	for _, f := range pkg.Syntax {
		fPos := pkg.Fset.Position(f.Package)
		relFile := "pkg/hub/" + filepath.Base(fPos.Filename)
		isNeutral := neutralCredentialDispatchFiles[relFile]

		inspectNode := func(node ast.Node, enclosing string) {
			ast.Inspect(node, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.ImportSpec:
					return false
				case *ast.BasicLit:
					if isNeutral {
						if tv, ok := pkg.TypesInfo.Types[x]; ok && isForbiddenProviderConst(tv) {
							record(out.neutralProviderConsts, pkg.Fset.Position(x.Pos()), enclosing)
						}
					}
				case *ast.SelectorExpr:
					if isNeutral {
						if tv, ok := pkg.TypesInfo.Types[x]; ok && isForbiddenProviderConst(tv) {
							record(out.neutralProviderConsts, pkg.Fset.Position(x.Pos()), enclosing)
							return false
						}
					}
					if sel := pkg.TypesInfo.Selections[x]; sel != nil {
						switch sel.Obj() {
						case deliverGitHubMethod:
							record(out.deliverGitHubRefs, pkg.Fset.Position(x.Pos()), enclosing)
							return false
						case deliverJiraMethod:
							record(out.deliverJiraRefs, pkg.Fset.Position(x.Pos()), enclosing)
							return false
						case registryRegisterMethod:
							record(out.registryRegisterRefs, pkg.Fset.Position(x.Pos()), enclosing)
							return false
						}
					}
				case *ast.Ident:
					if isNeutral {
						if tv, ok := pkg.TypesInfo.Types[x]; ok && isForbiddenProviderConst(tv) {
							record(out.neutralProviderConsts, pkg.Fset.Position(x.Pos()), enclosing)
						}
					}
					if used := pkg.TypesInfo.Uses[x]; used != nil {
						switch used {
						case deliverGitHubMethod:
							record(out.deliverGitHubRefs, pkg.Fset.Position(x.Pos()), enclosing)
						case deliverJiraMethod:
							record(out.deliverJiraRefs, pkg.Fset.Position(x.Pos()), enclosing)
						case regFnObj:
							record(out.registerFnRefs, pkg.Fset.Position(x.Pos()), enclosing)
						case registryRegisterMethod:
							record(out.registryRegisterRefs, pkg.Fset.Position(x.Pos()), enclosing)
						case githubInjectorTypeObj:
							record(out.githubInjectorTypeRefs, pkg.Fset.Position(x.Pos()), enclosing)
						case jiraInjectorTypeObj:
							record(out.jiraInjectorTypeRefs, pkg.Fset.Position(x.Pos()), enclosing)
						}
					}
				}
				return true
			})
		}

		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				inspectNode(d, ackGuardFuncName(d))
			case *ast.GenDecl:
				inspectNode(d, "<package-init>")
			}
		}
	}

	return out
}

func disallowedGuardSites(sites map[string][]string, allowed map[string]bool) []string {
	var bad []string
	for site := range sites {
		if !allowed[site] {
			bad = append(bad, site)
		}
	}
	sort.Strings(bad)
	return bad
}

// TestCredentialInjectorNeutralDispatchGuard enforces triggers-arch's B1 part 2
// and C1 seam rulings via type-checked analysis:
//  1. Neutral dispatch files (credential_injector.go, httpdispatcher.go,
//     personal_git_token.go) contain no "github" or "jira" string constant
//     (literal or const identifier such as githubCredentialProvider or
//     jiraCredentialProvider), and CredentialInjectionRunResult exposes no
//     provider-keyed OwnProjectToken.
//  2. RegisterCredentialInjector is referenced only from
//     pkg/hub/github_token_delivery.go:init and
//     pkg/hub/jira_token_delivery.go:init, and
//     (*credentialInjectorRegistry).Register is referenced only from
//     pkg/hub/credential_injector.go:RegisterCredentialInjector.
//  3. (*HTTPAgentDispatcher).deliverGitHubToken is referenced in production
//     code only from pkg/hub/github_token_delivery.go:(githubCredentialInjector).Inject,
//     and (*HTTPAgentDispatcher).deliverJira only from
//     pkg/hub/jira_token_delivery.go:(jiraCredentialInjector).Inject.
//  4. githubCredentialInjector and jiraCredentialInjector types are referenced
//     only in their respective provider-owned delivery files (rev-3 O2).
func TestCredentialInjectorNeutralDispatchGuard(t *testing.T) {
	root := findModuleRoot(t)
	scan := scanCredentialInjectorGuard(t, root, nil)

	for _, bad := range disallowedGuardSites(scan.neutralProviderConsts, nil) {
		t.Errorf("neutral dispatch site %s references provider constant \"github\" or \"jira\" (%v)", bad, scan.neutralProviderConsts[bad])
	}

	for _, bad := range disallowedGuardSites(scan.registerFnRefs, allowedRegisterCredentialInjectorSites) {
		t.Errorf("disallowed RegisterCredentialInjector reference at %s (%v)", bad, scan.registerFnRefs[bad])
	}
	for allowed := range allowedRegisterCredentialInjectorSites {
		assert.NotEmpty(t, scan.registerFnRefs[allowed], "stale allowlist entry %q no longer references RegisterCredentialInjector", allowed)
	}

	for _, bad := range disallowedGuardSites(scan.registryRegisterRefs, allowedRegistryRegisterSites) {
		t.Errorf("disallowed (*credentialInjectorRegistry).Register reference at %s (%v)", bad, scan.registryRegisterRefs[bad])
	}
	for allowed := range allowedRegistryRegisterSites {
		assert.NotEmpty(t, scan.registryRegisterRefs[allowed], "stale allowlist entry %q no longer references (*credentialInjectorRegistry).Register", allowed)
	}

	for _, bad := range disallowedGuardSites(scan.deliverGitHubRefs, allowedDeliverGitHubTokenSites) {
		t.Errorf("disallowed (*HTTPAgentDispatcher).deliverGitHubToken reference at %s (%v); use runCredentialInjectors", bad, scan.deliverGitHubRefs[bad])
	}
	for allowed := range allowedDeliverGitHubTokenSites {
		assert.NotEmpty(t, scan.deliverGitHubRefs[allowed], "stale allowlist entry %q no longer references deliverGitHubToken", allowed)
	}

	for _, bad := range disallowedGuardSites(scan.deliverJiraRefs, allowedDeliverJiraSites) {
		t.Errorf("disallowed (*HTTPAgentDispatcher).deliverJira reference at %s (%v); use runCredentialInjectors", bad, scan.deliverJiraRefs[bad])
	}
	for allowed := range allowedDeliverJiraSites {
		assert.NotEmpty(t, scan.deliverJiraRefs[allowed], "stale allowlist entry %q no longer references deliverJira", allowed)
	}

	for _, bad := range disallowedGuardSites(scan.githubInjectorTypeRefs, allowedGitHubInjectorTypeSites) {
		t.Errorf("disallowed githubCredentialInjector type reference at %s (%v); use runCredentialInjectors", bad, scan.githubInjectorTypeRefs[bad])
	}
	for allowed := range allowedGitHubInjectorTypeSites {
		assert.NotEmpty(t, scan.githubInjectorTypeRefs[allowed], "stale allowlist entry %q no longer references githubCredentialInjector", allowed)
	}

	for _, bad := range disallowedGuardSites(scan.jiraInjectorTypeRefs, allowedJiraInjectorTypeSites) {
		t.Errorf("disallowed jiraCredentialInjector type reference at %s (%v); use runCredentialInjectors", bad, scan.jiraInjectorTypeRefs[bad])
	}
	for allowed := range allowedJiraInjectorTypeSites {
		assert.NotEmpty(t, scan.jiraInjectorTypeRefs[allowed], "stale allowlist entry %q no longer references jiraCredentialInjector", allowed)
	}
}

// TestCredentialInjectorNeutralDispatchGuard_NegativeControls verifies that
// review mutants M1 (provider-keyed OwnProjectToken lookup and const alias in
// httpdispatcher.go), M4 (method-value deliver := d.deliverGitHubToken /
// d.deliverJira), M5 (direct defaultCredentialInjectorRegistry.Register in a
// neutral file), and rev-3 O2 (direct githubCredentialInjector{} /
// jiraCredentialInjector{} instantiation in httpdispatcher.go) are all
// defeated.
func TestCredentialInjectorNeutralDispatchGuard_NegativeControls(t *testing.T) {
	root := findModuleRoot(t)
	dispPath := filepath.Join(root, "pkg", "hub", "httpdispatcher.go")
	baseSrc, err := os.ReadFile(dispPath)
	require.NoError(t, err)

	t.Run("M1_OwnProjectToken_fails_compile", func(t *testing.T) {
		m1Appendix := `
func rogueM1OwnProjectToken(injRes CredentialInjectionRunResult) []string {
	return []string{injRes.OwnProjectToken(githubCredentialProvider)}
}
`
		cfg := &packages.Config{
			Mode:  packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
			Dir:   root,
			Tests: false,
			Overlay: map[string][]byte{
				dispPath: append(append([]byte(nil), baseSrc...), []byte(m1Appendix)...),
			},
		}
		pkgs, loadErr := packages.Load(cfg, "./pkg/hub")
		require.NoError(t, loadErr)
		require.Len(t, pkgs, 1)
		assert.NotEmpty(t, pkgs[0].Errors, "M1 mutant calling OwnProjectToken must fail to type-check")
	})

	t.Run("M1_const_alias_M4_method_value_M5_direct_registry_register_O2_direct_injector_type", func(t *testing.T) {
		rogueAppendix := `
func rogueM1ConstAlias() string {
	return githubCredentialProvider
}

func rogueM1StringLiteral() string {
	return "github"
}

func rogueJiraConstAlias() string {
	return jiraCredentialProvider
}

func rogueJiraStringLiteral() string {
	return "jira"
}

func (d *HTTPAgentDispatcher) rogueM4MethodValueDeliver(ctx context.Context, agent *store.Agent) {
	deliver := d.deliverGitHubToken
	_, _, _ = deliver(ctx, agent, nil, nil, nil, nil, "buildStartEnv")
}

func (d *HTTPAgentDispatcher) rogueMethodValueDeliverJira(ctx context.Context, req *CredentialInjectionRequest) {
	deliver := d.deliverJira
	_, _ = deliver(ctx, req)
}

func rogueM5DirectRegistryRegister() {
	defaultCredentialInjectorRegistry.Register(githubCredentialInjector{})
}

func rogueExtraRegisterCredentialInjector() {
	RegisterCredentialInjector(githubCredentialInjector{})
}

func (d *HTTPAgentDispatcher) rogueO2DirectGitHubInjectorType(ctx context.Context, req *CredentialInjectionRequest) {
	_, _ = githubCredentialInjector{}.Inject(ctx, d, req)
}

func (d *HTTPAgentDispatcher) rogueO2DirectJiraInjectorType(ctx context.Context, req *CredentialInjectionRequest) {
	_, _ = jiraCredentialInjector{}.Inject(ctx, d, req)
}
`
		overlay := map[string][]byte{
			dispPath: append(append([]byte(nil), baseSrc...), []byte(rogueAppendix)...),
		}
		scan := scanCredentialInjectorGuard(t, root, overlay)

		badConsts := disallowedGuardSites(scan.neutralProviderConsts, nil)
		assert.Contains(t, badConsts, "pkg/hub/httpdispatcher.go:rogueM1ConstAlias")
		assert.Contains(t, badConsts, "pkg/hub/httpdispatcher.go:rogueM1StringLiteral")
		assert.Contains(t, badConsts, "pkg/hub/httpdispatcher.go:rogueJiraConstAlias")
		assert.Contains(t, badConsts, "pkg/hub/httpdispatcher.go:rogueJiraStringLiteral")

		badDeliverGH := disallowedGuardSites(scan.deliverGitHubRefs, allowedDeliverGitHubTokenSites)
		assert.Contains(t, badDeliverGH, "pkg/hub/httpdispatcher.go:(*HTTPAgentDispatcher).rogueM4MethodValueDeliver")

		badDeliverJira := disallowedGuardSites(scan.deliverJiraRefs, allowedDeliverJiraSites)
		assert.Contains(t, badDeliverJira, "pkg/hub/httpdispatcher.go:(*HTTPAgentDispatcher).rogueMethodValueDeliverJira")

		badRegMethod := disallowedGuardSites(scan.registryRegisterRefs, allowedRegistryRegisterSites)
		assert.Contains(t, badRegMethod, "pkg/hub/httpdispatcher.go:rogueM5DirectRegistryRegister")

		badRegFn := disallowedGuardSites(scan.registerFnRefs, allowedRegisterCredentialInjectorSites)
		assert.Contains(t, badRegFn, "pkg/hub/httpdispatcher.go:rogueExtraRegisterCredentialInjector")

		badGHType := disallowedGuardSites(scan.githubInjectorTypeRefs, allowedGitHubInjectorTypeSites)
		assert.Contains(t, badGHType, "pkg/hub/httpdispatcher.go:(*HTTPAgentDispatcher).rogueO2DirectGitHubInjectorType")

		badJiraType := disallowedGuardSites(scan.jiraInjectorTypeRefs, allowedJiraInjectorTypeSites)
		assert.Contains(t, badJiraType, "pkg/hub/httpdispatcher.go:(*HTTPAgentDispatcher).rogueO2DirectJiraInjectorType")
	})
}
