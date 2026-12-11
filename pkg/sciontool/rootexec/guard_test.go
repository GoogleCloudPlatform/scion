/*
Copyright 2026 The Scion Authors.
*/

package rootexec

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// guardedDirs are the root-context packages this guard sweeps: every
// package whose code can run as root (or as a dropped child a root process
// forked) somewhere in a container actor's lifecycle. This is the narrow,
// enforceable slice of the wider "never resolve a bare command name against
// an inherited PATH" rule: a static check over exec.Command/
// exec.CommandContext call sites, not a full data-flow prover.
var guardedDirs = []string{
	"cmd/sciontool",
	"cmd/sciontool/commands",
	"pkg/sciontool/substrate",
	"pkg/sciontool/hooks",
	"pkg/sciontool/hooks/dialects",
	"pkg/sciontool/hooks/handlers",
	"pkg/sciontool/metadata",
	"pkg/sciontool/supervisor",
	"pkg/sciontool/services",
	"pkg/sciontool/telemetry",
	"pkg/sciontool/trajectory",
}

// execSite identifies one exec.Command/exec.CommandContext call site
// without reference to its line number, so unrelated edits elsewhere in the
// file (or gofmt reflowing the call itself) never invalidate an entry:
//
//   - File is the repo-relative, slash-separated path.
//   - Func is the enclosing top-level declaration: "name" for a function,
//     "Recv.name" for a method (pointer receivers drop the "*"). A call
//     inside a closure is attributed to the top-level function containing
//     the closure; a call in a package-level var initializer uses the var's
//     name. Names Go lets a file repeat (func init, blank funcs
//     "func _()", blank methods "func (T) _()", and blank "_" vars and
//     consts) carry their ordinal among same-named declarations in file
//     order ("init#1", "init#2", "_#1", "T._#1"; see enclosingDeclName),
//     so moving a call from one init into another is also a change of
//     Func.
//   - Call is the call expression's normalized text (see
//     normalizeCallText): the Go tokens of the call, with comments, layout
//     and optional trailing commas/semicolons stripped, one space after each
//     comma and semicolon, and a space only where two tokens would otherwise
//     fuse. So `exec.Command("git",\n\t"init", p,\n)` and
//     `exec.Command("git", "init", p)` normalize identically, but any change
//     to the tokens themselves (a different command, argument or variable)
//     does not.
//   - Nth disambiguates textually identical calls within the same Func: 0
//     for the first in source order, 1 for the second, and so on. It is
//     almost always omitted, which is what makes a copy-pasted duplicate of
//     a listed call a new, unlisted site.
type execSite struct {
	File string
	Func string
	Call string
	Nth  int
}

func (s execSite) String() string {
	out := fmt.Sprintf("%s: %s: %s", s.File, s.Func, s.Call)
	if s.Nth > 0 {
		out += fmt.Sprintf(" (occurrence %d)", s.Nth)
	}
	return out
}

// Reasons shared by several execSiteAllowlist entries.
const (
	reasonDropOrFailClosed = "runs as the workload uid via Credential whenever UID/GID>0, or fails closed under RequirePrivilegeDrop"
)

// execSiteAllowlist lists every exec.Command/exec.CommandContext call site
// in guardedDirs whose command argument this guard's static check cannot
// itself prove routes through rootexec.Resolve (or is otherwise not a
// PATH-searched bare name), keyed by execSite (file + enclosing function +
// normalized call text) with a one-line reason. Each reason below is the
// record of why that site is exempt — there is no separate document to
// cross-reference.
//
// A revert of any of these call sites back to an actual bare name literal
// is still caught: the allowlist only excuses "this guard cannot prove the
// current expression safe by itself", never "any expression is fine here".
// Changing a listed call's text, moving it into a different function, or
// adding a second identical call all produce an unlisted site.
var execSiteAllowlist = map[execSite]string{
	// newInitGitCommand / newInitGitCommandContext resolve git through
	// resolveGitForInit (production: rootexec.Resolve; overridden only by tests
	// to substitute a recording fake git binary outside root-owned SearchPath
	// directories).
	{
		File: "cmd/sciontool/commands/init.go",
		Func: "newInitGitCommandContext",
		Call: `exec.CommandContext(ctx, gitPath, args...)`,
	}: "gitPath comes from resolveGitForInit (rootexec.Resolve) a few lines above",
	{
		File: "cmd/sciontool/commands/init.go",
		Func: "newInitGitCommand",
		Call: `exec.Command(gitPath, args...)`,
	}: "gitPath comes from resolveGitForInit (rootexec.Resolve) a few lines above",

	// The harness-provision subcommand's own subprocess: under
	// RequirePrivilegeDrop, hooks.buildDroppedProvisionCmd sets Credential
	// on the *parent* fork that execs this subcommand in the first place
	// (or refuses outright if no valid workload uid/gid is available), so
	// the OS process is already the dropped workload uid/gid by the time
	// this code runs. Outside that mode, this subcommand's own process
	// simply inherits whatever credentials the pre-start hook runner used
	// to exec it (root, on a runtime with no privilege boundary to enforce).
	{
		File: "cmd/sciontool/commands/harness.go",
		Func: "runHarnessProvisionSteps",
		Call: `exec.CommandContext(runCtx, prov.Command[0], prov.Command[1:]...)`,
	}: "runs as the workload uid under RequirePrivilegeDrop (buildDroppedProvisionCmd drops or refuses); inherits the pre-start hook runner's credentials otherwise",

	// hooks/exec_enforced.go's execViaFd: execScriptPath is a constructed
	// "/proc/self/fd/<n>" string, never a bare name — PATH is never
	// consulted for it, so there is nothing for this guard to resolve
	// through rootexec.
	{
		File: "pkg/sciontool/hooks/exec_enforced.go",
		Func: "execViaFd",
		Call: `exec.Command(execScriptPath)`,
	}: "constructed /proc/self/fd path, not a bare name; PATH is never consulted",

	// hooks/lifecycle.go's executeScript, non-enforced branch (returns
	// early via executeScriptEnforced when EnforcePrivilegeDrop is set):
	// path is an absolute path built by the caller, not a bare name — PATH
	// is never consulted for it, so there is nothing for this guard to
	// resolve through rootexec.
	{
		File: "pkg/sciontool/hooks/lifecycle.go",
		Func: "LifecycleManager.executeScript",
		Call: `exec.Command(path)`,
	}: "non-enforced branch (EnforcePrivilegeDrop unset); path is an absolute path, not a bare name",

	// supervisor.Run: args[0] is the operator/harness-selected entrypoint.
	// Run() sets a Credential before Start() whenever UID/GID are supplied,
	// and fails closed (ErrPrivilegeDropRequired) instead of falling
	// through to run as root when RequirePrivilegeDrop is set and they are
	// not — the same Go-level "drop before exec" model rootexec's own doc
	// comment describes as the preferred route: the bare-name lookup
	// happens in the (root) parent using its inherited PATH, and the
	// resulting process runs as the workload's own uid whenever that
	// happens.
	{
		File: "pkg/sciontool/supervisor/supervisor.go",
		Func: "Supervisor.Run",
		Call: `exec.Command(args[0], args[1:]...)`,
	}: reasonDropOrFailClosed,

	// services' (*managedService).start (services/manager.go):
	// svc.spec.Command[0] comes from a workload-supplied services.yaml.
	// start() itself requires uid/gid>0 (or fails closed with
	// services.ErrPrivilegeDropRequired under requirePrivilegeDrop) before
	// any service is started — the identical Go-level drop-before-exec
	// model as supervisor.Run.
	{
		File: "pkg/sciontool/services/manager.go",
		Func: "managedService.start",
		Call: `exec.Command(svc.spec.Command[0], svc.spec.Command[1:]...)`,
	}: reasonDropOrFailClosed,

	// runExec's shPath is assigned a few lines above from execResolve("sh")
	// (production: rootexec.Resolve) and used here as both the exec target
	// and the "-c" interpreter, never a bare name — this guard's static
	// check cannot itself follow that value across the intervening
	// execUserCredential call to confirm it never changes.
	{
		File: "pkg/sciontool/substrate/exec_run_unix.go",
		Func: "runExec",
		Call: `execCommandContext(runCtx, shPath, "-c", cmdString)`,
	}: "shPath comes from execResolve (rootexec.Resolve) a few lines above",

	// startSubstratePTY's tmuxPath is assigned in servePTY from
	// execResolve("tmux") (production: rootexec.Resolve) before invoking
	// startSubstratePTY, never a bare name — this guard's static check
	// cannot follow the resolved value across the function boundary.
	{
		File: "pkg/sciontool/substrate/pty_unix.go",
		Func: "startSubstratePTY",
		Call: `exec.Command(tmuxPath, "attach-session", "-t", session)`,
	}: "tmuxPath comes from execResolve (rootexec.Resolve) in servePTY before calling startSubstratePTY",

	// trajectory/normalize_exec_unix.go's buildCommand: e.selfExe defaults to
	// rootexec.SelfExe() ("/proc/self/exe") and is validated as an absolute
	// path in NewSandboxExecutor; the child runs with dropped workload
	// Credential when root (failing closed if UID/GID <= 0) or under the
	// current non-root UID with PR_SET_DUMPABLE=0 when AllowCurrentNonRoot is
	// set (resource limits only, no filesystem/identity separation).
	{
		File: "pkg/sciontool/trajectory/normalize_exec_unix.go",
		Func: "SandboxExecutor.buildCommand",
		Call: `exec.CommandContext(ctx, e.selfExe, shimArgs...)`,
	}: "e.selfExe defaults to rootexec.SelfExe() (/proc/self/exe), validated absolute, and drops credentials when root",

	// trajectory's newSnapshotProducer re-execs rootexec.SelfExe()
	// ("/proc/self/exe") with Credential dropped to ownerUID:ownerGID (failing
	// closed if ownerUID <= 0 || ownerGID <= 0) so root never parses
	// agent-writable SQLite databases in-process.
	{
		File: "pkg/sciontool/trajectory/privexec_unix.go",
		Func: "newSnapshotProducer",
		Call: `exec.CommandContext(vacCtx, selfExe, args...)`,
	}: "selfExe comes from rootexec.SelfExe() (/proc/self/exe) and drops privileges via Credential",

	// trajectory's newExportRunner re-execs rootexec.SelfExe()
	// ("/proc/self/exe" internal exec-export) so the dropped-privilege child
	// lowers its own RLIMIT_FSIZE before exec'ing the resolved export binary
	// (exePath is resolved against rootexec.SearchPath or is absolute; when
	// running as root it drops privileges via Credential to ownerUID:ownerGID
	// and fails closed with shipper.ErrRootExportRefused if
	// ownerUID <= 0 || ownerGID <= 0).
	{
		File: "pkg/sciontool/trajectory/privexec_unix.go",
		Func: "newExportRunner",
		Call: `exec.CommandContext(runCtx, selfExe, args...)`,
	}: "selfExe comes from rootexec.SelfExe() (/proc/self/exe) and drops privileges via Credential",
}

