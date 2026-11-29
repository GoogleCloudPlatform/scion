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
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Splitting common test files in the overlay.
//
// When a regular test file declares a helper used by another file, or a
// *_helpers_test.go file holds store.Store embeds or Test* functions that are
// dead or only used by a single non-common group, file-level analysis marks
// the whole file common so every shard compiles it. That pulls unreferenced
// Test* functions and file-private or single-group types (especially structs
// embedding store.Store, each of which generates ~1,800-2,000 wrapper methods
// costing ~50 MB of cmd/compile RSS) into every shard.
//
// To avoid that fixed memory tax without moving declarations in the tree,
// splitCommonFiles partitions common files at top-level declaration
// granularity inside the overlay:
//   - the original file name stays untagged (common) and keeps only the
//     declarations referenced by common files or multiple non-common groups,
//     init/TestMain, blank-identifier assertions, methods on external types,
//     and their intra-file closure;
//   - declarations referenced only by a single non-common group move into a
//     generated sharded file zz_hubshard_split_g<G>__<orig> assigned to that
//     group's shard;
//   - everything else (unreferenced Test* functions and file-private helpers
//     and types) moves into a generated sharded file
//     zz_hubshard_split_<orig>, preserving the original GOOS/GOARCH suffix and
//     build constraint, with //line directives so line numbers and file names
//     in test output match the source.

const splitPrefix = "zz_hubshard_split_"

var splitGroupPrefix = regexp.MustCompile(`^g[0-9]+__`)

// isSplitFile reports whether name is a generated split test file.
func isSplitFile(name string) bool {
	return strings.HasPrefix(name, splitPrefix) && strings.HasSuffix(name, "_test.go")
}

// splitOrigin returns the original file name for a generated split file, or ""
// if name is not a split file.
func splitOrigin(name string) string {
	if !isSplitFile(name) {
		return ""
	}
	rest := strings.TrimPrefix(name, splitPrefix)
	return splitGroupPrefix.ReplaceAllString(rest, "")
}

type splitPiece struct {
	splitName string
	groupIdx  int       // >= 0 if tied to an.groups[groupIdx], -1 if independent
	splitInfo *fileInfo // untagged; rewrite adds (!hubshard || hubshard_K)
}

type splitResult struct {
	origName   string
	commonSrc  []byte
	commonInfo *fileInfo
	pieces     []*splitPiece
}

// splitCommonFiles partitions common files into a trimmed common piece and one
// or more sharded pieces. Helper files (*_helpers_test.go) without store.Store
// embeds or Test* functions are left unsplit. Returns a map keyed by original
// file name.
func splitCommonFiles(dir string, files map[string]*fileInfo, an *analysis) (map[string]*splitResult, error) {
	groupOf := map[string]int{}
	for gi, g := range an.groups {
		for _, fn := range g {
			groupOf[fn] = gi
		}
	}

	// Precompute which files reference each unresolved identifier.
	identFileUsers := map[string][]string{}
	for _, name := range sortedNames(files) {
		for id := range files[name].idents {
			identFileUsers[id] = append(identFileUsers[id], name)
		}
	}

	out := map[string]*splitResult{}
	for _, name := range sortedNames(files) {
		if !an.common[name] {
			continue
		}
		f := files[name]
		if isHelperFile(name) && f.storeEmbeds == 0 {
			continue
		}
		sp, err := splitOneCommonFile(dir, f, an, groupOf, identFileUsers)
		if err != nil {
			return nil, fmt.Errorf("split %s: %w", name, err)
		}
		if sp != nil {
			out[name] = sp
		}
	}
	return out, nil
}

const (
	splitReqNone   = -2 // no external users (independent sharded piece)
	splitReqCommon = -1 // must remain in the untagged common piece
)

func joinSplitReq(a, b int) int {
	if a == splitReqCommon || b == splitReqCommon {
		return splitReqCommon
	}
	if a == splitReqNone {
		return b
	}
	if b == splitReqNone {
		return a
	}
	if a == b {
		return a
	}
	return splitReqCommon
}

