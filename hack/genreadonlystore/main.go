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

// Command genreadonlystore generates pkg/hub/internal/dryrun/readonly_store_gen.go
// from the complete flattened method set of store.Store and the read allow-list
// in pkg/hub/internal/dryrun/readonly_reads.txt.
//
// Exit codes:
//   - 0: generation succeeded (or -check confirmed output is up to date)
//   - 1: -check detected drift between generated output and -out
//   - 3: load, validation, or generation error
package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"go/types"
	"io"
	"os"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	defaultPkgPath = "github.com/GoogleCloudPlatform/scion/pkg/store"
	defaultIface   = "Store"
	defaultOutPath = "pkg/hub/internal/dryrun/readonly_store_gen.go"
	defaultReads   = "pkg/hub/internal/dryrun/readonly_reads.txt"
	defaultOutPkg  = "dryrun"
	defaultRecv    = "ReadOnlyStore"
	defaultErrName = "ErrReadOnly"

	driftHint = "readonly_store_gen.go is out of date (store.Store, readonly_reads.txt, or the generated file changed). Decide read vs write for any new method(s) in pkg/hub/internal/dryrun/readonly_reads.txt (unlisted = write/refuse), then run 'make gen-readonly-store' and commit."

	exitOK        = 0
	exitDrift     = 1
	exitLoadError = 3
)

type config struct {
	pkgPath   string
	ifaceName string
	outPath   string
	readsPath string
	outPkg    string
	recvType  string
	errName   string
	dir       string
	check     bool
}

func main() {
	var cfg config
	flag.StringVar(&cfg.pkgPath, "pkg", defaultPkgPath, "import path of package containing the store interface")
	flag.StringVar(&cfg.ifaceName, "iface", defaultIface, "name of the store interface type")
	flag.StringVar(&cfg.outPath, "out", defaultOutPath, "output path for generated Go file")
	flag.StringVar(&cfg.readsPath, "reads", defaultReads, "path to newline-separated read allow-list")
	flag.StringVar(&cfg.outPkg, "outpkg", defaultOutPkg, "package name for generated Go file")
	flag.StringVar(&cfg.recvType, "recv", defaultRecv, "receiver struct type name")
	flag.StringVar(&cfg.errName, "err", defaultErrName, "error variable returned by refused write methods")
	flag.StringVar(&cfg.dir, "dir", "", "working directory for go/packages loader (default: current directory)")
	flag.BoolVar(&cfg.check, "check", false, "verify generated output matches existing -out file without writing")
	flag.Parse()

	os.Exit(run(cfg, os.Stderr))
}

func run(cfg config, stderr io.Writer) int {
	src, err := generate(cfg)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "genreadonlystore: %v\n", err)
		return exitLoadError
	}

	if cfg.check {
		existing, err := os.ReadFile(cfg.outPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				_, _ = fmt.Fprintln(stderr, driftHint)
				return exitDrift
			}
			_, _ = fmt.Fprintf(stderr, "genreadonlystore: read %s: %v\n", cfg.outPath, err)
			return exitLoadError
		}
		if !bytes.Equal(existing, src) {
			_, _ = fmt.Fprintln(stderr, driftHint)
			return exitDrift
		}
		return exitOK
	}

	if err := os.WriteFile(cfg.outPath, src, 0o644); err != nil {
		_, _ = fmt.Fprintf(stderr, "genreadonlystore: write %s: %v\n", cfg.outPath, err)
		return exitLoadError
	}
	return exitOK
}

func parseReadList(path string) (map[string]bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open reads list %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	reads := make(map[string]bool)
	scanner := bufio.NewScanner(f)
	lineNum := 0
	var prev string
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == "Close" || line == "WithTx" {
			return nil, fmt.Errorf("%s:%d: %q is structurally handled by the generator and must not appear in the read list", path, lineNum, line)
		}
		if reads[line] {
			return nil, fmt.Errorf("%s:%d: duplicate method %q in read list", path, lineNum, line)
		}
		if prev != "" && line < prev {
			return nil, fmt.Errorf("%s:%d: %q is out of sorted order (after %q)", path, lineNum, line, prev)
		}
		prev = line
		reads[line] = true
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	return reads, nil
}