// execEnvAllowlist lists every exec.Command/exec.CommandContext call site in
// guardedDirs that does not directly assign cmd.Env = rootexec.Env(...) in its
// enclosing statement list (for example, because it drops privileges via
// Credential, uses another dedicated from-scratch environment builder, or
// delegates cmd.Env setup to a helper), keyed by execSite with a one-line
// justification. Any unlisted site without a provable rootexec.Env(...)
// assignment — and any stale entry here — fails
// TestNoRootContextExecInheritsUnscrubbedEnv.
var execEnvAllowlist = map[execSite]string{
	// runHarnessProvisionSteps runs as the workload uid under
	// RequirePrivilegeDrop (buildDroppedProvisionCmd drops or refuses) and
	// builds a controlled environment via minimalEnv (with SCION_* hints for
	// the provisioner). Outside RequirePrivilegeDrop, it inherits the
	// pre-start hook runner's credentials and non-enforced mode claims no
	// root/workload boundary.
	{
		File: "cmd/sciontool/commands/harness.go",
		Func: "runHarnessProvisionSteps",
		Call: `exec.CommandContext(runCtx, prov.Command[0], prov.Command[1:]...)`,
	}: "runs as workload uid under RequirePrivilegeDrop and sets cmd.Env = minimalEnv(home, manifest); non-enforced mode claims no root/workload boundary, so inherited PATH and SCION_* in minimalEnv are accepted",

	// execViaFd constructs the /proc/self/fd command and returns it to
	// LifecycleManager.buildEnforcedCmd, which sets hardenedRootHookEnv() when
	// running as root or drops Credential + sets droppedHookEnv()/
	// buildDroppedProvisionCmd when running as the workload user.
	{
		File: "pkg/sciontool/hooks/exec_enforced.go",
		Func: "execViaFd",
		Call: `exec.Command(execScriptPath)`,
	}: "caller buildEnforcedCmd sets hardenedRootHookEnv() when root or drops Credential + sets dropped env",

	// Non-enforced branch (EnforcePrivilegeDrop unset); sets cmd.Env =
	// m.hookEnv() (os.Environ() minus withheld keys). Non-enforced mode claims
	// no root/workload boundary, so inherited env is accepted.
	{
		File: "pkg/sciontool/hooks/lifecycle.go",
		Func: "LifecycleManager.executeScript",
		Call: `exec.Command(path)`,
	}: "non-enforced branch (EnforcePrivilegeDrop unset) sets cmd.Env = m.hookEnv() (os.Environ() minus withheld keys); non-enforced mode claims no root/workload boundary, so inherited env is accepted",

	// detectLocalMuseVersion delegates command hardening to
	// configureMuseProbeCmd on the next line, which sets
	// cmd.Env = rootexec.Env("MUSE_NO_AUTO_UPDATE=1").
	{
		File: "pkg/sciontool/hooks/handlers/muse_turn_delta.go",
		Func: "detectLocalMuseVersion",
		Call: `exec.CommandContext(cctx, museBin, "--version")`,
	}: `configureMuseProbeCmd sets cmd.Env = rootexec.Env("MUSE_NO_AUTO_UPDATE=1") on the next line`,

	// Supervisor.Run drops privileges via Credential (or fails closed with
	// ErrPrivilegeDropRequired) and sets s.cmd.Env via ChildEnv.
	{
		File: "pkg/sciontool/supervisor/supervisor.go",
		Func: "Supervisor.Run",
		Call: `exec.Command(args[0], args[1:]...)`,
	}: reasonDropOrFailClosed + "; sets s.cmd.Env via ChildEnv",

	// managedService.start drops privileges via Credential (or fails closed
	// with ErrPrivilegeDropRequired) and sets cmd.Env = svc.env.
	{
		File: "pkg/sciontool/services/manager.go",
		Func: "managedService.start",
		Call: `exec.Command(svc.spec.Command[0], svc.spec.Command[1:]...)`,
	}: reasonDropOrFailClosed + "; sets cmd.Env = svc.env",

	// SandboxExecutor.buildCommand builds a from-scratch environment via
	// BuildNormalizeEnvWithExtra (no os.Environ() or SCION_* vars) and drops
	// Credential when running as root (failing closed if UID/GID <= 0).
	{
		File: "pkg/sciontool/trajectory/normalize_exec_unix.go",
		Func: "SandboxExecutor.buildCommand",
		Call: `exec.CommandContext(ctx, e.selfExe, shimArgs...)`,
	}: "sets cmd.Env from BuildNormalizeEnvWithExtra (from-scratch) and drops Credential when root",
}

// aliasKind records what kind of exec constructor a package-level var
// aliases: argIndex is the position of the command-name argument (0 for
// exec.Command-shaped, 1 for exec.CommandContext-shaped, which takes a
// context.Context first).
type aliasKind struct{ argIndex int }

type fileCheckFunc func(fset *token.FileSet, relPath string, f *ast.File, aliases map[string]aliasKind) (violations []string, seen []execSite)

func sweepGuardedDirs(t *testing.T, check fileCheckFunc) (violations []string, seenAllowlist map[execSite]bool) {
	t.Helper()
	repoRoot := findRepoRoot(t)

	fset := token.NewFileSet()
	seenAllowlist = map[execSite]bool{}

	for _, dir := range guardedDirs {
		absDir := filepath.Join(repoRoot, dir)
		entries, err := os.ReadDir(absDir)
		if err != nil {
			t.Fatalf("read %s: %v", absDir, err)
		}

		// Pass 1: collect this package's own package-level
		// exec.Command/exec.CommandContext aliases (e.g. "var
		// execCommandContext = exec.CommandContext"), across every non-test
		// file in the directory.
		files := map[string]*ast.File{}
		var parsed []*ast.File
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			path := filepath.Join(absDir, e.Name())
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			files[path] = f
			parsed = append(parsed, f)
		}
		aliases := collectPackageExecAliases(parsed)

		// Pass 2: run the file check over every parsed file in the package.
		for path, f := range files {
			relPath, err := filepath.Rel(repoRoot, path)
			if err != nil {
				t.Fatalf("relpath %s: %v", path, err)
			}
			relPath = filepath.ToSlash(relPath)

			v, seen := check(fset, relPath, f, aliases)
			violations = append(violations, v...)
			for _, s := range seen {
				seenAllowlist[s] = true
			}
		}
	}
	return violations, seenAllowlist
}

func TestNoRootContextExecUsesABareUnresolvedCommandName(t *testing.T) {
	violations, seenAllowlist := sweepGuardedDirs(t, func(fset *token.FileSet, relPath string, f *ast.File, aliases map[string]aliasKind) ([]string, []execSite) {
		return checkFileExecSites(fset, relPath, f, aliases, execSiteAllowlist)
	})

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Errorf("found %d root-context exec call(s) with an unresolved bare command name:\n%s",
			len(violations), strings.Join(violations, "\n"))
	}

	// Keep the allowlist honest: an entry for a site that no longer exists
	// (the call was removed, moved to another function, rewritten, or
	// genuinely fixed) should be deleted, not left to silently mask the
	// next real regression.
	if stale := staleAllowlistEntries(execSiteAllowlist, seenAllowlist); len(stale) > 0 {
		t.Errorf("execSiteAllowlist has %d stale entry/entries (no matching call site found) — remove or update them:\n%s",
			len(stale), strings.Join(stale, "\n"))
	}
}

func TestNoRootContextExecInheritsUnscrubbedEnv(t *testing.T) {
	violations, seenAllowlist := sweepGuardedDirs(t, func(fset *token.FileSet, relPath string, f *ast.File, aliases map[string]aliasKind) ([]string, []execSite) {
		return checkFileExecEnvSites(fset, relPath, f, aliases, execEnvAllowlist)
	})

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Errorf("found %d root-context exec call(s) without a provably scrubbed cmd.Env = rootexec.Env(...):\n%s",
			len(violations), strings.Join(violations, "\n"))
	}

	if stale := staleAllowlistEntries(execEnvAllowlist, seenAllowlist); len(stale) > 0 {
		t.Errorf("execEnvAllowlist has %d stale entry/entries (no matching call site found) — remove or update them:\n%s",
			len(stale), strings.Join(stale, "\n"))
	}
}

// checkFileExecSites runs the guard over one parsed file: every (possibly
// aliased) exec.Command/exec.CommandContext call whose command argument is
// not provably safe must match an allowlist entry, or it is reported as a
// violation. A renamed or dot import of os/exec, and any use of an exec
// constructor as a value the guard cannot follow (see execValueEscapes),
// are violations too, and cannot be allowlisted. It returns the violations
// and the allowlist entries matched.
func checkFileExecSites(fset *token.FileSet, relPath string, f *ast.File, aliases map[string]aliasKind, allowlist map[execSite]string) (violations []string, seen []execSite) {
	funcLikes := collectFuncLikes(f)
	resolver := newExecResolver(f, aliases)
	violations = append(violations, execImportViolations(fset, relPath, f)...)
	violations = append(violations, execValueEscapes(fset, relPath, f, resolver)...)
	occurrences := map[execSite]int{}

	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		argIndex, isExecCall := classifyExecCall(call, resolver)
		if !isExecCall {
			return true
		}
		if len(call.Args) <= argIndex {
			return true
		}

		// ast.Inspect visits nodes in source order, so Nth counts
		// textually identical calls in the same function top to bottom.
		base := execSite{
			File: relPath,
			Func: enclosingDeclName(f, call.Pos()),
			Call: normalizeCallText(fset, call),
		}
		site := base
		site.Nth = occurrences[base]
		occurrences[base]++

		if isProvenSafe(call.Args[argIndex], funcLikes, call.Pos()) {
			return true
		}
		if _, ok := allowlist[site]; ok {
			seen = append(seen, site)
			return true
		}
		violations = append(violations, fmt.Sprintf(
			"%s (line %d): exec call's command argument is not provably routed through rootexec.Resolve (or an absolute/literal path), and is not on the allowlist",
			site, fset.Position(call.Pos()).Line))
		return true
	})
	return violations, seen
}

// checkFileExecEnvSites checks that every (possibly aliased)
// exec.Command/exec.CommandContext call in f either unconditionally sets
// <cmd>.Env = rootexec.Env(...) in its enclosing statement list (without
// overwriting it with an unscrubbed value or starting the command first), or
// matches an entry in allowlist. It returns violations and the allowlist
// entries matched.
func checkFileExecEnvSites(fset *token.FileSet, relPath string, f *ast.File, aliases map[string]aliasKind, allowlist map[execSite]string) (violations []string, seen []execSite) {
	funcLikes := collectFuncLikes(f)
	resolver := newExecResolver(f, aliases)
	occurrences := map[execSite]int{}

	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		argIndex, isExecCall := classifyExecCall(call, resolver)
		if !isExecCall {
			return true
		}
		if len(call.Args) <= argIndex {
			return true
		}

		base := execSite{
			File: relPath,
			Func: enclosingDeclName(f, call.Pos()),
			Call: normalizeCallText(fset, call),
		}
		site := base
		site.Nth = occurrences[base]
		occurrences[base]++

		if hasProvenScrubbedEnv(call, funcLikes) {
			return true
		}
		if _, ok := allowlist[site]; ok {
			seen = append(seen, site)
			return true
		}
		violations = append(violations, fmt.Sprintf(
			"%s (line %d): exec call does not provably set cmd.Env = rootexec.Env(...), and is not on execEnvAllowlist",
			site, fset.Position(call.Pos()).Line))
		return true
	})
	return violations, seen
}

// hasProvenScrubbedEnv reports whether call's returned *exec.Cmd is bound to a
// local variable (or selector like s.cmd) and unconditionally assigned
// <target>.Env = rootexec.Env(...) in a subsequent sibling statement of the
// same statement list — before <target> is started, reassigned, or returned —
// and is not subsequently overwritten with a non-scrubbed environment.
func hasProvenScrubbedEnv(call *ast.CallExpr, funcLikes []funcLike) bool {
	fl := enclosingFunc(funcLikes, call.Pos())
	if fl == nil {
		return false
	}
	stmts, stmtIdx := findEnclosingStmtList(fl.body, call.Pos())
	if stmts == nil || stmtIdx < 0 {
		return false
	}
	targetKey := assignedCmdTarget(stmts[stmtIdx], call)
	if targetKey == "" {
		return false
	}

	envSet := false
	for _, stmt := range stmts[stmtIdx+1:] {
		if rhs, ok := assignsTargetEnv(stmt, targetKey); ok {
			if isProvenScrubbedEnvExpr(rhs, fl.body, stmt.Pos(), targetKey, envSet) {
				envSet = true
			} else {
				envSet = false
			}
			continue
		}
		if assignsTarget(stmt, targetKey) {
			break
		}
		switch stmt.(type) {
		case *ast.ReturnStmt, *ast.BranchStmt:
			return envSet
		}
		if !envSet && startsTargetCmd(stmt, targetKey) {
			return false
		}
		if hasNestedUnsafeEnvOverwrite(stmt, fl.body, targetKey, envSet) {
			return false
		}
	}
	return envSet
}

