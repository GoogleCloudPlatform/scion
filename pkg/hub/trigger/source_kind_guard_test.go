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

// allowedGitHubLiteralOrConstFiles lists every non-test Go file directly in
// pkg/hub or pkg/hub/trigger permitted to reference the string literal "github"
// or a *types.Const with value "github" (deny-by-default across all other files).
// Every entry must actively reference "github" (stale entries fail the test).
var allowedGitHubLiteralOrConstFiles = map[string]string{
	// GitHub trigger source files (same as allowedTriggerSourceKindGitHubFiles).
	"pkg/hub/github_source_registration.go": "GitHub source-kind policy and hub-hook registration",
	"pkg/hub/action_github_comment.go":      "GitHub-only comment action and post-fire hooks",
	"pkg/hub/github_app_lifecycle.go":       "GitHub App installation lifecycle handler",
	"pkg/hub/github_app_repo_routing.go":    "GitHub App repo routing helper",
	"pkg/hub/github_webhook_ingress.go":     "GitHub App webhook ingress route wiring",
	// Non-trigger GitHub OAuth / SCM / skills / templates / token delivery files.
	"pkg/hub/github_credential.go":               "GitHub SCM credential resolution",
	"pkg/hub/github_token_delivery.go":           "GitHub credential injector provider name",
	"pkg/hub/handlers_auth.go":                   "GitHub OAuth login provider identifier",
	"pkg/hub/handlers_github_app.go":             "GitHub App admin configuration handler",
	"pkg/hub/handlers_project_github_options.go": "GitHub-only project preset options endpoint",
	"pkg/hub/handlers_projects_core.go":          "Project /github subroute dispatch",
	"pkg/hub/handlers_skills_discover.go":        "GitHub skill discovery provider",
	"pkg/hub/import_source_guard.go":             "GitHub import source policy check",
	"pkg/hub/material_provision.go":              "GitHub material provisioning source",
	"pkg/hub/oauth.go":                           "GitHub OAuth provider implementation",
	"pkg/hub/project_subroutes.go":               "Project /github subroute allowlist",
	"pkg/hub/scm_git_credential.go":              "GitHub SCM git credential helper",
	"pkg/hub/skill_handlers.go":                  "GitHub skill handler provider",
	"pkg/hub/skill_resolve_errors.go":            "GitHub skill resolution source name",
	"pkg/hub/template_batch_memo.go":             "GitHub template remote memoization",
	"pkg/hub/template_drift.go":                  "GitHub template drift detection",
	"pkg/hub/web.go":                             "GitHub OAuth provider config in web handler",
}

// allowedTriggerSourceKindJiraFiles lists every non-test Go file under pkg/hub
// permitted to reference TriggerSourceKindJira.
var allowedTriggerSourceKindJiraFiles = map[string]string{
	"pkg/hub/jira_source_registration.go": "Jira source-kind policy and hub-hook registration",
	"pkg/hub/jira_webhook_ingress.go":     "Jira Cloud webhook ingress route wiring",
}

// allowedTriggerSourceKindJiraPrefixes lists provider-owned directory prefixes
// under pkg/hub/trigger permitted to reference TriggerSourceKindJira.
var allowedTriggerSourceKindJiraPrefixes = []string{
	"pkg/hub/trigger/jira/",
}

// allowedJiraLiteralOrConstFiles lists every non-test Go file directly in
// pkg/hub or pkg/hub/trigger permitted to reference the string literal "jira"
// or a *types.Const with value "jira" (deny-by-default across all other files).
// Every entry must actively reference "jira" (stale entries fail the test).
var allowedJiraLiteralOrConstFiles = map[string]string{
	// Jira trigger source files.
	"pkg/hub/jira_source_registration.go": "Jira source-kind policy and hub-hook registration",
	"pkg/hub/jira_webhook_ingress.go":     "Jira Cloud webhook ingress route wiring",
	// Non-trigger Jira opsettings / admin / project subroute files.
	"pkg/hub/admin_settings.go":          "Jira opsettings section name",
	"pkg/hub/admin_settings_db.go":       "Jira opsettings DB section name",
	"pkg/hub/admin_settings_db_merge.go": "Jira opsettings DB merge section name",
	"pkg/hub/handlers_jira.go":           "Jira site configuration handler",
	"pkg/hub/handlers_jira_links.go":     "Jira project links subroute prefix",
	"pkg/hub/handlers_projects_core.go":  "Project /jira subroute dispatch",
	"pkg/hub/jira_token_delivery.go":     "Jira credential injector provider name",
	"pkg/hub/operational_settings.go":    "Jira opsettings section registration",
	"pkg/hub/project_subroutes.go":       "Project /jira subroute allowlist",
	"pkg/hub/test_admin_policy.go":       "Test-admin policy Jira opsettings section",
}

