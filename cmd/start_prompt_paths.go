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

package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
)

const (
	maxMissingPromptPathWarnings = 5
	maxPromptPathCandidates      = 100
	maxPromptPathTokenLen        = 1024
	maxPromptContextWords        = 24
)

// promptCheckScope describes which referenced file paths in a start prompt can
// be checked locally from the CLI host. A zero value means the agent workspace
// is remote or not locally resolvable, so no warnings are emitted.
type promptCheckScope struct {
	workspaceRoot string
	checkLocalAbs bool
}

// warnMissingPromptPaths checks prompt for unambiguously referenced file paths
// that do not exist within scope and writes non-blocking warnings to w.
func warnMissingPromptPaths(w io.Writer, prompt string, scope promptCheckScope) {
	if w == nil || strings.TrimSpace(prompt) == "" {
		return
	}
	missing := findMissingPromptPaths(prompt, scope)
	if len(missing) == 0 {
		return
	}
	limit := len(missing)
	if limit > maxMissingPromptPathWarnings {
		limit = maxMissingPromptPathWarnings
	}
	for _, p := range missing[:limit] {
		_, _ = fmt.Fprintf(w, "Warning: prompt references a file path that does not exist: %q\n", stripControlChars(p))
	}
	if len(missing) > maxMissingPromptPathWarnings {
		_, _ = fmt.Fprintf(w, "Warning: ... and %d more missing file path(s) referenced in prompt\n", len(missing)-maxMissingPromptPathWarnings)
	}
}

// resolvePromptCheckScope determines the local workspace root and absolute-path
// checkability for a scion start invocation. When the target workspace lives on
// a remote hub or broker that the CLI host cannot inspect, it returns a zero
// scope so no false-positive warnings are emitted.
func resolvePromptCheckScope(hubCtx *HubContext, explicitProjectPath, workspaceFlag, brokerFlag string) promptCheckScope {
	if hubCtx == nil {
		return promptCheckScope{}
	}
	// A target-hub profile targets another hub with no local project state.
	if hubCtx.profileLocalOnly() {
		return promptCheckScope{}
	}
	// An explicit --broker on a non-local hub may run on a remote host with a
	// different filesystem.
	if brokerFlag != "" && !isLocalhostEndpoint(hubCtx.Endpoint) {
		return promptCheckScope{}
	}

	// Inside a hub-connected agent container, /workspace and mounted
	// /scion-volumes/<dir> paths mirror what sibling agents in the same project
	// see — unless the caller explicitly targeted another project.
	if config.IsHubContext() {
		if explicitProjectPath != "" {
			return promptCheckScope{}
		}
		var wsRoot string
		if workspaceFlag != "" {
			if info, err := os.Stat(workspaceFlag); err == nil && info.IsDir() {
				wsRoot = workspaceFlag
			} else {
				return promptCheckScope{}
			}
		} else if info, err := os.Stat("/workspace"); err == nil && info.IsDir() {
			wsRoot = "/workspace"
		} else {
			return promptCheckScope{}
		}
		return promptCheckScope{
			workspaceRoot: wsRoot,
			checkLocalAbs: true,
		}
	}

	// On a workstation, hub-managed global projects have no local workspace
	// unless --workspace points at a local directory.
	if hubCtx.IsGlobal && workspaceFlag == "" {
		return promptCheckScope{}
	}

	var projRoot string
	if hubCtx.ProjectPath != "" {
		projRoot = bootstrapWorkspaceDir(hubCtx.ProjectPath, explicitProjectPath)
	}

	var wsRoot string
	if workspaceFlag != "" {
		candidate := workspaceFlag
		if !filepath.IsAbs(candidate) {
			if projRoot == "" {
				return promptCheckScope{}
			}
			candidate = filepath.Join(projRoot, candidate)
		}
		info, err := os.Stat(candidate)
		if err != nil || !info.IsDir() {
			return promptCheckScope{}
		}
		wsRoot = candidate
	} else {
		wsRoot = projRoot
	}

	if wsRoot == "" {
		return promptCheckScope{}
	}

	return promptCheckScope{
		workspaceRoot: wsRoot,
		checkLocalAbs: isLocalhostEndpoint(hubCtx.Endpoint),
	}
}