func splitOneCommonFile(dir string, f *fileInfo, an *analysis, groupOf map[string]int, identFileUsers map[string][]string) (*splitResult, error) {
	// Skip files with //go:embed, which have special comment semantics.
	if bytes.Contains(f.src, []byte("//go:embed")) {
		return nil, nil
	}

	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, f.name, f.src, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	var imports []*ast.ImportSpec
	var decls []ast.Decl
	for _, d := range af.Decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			for _, sp := range gd.Specs {
				is := sp.(*ast.ImportSpec)
				// Skip cgo files, whose preamble comments are bound to import "C".
				if p, err := strconv.Unquote(is.Path.Value); err == nil && p == "C" {
					return nil, nil
				}
				imports = append(imports, is)
			}
			continue
		}
		decls = append(decls, d)
	}
	if len(decls) == 0 {
		return nil, nil
	}

	// Map each top-level declared name and receiver method to its decl index.
	declOf := map[string]int{}
	methodsOf := map[string][]int{}
	declTypes := make([][]string, len(decls))
	declRecv := make([]string, len(decls))
	req := make([]int, len(decls))
	for i := range req {
		req[i] = splitReqNone
	}

	symReq := func(sym string) int {
		r := splitReqNone
		for _, u := range identFileUsers[sym] {
			if u == f.name {
				continue
			}
			if an.common[u] {
				return splitReqCommon
			}
			g, ok := groupOf[u]
			if !ok {
				return splitReqCommon
			}
			r = joinSplitReq(r, g)
			if r == splitReqCommon {
				return splitReqCommon
			}
		}
		return r
	}

	// First pass: register all top-level non-method declarations in this file.
	for i, d := range decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil && len(d.Recv.List) > 0 {
				continue
			}
			name := d.Name.Name
			if name == "init" || name == "TestMain" || name == "_" {
				req[i] = splitReqCommon
				continue
			}
			declOf[name] = i
			req[i] = joinSplitReq(req[i], symReq(name))
		case *ast.GenDecl:
			for _, sp := range d.Specs {
				switch sp := sp.(type) {
				case *ast.TypeSpec:
					name := sp.Name.Name
					declOf[name] = i
					declTypes[i] = append(declTypes[i], name)
					req[i] = joinSplitReq(req[i], symReq(name))
				case *ast.ValueSpec:
					for _, id := range sp.Names {
						if id.Name == "_" {
							req[i] = splitReqCommon
							continue
						}
						declOf[id.Name] = i
						req[i] = joinSplitReq(req[i], symReq(id.Name))
					}
				}
			}
		}
	}

	// Second pass: register methods and tie methods on external types to common.
	for i, d := range decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || len(fd.Recv.List) == 0 {
			continue
		}
		recv := recvTypeName(fd.Recv.List[0].Type)
		declRecv[i] = recv
		if _, localType := declOf[recv]; localType {
			methodsOf[recv] = append(methodsOf[recv], i)
		} else {
			// Method on a type declared outside this file (e.g. a pkg/hub
			// type): keep in common so any shard calling it sees the method.
			req[i] = splitReqCommon
		}
	}

	// Collect sorted local-declaration indices referenced by each declaration.
	refTargets := make([][]int, len(decls))
	for i, d := range decls {
		seen := map[int]bool{}
		ast.Inspect(d, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if j, ok := declOf[id.Name]; ok && j != i {
					seen[j] = true
				}
			}
			return true
		})
		if len(seen) > 0 {
			targets := make([]int, 0, len(seen))
			for j := range seen {
				targets = append(targets, j)
			}
			sort.Ints(targets)
			refTargets[i] = targets
		}
	}

	// Intra-file closure: propagate requirements so that for every intra-file
	// reference i -> j, either j stays in common (visible everywhere) or i and
	// j land in the same split piece; types and their methods always share a
	// requirement. Evaluation is order-independent and deterministic.
	for changed := true; changed; {
		changed = false
		for i := range decls {
			if req[i] == splitReqNone {
				// If an unreferenced decl references group-scoped decls from
				// one group, move it with that group; if it references two or
				// more distinct groups, promote those targets to common so
				// neither group is arbitrarily favored.
				group := splitReqNone
				conflict := false
				for _, j := range refTargets[i] {
					if req[j] < 0 {
						continue
					}
					if group == splitReqNone {
						group = req[j]
					} else if group != req[j] {
						conflict = true
						break
					}
				}
				if conflict {
					for _, j := range refTargets[i] {
						if req[j] >= 0 {
							req[j] = splitReqCommon
							changed = true
						}
					}
				} else if group >= 0 {
					req[i] = group
					changed = true
				}
				continue
			}
			for _, j := range refTargets[i] {
				if next := joinSplitReq(req[j], req[i]); next != req[j] {
					req[j] = next
					changed = true
				}
			}
			for _, t := range declTypes[i] {
				for _, j := range methodsOf[t] {
					if next := joinSplitReq(req[j], req[i]); next != req[j] {
						req[j] = next
						changed = true
					}
				}
			}
			if recv := declRecv[i]; recv != "" {
				if j, ok := declOf[recv]; ok {
					if next := joinSplitReq(req[j], req[i]); next != req[j] {
						req[j] = next
						changed = true
					}
				}
			}
		}
	}

	var keptDecls []ast.Decl
	var freeDecls []ast.Decl
	groupDecls := map[int][]ast.Decl{}
	for i, d := range decls {
		switch req[i] {
		case splitReqCommon:
			keptDecls = append(keptDecls, d)
		case splitReqNone:
			freeDecls = append(freeDecls, d)
		default:
			groupDecls[req[i]] = append(groupDecls[req[i]], d)
		}
	}
	if len(freeDecls) == 0 && len(groupDecls) == 0 {
		return nil, nil
	}

	commonSrc := renderSplitPiece(f, fset, imports, keptDecls, true)
	commonInfo, err := parseFile(filepath.Join(dir, f.name), commonSrc)
	if err != nil {
		return nil, fmt.Errorf("parse common piece: %w", err)
	}

	var pieces []*splitPiece
	if len(freeDecls) > 0 {
		splitName := splitPrefix + f.name
		splitSrc := renderSplitPiece(f, fset, imports, freeDecls, false)
		splitInfo, err := parseFile(filepath.Join(dir, splitName), splitSrc)
		if err != nil {
			return nil, fmt.Errorf("parse split piece: %w", err)
		}
		pieces = append(pieces, &splitPiece{
			splitName: splitName,
			groupIdx:  -1,
			splitInfo: splitInfo,
		})
	}
	groupKeys := make([]int, 0, len(groupDecls))
	for gi := range groupDecls {
		groupKeys = append(groupKeys, gi)
	}
	sort.Ints(groupKeys)
	for _, gi := range groupKeys {
		splitName := fmt.Sprintf("%sg%d__%s", splitPrefix, gi, f.name)
		splitSrc := renderSplitPiece(f, fset, imports, groupDecls[gi], false)
		splitInfo, err := parseFile(filepath.Join(dir, splitName), splitSrc)
		if err != nil {
			return nil, fmt.Errorf("parse group %d split piece: %w", gi, err)
		}
		pieces = append(pieces, &splitPiece{
			splitName: splitName,
			groupIdx:  gi,
			splitInfo: splitInfo,
		})
	}

	return &splitResult{
		origName:   f.name,
		commonSrc:  commonSrc,
		commonInfo: commonInfo,
		pieces:     pieces,
	}, nil
}