func loadInterface(pkgPath, ifaceName, dir string) (*types.Interface, error) {
	pcfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedTypes | packages.NeedImports,
		Dir:  dir,
	}
	pkgs, err := packages.Load(pcfg, pkgPath)
	if err != nil {
		return nil, fmt.Errorf("load package %q: %w", pkgPath, err)
	}
	if len(pkgs) == 0 {
		return nil, fmt.Errorf("load package %q: no packages returned", pkgPath)
	}
	var loadErrs []string
	for _, p := range pkgs {
		for _, e := range p.Errors {
			loadErrs = append(loadErrs, e.Error())
		}
	}
	if len(loadErrs) > 0 {
		return nil, fmt.Errorf("load package %q: %s", pkgPath, strings.Join(loadErrs, "; "))
	}

	pkg := pkgs[0]
	if pkg.Types == nil {
		return nil, fmt.Errorf("package %q has no type information", pkgPath)
	}
	obj := pkg.Types.Scope().Lookup(ifaceName)
	if obj == nil {
		return nil, fmt.Errorf("type %s not found in package %q", ifaceName, pkgPath)
	}
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return nil, fmt.Errorf("%s in package %q is not a type name", ifaceName, pkgPath)
	}
	if named, ok := tn.Type().(*types.Named); ok && named.TypeParams().Len() > 0 {
		return nil, fmt.Errorf("interface %s.%s has type parameters, which are not supported", pkgPath, ifaceName)
	}
	iface, ok := tn.Type().Underlying().(*types.Interface)
	if !ok {
		return nil, fmt.Errorf("%s in package %q is not an interface", ifaceName, pkgPath)
	}
	return iface, nil
}

type importTracker struct {
	pathToAlias map[string]string
	aliasToPath map[string]string
	pathToName  map[string]string
}

func newImportTracker() *importTracker {
	return &importTracker{
		pathToAlias: make(map[string]string),
		aliasToPath: make(map[string]string),
		pathToName:  make(map[string]string),
	}
}

func (it *importTracker) qualifier(pkg *types.Package) string {
	if pkg == nil {
		return ""
	}
	path := pkg.Path()
	if alias, ok := it.pathToAlias[path]; ok {
		return alias
	}
	base := pkg.Name()
	alias := base
	for n := 2; ; n++ {
		if _, taken := it.aliasToPath[alias]; !taken {
			break
		}
		alias = fmt.Sprintf("%s%d", base, n)
	}
	it.pathToAlias[path] = alias
	it.aliasToPath[alias] = path
	it.pathToName[path] = base
	return alias
}

func (it *importTracker) renderImports() string {
	if len(it.pathToAlias) == 0 {
		return ""
	}
	var stdlib, thirdParty []string
	for p := range it.pathToAlias {
		firstSeg := p
		if idx := strings.IndexByte(p, '/'); idx >= 0 {
			firstSeg = p[:idx]
		}
		if strings.ContainsRune(firstSeg, '.') {
			thirdParty = append(thirdParty, p)
		} else {
			stdlib = append(stdlib, p)
		}
	}
	sort.Strings(stdlib)
	sort.Strings(thirdParty)

	var buf strings.Builder
	buf.WriteString("import (\n")
	writeGroup := func(paths []string) {
		for _, p := range paths {
			alias := it.pathToAlias[p]
			if alias != it.pathToName[p] {
				fmt.Fprintf(&buf, "\t%s %q\n", alias, p)
			} else {
				fmt.Fprintf(&buf, "\t%q\n", p)
			}
		}
	}
	writeGroup(stdlib)
	if len(stdlib) > 0 && len(thirdParty) > 0 {
		buf.WriteByte('\n')
	}
	writeGroup(thirdParty)
	buf.WriteString(")\n")
	return buf.String()
}

var errorType = types.Universe.Lookup("error").Type()