// findEnclosingStmtList finds the innermost statement slice (BlockStmt.List,
// CaseClause.Body, or CommClause.Body) inside root whose element at index idx
// contains pos.
func findEnclosingStmtList(root ast.Node, pos token.Pos) ([]ast.Stmt, int) {
	var bestList []ast.Stmt
	bestIdx := -1
	bestSpan := token.Pos(0)

	checkList := func(list []ast.Stmt) {
		for i, s := range list {
			if s.Pos() <= pos && pos <= s.End() {
				span := s.End() - s.Pos()
				if bestIdx < 0 || span < bestSpan {
					bestList = list
					bestIdx = i
					bestSpan = span
				}
				break
			}
		}
	}

	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil || pos < n.Pos() || pos > n.End() {
			return false
		}
		switch node := n.(type) {
		case *ast.BlockStmt:
			checkList(node.List)
		case *ast.CaseClause:
			checkList(node.Body)
		case *ast.CommClause:
			checkList(node.Body)
		}
		return true
	})
	return bestList, bestIdx
}

// assignedCmdTarget returns the canonical target key (e.g. "cmd" or "s.cmd")
// if stmt directly assigns call to a non-blank variable or selector via :=, =,
// or var, and "" otherwise.
func assignedCmdTarget(stmt ast.Stmt, call *ast.CallExpr) string {
	switch s := stmt.(type) {
	case *ast.AssignStmt:
		if (s.Tok != token.DEFINE && s.Tok != token.ASSIGN) || len(s.Lhs) != len(s.Rhs) {
			return ""
		}
		for i, rhs := range s.Rhs {
			if ast.Unparen(rhs) == call {
				return exprTargetKey(s.Lhs[i])
			}
		}
	case *ast.DeclStmt:
		gd, ok := s.Decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			return ""
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != len(vs.Values) {
				continue
			}
			for i, val := range vs.Values {
				if ast.Unparen(val) == call {
					return exprTargetKey(vs.Names[i])
				}
			}
		}
	}
	return ""
}

// exprTargetKey returns a canonical dotted identifier path for a non-blank
// identifier or chain of field selectors (e.g. "cmd", "s.cmd"), or "" for any
// other expression (blank "_", index expressions, calls, etc.).
func exprTargetKey(expr ast.Expr) string {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		if e.Name == "_" {
			return ""
		}
		return e.Name
	case *ast.SelectorExpr:
		base := exprTargetKey(e.X)
		if base == "" {
			return ""
		}
		return base + "." + e.Sel.Name
	default:
		return ""
	}
}

// assignsTargetEnv reports whether stmt is a direct assignment to
// <targetKey>.Env and returns its RHS expression.
func assignsTargetEnv(stmt ast.Stmt, targetKey string) (ast.Expr, bool) {
	assign, ok := stmt.(*ast.AssignStmt)
	if !ok || assign.Tok != token.ASSIGN || len(assign.Lhs) != len(assign.Rhs) {
		return nil, false
	}
	want := targetKey + ".Env"
	for i, lhs := range assign.Lhs {
		if exprTargetKey(lhs) == want {
			return assign.Rhs[i], true
		}
	}
	return nil, false
}

// assignsTarget reports whether stmt directly reassigns targetKey itself.
func assignsTarget(stmt ast.Stmt, targetKey string) bool {
	assign, ok := stmt.(*ast.AssignStmt)
	if !ok || (assign.Tok != token.ASSIGN && assign.Tok != token.DEFINE) {
		return false
	}
	for _, lhs := range assign.Lhs {
		if exprTargetKey(lhs) == targetKey {
			return true
		}
	}
	return false
}

// startsTargetCmd reports whether stmt invokes Run, Start, Output, or
// CombinedOutput on targetKey.
func startsTargetCmd(stmt ast.Stmt, targetKey string) bool {
	var started bool
	ast.Inspect(stmt, func(n ast.Node) bool {
		if started {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if exprTargetKey(sel.X) != targetKey {
			return true
		}
		switch sel.Sel.Name {
		case "Run", "Start", "Output", "CombinedOutput":
			started = true
			return false
		}
		return true
	})
	return started
}

// hasNestedUnsafeEnvOverwrite reports whether stmt contains a nested
// assignment to <targetKey>.Env whose RHS is not provably scrubbed.
func hasNestedUnsafeEnvOverwrite(stmt ast.Stmt, body *ast.BlockStmt, targetKey string, alreadyScrubbed bool) bool {
	var unsafe bool
	want := targetKey + ".Env"
	ast.Inspect(stmt, func(n ast.Node) bool {
		if unsafe {
			return false
		}
		assign, ok := n.(*ast.AssignStmt)
		if !ok || assign.Tok != token.ASSIGN || len(assign.Lhs) != len(assign.Rhs) {
			return true
		}
		for i, lhs := range assign.Lhs {
			if exprTargetKey(lhs) == want {
				if !isProvenScrubbedEnvExpr(assign.Rhs[i], body, assign.Pos(), targetKey, alreadyScrubbed) {
					unsafe = true
					return false
				}
			}
		}
		return true
	})
	return unsafe
}

// isProvenScrubbedEnvExpr reports whether rhs is provably a scrubbed
// environment: a direct rootexec.Env(...) call, a local identifier whose
// nearest preceding assignment in body is rootexec.Env(...), or (when
// alreadyScrubbed is true) append(<targetKey>.Env, ...). Any expression whose
// subtree contains an os.Environ() call is rejected so rootexec.Env(os.Environ()...)
// and append(cmd.Env, os.Environ()...) cannot bypass the guard.
func isProvenScrubbedEnvExpr(rhs ast.Expr, body *ast.BlockStmt, pos token.Pos, targetKey string, alreadyScrubbed bool) bool {
	if containsOSEnvironCall(rhs) {
		return false
	}
	switch e := ast.Unparen(rhs).(type) {
	case *ast.CallExpr:
		if isRootexecEnvCall(e) {
			return true
		}
		return alreadyScrubbed && isAppendToTargetEnv(e, targetKey)
	case *ast.Ident:
		prev := lastAssignmentBefore(body, e.Name, pos)
		if prev == nil || containsOSEnvironCall(prev) {
			return false
		}
		call, ok := ast.Unparen(prev).(*ast.CallExpr)
		return ok && isRootexecEnvCall(call)
	default:
		return false
	}
}

// containsOSEnvironCall reports whether expr contains any call to os.Environ().
func containsOSEnvironCall(expr ast.Expr) bool {
	var found bool
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkgIdent, ok := sel.X.(*ast.Ident)
		if ok && pkgIdent.Name == "os" && sel.Sel.Name == "Environ" {
			found = true
			return false
		}
		return true
	})
	return found
}

// isRootexecEnvCall reports whether call is exactly "rootexec.Env(...)".
func isRootexecEnvCall(call *ast.CallExpr) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	return ok && pkgIdent.Name == "rootexec" && sel.Sel.Name == "Env"
}

// isAppendToTargetEnv reports whether call is append(<targetKey>.Env, ...).
func isAppendToTargetEnv(call *ast.CallExpr, targetKey string) bool {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok || id.Name != "append" || len(call.Args) < 1 {
		return false
	}
	return exprTargetKey(call.Args[0]) == targetKey+".Env"
}

// staleAllowlistEntries returns, sorted, every allowlist entry not in seen.
func staleAllowlistEntries(allowlist map[execSite]string, seen map[execSite]bool) []string {
	var stale []string
	for site := range allowlist {
		if !seen[site] {
			stale = append(stale, site.String())
		}
	}
	sort.Strings(stale)
	return stale
}

// enclosingDeclName names the top-level declaration containing pos:
// "name" for a function, "Recv.name" for a method (with any "*" and type
// parameters dropped from the receiver), the first declared name for a
// package-level var/const initializer, or "<file>" if pos is in none.
//
// Go lets these top-level names repeat within one file, so each carries
// its 1-based ordinal among same-named declarations in file order:
//
//   - func init: "init#1", "init#2", ...
//   - blank funcs func _() and blank var/const specs (first name _): one
//     shared counter, "_#1", "_#2", ...
//   - blank methods func (T) _(): one counter per receiver base type
//     (value and pointer receivers share it), "T._#1", "T._#2", ...
//
// Every other name that can hold a call is unique per file (or per
// receiver type), so it needs no ordinal: non-blank funcs, non-blank
// methods (including a method named init), and value specs whose first
// name is not _. Repeatable names that cannot hold an exec call (blank
// types, blank imports) never reach here. A multi-name value spec is one
// declaration, keyed by its first name, so swapping calls between its
// values is a reorder within one Func, like reordering a function body.
//
// The ordinal counts declarations, not lines, so it is stable across line
// shifts and reflows, yet moving a call from one repeated declaration into
// another changes its key. Adding or removing an earlier declaration of
// the same name renumbers the later ones, which errs on the strict side
// (stale entry plus violation) and is rare.
func enclosingDeclName(f *ast.File, pos token.Pos) string {
	repeats := map[string]int{} // ordinal so far per repeatable key
	numbered := func(key string) string {
		repeats[key]++
		return fmt.Sprintf("%s#%d", key, repeats[key])
	}
	ordinal := func(name string) string {
		if name != "init" && name != "_" {
			return name
		}
		return numbered(name)
	}
	for _, decl := range f.Decls {
		contains := pos >= decl.Pos() && pos <= decl.End()
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil && len(d.Recv.List) > 0 {
				name := d.Name.Name
				if recv := receiverTypeName(d.Recv.List[0].Type); recv != "" {
					name = recv + "." + name
				}
				// Only blank method names repeat; a method named init is
				// an ordinary, unique method.
				if d.Name.Name == "_" {
					name = numbered(name)
				}
				if contains {
					return name
				}
				continue
			}
			if name := ordinal(d.Name.Name); contains {
				return name
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) == 0 {
					continue
				}
				if name := ordinal(vs.Names[0].Name); contains && pos >= vs.Pos() && pos <= vs.End() {
					return name
				}
			}
		}
	}
	return "<file>"
}

// receiverTypeName strips pointer and type-parameter syntax from a method
// receiver type, returning the bare type name.
func receiverTypeName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return receiverTypeName(e.X)
	case *ast.IndexExpr:
		return receiverTypeName(e.X)
	case *ast.IndexListExpr:
		return receiverTypeName(e.X)
	case *ast.ParenExpr:
		return receiverTypeName(e.X)
	case *ast.Ident:
		return e.Name
	}
	return ""
}

// normalizeCallText renders call as a canonical single line that depends
// only on its Go token sequence, not on how the tokens are laid out:
//
//  1. The call is printed with go/printer and re-tokenized with go/scanner
//     (comments are skipped).
//  2. Every semicolon — explicit, or inserted automatically at a line break
//     — becomes ";". A semicolon directly before a closing bracket or at the
//     very end is dropped (Go makes it optional there), as is a comma
//     directly before a closing bracket. So statement boundaries inside a
//     func-literal argument are kept whether they were written as line
//     breaks or as ";", and `func(){ x(); y() }` on one line and the same
//     body across several lines both normalize to `func(){x(); y()}`.
//  3. The tokens are joined with exactly one space after each comma and
//     semicolon, and otherwise with no space unless the two adjacent tokens
//     would re-scan as something else when concatenated (an identifier and
//     a keyword, `&` `&` vs `&&`, `-` `-` vs `--`, `/` `*` vs a comment
//     opener, ...), in which case they get a single space.
//
// Step 3 makes the result re-scan to exactly the token sequence it was built
// from, so two different token sequences never share a key, while gofmt
// reflowing the call (or a human wrapping its arguments) leaves it unchanged.
func normalizeCallText(fset *token.FileSet, call *ast.CallExpr) string {
	var printed bytes.Buffer
	if err := printer.Fprint(&printed, fset, call); err != nil {
		// Printing an in-memory AST node into a buffer does not fail in
		// practice; fall back to something that still never matches a
		// real allowlist entry.
		return fmt.Sprintf("<unprintable call: %v>", err)
	}

	toks := scanTokens(printed.Bytes())
	var kept []scannedToken
	for i, t := range toks {
		if t.tok == token.SEMICOLON || t.tok == token.COMMA {
			if i+1 == len(toks) {
				continue // trailing (automatic) semicolon at the end
			}
			switch toks[i+1].tok {
			case token.RPAREN, token.RBRACK, token.RBRACE:
				continue // optional separator before a closing bracket
			}
		}
		kept = append(kept, t)
	}

	var b strings.Builder
	for i, t := range kept {
		if i > 0 {
			prev := kept[i-1]
			if prev.tok == token.COMMA || prev.tok == token.SEMICOLON || !scansApart(prev, t) {
				b.WriteByte(' ')
			}
		}
		b.WriteString(t.lit)
	}
	return b.String()
}

