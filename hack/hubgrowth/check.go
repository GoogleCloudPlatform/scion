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
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	// MaxDepsMethodLines is the maximum inclusive line span allowed for a
	// (*Server) or (Server) method in pkg/hub/deps_*.go bridge files.
	MaxDepsMethodLines = 15

	defaultBaselineHeader = `# Top-level pkg/hub/*.go production file and (*Server) method ratchet.
# Enforced by hack/check-hub-growth.sh (see ptone/scion#11630).
#
# Format: <relative-path> | <server_method_count>
# Sorted lexicographically (LC_ALL=C). Every non-bridge top-level pkg/hub/*.go
# production file is listed (including files with 0 *Server methods).
# Exempt bridges: deps_*.go (thin *Server forwarders <= 15 lines) and
# zz_alias_*.go (0 *Server methods; imports checked by hack/check-areadag.sh).
#
# After deleting files or removing *Server methods, ratchet down with:
#   ./hack/check-hub-growth.sh --update

`
)

// Exit codes matching hack/LINT-CONVENTIONS.md (guard-grade).
const (
	exitOK         = 0
	exitViolations = 1
	exitToolError  = 3
	exitNoInput    = 4
	exitUsage      = 5
)

// ServerMethod records one (*Server) or (Server) method declaration in a file.
type ServerMethod struct {
	Name string
	Line int
	Span int
}

// ScannedFile holds the parsed summary of one top-level pkg/hub/*.go prod file.
type ScannedFile struct {
	RelPath       string // e.g. "pkg/hub/server.go"
	Methods       []ServerMethod
	ServerMethods int
}

// ScanResult holds all classified top-level pkg/hub/*.go production files.
type ScanResult struct {
	Baselined []ScannedFile
	Deps      []ScannedFile
	Aliases   []ScannedFile
}

// TotalProdFiles returns the total number of non-test top-level pkg/hub/*.go files.
func (s *ScanResult) TotalProdFiles() int {
	return len(s.Baselined) + len(s.Deps) + len(s.Aliases)
}

// BaselinedMethodCount returns the total *Server methods across baselined files.
func (s *ScanResult) BaselinedMethodCount() int {
	n := 0
	for _, f := range s.Baselined {
		n += f.ServerMethods
	}
	return n
}

// DepsMethodCount returns the total *Server methods across deps_*.go files.
func (s *ScanResult) DepsMethodCount() int {
	n := 0
	for _, f := range s.Deps {
		n += f.ServerMethods
	}
	return n
}

// BaselineEntry is one parsed line from hack/hub-toplevel-baseline.txt.
type BaselineEntry struct {
	Path  string
	Count int
	Line  int
}

// Baseline is a parsed baseline file including its leading header comments.
type Baseline struct {
	Header  string
	Entries []BaselineEntry
	ByPath  map[string]int
}

// ViolationCategory orders violations deterministically in failure output.
type ViolationCategory int

const (
	catNewProdFile ViolationCategory = iota
	catMethodGrowth
	catStaleBaseline
	catDepsCap
	catAliasServerMethod
)

// Violation is a single policy violation found by the guard.
type Violation struct {
	Category ViolationCategory
	Message  string
}

// CheckResult holds the evaluated violations from comparing disk state to baseline.
type CheckResult struct {
	Violations []Violation
}

// HasGrowthOrBridgeViolations reports whether any non-stale violation exists.
// Used by --update (ratchet-down-only mode) to refuse writing when growth or
// bridge cap violations are present.
func (r *CheckResult) HasGrowthOrBridgeViolations() bool {
	for _, v := range r.Violations {
		if v.Category != catStaleBaseline {
			return true
		}
	}
	return false
}

// noInputError marks a missing pkg/hub directory or zero candidate prod files (exit 4).
type noInputError struct {
	err error
}

func (e noInputError) Error() string { return e.err.Error() }
func (e noInputError) Unwrap() error { return e.err }

