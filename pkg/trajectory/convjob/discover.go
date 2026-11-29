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

package convjob

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

const (
	manifestSuffix = ".manifest.json"
	segmentSuffix  = ".seg.gz"
	// maxManifestBytes bounds how much of a single .manifest.json sidecar we
	// read into memory (1 MiB is far larger than any valid manifest).
	maxManifestBytes = 1 << 20

	// DefaultDiscoveryPageSize bounds how many objects or prefixes each
	// storage.List call fetches per page during streaming discovery. Set to 999
	// so GCSStorage.List's MaxResults+1 peek (1000 items) fits inside a single
	// 1000-item GCS API page instead of triggering a second RPC per page.
	DefaultDiscoveryPageSize = 999
)

// listStorageError distinguishes a storage.List failure from an error returned
// by a caller's per-candidate callback so Run can record transient per-project
// listing failures without aborting remaining projects (contract-v3 §G).
type listStorageError struct {
	prefix string
	err    error
}

func (e *listStorageError) Error() string {
	return fmt.Sprintf("list prefix %s: %v", e.prefix, e.err)
}

func (e *listStorageError) Unwrap() error {
	return e.err
}

// RunKey uniquely identifies a discovered run in storage.
type RunKey struct {
	ProjectID string
	AgentID   string
	RunID     string
}

// ListedSegment describes one manifest-backed raw segment discovered purely
// from the storage listing, before any manifest is downloaded.
type ListedSegment struct {
	ProjectID          string
	AgentID            string
	RunID              string
	Harness            string
	NativeRelativePath string
	Generation         int
	ByteStart          int64
	SegmentPath        string
	ManifestPath       string
}

// RunCandidate is a run discovered purely from the storage object listing.
// Its InventorySeq is the count of manifest-backed segments, allowing filters
// and completion-marker checks to run before downloading any manifests.
type RunCandidate struct {
	Key                    RunKey
	Harness                string
	InventorySeq           int
	ListedSegments         []ListedSegment
	NewestManifestListedAt time.Time
	ListingErr             error
	malformedCount         int
}

// MarkerKey uniquely identifies a (run, parser_version, inventory_seq) release
// marker in ATIFMarkerIndex.
type MarkerKey struct {
	ProjectID     string
	AgentID       string
	RunID         string
	ParserVersion string
	InventorySeq  int
}

// ATIFMarkerIndex holds completion, failed, and attempt marker presence
// populated from a single paginated listing of {hub_id}/trajectories/v1/atif/
// (contract-v3 §F: never a per-run HEAD).
type ATIFMarkerIndex struct {
	Completed map[MarkerKey]string
	Failed    map[MarkerKey]string
	Attempts  map[MarkerKey]int
}

// VerifiedSegment pairs a downloaded, cross-checked manifest with its
// authoritative listed storage object path so segment reads always use the
// listed path rather than trusting the manifest's object_path field.
type VerifiedSegment struct {
	Manifest   l1.SegmentManifest
	ListedPath string
}

// RunSnapshot is a candidate whose manifests have been downloaded, parsed, and
// cross-checked against their listed object paths.
type RunSnapshot struct {
	Key               RunKey
	Harness           string
	Segments          []VerifiedSegment
	InventorySeq      int
	NewestCommittedAt time.Time
	DT                string
	// DiscoveryErr is non-nil when one of the run's manifests failed to parse
	// or failed identity/path cross-checking; the run is kept so fault
	// isolation reports it as parse_failed without aborting the batch.
	DiscoveryErr error
	// DiscoveryFailureKind and DiscoveryFailureClass classify DiscoveryErr
	// per contract-v3 §F (Permanent vs Transient).
	DiscoveryFailureKind  string
	DiscoveryFailureClass string
}

