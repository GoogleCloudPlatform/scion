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

package shipper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/util/pathcanon"
)

// Discovery safety bounds (O1: opt-in, 0 = unlimited by default so large
// in-container homes never lose capture; when set non-zero, discovery stops
// early with DiscoveryResult.LimitReached=true rather than failing the round).
const (
	discoverReadDirBatch = 256
)

// Optional discovery caps (0 = unlimited by default; configurable in tests or
// by callers that want bounded walks).
var (
	maxDiscoverEntries   = 0
	maxDiscoverArtifacts = 0
)

// ArtifactKind describes how a native harness artifact is captured.
type ArtifactKind string

const (
	// ArtifactKindJSONLAppend identifies append-only JSONL files captured as
	// byte-range segments.
	ArtifactKindJSONLAppend ArtifactKind = telemetrycontract.TrajectoryArtifactKindJSONLAppend

	// ArtifactKindSnapshot identifies point-in-time SQLite database snapshots
	// captured as generation-per-snapshot chunked segments.
	ArtifactKindSnapshot ArtifactKind = telemetrycontract.TrajectoryArtifactKindSnapshot

	// ArtifactKindExport identifies CLI-exported artifacts captured as
	// generation-per-export chunked segments.
	ArtifactKindExport ArtifactKind = telemetrycontract.TrajectoryArtifactKindExport

	// SnapshotMethodVacuumInto indicates an in-container SQLite VACUUM INTO snapshot.
	SnapshotMethodVacuumInto = telemetrycontract.TrajectorySnapshotMethodVacuumInto

	// SnapshotMethodAllowlistCopy indicates an in-container table-allowlisted
	// SQLite snapshot built into a fresh database containing only allowlisted tables.
	SnapshotMethodAllowlistCopy = telemetrycontract.TrajectorySnapshotMethodAllowlistCopy

	// SnapshotMethodRawCopy indicates a broker raw-copy snapshot.
	SnapshotMethodRawCopy = telemetrycontract.TrajectorySnapshotMethodRawCopy

	// SnapshotMethodRawCopyTar indicates a broker raw-copy snapshot packaged as
	// an uncompressed deterministic POSIX tar containing "db" and optional "wal".
	SnapshotMethodRawCopyTar = telemetrycontract.TrajectorySnapshotMethodRawCopyTar

	// DefaultSnapshotMinInterval is the default minimum interval between
	// periodic snapshot/export captures of the same artifact.
	DefaultSnapshotMinInterval = telemetrycontract.DefaultTrajectorySnapshotMinInterval
)

// MaxNativeRelativePathBytes is the wire-contract upper bound on a
// native_relative_path.
const MaxNativeRelativePathBytes = 1024

// ArtifactRule defines a home-relative directory root and file suffix to
// discover for a harness.
type ArtifactRule struct {
	// Root is a home-relative directory path using '/' separators with no
	// leading or trailing slash (for example ".claude/projects").
	Root string
	// Suffix is the required filename suffix (for example ".jsonl").
	Suffix string
	// Kind is the artifact capture kind (for example ArtifactKindJSONLAppend).
	Kind ArtifactKind
	// PathPattern is an optional slash-separated glob pattern (path.Match
	// syntax) matched against the path relative to Root.
	PathPattern string
	// SnapshotMinInterval bounds how frequently snapshot/export artifacts are
	// re-captured during periodic rounds (defaults to DefaultSnapshotMinInterval).
	SnapshotMinInterval time.Duration
	// ExportCommand is an argv template with "{out}" as the output-path
	// placeholder, required when Kind == ArtifactKindExport. Executed without a shell.
	ExportCommand []string
	// AllowedTables, when non-empty on an ArtifactKindSnapshot rule, restricts
	// SQLite snapshots to a fresh database containing ONLY the named tables
	// (default-deny). Table-filtered rules emit SnapshotMethodAllowlistCopy and
	// are never raw-copied by host broker harvest.
	AllowedTables []string
	// FilenamePattern, when non-nil, restricts discovered paths relative to Root
	// to names matching this regular expression.
	FilenamePattern *regexp.Regexp
	// SchemaProfile, when non-empty on an ArtifactKindSnapshot rule, validates
	// the SQLite database's tables and columns against the named expected schema
	// before snapshotting.
	SchemaProfile string
}