// scannedToken is one go/scanner token with its source text: the literal
// for identifiers, keywords and literals, ";" for any semicolon, and the
// operator's spelling otherwise.
type scannedToken struct {
	tok token.Token
	lit string
}

// scanTokens tokenizes src with go/scanner, skipping comments and spelling
// every semicolon (explicit or automatically inserted) as ";".
func scanTokens(src []byte) []scannedToken {
	var toks []scannedToken
	tf := token.NewFileSet().AddFile("", -1, len(src))
	var s scanner.Scanner
	s.Init(tf, src, nil, 0) // mode 0: comments are skipped
	for {
		_, tk, lit := s.Scan()
		if tk == token.EOF {
			return toks
		}
		switch {
		case tk == token.SEMICOLON:
			lit = ";"
		case lit == "":
			lit = tk.String()
		}
		toks = append(toks, scannedToken{tk, lit})
	}
}

// scansApart reports whether a's text immediately followed by b's text
// re-scans as exactly the two tokens a and b, i.e. whether they can be
// written with no space between them without fusing into something else.
func scansApart(a, b scannedToken) bool {
	got := scanTokens([]byte(a.lit + b.lit))
	// Drop the semicolon the scanner inserts at EOF after an identifier,
	// literal, or closing bracket; it is not part of either token.
	if n := len(got); n > 0 && got[n-1].tok == token.SEMICOLON && b.tok != token.SEMICOLON {
		got = got[:n-1]
	}
	return len(got) == 2 && got[0] == a && got[1] == b
}

// execImportNames returns the local names under which f imports "os/exec"
// (a renamed import adds its name) and whether f dot-imports it. The
// canonical name "exec" is always included, so a file is matched exactly as
// before even when its import is plain or absent (as in a synthetic
// fixture).
func execImportNames(f *ast.File) (names map[string]bool, dot bool) {
	names = map[string]bool{"exec": true}
	for _, imp := range f.Imports {
		if !isExecImport(imp) || imp.Name == nil {
			continue
		}
		switch imp.Name.Name {
		case ".":
			dot = true
		case "_":
		default:
			names[imp.Name.Name] = true
		}
	}
	return names, dot
}

func isExecImport(imp *ast.ImportSpec) bool {
	return strings.Trim(imp.Path.Value, "`\"") == "os/exec"
}

// execImportViolations rejects renamed and dot imports of "os/exec" in a
// guarded file. The guard still resolves calls made through either form
// (see execResolver), so such a call is classified too; rejecting the
// import itself keeps every exec call greppable as exec.Command or
// exec.CommandContext and keeps the syntactic resolver's job small.
func execImportViolations(fset *token.FileSet, relPath string, f *ast.File) []string {
	var out []string
	for _, imp := range f.Imports {
		if !isExecImport(imp) || imp.Name == nil {
			continue
		}
		line := fset.Position(imp.Pos()).Line
		switch imp.Name.Name {
		case "exec", "_":
		case ".":
			out = append(out, fmt.Sprintf(
				"%s (line %d): dot import of os/exec; guarded files must import it as plain \"os/exec\"",
				relPath, line))
		default:
			out = append(out, fmt.Sprintf(
				"%s (line %d): os/exec imported under the name %q; guarded files must import it as plain \"os/exec\"",
				relPath, line, imp.Name.Name))
		}
	}
	return out
}

// execFuncKind reports whether expr (parentheses stripped) names
// exec.Command or exec.CommandContext through the file's own import of
// os/exec, whether plain, renamed (pkgNames) or dot-imported (dot). It does
// not consult aliases; see execResolver.funcRef for that.
func execFuncKind(expr ast.Expr, pkgNames map[string]bool, dot bool) (aliasKind, bool) {
	var name string
	switch e := ast.Unparen(expr).(type) {
	case *ast.SelectorExpr:
		pkgIdent, ok := e.X.(*ast.Ident)
		if !ok || !pkgNames[pkgIdent.Name] {
			return aliasKind{}, false
		}
		name = e.Sel.Name
	case *ast.Ident:
		if !dot {
			return aliasKind{}, false
		}
		name = e.Name
	default:
		return aliasKind{}, false
	}
	switch name {
	case "Command":
		return aliasKind{argIndex: 0}, true
	case "CommandContext":
		return aliasKind{argIndex: 1}, true
	}
	return aliasKind{}, false
}

// collectExecAliases scans f for top-level var declarations whose value is
// an exec constructor ("var X = exec.Command", "var X = x.CommandContext"
// through a renamed import, "var X = Command" through a dot import) or an
// alias already recorded ("var Y = X"), and records them in aliases. These
// are package-wide, so collectPackageExecAliases runs it over every file of
// a package until aliases stops growing, which follows chains in any
// declaration order, within a file or across files.
func collectExecAliases(f *ast.File, aliases map[string]aliasKind) {
	pkgNames, dot := execImportNames(f)
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != len(vs.Values) {
				continue
			}
			for i, val := range vs.Values {
				name := vs.Names[i].Name
				if _, done := aliases[name]; done || name == "_" {
					continue
				}
				k, ok := execFuncKind(val, pkgNames, dot)
				if !ok {
					if id, isIdent := ast.Unparen(val).(*ast.Ident); isIdent {
						k, ok = aliases[id.Name]
					}
				}
				if ok {
					aliases[name] = k
				}
			}
		}
	}
}

// collectPackageExecAliases runs collectExecAliases over every file of one
// package until no new alias appears, so an alias of an alias declared in
// another file of the package is found regardless of file order.
func collectPackageExecAliases(files []*ast.File) map[string]aliasKind {
	aliases := map[string]aliasKind{}
	for n := -1; n != len(aliases); {
		n = len(aliases)
		for _, f := range files {
			collectExecAliases(f, aliases)
		}
	}
	return aliases
}

// localAlias is a variable declared inside a function body whose value is
// an exec constructor (e.g. "cmd := exec.Command", "var f =
// exec.CommandContext", or a "f = exec.Command" whose f is declared in that
// same body). It is visible from pos to end, the smallest enclosing
// function or closure body.
type localAlias struct {
	name     string
	kind     aliasKind
	pos, end token.Pos
}

// execResolver resolves, syntactically, which expressions in one file name
// exec.Command or exec.CommandContext: directly through the file's plain,
// renamed or dot import of os/exec, through a package-level alias, or
// through a local alias. It does no real scoping (a local alias is visible
// in its whole enclosing function body), which errs on the side of
// classifying more calls as exec calls, never fewer.
type execResolver struct {
	pkgNames   map[string]bool
	dot        bool
	pkgAliases map[string]aliasKind
	local      []localAlias
	// aliasValues holds the (unparenthesized) value expressions consumed
	// by a recognized alias definition, which are therefore not escapes.
	aliasValues map[ast.Expr]bool
}

func newExecResolver(f *ast.File, pkgAliases map[string]aliasKind) *execResolver {
	pkgNames, dot := execImportNames(f)
	r := &execResolver{
		pkgNames:    pkgNames,
		dot:         dot,
		pkgAliases:  pkgAliases,
		aliasValues: map[ast.Expr]bool{},
	}
	funcLikes := collectFuncLikes(f)
	declared := declaredLocals(f, funcLikes)
	// Iterate to a fixed point. ast.Inspect visits definitions in source
	// order and Go rejects a ":=" or "var" chain that refers forward, so
	// those resolve in one pass; but a "=" chain can run against source
	// order inside a loop ("for { _ = g(name); g = f; f = exec.Command }"),
	// where g only becomes an alias once f is known.
	for changed := true; changed; {
		changed = false
		ast.Inspect(f, func(n ast.Node) bool {
			var names []*ast.Ident
			var values []ast.Expr
			assign := false
			switch s := n.(type) {
			case *ast.AssignStmt:
				if len(s.Lhs) != len(s.Rhs) {
					return true
				}
				assign = s.Tok == token.ASSIGN
				for i, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						names = append(names, id)
						values = append(values, s.Rhs[i])
					}
				}
			case *ast.ValueSpec:
				if len(s.Names) != len(s.Values) {
					return true
				}
				names, values = s.Names, s.Values
			default:
				return true
			}
			for i, id := range names {
				val := ast.Unparen(values[i])
				if r.aliasValues[val] {
					continue
				}
				fl := enclosingFunc(funcLikes, id.Pos())
				if fl == nil {
					// Package level: collectExecAliases already
					// recorded it; just mark the value as consumed.
					if _, ok := pkgAliases[id.Name]; ok {
						if _, isRef := r.funcRef(val, val.Pos()); isRef {
							r.aliasValues[val] = true
						}
					}
					continue
				}
				// A plain "=" is an alias only when its target is
				// declared (by var or :=) in this same function body.
				// A package var, a variable captured from an enclosing
				// function, or a named result can be read from code
				// this function's scope does not cover, so the value
				// is left unconsumed and execValueEscapes reports it.
				if assign && id.Name != "_" && !declared[fl.pos][id.Name] {
					continue
				}
				k, ok := r.funcRef(val, val.Pos())
				if !ok {
					continue
				}
				r.aliasValues[val] = true
				changed = true
				if id.Name != "_" {
					r.local = append(r.local, localAlias{name: id.Name, kind: k, pos: fl.pos, end: fl.end})
				}
			}
			return true
		})
	}
	return r
}

// declaredLocals returns, for each function body in f (keyed by the
// body's start position), the names declared directly in it by a var
// declaration or a ":=" assignment. A declaration inside a nested closure
// belongs to the closure's body, not the enclosing function's.
func declaredLocals(f *ast.File, funcLikes []funcLike) map[token.Pos]map[string]bool {
	declared := map[token.Pos]map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		var ids []*ast.Ident
		switch s := n.(type) {
		case *ast.AssignStmt:
			if s.Tok != token.DEFINE {
				return true
			}
			for _, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					ids = append(ids, id)
				}
			}
		case *ast.ValueSpec:
			ids = s.Names
		default:
			return true
		}
		for _, id := range ids {
			fl := enclosingFunc(funcLikes, id.Pos())
			if fl == nil {
				continue
			}
			if declared[fl.pos] == nil {
				declared[fl.pos] = map[string]bool{}
			}
			declared[fl.pos][id.Name] = true
		}
		return true
	})
	return declared
}

// funcRef reports whether expr, appearing at pos, names exec.Command or
// exec.CommandContext directly or through an alias, and if so which kind.
func (r *execResolver) funcRef(expr ast.Expr, pos token.Pos) (aliasKind, bool) {
	if k, ok := execFuncKind(expr, r.pkgNames, r.dot); ok {
		return k, true
	}
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok {
		return aliasKind{}, false
	}
	var best *localAlias
	for i := range r.local {
		la := &r.local[i]
		if la.name == id.Name && la.pos <= pos && pos <= la.end {
			if best == nil || la.end-la.pos < best.end-best.pos {
				best = la
			}
		}
	}
	if best != nil {
		return best.kind, true
	}
	k, ok := r.pkgAliases[id.Name]
	return k, ok
}

