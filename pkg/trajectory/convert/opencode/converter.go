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

// Package opencode implements the whole-run, streaming, deterministic
// Track 2 L1 Go trajectory converter for OpenCode 2.x (@opencode/cli >= 2.5.0).
//
// Native source:
//   - Credential-safe allowlist_copy SQLite snapshots of
//     .local/share/opencode/opencode.db containing the 3 allowlisted tables
//     (session_v2, session_message, session_part).
//
// Isolation invariant (AC8): this package lives under pkg/trajectory/convert/
// and must never be imported by pkg/hub or pkg/runtimebroker.
package opencode

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

const (
	// HarnessName is the canonical Scion harness identifier for OpenCode.
	HarnessName = "opencode"

	// ParserVersionName is the built-in converter parser_version for OpenCode 2.x.
	ParserVersionName = "opencode-1"

	// fallbackSessionID is used only when a snapshot group fails all generations
	// or contains unsupported artifact kinds with no decoded sessions.
	fallbackSessionID = "opencode-snapshot"
)

var testedOpencodeVersionPatterns = []string{"2.*"}

func init() {
	convert.Register(New())
}

// Options configures optional converter limits (primarily for testing and fuzzing).
type Options struct {
	// MaxSnapshotBytes overrides defaultMaxSnapshotBytes (512 MiB).
	MaxSnapshotBytes int64
	// MaxWorkDirBytes overrides defaultMaxWorkDirBytes (2 GiB).
	MaxWorkDirBytes int64
}

// Converter implements convert.Converter for OpenCode 2.x.
type Converter struct {
	opts Options
}

// New returns a new OpenCode converter with default options.
func New() *Converter {
	return &Converter{}
}

// NewWithOptions returns a new OpenCode converter with custom options.
func NewWithOptions(opts Options) *Converter {
	return &Converter{opts: opts}
}

// Harness returns "opencode".
func (*Converter) Harness() string { return HarnessName }

// ParserVersion returns "opencode-1".
func (*Converter) ParserVersion() string { return ParserVersionName }

// ATIFSchemaVersion implements convert.Converter.
func (*Converter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }

type snapshotGroup struct {
	relPath string
	gens    []convert.File
}

type snapshotSink struct {
	em            *kit.Emitter
	emV2          *kit.EmitterV2
	seenActionIDs map[string]map[string]int
}

func (s *snapshotSink) isV2() bool { return s.emV2 != nil }

func (s *snapshotSink) sessions() *kit.SessionTracker {
	if s.emV2 != nil {
		return s.emV2.Sessions()
	}
	return s.em.Sessions()
}

func (s *snapshotSink) emitUsage(rec telemetrycontract.UsageRecordInput) error {
	if s.emV2 != nil {
		return s.emV2.EmitUsage(rec)
	}
	return s.em.EmitUsage(rec)
}

// uniqueActionID guarantees action_id uniqueness within a trajectory for ATIF-v2.0.
func (s *snapshotSink) uniqueActionID(sessionID, baseID string) string {
	if s.seenActionIDs == nil {
		s.seenActionIDs = make(map[string]map[string]int)
	}
	perSess := s.seenActionIDs[sessionID]
	if perSess == nil {
		perSess = make(map[string]int)
		s.seenActionIDs[sessionID] = perSess
	}
	n := perSess[baseID]
	perSess[baseID] = n + 1
	if n == 0 {
		return baseID
	}
	return kit.CapIdentifier(fmt.Sprintf("%s#%d", baseID, n+1), kit.DefaultMaxIdentifierBytes)
}

// Convert transforms a run's OpenCode 2.x allowlist_copy SQLite snapshots into
// canonical Track 2 L1 usage_record, atif_step, and session_meta records.
func (c *Converter) Convert(ctx context.Context, in convert.Input, emit func(convert.Record) error) error {
	em, err := kit.NewEmitter(kit.Config{
		Harness:       HarnessName,
		ParserVersion: ParserVersionName,
		AgentName:     HarnessName,
		WorkDir:       in.WorkDir,
	}, emit)
	if err != nil {
		return err
	}

	sink := &snapshotSink{em: em}
	agentVersion, err := runConvertSnapshots(ctx, in, c.opts, sink)
	if err != nil {
		return err
	}
	return em.EmitAllSessionMeta(agentVersion, nil)
}