// HarnessSpec defines the allow-listed artifact discovery rules for a harness.
type HarnessSpec struct {
	Name  string
	Rules []ArtifactRule
}

// ClaudeHarnessSpec returns the built-in discovery specification for Claude
// Code session and subagent JSONL transcripts.
func ClaudeHarnessSpec() HarnessSpec {
	spec, _ := HarnessSpecFor("claude")
	return spec
}

// HarnessSpecFor returns the built-in HarnessSpec for the named harness,
// sourced from the shared telemetrycontract harness trajectory registry.
func HarnessSpecFor(name string) (HarnessSpec, bool) {
	reg, ok := telemetrycontract.HarnessTrajectorySpecFor(name)
	if !ok {
		return HarnessSpec{}, false
	}
	rules := make([]ArtifactRule, len(reg.Rules))
	for i, r := range reg.Rules {
		var exportCmd []string
		if len(r.ExportCommand) > 0 {
			exportCmd = make([]string, len(r.ExportCommand))
			copy(exportCmd, r.ExportCommand)
		}
		var allowedTables []string
		if len(r.AllowedTables) > 0 {
			allowedTables = make([]string, len(r.AllowedTables))
			copy(allowedTables, r.AllowedTables)
		}
		var filenamePattern *regexp.Regexp
		var schemaProfile string
		if reg.Harness == "antigravity" && r.Kind == telemetrycontract.TrajectoryArtifactKindSnapshot &&
			strings.Trim(r.Root, "/") == ".gemini/antigravity-cli/conversations" {
			filenamePattern = antigravityConversationDBNamePattern
			schemaProfile = SchemaProfileAntigravity
		}
		rules[i] = ArtifactRule{
			Root:                r.Root,
			Suffix:              r.Suffix,
			Kind:                ArtifactKind(r.Kind),
			PathPattern:         r.PathPattern,
			SnapshotMinInterval: r.SnapshotMinInterval,
			ExportCommand:       exportCmd,
			AllowedTables:       allowedTables,
			FilenamePattern:     filenamePattern,
			SchemaProfile:       schemaProfile,
		}
	}
	return HarnessSpec{
		Name:  reg.Harness,
		Rules: rules,
	}, true
}

// DiscoveredArtifact is a validated artifact file located under an agent home.
// AbsPath, RuleRootAbs, and RelWithinRuleRoot are exported as part of the
// public discovery API for downstream consumers (such as P6 broker harvest and
// P7 normalizers).
type DiscoveredArtifact struct {
	NativeRelativePath  string
	AbsPath             string
	RuleRootAbs         string
	RelWithinRuleRoot   string
	Kind                ArtifactKind
	SessionID           string
	SnapshotMinInterval time.Duration
	ExportCommand       []string
	AllowedTables       []string
	SchemaProfile       string
}

// RefusedPath records a path skipped during discovery due to a safety check
// (such as a symlink escaping the rule root or an invalid relative path).
type RefusedPath struct {
	NativeRelativePath string
	Reason             string
}

// DiscoveryResult contains all validated artifacts and any refused paths found
// during a scan of an agent home.
type DiscoveryResult struct {
	Artifacts []DiscoveredArtifact
	Refused   []RefusedPath
	// LimitReached is true when an opt-in entry or artifact discovery cap
	// stopped the walk early; already-discovered and already-tracked artifacts
	// continue to be shipped.
	LimitReached bool
}

// ValidateNativeRelativePath validates a candidate native_relative_path against
// the wire contract and the harness's allow-listed roots. On success it returns
// the matching ArtifactKind.
func ValidateNativeRelativePath(rel string, spec HarnessSpec) (ArtifactKind, error) {
	rule, err := matchArtifactRule(rel, spec)
	if err != nil {
		return "", err
	}
	return rule.Kind, nil
}