// findMissingPromptPaths returns the deduplicated list of candidate file paths
// in prompt that are checkable under scope and do not exist.
func findMissingPromptPaths(prompt string, scope promptCheckScope) []string {
	if scope.workspaceRoot == "" && !scope.checkLocalAbs {
		return nil
	}
	candidates := extractPromptPaths(prompt)
	if len(candidates) == 0 {
		return nil
	}

	var missing []string
	for _, raw := range candidates {
		target, ok := resolvePromptCandidatePath(raw, scope)
		if !ok {
			continue
		}
		if _, err := os.Stat(target); errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, raw)
		}
	}
	return missing
}

// resolvePromptCandidatePath maps a candidate path token from a prompt to a
// local filesystem path to stat. It returns ok=false when the path cannot be
// reliably checked from the CLI host.
func resolvePromptCandidatePath(raw string, scope promptCheckScope) (string, bool) {
	// Home-relative paths (~ and ~user/...) are never workspace-relative.
	if strings.HasPrefix(raw, "~") {
		return "", false
	}

	// Windows drive-letter absolute paths (e.g. C:\Users\alice\brief.md).
	if isWindowsDrivePath(raw) {
		if runtime.GOOS != "windows" || !scope.checkLocalAbs {
			return "", false
		}
		return filepath.Clean(raw), true
	}

	// Container workspace mount path (/workspace/<rel>).
	if strings.HasPrefix(raw, "/workspace/") {
		if scope.workspaceRoot == "" {
			return "", false
		}
		rel := strings.TrimPrefix(raw, "/workspace/")
		return resolveContainedWorkspacePath(scope.workspaceRoot, rel)
	}

	// Shared volume mount path (/scion-volumes/<name>/...). Only check when
	// that shared volume mount directory actually exists on this host.
	if strings.HasPrefix(raw, "/scion-volumes/") {
		rest := strings.ReplaceAll(strings.TrimPrefix(raw, "/scion-volumes/"), `\`, "/")
		volName, sub, hasSub := strings.Cut(rest, "/")
		if volName == "" || volName == "." || volName == ".." || !hasSub {
			return "", false
		}
		mountRoot := filepath.Join("/scion-volumes", volName)
		info, err := os.Stat(mountRoot)
		if err != nil || !info.IsDir() {
			return "", false
		}
		return resolveContainedWorkspacePath(mountRoot, sub)
	}

	// Other Unix absolute paths.
	if strings.HasPrefix(raw, "/") {
		if runtime.GOOS == "windows" || !scope.checkLocalAbs {
			return "", false
		}
		cleaned := path.Clean(raw)
		if isSystemAbsolutePath(cleaned) {
			return "", false
		}
		return filepath.FromSlash(cleaned), true
	}

	// Relative path: resolve against the workspace root.
	if scope.workspaceRoot == "" {
		return "", false
	}
	return resolveContainedWorkspacePath(scope.workspaceRoot, raw)
}

// resolveContainedWorkspacePath resolves a relative path (normalizing
// backslashes to forward slashes) under root and verifies it cannot escape
// root via ".." or symlinks. It rejects lexical escapes before calling
// pathcanon.Within so paths such as "../../../../net/host/..." never trigger
// filesystem lookups outside root.
func resolveContainedWorkspacePath(root, rel string) (string, bool) {
	slashRel := strings.ReplaceAll(rel, `\`, "/")
	cleaned := path.Clean(slashRel)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	target := filepath.Join(root, filepath.FromSlash(cleaned))
	ok, err := pathcanon.Within(root, target)
	if err != nil || !ok {
		return "", false
	}
	return target, true
}

// extractPromptPaths conservatively extracts tokens from prompt that look
// unambiguously like file paths. It ignores fenced code blocks, URLs, flags,
// globs, templates, domain-prefixed import paths, quoted examples, and paths
// preceded by creation/output cues.
func extractPromptPaths(prompt string) []string {
	cleaned := stripFencedCodeBlocks(prompt)
	fields := strings.Fields(cleaned)
	if len(fields) == 0 {
		return nil
	}

	var results []string
	seen := make(map[string]struct{})
	var prevWords []string

	for _, rawField := range fields {
		if len(rawField) <= maxPromptPathTokenLen {
			tok, wasQuoted := cleanPromptToken(rawField)
			if tok != "" && isCandidatePromptPath(tok, wasQuoted, prevWords) {
				if _, ok := seen[tok]; !ok {
					seen[tok] = struct{}{}
					results = append(results, tok)
					if len(results) >= maxPromptPathCandidates {
						break
					}
				}
			}
		}

		// Record normalized word for downstream context cues, resetting at
		// sentence boundaries so creation cues do not bleed into the next
		// sentence.
		if len(rawField) <= maxPromptPathTokenLen {
			if endsSentence(rawField) {
				prevWords = prevWords[:0]
			} else if w := normalizeContextWord(rawField); w != "" {
				prevWords = append(prevWords, w)
				if len(prevWords) > maxPromptContextWords {
					prevWords = prevWords[len(prevWords)-maxPromptContextWords:]
				}
			}
		}
	}

	return results
}

// stripFencedCodeBlocks removes Markdown fenced code blocks (``` or ~~~).
func stripFencedCodeBlocks(s string) string {
	lines := strings.Split(s, "\n")
	var out strings.Builder
	var inFence bool
	var fenceChar byte
	var fenceLen int

	for _, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if !inFence {
			if len(trimmed) >= 3 && (trimmed[0] == '`' || trimmed[0] == '~') {
				ch := trimmed[0]
				n := 0
				for n < len(trimmed) && trimmed[n] == ch {
					n++
				}
				if n >= 3 {
					inFence = true
					fenceChar = ch
					fenceLen = n
					continue
				}
			}
			out.WriteString(line)
			out.WriteByte('\n')
		} else {
			if len(trimmed) >= fenceLen && trimmed[0] == fenceChar {
				n := 0
				for n < len(trimmed) && trimmed[n] == fenceChar {
					n++
				}
				if n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
					inFence = false
				}
			}
		}
	}
	return out.String()
}

