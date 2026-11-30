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

package hub

import (
	"fmt"
	"go/ast"
	"go/types"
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

const (
	seamGuardTriggerGitHubPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
	seamGuardGitHubAppPkgPath     = "github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
)

var seamGuardFiles = []string{
	"github_app_route.go",
	"github_webhook_ingress.go",
}

// preIsolationGoCacheEnv captures Go cache locations during package init,
// before pkg/hub's TestMain calls testutil.IsolateHome to point $HOME at a
// fresh empty temp directory. Passing these to packages.Config.Env prevents
// packages.Load from re-downloading the entire module graph into an empty
// $HOME/go/pkg/mod on every test run.
var preIsolationGoCacheEnv = capturePreIsolationGoCacheEnv()

type goCacheEnv struct {
	gomodcache string
	gocache    string
}

func capturePreIsolationGoCacheEnv() goCacheEnv {
	var out goCacheEnv
	if v := os.Getenv("GOMODCACHE"); v != "" {
		out.gomodcache = v
	} else if gopath := os.Getenv("GOPATH"); gopath != "" {
		if paths := filepath.SplitList(gopath); len(paths) > 0 && paths[0] != "" {
			out.gomodcache = filepath.Join(paths[0], "pkg", "mod")
		}
	} else if home, err := os.UserHomeDir(); err == nil && home != "" {
		out.gomodcache = filepath.Join(home, "go", "pkg", "mod")
	}

	if v := os.Getenv("GOCACHE"); v != "" {
		out.gocache = v
	} else if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		out.gocache = filepath.Join(cacheDir, "go-build")
	}
	return out
}

func seamGuardPackagesEnv() []string {
	env := os.Environ()
	if os.Getenv("GOMODCACHE") == "" && preIsolationGoCacheEnv.gomodcache != "" {
		env = append(env, "GOMODCACHE="+preIsolationGoCacheEnv.gomodcache)
	}
	if os.Getenv("GOCACHE") == "" && preIsolationGoCacheEnv.gocache != "" {
		env = append(env, "GOCACHE="+preIsolationGoCacheEnv.gocache)
	}
	return env
}

var expectedGitHubSourceSeamAccessors = []string{
	"GitHubSourceWireVerifier",
	"GitHubSourceInstallationResolver",
	"GitHubSourceNormalizer",
	"GitHubSourceActorIdentity",
}

func seamGuardExprString(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "*" + seamGuardExprString(e.X)
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return seamGuardExprString(e.X) + "." + e.Sel.Name
	case *ast.IndexExpr:
		return seamGuardExprString(e.X) + "[" + seamGuardExprString(e.Index) + "]"
	default:
		return fmt.Sprintf("%T", expr)
	}
}

func isForbiddenSeamProviderPkg(pkgPath string) bool {
	return pkgPath == seamGuardTriggerGitHubPkgPath ||
		strings.HasPrefix(pkgPath, seamGuardTriggerGitHubPkgPath+"/") ||
		pkgPath == seamGuardGitHubAppPkgPath ||
		strings.HasPrefix(pkgPath, seamGuardGitHubAppPkgPath+"/")
}