// WalkRawProjects paginates project prefixes under {hub_id}/trajectories/v1/raw/
// using a "/" delimiter so parent memory is bounded by a single page of project
// prefixes rather than the hub's entire object history.
func WalkRawProjects(ctx context.Context, store storage.Storage, hubID string, pageSize int, fn func(projectID string) error) error {
	if pageSize <= 0 {
		pageSize = DefaultDiscoveryPageSize
	}
	rawRoot := l1.RawPrefix(hubID, "")
	startOffset := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := store.List(ctx, storage.ListOptions{
			Prefix:      rawRoot,
			Delimiter:   "/",
			MaxResults:  pageSize,
			StartOffset: startOffset,
		})
		if err != nil {
			return fmt.Errorf("list raw projects under %s: %w", rawRoot, err)
		}
		for _, pref := range res.Prefixes {
			trimmed := strings.TrimSuffix(strings.TrimPrefix(pref, rawRoot), "/")
			if !strings.HasPrefix(trimmed, "project=") {
				continue
			}
			projectID := strings.TrimPrefix(trimmed, "project=")
			if !isSafePathToken(projectID) {
				continue
			}
			if err := fn(projectID); err != nil {
				return err
			}
		}
		if res.NextOffset == "" || res.NextOffset == startOffset {
			break
		}
		startOffset = res.NextOffset
	}
	return nil
}

// runStreamAccumulator buffers raw segment and manifest object names for a
// single active RunKey while streaming a lexicographically ordered listing.
// Because every object under project={p}/agent={a}/run={r}/ shares that exact
// prefix, objects for a given RunKey arrive contiguously and the accumulator
// is flushed and cleared as soon as the next RunKey begins.
type runStreamAccumulator struct {
	hubID         string
	hasActive     bool
	activeKey     RunKey
	segSet        map[string]struct{}
	manifestPaths []string
	manifestTimes map[string]time.Time
	onPeak        func(int)
}

func newRunStreamAccumulator(hubID string, onPeak func(int)) *runStreamAccumulator {
	return &runStreamAccumulator{
		hubID:  hubID,
		onPeak: onPeak,
	}
}

func (a *runStreamAccumulator) add(obj storage.Object) (flushed RunCandidate, hasFlushed bool) {
	isManifest := strings.HasSuffix(obj.Name, segmentSuffix+manifestSuffix)
	isSegment := !isManifest && strings.HasSuffix(obj.Name, segmentSuffix)
	if !isManifest && !isSegment {
		return RunCandidate{}, false
	}

	segPath := obj.Name
	if isManifest {
		segPath = strings.TrimSuffix(obj.Name, manifestSuffix)
	}
	key, _, keyOK := parseRawObjectKey(segPath)
	if !keyOK {
		return RunCandidate{}, false
	}

	if a.hasActive && key != a.activeKey {
		flushed, hasFlushed = a.flush()
	}

	if !a.hasActive {
		a.activeKey = key
		a.hasActive = true
		a.segSet = make(map[string]struct{})
		a.manifestPaths = a.manifestPaths[:0]
		a.manifestTimes = make(map[string]time.Time)
	}

	if isManifest {
		a.manifestPaths = append(a.manifestPaths, obj.Name)
		ts := obj.Created
		if ts.IsZero() {
			ts = obj.Updated
		}
		if !ts.IsZero() {
			a.manifestTimes[obj.Name] = ts.UTC()
		}
	} else {
		a.segSet[obj.Name] = struct{}{}
	}
	if a.onPeak != nil {
		a.onPeak(len(a.segSet) + len(a.manifestPaths))
	}
	return flushed, hasFlushed
}