func matchArtifactRule(rel string, spec HarnessSpec) (ArtifactRule, error) {
	if rel == "" {
		return ArtifactRule{}, errors.New("native_relative_path is empty")
	}
	if len(rel) > MaxNativeRelativePathBytes {
		return ArtifactRule{}, fmt.Errorf("native_relative_path exceeds %d bytes", MaxNativeRelativePathBytes)
	}
	if strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return ArtifactRule{}, errors.New("native_relative_path must be relative")
	}
	if strings.ContainsRune(rel, '\\') {
		return ArtifactRule{}, errors.New("native_relative_path must not contain backslashes")
	}
	for i := 0; i < len(rel); i++ {
		b := rel[i]
		if b < 0x20 || b == 0x7f {
			return ArtifactRule{}, errors.New("native_relative_path must not contain control characters")
		}
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ArtifactRule{}, fmt.Errorf("native_relative_path contains invalid segment %q", seg)
		}
		if strings.HasSuffix(seg, ".seg.gz") || strings.HasSuffix(seg, ".manifest.json") {
			return ArtifactRule{}, fmt.Errorf("native_relative_path segment %q must not end with .seg.gz or .manifest.json", seg)
		}
	}

	for _, rule := range spec.Rules {
		root := strings.Trim(rule.Root, "/")
		if root == "" {
			continue
		}
		prefix := root + "/"
		if !strings.HasPrefix(rel, prefix) {
			continue
		}
		if rule.Suffix != "" && !strings.HasSuffix(rel, rule.Suffix) {
			continue
		}
		rest := strings.TrimPrefix(rel, prefix)
		if rule.Suffix != "" && rest == rule.Suffix {
			continue
		}
		if rule.PathPattern != "" {
			matched, err := path.Match(rule.PathPattern, rest)
			if err != nil || !matched {
				continue
			}
		}
		if rule.FilenamePattern != nil && !rule.FilenamePattern.MatchString(rest) {
			continue
		}
		return rule, nil
	}
	return ArtifactRule{}, fmt.Errorf("native_relative_path %q does not match any allow-listed root for harness %q", rel, spec.Name)
}

// Discover scans homeDir for artifacts matching spec using context.Background().
// Prefer DiscoverContext when a caller deadline or cancellation applies.
func Discover(homeDir string, spec HarnessSpec) (*DiscoveryResult, error) {
	return DiscoverContext(context.Background(), homeDir, spec)
}

