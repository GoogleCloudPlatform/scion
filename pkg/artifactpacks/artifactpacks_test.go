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

package artifactpacks

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/resources"
)

func buildRawUSTAR(t *testing.T, entries []rawEntry) []byte {
	t.Helper()
	var tarBuf bytes.Buffer
	var zeroBlock [tarBlockSize]byte
	for _, e := range entries {
		var hdr [tarBlockSize]byte
		prefix, name, ok := SplitUSTARPath(e.path)
		if !ok {
			// Put directly in name for negative tests.
			copy(hdr[0:100], e.path)
		} else {
			copy(hdr[0:100], name)
			copy(hdr[345:500], prefix)
		}
		copy(hdr[100:108], "0000755\x00")
		copy(hdr[108:116], "0000000\x00")
		copy(hdr[116:124], "0000000\x00")
		size := int64(len(e.data))
		if e.overrideSize != nil {
			size = *e.overrideSize
		}
		copy(hdr[124:136], formatOctal11(size))
		copy(hdr[136:148], "00000000000\x00")
		for i := 148; i < 156; i++ {
			hdr[i] = ' '
		}
		tf := e.typeflag
		if tf == 0 {
			tf = '0'
		}
		hdr[156] = tf
		if !e.badMagic {
			copy(hdr[257:263], "ustar\x00")
			copy(hdr[263:265], "00")
		}
		var sum int64
		for i := 0; i < tarBlockSize; i++ {
			sum += int64(hdr[i])
		}
		if e.badChecksum {
			sum += 1
		}
		copy(hdr[148:156], formatOctal6(sum))
		tarBuf.Write(hdr[:])
		if len(e.data) > 0 {
			tarBuf.Write(e.data)
			if rem := len(e.data) % tarBlockSize; rem != 0 {
				tarBuf.Write(zeroBlock[:tarBlockSize-rem])
			}
		}
	}
	tarBuf.Write(zeroBlock[:])
	tarBuf.Write(zeroBlock[:])

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write(tarBuf.Bytes())
	_ = gzw.Close()
	return gzBuf.Bytes()
}

type rawEntry struct {
	path         string
	data         []byte
	typeflag     byte
	badMagic     bool
	badChecksum  bool
	overrideSize *int64
}

func formatOctal11(v int64) string {
	b := make([]byte, 12)
	for i := 10; i >= 0; i-- {
		b[i] = byte('0' + (v & 7))
		v >>= 3
	}
	b[11] = 0
	return string(b)
}

func formatOctal6(v int64) string {
	b := make([]byte, 8)
	for i := 5; i >= 0; i-- {
		b[i] = byte('0' + (v & 7))
		v >>= 3
	}
	b[6] = 0
	b[7] = ' '
	return string(b)
}

func minimalHTMLPackEntries() []rawEntry {
	manifest := `{"schemaVersion":1,"id":"field-notes","version":"1.0.0","title":"Field notes","kind":"html","entry":"index.html"}`
	html := `<!doctype html><html><head><link rel="stylesheet" href="./style.css"></head><body><h1>Hello</h1></body></html>`
	css := `body { color: #111; }`
	return []rawEntry{
		{path: "scion-build-pack.json", data: []byte(manifest)},
		{path: "source/", typeflag: '5'},
		{path: "source/index.html", data: []byte(html)},
		{path: "source/style.css", data: []byte(css)},
	}
}

func TestReadArchive_ValidHTMLPackAndDeterministicExport(t *testing.T) {
	entries := minimalHTMLPackEntries()
	archiveA := buildRawUSTAR(t, entries)

	// Reorder entries and pretty-print manifest to confirm digest and export determinism.
	reordered := []rawEntry{
		entries[3],
		{path: "scion-build-pack.json", data: []byte("{\n  \"entry\": \"index.html\",\n  \"kind\": \"html\",\n  \"title\": \"Field notes\",\n  \"version\": \"1.0.0\",\n  \"id\": \"field-notes\",\n  \"schemaVersion\": 1\n}\n")},
		entries[2],
	}
	archiveB := buildRawUSTAR(t, reordered)

	packA, err := ReadArchive(archiveA)
	if err != nil {
		t.Fatalf("ReadArchive(A) failed: %v", err)
	}
	packB, err := ReadArchive(archiveB)
	if err != nil {
		t.Fatalf("ReadArchive(B) failed: %v", err)
	}

	if packA.Digest != packB.Digest {
		t.Fatalf("digest mismatch across reordered archives: %s vs %s", packA.Digest, packB.Digest)
	}
	if packA.HasScripts {
		t.Fatalf("expected HasScripts=false for plain HTML pack")
	}

	expA, err := ExportArchive(packA)
	if err != nil {
		t.Fatalf("ExportArchive(A) failed: %v", err)
	}
	expB, err := ExportArchive(packB)
	if err != nil {
		t.Fatalf("ExportArchive(B) failed: %v", err)
	}
	if !bytes.Equal(expA, expB) {
		t.Fatalf("exported archives are not byte-identical")
	}

	// Re-read exported archive and confirm digest matches.
	roundTrip, err := ReadArchive(expA)
	if err != nil {
		t.Fatalf("ReadArchive(export) failed: %v", err)
	}
	if roundTrip.Digest != packA.Digest {
		t.Fatalf("round-trip digest mismatch: %s vs %s", roundTrip.Digest, packA.Digest)
	}
}