func (a *runStreamAccumulator) flush() (RunCandidate, bool) {
	if !a.hasActive {
		return RunCandidate{}, false
	}
	defer func() {
		a.hasActive = false
		a.activeKey = RunKey{}
		a.segSet = nil
		a.manifestPaths = nil
		a.manifestTimes = nil
	}()

	if len(a.manifestPaths) == 0 {
		return RunCandidate{}, false
	}
	sort.Strings(a.manifestPaths)

	c := RunCandidate{Key: a.activeKey}
	matchedAny := false

	for _, mp := range a.manifestPaths {
		segPath := strings.TrimSuffix(mp, manifestSuffix)
		if _, hasSeg := a.segSet[segPath]; !hasSeg {
			// Manifest without its segment object: skip orphan manifest.
			continue
		}
		matchedAny = true

		ls, ok := parseRawSegmentPath(a.hubID, segPath)
		if !ok {
			if _, harness, keyOK := parseRawObjectKey(segPath); keyOK {
				if c.Harness == "" {
					c.Harness = harness
				}
				if c.ListingErr == nil {
					c.ListingErr = fmt.Errorf("malformed raw segment object path %q", segPath)
				}
				c.malformedCount++
			}
			continue
		}
		ls.ManifestPath = mp
		if c.Harness == "" {
			c.Harness = ls.Harness
		} else if c.Harness != ls.Harness && c.ListingErr == nil {
			c.ListingErr = fmt.Errorf("run %s has mixed harnesses in raw paths (%q vs %q)", c.Key.RunID, c.Harness, ls.Harness)
		}
		c.ListedSegments = append(c.ListedSegments, ls)
		if ts, ok := a.manifestTimes[mp]; ok && ts.After(c.NewestManifestListedAt) {
			c.NewestManifestListedAt = ts
		}
	}

	if !matchedAny || (len(c.ListedSegments) == 0 && c.malformedCount == 0) {
		return RunCandidate{}, false
	}

	sort.Slice(c.ListedSegments, func(i, j int) bool {
		aSeg, bSeg := c.ListedSegments[i], c.ListedSegments[j]
		if aSeg.NativeRelativePath != bSeg.NativeRelativePath {
			return aSeg.NativeRelativePath < bSeg.NativeRelativePath
		}
		if aSeg.Generation != bSeg.Generation {
			return aSeg.Generation < bSeg.Generation
		}
		return aSeg.ByteStart < bSeg.ByteStart
	})
	c.InventorySeq = len(c.ListedSegments) + c.malformedCount
	return c, true
}

// StreamProjectRunCandidates paginates {hub_id}/trajectories/v1/raw/project={projectID}/
// and yields each discovered RunCandidate as soon as its contiguous listing
// entries complete, bounding retained object names to a single run rather than
// the project or hub history (contract-v3 §E).
func StreamProjectRunCandidates(ctx context.Context, store storage.Storage, hubID, projectID string, pageSize int, fn func(RunCandidate) error) error {
	return streamRunCandidatesForPrefix(ctx, store, hubID, l1.RawPrefix(hubID, projectID), pageSize, nil, fn)
}

func streamRunCandidatesForPrefix(ctx context.Context, store storage.Storage, hubID, prefix string, pageSize int, onPeak func(int), fn func(RunCandidate) error) error {
	if pageSize <= 0 {
		pageSize = DefaultDiscoveryPageSize
	}
	acc := newRunStreamAccumulator(hubID, onPeak)
	startOffset := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		res, err := store.List(ctx, storage.ListOptions{
			Prefix:      prefix,
			MaxResults:  pageSize,
			StartOffset: startOffset,
		})
		if err != nil {
			return &listStorageError{prefix: prefix, err: err}
		}
		for _, obj := range res.Objects {
			if cand, ok := acc.add(obj); ok {
				if err := fn(cand); err != nil {
					return err
				}
			}
		}
		if res.NextOffset == "" || res.NextOffset == startOffset {
			break
		}
		startOffset = res.NextOffset
	}
	if cand, ok := acc.flush(); ok {
		if err := fn(cand); err != nil {
			return err
		}
	}
	return nil
}

// DiscoverSingleRunCandidate lists only the raw prefix for a single RunKey,
// avoiding a full-project or hub-wide listing when invoked in standalone
// `--single-run` mode without stdin.
func DiscoverSingleRunCandidate(ctx context.Context, store storage.Storage, hubID string, key RunKey) (RunCandidate, bool, error) {
	prefix := l1.RawPrefix(hubID, key.ProjectID) + "agent=" + key.AgentID + "/run=" + key.RunID + "/"
	var found RunCandidate
	var ok bool
	err := streamRunCandidatesForPrefix(ctx, store, hubID, prefix, DefaultDiscoveryPageSize, nil, func(cand RunCandidate) error {
		if cand.Key == key {
			found = cand
			ok = true
		}
		return nil
	})
	if err != nil {
		return RunCandidate{}, false, err
	}
	return found, ok, nil
}

