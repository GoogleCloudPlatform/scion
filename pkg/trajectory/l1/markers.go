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

package l1

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// ATIFMarkerKind identifies a per-release marker filename under
// {hub_id}/trajectories/v1/atif/project={p}/agent={a}/run={r}/.
const (
	ATIFMarkerKindSessions = "sessions"
	ATIFMarkerKindFailed   = "failed"
	ATIFMarkerKindAttempt  = "attempt"
)

// ParsedATIFMarker holds the parsed identity of a completion, failed, or
// attempt marker object path.
type ParsedATIFMarker struct {
	Kind          string
	ProjectID     string
	AgentID       string
	RunID         string
	ParserVersion string
	InventorySeq  int
	Attempt       int
	ObjectPath    string
}

// ATIFAgentPrefix returns the storage prefix for all ATIF objects and markers
// belonging to one agent:
//
//	{hub_id}/trajectories/v1/atif/project={p}/agent={a}/
func ATIFAgentPrefix(hubID, projectID, agentID string) string {
	base := strings.TrimRight(hubID, "/")
	return fmt.Sprintf("%s/trajectories/v1/atif/project=%s/agent=%s/", base, projectID, agentID)
}

// ATIFRunPrefix returns the storage prefix for all ATIF objects and markers
// belonging to one run:
//
//	{hub_id}/trajectories/v1/atif/project={p}/agent={a}/run={r}/
func ATIFRunPrefix(hubID, projectID, agentID, runID string) string {
	base := strings.TrimRight(hubID, "/")
	return fmt.Sprintf("%s/trajectories/v1/atif/project=%s/agent=%s/run=%s/", base, projectID, agentID, runID)
}

// ParseATIFMarkerPath parses a storage object path under
// {hub_id}/trajectories/v1/atif/project={p}/agent={a}/run={r}/ into a
// ParsedATIFMarker when the filename matches one of:
//   - sessions.p{pv}.s{seq}.json
//   - failed.p{pv}.s{seq}.json
//   - attempt.p{pv}.s{seq}.n{attempt}.json
//
// Non-marker objects (such as *.atif.json.gz) and malformed names return ok=false.
func ParseATIFMarkerPath(hubID, objectPath string) (ParsedATIFMarker, bool) {
	prefix := strings.TrimRight(hubID, "/") + "/trajectories/v1/atif/"
	if !strings.HasPrefix(objectPath, prefix) {
		return ParsedATIFMarker{}, false
	}
	rest := strings.TrimPrefix(objectPath, prefix)
	parts := strings.SplitN(rest, "/", 4)
	if len(parts) != 4 {
		return ParsedATIFMarker{}, false
	}
	if !strings.HasPrefix(parts[0], "project=") ||
		!strings.HasPrefix(parts[1], "agent=") ||
		!strings.HasPrefix(parts[2], "run=") {
		return ParsedATIFMarker{}, false
	}
	projectID := strings.TrimPrefix(parts[0], "project=")
	agentID := strings.TrimPrefix(parts[1], "agent=")
	runID := strings.TrimPrefix(parts[2], "run=")
	if projectID == "" || agentID == "" || runID == "" {
		return ParsedATIFMarker{}, false
	}
	fileName := parts[3]
	if strings.Contains(fileName, "/") || !strings.HasSuffix(fileName, ".json") {
		return ParsedATIFMarker{}, false
	}
	base := strings.TrimSuffix(fileName, ".json")
	switch {
	case strings.HasPrefix(base, "sessions.p"):
		pv, seq, ok := parsePVSeq(strings.TrimPrefix(base, "sessions.p"))
		if !ok {
			return ParsedATIFMarker{}, false
		}
		return ParsedATIFMarker{
			Kind:          ATIFMarkerKindSessions,
			ProjectID:     projectID,
			AgentID:       agentID,
			RunID:         runID,
			ParserVersion: pv,
			InventorySeq:  seq,
			ObjectPath:    objectPath,
		}, true
	case strings.HasPrefix(base, "failed.p"):
		pv, seq, ok := parsePVSeq(strings.TrimPrefix(base, "failed.p"))
		if !ok {
			return ParsedATIFMarker{}, false
		}
		return ParsedATIFMarker{
			Kind:          ATIFMarkerKindFailed,
			ProjectID:     projectID,
			AgentID:       agentID,
			RunID:         runID,
			ParserVersion: pv,
			InventorySeq:  seq,
			ObjectPath:    objectPath,
		}, true
	case strings.HasPrefix(base, "attempt.p"):
		rem := strings.TrimPrefix(base, "attempt.p")
		nIdx := strings.LastIndex(rem, ".n")
		if nIdx <= 0 {
			return ParsedATIFMarker{}, false
		}
		n, err := strconv.Atoi(rem[nIdx+2:])
		if err != nil || n <= 0 {
			return ParsedATIFMarker{}, false
		}
		pv, seq, ok := parsePVSeq(rem[:nIdx])
		if !ok {
			return ParsedATIFMarker{}, false
		}
		return ParsedATIFMarker{
			Kind:          ATIFMarkerKindAttempt,
			ProjectID:     projectID,
			AgentID:       agentID,
			RunID:         runID,
			ParserVersion: pv,
			InventorySeq:  seq,
			Attempt:       n,
			ObjectPath:    objectPath,
		}, true
	default:
		return ParsedATIFMarker{}, false
	}
}