// DiscoverContext scans homeDir for artifacts matching spec with chunked
// ReadDir batches, per-directory and per-batch ctx checks, and optional
// non-fatal entry/artifact caps (0 = unlimited by default; sets
// DiscoveryResult.LimitReached when reached). Symlinks at or below a rule root
// are refused and recorded in DiscoveryResult.Refused.
func DiscoverContext(ctx context.Context, homeDir string, spec HarnessSpec) (*DiscoveryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if homeDir == "" {
		return nil, errors.New("home directory is required")
	}
	resolvedHome, err := pathcanon.Resolve(homeDir)
	if err != nil {
		return nil, fmt.Errorf("resolve home directory %s: %w", homeDir, err)
	}

	res := &DiscoveryResult{}
	seenRel := make(map[string]struct{})
	visitedDirs := make(map[string]struct{})
	var entriesVisited int

	for _, rule := range spec.Rules {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rootRel := strings.Trim(rule.Root, "/")
		if rootRel == "" {
			continue
		}

		// Verify no component of the rule root path itself is a symlink
		// (prevents e.g. .claude/projects -> ~ from escaping the rule root).
		rootPath, ok, refuseReason, skipErr := verifyRuleRootNoSymlink(resolvedHome, rootRel)
		if skipErr != nil {
			if errors.Is(skipErr, os.ErrNotExist) {
				continue
			}
			res.Refused = append(res.Refused, RefusedPath{
				NativeRelativePath: rootRel,
				Reason:             skipErr.Error(),
			})
			continue
		}
		if !ok {
			res.Refused = append(res.Refused, RefusedPath{
				NativeRelativePath: rootRel,
				Reason:             refuseReason,
			})
			continue
		}

		within, err := pathcanon.Within(resolvedHome, rootPath)
		if err != nil || !within {
			reason := "rule root escapes home directory"
			if err != nil {
				reason = err.Error()
			}
			res.Refused = append(res.Refused, RefusedPath{
				NativeRelativePath: rootRel,
				Reason:             reason,
			})
			continue
		}
		resolvedRuleRoot, err := pathcanon.Resolve(rootPath)
		if err != nil {
			res.Refused = append(res.Refused, RefusedPath{
				NativeRelativePath: rootRel,
				Reason:             err.Error(),
			})
			continue
		}
		fi, err := os.Stat(resolvedRuleRoot)
		if err != nil || !fi.IsDir() {
			continue
		}
		if err := walkRuleDir(ctx, resolvedRuleRoot, rootPath, rootRel, "", spec, rule, visitedDirs, seenRel, &entriesVisited, res); err != nil {
			return nil, err
		}
	}

	sort.Slice(res.Artifacts, func(i, j int) bool {
		return res.Artifacts[i].NativeRelativePath < res.Artifacts[j].NativeRelativePath
	})
	sort.Slice(res.Refused, func(i, j int) bool {
		return res.Refused[i].NativeRelativePath < res.Refused[j].NativeRelativePath
	})
	return res, nil
}

// verifyRuleRootNoSymlink checks each component of rootRel under resolvedHome
// with os.Lstat, refusing any symlink component.
func verifyRuleRootNoSymlink(resolvedHome, rootRel string) (fullPath string, ok bool, refuseReason string, statErr error) {
	cur := resolvedHome
	for _, comp := range strings.Split(rootRel, "/") {
		if err := pathcanon.ValidName(comp); err != nil {
			return "", false, err.Error(), nil
		}
		cur = filepath.Join(cur, comp)
		lfi, err := os.Lstat(cur)
		if err != nil {
			return "", false, "", err
		}
		if lfi.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Sprintf("rule root component %q is a symlink", comp), nil
		}
	}
	return cur, true, "", nil
}