// DiscoverRunCandidates lists {hub_id}/trajectories/v1/raw/ (optionally
// narrowed by projectID), keeps only segments whose .manifest.json exists, and
// groups them by path-derived (project_id, agent_id, run_id) without
// downloading any manifests (contract-v3 §E).
//
// Candidates are returned in storage lexical full-path order (GCS order),
// consistent with Run (contract-v3 §G). For large hubs, prefer
// WalkRawProjects + StreamProjectRunCandidates (used by Run) so parent memory
// stays bounded to one project/run at a time.
func DiscoverRunCandidates(ctx context.Context, store storage.Storage, hubID, projectID string) ([]RunCandidate, error) {
	var candidates []RunCandidate
	collect := func(cand RunCandidate) error {
		candidates = append(candidates, cand)
		return nil
	}
	if projectID != "" {
		if err := StreamProjectRunCandidates(ctx, store, hubID, projectID, DefaultDiscoveryPageSize, collect); err != nil {
			return nil, err
		}
	} else {
		err := WalkRawProjects(ctx, store, hubID, DefaultDiscoveryPageSize, func(proj string) error {
			return StreamProjectRunCandidates(ctx, store, hubID, proj, DefaultDiscoveryPageSize, collect)
		})
		if err != nil {
			return nil, err
		}
	}

	return candidates, nil
}

// LoadRunSnapshot downloads and validates all manifests for one candidate run,
// cross-checking every manifest's identity, path, generation, byte_start, and
// object_path against its listed storage path (contract-v3 §E).
func LoadRunSnapshot(ctx context.Context, store storage.Storage, hubID string, cand RunCandidate) (RunSnapshot, error) {
	snap := RunSnapshot{
		Key:          cand.Key,
		Harness:      cand.Harness,
		InventorySeq: cand.InventorySeq,
	}
	if cand.ListingErr != nil {
		snap.DiscoveryErr = cand.ListingErr
		snap.DiscoveryFailureKind = FailureKindPermanent
		snap.DiscoveryFailureClass = FailureClassListingError
		return snap, nil
	}

	segments := make([]VerifiedSegment, 0, len(cand.ListedSegments))
	for _, ls := range cand.ListedSegments {
		if err := ctx.Err(); err != nil {
			return RunSnapshot{}, err
		}
		m, err := readManifest(ctx, store, ls.ManifestPath)
		if err != nil {
			if IsStorageAuthError(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return RunSnapshot{}, err
			}
			snap.DiscoveryErr = fmt.Errorf("read manifest %s: %w", ls.ManifestPath, err)
			snap.DiscoveryFailureKind, snap.DiscoveryFailureClass = classifyRunFailure(err)
			return snap, nil
		}

		if err := validateManifestAgainstListedPath(hubID, m, ls); err != nil {
			snap.DiscoveryErr = fmt.Errorf("manifest %s: %w", ls.ManifestPath, err)
			snap.DiscoveryFailureKind = FailureKindPermanent
			snap.DiscoveryFailureClass = FailureClassManifestInvalid
			return snap, nil
		}
		if m.ObjectPath == "" {
			m.ObjectPath = ls.SegmentPath
		}

		ts, err := m.CommittedAtTime()
		if err != nil {
			snap.DiscoveryErr = fmt.Errorf("manifest %s: %w", ls.ManifestPath, err)
			snap.DiscoveryFailureKind = FailureKindPermanent
			snap.DiscoveryFailureClass = FailureClassManifestInvalid
			return snap, nil
		}
		if ts.After(snap.NewestCommittedAt) {
			snap.NewestCommittedAt = ts
		}
		segments = append(segments, VerifiedSegment{
			Manifest:   m,
			ListedPath: ls.SegmentPath,
		})
	}

	sort.Slice(segments, func(i, j int) bool {
		a, b := segments[i].Manifest, segments[j].Manifest
		if a.NativeRelativePath != b.NativeRelativePath {
			return a.NativeRelativePath < b.NativeRelativePath
		}
		if a.Generation != b.Generation {
			return a.Generation < b.Generation
		}
		return a.ByteStart < b.ByteStart
	})

	snap.Segments = segments
	snap.InventorySeq = len(segments)
	if !snap.NewestCommittedAt.IsZero() {
		snap.DT = snap.NewestCommittedAt.UTC().Format("2006-01-02")
	}
	return snap, nil
}