const triggerJiraPkgPath = triggerPkgPath + "/jira"

func isAllowedTriggerSourceKindJiraPath(relSlash string) bool {
	if _, ok := allowedTriggerSourceKindJiraFiles[relSlash]; ok {
		return true
	}
	for _, prefix := range allowedTriggerSourceKindJiraPrefixes {
		if strings.HasPrefix(relSlash, prefix) {
			return true
		}
	}
	return false
}

func findTriggerSourceKindIdentRefs(filename string, src []byte, identName string) ([]int, error) {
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
			if node.Name == identName {
				lines = append(lines, fset.Position(node.Pos()).Line)
			}
		}
		return true
	})
	return lines, nil
}

func checkTriggerSourceKindIdentTree(
	repoRoot string,
	roots []string,
	identName string,
	allowedFiles map[string]string,
	isAllowed func(string) bool,
) (violations map[string][]int, stale []string, err error) {
	violations = map[string][]int{}
	seenAllowed := map[string]bool{}

	for _, scanRoot := range roots {
		absRoot := filepath.Join(repoRoot, filepath.FromSlash(scanRoot))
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
			lines, pErr := findTriggerSourceKindIdentRefs(relSlash, src, identName)
			if pErr != nil {
				return pErr
			}
			if len(lines) == 0 {
				return nil
			}
			if isAllowed(relSlash) {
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

	for allowed := range allowedFiles {
		if !seenAllowed[allowed] {
			stale = append(stale, allowed)
		}
	}
	sort.Strings(stale)
	return violations, stale, nil
}

var (
	cachedHubTriggerPkgsOnce sync.Once
	cachedHubTriggerPkgs     []*packages.Package
	cachedHubTriggerPkgsErr  error

	cachedNegControlPkgsOnce sync.Once
	cachedNegControlPkgs     []*packages.Package
	cachedNegControlPkgsErr  error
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
			cachedHubTriggerPkgs, cachedHubTriggerPkgsErr = packages.Load(cfg, "./pkg/hub", "./pkg/hub/trigger", "./pkg/hub/triggerhandlers")
		})
		require.NoError(t, cachedHubTriggerPkgsErr, "packages.Load ./pkg/hub ./pkg/hub/trigger ./pkg/hub/triggerhandlers")
		require.Equal(t, 0, packages.PrintErrors(cachedHubTriggerPkgs), "package load errors")
		return cachedHubTriggerPkgs
	}
	cfg := &packages.Config{
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:     repoRoot,
		Tests:   false,
		Overlay: overlay,
	}
	pkgs, err := packages.Load(cfg, "./pkg/hub", "./pkg/hub/trigger", "./pkg/hub/triggerhandlers")
	require.NoError(t, err, "packages.Load with overlay")
	require.Equal(t, 0, packages.PrintErrors(pkgs), "package load errors with overlay")
	return pkgs
}