// cleanPromptToken extracts the core path-like substring from a whitespace
// field, stripping markdown links, quotes, backticks, surrounding brackets,
// trailing sentence punctuation, and :line[:col] suffixes.
func cleanPromptToken(raw string) (tok string, wasQuoted bool) {
	s := raw

	// Strip trailing sentence punctuation before checking markdown links.
	s = strings.TrimRight(s, ".,;:!?")

	// Extract target from markdown links like [label](docs/spec.md) or
	// split-across-spaces tail like spec](docs/spec.md).
	if idx := strings.Index(s, "]("); idx >= 0 && strings.HasSuffix(s, ")") {
		s = s[idx+2 : len(s)-1]
	}

	// Trim surrounding grouping delimiters.
	for len(s) > 0 {
		orig := s
		s = strings.TrimLeft(s, "([{<")
		s = strings.TrimRight(s, ")]}>.,;:!?")
		if s == orig {
			break
		}
	}

	// Detect and strip matching outer quotes or backticks.
	if len(s) >= 2 {
		first, last := s[0], s[len(s)-1]
		if (first == '"' && last == '"') || (first == '\'' && last == '\'') {
			wasQuoted = true
			s = s[1 : len(s)-1]
		} else if first == '`' && last == '`' {
			s = s[1 : len(s)-1]
		}
	}

	// Trim unmatched outer backticks or quotes (for example from a backticked
	// command like "`hack/hubshard/hubshard.sh -locate TestName`") without
	// setting wasQuoted, then trim any newly exposed grouping/sentence wrappers.
	for len(s) > 0 {
		orig := s
		s = strings.Trim(s, "`\"'")
		s = strings.TrimLeft(s, "([{<")
		s = strings.TrimRight(s, ")]}>.,;:!?")
		if s == orig {
			break
		}
	}

	s = stripLineColSuffix(s)
	return s, wasQuoted
}

// stripLineColSuffix strips a trailing :line or :line:col suffix from s while
// preserving Windows drive prefixes such as C:\...
func stripLineColSuffix(s string) string {
	for i := 0; i < 2; i++ {
		idx := strings.LastIndexByte(s, ':')
		if idx <= 1 || idx == len(s)-1 {
			break
		}
		suffix := s[idx+1:]
		allDigits := true
		for j := 0; j < len(suffix); j++ {
			if suffix[j] < '0' || suffix[j] > '9' {
				allDigits = false
				break
			}
		}
		if !allDigits {
			break
		}
		s = s[:idx]
	}
	return s
}