// validateManifestAgainstListedPath cross-checks manifest identity and segment
// coordinates against the listed object path so forged or corrupted manifests
// cannot redirect reads or escape storage roots (contract-v3 §E).
func validateManifestAgainstListedPath(hubID string, m l1.SegmentManifest, ls ListedSegment) error {
	if m.HubID == "" {
		return fmt.Errorf("manifest missing required hub_id (expected %q)", hubID)
	}
	if m.HubID != hubID {
		return fmt.Errorf("hub_id %q does not match storage hub_id %q", m.HubID, hubID)
	}
	if m.ProjectID != ls.ProjectID {
		return fmt.Errorf("project_id %q does not match listed path project %q", m.ProjectID, ls.ProjectID)
	}
	if m.AgentID != ls.AgentID {
		return fmt.Errorf("agent_id %q does not match listed path agent %q", m.AgentID, ls.AgentID)
	}
	if m.RunID != ls.RunID {
		return fmt.Errorf("run_id %q does not match listed path run %q", m.RunID, ls.RunID)
	}
	if m.Harness != ls.Harness {
		return fmt.Errorf("harness %q does not match listed path harness %q", m.Harness, ls.Harness)
	}
	if m.NativeRelativePath != ls.NativeRelativePath {
		return fmt.Errorf("native_relative_path %q does not match listed path %q", m.NativeRelativePath, ls.NativeRelativePath)
	}
	if m.Generation != ls.Generation {
		return fmt.Errorf("generation %d does not match listed path generation %d", m.Generation, ls.Generation)
	}
	if m.ByteStart != ls.ByteStart {
		return fmt.Errorf("byte_start %d does not match listed path byte_start %d", m.ByteStart, ls.ByteStart)
	}
	if m.ObjectPath != "" && m.ObjectPath != ls.SegmentPath {
		return fmt.Errorf("object_path %q does not match listed segment path %q", m.ObjectPath, ls.SegmentPath)
	}
	return nil
}

func readManifest(ctx context.Context, store storage.Storage, path string) (l1.SegmentManifest, error) {
	rc, _, err := store.Download(ctx, path)
	if err != nil {
		return l1.SegmentManifest{}, err
	}
	data, readErr := io.ReadAll(io.LimitReader(rc, maxManifestBytes+1))
	closeErr := rc.Close()
	if readErr != nil {
		return l1.SegmentManifest{}, readErr
	}
	if closeErr != nil {
		return l1.SegmentManifest{}, closeErr
	}
	if len(data) > maxManifestBytes {
		return l1.SegmentManifest{}, permanentErr(FailureClassManifestInvalid, fmt.Errorf("manifest exceeds %d bytes", maxManifestBytes))
	}
	var m l1.SegmentManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return l1.SegmentManifest{}, permanentErr(FailureClassManifestInvalid, fmt.Errorf("decode manifest JSON: %w", err))
	}
	return m, nil
}

// DiscoverATIFMarkers lists {hub_id}/trajectories/v1/atif/ (optionally narrowed
// by projectID) once to index all completion, failed, and attempt markers
// without issuing any per-run Exists/HEAD requests (contract-v3 §F).
func DiscoverATIFMarkers(ctx context.Context, store storage.Storage, hubID, projectID string) (*ATIFMarkerIndex, error) {
	return discoverATIFMarkersPaged(ctx, store, hubID, projectID, DefaultDiscoveryPageSize)
}

func discoverATIFMarkersPaged(ctx context.Context, store storage.Storage, hubID, projectID string, pageSize int) (*ATIFMarkerIndex, error) {
	if pageSize <= 0 {
		pageSize = DefaultDiscoveryPageSize
	}
	prefix := l1.ATIFPrefix(hubID, projectID)
	idx := &ATIFMarkerIndex{
		Completed: make(map[MarkerKey]string),
		Failed:    make(map[MarkerKey]string),
		Attempts:  make(map[MarkerKey]int),
	}

	startOffset := ""
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res, err := store.List(ctx, storage.ListOptions{
			Prefix:      prefix,
			MaxResults:  pageSize,
			StartOffset: startOffset,
		})
		if err != nil {
			return nil, &listStorageError{prefix: prefix, err: err}
		}
		for _, obj := range res.Objects {
			kind, mk, attempt, ok := parseATIFMarkerPath(hubID, obj.Name)
			if !ok {
				continue
			}
			switch kind {
			case "sessions":
				idx.Completed[mk] = obj.Name
			case "failed":
				idx.Failed[mk] = obj.Name
			case "attempt":
				if attempt > idx.Attempts[mk] {
					idx.Attempts[mk] = attempt
				}
			}
		}
		if res.NextOffset == "" || res.NextOffset == startOffset {
			break
		}
		startOffset = res.NextOffset
	}
	return idx, nil
}