func TestReadArchive_RejectsMultistreamAndTrailingGarbage(t *testing.T) {
	valid := buildRawUSTAR(t, minimalHTMLPackEntries())

	// Concatenated gzip stream (two gzip members).
	concat := append(append([]byte{}, valid...), valid...)
	if _, err := ReadArchive(concat); err == nil {
		t.Fatal("expected error for concatenated gzip stream")
	}

	// Trailing garbage bytes after gzip EOF.
	garbage := append(append([]byte{}, valid...), []byte("junk")...)
	if _, err := ReadArchive(garbage); err == nil {
		t.Fatal("expected error for trailing garbage after gzip EOF")
	}
}

func TestReadArchive_RejectsNonUSTARAndBadChecksumAndSpecialEntries(t *testing.T) {
	// Non-USTAR magic
	badMagic := minimalHTMLPackEntries()
	badMagic[0].badMagic = true
	if _, err := ReadArchive(buildRawUSTAR(t, badMagic)); err == nil {
		t.Fatal("expected error for non-USTAR tar header")
	}

	// Bad checksum
	badSum := minimalHTMLPackEntries()
	badSum[0].badChecksum = true
	if _, err := ReadArchive(buildRawUSTAR(t, badSum)); err == nil {
		t.Fatal("expected error for bad tar checksum")
	}

	// Symlink entry
	withSymlink := append(minimalHTMLPackEntries(), rawEntry{
		path:     "source/link.html",
		typeflag: tar.TypeSymlink,
	})
	if _, err := ReadArchive(buildRawUSTAR(t, withSymlink)); err == nil {
		t.Fatal("expected error for symlink entry")
	}

	// PAX extended header (hidden by high-level archive/tar iterator)
	withPAX := append([]rawEntry{{
		path:     "PaxHeaders.0/scion-build-pack.json",
		data:     []byte("15 mtime=12345\n"),
		typeflag: tar.TypeXHeader,
	}}, minimalHTMLPackEntries()...)
	if _, err := ReadArchive(buildRawUSTAR(t, withPAX)); err == nil {
		t.Fatal("expected error for PAX extended header")
	}

	// Unused directory entry
	withUnusedDir := append(minimalHTMLPackEntries(), rawEntry{
		path:     "source/empty/",
		typeflag: '5',
	})
	if _, err := ReadArchive(buildRawUSTAR(t, withUnusedDir)); err == nil {
		t.Fatal("expected error for unused directory entry")
	}
}

func TestValidateRelativePath_RejectsUnsafePaths(t *testing.T) {
	bad := []string{
		"",
		"/etc/passwd",
		"source/index.html/",
		"source/../escape.html",
		"source/./index.html",
		"source//index.html",
		"source/.hidden",
		"source/sub/.git/config",
		"source/back\\slash.html",
		"C:source/index.html",
		"source/file:name.html",
		"source/ctrl\x07.html",
		"source/nonascii-\u00e9.html",
		"source/trailing-space ",
		"source/dir /index.html",
		"source/trailing-dot.",
		"source/CON",
		"source/nul.txt",
		"source/COM1.html",
		"source/lpt9.css",
	}
	for _, p := range bad {
		if err := ValidateRelativePath(p); err == nil {
			t.Errorf("expected ValidateRelativePath(%q) to fail", p)
		}
	}
}