func runConvertSnapshots(ctx context.Context, in convert.Input, opts Options, sink *snapshotSink) (string, error) {
	sorted := kit.SortFiles(in.Files)

	groupIdx := make(map[string]int)
	var groups []snapshotGroup
	var unsupported []convert.File

	for _, f := range sorted {
		kind := strings.TrimSpace(f.Kind)
		if kind == "" || kind == telemetrycontract.TrajectoryArtifactKindSnapshot {
			if idx, ok := groupIdx[f.NativeRelativePath]; ok {
				groups[idx].gens = append(groups[idx].gens, f)
			} else {
				groupIdx[f.NativeRelativePath] = len(groups)
				groups = append(groups, snapshotGroup{
					relPath: f.NativeRelativePath,
					gens:    []convert.File{f},
				})
			}
		} else {
			unsupported = append(unsupported, f)
		}
	}

	// Ensure each snapshot group's generations are strictly descending
	// (newest-first), including when File.Kind was omitted.
	for i := range groups {
		sort.SliceStable(groups[i].gens, func(a, b int) bool {
			return groups[i].gens[a].Generation > groups[i].gens[b].Generation
		})
	}

	for _, f := range unsupported {
		sess := sink.sessions().Ensure(fallbackSessionID, f.NativeRelativePath, false, "", "")
		sess.RecordParseError(fmt.Sprintf("unsupported artifact kind %q for %s", f.Kind, path.Base(f.NativeRelativePath)))
	}

	remainingWorkDirBytes := opts.MaxWorkDirBytes
	if remainingWorkDirBytes <= 0 {
		remainingWorkDirBytes = defaultMaxWorkDirBytes
	}
	maxSnapshotBytes := opts.MaxSnapshotBytes
	if maxSnapshotBytes <= 0 {
		maxSnapshotBytes = defaultMaxSnapshotBytes
	}

	var firstDBVersion string

	for _, grp := range groups {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		stableName := path.Base(grp.relPath)
		if stableName == "" || stableName == "." || stableName == "/" {
			stableName = "opencode.db"
		}

		var pendingErrors []string
		decoded := false

		for _, f := range grp.gens {
			if err := ctx.Err(); err != nil {
				return "", err
			}

			mat, err := materializeSnapshot(
				ctx,
				f.Reader,
				f.SnapshotMethod,
				f.Size,
				grp.relPath,
				in.WorkDir,
				maxSnapshotBytes,
				&remainingWorkDirBytes,
			)
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				pendingErrors = append(pendingErrors, fmt.Sprintf("gen %d: %s", f.Generation, sanitizeSnapshotError(err.Error(), "", in.WorkDir, stableName)))
				continue
			}

			db, err := openAndValidateSQLite(ctx, mat.DBPath)
			if err != nil {
				dbPath := mat.DBPath
				mat.Close()
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				pendingErrors = append(pendingErrors, fmt.Sprintf("gen %d: %s", f.Generation, sanitizeSnapshotError(err.Error(), dbPath, in.WorkDir, stableName)))
				continue
			}

			var emittedAny bool
			decodeErr := decodeSnapshotDB(ctx, db, grp.relPath, in.HarnessVersion, sink, &pendingErrors, &firstDBVersion, &emittedAny)
			dbPath := mat.DBPath
			_ = db.Close()
			mat.Close()

			if decodeErr != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				var fatalEmit *fatalEmitError
				if isFatalEmitError(decodeErr, &fatalEmit) {
					return "", fatalEmit.err
				}
				// Record sanitized parse error. Only fall back to an older
				// generation if this generation has not already emitted records
				// (avoiding duplicate ATIF steps from a partial stream).
				pendingErrors = append(pendingErrors, fmt.Sprintf("gen %d: %s", f.Generation, sanitizeSnapshotError(decodeErr.Error(), dbPath, in.WorkDir, stableName)))
				if emittedAny {
					decoded = true
					break
				}
				continue
			}

			decoded = true
			break
		}

		// Attach any remaining generation errors (e.g. all generations failed,
		// or valid DB had zero sessions) to a deterministic fallback session.
		if len(pendingErrors) > 0 || !decoded {
			sess := sink.sessions().Ensure(fallbackSessionID, grp.relPath, false, "", "")
			for _, msg := range pendingErrors {
				sess.RecordParseError(msg)
			}
		}
	}

	agentVersion := kit.CapIdentifier(
		kit.FirstNonEmpty(strings.TrimSpace(in.HarnessVersion), firstDBVersion),
		kit.DefaultMaxIdentifierBytes,
	)
	return agentVersion, nil
}