// typeMentionsForbiddenProviderPkg reports the first forbidden provider package
// referenced anywhere within typ (including named types, aliases, pointers,
// composite types, and function signatures).
func typeMentionsForbiddenProviderPkg(typ types.Type, seen map[types.Type]bool) string {
	if typ == nil || seen[typ] {
		return ""
	}
	seen[typ] = true

	switch t := typ.(type) {
	case *types.Named:
		if obj := t.Obj(); obj != nil && obj.Pkg() != nil && isForbiddenSeamProviderPkg(obj.Pkg().Path()) {
			return obj.Pkg().Path() + "." + obj.Name()
		}
		if args := t.TypeArgs(); args != nil {
			for i := 0; i < args.Len(); i++ {
				if hit := typeMentionsForbiddenProviderPkg(args.At(i), seen); hit != "" {
					return hit
				}
			}
		}
	case *types.Alias:
		if obj := t.Obj(); obj != nil && obj.Pkg() != nil && isForbiddenSeamProviderPkg(obj.Pkg().Path()) {
			return obj.Pkg().Path() + "." + obj.Name()
		}
		return typeMentionsForbiddenProviderPkg(types.Unalias(t), seen)
	case *types.Pointer:
		return typeMentionsForbiddenProviderPkg(t.Elem(), seen)
	case *types.Slice:
		return typeMentionsForbiddenProviderPkg(t.Elem(), seen)
	case *types.Array:
		return typeMentionsForbiddenProviderPkg(t.Elem(), seen)
	case *types.Chan:
		return typeMentionsForbiddenProviderPkg(t.Elem(), seen)
	case *types.Map:
		if hit := typeMentionsForbiddenProviderPkg(t.Key(), seen); hit != "" {
			return hit
		}
		return typeMentionsForbiddenProviderPkg(t.Elem(), seen)
	case *types.Signature:
		for _, tuple := range []*types.Tuple{t.Params(), t.Results()} {
			if tuple == nil {
				continue
			}
			for i := 0; i < tuple.Len(); i++ {
				if hit := typeMentionsForbiddenProviderPkg(tuple.At(i).Type(), seen); hit != "" {
					return hit
				}
			}
		}
	case *types.Struct:
		for i := 0; i < t.NumFields(); i++ {
			if hit := typeMentionsForbiddenProviderPkg(t.Field(i).Type(), seen); hit != "" {
				return hit
			}
		}
	case *types.Interface:
		for i := 0; i < t.NumMethods(); i++ {
			if hit := typeMentionsForbiddenProviderPkg(t.Method(i).Type(), seen); hit != "" {
				return hit
			}
		}
	case *types.TypeParam:
		return typeMentionsForbiddenProviderPkg(t.Constraint(), seen)
	}
	return ""
}

type seamGuardScanResult struct {
	foundFiles    map[string]bool
	seenLegacy    bool
	violations    []string
	seamAccessors map[string]bool
}