// loadCombinedNegativeControlPackages loads ./pkg/hub and ./pkg/hub/trigger once
// with a single overlay combining all disjoint compiling negative-control mutants
// (neutral literal/alias consts, duplicate registrations, AckComment bypasses,
// and credential-injector bypasses) so every guard proves it fires without
// repeating expensive full-package loads.
func loadCombinedNegativeControlPackages(t *testing.T, repoRoot string) []*packages.Package {
	t.Helper()
	cachedNegControlPkgsOnce.Do(func() {
		appendTo := func(relParts []string, appendix string) (string, []byte, error) {
			p := filepath.Join(append([]string{repoRoot}, relParts...)...)
			src, err := os.ReadFile(p)
			if err != nil {
				return "", nil, err
			}
			return p, append(append([]byte(nil), src...), []byte(appendix)...), nil
		}

		type mutant struct {
			rel      []string
			appendix string
		}
		mutants := []mutant{
			{
				rel: []string{"pkg", "hub", "triggerhandlers", "handlers_triggers.go"},
				appendix: "\nfunc zzGHLiteralCheck(k string) bool { return k == \"github\" }\n" +
					"func zzJiraLiteralCheck(k string) bool { return k == \"jira\" }\n",
			},
			{
				rel:      []string{"pkg", "hub", "github_webhook_ingress.go"},
				appendix: "\nconst zzGitHubAlias = store.TriggerSourceKindGitHub\n",
			},
			{
				rel:      []string{"pkg", "hub", "jira_webhook_ingress.go"},
				appendix: "\nconst zzJiraAlias = store.TriggerSourceKindJira\n",
			},
			{
				rel: []string{"pkg", "hub", "trigger_metrics.go"},
				appendix: "\nfunc zzGHAliasUse(k string) bool { return k == zzGitHubAlias }\n" +
					"func zzJiraAliasUse(k string) bool { return k == zzJiraAlias }\n",
			},
			{
				rel: []string{"pkg", "hub", "github_source_registration.go"},
				appendix: "\nconst zzDupGHKind = \"github\"\n" +
					"func zzDupGHReg() { trigger.RegisterSourceKind(zzDupGHKind, trigger.SourceKindPolicy{}) }\n",
			},
			{
				rel: []string{"pkg", "hub", "jira_source_registration.go"},
				appendix: "\nconst zzDupJiraKind = \"jira\"\n" +
					"func zzDupJiraReg() { RegisterTriggerSourceHub(zzDupJiraKind, TriggerSourceHubRegistration{}) }\n",
			},
			{
				rel: []string{"pkg", "hub", "trigger_source_registry.go"},
				appendix: `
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
`,
			},
			{
				rel: []string{"pkg", "hub", "httpdispatcher.go"},
				appendix: `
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
`,
			},
		}

		overlay := make(map[string][]byte, len(mutants))
		for _, m := range mutants {
			p, content, err := appendTo(m.rel, m.appendix)
			if err != nil {
				cachedNegControlPkgsErr = err
				return
			}
			overlay[p] = content
		}

		cfg := &packages.Config{
			Mode:    packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
			Dir:     repoRoot,
			Tests:   false,
			Overlay: overlay,
		}
		cachedNegControlPkgs, cachedNegControlPkgsErr = packages.Load(cfg, "./pkg/hub", "./pkg/hub/trigger", "./pkg/hub/triggerhandlers")
	})
	require.NoError(t, cachedNegControlPkgsErr, "packages.Load with combined negative-control overlay")
	require.Equal(t, 0, packages.PrintErrors(cachedNegControlPkgs), "package load errors with combined negative-control overlay")
	return cachedNegControlPkgs
}

// scanSourceKindConstOrLiteralRefs type-checks pkg/hub and pkg/hub/trigger and
// enforces a deny-by-default guard across ALL non-test Go files in both
// packages: any file outside allowedFiles referencing either a string literal
// equal to kindValue (outside import specs and struct tags) or a *types.Const
// whose constant string value equals kindValue is reported as a violation.
// Stale entries in allowedFiles are also reported.
func scanSourceKindConstOrLiteralRefs(
	t *testing.T,
	repoRoot string,
	overlay map[string][]byte,
	kindValue string,
	allowedFiles map[string]string,
) (violations map[string][]int, stale []string) {
	t.Helper()
	pkgs := loadHubAndTriggerPackages(t, repoRoot, overlay)
	return scanSourceKindConstOrLiteralRefsInPackages(t, repoRoot, pkgs, kindValue, allowedFiles)
}