// classifyExecCall reports whether call is an exec.Command/
// exec.CommandContext invocation (direct, through a renamed or dot import,
// or through a package-level or local alias), and if so, which argument
// index carries the command name.
func classifyExecCall(call *ast.CallExpr, r *execResolver) (argIndex int, ok bool) {
	k, ok := r.funcRef(call.Fun, call.Pos())
	return k.argIndex, ok
}

// execValueEscapes reports every use of an exec constructor as a value
// that the guard cannot follow: anything other than calling it or binding
// it to a plain variable (a recognized alias). Passing exec.Command as an
// argument, returning it, storing it in a struct field, map or slice, or
// binding it through a multi-value assignment would let a later call
// through that value bypass the call-site check entirely.
func execValueEscapes(fset *token.FileSet, relPath string, f *ast.File, r *execResolver) []string {
	callees := map[ast.Expr]bool{}
	// Identifiers that are declarations, selectors' field names, or
	// assignment targets: never a read of an exec constructor.
	notReads := map[*ast.Ident]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.CallExpr:
			callees[ast.Unparen(e.Fun)] = true
		case *ast.SelectorExpr:
			notReads[e.Sel] = true
		case *ast.AssignStmt:
			for _, lhs := range e.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					notReads[id] = true
				}
			}
		case *ast.ValueSpec:
			for _, id := range e.Names {
				notReads[id] = true
			}
		case *ast.ImportSpec:
			if e.Name != nil {
				notReads[e.Name] = true
			}
		case *ast.FuncDecl:
			notReads[e.Name] = true
		case *ast.Field:
			for _, id := range e.Names {
				notReads[id] = true
			}
		case *ast.TypeSpec:
			notReads[e.Name] = true
		}
		return true
	})

	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.SelectorExpr, *ast.Ident:
			expr := e.(ast.Expr)
			if id, ok := expr.(*ast.Ident); ok && notReads[id] {
				return true
			}
			if callees[expr] || r.aliasValues[expr] {
				return false
			}
			if _, ok := r.funcRef(expr, expr.Pos()); ok {
				out = append(out, fmt.Sprintf(
					"%s (line %d): exec constructor %s used as a value the guard cannot follow; call it directly or bind it to a plain variable",
					relPath, fset.Position(expr.Pos()).Line, exprString(fset, expr)))
				return false
			}
		}
		return true
	})
	return out
}

// exprString prints expr for a violation message.
func exprString(fset *token.FileSet, expr ast.Expr) string {
	var b bytes.Buffer
	if err := printer.Fprint(&b, fset, expr); err != nil {
		return fmt.Sprintf("<unprintable: %v>", err)
	}
	return b.String()
}

// funcLike is either a *ast.FuncDecl or a *ast.FuncLit, treated uniformly
// as "a function body with a position range".
type funcLike struct {
	body     *ast.BlockStmt
	pos, end token.Pos
}

// collectFuncLikes returns every function declaration and function literal
// in f, so isProvenSafe can find the SMALLEST one enclosing a given call —
// necessary because this codebase routinely builds an exec.Cmd inside a
// closure (e.g. configureSharedWorkspaceGit's runGitConfig) whose own local
// variables are what a backward scan must see.
func collectFuncLikes(f *ast.File) []funcLike {
	var out []funcLike
	ast.Inspect(f, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			if fn.Body != nil {
				out = append(out, funcLike{body: fn.Body, pos: fn.Body.Pos(), end: fn.Body.End()})
			}
		case *ast.FuncLit:
			out = append(out, funcLike{body: fn.Body, pos: fn.Body.Pos(), end: fn.Body.End()})
		}
		return true
	})
	return out
}

// enclosingFunc finds the smallest funcLike containing pos.
func enclosingFunc(funcLikes []funcLike, pos token.Pos) *funcLike {
	var best *funcLike
	for i := range funcLikes {
		fl := funcLikes[i]
		if fl.pos <= pos && pos <= fl.end {
			if best == nil || (fl.end-fl.pos) < (best.end-best.pos) {
				b := fl
				best = &b
			}
		}
	}
	return best
}

// isProvenSafe reports whether arg (the command-name argument of an exec
// call at position callPos) is one of:
//   - a string literal containing "/" (not a bare name PATH would search for)
//   - an inline call to rootexec.Resolve(...)
//   - an identifier whose nearest preceding assignment, anywhere in the
//     smallest enclosing function/closure, is either an inline
//     rootexec.Resolve(...) call or a string literal containing "/"
//
// Anything else — including an identifier with no local assignment found
// (e.g. a function parameter), a bare string literal, or an identifier
// last assigned from a bare string literal — is NOT proven safe, and the
// call site must be on execSiteAllowlist instead.
func isProvenSafe(arg ast.Expr, funcLikes []funcLike, callPos token.Pos) bool {
	switch e := arg.(type) {
	case *ast.BasicLit:
		return literalIsPathLike(e)
	case *ast.CallExpr:
		return isRootexecResolveCall(e)
	case *ast.Ident:
		fl := enclosingFunc(funcLikes, callPos)
		if fl == nil {
			return false
		}
		rhs := lastAssignmentBefore(fl.body, e.Name, callPos)
		if rhs == nil {
			return false
		}
		switch r := rhs.(type) {
		case *ast.CallExpr:
			return isRootexecResolveCall(r)
		case *ast.BasicLit:
			return literalIsPathLike(r)
		default:
			return false
		}
	default:
		return false
	}
}

// literalIsPathLike reports whether a BasicLit STRING is an absolute path.
// A relative path containing a "/" (e.g. "bin/git" or "./git") is NOT
// path-like by this definition: os/exec still resolves it relative to the
// process's current working directory rather than searching PATH, and a
// workload that controls the cwd a root-context command runs in can plant
// a binary at that relative path exactly as it could plant one on PATH —
// only a leading "/" rules that out.
func literalIsPathLike(lit *ast.BasicLit) bool {
	if lit.Kind != token.STRING {
		return false
	}
	v := strings.Trim(lit.Value, "`\"")
	return filepath.IsAbs(v)
}

// isRootexecResolveCall reports whether call is exactly "rootexec.Resolve(...)".
func isRootexecResolveCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkgIdent, ok := sel.X.(*ast.Ident)
	return ok && pkgIdent.Name == "rootexec" && sel.Sel.Name == "Resolve"
}

// lastAssignmentBefore scans body for the textually-last assignment (":="
// or "=") to name at pos < before, and returns its right-hand side
// expression, or nil if none is found. It does not attempt real scoping —
// only "is there an assignment to this name earlier in this same
// function/closure body" — which is exactly the shape every call site in
// this codebase actually uses (resolve, then use a few lines later in the
// same function).
func lastAssignmentBefore(body *ast.BlockStmt, name string, before token.Pos) ast.Expr {
	var found ast.Expr
	var foundPos token.Pos
	ast.Inspect(body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if ok && assign.Pos() < before {
			for i, lhs := range assign.Lhs {
				id, idOk := lhs.(*ast.Ident)
				if !idOk || id.Name != name || i >= len(assign.Rhs) {
					continue
				}
				if assign.Pos() > foundPos {
					found = assign.Rhs[i]
					foundPos = assign.Pos()
				}
			}
		}
		// Always keep descending: a matching assignment can be nested
		// inside an if/for/switch/block at any depth within this function.
		return true
	})
	return found
}

// findRepoRoot walks up from this test file's own directory until it finds
// go.mod, so the guard works regardless of the working directory `go test`
// happens to run it from.
func findRepoRoot(t *testing.T) string {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	dir := filepath.Dir(thisFile)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not find repository root (go.mod) walking up from " + thisFile)
		}
		dir = parent
	}
}

// TestLiteralIsPathLike_BareAndRelativeNamesAreNotPathLike is a synthetic
// negative control proving this guard actually has teeth: a bare command
// name ("sh") and a relative one ("bin/sh", "./sh") are never treated as
// path-like, so a real exec.Command("sh") call site with no allowlist entry
// would be flagged as a violation by the sweep above, not silently waved
// through because its literal happens to contain a slash somewhere. Only a
// leading "/" is proven safe.
func TestLiteralIsPathLike_BareAndRelativeNamesAreNotPathLike(t *testing.T) {
	tests := []struct {
		name string
		lit  string
		want bool
	}{
		{"bare name", `"sh"`, false},
		{"relative with slash", `"bin/sh"`, false},
		{"dot-relative", `"./sh"`, false},
		{"absolute path", `"/bin/sh"`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lit := &ast.BasicLit{Kind: token.STRING, Value: tc.lit}
			if got := literalIsPathLike(lit); got != tc.want {
				t.Errorf("literalIsPathLike(%s) = %v, want %v", tc.lit, got, tc.want)
			}
		})
	}
}

// TestGuardPipeline_BareOrRelativeCommandIsFlagged is a synthetic negative
// test: it runs the exact classify-then-prove-safe pipeline
// TestNoRootContextExecUsesABareUnresolvedCommandName applies to every real
// guarded-directory call site against hand-built exec.Command(...) calls,
// without planting them in a real guarded file (which would trip the live
// guard for real). It covers both a bare name ("sh") and a relative name
// containing a slash ("bin/sh"): a check that merely looks for a slash
// would wrongly treat "bin/sh" as already resolved, even though os/exec
// still resolves a relative name against the process's current working
// directory rather than a fixed location, exactly the PATH-like
// redirection risk this guard exists to catch. filepath.IsAbs correctly
// keeps flagging it as unresolved.
func TestGuardPipeline_BareOrRelativeCommandIsFlagged(t *testing.T) {
	for _, name := range []string{"sh", "bin/sh", "./sh"} {
		t.Run(name, func(t *testing.T) {
			src := `package synthetic

import "os/exec"

func run() {
	exec.Command("` + name + `")
}
`
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, "synthetic.go", src, 0)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			aliases := map[string]aliasKind{}
			collectExecAliases(f, aliases)
			funcLikes := collectFuncLikes(f)
			resolver := newExecResolver(f, aliases)

			var found bool
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				argIndex, isExecCall := classifyExecCall(call, resolver)
				if !isExecCall {
					return true
				}
				found = true
				if len(call.Args) <= argIndex {
					t.Fatalf("exec.Command call has no command-name argument")
				}
				arg := call.Args[argIndex]
				if isProvenSafe(arg, funcLikes, call.Pos()) {
					t.Errorf("isProvenSafe(%v) = true, want false: %q must be flagged, not proven safe", arg, name)
				}
				return true
			})
			if !found {
				t.Fatal("test bug: synthetic source has no exec.Command call for the pipeline to classify")
			}
		})
	}
}

// runSyntheticGuard runs checkFileExecSites over src (as file "synthetic.go")
// against allowlist, returning the violations and stale allowlist entries
// exactly as TestNoRootContextExecUsesABareUnresolvedCommandName computes
// them for real guarded files.
func runSyntheticGuard(t *testing.T, src string, allowlist map[execSite]string) (violations, stale []string) {
	t.Helper()
	return runSyntheticPackageGuard(t, []string{src}, allowlist)
}

// runSyntheticPackageGuard is runSyntheticGuard over a multi-file package:
// srcs[0] is "synthetic.go", srcs[1] "synthetic2.go", and so on. Package
// aliases are collected over the files in that order, as the real guard
// does for a package directory.
func runSyntheticPackageGuard(t *testing.T, srcs []string, allowlist map[execSite]string) (violations, stale []string) {
	t.Helper()
	fset := token.NewFileSet()
	names := make([]string, len(srcs))
	files := make([]*ast.File, len(srcs))
	for i, src := range srcs {
		names[i] = "synthetic.go"
		if i > 0 {
			names[i] = fmt.Sprintf("synthetic%d.go", i+1)
		}
		f, err := parser.ParseFile(fset, names[i], src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v\n%s", names[i], err, src)
		}
		files[i] = f
	}
	aliases := collectPackageExecAliases(files)
	seen := map[execSite]bool{}
	for i, f := range files {
		v, seenList := checkFileExecSites(fset, names[i], f, aliases, allowlist)
		violations = append(violations, v...)
		for _, s := range seenList {
			seen[s] = true
		}
	}
	return violations, staleAllowlistEntries(allowlist, seen)
}