// parseATIFMarkerPath parses marker filenames under
// {hub_id}/trajectories/v1/atif/project={p}/agent={a}/run={r}/:
//   - sessions.p{pv}.s{seq}.json
//   - failed.p{pv}.s{seq}.json
//   - attempt.p{pv}.s{seq}.n{attempt}.json
func parseATIFMarkerPath(hubID, objectPath string) (kind string, mk MarkerKey, attempt int, ok bool) {
	prefix := strings.TrimRight(hubID, "/") + "/trajectories/v1/atif/"
	if !strings.HasPrefix(objectPath, prefix) {
		return "", MarkerKey{}, 0, false
	}
	rest := strings.TrimPrefix(objectPath, prefix)
	parts := strings.SplitN(rest, "/", 4)
	if len(parts) != 4 {
		return "", MarkerKey{}, 0, false
	}
	if !strings.HasPrefix(parts[0], "project=") ||
		!strings.HasPrefix(parts[1], "agent=") ||
		!strings.HasPrefix(parts[2], "run=") {
		return "", MarkerKey{}, 0, false
	}
	projectID := strings.TrimPrefix(parts[0], "project=")
	agentID := strings.TrimPrefix(parts[1], "agent=")
	runID := strings.TrimPrefix(parts[2], "run=")
	fileName := parts[3]
	if strings.Contains(fileName, "/") || !strings.HasSuffix(fileName, ".json") {
		return "", MarkerKey{}, 0, false
	}
	base := strings.TrimSuffix(fileName, ".json")
	switch {
	case strings.HasPrefix(base, "sessions.p"):
		pv, seq, valid := parsePVSeq(strings.TrimPrefix(base, "sessions.p"))
		if !valid {
			return "", MarkerKey{}, 0, false
		}
		return "sessions", MarkerKey{ProjectID: projectID, AgentID: agentID, RunID: runID, ParserVersion: pv, InventorySeq: seq}, 0, true
	case strings.HasPrefix(base, "failed.p"):
		pv, seq, valid := parsePVSeq(strings.TrimPrefix(base, "failed.p"))
		if !valid {
			return "", MarkerKey{}, 0, false
		}
		return "failed", MarkerKey{ProjectID: projectID, AgentID: agentID, RunID: runID, ParserVersion: pv, InventorySeq: seq}, 0, true
	case strings.HasPrefix(base, "attempt.p"):
		rem := strings.TrimPrefix(base, "attempt.p")
		nIdx := strings.LastIndex(rem, ".n")
		if nIdx <= 0 {
			return "", MarkerKey{}, 0, false
		}
		n, err := strconv.Atoi(rem[nIdx+2:])
		if err != nil || n <= 0 {
			return "", MarkerKey{}, 0, false
		}
		pv, seq, valid := parsePVSeq(rem[:nIdx])
		if !valid {
			return "", MarkerKey{}, 0, false
		}
		return "attempt", MarkerKey{ProjectID: projectID, AgentID: agentID, RunID: runID, ParserVersion: pv, InventorySeq: seq}, n, true
	default:
		return "", MarkerKey{}, 0, false
	}
}

func parsePVSeq(s string) (pv string, seq int, ok bool) {
	sIdx := strings.LastIndex(s, ".s")
	if sIdx <= 0 {
		return "", 0, false
	}
	pv = s[:sIdx]
	n, err := strconv.Atoi(s[sIdx+2:])
	if err != nil || n < 0 {
		return "", 0, false
	}
	return pv, n, true
}