// scanHubTopLevel parses all top-level production .go files in <root>/pkg/hub.
func scanHubTopLevel(root string) (*ScanResult, error) {
	hubDir := filepath.Join(root, "pkg", "hub")
	info, err := os.Stat(hubDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, noInputError{err: fmt.Errorf("scan root %s does not exist", hubDir)}
		}
		return nil, fmt.Errorf("stat %s: %w", hubDir, err)
	}
	if !info.IsDir() {
		return nil, noInputError{err: fmt.Errorf("scan root %s is not a directory", hubDir)}
	}

	entries, err := os.ReadDir(hubDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", hubDir, err)
	}

	res := &ScanResult{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		if !strings.HasSuffix(name, ".go") || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		if e.Type()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("symlinked .go file %s: cannot vouch for its target", filepath.Join("pkg/hub", name))
		}
		if !e.Type().IsRegular() {
			continue
		}
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		absPath := filepath.Join(hubDir, name)
		methods, err := parseServerMethods(absPath)
		if err != nil {
			return nil, err
		}
		sf := ScannedFile{
			RelPath:       "pkg/hub/" + name,
			Methods:       methods,
			ServerMethods: len(methods),
		}
		switch {
		case strings.HasPrefix(name, "zz_alias_"):
			res.Aliases = append(res.Aliases, sf)
		case strings.HasPrefix(name, "deps_"):
			res.Deps = append(res.Deps, sf)
		default:
			res.Baselined = append(res.Baselined, sf)
		}
	}

	if res.TotalProdFiles() == 0 {
		return nil, noInputError{err: fmt.Errorf("no top-level production .go files found in %s", hubDir)}
	}

	sort.Slice(res.Baselined, func(i, j int) bool { return res.Baselined[i].RelPath < res.Baselined[j].RelPath })
	sort.Slice(res.Deps, func(i, j int) bool { return res.Deps[i].RelPath < res.Deps[j].RelPath })
	sort.Slice(res.Aliases, func(i, j int) bool { return res.Aliases[i].RelPath < res.Aliases[j].RelPath })
	return res, nil
}

func parseServerMethods(absPath string) ([]ServerMethod, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, absPath, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", absPath, err)
	}
	var methods []ServerMethod
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 {
			continue
		}
		if !isServerReceiver(fn.Recv.List[0].Type) {
			continue
		}
		startLine := fset.Position(fn.Pos()).Line
		endLine := fset.Position(fn.End()).Line
		span := endLine - startLine + 1
		methods = append(methods, ServerMethod{
			Name: fn.Name.Name,
			Line: startLine,
			Span: span,
		})
	}
	return methods, nil
}

func isServerReceiver(expr ast.Expr) bool {
	for {
		switch t := expr.(type) {
		case *ast.ParenExpr:
			expr = t.X
		case *ast.StarExpr:
			expr = t.X
		case *ast.Ident:
			return t.Name == "Server"
		default:
			return false
		}
	}
}

// readBaselineFile parses the committed baseline file.
func readBaselineFile(filePath string) (*Baseline, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, fmt.Errorf("open baseline %s: %w", filePath, err)
	}
	defer func() { _ = f.Close() }()
	b, err := parseBaseline(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", filePath, err)
	}
	return b, nil
}

func parseBaseline(r io.Reader) (*Baseline, error) {
	b := &Baseline{ByPath: map[string]int{}}
	var headerBuf strings.Builder
	seenEntry := false
	var prevPath string

	sc := bufio.NewScanner(r)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		raw := sc.Text()
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			if !seenEntry {
				headerBuf.WriteString(raw)
				headerBuf.WriteByte('\n')
			}
			continue
		}
		seenEntry = true

		parts := strings.Split(raw, "|")
		if len(parts) != 2 {
			return nil, fmt.Errorf("line %d: malformed entry %q (want \"<path> | <count>\")", lineNo, trimmed)
		}
		p := strings.TrimSpace(parts[0])
		countStr := strings.TrimSpace(parts[1])
		if err := validateBaselinePath(p); err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		count, err := strconv.Atoi(countStr)
		if err != nil || count < 0 {
			return nil, fmt.Errorf("line %d: invalid *Server method count %q (want non-negative integer)", lineNo, countStr)
		}
		if prevPath != "" {
			if p == prevPath {
				return nil, fmt.Errorf("line %d: duplicate baseline path %s", lineNo, p)
			}
			if p < prevPath {
				return nil, fmt.Errorf("line %d: baseline is not sorted lexicographically (%s appears after %s)", lineNo, p, prevPath)
			}
		}
		if _, dup := b.ByPath[p]; dup {
			return nil, fmt.Errorf("line %d: duplicate baseline path %s", lineNo, p)
		}
		prevPath = p
		b.ByPath[p] = count
		b.Entries = append(b.Entries, BaselineEntry{Path: p, Count: count, Line: lineNo})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(b.Entries) == 0 {
		return nil, errors.New("baseline has no entries")
	}
	b.Header = headerBuf.String()
	return b, nil
}