// syntheticInits has two init funcs, two blank vars and two blank methods
// on T, one of each holding an unprovable exec call;
// syntheticInitsAllowlist lists all three calls.
const syntheticInits = "package synthetic\n\nimport (\n\t\"os\"\n\t\"os/exec\"\n)\n\n" +
	"type T struct{}\n\n" +
	"func init() {\n\t_ = exec.Command(os.Args[1])\n}\n\nfunc init() {}\n\n" +
	"var _ = exec.Command(os.Args[2])\n\nvar _ = 0\n\n" +
	"func (T) _() {\n\t_ = exec.Command(os.Args[3])\n}\n\nfunc (*T) _() {}\n"

// syntheticBlankFuncs is syntheticInits with its two blank vars replaced
// by two blank funcs; func _ shares the blank vars' counter, so
// syntheticInitsAllowlist still lists every call.
var syntheticBlankFuncs = strings.Replace(syntheticInits,
	"var _ = exec.Command(os.Args[2])\n\nvar _ = 0\n",
	"func _() {\n\t_ = exec.Command(os.Args[2])\n}\n\nfunc _() {}\n", 1)

var syntheticInitsAllowlist = map[execSite]string{
	{File: "synthetic.go", Func: "init#1", Call: `exec.Command(os.Args[1])`}: "synthetic",
	{File: "synthetic.go", Func: "_#1", Call: `exec.Command(os.Args[2])`}:    "synthetic",
	{File: "synthetic.go", Func: "T._#1", Call: `exec.Command(os.Args[3])`}:  "synthetic",
}

// syntheticAllowlist is a one-entry allowlist for syntheticBase's single
// unprovable exec call (its command name is a parameter).
var syntheticAllowlist = map[execSite]string{
	{
		File: "synthetic.go",
		Func: "runner.run",
		Call: `exec.Command(name, "-x", arg)`,
	}: "synthetic",
}

const syntheticBase = `package synthetic

import "os/exec"

type runner struct{}

func (r *runner) run(name, arg string) {
	_ = exec.Command(name, "-x", arg)
}

func other(name, arg string) {}
`

// TestExecSiteAllowlist_KeyIgnoresLineShiftsAndFormatting proves the
// allowlist key is not line-based: inserting blank lines and comments
// above a listed call, and reflowing the call itself across lines with a
// trailing comma and an inline comment, still matches the same entry.
func TestExecSiteAllowlist_KeyIgnoresLineShiftsAndFormatting(t *testing.T) {
	variants := map[string]string{
		"unchanged": syntheticBase,
		"blank lines and comments above": strings.Replace(syntheticBase,
			"type runner struct{}",
			"\n\n\n// An unrelated doc comment.\n// Spanning lines.\n\ntype runner struct{}\n\n\n", 1),
		"call reflowed by hand": strings.Replace(syntheticBase,
			`_ = exec.Command(name, "-x", arg)`,
			"_ = exec.Command(\n\t\tname, // the command\n\t\t\"-x\",\n\t\targ,\n\t)", 1),
	}
	initVariants := map[string]string{
		"repeated init/_ decls unchanged": syntheticInits,
		"repeated blank funcs unchanged":  syntheticBlankFuncs,
		"repeated init/_ decls shifted and reflowed": strings.Replace(strings.Replace(strings.Replace(syntheticInits,
			"func init() {}", "// A doc comment.\n\n\nfunc init() {\n}", 1),
			"_ = exec.Command(os.Args[1])", "_ = exec.Command(\n\t\tos.Args[1], // why\n\t)", 1),
			"func (*T) _() {}", "// Another doc comment.\n\nfunc (*T) _() {\n}", 1),
	}
	for name, src := range initVariants {
		t.Run(name, func(t *testing.T) {
			violations, stale := runSyntheticGuard(t, src, syntheticInitsAllowlist)
			if len(violations) != 0 || len(stale) != 0 {
				t.Errorf("want listed sites to still match; violations=%v stale=%v", violations, stale)
			}
		})
	}
	for name, src := range variants {
		t.Run(name, func(t *testing.T) {
			violations, stale := runSyntheticGuard(t, src, syntheticAllowlist)
			if len(violations) != 0 || len(stale) != 0 {
				t.Errorf("want listed site to still match; violations=%v stale=%v", violations, stale)
			}
		})
	}
}

// TestExecSiteAllowlist_EnclosingFuncAttribution pins which top-level
// declaration a call is keyed under: a call inside a func literal belongs to
// the function (or method) containing the literal, and a call in a
// package-level var initializer belongs to the var — the first declared name
// for a multi-name spec, for every value in it.
func TestExecSiteAllowlist_EnclosingFuncAttribution(t *testing.T) {
	const header = "package synthetic\n\nimport (\n\t\"os\"\n\t\"os/exec\"\n)\n\ntype runner struct{}\n\n"
	tests := []struct {
		name  string
		decls string
		sites []execSite // Call and Func; File is filled in
	}{
		{
			name:  "closure in a function",
			decls: "func outer(name string) {\n\tf := func() {\n\t\t_ = exec.Command(name)\n\t}\n\tf()\n}\n",
			sites: []execSite{{Func: "outer", Call: `exec.Command(name)`}},
		},
		{
			name:  "nested closures in a method",
			decls: "func (r *runner) run(name string) {\n\tgo func() {\n\t\tdefer func() {\n\t\t\t_ = exec.Command(name)\n\t\t}()\n\t}()\n}\n",
			sites: []execSite{{Func: "runner.run", Call: `exec.Command(name)`}},
		},
		{
			name:  "package-level var initializer",
			decls: "var cmd = exec.Command(os.Getenv(\"X\"))\n",
			sites: []execSite{{Func: "cmd", Call: `exec.Command(os.Getenv("X"))`}},
		},
		{
			name:  "closure in a package-level var initializer",
			decls: "var start = func(name string) *exec.Cmd {\n\treturn exec.Command(name)\n}\n",
			sites: []execSite{{Func: "start", Call: `exec.Command(name)`}},
		},
		{
			name:  "multi-name var spec uses the first name for every value",
			decls: "var (\n\tunrelated = 1\n\ta, b = exec.Command(os.Args[1]), exec.Command(os.Args[2])\n)\n",
			sites: []execSite{
				{Func: "a", Call: `exec.Command(os.Args[1])`},
				{Func: "a", Call: `exec.Command(os.Args[2])`},
			},
		},
		{
			name:  "repeated init funcs are keyed by ordinal",
			decls: "func init() {}\n\nfunc helper() {}\n\nfunc init() {\n\t_ = exec.Command(os.Args[1])\n}\n",
			sites: []execSite{{Func: "init#2", Call: `exec.Command(os.Args[1])`}},
		},
		{
			name:  "repeated blank vars are keyed by ordinal",
			decls: "var _ = 1\n\nvar (\n\tother = 2\n\t_     = exec.Command(os.Args[1])\n)\n",
			sites: []execSite{{Func: "_#2", Call: `exec.Command(os.Args[1])`}},
		},
		{
			name:  "blank funcs and blank vars/consts share one ordinal",
			decls: "const _ = 1\n\nfunc _() {}\n\nvar _, _ = 2, 3\n\nfunc _() {\n\t_ = exec.Command(os.Args[1])\n}\n",
			sites: []execSite{{Func: "_#4", Call: `exec.Command(os.Args[1])`}},
		},
		{
			name: "blank methods are keyed by ordinal per receiver type",
			decls: "type other struct{}\n\nfunc (runner) _() {}\n\nfunc (other) _() {}\n\nfunc _() {}\n\n" +
				"func (r *runner) _() {\n\t_ = exec.Command(os.Args[1])\n}\n\nfunc (other) _() {\n\t_ = exec.Command(os.Args[2])\n}\n",
			sites: []execSite{
				{Func: "runner._#2", Call: `exec.Command(os.Args[1])`},
				{Func: "other._#2", Call: `exec.Command(os.Args[2])`},
			},
		},
		{
			name:  "a method named init is not numbered",
			decls: "func init() {}\n\nfunc (runner) init() {\n\t_ = exec.Command(os.Args[1])\n}\n",
			sites: []execSite{{Func: "runner.init", Call: `exec.Command(os.Args[1])`}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			allowlist := map[execSite]string{}
			for _, s := range tc.sites {
				s.File = "synthetic.go"
				allowlist[s] = "synthetic"
			}
			violations, stale := runSyntheticGuard(t, header+tc.decls, allowlist)
			if len(violations) != 0 || len(stale) != 0 {
				t.Errorf("want every call keyed as %v; violations=%v stale=%v", tc.sites, violations, stale)
			}
		})
	}
}

// TestExecSiteAllowlist_UnlistedSitesStillFail proves the re-keyed
// allowlist keeps the guard's strength: a new exec call, a listed call
// whose text changed, a listed call moved into another function, and a
// copy-pasted duplicate of a listed call all fail.
func TestExecSiteAllowlist_UnlistedSitesStillFail(t *testing.T) {
	tests := []struct {
		name      string
		src       string
		allowlist map[execSite]string // nil means syntheticAllowlist
		wantStale bool                // the original entry no longer matches anything
	}{
		{
			name: "new exec call added",
			src: strings.Replace(syntheticBase,
				"func other(name, arg string) {}",
				"func other(name, arg string) {\n\t_ = exec.Command(name)\n}", 1),
		},
		{
			name: "listed call's text changed",
			src: strings.Replace(syntheticBase,
				`exec.Command(name, "-x", arg)`, `exec.Command(name, "-y", arg)`, 1),
			wantStale: true,
		},
		{
			name: "listed call moved to a different function",
			src: strings.Replace(strings.Replace(syntheticBase,
				"\t_ = exec.Command(name, \"-x\", arg)\n", "", 1),
				"func other(name, arg string) {}",
				"func other(name, arg string) {\n\t_ = exec.Command(name, \"-x\", arg)\n}", 1),
			wantStale: true,
		},
		{
			name: "listed call moved between two init funcs",
			src: strings.Replace(syntheticInits,
				"func init() {\n\t_ = exec.Command(os.Args[1])\n}\n\nfunc init() {}\n",
				"func init() {}\n\nfunc init() {\n\t_ = exec.Command(os.Args[1])\n}\n", 1),
			allowlist: syntheticInitsAllowlist,
			wantStale: true,
		},
		{
			name: "listed call moved between two blank vars",
			src: strings.Replace(syntheticInits,
				"var _ = exec.Command(os.Args[2])\n\nvar _ = 0\n",
				"var _ = 0\n\nvar _ = exec.Command(os.Args[2])\n", 1),
			allowlist: syntheticInitsAllowlist,
			wantStale: true,
		},
		{
			name: "listed call moved between two blank methods",
			src: strings.Replace(syntheticInits,
				"func (T) _() {\n\t_ = exec.Command(os.Args[3])\n}\n\nfunc (*T) _() {}\n",
				"func (T) _() {}\n\nfunc (*T) _() {\n\t_ = exec.Command(os.Args[3])\n}\n", 1),
			allowlist: syntheticInitsAllowlist,
			wantStale: true,
		},
		{
			name: "listed call moved between two blank funcs",
			src: strings.Replace(syntheticBlankFuncs,
				"func _() {\n\t_ = exec.Command(os.Args[2])\n}\n\nfunc _() {}\n",
				"func _() {}\n\nfunc _() {\n\t_ = exec.Command(os.Args[2])\n}\n", 1),
			allowlist: syntheticInitsAllowlist,
			wantStale: true,
		},
		{
			name: "identical duplicate of listed call in the same function",
			src: strings.Replace(syntheticBase,
				"\t_ = exec.Command(name, \"-x\", arg)\n",
				"\t_ = exec.Command(name, \"-x\", arg)\n\t_ = exec.Command(name, \"-x\", arg)\n", 1),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			allowlist := tc.allowlist
			if allowlist == nil {
				allowlist = syntheticAllowlist
			}
			violations, stale := runSyntheticGuard(t, tc.src, allowlist)
			if len(violations) != 1 {
				t.Errorf("want exactly 1 violation, got %d: %v", len(violations), violations)
			}
			if gotStale := len(stale) > 0; gotStale != tc.wantStale {
				t.Errorf("stale = %v, want stale=%v", stale, tc.wantStale)
			}
		})
	}
}