func TestReadArchive_RejectsCaseCollisionAndManifestErrors(t *testing.T) {
	entries := append(minimalHTMLPackEntries(), rawEntry{
		path: "source/STYLE.CSS",
		data: []byte("body{}"),
	})
	if _, err := ReadArchive(buildRawUSTAR(t, entries)); err == nil {
		t.Fatal("expected error for case-insensitive path collision")
	}

	// Duplicate JSON key in manifest
	dupKey := []rawEntry{
		{path: "scion-build-pack.json", data: []byte(`{"schemaVersion":1,"id":"a","id":"b","version":"1.0.0","title":"T","kind":"html","entry":"index.html"}`)},
		{path: "source/index.html", data: []byte(`<html></html>`)},
	}
	if _, err := ReadArchive(buildRawUSTAR(t, dupKey)); err == nil {
		t.Fatal("expected error for duplicate JSON key in manifest")
	}

	// Unknown JSON key in manifest
	extKey := []rawEntry{
		{path: "scion-build-pack.json", data: []byte(`{"schemaVersion":1,"id":"a","version":"1.0.0","title":"T","kind":"html","entry":"index.html","extra":true}`)},
		{path: "source/index.html", data: []byte(`<html></html>`)},
	}
	if _, err := ReadArchive(buildRawUSTAR(t, extKey)); err == nil {
		t.Fatal("expected error for unknown manifest key")
	}

	// Leading zero in version
	badVer := []rawEntry{
		{path: "scion-build-pack.json", data: []byte(`{"schemaVersion":1,"id":"a","version":"01.0.0","title":"T","kind":"html","entry":"index.html"}`)},
		{path: "source/index.html", data: []byte(`<html></html>`)},
	}
	if _, err := ReadArchive(buildRawUSTAR(t, badVer)); err == nil {
		t.Fatal("expected error for leading zero in version")
	}
}

func TestValidateHTMLAndCSSReferences(t *testing.T) {
	baseManifest := `{"schemaVersion":1,"id":"ref-test","version":"1.0.0","title":"Ref Test","kind":"html","entry":"index.html"}`

	cases := []struct {
		name  string
		files map[string][]byte
	}{
		{
			name: "base tag rejected",
			files: map[string][]byte{
				"scion-build-pack.json": []byte(baseManifest),
				"source/index.html":     []byte(`<html><head><base href="https://example.com/"></head></html>`),
			},
		},
		{
			name: "external script rejected",
			files: map[string][]byte{
				"scion-build-pack.json": []byte(baseManifest),
				"source/index.html":     []byte(`<html><script src="https://cdn.example.com/app.js"></script></html>`),
			},
		},
		{
			name: "unresolved local stylesheet rejected",
			files: map[string][]byte{
				"scion-build-pack.json": []byte(baseManifest),
				"source/index.html":     []byte(`<html><link rel="stylesheet" href="./missing.css"></html>`),
			},
		},
		{
			name: "external css import rejected",
			files: map[string][]byte{
				"scion-build-pack.json": []byte(baseManifest),
				"source/index.html":     []byte(`<html><link rel="stylesheet" href="./style.css"></html>`),
				"source/style.css":      []byte(`@import url("https://fonts.example.com/a.css");`),
			},
		},
		{
			name: "unclosed inline style tag with external import rejected",
			files: map[string][]byte{
				"scion-build-pack.json": []byte(baseManifest),
				"source/index.html":     []byte(`<html><head><style>@import url("https://fonts.example.com/a.css");`),
			},
		},
		{
			name: "self-closing style tag syntax with external import rejected",
			files: map[string][]byte{
				"scion-build-pack.json": []byte(baseManifest),
				"source/index.html":     []byte(`<html><head><style/>@import url("https://fonts.example.com/a.css");</style></head></html>`),
			},
		},
		{
			name: "self-closing style tag syntax unclosed at EOF with external import rejected",
			files: map[string][]byte{
				"scion-build-pack.json": []byte(baseManifest),
				"source/index.html":     []byte(`<html><head><style/>@import url("https://fonts.example.com/a.css");`),
			},
		},
		{
			name: "html pack rejects scion-review.json sidecar",
			files: map[string][]byte{
				"scion-build-pack.json":    []byte(baseManifest),
				"source/index.html":        []byte(`<html></html>`),
				"source/scion-review.json": []byte(`{"schemaVersion":1,"targets":[]}`),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidatePackFiles(tc.files); err == nil {
				t.Fatalf("expected validation failure for %s", tc.name)
			}
		})
	}
}