func isCandidatePromptPath(tok string, wasQuoted bool, prevWords []string) bool {
	if tok == "" || len(tok) > maxPromptPathTokenLen || tok == "." || tok == ".." || tok == "/" || tok == "./" || tok == "../" || tok == `\` || tok == `.\` || tok == `..\` {
		return false
	}
	// Reject invalid UTF-8 and control/bidi/format characters outright so
	// terminal-control sequences or spoofed filenames never become candidates.
	if !utf8.ValidString(tok) || strings.IndexFunc(tok, isDisallowedPromptPathRune) >= 0 {
		return false
	}
	// Reject CLI flags and home-relative (~) paths.
	if strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "~") {
		return false
	}
	// Reject URLs and URIs.
	lower := strings.ToLower(tok)
	if strings.Contains(tok, "://") ||
		strings.HasPrefix(lower, "www.") ||
		strings.HasPrefix(lower, "mailto:") ||
		strings.HasPrefix(lower, "git@") {
		return false
	}
	// Reject globs, templates, placeholders, GitHub refs, inline code pairs
	// (e.g. `go.mod`/`go.sum`), and ellipsis patterns.
	if strings.ContainsAny(tok, "*?[]{}<>$%#`") || strings.Contains(tok, "...") {
		return false
	}
	// Reject @mentions, scoped packages, and emails.
	if strings.HasPrefix(tok, "@") {
		return false
	}
	if atIdx := strings.IndexByte(tok, '@'); atIdx >= 0 {
		sepIdx := strings.IndexAny(tok, `/\`)
		if sepIdx < 0 || atIdx < sepIdx {
			return false
		}
	}
	// Reject domain-prefixed paths (e.g. github.com/org/repo/file.go).
	if isDomainPrefixedPath(tok) {
		return false
	}
	// Reject quoted examples unless preceded by a read/file cue.
	if wasQuoted && !hasReadCue(prevWords) {
		return false
	}
	// Reject examples and creation/output targets.
	if hasExampleCue(prevWords) || hasCreationCue(prevWords) {
		return false
	}

	hasSep := strings.ContainsAny(tok, `/\`)
	base := pathBaseAnySep(tok)
	if base == "" || base == "." || base == ".." {
		return false
	}

	strongBrief := hasStrongBriefCue(prevWords)
	isAbs := strings.HasPrefix(tok, "/") || isWindowsDrivePath(tok)
	if !isAbs && !strongBrief && !hasStrongRelativeCue(prevWords) {
		// Relative paths in free prose have no reliable base directory
		// (briefs often cite paths relative to a project folder, web/,
		// docs-site/, or another repo). Only check them after an explicit
		// file/brief cue.
		return false
	}
	if hasSep {
		return hasKnownFileExtension(base) || isKnownExtensionlessFilename(base) || strongBrief
	}
	// Bare filename without a separator is only accepted immediately after a
	// strong brief/file cue (e.g. "Read your brief at brief.md").
	return strongBrief && hasKnownFileExtension(base)
}

func isDisallowedPromptPathRune(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || unicode.Is(unicode.Cf, r)
}

func endsSentence(raw string) bool {
	s := strings.TrimRight(raw, "\"'`)]}>")
	if s == "" {
		return false
	}
	last := s[len(s)-1]
	if last != '.' && last != '!' && last != '?' {
		return false
	}
	if last == '.' {
		stem := s[:len(s)-1]
		if stem != "" {
			allDigits := true
			for i := 0; i < len(stem); i++ {
				if stem[i] < '0' || stem[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return false
			}
		}
	}
	switch normalizeContextWord(s) {
	case "e.g", "i.e", "etc", "vs":
		return false
	}
	return true
}