func walkRuleDir(
	ctx context.Context,
	resolvedRuleRoot string,
	dirPath string,
	relPrefix string,
	relWithinRootPrefix string,
	spec HarnessSpec,
	rule ArtifactRule,
	visitedDirs map[string]struct{},
	seenRel map[string]struct{},
	entriesVisited *int,
	res *DiscoveryResult,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resolvedDir, err := pathcanon.Resolve(dirPath)
	if err != nil {
		res.Refused = append(res.Refused, RefusedPath{
			NativeRelativePath: relPrefix,
			Reason:             err.Error(),
		})
		return nil
	}
	withinRoot, err := pathcanon.Within(resolvedRuleRoot, resolvedDir)
	if err != nil || !withinRoot {
		reason := "directory escapes rule root"
		if err != nil {
			reason = err.Error()
		}
		res.Refused = append(res.Refused, RefusedPath{
			NativeRelativePath: relPrefix,
			Reason:             reason,
		})
		return nil
	}
	if _, seen := visitedDirs[resolvedDir]; seen {
		return nil
	}
	visitedDirs[resolvedDir] = struct{}{}

	dirFile, err := os.Open(dirPath)
	if err != nil {
		res.Refused = append(res.Refused, RefusedPath{
			NativeRelativePath: relPrefix,
			Reason:             fmt.Sprintf("read dir: %v", err),
		})
		return nil
	}

	var subdirs []struct {
		path      string
		rel       string
		withinRel string
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = dirFile.Close()
			return err
		}
		entries, rerr := dirFile.ReadDir(discoverReadDirBatch)
		for _, entry := range entries {
			*entriesVisited++
			if maxDiscoverEntries > 0 && *entriesVisited > maxDiscoverEntries {
				res.LimitReached = true
				slog.Warn("trajectory shipper: discovery entry cap reached; stopping walk early",
					"cap", maxDiscoverEntries, "dir", relPrefix)
				_ = dirFile.Close()
				return nil
			}
			name := entry.Name()
			childRel := relPrefix + "/" + name
			childRelWithinRoot := name
			if relWithinRootPrefix != "" {
				childRelWithinRoot = relWithinRootPrefix + "/" + name
			}
			childPath := filepath.Join(dirPath, name)

			if entry.Type()&os.ModeSymlink != 0 {
				// Refuse symlinks at both directory and leaf levels; report
				// whether the symlink escapes the rule root or is dangling.
				within, werr := pathcanon.Within(resolvedRuleRoot, childPath)
				reason := "symlink refused inside artifact tree"
				if werr != nil {
					reason = werr.Error()
				} else if !within {
					reason = "symlink escapes rule root"
				}
				res.Refused = append(res.Refused, RefusedPath{
					NativeRelativePath: childRel,
					Reason:             reason,
				})
				continue
			}
			if entry.IsDir() {
				if rule.PathPattern != "" && !patternCanDescendDir(rule.PathPattern, childRelWithinRoot) {
					continue
				}
				subdirs = append(subdirs, struct {
					path      string
					rel       string
					withinRel string
				}{path: childPath, rel: childRel, withinRel: childRelWithinRoot})
				continue
			}
			if !entry.Type().IsRegular() {
				continue
			}

			if rule.Suffix != "" && !strings.HasSuffix(name, rule.Suffix) {
				continue
			}
			if rule.PathPattern != "" {
				matched, perr := path.Match(rule.PathPattern, childRelWithinRoot)
				if perr != nil || !matched {
					continue
				}
			}
			if rule.FilenamePattern != nil && !rule.FilenamePattern.MatchString(childRelWithinRoot) {
				continue
			}
			matchedRule, err := matchArtifactRule(childRel, spec)
			if err != nil {
				res.Refused = append(res.Refused, RefusedPath{
					NativeRelativePath: childRel,
					Reason:             err.Error(),
				})
				continue
			}
			if _, dup := seenRel[childRel]; dup {
				continue
			}
			if maxDiscoverArtifacts > 0 && len(res.Artifacts) >= maxDiscoverArtifacts {
				res.LimitReached = true
				slog.Warn("trajectory shipper: discovery artifact cap reached; stopping walk early",
					"cap", maxDiscoverArtifacts, "dir", relPrefix)
				_ = dirFile.Close()
				return nil
			}
			seenRel[childRel] = struct{}{}
			var exportCmd []string
			if len(matchedRule.ExportCommand) > 0 {
				exportCmd = make([]string, len(matchedRule.ExportCommand))
				copy(exportCmd, matchedRule.ExportCommand)
			}
			var allowedTables []string
			if len(matchedRule.AllowedTables) > 0 {
				allowedTables = make([]string, len(matchedRule.AllowedTables))
				copy(allowedTables, matchedRule.AllowedTables)
			}
			res.Artifacts = append(res.Artifacts, DiscoveredArtifact{
				NativeRelativePath:  childRel,
				AbsPath:             childPath,
				RuleRootAbs:         resolvedRuleRoot,
				RelWithinRuleRoot:   childRelWithinRoot,
				Kind:                matchedRule.Kind,
				SessionID:           extractSessionID(spec.Name, childRel),
				SnapshotMinInterval: matchedRule.SnapshotMinInterval,
				ExportCommand:       exportCmd,
				AllowedTables:       allowedTables,
				SchemaProfile:       matchedRule.SchemaProfile,
			})
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			res.Refused = append(res.Refused, RefusedPath{
				NativeRelativePath: relPrefix,
				Reason:             fmt.Sprintf("read dir: %v", rerr),
			})
			break
		}
	}
	_ = dirFile.Close()

	for _, sd := range subdirs {
		if err := walkRuleDir(ctx, resolvedRuleRoot, sd.path, sd.rel, sd.withinRel, spec, rule, visitedDirs, seenRel, entriesVisited, res); err != nil {
			return err
		}
	}
	return nil
}

