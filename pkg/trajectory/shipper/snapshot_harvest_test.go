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

//go:build unix

package shipper

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

type rawCopyFakeUploader struct {
	shipped []Segment
}

func (u *rawCopyFakeUploader) Ship(_ context.Context, seg Segment) (ShipResult, error) {
	u.shipped = append(u.shipped, seg)
	return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-rawcopy"}, nil
}

func untarRawCopy(t *testing.T, data []byte) (map[string][]byte, []*tar.Header) {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(data))
	members := make(map[string][]byte)
	var headers []*tar.Header
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar member %s: %v", hdr.Name, err)
		}
		if _, dup := members[hdr.Name]; dup {
			t.Fatalf("duplicate tar member %q", hdr.Name)
		}
		hdrCopy := *hdr
		headers = append(headers, &hdrCopy)
		members[hdr.Name] = body
	}
	return members, headers
}

func gunzipSegments(t *testing.T, segs []Segment) []byte {
	t.Helper()
	var out bytes.Buffer
	var expectedOffset int64
	for _, seg := range segs {
		if seg.ByteStart != expectedOffset {
			t.Fatalf("non-contiguous segment: byte_start=%d want %d", seg.ByteStart, expectedOffset)
		}
		gr, err := gzip.NewReader(bytes.NewReader(seg.Compressed))
		if err != nil {
			t.Fatalf("gzip.NewReader: %v", err)
		}
		raw, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			t.Fatalf("gunzip: %v", err)
		}
		out.Write(raw)
		expectedOffset = seg.ByteEnd
	}
	return out.Bytes()
}

func testRawCopyHarvestSpec() *HarnessSpec {
	return &HarnessSpec{
		Name: "test-rawcopy",
		Rules: []ArtifactRule{
			{Root: ".test/db", Suffix: ".db", Kind: ArtifactKindSnapshot},
			{Root: ".test/export", Suffix: ".bin", Kind: ArtifactKindExport, ExportCommand: []string{"/bin/false", "{out}"}},
			{Root: ".test/logs", Suffix: ".jsonl", Kind: ArtifactKindJSONLAppend},
		},
	}
}

func TestBuildRawCopyTar_DeterministicAndExactMembers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "store.db")
	walPath := filepath.Join(dir, "store.db-wal")
	dbBytes := bytes.Repeat([]byte("SQLITE-DB-PAYLOAD-"), 120)
	walBytes := bytes.Repeat([]byte("WAL-FRAME-DATA-"), 80)
	if err := os.WriteFile(dbPath, dbBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(walPath, walBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	buildOnce := func(hasWAL bool) ([]byte, string) {
		dbf, err := os.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = dbf.Close() }()
		var walf *os.File
		var walSize int64
		if hasWAL {
			walf, err = os.Open(walPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = walf.Close() }()
			walSize = int64(len(walBytes))
		}
		tf, tpath, tsize, tsha, err := buildRawCopyTar(ctx, dbf, int64(len(dbBytes)), walf, walSize, hasWAL)
		if err != nil {
			t.Fatalf("buildRawCopyTar(hasWAL=%v): %v", hasWAL, err)
		}
		defer func() {
			_ = tf.Close()
			_ = os.Remove(tpath)
		}()
		raw, err := io.ReadAll(tf)
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(raw)) != tsize {
			t.Fatalf("tar size mismatch: len=%d reported=%d", len(raw), tsize)
		}
		if wantSize := rawCopyTarSize(int64(len(dbBytes)), walSize, hasWAL); tsize != wantSize {
			t.Fatalf("rawCopyTarSize=%d actual=%d", wantSize, tsize)
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != tsha {
			t.Fatalf("sha256 mismatch: got %s", tsha)
		}
		return raw, tsha
	}

	// Deterministic across repeated builds with WAL.
	tar1, sha1 := buildOnce(true)
	tar2, sha2 := buildOnce(true)
	if sha1 != sha2 || !bytes.Equal(tar1, tar2) {
		t.Fatalf("raw_copy_tar is not deterministic: sha1=%s sha2=%s", sha1, sha2)
	}
	members, hdrs := untarRawCopy(t, tar1)
	if len(hdrs) != 2 || hdrs[0].Name != "db" || hdrs[1].Name != "wal" {
		t.Fatalf("unexpected tar members: %+v", hdrs)
	}
	for _, h := range hdrs {
		if h.Format != tar.FormatUSTAR {
			t.Errorf("member %s format = %v, want FormatUSTAR", h.Name, h.Format)
		}
		if h.Mode != 0o600 || h.Uid != 0 || h.Gid != 0 || !h.ModTime.Equal(time.Unix(0, 0).UTC()) {
			t.Errorf("member %s non-deterministic metadata: mode=%o uid=%d gid=%d mtime=%v",
				h.Name, h.Mode, h.Uid, h.Gid, h.ModTime)
		}
	}
	if !bytes.Equal(members["db"], dbBytes) || !bytes.Equal(members["wal"], walBytes) {
		t.Fatalf("untarred payloads do not match source bytes")
	}

	// Absent WAL produces "db" member only.
	tarNoWAL, _ := buildOnce(false)
	membersNoWAL, hdrsNoWAL := untarRawCopy(t, tarNoWAL)
	if len(hdrsNoWAL) != 1 || hdrsNoWAL[0].Name != "db" {
		t.Fatalf("expected only 'db' member when WAL absent, got %+v", hdrsNoWAL)
	}
	if !bytes.Equal(membersNoWAL["db"], dbBytes) {
		t.Fatalf("untarred db payload mismatch without WAL")
	}
}