func pathBaseAnySep(p string) string {
	idx := strings.LastIndexAny(p, `/\`)
	if idx < 0 {
		return p
	}
	return p[idx+1:]
}

func isWindowsDrivePath(p string) bool {
	if len(p) < 3 {
		return false
	}
	c := p[0]
	isAlpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
	return isAlpha && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func isDomainPrefixedPath(p string) bool {
	if strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || strings.HasPrefix(p, ".") || isWindowsDrivePath(p) {
		return false
	}
	sepIdx := strings.IndexAny(p, `/\`)
	if sepIdx <= 0 {
		return false
	}
	first := strings.ToLower(p[:sepIdx])
	dotIdx := strings.LastIndexByte(first, '.')
	if dotIdx <= 0 || dotIdx == len(first)-1 {
		return false
	}
	tld := first[dotIdx:]
	_, ok := commonDomainTLDs[tld]
	return ok
}

func isSystemAbsolutePath(p string) bool {
	lower := strings.ToLower(p)
	for _, prefix := range systemAbsolutePrefixes {
		if strings.HasPrefix(lower, prefix) || lower == strings.TrimSuffix(prefix, "/") {
			return true
		}
	}
	return false
}

func normalizeContextWord(raw string) string {
	w := strings.Trim(raw, " \t\r\n.,;:!?()[]{}<>\"'`")
	return strings.ToLower(w)
}

func hasExampleCue(prevWords []string) bool {
	n := len(prevWords)
	if n == 0 {
		return false
	}
	last := prevWords[n-1]
	switch last {
	case "e.g", "eg", "example", "i.e", "ie":
		return true
	}
	if n >= 2 {
		prev := prevWords[n-2]
		if (prev == "for" && last == "example") || (prev == "such" && last == "as") {
			return true
		}
		if prev == "e.g" || prev == "eg" {
			return true
		}
	}
	return false
}

func isReadStopWord(w string) bool {
	switch w {
	case "read", "reading", "see", "open", "opening", "check", "checking",
		"inspect", "inspecting", "edit", "editing", "from", "follow", "following",
		"consult", "compare":
		return true
	}
	return false
}

func hasCreationCue(prevWords []string) bool {
	for i := len(prevWords) - 1; i >= 0; i-- {
		w := prevWords[i]
		if w == "but" || w == "then" || isReadStopWord(w) {
			return false
		}
		switch w {
		case "create", "creating", "created",
			"write", "writing", "written",
			"save", "saving", "saved",
			"output", "outputting",
			"generate", "generating", "generated",
			"produce", "producing", "produced",
			"record", "recording", "recorded",
			"handoff", "deliverable", "deliverables":
			return true
		case "report", "verdict", "retrospective", "retro":
			// Treat output-artifact nouns as creation cues unless a read verb
			// appears earlier in the same sentence (e.g. "Read the report at X").
			for j := i - 1; j >= 0; j-- {
				if isReadStopWord(prevWords[j]) {
					return false
				}
			}
			return true
		}
	}
	return false
}

func hasReadCue(prevWords []string) bool {
	if len(prevWords) == 0 {
		return false
	}
	switch prevWords[len(prevWords)-1] {
	case "at", "in", "from", "read", "see", "open", "check", "inspect",
		"edit", "brief", "file", "path", "follow":
		return true
	}
	return false
}

// hasStrongRelativeCue reports whether prevWords ends with an explicit
// file-targeting cue that justifies resolving a relative path against the
// workspace root.
func hasStrongRelativeCue(prevWords []string) bool {
	n := len(prevWords)
	if n == 0 {
		return false
	}
	last := prevWords[n-1]
	switch last {
	case "open", "edit":
		return true
	case "file":
		if n >= 2 {
			switch prevWords[n-2] {
			case "read", "open", "see", "edit", "check", "inspect", "follow":
				return true
			case "the":
				if n >= 3 {
					switch prevWords[n-3] {
					case "read", "open", "see", "edit", "check", "inspect", "follow":
						return true
					}
				}
			}
		}
	}
	return false
}

func hasStrongBriefCue(prevWords []string) bool {
	n := len(prevWords)
	if n < 2 || prevWords[n-1] != "at" {
		return false
	}
	switch prevWords[n-2] {
	case "brief", "file", "path", "located":
		return true
	}
	return false
}

func hasKnownFileExtension(base string) bool {
	dotIdx := strings.LastIndexByte(base, '.')
	if dotIdx <= 0 || dotIdx == len(base)-1 {
		return false
	}
	ext := strings.ToLower(base[dotIdx:])
	_, ok := knownPromptFileExtensions[ext]
	return ok
}

func isKnownExtensionlessFilename(base string) bool {
	_, ok := knownExtensionlessFilenames[base]
	return ok
}

var systemAbsolutePrefixes = []string{
	"/etc/",
	"/usr/",
	"/opt/",
	"/proc/",
	"/sys/",
	"/dev/",
	"/bin/",
	"/sbin/",
	"/lib/",
	"/var/log/",
	"/var/run/",
	"/var/lib/",
	"/net/",
	"/network/",
	"/afs/",
	"/volumes/",
}

var commonDomainTLDs = map[string]struct{}{
	".com":      {},
	".org":      {},
	".net":      {},
	".io":       {},
	".dev":      {},
	".edu":      {},
	".gov":      {},
	".co":       {},
	".ai":       {},
	".app":      {},
	".local":    {},
	".internal": {},
}

var knownExtensionlessFilenames = map[string]struct{}{
	"Makefile":    {},
	"Dockerfile":  {},
	"README":      {},
	"LICENSE":     {},
	"Procfile":    {},
	"Justfile":    {},
	"Vagrantfile": {},
	"Gemfile":     {},
	"Rakefile":    {},
	"Brewfile":    {},
}

var knownPromptFileExtensions = map[string]struct{}{
	".md":         {},
	".mdx":        {},
	".txt":        {},
	".rst":        {},
	".adoc":       {},
	".org":        {},
	".tex":        {},
	".go":         {},
	".py":         {},
	".js":         {},
	".ts":         {},
	".jsx":        {},
	".tsx":        {},
	".mjs":        {},
	".cjs":        {},
	".json":       {},
	".jsonl":      {},
	".ndjson":     {},
	".yaml":       {},
	".yml":        {},
	".toml":       {},
	".ini":        {},
	".cfg":        {},
	".conf":       {},
	".env":        {},
	".sh":         {},
	".bash":       {},
	".zsh":        {},
	".fish":       {},
	".ps1":        {},
	".bat":        {},
	".cmd":        {},
	".sql":        {},
	".html":       {},
	".htm":        {},
	".css":        {},
	".scss":       {},
	".sass":       {},
	".less":       {},
	".xml":        {},
	".svg":        {},
	".csv":        {},
	".tsv":        {},
	".proto":      {},
	".graphql":    {},
	".gql":        {},
	".tf":         {},
	".tfvars":     {},
	".hcl":        {},
	".rs":         {},
	".c":          {},
	".h":          {},
	".cc":         {},
	".cpp":        {},
	".cxx":        {},
	".hpp":        {},
	".java":       {},
	".kt":         {},
	".kts":        {},
	".scala":      {},
	".rb":         {},
	".php":        {},
	".swift":      {},
	".cs":         {},
	".fs":         {},
	".ex":         {},
	".exs":        {},
	".erl":        {},
	".lua":        {},
	".pl":         {},
	".r":          {},
	".jl":         {},
	".zig":        {},
	".nim":        {},
	".dart":       {},
	".vue":        {},
	".svelte":     {},
	".astro":      {},
	".diff":       {},
	".patch":      {},
	".log":        {},
	".lock":       {},
	".mod":        {},
	".sum":        {},
	".tmpl":       {},
	".tpl":        {},
	".gotmpl":     {},
	".j2":         {},
	".jinja":      {},
	".jinja2":     {},
	".dockerfile": {},
	".makefile":   {},
	".mk":         {},
	".cmake":      {},
	".gradle":     {},
	".nix":        {},
	".cue":        {},
	".rego":       {},
	".pdf":        {},
	".png":        {},
	".jpg":        {},
	".jpeg":       {},
	".gif":        {},
	".webp":       {},
	".ico":        {},
	".zip":        {},
	".tar":        {},
	".gz":         {},
	".tgz":        {},
	".bz2":        {},
	".xz":         {},
	".pem":        {},
	".crt":        {},
	".key":        {},
	".pub":        {},
	".sqlite":     {},
	".db":         {},
}