// scanGitHubRouteAndIngressSeamBoundaries type-checks dir (and, when patterns
// is empty, pkg/hub plus every guardScanSubdirs area package) and verifies that
// github_app_route.go and github_webhook_ingress.go never import or reference
// trigger/github or githubapp via any selector expression, bare identifier,
// or same-package helper/var/alias whose type directly exposes a provider type.
// Same-package named types (such as Server) are intentionally not descended
// into, and same-package helpers with provider-free signatures are permitted.
func scanGitHubRouteAndIngressSeamBoundaries(t *testing.T, overlay map[string][]byte, patterns ...string) seamGuardScanResult {
	t.Helper()

	if len(patterns) == 0 {
		dirs := mustGuardScanDirs(t, ".")
		patterns = make([]string, 0, len(dirs))
		for _, d := range dirs {
			if d == "." {
				patterns = append(patterns, ".")
			} else {
				patterns = append(patterns, "./"+filepath.ToSlash(d))
			}
		}
	}
	cfg := &packages.Config{
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:     ".",
		Env:     seamGuardPackagesEnv(),
		Tests:   false,
		Overlay: overlay,
	}
	// pkgmove:scan-covers guardScanSubdirs
	// Type-checks pkg/hub and every guardScanSubdirs area package via mustGuardScanDirs to locate and inspect github_app_route.go and github_webhook_ingress.go.
	pkgs, err := packages.Load(cfg, patterns...)
	require.NoError(t, err, "packages.Load %v", patterns)
	require.Equal(t, 0, packages.PrintErrors(pkgs), "package load errors for %v", patterns)

	guarded := make(map[string]bool, len(seamGuardFiles))
	for _, f := range seamGuardFiles {
		guarded[f] = true
	}

	res := seamGuardScanResult{
		foundFiles:    make(map[string]bool),
		seamAccessors: make(map[string]bool),
	}

	for _, pkg := range pkgs {
		if pkg.TypesInfo == nil {
			continue
		}
		for _, f := range pkg.Syntax {
			filePos := pkg.Fset.Position(f.Pos())
			base := filepath.Base(filePos.Filename)
			if base == "handlers_github_app_webhook.go" {
				res.seenLegacy = true
			}
			if !guarded[base] {
				continue
			}
			res.foundFiles[base] = true

			for _, imp := range f.Imports {
				impPath, uerr := strconv.Unquote(imp.Path.Value)
				require.NoError(t, uerr)
				if isForbiddenSeamProviderPkg(impPath) {
					pos := pkg.Fset.Position(imp.Pos())
					res.violations = append(res.violations, fmt.Sprintf("%s:%d imports forbidden package %s", base, pos.Line, impPath))
				}
			}

			ast.Inspect(f, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.ImportSpec:
					return false
				case *ast.SelectorExpr:
					pos := pkg.Fset.Position(node.Pos())
					if strings.HasPrefix(node.Sel.Name, "GitHubSource") {
						res.seamAccessors[node.Sel.Name] = true
					}
					if obj := pkg.TypesInfo.Uses[node.Sel]; obj != nil && obj.Pkg() != nil && isForbiddenSeamProviderPkg(obj.Pkg().Path()) {
						res.violations = append(res.violations, fmt.Sprintf("%s:%d selector %s.%s references %s.%s", base, pos.Line, seamGuardExprString(node.X), node.Sel.Name, obj.Pkg().Path(), obj.Name()))
						return true
					}
					if sel := pkg.TypesInfo.Selections[node]; sel != nil {
						if obj := sel.Obj(); obj != nil && obj.Pkg() != nil && isForbiddenSeamProviderPkg(obj.Pkg().Path()) {
							res.violations = append(res.violations, fmt.Sprintf("%s:%d selector %s.%s selects %s.%s", base, pos.Line, seamGuardExprString(node.X), node.Sel.Name, obj.Pkg().Path(), obj.Name()))
							return true
						}
					}
					if hit := typeMentionsForbiddenProviderPkg(pkg.TypesInfo.TypeOf(node), map[types.Type]bool{}); hit != "" {
						res.violations = append(res.violations, fmt.Sprintf("%s:%d selector %s.%s exposes provider type %s", base, pos.Line, seamGuardExprString(node.X), node.Sel.Name, hit))
						return true
					}
				case *ast.Ident:
					if obj := pkg.TypesInfo.Uses[node]; obj != nil && obj.Pkg() != nil && isForbiddenSeamProviderPkg(obj.Pkg().Path()) {
						pos := pkg.Fset.Position(node.Pos())
						res.violations = append(res.violations, fmt.Sprintf("%s:%d identifier %s references %s.%s", base, pos.Line, node.Name, obj.Pkg().Path(), obj.Name()))
						return true
					}
					if hit := typeMentionsForbiddenProviderPkg(pkg.TypesInfo.TypeOf(node), map[types.Type]bool{}); hit != "" {
						pos := pkg.Fset.Position(node.Pos())
						res.violations = append(res.violations, fmt.Sprintf("%s:%d identifier %s exposes provider type %s", base, pos.Line, node.Name, hit))
					}
				}
				return true
			})
		}
	}

	sort.Strings(res.violations)
	return res
}

// TestGitHubRouteAndIngressSeamGuard enforces M4.2 §3.2:
// github_app_route.go and github_webhook_ingress.go must reference
// pkg/hub/trigger/github and pkg/hub/githubapp only through the Server's
// GitHubSource*() seam accessors, and handlers_github_app_webhook.go must no
// longer exist.
func TestGitHubRouteAndIngressSeamGuard(t *testing.T) {
	res := scanGitHubRouteAndIngressSeamBoundaries(t, nil)

	assert.False(t, res.seenLegacy, "handlers_github_app_webhook.go must be deleted")
	for _, wantFile := range seamGuardFiles {
		assert.True(t, res.foundFiles[wantFile], "guarded file %s must exist and be scanned", wantFile)
	}
	assert.Empty(t, res.violations, "route and ingress files must not reference trigger/github or githubapp directly")
	for _, accessor := range expectedGitHubSourceSeamAccessors {
		assert.True(t, res.seamAccessors[accessor], "expected seam accessor %s to be called from guarded route/ingress files", accessor)
	}
}