func parsePVSeq(s string) (pv string, seq int, ok bool) {
	sIdx := strings.LastIndex(s, ".s")
	if sIdx <= 0 {
		return "", 0, false
	}
	pv = s[:sIdx]
	if err := telemetrycontract.ValidateParserVersion(pv); err != nil {
		return "", 0, false
	}
	seqStr := s[sIdx+2:]
	n, err := strconv.Atoi(seqStr)
	if err != nil || n < 0 || strconv.Itoa(n) != seqStr {
		return "", 0, false
	}
	return pv, n, true
}

// CompareRelease compares two (parserVersion, inventorySeq) release tuples.
// Returns -1 if A < B, 0 if A == B, +1 if A > B.
//
// Parser versions have the shape "<prefix>-<num>" (e.g. "claude-1", "claude-10").
// They are compared by lexical <prefix>, then numeric <num> (so "claude-10" >
// "claude-2"), then inventorySeq.
func CompareRelease(pvA string, seqA int, pvB string, seqB int) int {
	prefA, numA, okA := splitParserVersion(pvA)
	prefB, numB, okB := splitParserVersion(pvB)
	if okA && okB {
		if prefA != prefB {
			if prefA < prefB {
				return -1
			}
			return 1
		}
		if numA != numB {
			if numA < numB {
				return -1
			}
			return 1
		}
	} else if pvA != pvB {
		if pvA < pvB {
			return -1
		}
		return 1
	}
	if seqA < seqB {
		return -1
	}
	if seqA > seqB {
		return 1
	}
	return 0
}

func splitParserVersion(pv string) (prefix string, num int, ok bool) {
	idx := strings.LastIndexByte(pv, '-')
	if idx <= 0 || idx == len(pv)-1 {
		return "", 0, false
	}
	n, err := strconv.Atoi(pv[idx+1:])
	if err != nil || n < 0 {
		return "", 0, false
	}
	return pv[:idx], n, true
}

// ValidateATIFBasename checks that basename is a single clean ATIF object
// filename (no path separators, traversal elements, NUL/control characters,
// and contains ".atif.").
func ValidateATIFBasename(basename string) error {
	if basename == "" {
		return fmt.Errorf("atif object basename is required")
	}
	if len(basename) > 256 {
		return fmt.Errorf("atif object basename exceeds maximum length")
	}
	if basename == "." || basename == ".." || strings.Contains(basename, "..") {
		return fmt.Errorf("atif object basename contains traversal sequence")
	}
	if strings.ContainsAny(basename, "/\\") {
		return fmt.Errorf("atif object basename must not contain path separators")
	}
	for i := 0; i < len(basename); i++ {
		b := basename[i]
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("atif object basename contains invalid control character")
		}
	}
	if !strings.Contains(basename, ".atif.") {
		return fmt.Errorf("atif object basename must be an ATIF object")
	}
	return nil
}

// ValidateATIFObjectPath verifies that objectPath is strictly contained within
// ATIFRunPrefix(hubID, projectID, agentID, runID) and names a single clean
// ATIF file, returning its validated basename.
func ValidateATIFObjectPath(hubID, projectID, agentID, runID, objectPath string) (string, error) {
	prefix := ATIFRunPrefix(hubID, projectID, agentID, runID)
	if !strings.HasPrefix(objectPath, prefix) {
		return "", fmt.Errorf("atif_object path escapes run prefix")
	}
	basename := strings.TrimPrefix(objectPath, prefix)
	if err := ValidateATIFBasename(basename); err != nil {
		return "", err
	}
	return basename, nil
}