// TestGuard_ExecCallFormsAreResolved proves the guard sees exec calls
// written through a renamed import, a dot import, or a local or
// package-level alias of an exec constructor (ptone/scion#3469), rejects
// renamed and dot imports outright, and rejects uses of an exec
// constructor as a value it cannot follow.
func TestGuard_ExecCallFormsAreResolved(t *testing.T) {
	const (
		callViolation = "not provably routed through rootexec.Resolve"
		renamedImport = "os/exec imported under the name"
		dotImport     = "dot import of os/exec"
		escape        = "used as a value the guard cannot follow"
	)
	const execFuncType = "func(string, ...string) *exec.Cmd"
	tests := []struct {
		name string
		src  string
		// files, when set instead of src, is a multi-file package
		// (see runSyntheticPackageGuard).
		files []string
		// want lists, in sorted violation order, a substring each
		// violation must contain; the violation count must match.
		want []string
	}{
		{
			name: "renamed import",
			src: "package synthetic\n\nimport x \"os/exec\"\n\n" +
				"func run(name string) {\n\t_ = x.Command(name)\n}\n",
			want: []string{renamedImport, "synthetic.go: run: x.Command(name)"},
		},
		{
			name: "renamed import, CommandContext",
			src: "package synthetic\n\nimport (\n\t\"context\"\n\tx \"os/exec\"\n)\n\n" +
				"func run(ctx context.Context, name string) {\n\t_ = x.CommandContext(ctx, name)\n}\n",
			want: []string{renamedImport, "x.CommandContext(ctx, name)"},
		},
		{
			name: "dot import",
			src: "package synthetic\n\nimport . \"os/exec\"\n\n" +
				"func run(name string) {\n\t_ = Command(name)\n}\n",
			want: []string{dotImport, "synthetic.go: run: Command(name)"},
		},
		{
			name: "dot import, CommandContext",
			src: "package synthetic\n\nimport (\n\t\"context\"\n\t. \"os/exec\"\n)\n\n" +
				"func run(ctx context.Context, name string) {\n\t_ = CommandContext(ctx, name)\n}\n",
			want: []string{dotImport, "CommandContext(ctx, name)"},
		},
		{
			name: "local alias via :=",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func run(name string) {\n\tcmd := exec.Command\n\t_ = cmd(name)\n}\n",
			want: []string{"synthetic.go: run: cmd(name)"},
		},
		{
			name: "local alias via var, CommandContext",
			src: "package synthetic\n\nimport (\n\t\"context\"\n\t\"os/exec\"\n)\n\n" +
				"func run(ctx context.Context, name string) {\n\tvar f = exec.CommandContext\n\t_ = f(ctx, name)\n}\n",
			want: []string{"f(ctx, name)"},
		},
		{
			name: "local alias via =, inside a closure",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func run(name string) {\n\tfunc() {\n\t\tvar f func(string, ...string) *exec.Cmd\n\t\tf = exec.Command\n\t\t_ = f(name)\n\t}()\n}\n",
			want: []string{"synthetic.go: run: f(name)"},
		},
		{
			name: "alias of a local alias",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func run(name string) {\n\tf := exec.Command\n\tg := f\n\t_ = g(name)\n}\n",
			want: []string{"g(name)"},
		},
		{
			name: "package-level alias through a renamed import",
			src: "package synthetic\n\nimport x \"os/exec\"\n\nvar c = x.Command\n\n" +
				"func run(name string) {\n\t_ = c(name)\n}\n",
			want: []string{renamedImport, "synthetic.go: run: c(name)"},
		},
		{
			name: "parenthesized callee",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func run(name string) {\n\t_ = (exec.Command)(name)\n}\n",
			want: []string{"(exec.Command)(name)"},
		},
		{
			name: "exec constructor passed as an argument",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func use(f func(string, ...string) *exec.Cmd) {}\n\n" +
				"func run() {\n\tuse(exec.Command)\n}\n",
			want: []string{escape},
		},
		{
			name: "local alias returned",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func get() func(string, ...string) *exec.Cmd {\n\tf := exec.Command\n\treturn f\n}\n",
			want: []string{escape},
		},
		{
			name: "exec constructor stored in a struct field",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"type s struct{ f func(string, ...string) *exec.Cmd }\n\n" +
				"func run(v *s) {\n\tv.f = exec.Command\n}\n",
			want: []string{escape},
		},
		{
			name: "exec constructor in a composite literal",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"var table = map[string]func(string, ...string) *exec.Cmd{\"run\": exec.Command}\n",
			want: []string{escape},
		},
		// A plain "=" binds an alias only when its target is declared in
		// the assigning function itself; otherwise the value escapes.
		{
			name: "package var assigned in init",
			src: "package synthetic\n\nimport \"os/exec\"\n\nvar f " + execFuncType + "\n\n" +
				"func init() {\n\tf = exec.Command\n}\n\n" +
				"func run(name string) {\n\t_ = f(name)\n}\n",
			want: []string{escape},
		},
		{
			name: "package var assigned in another function",
			src: "package synthetic\n\nimport \"os/exec\"\n\nvar f " + execFuncType + "\n\n" +
				"func setup() {\n\tf = exec.Command\n}\n\n" +
				"func run(name string) {\n\t_ = f(name)\n}\n",
			want: []string{escape},
		},
		{
			name: "package var assigned in a function in another file",
			files: []string{
				"package synthetic\n\nimport \"os/exec\"\n\nvar f " + execFuncType + "\n\n" +
					"func run(name string) {\n\t_ = f(name)\n}\n",
				"package synthetic\n\nimport \"os/exec\"\n\n" +
					"func setup() {\n\tf = exec.Command\n}\n",
			},
			want: []string{"synthetic2.go (line 6): exec constructor exec.Command used as a value"},
		},
		{
			name: "captured variable assigned in a closure",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func run(name string) {\n\tvar f " + execFuncType + "\n" +
				"\tfunc() {\n\t\tf = exec.Command\n\t}()\n\t_ = f(name)\n}\n",
			want: []string{escape},
		},
		{
			name: "named result and bare return",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func get() (f " + execFuncType + ") {\n\tf = exec.Command\n\treturn\n}\n\n" +
				"func run(name string) {\n\t_ = get()(name)\n}\n",
			want: []string{escape},
		},
		{
			name: "local declared by :=, then reassigned with =",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func newCmd(string, ...string) *exec.Cmd { return nil }\n\n" +
				"func run(name string) {\n\tf := newCmd\n\tf = exec.Command\n\t_ = f(name)\n}\n",
			want: []string{"synthetic.go: run: f(name)"},
		},
		{
			name: "= chain against source order in a loop",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func run(name string) {\n\tvar f, g " + execFuncType + "\n" +
				"\tfor {\n\t\t_ = g(name)\n\t\tg = f\n\t\tf = exec.Command\n\t}\n}\n",
			want: []string{"synthetic.go: run: g(name)"},
		},
		{
			name: "package-level alias of an alias",
			src: "package synthetic\n\nimport \"os/exec\"\n\nvar a = exec.Command\n\nvar b = a\n\n" +
				"func run(name string) {\n\t_ = b(name)\n}\n",
			want: []string{"synthetic.go: run: b(name)"},
		},
		{
			name: "package-level alias of an alias declared later in the file",
			src: "package synthetic\n\nimport \"os/exec\"\n\nvar b = a\n\nvar a = exec.Command\n\n" +
				"func run(name string) {\n\t_ = b(name)\n}\n",
			want: []string{"synthetic.go: run: b(name)"},
		},
		{
			// synthetic.go is collected first, so a single pass over
			// the files would miss b.
			name: "package-level alias of an alias in another file",
			files: []string{
				"package synthetic\n\nvar b = a\n\nfunc run(name string) {\n\t_ = b(name)\n}\n",
				"package synthetic\n\nimport \"os/exec\"\n\nvar a = exec.Command\n",
			},
			want: []string{"synthetic.go: run: b(name)"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			files := tc.files
			if files == nil {
				files = []string{tc.src}
			}
			violations, _ := runSyntheticPackageGuard(t, files, nil)
			sort.Strings(violations)
			if len(violations) != len(tc.want) {
				t.Fatalf("got %d violation(s), want %d:\n%s", len(violations), len(tc.want), strings.Join(violations, "\n"))
			}
			// Each wanted substring must be matched by a distinct violation.
			used := make([]bool, len(violations))
			for _, w := range tc.want {
				matched := false
				for i, v := range violations {
					if !used[i] && strings.Contains(v, w) {
						used[i], matched = true, true
						break
					}
				}
				if !matched {
					t.Errorf("no violation contains %q:\n%s", w, strings.Join(violations, "\n"))
				}
			}
		})
	}
}

// TestGuard_ExecCallFormsNegative proves the stricter resolution does not
// flag sites the guard already accepts: plain, explicitly named and blank
// imports, allowlisted calls (direct or through an alias), and alias calls
// whose command argument is proven safe at the alias's own argument index.
func TestGuard_ExecCallFormsNegative(t *testing.T) {
	tests := []struct {
		name      string
		src       string
		allowlist map[execSite]string
	}{
		{
			name:      "plain import, allowlisted call",
			src:       syntheticBase,
			allowlist: syntheticAllowlist,
		},
		{
			name: "import explicitly named exec",
			src: strings.Replace(syntheticBase,
				"import \"os/exec\"", "import exec \"os/exec\"", 1),
			allowlist: syntheticAllowlist,
		},
		{
			name: "blank import",
			src:  "package synthetic\n\nimport _ \"os/exec\"\n",
		},
		{
			name: "allowlisted call through a local alias",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func run(name string) {\n\tcmd := exec.Command\n\t_ = cmd(name)\n}\n",
			allowlist: map[execSite]string{
				{File: "synthetic.go", Func: "run", Call: "cmd(name)"}: "synthetic",
			},
		},
		{
			name: "local alias with resolved and absolute commands",
			src: "package synthetic\n\nimport (\n\t\"context\"\n\t\"os/exec\"\n\n\t\"rootexec\"\n)\n\n" +
				"func run(ctx context.Context) {\n\tf := exec.CommandContext\n" +
				"\tp, _ := rootexec.Resolve(\"git\")\n\t_ = f(ctx, p)\n\t_ = f(ctx, \"/bin/sh\")\n}\n",
		},
		{
			name: "package-level alias, called with an absolute path",
			src: "package synthetic\n\nimport \"os/exec\"\n\nvar execCommand = exec.Command\n\n" +
				"func run() {\n\t_ = execCommand(\"/bin/true\")\n}\n",
		},
		{
			// A local alias is scoped to its own function: the same
			// name in another function is not an exec constructor.
			name: "same-named variable in another function",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func a() {\n\tcmd := exec.Command\n\t_ = cmd(\"/bin/true\")\n}\n\n" +
				"func b(name string) {\n\tcmd := func(string) {}\n\tcmd(name)\n}\n",
		},
		{
			// The closure's own f (Command, argument 0) wins over the
			// outer f (CommandContext, argument 1), whichever comes
			// first in source order.
			name: "smallest enclosing alias wins, outer declared first",
			src: "package synthetic\n\nimport (\n\t\"context\"\n\t\"os/exec\"\n)\n\n" +
				"func run(ctx context.Context, name string) {\n\tf := exec.CommandContext\n" +
				"\t_ = f(ctx, \"/bin/sh\")\n\tfunc() {\n\t\tf := exec.Command\n" +
				"\t\t_ = f(\"/bin/true\", name)\n\t}()\n}\n",
		},
		{
			name: "smallest enclosing alias wins, closure declared first",
			src: "package synthetic\n\nimport (\n\t\"context\"\n\t\"os/exec\"\n)\n\n" +
				"func run(ctx context.Context, name string) {\n\tfunc() {\n\t\tf := exec.Command\n" +
				"\t\t_ = f(\"/bin/true\", name)\n\t}()\n\tf := exec.CommandContext\n" +
				"\t_ = f(ctx, \"/bin/sh\")\n}\n",
		},
		{
			name: "unrelated local function value named like an alias",
			src: "package synthetic\n\nimport \"os/exec\"\n\n" +
				"func run(name string) {\n\tcmd := func(string) {}\n\tcmd(name)\n\t_ = exec.Command(\"/bin/true\")\n}\n",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			violations, stale := runSyntheticGuard(t, tc.src, tc.allowlist)
			if len(violations) != 0 {
				t.Errorf("want no violations, got:\n%s", strings.Join(violations, "\n"))
			}
			if len(stale) != 0 {
				t.Errorf("want no stale entries, got %v", stale)
			}
		})
	}
}

// TestNormalizeCallText pins the normalized form allowlist entries are
// written in, including the cases where layout must not matter and where
// tokens must not fuse.
func TestNormalizeCallText(t *testing.T) {
	tests := []struct{ expr, want string }{
		{`exec.Command("git", "init", p)`, `exec.Command("git", "init", p)`},
		{"exec.Command(\n\t\"git\",\n\t\"init\", // c\n\tp,\n)", `exec.Command("git", "init", p)`},
		{`exec.Command("git", "-b", b, "origin/" + b)`, `exec.Command("git", "-b", b, "origin/"+b)`},
		{`exec.Command(args[0], args[1:]...)`, `exec.Command(args[0], args[1:]...)`},
		{`run(func(x int) {})`, `run(func(x int){})`},

		// Adjacent operators that would fuse keep a space, so distinct
		// token sequences never collide.
		{`f(a & &b)`, `f(a& &b)`},
		{`f(a && b)`, `f(a&&b)`},
		{`f(a - -b)`, `f(a- -b)`},
		{`f(a / *p)`, `f(a/ *p)`},
		{`f(x.y, 1.5, a...)`, `f(x.y, 1.5, a...)`},

		// Statement boundaries inside a func-literal argument are kept,
		// whether written as line breaks or as ";", and layout does not
		// matter.
		{"run(func() {\n\tx()\n\ty()\n})", `run(func(){x(); y()})`},
		{`run(func() { x(); y() })`, `run(func(){x(); y()})`},
		{"run(func() {\n\tx()\n\t(y)\n})", `run(func(){x(); (y)})`},
		{`run(func() { x()(y) })`, `run(func(){x()(y)})`},
		{"run(func() {\n\tif ok {\n\t\tx()\n\t}\n})", `run(func(){if ok{x()}})`},
		{`run(func() { for i := 0; i < n; i++ { x(i) } })`, `run(func(){for i:=0; i<n; i++{x(i)}})`},
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			fset := token.NewFileSet()
			expr, err := parser.ParseExprFrom(fset, "", tc.expr, 0)
			if err != nil {
				t.Fatalf("parse %q: %v", tc.expr, err)
			}
			call, ok := expr.(*ast.CallExpr)
			if !ok {
				t.Fatalf("%q is not a call", tc.expr)
			}
			if got := normalizeCallText(fset, call); got != tc.want {
				t.Errorf("normalizeCallText(%q) = %q, want %q", tc.expr, got, tc.want)
			}
		})
	}
}

// runSyntheticEnvGuard runs checkFileExecEnvSites over src (as "synthetic.go")
// against allowlist, returning violations and stale allowlist entries exactly
// as TestNoRootContextExecInheritsUnscrubbedEnv computes them for real files.
func runSyntheticEnvGuard(t *testing.T, src string, allowlist map[execSite]string) (violations, stale []string) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "synthetic.go", src, 0)
	if err != nil {
		t.Fatalf("parse synthetic.go: %v\n%s", err, src)
	}
	aliases := collectPackageExecAliases([]*ast.File{f})
	v, seenList := checkFileExecEnvSites(fset, "synthetic.go", f, aliases, allowlist)
	seen := map[execSite]bool{}
	for _, s := range seenList {
		seen[s] = true
	}
	return v, staleAllowlistEntries(allowlist, seen)
}