// TestGitHubRouteAndIngressSeamGuard_SelfTestMutants proves that the AST seam
// guard catches direct imports, aliased imports, dot-imports, same-package
// method selectors, and bare-identifier package-level helpers, vars, type
// aliases, and generic pass-throughs exposing trigger/github or githubapp types.
func TestGitHubRouteAndIngressSeamGuard_SelfTestMutants(t *testing.T) {
	apierrDir, err := filepath.Abs("apierr")
	require.NoError(t, err)

	// Overlay three mutant files into the tiny ./apierr subpackage (inside the
	// real module, against the real pkg/hub/githubapp and pkg/hub/trigger/github
	// packages) so packages.Load exercises the exact same scanner without
	// recompiling all of pkg/hub.
	evadeHelper := `package apierr

import "github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"

type mutantServer struct{}

func (s *mutantServer) getGitHubAppClient() (*githubapp.Client, error) { return nil, nil }

func evadeClientFn() *githubapp.Client { return nil }

var evadeClientVar *githubapp.Client

type evadeAlias = githubapp.Client

func evadeGeneric[T any](v T) T { return v }
`

	// Combine all mutant shapes into one packages.Load("./apierr") pass:
	//   - M1 (github_app_route.go): direct githubapp import + selector
	//   - M2 (github_webhook_ingress.go): aliased trigger/github import + selector
	//   - M3 (github_app_route.go): same-package method exposing *githubapp.Client
	//   - M4 (github_app_route.go): dot-import of trigger/github + bare identifier
	//   - E1 (github_app_route.go): bare package-level func returning *githubapp.Client
	//   - E2 (github_app_route.go): bare package-level var of type *githubapp.Client
	//   - E4 (github_app_route.go): bare type alias for githubapp.Client
	//   - E6 (github_app_route.go): bare generic pass-through of *githubapp.Client
	routeMutant := `package apierr

import (
	"github.com/GoogleCloudPlatform/scion/pkg/hub/githubapp"
	. "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"
)

func (s *mutantServer) handleGitHubWebhook() {
	_ = githubapp.VerifyWebhookSignature(nil, "", "")
	_, _ = s.getGitHubAppClient()
	_ = EventInstallation
	_ = evadeClientFn()
	_ = evadeClientVar
	var _ *evadeAlias
	_ = evadeGeneric(evadeClientFn())
}
`
	ingressMutant := `package apierr

import gh "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/github"

var _ = gh.EventInstallation
`

	res := scanGitHubRouteAndIngressSeamBoundaries(t, map[string][]byte{
		filepath.Join(apierrDir, "zz_seam_guard_evade_helper.go"): []byte(evadeHelper),
		filepath.Join(apierrDir, "github_app_route.go"):           []byte(routeMutant),
		filepath.Join(apierrDir, "github_webhook_ingress.go"):     []byte(ingressMutant),
	}, "./apierr")

	require.True(t, res.foundFiles["github_app_route.go"], "mutant github_app_route.go must be scanned")
	require.True(t, res.foundFiles["github_webhook_ingress.go"], "mutant github_webhook_ingress.go must be scanned")

	assert.True(t, anyContains(res.violations, "github_app_route.go:", "imports forbidden package "+seamGuardGitHubAppPkgPath), "M1 import not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_app_route.go:", "selector githubapp.VerifyWebhookSignature"), "M1 selector not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_webhook_ingress.go:", "imports forbidden package "+seamGuardTriggerGitHubPkgPath), "M2 import not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_webhook_ingress.go:", "selector gh.EventInstallation"), "M2 selector not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_app_route.go:", "selector s.getGitHubAppClient exposes provider type "+seamGuardGitHubAppPkgPath+".Client"), "M3 indirect method not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_app_route.go:", "imports forbidden package "+seamGuardTriggerGitHubPkgPath), "M4 dot-import not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_app_route.go:", "identifier EventInstallation references "+seamGuardTriggerGitHubPkgPath+".EventInstallation"), "M4 identifier not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_app_route.go:", "identifier evadeClientFn exposes provider type "+seamGuardGitHubAppPkgPath+".Client"), "E1 bare func not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_app_route.go:", "identifier evadeClientVar exposes provider type "+seamGuardGitHubAppPkgPath+".Client"), "E2 bare var not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_app_route.go:", "identifier evadeAlias exposes provider type "+seamGuardGitHubAppPkgPath+".Client"), "E4 bare alias not caught: %v", res.violations)
	assert.True(t, anyContains(res.violations, "github_app_route.go:", "identifier evadeGeneric exposes provider type "+seamGuardGitHubAppPkgPath+".Client"), "E6 generic pass-through not caught: %v", res.violations)
}

func anyContains(items []string, substrs ...string) bool {
	for _, item := range items {
		matched := true
		for _, sub := range substrs {
			if !strings.Contains(item, sub) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}