func scanSourceKindConstOrLiteralRefsInPackages(
	t *testing.T,
	repoRoot string,
	pkgs []*packages.Package,
	kindValue string,
	allowedFiles map[string]string,
) (violations map[string][]int, stale []string) {
	t.Helper()
	violations = map[string][]int{}
	seenAllowed := map[string]bool{}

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

			var lines []int
			ast.Inspect(f, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.ImportSpec:
					return false
				case *ast.Field:
					// Skip struct fields so struct tags (e.g. `json:"jira"`) are excluded.
					return false
				case *ast.BasicLit:
					if node.Kind == token.STRING {
						if unq, uerr := strconv.Unquote(node.Value); uerr == nil && unq == kindValue {
							lines = append(lines, pkg.Fset.Position(node.Pos()).Line)
						}
					}
				case *ast.Ident:
					if used := pkg.TypesInfo.Uses[node]; used != nil {
						if c, ok := used.(*types.Const); ok && c.Val() != nil && c.Val().Kind() == constant.String && constant.StringVal(c.Val()) == kindValue {
							lines = append(lines, pkg.Fset.Position(node.Pos()).Line)
						}
					}
				}
				return true
			})
			if len(lines) == 0 {
				continue
			}
			if _, ok := allowedFiles[relSlash]; ok {
				seenAllowed[relSlash] = true
				continue
			}
			violations[relSlash] = lines
		}
	}

	for allowed := range allowedFiles {
		if !seenAllowed[allowed] {
			stale = append(stale, allowed)
		}
	}
	sort.Strings(stale)
	return violations, stale
}

// TestNoTriggerSourceKindGitHubInNeutralCode enforces the seam discipline
// ruling (deny-by-default over all non-test Go files in pkg/hub and
// pkg/hub/trigger): no neutral file outside the explicit allowlist may
// reference TriggerSourceKindGitHub, any string literal "github", or any
// *types.Const whose value is "github".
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

	typedViolations, typedStale := scanSourceKindConstOrLiteralRefs(t, root, nil, "github", allowedGitHubLiteralOrConstFiles)
	if len(typedViolations) > 0 {
		paths := make([]string, 0, len(typedViolations))
		for p := range typedViolations {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			t.Errorf("neutral file %s references string literal or const \"github\" at lines %v; dispatch via SourceKindPolicy or TriggerSourceHubRegistration instead", p, typedViolations[p])
		}
	}
	for _, s := range typedStale {
		t.Errorf("stale allowlist entry %q no longer references \"github\"; remove it from allowedGitHubLiteralOrConstFiles", s)
	}
}