// TestGuardEnvScrubbing proves TestNoRootContextExecInheritsUnscrubbedEnv
// flags exec sites that omit or overwrite a scrubbed rootexec.Env(...),
// accepts sites that set cmd.Env = rootexec.Env(...) or carry a matching
// allowlist exemption, and reports stale exemptions.
func TestGuardEnvScrubbing(t *testing.T) {
	tests := []struct {
		name           string
		src            string
		allowlist      map[execSite]string
		wantViolations int
		wantStale      int
	}{
		{
			name: "missing cmd.Env fails",
			src: `package synthetic
import "os/exec"
func run() {
	cmd := exec.Command("/bin/true")
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "uncaptured exec call passed directly to helper fails",
			src: `package synthetic
import "os/exec"
func helper(*exec.Cmd) {}
func run() {
	helper(exec.Command("/bin/true"))
}
`,
			wantViolations: 1,
		},
		{
			name: "cmd.Env set to os.Environ fails",
			src: `package synthetic
import (
	"os"
	"os/exec"
)
func run() {
	cmd := exec.Command("/bin/true")
	cmd.Env = os.Environ()
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "conditional cmd.Env = rootexec.Env fails",
			src: `package synthetic
import (
	"os/exec"
	"rootexec"
)
func run(cond bool) {
	cmd := exec.Command("/bin/true")
	if cond {
		cmd.Env = rootexec.Env()
	}
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "rootexec.Env later overwritten by os.Environ fails",
			src: `package synthetic
import (
	"os"
	"os/exec"
	"rootexec"
)
func run() {
	cmd := exec.Command("/bin/true")
	cmd.Env = rootexec.Env()
	cmd.Env = os.Environ()
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "rootexec.Env overwritten inside nested if fails",
			src: `package synthetic
import (
	"os"
	"os/exec"
	"rootexec"
)
func run(cond bool) {
	cmd := exec.Command("/bin/true")
	cmd.Env = rootexec.Env()
	if cond {
		cmd.Env = os.Environ()
	}
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "rootexec.Env(os.Environ()...) fails",
			src: `package synthetic
import (
	"os"
	"os/exec"
	"rootexec"
)
func run() {
	cmd := exec.Command("/bin/true")
	cmd.Env = rootexec.Env(os.Environ()...)
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "local env from rootexec.Env(os.Environ()...) fails",
			src: `package synthetic
import (
	"os"
	"os/exec"
	"rootexec"
)
func run() {
	env := rootexec.Env(os.Environ()...)
	cmd := exec.Command("/bin/true")
	cmd.Env = env
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "append(cmd.Env, os.Environ()...) after scrub fails",
			src: `package synthetic
import (
	"os"
	"os/exec"
	"rootexec"
)
func run() {
	cmd := exec.Command("/bin/true")
	cmd.Env = rootexec.Env()
	cmd.Env = append(cmd.Env, os.Environ()...)
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "append(cmd.Env, os.Environ()...) inside nested if fails",
			src: `package synthetic
import (
	"os"
	"os/exec"
	"rootexec"
)
func run(cond bool) {
	cmd := exec.Command("/bin/true")
	cmd.Env = rootexec.Env()
	if cond {
		cmd.Env = append(cmd.Env, os.Environ()...)
	}
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "cmd.Run called before cmd.Env = rootexec.Env fails",
			src: `package synthetic
import (
	"os/exec"
	"rootexec"
)
func run() {
	cmd := exec.Command("/bin/true")
	_ = cmd.Run()
	cmd.Env = rootexec.Env()
}
`,
			wantViolations: 1,
		},
		{
			name: "reused cmd variable where first call omits cmd.Env fails",
			src: `package synthetic
import (
	"os/exec"
	"rootexec"
)
func run() {
	cmd := exec.Command("/bin/true")
	_ = cmd.Start()
	cmd = exec.Command("/bin/false")
	cmd.Env = rootexec.Env()
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "package-level alias without cmd.Env fails",
			src: `package synthetic
import (
	"context"
	"os/exec"
)
var execCommandContext = exec.CommandContext
func run(ctx context.Context) {
	cmd := execCommandContext(ctx, "/bin/true")
	_ = cmd.Run()
}
`,
			wantViolations: 1,
		},
		{
			name: "direct cmd.Env = rootexec.Env() passes",
			src: `package synthetic
import (
	"os/exec"
	"rootexec"
)
func run() {
	cmd := exec.Command("/bin/true")
	cmd.Dir = "/"
	cmd.Env = rootexec.Env("HOME=/nonexistent")
	_ = cmd.Run()
}
`,
		},
		{
			name: "var decl and local env from rootexec.Env passes",
			src: `package synthetic
import (
	"os/exec"
	"rootexec"
)
func run() {
	env := rootexec.Env()
	var cmd = exec.Command("/bin/true")
	cmd.Env = env
	_ = cmd.Run()
}
`,
		},
		{
			name: "selector target s.cmd with rootexec.Env and append passes",
			src: `package synthetic
import (
	"os/exec"
	"rootexec"
)
type runner struct{ cmd *exec.Cmd }
func (r *runner) run(extra bool) {
	r.cmd = exec.Command("/bin/true")
	r.cmd.Env = rootexec.Env()
	if extra {
		r.cmd.Env = append(r.cmd.Env, "FOO=bar")
	}
	_ = r.cmd.Run()
}
`,
		},
		{
			name: "package-level alias with cmd.Env = rootexec.Env passes",
			src: `package synthetic
import (
	"context"
	"os/exec"
	"rootexec"
)
var execCommandContext = exec.CommandContext
func run(ctx context.Context) {
	cmd := execCommandContext(ctx, "/bin/true")
	cmd.Env = rootexec.Env()
	_ = cmd.Run()
}
`,
		},
		{
			name: "site with matching allowlist exemption passes",
			src: `package synthetic
import "os/exec"
func run() {
	cmd := exec.Command("/bin/true")
	_ = cmd.Run()
}
`,
			allowlist: map[execSite]string{
				{File: "synthetic.go", Func: "run", Call: `exec.Command("/bin/true")`}: "exempted for test",
			},
		},
		{
			name: "stale exemption fails when site is fixed to use rootexec.Env",
			src: `package synthetic
import (
	"os/exec"
	"rootexec"
)
func run() {
	cmd := exec.Command("/bin/true")
	cmd.Env = rootexec.Env()
	_ = cmd.Run()
}
`,
			allowlist: map[execSite]string{
				{File: "synthetic.go", Func: "run", Call: `exec.Command("/bin/true")`}: "stale exemption",
			},
			wantStale: 1,
		},
		{
			name: "stale exemption fails when listed call no longer exists",
			src: `package synthetic
func run() {}
`,
			allowlist: map[execSite]string{
				{File: "synthetic.go", Func: "run", Call: `exec.Command("/bin/gone")`}: "removed call",
			},
			wantStale: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			violations, stale := runSyntheticEnvGuard(t, tc.src, tc.allowlist)
			if len(violations) != tc.wantViolations {
				t.Errorf("got %d violation(s), want %d:\n%s", len(violations), tc.wantViolations, strings.Join(violations, "\n"))
			}
			if len(stale) != tc.wantStale {
				t.Errorf("got %d stale entry/entries, want %d:\n%s", len(stale), tc.wantStale, strings.Join(stale, "\n"))
			}
		})
	}
}