func generate(cfg config) ([]byte, error) {
	reads, err := parseReadList(cfg.readsPath)
	if err != nil {
		return nil, err
	}

	iface, err := loadInterface(cfg.pkgPath, cfg.ifaceName, cfg.dir)
	if err != nil {
		return nil, err
	}

	n := iface.NumMethods()
	methods := make([]*types.Func, 0, n)
	methodSet := make(map[string]bool, n)
	for i := 0; i < n; i++ {
		m := iface.Method(i)
		methods = append(methods, m)
		methodSet[m.Name()] = true
	}
	sort.Slice(methods, func(i, j int) bool {
		return methods[i].Name() < methods[j].Name()
	})

	// Reject stale entries in the read list.
	var stale []string
	for name := range reads {
		if !methodSet[name] {
			stale = append(stale, name)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		return nil, fmt.Errorf("stale entries in %s not found on %s.%s: %s",
			cfg.readsPath, cfg.pkgPath, cfg.ifaceName, strings.Join(stale, ", "))
	}

	imports := newImportTracker()
	var body bytes.Buffer

	for _, m := range methods {
		if err := renderMethod(&body, cfg, imports, m, reads[m.Name()]); err != nil {
			return nil, err
		}
	}

	var out bytes.Buffer
	out.WriteString("// Code generated by hack/genreadonlystore; DO NOT EDIT.\n\n")
	fmt.Fprintf(&out, "package %s\n\n", cfg.outPkg)
	if imp := imports.renderImports(); imp != "" {
		out.WriteString(imp)
		out.WriteByte('\n')
	}
	out.Write(body.Bytes())

	formatted, err := format.Source(out.Bytes())
	if err != nil {
		return nil, fmt.Errorf("gofmt generated output: %w", err)
	}
	return formatted, nil
}

func renderMethod(buf *bytes.Buffer, cfg config, imports *importTracker, m *types.Func, isRead bool) error {
	sig, ok := m.Type().(*types.Signature)
	if !ok {
		return fmt.Errorf("method %s does not have a signature type", m.Name())
	}
	if sig.TypeParams().Len() > 0 || containsTypeParam(sig, make(map[types.Type]bool)) {
		return fmt.Errorf("method %s uses type parameters, which are not supported", m.Name())
	}

	name := m.Name()
	// Structural methods override classification.
	isClose := name == "Close"
	if name == "WithTx" {
		isRead = false
	}

	// Render parameter list.
	params := sig.Params()
	var paramDecls []string
	var callArgs []string
	for i := 0; i < params.Len(); i++ {
		pt := params.At(i).Type()
		isVar := sig.Variadic() && i == params.Len()-1
		var typeStr string
		if isVar {
			sl, ok := pt.(*types.Slice)
			if !ok {
				return fmt.Errorf("method %s variadic parameter is not a slice: %s", name, pt)
			}
			typeStr = "..." + types.TypeString(sl.Elem(), imports.qualifier)
		} else {
			typeStr = types.TypeString(pt, imports.qualifier)
		}
		if isRead && !isClose {
			pName := fmt.Sprintf("p%d", i)
			paramDecls = append(paramDecls, pName+" "+typeStr)
			if isVar {
				callArgs = append(callArgs, pName+"...")
			} else {
				callArgs = append(callArgs, pName)
			}
		} else {
			paramDecls = append(paramDecls, "_ "+typeStr)
		}
	}

	// Render result list.
	results := sig.Results()
	var resTypes []string
	for i := 0; i < results.Len(); i++ {
		resTypes = append(resTypes, types.TypeString(results.At(i).Type(), imports.qualifier))
	}
	var resClause string
	switch len(resTypes) {
	case 0:
		resClause = ""
	case 1:
		resClause = " " + resTypes[0]
	default:
		resClause = " (" + strings.Join(resTypes, ", ") + ")"
	}

	fmt.Fprintf(buf, "func (r *%s) %s(%s)%s {\n",
		cfg.recvType, name, strings.Join(paramDecls, ", "), resClause)

	switch {
	case isClose:
		if results.Len() != 1 || !types.Identical(results.At(0).Type(), errorType) {
			return fmt.Errorf("structural method Close has unexpected results (%d); expected (error)", results.Len())
		}
		buf.WriteString("\treturn nil\n")

	case isRead:
		buf.WriteString("\tif r == nil || r.inner == nil {\n")
		if results.Len() == 0 {
			buf.WriteString("\t\treturn\n")
		} else {
			retVals, err := nilGuardReturnValues(results, cfg.errName, imports.qualifier)
			if err != nil {
				return fmt.Errorf("method %s: %w", name, err)
			}
			fmt.Fprintf(buf, "\t\treturn %s\n", strings.Join(retVals, ", "))
		}
		buf.WriteString("\t}\n")
		if results.Len() == 0 {
			fmt.Fprintf(buf, "\tr.inner.%s(%s)\n", name, strings.Join(callArgs, ", "))
		} else {
			fmt.Fprintf(buf, "\treturn r.inner.%s(%s)\n", name, strings.Join(callArgs, ", "))
		}

	default:
		// Write method: last result MUST be error.
		if results.Len() == 0 || !types.Identical(results.At(results.Len()-1).Type(), errorType) {
			return fmt.Errorf("write method %s must return error as its last result", name)
		}
		retVals := make([]string, results.Len())
		for i := 0; i < results.Len()-1; i++ {
			z, err := zeroValue(results.At(i).Type(), imports.qualifier)
			if err != nil {
				return fmt.Errorf("method %s result %d: %w", name, i, err)
			}
			retVals[i] = z
		}
		retVals[results.Len()-1] = cfg.errName
		fmt.Fprintf(buf, "\treturn %s\n", strings.Join(retVals, ", "))
	}

	buf.WriteString("}\n\n")
	return nil
}

func nilGuardReturnValues(results *types.Tuple, errName string, qf types.Qualifier) ([]string, error) {
	n := results.Len()
	vals := make([]string, n)
	lastIsErr := n > 0 && types.Identical(results.At(n-1).Type(), errorType)
	limit := n
	if lastIsErr {
		limit = n - 1
	}
	for i := 0; i < limit; i++ {
		z, err := zeroValue(results.At(i).Type(), qf)
		if err != nil {
			return nil, fmt.Errorf("result %d: %w", i, err)
		}
		vals[i] = z
	}
	if lastIsErr {
		vals[n-1] = errName
	}
	return vals, nil
}

func zeroValue(t types.Type, qf types.Qualifier) (string, error) {
	if _, isTP := t.(*types.TypeParam); isTP {
		return "", fmt.Errorf("type parameter %s is not supported", t)
	}
	switch u := t.Underlying().(type) {
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature, *types.Interface:
		return "nil", nil
	case *types.Basic:
		info := u.Info()
		switch {
		case info&types.IsBoolean != 0:
			return "false", nil
		case info&types.IsNumeric != 0:
			return "0", nil
		case info&types.IsString != 0:
			return `""`, nil
		default:
			return "", fmt.Errorf("unsupported basic type %s", t)
		}
	case *types.Struct, *types.Array:
		return types.TypeString(t, qf) + "{}", nil
	default:
		return "", fmt.Errorf("unsupported result type %s (underlying %T)", t, u)
	}
}

func containsTypeParam(t types.Type, seen map[types.Type]bool) bool {
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true
	switch tt := t.(type) {
	case *types.TypeParam:
		return true
	case *types.Alias:
		if targs := tt.TypeArgs(); targs != nil {
			for i := 0; i < targs.Len(); i++ {
				if containsTypeParam(targs.At(i), seen) {
					return true
				}
			}
		}
		return containsTypeParam(tt.Rhs(), seen)
	case *types.Named:
		if targs := tt.TypeArgs(); targs != nil {
			for i := 0; i < targs.Len(); i++ {
				if containsTypeParam(targs.At(i), seen) {
					return true
				}
			}
		}
		return false
	case *types.Pointer:
		return containsTypeParam(tt.Elem(), seen)
	case *types.Slice:
		return containsTypeParam(tt.Elem(), seen)
	case *types.Array:
		return containsTypeParam(tt.Elem(), seen)
	case *types.Map:
		return containsTypeParam(tt.Key(), seen) || containsTypeParam(tt.Elem(), seen)
	case *types.Chan:
		return containsTypeParam(tt.Elem(), seen)
	case *types.Signature:
		if tt.TypeParams().Len() > 0 {
			return true
		}
		for i := 0; i < tt.Params().Len(); i++ {
			if containsTypeParam(tt.Params().At(i).Type(), seen) {
				return true
			}
		}
		for i := 0; i < tt.Results().Len(); i++ {
			if containsTypeParam(tt.Results().At(i).Type(), seen) {
				return true
			}
		}
		return false
	case *types.Struct:
		for i := 0; i < tt.NumFields(); i++ {
			if containsTypeParam(tt.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	case *types.Interface:
		for i := 0; i < tt.NumMethods(); i++ {
			if containsTypeParam(tt.Method(i).Type(), seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}