// parseRawSegmentPath parses a canonical raw segment object path:
//
//	{hub_id}/trajectories/v1/raw/project={p}/agent={a}/run={r}/{harness}/{native_relative_path}/g{gen}-{byte_start:016d}.seg.gz
func parseRawSegmentPath(hubID, objectPath string) (ListedSegment, bool) {
	prefix := strings.TrimRight(hubID, "/") + "/trajectories/v1/raw/"
	if !strings.HasPrefix(objectPath, prefix) {
		return ListedSegment{}, false
	}
	rest := strings.TrimPrefix(objectPath, prefix)
	parts := strings.SplitN(rest, "/", 5)
	if len(parts) < 5 {
		return ListedSegment{}, false
	}
	if !strings.HasPrefix(parts[0], "project=") ||
		!strings.HasPrefix(parts[1], "agent=") ||
		!strings.HasPrefix(parts[2], "run=") {
		return ListedSegment{}, false
	}
	projectID := strings.TrimPrefix(parts[0], "project=")
	agentID := strings.TrimPrefix(parts[1], "agent=")
	runID := strings.TrimPrefix(parts[2], "run=")
	harness := parts[3]
	tail := parts[4]
	if !isSafePathToken(projectID) || !isSafePathToken(agentID) || !isSafePathToken(runID) || !isSafePathToken(harness) {
		return ListedSegment{}, false
	}

	slashIdx := strings.LastIndexByte(tail, '/')
	if slashIdx <= 0 || slashIdx == len(tail)-1 {
		return ListedSegment{}, false
	}
	relPath := tail[:slashIdx]
	fileName := tail[slashIdx+1:]
	if !strings.HasPrefix(fileName, "g") || !strings.HasSuffix(fileName, segmentSuffix) {
		return ListedSegment{}, false
	}
	genAndStart := strings.TrimSuffix(strings.TrimPrefix(fileName, "g"), segmentSuffix)
	dashIdx := strings.IndexByte(genAndStart, '-')
	if dashIdx <= 0 || dashIdx == len(genAndStart)-1 {
		return ListedSegment{}, false
	}
	gen, err := strconv.Atoi(genAndStart[:dashIdx])
	if err != nil || gen < 0 {
		return ListedSegment{}, false
	}
	byteStart, err := strconv.ParseInt(genAndStart[dashIdx+1:], 10, 64)
	if err != nil || byteStart < 0 {
		return ListedSegment{}, false
	}
	// Reject path traversal elements in native_relative_path.
	for _, elem := range strings.Split(relPath, "/") {
		if elem == "" || elem == "." || elem == ".." {
			return ListedSegment{}, false
		}
	}

	return ListedSegment{
		ProjectID:          projectID,
		AgentID:            agentID,
		RunID:              runID,
		Harness:            harness,
		NativeRelativePath: relPath,
		Generation:         gen,
		ByteStart:          byteStart,
		SegmentPath:        objectPath,
	}, true
}

func isSafePathToken(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, "/\\")
}

// parseRawObjectKey extracts (project_id, agent_id, run_id, harness) from a
// raw segment path for error reporting when full path parsing fails.
func parseRawObjectKey(objectPath string) (RunKey, string, bool) {
	const marker = "/trajectories/v1/raw/"
	idx := strings.Index(objectPath, marker)
	if idx < 0 {
		return RunKey{}, "", false
	}
	rest := objectPath[idx+len(marker):]
	parts := strings.SplitN(rest, "/", 5)
	if len(parts) < 4 {
		return RunKey{}, "", false
	}
	if !strings.HasPrefix(parts[0], "project=") ||
		!strings.HasPrefix(parts[1], "agent=") ||
		!strings.HasPrefix(parts[2], "run=") {
		return RunKey{}, "", false
	}
	key := RunKey{
		ProjectID: strings.TrimPrefix(parts[0], "project="),
		AgentID:   strings.TrimPrefix(parts[1], "agent="),
		RunID:     strings.TrimPrefix(parts[2], "run="),
	}
	if !isSafePathToken(key.ProjectID) || !isSafePathToken(key.AgentID) || !isSafePathToken(key.RunID) {
		return RunKey{}, "", false
	}
	return key, parts[3], true
}
