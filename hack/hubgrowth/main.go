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

// Command hubgrowth guards top-level pkg/hub/*.go production files against
// net growth in file count or (*Server) / (Server) method count.
//
// It parses top-level pkg/hub/*.go production files with go/parser (stdlib
// only; no go list, no type-checking, never compiles pkg/hub tests) and
// compares them against hack/hub-toplevel-baseline.txt.
//
// Exit codes (per hack/LINT-CONVENTIONS.md, guard-grade):
//
//	0  analysed, no violations (or --update succeeded)
//	1  analysed, violations found (or --update refused growth)
//	3  could not analyse (malformed baseline, parse error, symlink, I/O error)
//	4  could not analyse (missing pkg/hub dir or 0 production files)
//	5  usage error (unknown flag, extra args, invalid flag combination)
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("hubgrowth", flag.ContinueOnError)
	flags.SetOutput(stderr)
	root := flags.String("root", ".", "repository root containing pkg/hub")
	baselinePath := flags.String("baseline", "hack/hub-toplevel-baseline.txt", "path to baseline ratchet file")
	update := flags.Bool("update", false, "ratchet baseline down (refuses growth unless -allow-growth is set)")
	allowGrowth := flags.Bool("allow-growth", false, "with -update, allow adding files or raising *Server counts")
	provenance := flags.String("provenance", "", "git provenance label (short SHA with optional -dirty)")

	if err := flags.Parse(args); err != nil {
		return exitUsage
	}
	if flags.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "check-hub-growth: unexpected positional arguments: %v\n", flags.Args())
		return exitUsage
	}
	if *allowGrowth && !*update {
		_, _ = fmt.Fprintln(stderr, "check-hub-growth: --allow-growth requires --update")
		return exitUsage
	}

	prov := *provenance
	if prov == "" {
		prov = gitProvenance(*root)
	}

	scan, err := scanHubTopLevel(*root)
	if err != nil {
		var noIn noInputError
		if errors.As(err, &noIn) {
			_, _ = fmt.Fprintf(stderr, "check-hub-growth: %v — NOTHING WAS ANALYSED\n", err)
			return exitNoInput
		}
		_, _ = fmt.Fprintf(stderr, "check-hub-growth: %v — NOTHING WAS ANALYSED\n", err)
		return exitToolError
	}

	if *update {
		return runUpdate(*baselinePath, *allowGrowth, prov, scan, stdout, stderr)
	}

	base, err := readBaselineFile(*baselinePath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "check-hub-growth: %v — NOTHING WAS ANALYSED\n", err)
		return exitToolError
	}

	res := evaluate(scan, base)
	if len(res.Violations) > 0 {
		printViolations(stderr, prov, res.Violations)
		return exitViolations
	}

	_, _ = fmt.Fprintf(stderr, "check-hub-growth: analysed %s, %d baselined prod files (%d *Server methods), %d deps_*.go (%d *Server methods), %d zz_alias_*.go — OK\n",
		prov,
		len(scan.Baselined), scan.BaselinedMethodCount(),
		len(scan.Deps), scan.DepsMethodCount(),
		len(scan.Aliases),
	)
	return exitOK
}

