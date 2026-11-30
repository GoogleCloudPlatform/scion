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
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
			sourceKindSites = append(sourceKindSites, relSlash+":"+strconvItoa(ln))
		}
		for _, ln := range hrLines {
			hubRegSites = append(hubRegSites, relSlash+":"+strconvItoa(ln))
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

// findAckCommentAfterRecordCalls parses src and returns "file:func:line" for
// every call expression invoking <expr>.AckComment.AfterRecord(...).
func findAckCommentAfterRecordCalls(relSlash string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relSlash, src, 0)
	if err != nil {
		return nil, err
	}
	var hits []string
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		fnName := fd.Name.Name
		if fd.Recv != nil && len(fd.Recv.List) > 0 {
			fnName = "(" + ackGuardRecvExpr(fd.Recv.List[0].Type) + ")." + fnName
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			outer, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || outer.Sel.Name != "AfterRecord" {
				return true
			}
			inner, ok := outer.X.(*ast.SelectorExpr)
			if !ok || inner.Sel.Name != "AckComment" {
				return true
			}
			hits = append(hits, relSlash+":"+fnName)
			return true
		})
	}
	return hits, nil
}

func ackGuardRecvExpr(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + ackGuardRecvExpr(e.X)
	case *ast.Ident:
		return e.Name
	default:
		return ""
	}
}

func checkAckCommentAfterRecordSites(repoRoot string) ([]string, error) {
	absRoot := filepath.Join(repoRoot, "pkg", "hub")
	var hits []string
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
		fileHits, pErr := findAckCommentAfterRecordCalls(relSlash, src)
		if pErr != nil {
			return pErr
		}
		hits = append(hits, fileHits...)
		return nil
	})
	sort.Strings(hits)
	return hits, walkErr
}

// TestAckCommentAfterRecordHookCallSiteGuard enforces triggers-arch ruling (c)
// and app-shaped-source-seams.md §2.1 Amendment: the AckComment.AfterRecord
// hook may be invoked ONLY at the single D1-exception site in
// pkg/hub/action_dispatch_agent.go:(*dispatchAgentAction).fireTriggerDispatchAgent.
func TestAckCommentAfterRecordHookCallSiteGuard(t *testing.T) {
	root := findModuleRoot(t)
	sites, err := checkAckCommentAfterRecordSites(root)
	require.NoError(t, err)
	assert.Equal(t,
		[]string{"pkg/hub/action_dispatch_agent.go:(*dispatchAgentAction).fireTriggerDispatchAgent"},
		sites,
		"AckComment.AfterRecord may only be called from pkg/hub/action_dispatch_agent.go:(*dispatchAgentAction).fireTriggerDispatchAgent",
	)
}

func TestAckCommentAfterRecordHookCallSiteGuard_NegativeControl(t *testing.T) {
	hits, err := findAckCommentAfterRecordCalls(
		"pkg/hub/rogue_caller.go",
		[]byte("package hub\nfunc rogue(reg TriggerSourceHubRegistration) { reg.AckComment.AfterRecord(nil, req, nil, nil) }\n"),
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"pkg/hub/rogue_caller.go:rogue"}, hits)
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
			line := strconvItoa(fset.Position(call.Pos()).Line)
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

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}