func TestValidateReviewKind_OfficialHelperAndTargets(t *testing.T) {
	helperBytes, err := fs.ReadFile(resources.PlatformSkillsFS(), "scion-artifacts/html-review/scion-review-helper.js")
	if err != nil {
		t.Fatalf("read bundled review helper: %v", err)
	}
	files := map[string][]byte{
		"scion-build-pack.json": []byte(`{"schemaVersion":1,"id":"review-report","version":"1.0.0","title":"Review Report","kind":"review","entry":"index.html"}`),
		"source/index.html": []byte(`<!doctype html><html><head><link rel="stylesheet" href="./kits/report.css"></head><body>
			<section data-review-id="pricing-annual">Annual</section>
			<a href="./details.html">Details</a>
			<script src="./scion-review-helper.js"></script>
		</body></html>`),
		"source/details.html": []byte(`<!doctype html><html><body>
			<section data-review-id="renewal-terms">Terms</section>
			<a href="./index.html">Back</a>
			<script src="./scion-review-helper.js"></script>
		</body></html>`),
		"source/kits/report.css":        []byte(`body { margin: 0; }`),
		"source/scion-review-helper.js": helperBytes,
		"source/scion-review.json": []byte(`{
			"schemaVersion": 1,
			"targets": [
				{"tag": "pricing-annual", "file": "index.html", "label": "Annual plan card"},
				{"tag": "forecast-panel", "file": "index.html", "label": "Forecast panel", "dynamic": true},
				{"tag": "renewal-terms", "file": "details.html", "label": "Renewal terms"}
			]
		}`),
	}

	parsed, err := ValidatePackFiles(files)
	if err != nil {
		t.Fatalf("ValidatePackFiles failed: %v", err)
	}
	if !parsed.OfficialHelper {
		t.Fatal("expected OfficialHelper=true for bundled review helper")
	}
	if !parsed.HasScripts {
		t.Fatal("expected HasScripts=true for review pack with helper JS")
	}

	// Missing static data-review-id anchor must fail.
	badFiles := make(map[string][]byte, len(files))
	for k, v := range files {
		badFiles[k] = v
	}
	badFiles["source/details.html"] = []byte(`<!doctype html><html><body>No anchor</body></html>`)
	if _, err := ValidatePackFiles(badFiles); err == nil {
		t.Fatal("expected validation failure when declared static review target is missing")
	}
}

func TestReadArchive_CompressedSizeBudget(t *testing.T) {
	oversized := make([]byte, MaxCompressedBytes+1)
	_, err := ReadArchive(oversized)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}
}

func TestMaterializeSource_ExclusivePublishAndRace(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("exclusive directory publish requires linux or darwin")
	}

	pack, err := ReadArchive(buildRawUSTAR(t, minimalHTMLPackEntries()))
	if err != nil {
		t.Fatalf("ReadArchive: %v", err)
	}

	tmp := t.TempDir()
	dest := filepath.Join(tmp, "out")
	if err := MaterializeSource(pack, dest); err != nil {
		t.Fatalf("MaterializeSource failed: %v", err)
	}

	// Confirm scion-build-pack.json was NOT materialized, only source/ contents.
	if _, err := os.Stat(filepath.Join(dest, ManifestFilename)); !os.IsNotExist(err) {
		t.Fatalf("expected %s not to be materialized into dest", ManifestFilename)
	}
	gotHTML, err := os.ReadFile(filepath.Join(dest, "index.html"))
	if err != nil {
		t.Fatalf("read materialized index.html: %v", err)
	}
	if !bytes.Equal(gotHTML, pack.Files["source/index.html"]) {
		t.Fatalf("materialized index.html bytes mismatch")
	}
	info, err := os.Stat(filepath.Join(dest, "index.html"))
	if err != nil {
		t.Fatalf("stat index.html: %v", err)
	}
	if mode := info.Mode().Perm(); mode != 0o644 {
		t.Fatalf("expected mode 0644, got %04o", mode)
	}

	// Preexisting directory must fail with os.ErrExist.
	if err := MaterializeSource(pack, dest); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist on existing dir, got %v", err)
	}

	// Preexisting file must fail with os.ErrExist.
	existingFile := filepath.Join(tmp, "existing-file")
	if err := os.WriteFile(existingFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := MaterializeSource(pack, existingFile); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist on existing file, got %v", err)
	}

	// Preexisting symlink (even dangling) must fail with os.ErrExist.
	existingLink := filepath.Join(tmp, "existing-link")
	if err := os.Symlink(filepath.Join(tmp, "nonexistent"), existingLink); err != nil {
		t.Fatal(err)
	}
	if err := MaterializeSource(pack, existingLink); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist on existing symlink, got %v", err)
	}

	// Competing concurrent destination creators: exactly one succeeds.
	raceDest := filepath.Join(tmp, "race-dest")
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := MaterializeSource(pack, raceDest); err == nil {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected exactly 1 winner in concurrent MaterializeSource race, got %d", wins.Load())
	}

	// Verify no leftover staging directories remain.
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".scion-build-pack-staging-") {
			t.Fatalf("leftover staging directory found: %s", e.Name())
		}
	}
	_ = time.Second
}
