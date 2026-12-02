package pricing

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed snapshots/*.json
var embeddedSnapshotsFS embed.FS

var snapshotFilenamePattern = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})\.json$`)

// SnapshotEntry describes one checked-in immutable pricing snapshot file.
// Exported so downstream Terraform/BigQuery seed generators can iterate over
// ordered snapshots and derive effective_to via LEAD() over EffectiveDate.
type SnapshotEntry struct {
	EffectiveDate string
	EffectiveAt   time.Time
	Filename      string
	Snapshot      *Snapshot
	RawJSON       []byte
}

var (
	defaultSnapshotsOnce sync.Once
	defaultEntries       []SnapshotEntry
	defaultSnapshotsErr  error
)

// DefaultSnapshotEntries returns all embedded immutable snapshots ordered
// strictly ascending by EffectiveDate. Callers must treat the returned
// Snapshot pointers as read-only.
func DefaultSnapshotEntries() ([]SnapshotEntry, error) {
	defaultSnapshotsOnce.Do(func() {
		defaultEntries, defaultSnapshotsErr = LoadSnapshotsFromFS(embeddedSnapshotsFS, "snapshots")
	})
	if defaultSnapshotsErr != nil {
		return nil, defaultSnapshotsErr
	}
	out := make([]SnapshotEntry, len(defaultEntries))
	for i, e := range defaultEntries {
		rawCopy := make([]byte, len(e.RawJSON))
		copy(rawCopy, e.RawJSON)
		out[i] = SnapshotEntry{
			EffectiveDate: e.EffectiveDate,
			EffectiveAt:   e.EffectiveAt,
			Filename:      e.Filename,
			Snapshot:      e.Snapshot,
			RawJSON:       rawCopy,
		}
	}
	return out, nil
}

// DefaultSnapshots returns all embedded immutable snapshots ordered strictly
// ascending by EffectiveDate.
func DefaultSnapshots() ([]*Snapshot, error) {
	entries, err := DefaultSnapshotEntries()
	if err != nil {
		return nil, err
	}
	out := make([]*Snapshot, len(entries))
	for i, e := range entries {
		out[i] = e.Snapshot
	}
	return out, nil
}

// LoadSnapshotsFromFS loads and validates every <YYYY-MM-DD>.json file in dir,
// asserting that each filename date matches the in-file effective_date and that
// snapshot dates are strictly increasing.
func LoadSnapshotsFromFS(fsys fs.FS, dir string) ([]SnapshotEntry, error) {
	dirEntries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("pricing: read snapshots dir %q: %w", dir, err)
	}

	var entries []SnapshotEntry
	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		m := snapshotFilenamePattern.FindStringSubmatch(de.Name())
		if m == nil {
			return nil, fmt.Errorf("pricing: snapshot filename %q must match YYYY-MM-DD.json", de.Name())
		}
		fileDate := m[1]
		raw, err := fs.ReadFile(fsys, path.Join(dir, de.Name()))
		if err != nil {
			return nil, fmt.Errorf("pricing: read snapshot %q: %w", de.Name(), err)
		}
		snap, err := ParseSnapshot(raw)
		if err != nil {
			return nil, fmt.Errorf("pricing: parse snapshot %q: %w", de.Name(), err)
		}
		if snap.EffectiveDate != fileDate {
			return nil, fmt.Errorf("pricing: snapshot %q effective_date %q does not match filename date %q",
				de.Name(), snap.EffectiveDate, fileDate)
		}
		effAt, err := snap.EffectiveAt()
		if err != nil {
			return nil, err
		}
		entries = append(entries, SnapshotEntry{
			EffectiveDate: snap.EffectiveDate,
			EffectiveAt:   effAt,
			Filename:      de.Name(),
			Snapshot:      snap,
			RawJSON:       raw,
		})
	}

	if len(entries) == 0 {
		return nil, errors.New("pricing: no snapshot files found")
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].EffectiveDate < entries[j].EffectiveDate
	})

	snaps := make([]*Snapshot, len(entries))
	for i, e := range entries {
		snaps[i] = e.Snapshot
	}
	if err := validateSnapshotSequence(snaps); err != nil {
		return nil, err
	}
	return entries, nil
}