// TestNoTriggerSourceKindJiraInNeutralCode is the Jira sibling guard: no
// neutral non-test Go file under pkg/hub or pkg/hub/trigger outside the
// explicit allowlist may reference TriggerSourceKindJira, any string literal
// "jira", or any *types.Const whose value is "jira".
func TestNoTriggerSourceKindJiraInNeutralCode(t *testing.T) {
	root := findModuleRoot(t)
	violations, stale, err := checkTriggerSourceKindIdentTree(
		root,
		[]string{"pkg/hub"},
		"TriggerSourceKindJira",
		allowedTriggerSourceKindJiraFiles,
		isAllowedTriggerSourceKindJiraPath,
	)
	require.NoError(t, err)

	if len(violations) > 0 {
		paths := make([]string, 0, len(violations))
		for p := range violations {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			t.Errorf("neutral file %s references TriggerSourceKindJira at lines %v; dispatch via SourceKindPolicy or TriggerSourceHubRegistration instead", p, violations[p])
		}
	}
	for _, s := range stale {
		t.Errorf("stale allowlist entry %q no longer references TriggerSourceKindJira; remove it from allowedTriggerSourceKindJiraFiles", s)
	}

	typedViolations, typedStale := scanSourceKindConstOrLiteralRefs(t, root, nil, "jira", allowedJiraLiteralOrConstFiles)
	if len(typedViolations) > 0 {
		paths := make([]string, 0, len(typedViolations))
		for p := range typedViolations {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			t.Errorf("neutral file %s references string literal or const \"jira\" at lines %v; dispatch via SourceKindPolicy or TriggerSourceHubRegistration instead", p, typedViolations[p])
		}
	}
	for _, s := range typedStale {
		t.Errorf("stale allowlist entry %q no longer references \"jira\"; remove it from allowedJiraLiteralOrConstFiles", s)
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

	t.Run("catches literal and alias const in neutral files for github and jira", func(t *testing.T) {
		root := findModuleRoot(t)
		pkgs := loadCombinedNegativeControlPackages(t, root)
		ghViolations, _ := scanSourceKindConstOrLiteralRefsInPackages(t, root, pkgs, "github", allowedGitHubLiteralOrConstFiles)
		assert.Contains(t, ghViolations, "pkg/hub/triggerhandlers/handlers_triggers.go", "literal \"github\" in neutral file must be caught")
		assert.Contains(t, ghViolations, "pkg/hub/trigger_metrics.go", "GitHub alias const from allowlisted file must be caught")

		jiraViolations, _ := scanSourceKindConstOrLiteralRefsInPackages(t, root, pkgs, "jira", allowedJiraLiteralOrConstFiles)
		assert.Contains(t, jiraViolations, "pkg/hub/triggerhandlers/handlers_triggers.go", "literal \"jira\" in neutral file must be caught")
		assert.Contains(t, jiraViolations, "pkg/hub/trigger_metrics.go", "Jira alias const from allowlisted file must be caught")
	})

	t.Run("ignores comment-only mentions", func(t *testing.T) {
		lines, err := findTriggerSourceKindGitHubRefs("neutral.go", []byte("package hub\n// TriggerSourceKindGitHub is handled via SourceKindPolicy.\nfunc f() {}\n"))
		require.NoError(t, err)
		assert.Empty(t, lines)
	})

	t.Run("allows files under pkg/hub/trigger/github/", func(t *testing.T) {
		assert.True(t, isAllowedTriggerSourceKindGitHubPath("pkg/hub/trigger/github/example.go"))
		assert.False(t, isAllowedTriggerSourceKindGitHubPath("pkg/hub/trigger/signature.go"))
		assert.False(t, isAllowedTriggerSourceKindGitHubPath("pkg/hub/triggerhandlers/handlers_triggers.go"))
	})
}

// scanProductionSourceRegistrations type-checks pkg/hub and pkg/hub/trigger
// and returns every production call site to trigger.RegisterSourceKind and
// hub.RegisterTriggerSourceHub whose first argument evaluates to constant
// string kindValue (catching alias functions, alias constants, and literals).
func scanProductionSourceRegistrations(
	t *testing.T,
	repoRoot string,
	overlay map[string][]byte,
	kindValue string,
) (sourceKindSites, hubRegSites []string) {
	t.Helper()
	pkgs := loadHubAndTriggerPackages(t, repoRoot, overlay)
	return scanProductionSourceRegistrationsInPackages(t, repoRoot, pkgs, kindValue)
}

func scanProductionSourceRegistrationsInPackages(
	t *testing.T,
	repoRoot string,
	pkgs []*packages.Package,
	kindValue string,
) (sourceKindSites, hubRegSites []string) {
	t.Helper()

	var registerSourceKindObj, registerTriggerSourceHubObj types.Object
	for _, p := range pkgs {
		if p.Types == nil {
			continue
		}
		switch p.PkgPath {
		case triggerPkgPath:
			registerSourceKindObj = p.Types.Scope().Lookup("RegisterSourceKind")
		case hubPkgPath:
			registerTriggerSourceHubObj = p.Types.Scope().Lookup("RegisterTriggerSourceHub")
		}
	}
	require.NotNil(t, registerSourceKindObj, "trigger.RegisterSourceKind not found")
	require.NotNil(t, registerTriggerSourceHubObj, "hub.RegisterTriggerSourceHub not found")

	resolveCalleeObj := func(info *types.Info, fun ast.Expr) types.Object {
		switch fn := fun.(type) {
		case *ast.Ident:
			return info.Uses[fn]
		case *ast.SelectorExpr:
			return info.Uses[fn.Sel]
		default:
			return nil
		}
	}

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

			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				callee := resolveCalleeObj(pkg.TypesInfo, call.Fun)
				if callee != registerSourceKindObj && callee != registerTriggerSourceHubObj {
					return true
				}
				tv, ok := pkg.TypesInfo.Types[call.Args[0]]
				if !ok || tv.Value == nil || tv.Value.Kind() != constant.String || constant.StringVal(tv.Value) != kindValue {
					return true
				}
				site := relSlash + ":" + strconv.Itoa(pkg.Fset.Position(call.Pos()).Line)
				if callee == registerSourceKindObj {
					sourceKindSites = append(sourceKindSites, site)
				} else {
					hubRegSites = append(hubRegSites, site)
				}
				return true
			})
		}
	}

	sort.Strings(sourceKindSites)
	sort.Strings(hubRegSites)
	return sourceKindSites, hubRegSites
}