// renderSplitPiece builds a valid Go source file containing the selected
// declarations sliced verbatim from f.src, preceded by //line directives so
// file names and line numbers in test output match f.name.
func renderSplitPiece(f *fileInfo, fset *token.FileSet, imports []*ast.ImportSpec, decls []ast.Decl, keepBlankImports bool) []byte {
	usedPkgs := map[string]bool{}
	for _, d := range decls {
		ast.Inspect(d, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && id.Obj == nil {
					usedPkgs[id.Name] = true
				}
			}
			return true
		})
	}

	var keptImports []*ast.ImportSpec
	for _, is := range imports {
		if is.Name != nil {
			switch is.Name.Name {
			case "_":
				if keepBlankImports {
					keptImports = append(keptImports, is)
				}
				continue
			case ".":
				keptImports = append(keptImports, is)
				continue
			default:
				if usedPkgs[is.Name.Name] {
					keptImports = append(keptImports, is)
				}
				continue
			}
		}
		p, _ := strconv.Unquote(is.Path.Value)
		if usedPkgs[guessImportName(p)] {
			keptImports = append(keptImports, is)
		}
	}

	var buf bytes.Buffer
	if f.constraint != nil {
		fmt.Fprintf(&buf, "//go:build %s\n\n", f.constraint.String())
	}
	fmt.Fprintf(&buf, "// Code generated by hack/hubshard (split from %s); DO NOT EDIT.\n\n", f.name)
	fmt.Fprintf(&buf, "package %s\n\n", f.pkgName)
	if len(keptImports) > 0 {
		buf.WriteString("import (\n")
		for _, is := range keptImports {
			if is.Name != nil {
				fmt.Fprintf(&buf, "\t%s %s\n", is.Name.Name, is.Path.Value)
			} else {
				fmt.Fprintf(&buf, "\t%s\n", is.Path.Value)
			}
		}
		buf.WriteString(")\n\n")
	}

	for _, d := range decls {
		startPos := d.Pos()
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Doc != nil {
				startPos = d.Doc.Pos()
			}
		case *ast.GenDecl:
			if d.Doc != nil {
				startPos = d.Doc.Pos()
			}
		}
		start := fset.Position(startPos)
		end := fset.Position(d.End())
		fmt.Fprintf(&buf, "//line %s:%d\n", f.name, start.Line)
		buf.Write(f.src[start.Offset:end.Offset])
		buf.WriteString("\n\n")
	}
	return buf.Bytes()
}