func validateBaselinePath(p string) error {
	if p == "" || path.Clean(p) != p || !strings.HasPrefix(p, "pkg/hub/") || path.Dir(p) != "pkg/hub" {
		return fmt.Errorf("invalid baseline path %q (must be top-level pkg/hub/<file>.go)", p)
	}
	base := path.Base(p)
	if !strings.HasSuffix(base, ".go") {
		return fmt.Errorf("invalid baseline path %q (must end with .go)", p)
	}
	if strings.HasSuffix(base, "_test.go") {
		return fmt.Errorf("invalid baseline path %q (*_test.go files are not baselined)", p)
	}
	if strings.HasPrefix(base, "deps_") || strings.HasPrefix(base, "zz_alias_") {
		return fmt.Errorf("invalid baseline path %q (bridge files deps_*.go and zz_alias_*.go are not baselined)", p)
	}
	return nil
}

// evaluate compares disk scan results against the parsed baseline.
func evaluate(scan *ScanResult, base *Baseline) *CheckResult {
	res := &CheckResult{}
	diskByPath := make(map[string]ScannedFile, len(scan.Baselined))
	for _, f := range scan.Baselined {
		diskByPath[f.RelPath] = f
		baseCount, ok := base.ByPath[f.RelPath]
		if !ok {
			res.Violations = append(res.Violations, Violation{
				Category: catNewProdFile,
				Message:  fmt.Sprintf("NEW PROD FILE: %s (%d *Server methods)", f.RelPath, f.ServerMethods),
			})
			continue
		}
		if f.ServerMethods > baseCount {
			res.Violations = append(res.Violations, Violation{
				Category: catMethodGrowth,
				Message:  fmt.Sprintf("METHOD GROWTH: %s (*Server methods: %d -> %d, +%d)", f.RelPath, baseCount, f.ServerMethods, f.ServerMethods-baseCount),
			})
		} else if f.ServerMethods < baseCount {
			res.Violations = append(res.Violations, Violation{
				Category: catStaleBaseline,
				Message:  fmt.Sprintf("STALE BASELINE: %s (*Server methods decreased %d -> %d; run --update)", f.RelPath, baseCount, f.ServerMethods),
			})
		}
	}

	for _, e := range base.Entries {
		if _, ok := diskByPath[e.Path]; !ok {
			res.Violations = append(res.Violations, Violation{
				Category: catStaleBaseline,
				Message:  fmt.Sprintf("STALE BASELINE: %s (file deleted; remove from baseline)", e.Path),
			})
		}
	}

	// Rule 4: deps_*.go thin-forwarder cap (<= 15 lines).
	for _, f := range scan.Deps {
		for _, m := range f.Methods {
			if m.Span > MaxDepsMethodLines {
				res.Violations = append(res.Violations, Violation{
					Category: catDepsCap,
					Message:  fmt.Sprintf("DEPS CAP: %s:%d (*Server).%s is %d lines (max %d in deps_*.go)", f.RelPath, m.Line, m.Name, m.Span, MaxDepsMethodLines),
				})
			}
		}
	}

	// Rule 5: zz_alias_*.go must declare 0 *Server methods.
	for _, f := range scan.Aliases {
		for _, m := range f.Methods {
			res.Violations = append(res.Violations, Violation{
				Category: catAliasServerMethod,
				Message:  fmt.Sprintf("ALIAS METHOD: %s:%d zz_alias_*.go must not declare *Server methods (found %s)", f.RelPath, m.Line, m.Name),
			})
		}
	}

	sort.SliceStable(res.Violations, func(i, j int) bool {
		if res.Violations[i].Category != res.Violations[j].Category {
			return res.Violations[i].Category < res.Violations[j].Category
		}
		return res.Violations[i].Message < res.Violations[j].Message
	})
	return res
}

// formatBaseline serializes the header and deterministically sorted entries.
func formatBaseline(header string, files []ScannedFile) []byte {
	var buf bytes.Buffer
	if strings.TrimSpace(header) == "" {
		buf.WriteString(defaultBaselineHeader)
	} else {
		buf.WriteString(header)
		if !strings.HasSuffix(header, "\n") {
			buf.WriteByte('\n')
		}
	}
	sorted := append([]ScannedFile(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RelPath < sorted[j].RelPath })
	for _, f := range sorted {
		_, _ = fmt.Fprintf(&buf, "%s | %d\n", f.RelPath, f.ServerMethods)
	}
	return buf.Bytes()
}

func writeBaselineAtomic(filePath string, content []byte) error {
	dir := filepath.Dir(filePath)
	tmp, err := os.CreateTemp(dir, ".hub-toplevel-baseline-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp baseline: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp baseline: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp baseline: %w", err)
	}
	if err := os.Rename(tmpName, filePath); err != nil {
		return fmt.Errorf("replace baseline %s: %w", filePath, err)
	}
	cleanup = false
	return nil
}