// TestSingleProductionGitHubSourceRegistration enforces that GitHub's trigger
// source kind has exactly one production registration site
// (pkg/hub/github_source_registration.go) using type-checked analysis.
func TestSingleProductionGitHubSourceRegistration(t *testing.T) {
	root := findModuleRoot(t)
	skSites, hrSites := scanProductionSourceRegistrations(t, root, nil, "github")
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
	root := findModuleRoot(t)
	pkgs := loadCombinedNegativeControlPackages(t, root)
	ghSkSites, _ := scanProductionSourceRegistrationsInPackages(t, root, pkgs, "github")
	assert.Len(t, ghSkSites, 2, "typed single-registration guard must catch duplicate GitHub registration via alias const")
	_, jiraHrSites := scanProductionSourceRegistrationsInPackages(t, root, pkgs, "jira")
	assert.Len(t, jiraHrSites, 2, "typed single-registration guard must catch duplicate Jira registration via alias const")
}

// TestSingleProductionJiraSourceRegistration enforces that Jira's trigger
// source kind has exactly one production registration site
// (pkg/hub/jira_source_registration.go) using type-checked analysis.
func TestSingleProductionJiraSourceRegistration(t *testing.T) {
	root := findModuleRoot(t)
	skSites, hrSites := scanProductionSourceRegistrations(t, root, nil, "jira")
	assert.Len(t, skSites, 1, "expected exactly 1 production RegisterSourceKind(Jira) call site, got %v", skSites)
	assert.Len(t, hrSites, 1, "expected exactly 1 production RegisterTriggerSourceHub(Jira) call site, got %v", hrSites)
	if len(skSites) == 1 {
		assert.True(t, strings.HasPrefix(skSites[0], "pkg/hub/jira_source_registration.go:"), "unexpected site %s", skSites[0])
	}
	if len(hrSites) == 1 {
		assert.True(t, strings.HasPrefix(hrSites[0], "pkg/hub/jira_source_registration.go:"), "unexpected site %s", hrSites[0])
	}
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
	// Registration completeness nil-check (never invokes AfterRecord).
	"pkg/hub/trigger_source_registry.go:RegisterTriggerSourceHub": "completeness nil-check at registration (never invokes AfterRecord)",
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
	return scanAckCommentAfterRecordReferencesInPackages(t, loadHubAndTriggerPackages(t, repoRoot, overlay))
}

func scanAckCommentAfterRecordReferencesInPackages(t *testing.T, pkgs []*packages.Package) map[string][]string {
	t.Helper()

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
	pkgs := loadCombinedNegativeControlPackages(t, root)
	sites := scanAckCommentAfterRecordReferencesInPackages(t, pkgs)
	bad := disallowedAckCommentSites(sites)
	assert.Contains(t, bad, "pkg/hub/trigger_source_registry.go:rogueAliasedAckCall")
	assert.Contains(t, bad, "pkg/hub/trigger_source_registry.go:rogueMethodValueAckCall")
	assert.Contains(t, bad, "pkg/hub/trigger_source_registry.go:rogueDirectFuncAckCall")
	assert.Contains(t, bad, "pkg/hub/trigger_source_registry.go:rogueDirectMethodAckCall")
}