func TestShipper_HarvestMode_RawCopyTar_ShipsChangedAndSkipsUnchanged(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	spec := testRawCopyHarvestSpec()

	dbRel := ".test/db/store.db"
	dbPath := filepath.Join(home, filepath.FromSlash(dbRel))
	walPath := dbPath + "-wal"
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Seed baseline state with no pre-existing files so store.db is post-baseline.
	up := &rawCopyFakeUploader{}
	now := time.Date(2026, 11, 29, 23, 0, 0, 0, time.UTC)
	inContainer, err := New(Config{
		HomeDir:  home,
		RunID:    "run-s4-1",
		Spec:     spec,
		Uploader: up,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inContainer.Baseline(ctx); err != nil {
		t.Fatal(err)
	}

	// Write DB + WAL and simulate a prior committed in-container snapshot (gen 0).
	dbV1 := bytes.Repeat([]byte("db-v1-"), 100)
	if err := os.WriteFile(dbPath, dbV1, 0o600); err != nil {
		t.Fatal(err)
	}
	fiV1, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	st, ok, err := LoadState(home)
	if err != nil || !ok {
		t.Fatalf("LoadState: ok=%v err=%v", ok, err)
	}
	committedAt := now
	st.Artifacts[dbRel] = &ArtifactState{
		NativeRelativePath:    dbRel,
		ArtifactKind:          ArtifactKindSnapshot,
		Generation:            0,
		RawCommittedOffset:    int64(len(dbV1)),
		SnapshotSHA256:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SnapshotSize:          int64(len(dbV1)),
		SnapshotCommittedAt:   &committedAt,
		SnapshotSourceSize:    fiV1.Size(),
		SnapshotSourceMtimeNS: fiV1.ModTime().UnixNano(),
		SnapshotHasWAL:        false,
	}
	if err := SaveState(home, st); err != nil {
		t.Fatal(err)
	}

	// 1. Unchanged fingerprint -> broker HarvestMode ships nothing.
	harvestUp := &rawCopyFakeUploader{}
	harvester, err := New(Config{
		HomeDir:          home,
		RunID:            "run-s4-1",
		Spec:             spec,
		HarvestMode:      true,
		NoCreateStateDir: true,
		MaxSegmentBytes:  1024, // force multi-chunk tar
		MaxRoundBytes:    1 << 20,
		Uploader:         harvestUp,
		Now:              func() time.Time { return now.Add(time.Minute) },
	})
	if err != nil {
		t.Fatal(err)
	}
	res0, err := harvester.RunRound(ctx, RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"})
	if err != nil {
		t.Fatalf("RunRound unchanged: %v", err)
	}
	if res0.SegmentsShipped != 0 || len(harvestUp.shipped) != 0 {
		t.Fatalf("expected 0 segments for unchanged snapshot, got shipped=%d", res0.SegmentsShipped)
	}

	// 2. Modify DB and add WAL -> broker HarvestMode ships gen 1 as raw_copy_tar.
	dbV2 := bytes.Repeat([]byte("db-v2-changed-"), 200)
	walV2 := bytes.Repeat([]byte("wal-v2-tail-"), 150)
	if err := os.WriteFile(dbPath, dbV2, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(walPath, walV2, 0o600); err != nil {
		t.Fatal(err)
	}

	res1, err := harvester.RunRound(ctx, RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"})
	if err != nil {
		t.Fatalf("RunRound changed: %v", err)
	}
	if len(res1.ArtifactErrors) != 0 {
		t.Fatalf("unexpected artifact errors: %v", res1.ArtifactErrors)
	}
	if res1.SegmentsShipped < 2 {
		t.Fatalf("expected multi-chunk raw_copy_tar (>1 segment), got %d", res1.SegmentsShipped)
	}

	// Verify no temp files were created inside <home>/.scion/trajectory-shipper/tmp/.
	tmpDir := filepath.Join(home, ".scion", "trajectory-shipper", "tmp")
	if _, serr := os.Stat(tmpDir); !os.IsNotExist(serr) {
		t.Fatalf("broker harvest must never create tmp/ inside agent home, got err=%v", serr)
	}

	// Verify every segment carries gen 1, artifact_kind=snapshot, snapshot_method=raw_copy_tar,
	// artifact_size, artifact_sha256, and reassembles to exact db + wal tar.
	tarRaw := gunzipSegments(t, harvestUp.shipped)
	wantSum := sha256.Sum256(tarRaw)
	wantSHA := hex.EncodeToString(wantSum[:])
	for i, seg := range harvestUp.shipped {
		if seg.Generation != 1 {
			t.Errorf("seg[%d].Generation = %d, want 1", i, seg.Generation)
		}
		if seg.ArtifactKind != ArtifactKindSnapshot {
			t.Errorf("seg[%d].ArtifactKind = %q, want snapshot", i, seg.ArtifactKind)
		}
		if seg.SnapshotMethod != SnapshotMethodRawCopyTar {
			t.Errorf("seg[%d].SnapshotMethod = %q, want %q", i, seg.SnapshotMethod, SnapshotMethodRawCopyTar)
		}
		if seg.ArtifactSize == nil || *seg.ArtifactSize != int64(len(tarRaw)) {
			t.Errorf("seg[%d].ArtifactSize = %v, want %d", i, seg.ArtifactSize, len(tarRaw))
		}
		if seg.ArtifactSHA256 != wantSHA {
			t.Errorf("seg[%d].ArtifactSHA256 = %q, want %q", i, seg.ArtifactSHA256, wantSHA)
		}
		if seg.IncompleteTail {
			t.Errorf("seg[%d].IncompleteTail = true, want false", i)
		}
	}
	members, _ := untarRawCopy(t, tarRaw)
	if !bytes.Equal(members["db"], dbV2) || !bytes.Equal(members["wal"], walV2) {
		t.Fatalf("reassembled raw_copy_tar members mismatch")
	}

	// 3. Re-running HarvestMode without further DB changes ships nothing.
	harvestUp.shipped = nil
	res2, err := harvester.RunRound(ctx, RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"})
	if err != nil {
		t.Fatalf("RunRound second pass: %v", err)
	}
	if res2.SegmentsShipped != 0 || len(harvestUp.shipped) != 0 {
		t.Fatalf("expected 0 segments on second unchanged harvest, got %d", res2.SegmentsShipped)
	}
}

func TestShipper_HarvestMode_RawCopyTar_SkipsGapInProgressExportAndUntracked(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	spec := testRawCopyHarvestSpec()

	for _, rel := range []string{
		".test/db/gapped.db",
		".test/db/inprog.db",
		".test/db/untracked.db",
		".test/export/out.bin",
	} {
		p := filepath.Join(home, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("sensitive-or-active-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	base, err := New(Config{HomeDir: home, RunID: "run-s4-2", Spec: spec, Uploader: &rawCopyFakeUploader{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.Baseline(ctx); err != nil {
		t.Fatal(err)
	}

	// Create an in-container temp file for inprog.db to verify it is left untouched.
	tmpDir := filepath.Join(home, ".scion", "trajectory-shipper", "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inProgTmp := filepath.Join(tmpDir, "snap-active.db")
	if err := os.WriteFile(inProgTmp, []byte("in-progress-vacuum"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	st, ok, err := LoadState(home)
	if err != nil || !ok {
		t.Fatalf("LoadState: ok=%v err=%v", ok, err)
	}
	st.Artifacts = map[string]*ArtifactState{
		".test/db/gapped.db": {
			NativeRelativePath:    ".test/db/gapped.db",
			ArtifactKind:          ArtifactKindSnapshot,
			SnapshotGap:           SnapshotGapPreBaselineContent,
			SnapshotGapRecordedAt: &now,
		},
		".test/db/inprog.db": {
			NativeRelativePath: ".test/db/inprog.db",
			ArtifactKind:       ArtifactKindSnapshot,
			SnapshotInProgress: &InProgressSnapshot{
				TempName:       "snap-active.db",
				ArtifactSize:   18,
				ArtifactSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
				SnapshotMethod: SnapshotMethodVacuumInto,
			},
		},
		".test/export/out.bin": {
			NativeRelativePath: ".test/export/out.bin",
			ArtifactKind:       ArtifactKindExport,
		},
	}
	if err := SaveState(home, st); err != nil {
		t.Fatal(err)
	}

	up := &rawCopyFakeUploader{}
	harvester, err := New(Config{
		HomeDir:          home,
		RunID:            "run-s4-2",
		Spec:             spec,
		HarvestMode:      true,
		NoCreateStateDir: true,
		Uploader:         up,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := harvester.RunRound(ctx, RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"})
	if err != nil {
		t.Fatalf("RunRound: %v", err)
	}
	if res.SegmentsShipped != 0 || len(up.shipped) != 0 {
		t.Fatalf("expected 0 shipped segments, got %d", res.SegmentsShipped)
	}

	// Verify in-progress state and temp file are completely untouched.
	stAfter, ok, err := LoadState(home)
	if err != nil || !ok {
		t.Fatalf("LoadState after: ok=%v err=%v", ok, err)
	}
	if stAfter.Artifacts[".test/db/inprog.db"].SnapshotInProgress == nil {
		t.Fatalf("SnapshotInProgress was cleared by HarvestMode")
	}
	if _, err := os.Stat(inProgTmp); err != nil {
		t.Fatalf("in-container temp file was removed by HarvestMode: %v", err)
	}
	if stAfter.Artifacts[".test/db/gapped.db"].SnapshotGap != SnapshotGapPreBaselineContent {
		t.Fatalf("SnapshotGap was mutated by HarvestMode")
	}
	if _, tracked := stAfter.Artifacts[".test/db/untracked.db"]; tracked {
		t.Fatalf("untracked snapshot was added by HarvestMode")
	}
}

func TestShipper_HarvestMode_RawCopyTar_RefusesHostileDBAndWAL(t *testing.T) {
	ctx := context.Background()
	spec := testRawCopyHarvestSpec()
	dbRel := ".test/db/store.db"

	setupTracked := func(t *testing.T) (string, *rawCopyFakeUploader, *Shipper) {
		t.Helper()
		home := t.TempDir()
		dbDir := filepath.Join(home, ".test", "db")
		if err := os.MkdirAll(dbDir, 0o755); err != nil {
			t.Fatal(err)
		}
		base, err := New(Config{HomeDir: home, RunID: "run-hostile", Spec: spec, Uploader: &rawCopyFakeUploader{}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := base.Baseline(ctx); err != nil {
			t.Fatal(err)
		}
		st, ok, err := LoadState(home)
		if err != nil || !ok {
			t.Fatalf("LoadState: ok=%v err=%v", ok, err)
		}
		st.Artifacts[dbRel] = &ArtifactState{
			NativeRelativePath: dbRel,
			ArtifactKind:       ArtifactKindSnapshot,
		}
		if err := SaveState(home, st); err != nil {
			t.Fatal(err)
		}
		up := &rawCopyFakeUploader{}
		sh, err := New(Config{
			HomeDir:          home,
			RunID:            "run-hostile",
			Spec:             spec,
			HarvestMode:      true,
			NoCreateStateDir: true,
			Uploader:         up,
		})
		if err != nil {
			t.Fatal(err)
		}
		return home, up, sh
	}

	t.Run("symlinked_db_refused", func(t *testing.T) {
		home, up, sh := setupTracked(t)
		outside := filepath.Join(t.TempDir(), "secret.db")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(home, filepath.FromSlash(dbRel))); err != nil {
			t.Fatal(err)
		}
		res, err := sh.RunRound(ctx, RoundOptions{Final: true})
		if err != nil {
			t.Fatalf("RunRound: %v", err)
		}
		if len(up.shipped) != 0 || res.ArtifactErrors[dbRel] == nil {
			t.Fatalf("expected symlinked db refused, shipped=%d errs=%v", len(up.shipped), res.ArtifactErrors)
		}
	})

	t.Run("symlinked_wal_refuses_entire_snapshot", func(t *testing.T) {
		home, up, sh := setupTracked(t)
		dbPath := filepath.Join(home, filepath.FromSlash(dbRel))
		if err := os.WriteFile(dbPath, []byte("valid-db"), 0o600); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "secret-wal")
		if err := os.WriteFile(outside, []byte("secret-wal"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, dbPath+"-wal"); err != nil {
			t.Fatal(err)
		}
		res, err := sh.RunRound(ctx, RoundOptions{Final: true})
		if err != nil {
			t.Fatalf("RunRound: %v", err)
		}
		if len(up.shipped) != 0 || res.ArtifactErrors[dbRel] == nil {
			t.Fatalf("expected symlinked wal to refuse snapshot, shipped=%d errs=%v", len(up.shipped), res.ArtifactErrors)
		}
	})

	t.Run("fifo_db_refused", func(t *testing.T) {
		home, up, sh := setupTracked(t)
		dbPath := filepath.Join(home, filepath.FromSlash(dbRel))
		if err := syscall.Mkfifo(dbPath, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		res, err := sh.RunRound(ctx, RoundOptions{Final: true})
		if err != nil {
			t.Fatalf("RunRound: %v", err)
		}
		if len(up.shipped) != 0 || res.ArtifactErrors[dbRel] == nil {
			t.Fatalf("expected FIFO db refused, shipped=%d errs=%v", len(up.shipped), res.ArtifactErrors)
		}
	})

	t.Run("fifo_wal_refuses_entire_snapshot", func(t *testing.T) {
		home, up, sh := setupTracked(t)
		dbPath := filepath.Join(home, filepath.FromSlash(dbRel))
		if err := os.WriteFile(dbPath, []byte("valid-db"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(dbPath+"-wal", 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		res, err := sh.RunRound(ctx, RoundOptions{Final: true})
		if err != nil {
			t.Fatalf("RunRound: %v", err)
		}
		if len(up.shipped) != 0 || res.ArtifactErrors[dbRel] == nil {
			t.Fatalf("expected FIFO wal to refuse snapshot, shipped=%d errs=%v", len(up.shipped), res.ArtifactErrors)
		}
	})

	t.Run("hardlinked_db_and_wal_refused_as_root", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("root-only hardlink nlink>1 check")
		}
		for _, targetWAL := range []bool{false, true} {
			home, up, sh := setupTracked(t)
			dbPath := filepath.Join(home, filepath.FromSlash(dbRel))
			linkTarget := filepath.Join(home, ".test", "db", "other-link")
			if targetWAL {
				if err := os.WriteFile(dbPath, []byte("valid-db"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dbPath+"-wal", []byte("wal-bytes"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(dbPath+"-wal", linkTarget); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(dbPath, []byte("db-bytes"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(dbPath, linkTarget); err != nil {
					t.Fatal(err)
				}
			}
			res, err := sh.RunRound(ctx, RoundOptions{Final: true})
			if err != nil {
				t.Fatalf("RunRound(targetWAL=%v): %v", targetWAL, err)
			}
			if len(up.shipped) != 0 || res.ArtifactErrors[dbRel] == nil {
				t.Fatalf("expected hardlinked (wal=%v) refused as root, shipped=%d errs=%v",
					targetWAL, len(up.shipped), res.ArtifactErrors)
			}
		}
	})
}

func TestShipper_HarvestMode_RawCopyTar_EnforcesRunCap(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	spec := testRawCopyHarvestSpec()
	dbRel := ".test/db/store.db"
	dbPath := filepath.Join(home, filepath.FromSlash(dbRel))
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}

	base, err := New(Config{HomeDir: home, RunID: "run-caps", Spec: spec, Uploader: &rawCopyFakeUploader{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.Baseline(ctx); err != nil {
		t.Fatal(err)
	}
	st, ok, err := LoadState(home)
	if err != nil || !ok {
		t.Fatalf("LoadState: ok=%v err=%v", ok, err)
	}
	st.Artifacts[dbRel] = &ArtifactState{
		NativeRelativePath: dbRel,
		ArtifactKind:       ArtifactKindSnapshot,
	}
	if err := SaveState(home, st); err != nil {
		t.Fatal(err)
	}

	// Write 8 KiB DB; set MaxRunBytes to 4 KiB -> refused with ErrSnapshotCapExceeded.
	if err := os.WriteFile(dbPath, bytes.Repeat([]byte("x"), 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	up := &rawCopyFakeUploader{}
	capped, err := New(Config{
		HomeDir:          home,
		RunID:            "run-caps",
		Spec:             spec,
		HarvestMode:      true,
		NoCreateStateDir: true,
		MaxSegmentBytes:  telemetrycontract.BrokerProxiedUploadMaxRawBytes,
		MaxRoundBytes:    1 << 20,
		MaxRunBytes:      4096,
		Uploader:         up,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := capped.RunRound(ctx, RoundOptions{Final: true})
	if err != nil {
		t.Fatalf("RunRound capped: %v", err)
	}
	if len(up.shipped) != 0 || res.ArtifactErrors[dbRel] == nil {
		t.Fatalf("expected run cap refusal, shipped=%d errs=%v", len(up.shipped), res.ArtifactErrors)
	}
}

func TestShipper_HarvestMode_SkipHarvestSnapshots_ShipsJSONLOnly(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	spec := testRawCopyHarvestSpec()

	dbRel := ".test/db/store.db"
	logRel := ".test/logs/session.jsonl"
	dbPath := filepath.Join(home, filepath.FromSlash(dbRel))
	logPath := filepath.Join(home, filepath.FromSlash(logRel))
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}

	base, err := New(Config{HomeDir: home, RunID: "run-skip-snap", Spec: spec, Uploader: &rawCopyFakeUploader{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.Baseline(ctx); err != nil {
		t.Fatal(err)
	}

	// Write both an eligible changed snapshot DB and a tracked JSONL log.
	if err := os.WriteFile(dbPath, []byte("live-db-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("{\"msg\":\"jsonl-still-ships\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, ok, err := LoadState(home)
	if err != nil || !ok {
		t.Fatalf("LoadState: ok=%v err=%v", ok, err)
	}
	st.Artifacts[dbRel] = &ArtifactState{
		NativeRelativePath: dbRel,
		ArtifactKind:       ArtifactKindSnapshot,
	}
	st.Artifacts[logRel] = &ArtifactState{
		NativeRelativePath: logRel,
		ArtifactKind:       ArtifactKindJSONLAppend,
	}
	if err := SaveState(home, st); err != nil {
		t.Fatal(err)
	}

	up := &rawCopyFakeUploader{}
	harvester, err := New(Config{
		HomeDir:              home,
		RunID:                "run-skip-snap",
		Spec:                 spec,
		HarvestMode:          true,
		SkipHarvestSnapshots: true,
		NoCreateStateDir:     true,
		Uploader:             up,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := harvester.RunRound(ctx, RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"})
	if err != nil {
		t.Fatalf("RunRound: %v", err)
	}
	if len(res.ArtifactErrors) != 0 {
		t.Fatalf("unexpected artifact errors: %v", res.ArtifactErrors)
	}
	if len(up.shipped) != 1 {
		t.Fatalf("expected exactly 1 shipped segment (JSONL only), got %d: %+v", len(up.shipped), up.shipped)
	}
	if up.shipped[0].NativeRelativePath != logRel || up.shipped[0].ArtifactKind != ArtifactKindJSONLAppend {
		t.Fatalf("unexpected shipped segment: path=%q kind=%q", up.shipped[0].NativeRelativePath, up.shipped[0].ArtifactKind)
	}
}

func TestShipper_HarvestMode_SkipsTableFilteredSnapshotsFailClosed(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()

	dbRel := ".local/share/opencode/opencode.db"
	dbPath := filepath.Join(home, filepath.FromSlash(dbRel))
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPath, []byte("CANARY_RAW_HARVEST_MUST_NOT_SHIP"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Track opencode.db in state.json as a non-gapped, non-in-progress snapshot.
	base, err := New(Config{HomeDir: home, RunID: "run-oc-harvest", Harness: "opencode", Uploader: &rawCopyFakeUploader{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.Baseline(ctx); err != nil {
		t.Fatal(err)
	}
	st, ok, err := LoadState(home)
	if err != nil || !ok {
		t.Fatalf("LoadState: ok=%v err=%v", ok, err)
	}
	st.Artifacts[dbRel] = &ArtifactState{
		NativeRelativePath: dbRel,
		ArtifactKind:       ArtifactKindSnapshot,
	}
	if err := SaveState(home, st); err != nil {
		t.Fatal(err)
	}

	// 1. RunRound in HarvestMode (even with SkipHarvestSnapshots=false) must skip
	//    opencode.db because its rule has AllowedTables.
	up := &rawCopyFakeUploader{}
	harvester, err := New(Config{
		HomeDir:              home,
		RunID:                "run-oc-harvest",
		Harness:              "opencode",
		HarvestMode:          true,
		SkipHarvestSnapshots: false,
		NoCreateStateDir:     true,
		Uploader:             up,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := harvester.RunRound(ctx, RoundOptions{Final: true, Reason: "broker_harvest_pre_delete"})
	if err != nil {
		t.Fatalf("RunRound: %v", err)
	}
	if len(res.ArtifactErrors) != 0 {
		t.Fatalf("unexpected artifact errors: %v", res.ArtifactErrors)
	}
	if len(up.shipped) != 0 {
		t.Fatalf("expected 0 shipped segments for table-filtered opencode.db in HarvestMode, got %d", len(up.shipped))
	}

	// 2. Defense in depth: calling shipHarvestSnapshotLocked directly with a
	//    manually constructed DiscoveredArtifact (even with AllowedTables omitted)
	//    must still refuse to ship by re-checking matchArtifactRule.
	budget := int64(1 << 20)
	directRes := &RoundResult{ArtifactErrors: make(map[string]error)}
	stop, fatalErr := harvester.shipHarvestSnapshotLocked(
		ctx,
		home,
		st,
		DiscoveredArtifact{
			NativeRelativePath: dbRel,
			Kind:               ArtifactKindSnapshot,
		},
		telemetrycontract.BrokerProxiedUploadMaxRawBytes,
		1<<20,
		&budget,
		directRes,
	)
	if stop || fatalErr != nil {
		t.Fatalf("shipHarvestSnapshotLocked direct: stop=%v err=%v", stop, fatalErr)
	}
	if len(up.shipped) != 0 {
		t.Fatalf("direct shipHarvestSnapshotLocked must fail closed for table-filtered rule, got %d segments", len(up.shipped))
	}
}

func TestShipper_HarvestMode_AntigravitySchemaValidation(t *testing.T) {
	const (
		convUUID1 = "8b810649-6799-4a39-80eb-136c0a95b575"
		convUUID2 = "c7056d3a-2c69-451f-8fb8-3403aeccac62"
	)

	t.Run("matching_db_with_wal_harvested", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		ctx := context.Background()
		home := t.TempDir()
		rel := ".gemini/antigravity-cli/conversations/" + convUUID1 + ".db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))

		now := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
		inUp := &rawCopyFakeUploader{}
		inShipper, err := New(Config{
			HomeDir:          home,
			RunID:            "run-agy-harvest-ok",
			Harness:          "antigravity",
			Uploader:         inUp,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inShipper.Baseline(ctx); err != nil {
			t.Fatal(err)
		}

		createPinnedAntigravityTestDB(t, dbPath, true)
		if _, err := inShipper.RunRound(ctx, RoundOptions{Reason: ReasonPeriodic}); err != nil {
			t.Fatalf("initial in-container RunRound: %v", err)
		}
		if len(inUp.shipped) == 0 {
			t.Fatalf("expected initial in-container snapshot to ship")
		}

		// Write an uncheckpointed valid row into the WAL while keeping the
		// writer open (simulating a crash before checkpoint).
		writerDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = writerDB.Close() }()
		if _, err := writerDB.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;`); err != nil {
			t.Fatal(err)
		}
		if _, err := writerDB.Exec(`INSERT INTO steps (idx, step_type, status, has_subtrajectory, step_format) VALUES (9, 1, 2, 0, 1);`); err != nil {
			t.Fatal(err)
		}

		harvUp := &rawCopyFakeUploader{}
		harvester, err := New(Config{
			HomeDir:              home,
			RunID:                "run-agy-harvest-ok",
			Harness:              "antigravity",
			HarvestMode:          true,
			SkipHarvestSnapshots: false,
			NoCreateStateDir:     true,
			Uploader:             harvUp,
			Now:                  func() time.Time { return now.Add(time.Minute) },
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := harvester.RunRound(ctx, RoundOptions{Final: true, Reason: "broker_harvest_crash"})
		if err != nil {
			t.Fatalf("harvest RunRound: %v", err)
		}
		if len(res.ArtifactErrors) != 0 {
			t.Fatalf("unexpected artifact errors: %v", res.ArtifactErrors)
		}
		if res.SchemaMismatchSkipped != 0 || harvester.SchemaMismatchSkipped() != 0 {
			t.Fatalf("expected 0 schema mismatch skips, got round=%d total=%d", res.SchemaMismatchSkipped, harvester.SchemaMismatchSkipped())
		}
		if len(harvUp.shipped) == 0 {
			t.Fatalf("expected matching antigravity DB to be harvested via raw_copy_tar")
		}
		for i, seg := range harvUp.shipped {
			if seg.NativeRelativePath != rel {
				t.Errorf("seg[%d].NativeRelativePath = %q, want %q", i, seg.NativeRelativePath, rel)
			}
			if seg.SnapshotMethod != SnapshotMethodRawCopyTar {
				t.Errorf("seg[%d].SnapshotMethod = %q, want %q", i, seg.SnapshotMethod, SnapshotMethodRawCopyTar)
			}
		}
		if strings.Contains(logBuf.String(), "schema mismatch") {
			t.Errorf("unexpected schema mismatch warning in logs: %s", logBuf.String())
		}

		// Verify the shipped raw_copy_tar contains db+wal and decodes with the new row.
		tarBytes := gunzipSegments(t, harvUp.shipped)
		members, _ := untarRawCopy(t, tarBytes)
		if len(members["db"]) == 0 || len(members["wal"]) == 0 {
			t.Fatalf("expected non-empty db and wal members in raw_copy_tar, got db=%d wal=%d", len(members["db"]), len(members["wal"]))
		}
		verifyDir := t.TempDir()
		verifyDB := filepath.Join(verifyDir, "db")
		if err := os.WriteFile(verifyDB, members["db"], 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(verifyDB+"-wal", members["wal"], 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ValidateSQLiteSchema(ctx, verifyDB, PinnedAntigravitySQLiteSchema()); err != nil {
			t.Fatalf("ValidateSQLiteSchema on harvested copy: %v", err)
		}
		checkDB, err := sql.Open("sqlite", sqliteReadOnlyDSN(verifyDB))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = checkDB.Close() }()
		var cnt int
		if err := checkDB.QueryRow(`SELECT COUNT(*) FROM steps WHERE idx = 9`).Scan(&cnt); err != nil {
			t.Fatalf("query harvested copy: %v", err)
		}
		if cnt != 1 {
			t.Fatalf("expected uncheckpointed step idx=9 in harvested copy, got count=%d", cnt)
		}
	})

	t.Run("refused_db_not_harvested_after_new_run_id", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		ctx := context.Background()
		home := t.TempDir()
		rel := ".gemini/antigravity-cli/conversations/" + convUUID1 + ".db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))

		now := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
		inUp := &rawCopyFakeUploader{}
		inShipper, err := New(Config{
			HomeDir:          home,
			RunID:            "run-1",
			Harness:          "antigravity",
			Uploader:         inUp,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inShipper.Baseline(ctx); err != nil {
			t.Fatal(err)
		}

		createPinnedAntigravityTestDB(t, dbPath, false)
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE unexpected_extra (id INTEGER PRIMARY KEY, val TEXT);`); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}

		inRes, err := inShipper.RunRound(ctx, RoundOptions{Reason: ReasonPeriodic})
		if err != nil {
			t.Fatalf("in-container RunRound: %v", err)
		}
		if inRes.SchemaMismatchSkipped != 1 || len(inUp.shipped) != 0 {
			t.Fatalf("expected initial refusal: skips=%d shipped=%d", inRes.SchemaMismatchSkipped, len(inUp.shipped))
		}

		// Reset log buffer and harvest under a NEW RunID.
		logBuf.Reset()
		harvUp := &rawCopyFakeUploader{}
		harvester, err := New(Config{
			HomeDir:              home,
			RunID:                "run-2",
			Harness:              "antigravity",
			HarvestMode:          true,
			SkipHarvestSnapshots: false,
			NoCreateStateDir:     true,
			Uploader:             harvUp,
			Now:                  func() time.Time { return now.Add(time.Minute) },
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := harvester.RunRound(ctx, RoundOptions{Final: true, Reason: "broker_harvest_crash"})
		if err != nil {
			t.Fatalf("harvest RunRound: %v", err)
		}
		if len(res.ArtifactErrors) != 0 {
			t.Fatalf("unexpected artifact errors: %v", res.ArtifactErrors)
		}
		if len(harvUp.shipped) != 0 {
			t.Fatalf("refused DB must not be harvested after RunID change, got %d segments", len(harvUp.shipped))
		}
		if res.SchemaMismatchSkipped != 1 || harvester.SchemaMismatchSkipped() != 1 {
			t.Fatalf("expected SchemaMismatchSkipped=1 on harvest, got round=%d total=%d", res.SchemaMismatchSkipped, harvester.SchemaMismatchSkipped())
		}
		if !strings.Contains(logBuf.String(), "level=WARN") || !strings.Contains(logBuf.String(), "schema mismatch") {
			t.Fatalf("expected neutral WARN log on harvest schema mismatch, got: %s", logBuf.String())
		}
		st, ok, err := LoadState(home)
		if err != nil || !ok {
			t.Fatalf("LoadState: ok=%v err=%v", ok, err)
		}
		if st.Artifacts[rel] == nil || !st.Artifacts[rel].Rejected || st.Artifacts[rel].RejectedRunID != "run-2" {
			t.Fatalf("expected Rejected=true for run-2, got %+v", st.Artifacts[rel])
		}
	})

	t.Run("drifted_db_not_harvested_and_sibling_still_harvested", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		ctx := context.Background()
		home := t.TempDir()
		driftedRel := ".gemini/antigravity-cli/conversations/" + convUUID1 + ".db"
		goodRel := ".gemini/antigravity-cli/conversations/" + convUUID2 + ".db"
		driftedPath := filepath.Join(home, filepath.FromSlash(driftedRel))
		goodPath := filepath.Join(home, filepath.FromSlash(goodRel))

		now := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
		inUp := &rawCopyFakeUploader{}
		inShipper, err := New(Config{
			HomeDir:          home,
			RunID:            "run-agy-drift",
			Harness:          "antigravity",
			Uploader:         inUp,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inShipper.Baseline(ctx); err != nil {
			t.Fatal(err)
		}

		createPinnedAntigravityTestDB(t, driftedPath, true)
		createPinnedAntigravityTestDB(t, goodPath, true)
		if _, err := inShipper.RunRound(ctx, RoundOptions{Reason: ReasonPeriodic}); err != nil {
			t.Fatalf("initial in-container RunRound: %v", err)
		}

		// Drift convUUID1 via uncheckpointed WAL DDL while keeping writer open.
		driftWriter, err := sql.Open("sqlite", driftedPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = driftWriter.Close() }()
		if _, err := driftWriter.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;`); err != nil {
			t.Fatal(err)
		}
		if _, err := driftWriter.Exec(`CREATE TABLE wal_drifted_table (id INTEGER PRIMARY KEY, val TEXT);`); err != nil {
			t.Fatal(err)
		}

		// Update sibling valid DB with a valid row so it has new data to harvest.
		goodWriter, err := sql.Open("sqlite", goodPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := goodWriter.Exec(`INSERT INTO steps (idx, step_type, status, has_subtrajectory, step_format) VALUES (7, 1, 2, 0, 1);`); err != nil {
			t.Fatal(err)
		}
		if err := goodWriter.Close(); err != nil {
			t.Fatal(err)
		}

		logBuf.Reset()
		harvUp := &rawCopyFakeUploader{}
		harvester, err := New(Config{
			HomeDir:              home,
			RunID:                "run-agy-drift",
			Harness:              "antigravity",
			HarvestMode:          true,
			SkipHarvestSnapshots: false,
			NoCreateStateDir:     true,
			Uploader:             harvUp,
			Now:                  func() time.Time { return now.Add(time.Minute) },
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := harvester.RunRound(ctx, RoundOptions{Final: true, Reason: "broker_harvest_crash"})
		if err != nil {
			t.Fatalf("harvest RunRound: %v", err)
		}
		if len(res.ArtifactErrors) != 0 {
			t.Fatalf("unexpected artifact errors: %v", res.ArtifactErrors)
		}
		if res.SchemaMismatchSkipped != 1 || harvester.SchemaMismatchSkipped() != 1 {
			t.Fatalf("expected SchemaMismatchSkipped=1, got round=%d total=%d", res.SchemaMismatchSkipped, harvester.SchemaMismatchSkipped())
		}
		if !strings.Contains(logBuf.String(), "level=WARN") || !strings.Contains(logBuf.String(), "wal_drifted_table") {
			t.Fatalf("expected WARN log mentioning wal_drifted_table, got: %s", logBuf.String())
		}
		if len(harvUp.shipped) == 0 {
			t.Fatalf("expected valid sibling DB to still be harvested")
		}
		for _, seg := range harvUp.shipped {
			if seg.NativeRelativePath != goodRel {
				t.Fatalf("drifted DB must not be harvested; got segment for %q", seg.NativeRelativePath)
			}
			if seg.SnapshotMethod != SnapshotMethodRawCopyTar {
				t.Errorf("sibling segment method = %q, want %q", seg.SnapshotMethod, SnapshotMethodRawCopyTar)
			}
		}
		st, ok, err := LoadState(home)
		if err != nil || !ok {
			t.Fatalf("LoadState: ok=%v err=%v", ok, err)
		}
		if st.Artifacts[driftedRel] == nil || !st.Artifacts[driftedRel].Rejected {
			t.Fatalf("expected drifted DB to be parked Rejected=true, got %+v", st.Artifacts[driftedRel])
		}
	})
}