func runUpdate(baselinePath string, allowGrowth bool, prov string, scan *ScanResult, stdout, stderr io.Writer) int {
	var base *Baseline
	var err error
	base, err = readBaselineFile(baselinePath)
	if err != nil {
		if allowGrowth && errors.Is(err, fs.ErrNotExist) {
			base = &Baseline{Header: defaultBaselineHeader, ByPath: map[string]int{}}
		} else {
			_, _ = fmt.Fprintf(stderr, "check-hub-growth: %v — NOTHING WAS ANALYSED\n", err)
			return exitToolError
		}
	}

	res := evaluate(scan, base)
	if !allowGrowth && res.HasGrowthOrBridgeViolations() {
		// Refuse to write baseline when growth or bridge violations exist.
		var blocking []Violation
		for _, v := range res.Violations {
			if v.Category != catStaleBaseline {
				blocking = append(blocking, v)
			}
		}
		_, _ = fmt.Fprintf(stderr, "check-hub-growth: --update refused (analysed %s): growth or bridge violations present (use --update --allow-growth only for maintainer-approved exceptions):\n", prov)
		for _, v := range blocking {
			_, _ = fmt.Fprintf(stderr, "  %s\n", v.Message)
		}
		printRemediation(stderr)
		return exitViolations
	}

	// Even with --allow-growth, deps_*.go cap and zz_alias_*.go zero-method rules still hold.
	var bridgeViolations []Violation
	for _, v := range res.Violations {
		if v.Category == catDepsCap || v.Category == catAliasServerMethod {
			bridgeViolations = append(bridgeViolations, v)
		}
	}
	if len(bridgeViolations) > 0 {
		printViolations(stderr, prov, bridgeViolations)
		return exitViolations
	}

	// Compute diff summary for reporting.
	diskByPath := make(map[string]int, len(scan.Baselined))
	for _, f := range scan.Baselined {
		diskByPath[f.RelPath] = f.ServerMethods
	}
	var added, raised, removed, lowered []string
	for _, f := range scan.Baselined {
		old, ok := base.ByPath[f.RelPath]
		if !ok {
			added = append(added, fmt.Sprintf("%s (%d)", f.RelPath, f.ServerMethods))
		} else if f.ServerMethods > old {
			raised = append(raised, fmt.Sprintf("%s (%d -> %d)", f.RelPath, old, f.ServerMethods))
		} else if f.ServerMethods < old {
			lowered = append(lowered, fmt.Sprintf("%s (%d -> %d)", f.RelPath, old, f.ServerMethods))
		}
	}
	for _, e := range base.Entries {
		if _, ok := diskByPath[e.Path]; !ok {
			removed = append(removed, fmt.Sprintf("%s (was %d)", e.Path, e.Count))
		}
	}

	content := formatBaseline(base.Header, scan.Baselined)
	if err := writeBaselineAtomic(baselinePath, content); err != nil {
		_, _ = fmt.Fprintf(stderr, "check-hub-growth: %v\n", err)
		return exitToolError
	}

	if allowGrowth && (len(added) > 0 || len(raised) > 0) {
		_, _ = fmt.Fprintf(stderr, "check-hub-growth: WARNING (--allow-growth, analysed %s): baseline grew (%d added files, %d raised counts):\n", prov, len(added), len(raised))
		for _, s := range added {
			_, _ = fmt.Fprintf(stderr, "  + FILE: %s\n", s)
		}
		for _, s := range raised {
			_, _ = fmt.Fprintf(stderr, "  + COUNT: %s\n", s)
		}
	}

	_, _ = fmt.Fprintf(stdout, "check-hub-growth: updated %s (analysed %s): %d baselined prod files (%d *Server methods); removed %d, lowered %d, added %d, raised %d\n",
		baselinePath, prov, len(scan.Baselined), scan.BaselinedMethodCount(), len(removed), len(lowered), len(added), len(raised))
	return exitOK
}

func printViolations(w io.Writer, prov string, violations []Violation) {
	_, _ = fmt.Fprintf(w, "check-hub-growth: violations found (analysed %s):\n", prov)
	for _, v := range violations {
		_, _ = fmt.Fprintf(w, "  %s\n", v.Message)
	}
	printRemediation(w)
}

func printRemediation(w io.Writer) {
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Remediation:")
	_, _ = fmt.Fprintln(w, "  - New feature or helper: create or extend a pkg/hub/<area> (or pkg/hub/internal/<leaf>)")
	_, _ = fmt.Fprintln(w, "    subpackage and register it in hack/areadag/dag.txt (see AGENTS.md \"Hub subpackages\").")
	_, _ = fmt.Fprintln(w, "  - Extraction bridge: use deps_<area>.go (thin *Server forwarders <= 15 lines) or")
	_, _ = fmt.Fprintln(w, "    zz_alias_<area>.go (0 *Server methods, via hack/pkgmove).")
	_, _ = fmt.Fprintln(w, "  - Stale baseline after extraction: run ./hack/check-hub-growth.sh --update")
}

func gitProvenance(root string) string {
	cmd := exec.Command("git", "-C", root, "rev-parse", "--short", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "unknown"
	}
	st := exec.Command("git", "-C", root, "status", "--porcelain")
	if statusOut, err := st.Output(); err == nil && len(bytesTrimSpace(statusOut)) > 0 {
		sha += "-dirty"
	}
	return sha
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}