// allowedTriggerGitHubImportFiles lists every non-test Go file under pkg/hub
// (outside pkg/hub/trigger/github/) permitted to import pkg/hub/trigger/github.
var allowedTriggerGitHubImportFiles = map[string]string{
	"pkg/hub/action_github_comment.go":                   "GitHub-only comment action and post-fire hooks",
	"pkg/hub/github_source_registration.go":              "GitHub source-kind and preset catalog registration",
	"pkg/hub/github_source_seams.go":                     "GitHub implementations of pkg/hub/trigger/source seams",
	"pkg/hub/github_trigger_enrichment.go":               "GitHub PR-comment trigger enricher",
	"pkg/hub/githubapp/comments.go":                      "GitHub App comment body length limit constant",
	"pkg/hub/githubapp/githubapp.go":                     "GitHub App webhook signature verification helper",
	"pkg/hub/handlers_project_github_options.go":         "GitHub-only project preset options endpoint",
	"pkg/hub/triggerhandlers/handlers_trigger_render.go": "Decodes github.CommentActionPayload for dry-run template render",
	"pkg/hub/triggerhandlers/trigger_response.go":        "Decodes github.CommentActionPayload into API TriggerActionSpec",
}

// allowedTriggerJiraImportFiles lists every non-test Go file under pkg/hub
// (outside pkg/hub/trigger/jira/) permitted to import pkg/hub/trigger/jira.
var allowedTriggerJiraImportFiles = map[string]string{
	"pkg/hub/jira_webhook_ingress.go": "Jira Cloud webhook ingress route wiring",
}

func checkTriggerProviderImports(repoRoot, pkgPath, skipPrefix string, allowedFiles map[string]string) (violations []string, stale []string, err error) {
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
		if strings.HasPrefix(relSlash, skipPrefix) {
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
			if imp == pkgPath || strings.HasPrefix(imp, pkgPath+"/") {
				if _, ok := allowedFiles[relSlash]; ok {
					seen[relSlash] = true
				} else {
					violations = append(violations, relSlash+":"+strconv.Itoa(fset.Position(impSpec.Pos()).Line))
				}
			}
		}
		return nil
	})
	for allowed := range allowedFiles {
		if !seen[allowed] {
			stale = append(stale, allowed)
		}
	}
	sort.Strings(violations)
	sort.Strings(stale)
	return violations, stale, walkErr
}

// TestNoTriggerGitHubImportInNeutralHubFiles enforces that non-allowlisted
// neutral files under pkg/hub must not import pkg/hub/trigger/github.
func TestNoTriggerGitHubImportInNeutralHubFiles(t *testing.T) {
	root := findModuleRoot(t)
	violations, stale, err := checkTriggerProviderImports(root, triggerGitHubPkgPath, "pkg/hub/trigger/github/", allowedTriggerGitHubImportFiles)
	require.NoError(t, err)
	for _, v := range violations {
		t.Errorf("neutral file %s imports %s; dispatch via SourceKindPolicy or TriggerSourceHubRegistration instead", v, triggerGitHubPkgPath)
	}
	for _, s := range stale {
		t.Errorf("stale allowlist entry %q no longer imports %s", s, triggerGitHubPkgPath)
	}
}

// TestNoTriggerJiraImportInNeutralHubFiles is the Jira sibling guard:
// non-allowlisted neutral files under pkg/hub must not import pkg/hub/trigger/jira.
func TestNoTriggerJiraImportInNeutralHubFiles(t *testing.T) {
	root := findModuleRoot(t)
	violations, stale, err := checkTriggerProviderImports(root, triggerJiraPkgPath, "pkg/hub/trigger/jira/", allowedTriggerJiraImportFiles)
	require.NoError(t, err)
	for _, v := range violations {
		t.Errorf("neutral file %s imports %s; dispatch via SourceKindPolicy or TriggerSourceHubRegistration instead", v, triggerJiraPkgPath)
	}
	for _, s := range stale {
		t.Errorf("stale allowlist entry %q no longer imports %s", s, triggerJiraPkgPath)
	}
}

var registerTestHelperDefs = map[string]string{
	"RegisterTestSourceKind":         "pkg/hub/trigger/source_policy.go",
	"RegisterTestActionPolicy":       "pkg/hub/trigger/source_policy.go",
	"RegisterTestTriggerSourceHub":   "pkg/hub/trigger_source_registry.go",
	"RegisterTestCredentialInjector": "pkg/hub/credential_injector.go",
}