// PendingBytesForTracked computes remaining unshipped bytes and oldest mtime
// across ONLY artifacts already tracked in st.Artifacts using pinned
// openArtifactNoFollow opens (no directory walk, no path-based Lstat, and no
// pre-baseline untracked files counted).
func PendingBytesForTracked(ctx context.Context, homeDir string, spec HarnessSpec, st *State) (int64, time.Time) {
	total, oldest, _ := PendingBytesForTrackedChecked(ctx, homeDir, spec, st)
	return total, oldest
}

// PendingBytesForTrackedChecked is like PendingBytesForTracked and also
// reports incomplete=true whenever accounting could not inspect every tracked
// artifact (home path resolution failed, ctx expired, or an artifact failed
// to open with a non-NotExist error) so custody hold can fail closed (P6.2 O4).
func PendingBytesForTrackedChecked(ctx context.Context, homeDir string, spec HarnessSpec, st *State) (int64, time.Time, bool) {
	if st == nil || len(st.Artifacts) == 0 || homeDir == "" {
		return 0, time.Time{}, false
	}
	resolvedHome, err := pathcanon.Resolve(homeDir)
	if err != nil {
		return 0, time.Time{}, true
	}
	var total int64
	var oldest time.Time
	var incomplete bool
	for rel, entry := range st.Artifacts {
		if err := ctx.Err(); err != nil {
			incomplete = true
			break
		}
		if entry == nil || entry.NeedsBaseline || entry.SnapshotGap != "" {
			continue
		}
		if entry.ArtifactKind == ArtifactKindSnapshot || entry.ArtifactKind == ArtifactKindExport {
			continue
		}
		kind, err := ValidateNativeRelativePath(rel, spec)
		if err != nil || kind == ArtifactKindSnapshot || kind == ArtifactKindExport {
			continue
		}
		f, fi, err := openArtifactNoFollow(resolvedHome, rel)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				incomplete = true
			}
			continue
		}
		size := fi.Size()
		mt := fi.ModTime()
		_ = f.Close()
		if size > entry.RawCommittedOffset {
			total += size - entry.RawCommittedOffset
			if oldest.IsZero() || mt.Before(oldest) {
				oldest = mt
			}
		}
	}
	return total, oldest, incomplete
}

// patternCanDescendDir reports whether any file inside directory dirRelWithinRoot
// could possibly match slash-separated path.Match pattern. For example,
// pattern "opencode.db" or "*.db" has 1 segment and never descends into subdirectories,
// and "*/.system_generated/logs/transcript_full.jsonl" prunes sibling subtrees
// whose segments cannot match.
func patternCanDescendDir(pattern, dirRelWithinRoot string) bool {
	patSegs := strings.Split(pattern, "/")
	dirSegs := strings.Split(dirRelWithinRoot, "/")
	if len(dirSegs) >= len(patSegs) {
		return false
	}
	for i, seg := range dirSegs {
		matched, err := path.Match(patSegs[i], seg)
		if err != nil || !matched {
			return false
		}
	}
	return true
}

// extractSessionID derives an optional harness session identifier from a
// validated native_relative_path.
func extractSessionID(harness, rel string) string {
	if harness != "claude" {
		return ""
	}
	// Expected Claude layouts:
	//   .claude/projects/<project>/<session>.jsonl
	//   .claude/projects/<project>/<session>/subagents/agent-<id>.jsonl
	parts := strings.Split(rel, "/")
	if len(parts) == 4 && parts[0] == ".claude" && parts[1] == "projects" && strings.HasSuffix(parts[3], ".jsonl") {
		return strings.TrimSuffix(parts[3], ".jsonl")
	}
	if len(parts) == 6 && parts[0] == ".claude" && parts[1] == "projects" && parts[4] == "subagents" {
		return parts[3]
	}
	return ""
}