func findRegisterTestRefs(relSlash string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, relSlash, src, 0)
	if err != nil {
		return nil, err
	}
	var hits []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.FuncDecl:
			// Allow the helper's own declaration in its defining file.
			if node.Recv == nil && registerTestHelperDefs[node.Name.Name] == relSlash {
				if node.Body != nil {
					ast.Inspect(node.Body, func(sub ast.Node) bool {
						if id, ok := sub.(*ast.Ident); ok {
							if _, isHelper := registerTestHelperDefs[id.Name]; isHelper {
								hits = append(hits, relSlash+":"+strconv.Itoa(fset.Position(id.Pos()).Line)+":"+id.Name)
							}
						}
						return true
					})
				}
				return false
			}
		case *ast.Ident:
			if _, isHelper := registerTestHelperDefs[node.Name]; isHelper {
				hits = append(hits, relSlash+":"+strconv.Itoa(fset.Position(node.Pos()).Line)+":"+node.Name)
			}
		}
		return true
	})
	return hits, nil
}

// TestNoRegisterTestCallsInProductionCode enforces that test-only registration
// helpers (RegisterTestSourceKind, RegisterTestActionPolicy,
// RegisterTestTriggerSourceHub, RegisterTestCredentialInjector) are never
// referenced (called or taken as function values) from any non-_test.go file
// under pkg/ or cmd/.
func TestNoRegisterTestCallsInProductionCode(t *testing.T) {
	root := findModuleRoot(t)
	var hits []string
	for _, dir := range []string{"pkg", "cmd"} {
		absDir := filepath.Join(root, dir)
		err := filepath.WalkDir(absDir, func(path string, d fs.DirEntry, wErr error) error {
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
			fileHits, pErr := findRegisterTestRefs(filepath.ToSlash(rel), src)
			if pErr != nil {
				return pErr
			}
			hits = append(hits, fileHits...)
			return nil
		})
		require.NoError(t, err)
	}
	assert.Empty(t, hits, "production code must not reference RegisterTest* helpers")
}

func TestNoRegisterTestCallsInProductionCode_NegativeControl(t *testing.T) {
	hits, err := findRegisterTestRefs(
		"cmd/scion/rogue.go",
		[]byte("package main\nfunc bad() { _ = trigger.RegisterTestSourceKind; RegisterTestTriggerSourceHub(nil, \"x\", r); RegisterTestCredentialInjector(nil, c) }\n"),
	)
	require.NoError(t, err)
	assert.Equal(t, []string{
		"cmd/scion/rogue.go:2:RegisterTestSourceKind",
		"cmd/scion/rogue.go:2:RegisterTestTriggerSourceHub",
		"cmd/scion/rogue.go:2:RegisterTestCredentialInjector",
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
	return scanCredentialInjectorGuardInPackages(t, loadHubAndTriggerPackages(t, repoRoot, overlay))
}

func scanCredentialInjectorGuardInPackages(t *testing.T, pkgs []*packages.Package) credentialInjectorGuardScan {
	t.Helper()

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

	t.Run("M1_OwnProjectToken_fails_compile", func(t *testing.T) {
		pkgs := loadHubAndTriggerPackages(t, root, nil)
		var hubPkg *packages.Package
		for _, p := range pkgs {
			if p.PkgPath == hubPkgPath {
				hubPkg = p
				break
			}
		}
		require.NotNil(t, hubPkg, "pkg/hub not found in loaded packages")
		expr, parseErr := parser.ParseExpr("CredentialInjectionRunResult{}.OwnProjectToken(githubCredentialProvider)")
		require.NoError(t, parseErr)
		err := types.CheckExpr(hubPkg.Fset, hubPkg.Types, token.NoPos, expr, &types.Info{})
		assert.Error(t, err, "M1 mutant calling OwnProjectToken must fail to type-check")
	})

	t.Run("M1_const_alias_M4_method_value_M5_direct_registry_register_O2_direct_injector_type", func(t *testing.T) {
		pkgs := loadCombinedNegativeControlPackages(t, root)
		scan := scanCredentialInjectorGuardInPackages(t, pkgs)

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
