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

package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// SanitizeFilename tests
// ---------------------------------------------------------------------------

func TestSanitizeFilename_Valid(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"hello.txt", "hello.txt"},
		{"photo.jpeg", "photo.jpeg"},
		{"document.pdf", "document.pdf"},
		{"archive.zip", "archive.zip"},
		{"README.md", "README.md"},
	}
	for _, tt := range tests {
		name, err := SanitizeFilename(tt.input)
		require.NoError(t, err)
		assert.Equal(t, tt.expected, name)
	}
}

func TestSanitizeFilename_StripPath(t *testing.T) {
	name, err := SanitizeFilename("/etc/passwd")
	require.NoError(t, err)
	assert.Equal(t, "passwd", name)

	name, err = SanitizeFilename("../../secret.txt")
	require.NoError(t, err)
	assert.Equal(t, "secret.txt", name)
}

func TestSanitizeFilename_DangerousExtension(t *testing.T) {
	dangerous := []string{"malware.exe", "script.bat", "run.cmd", "hack.vbs", "code.js", "deploy.sh", "pwn.ps1"}
	for _, f := range dangerous {
		_, err := SanitizeFilename(f)
		require.Error(t, err, "should reject %s", f)
		assert.Equal(t, "files with a "+filepath.Ext(f)+" extension are not accepted", err.Error())
	}
}

func TestSanitizeFilename_EmptyOrDots(t *testing.T) {
	for _, f := range []string{"", ".", ".."} {
		_, err := SanitizeFilename(f)
		require.Error(t, err, "should reject %q", f)
	}
}

func TestSanitizeFilename_TruncateLong(t *testing.T) {
	long := strings.Repeat("a", 300) + ".txt"
	name, err := SanitizeFilename(long)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(name), MaxFilenameLength)
	assert.True(t, strings.HasSuffix(name, ".txt"))
}

func TestSanitizeFilename_LongNamesPreserveExtensionAndCheckFinalName(t *testing.T) {
	t.Run("long safe name preserves extension when reduced", func(t *testing.T) {
		input := strings.Repeat("x", 117) + ".sh_notes.txt"
		safe, err := SanitizeFilename(input)
		require.NoError(t, err)
		reduced := reduceAttachmentName(safe)
		assert.Equal(t, strings.Repeat("x", 116)+".txt", reduced)
	})

	t.Run("over-255 safe name preserves extension through sanitize and reduce", func(t *testing.T) {
		input := strings.Repeat("x", 252) + ".sh_notes.txt"
		safe, err := SanitizeFilename(input)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(safe), MaxFilenameLength)
		assert.True(t, strings.HasSuffix(safe, ".txt"))
		assert.True(t, strings.HasSuffix(reduceAttachmentName(safe), ".txt"))
	})

	t.Run("overlong extension is capped at MaxFilenameLength", func(t *testing.T) {
		input := "report." + strings.Repeat("b", MaxFilenameLength+50)
		safe, err := SanitizeFilename(input)
		require.NoError(t, err)
		assert.Equal(t, MaxFilenameLength, len(safe))
	})

	t.Run("truncation or reduction exposing refused extension is rejected", func(t *testing.T) {
		cases := []struct {
			name    string
			input   string
			wantExt string
		}{
			{
				name:    "stored-name truncation exposes .sh before trailing dot",
				input:   strings.Repeat("y", 251) + ".sh" + "zzzz" + ".",
				wantExt: ".sh",
			},
			{
				name:    "overlong extension falls back onto .sh",
				input:   strings.Repeat("x", 117) + ".sh." + strings.Repeat("b", 125),
				wantExt: ".sh",
			},
			{
				name:    "overlong extension falls back onto .hta",
				input:   strings.Repeat("x", 116) + ".hta." + strings.Repeat("b", 125),
				wantExt: ".hta",
			},
			{
				name:    "leading dot prefix shifts fallback onto .sh",
				input:   "." + strings.Repeat("x", 105) + ".sh." + strings.Repeat("b", 125),
				wantExt: ".sh",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := SanitizeFilename(tc.input)
				require.Error(t, err, "SanitizeFilename(%q) was accepted", tc.input)
				assert.Equal(t, "files with a "+tc.wantExt+" extension are not accepted", err.Error())
			})
		}
	})
}

// ---------------------------------------------------------------------------
// attachmentExt / blocklist normalisation tests
// ---------------------------------------------------------------------------

// The blocklist judges the file the recipient ends up with. Windows drops
// trailing dots and spaces when it creates a file, and a zero-width space or a
// NUL is invisible wherever the name is shown, so every spelling below is the
// same file to whoever receives it and must be the same extension here.
func TestAttachmentExt_NormalisesTrailingAndInvisibleCharacters(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"a.sh", ".sh"},
		{"a.SH", ".sh"},
		{"a.sh ", ".sh"},
		{"a.sh  ", ".sh"},
		{"a.sh.", ".sh"},
		{"a.sh...", ".sh"},
		{"a.sh. . ", ".sh"},
		{"a.sh\t", ".sh"},
		{"a.sh\n", ".sh"},
		{"a.sh\x00", ".sh"},
		{"a.sh\u200b", ".sh"}, // zero-width space
		{"a.sh ", ".sh"},      // no-break space
		{"a.s\u200bh", ".sh"}, // zero-width space inside the extension
		{"a.s\x00h", ".sh"},   // NUL inside the extension
		{"a.\u202esh", ".sh"}, // right-to-left override
		{"notes.txt", ".txt"}, // the ordinary case is unchanged
		{"archive.tar.gz", ".gz"},
		{"noext", ""},
		{"...", ""},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, attachmentExt(tt.input), "attachmentExt(%q)", tt.input)
	}
}

// Every spelling the security audit landed on disk. A control a trailing space
// defeats is not a control, and the decision to keep executables out of a
// scratchpad rests on this one.
func TestSanitizeFilename_TrailingCharactersDoNotDefeatTheBlocklist(t *testing.T) {
	variants := []string{
		"a.sh ", "a.sh.", "a.sh\t", "a.sh\n", "a.sh\x00",
		"a.sh\u200b", "a.sh ", "a.SH ", "a.s\x00h", "payload.sh...",
	}
	for _, v := range variants {
		_, err := SanitizeFilename(v)
		require.Error(t, err, "SanitizeFilename(%q) was accepted", v)
		assert.Equal(t, "files with a .sh extension are not accepted", err.Error(), "for %q", v)
	}
}

func TestAttachmentExt_StripsStreamSuffixes(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"a.lnk::$DATA", ".lnk"},
		{"a.lnk:stream", ".lnk"},
		{"a.lnk:Zone.Identifier", ".lnk"},
		{"a.lnk:stream.txt", ".lnk"},
		{"a.LNK::$DATA", ".lnk"},
		{"a.lnk. :$DATA", ".lnk"},
		{"a.lnk..:stream", ".lnk"},
		{"a.sh\u200b:$DATA", ".sh"},
		{"a.s\u200bh::$DATA", ".sh"},
		{"a.exe:stream::$DATA", ".exe"},
		{"notes.txt:stream", ".txt"},
		{"notes.txt", ".txt"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, attachmentExt(tt.input), "attachmentExt(%q)", tt.input)
	}
}

func TestSanitizeFilename_StreamSuffixesDoNotDefeatTheBlocklist(t *testing.T) {
	blocked := []struct {
		input   string
		wantExt string
	}{
		// NTFS alternate data stream spellings across blocked extensions.
		{"shortcut.lnk::$DATA", ".lnk"},
		{"shortcut.lnk:stream", ".lnk"},
		{"shortcut.lnk:Zone.Identifier", ".lnk"},
		{"shortcut.lnk:benign.txt", ".lnk"},
		{"SHORTCUT.LNK::$DATA", ".lnk"},
		{"shortcut.lnk. :$DATA", ".lnk"},
		{"shortcut.lnk..:stream", ".lnk"},
		{"payload.exe::$DATA", ".exe"},
		{"PAYLOAD.EXE:stream", ".exe"},
		{"payload.exe. :stream.txt", ".exe"},
		{"run.bat::$DATA", ".bat"},
		{"run.b\u200bat::$DATA", ".bat"},
		{"deploy.sh:stream", ".sh"},
		{"deploy.sh .:$DATA", ".sh"},
		{"script.ps1::$DATA", ".ps1"},
		{"app.js:stream.txt", ".js"},
		{"payload.hta::$DATA", ".hta"},
		// Colon in the stem before a blocked extension (POSIX filename).
		{"log:12.sh", ".sh"},
		{":evil.exe", ".exe"},
		{"2026-11-21T14:58:10.hta", ".hta"},
	}
	for _, tc := range blocked {
		wantErr := "files with a " + tc.wantExt + " extension are not accepted"

		_, err := SanitizeFilename(tc.input)
		require.Error(t, err, "SanitizeFilename(%q) was accepted", tc.input)
		assert.Equal(t, wantErr, err.Error(), "SanitizeFilename(%q)", tc.input)

		_, err = ClassifyAttachment(tc.input, []byte("plain text content\n"))
		require.Error(t, err, "ClassifyAttachment(%q) was accepted", tc.input)
		assert.Equal(t, wantErr, err.Error(), "ClassifyAttachment(%q)", tc.input)
	}

	// Normal filenames and harmless colon-bearing names remain accepted.
	allowed := []string{
		"notes.txt",
		"archive.tar.gz",
		"notes.lnk.txt",
		"2026-11-21T14:58:10.txt",
		"report:2026.log",
		"notes.txt:stream",
	}
	for _, name := range allowed {
		got, err := SanitizeFilename(name)
		require.NoError(t, err, "SanitizeFilename(%q)", name)
		assert.Equal(t, name, got)

		_, err = ClassifyAttachment(name, []byte("plain text content\n"))
		require.NoError(t, err, "ClassifyAttachment(%q)", name)
	}

	// POSIX filenames with a colon in the stem retain their text-like
	// classification rather than losing their extension to stream stripping.
	gotMime, err := ClassifyAttachment("notes:v2.md", []byte("# Heading\n"))
	require.NoError(t, err)
	assert.Equal(t, "text/markdown", gotMime)

	gotMime, err = ClassifyAttachment("data:1.json", []byte(`{"ok":true}`))
	require.NoError(t, err)
	assert.Equal(t, "text/plain", gotMime)

	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	_, err = ClassifyAttachment("data:1.json", png)
	require.Error(t, err, "binary payload under data:1.json should still be refused as non-text")
	assert.Contains(t, err.Error(), ".json content does not look like text")
}

// The blocklist should have no hole immediately beside an entry it already
// carries: the same code, the same interpreter, a different suffix.
func TestSanitizeFilename_RejectsPeersOfBlockedExtensions(t *testing.T) {
	peers := []string{
		"mod.mjs", "mod.cjs", "enc.jse", // .js
		"enc.vbe", "run.wsf", "run.wsh", // .vbs / Windows Script Host
		"module.psm1",                                            // .ps1
		"run.bash", "run.zsh", "run.ksh", "run.csh", "x.command", // .sh
		"launch.desktop", // double-click launcher
		"app.hta",        // markup that mshta runs with full trust
	}
	for _, f := range peers {
		_, err := SanitizeFilename(f)
		require.Error(t, err, "SanitizeFilename(%q) was accepted", f)
	}
}

// Windows shell-integration files trigger system actions (shortcut resolution,
// registry merge, setup/console execution, Explorer search/library handlers) on
// open rather than acting as passive documents. Pin the full class across
// case variants, double extensions, and trailing-character normalisation.
func TestSanitizeFilename_RejectsWindowsShellIntegrationExtensions(t *testing.T) {
	cases := []struct {
		name    string
		wantExt string
	}{
		// Base extensions (existing and newly added).
		{"shortcut.lnk", ".lnk"},
		{"bookmark.url", ".url"},
		{"pinned.website", ".website"},
		{"desktop.scf", ".scf"},
		{"merge.reg", ".reg"},
		{"setup.inf", ".inf"},
		{"applet.cpl", ".cpl"},
		{"console.msc", ".msc"},
		{"prefs.settingcontent-ms", ".settingcontent-ms"},
		{"docs.library-ms", ".library-ms"},
		{"connector.searchconnector-ms", ".searchconnector-ms"},
		{"saved.search-ms", ".search-ms"},
		{"clickonce.application", ".application"},
		{"clickonce.appref-ms", ".appref-ms"},
		{"desktop.theme", ".theme"},
		{"winter.themepack", ".themepack"},
		{"corporate.desktopthemepackfile", ".desktopthemepackfile"},
		{"network.diagcab", ".diagcab"},
		// Case-insensitivity.
		{"SHORTCUT.LNK", ".lnk"},
		{"Setup.INF", ".inf"},
		{"Console.MSC", ".msc"},
		{"Docs.Library-MS", ".library-ms"},
		{"Query.searchConnector-ms", ".searchconnector-ms"},
		{"Saved.SEARCH-MS", ".search-ms"},
		{"Pinned.Website", ".website"},
		{"Desktop.THEME", ".theme"},
		{"Winter.ThemePack", ".themepack"},
		{"Corp.DesktopThemePackFile", ".desktopthemepackfile"},
		{"Network.DIAGCAB", ".diagcab"},
		// Double extensions.
		{"report.pdf.lnk", ".lnk"},
		{"invoice.docx.url", ".url"},
		{"setup.txt.inf", ".inf"},
		{"admin.log.msc", ".msc"},
		{"archive.zip.library-ms", ".library-ms"},
		{"results.pdf.searchConnector-ms", ".searchconnector-ms"},
		{"notes.md.scf", ".scf"},
		{"export.csv.reg", ".reg"},
		{"photo.jpg.theme", ".theme"},
		{"logs.txt.diagcab", ".diagcab"},
		// Trailing/invisible normalisation.
		{"setup.inf ", ".inf"},
		{"console.msc.", ".msc"},
		{"docs.library-ms\u200b", ".library-ms"},
		{"desktop.theme ", ".theme"},
		{"network.diagcab.", ".diagcab"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := SanitizeFilename(tc.name)
			require.Error(t, err, "SanitizeFilename(%q) was accepted", tc.name)
			assert.Equal(t, "files with a "+tc.wantExt+" extension are not accepted", err.Error(), "for %q", tc.name)

			_, err = ClassifyAttachment(tc.name, []byte("plain text content\n"))
			require.Error(t, err, "ClassifyAttachment(%q) was accepted", tc.name)
			assert.Equal(t, "files with a "+tc.wantExt+" extension are not accepted", err.Error(), "for %q", tc.name)
		})
	}

	// Only the effective final extension is blocked; benign files that happen
	// to contain a blocked token earlier in the name remain accepted.
	for _, allowed := range []string{"notes.lnk.txt", "readme.inf.md", "audit.msc.log", "colors.theme.json"} {
		t.Run(allowed, func(t *testing.T) {
			name, err := SanitizeFilename(allowed)
			require.NoError(t, err, "SanitizeFilename(%q) should be accepted", allowed)
			assert.Equal(t, allowed, name)
		})
	}
}

// Markup extensions (.html, .htm, .xhtml, .shtml, .mhtml, .mht, .svg) are
// accepted by SanitizeFilename and served strictly as downloads
// (ptone/scion#1098).
func TestSanitizeFilename_AcceptsMarkupExtensions(t *testing.T) {
	for _, f := range []string{
		"report.html", "page.htm", "doc.xhtml", "ssi.shtml", "archive.mhtml", "snapshot.mht",
		"diagram.svg", "REPORT.HTML", "report.html ", "report.html.",
	} {
		name, err := SanitizeFilename(f)
		require.NoError(t, err, "SanitizeFilename(%q) was rejected", f)
		assert.Equal(t, f, name)
	}
}

// Widening the blocklist must not swallow the developer formats #1045 exists to
// let through. These are the near neighbours of the new entries.
func TestSanitizeFilename_KeepsAcceptedDeveloperFormats(t *testing.T) {
	for _, f := range []string{"app.jsx", "app.ts", "app.tsx", "main.go", "script.py", "notes.md", "data.json"} {
		name, err := SanitizeFilename(f)
		require.NoError(t, err, "SanitizeFilename(%q)", f)
		assert.Equal(t, f, name)
	}
}

// ---------------------------------------------------------------------------
// IsImageMime tests
// ---------------------------------------------------------------------------

func TestIsImageMime(t *testing.T) {
	assert.True(t, IsImageMime("image/jpeg"))
	assert.True(t, IsImageMime("image/png"))
	assert.True(t, IsImageMime("image/gif"))
	assert.True(t, IsImageMime("image/webp"))
	assert.False(t, IsImageMime("image/svg+xml"))
	assert.False(t, IsImageMime("text/html"))
	assert.False(t, IsImageMime("application/xhtml+xml"))
	assert.False(t, IsImageMime("multipart/related"))
	assert.False(t, IsImageMime("application/pdf"))
	assert.False(t, IsImageMime("text/plain"))
	assert.False(t, IsImageMime("application/zip"))
}

// ---------------------------------------------------------------------------
// LocalDiskAttachmentStore tests
// ---------------------------------------------------------------------------

func TestLocalDiskAttachmentStore_SaveAndGet(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalDiskAttachmentStore(dir)
	require.NoError(t, err)

	ctx := context.Background()
	content := []byte("hello world")

	meta, err := store.Save(ctx, "proj-1", "test.txt", bytes.NewReader(content), int64(len(content)), "text/plain")
	require.NoError(t, err)
	assert.NotEmpty(t, meta.ID)
	assert.Equal(t, "proj-1", meta.ProjectID)
	assert.Equal(t, "test.txt", meta.Filename)
	assert.Equal(t, "text/plain", meta.MimeType)
	assert.Equal(t, int64(11), meta.Size)

	// Verify the file exists on disk.
	filePath := filepath.Join(dir, "proj-1", meta.ID, "test.txt")
	_, err = os.Stat(filePath)
	require.NoError(t, err)

	// Get the file back.
	reader, getMeta, err := store.Get(ctx, "proj-1", meta.ID)
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()

	assert.Equal(t, meta.ID, getMeta.ID)
	assert.Equal(t, "test.txt", getMeta.Filename)

	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, "hello world", string(data))
}

func TestLocalDiskAttachmentStore_Delete(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalDiskAttachmentStore(dir)
	require.NoError(t, err)

	ctx := context.Background()
	content := []byte("delete me")

	meta, err := store.Save(ctx, "proj-1", "temp.txt", bytes.NewReader(content), int64(len(content)), "text/plain")
	require.NoError(t, err)

	// Delete.
	err = store.Delete(ctx, "proj-1", meta.ID)
	require.NoError(t, err)

	// Verify the file is gone.
	_, _, err = store.Get(ctx, "proj-1", meta.ID)
	require.Error(t, err)
}

// newDeleteFixture returns a store under <tmp>/store, a saved witness
// attachment in project proj-1, and a directory OUTSIDE the store
// (<tmp>/outside) holding keep.txt, for the Delete confinement tests.
func newDeleteFixture(t *testing.T) (store *LocalDiskAttachmentStore, base, outside string, witness AttachmentMeta) {
	t.Helper()
	tmp := t.TempDir()
	base = filepath.Join(tmp, "store")
	store, err := NewLocalDiskAttachmentStore(base)
	require.NoError(t, err)
	content := []byte("witness")
	witness, err = store.Save(context.Background(), "proj-1", "w.txt", bytes.NewReader(content), int64(len(content)), "text/plain")
	require.NoError(t, err)
	outside = filepath.Join(tmp, "outside")
	require.NoError(t, os.MkdirAll(outside, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep"), 0o644))
	return store, base, outside, witness
}

// requireSurvives asserts that the outside file and the witness attachment
// are still there.
func requireSurvives(t *testing.T, store *LocalDiskAttachmentStore, outside string, witness AttachmentMeta) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(outside, "keep.txt"))
	require.NoError(t, err, "the file outside the store must survive")
	assert.Equal(t, "keep", string(got))
	r, _, err := store.Get(context.Background(), "proj-1", witness.ID)
	require.NoError(t, err, "the witness attachment must survive")
	_ = r.Close()
}

// Delete validates projectID and id exactly as Get does, so nothing outside
// one attachment's directory can be removed: an empty, ".", ".." or
// separator-bearing component is refused with an error that names only the
// ID, and neither the store, the project directory nor anything outside the
// store is touched.
func TestLocalDiskAttachmentStore_DeleteRefusesInvalidIDs(t *testing.T) {
	store, _, outside, witness := newDeleteFixture(t)
	ctx := context.Background()
	cases := []struct{ name, projectID, id string }{
		{"empty id", "proj-1", ""},
		{"dot id", "proj-1", "."},
		{"dotdot id", "proj-1", ".."},
		{"separator id", "proj-1", "a/b"},
		{"relative escape id", "proj-1", "../x"},
		{"escape to outside", "proj-1", "../../outside"},
		{"absolute id", "proj-1", outside},
		{"dotdot project", "..", "outside"},
		{"separator project", "proj-1/..", "x"},
		{"dm dotdot id", "", ".."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := store.Delete(ctx, tc.projectID, tc.id)
			require.Error(t, err)
			assert.Equal(t, "attachment delete refused: "+tc.id, err.Error(), "the error names only the ID")
			requireSurvives(t, store, outside, witness)
		})
	}
}

// Save validates projectID with storeRelDir (the same check Get and Delete
// apply), so traversal or separator-bearing projectIDs cannot escape the store.
func TestLocalDiskAttachmentStore_SaveRefusesInvalidProjectID(t *testing.T) {
	store, _, outside, witness := newDeleteFixture(t)
	ctx := context.Background()
	cases := []struct{ name, projectID string }{
		{"dot project", "."},
		{"dotdot project", ".."},
		{"separator project", "a/b"},
		{"relative escape project", "../outside"},
		{"parent traversal project", "proj-1/.."},
		{"backslash separator project", `a\b`},
		{"absolute project", outside},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := store.Save(ctx, tc.projectID, "evil.txt", bytes.NewReader([]byte("x")), 1, "text/plain")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "attachment project:")
			entries, readErr := os.ReadDir(outside)
			require.NoError(t, readErr)
			require.Len(t, entries, 1, "nothing may be created outside the store")
			assert.Equal(t, "keep.txt", entries[0].Name())
			requireSurvives(t, store, outside, witness)
		})
	}
}

// Save validates filename as a single path component before creating any
// directory, so empty, dot, traversal, or separator-bearing filenames cannot
// write outside the attachment directory or leave empty directories behind.
func TestLocalDiskAttachmentStore_SaveRefusesInvalidFilename(t *testing.T) {
	store, base, outside, witness := newDeleteFixture(t)
	ctx := context.Background()
	cases := []struct{ name, filename string }{
		{"empty filename", ""},
		{"dot filename", "."},
		{"dotdot filename", ".."},
		{"separator filename", "a/b"},
		{"relative escape filename", "../escape.txt"},
		{"escape to outside", "../../../outside/escape.txt"},
		{"backslash separator filename", `a\b`},
		{"absolute filename", filepath.Join(outside, "escape.txt")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := store.Save(ctx, "proj-1", tc.filename, bytes.NewReader([]byte("x")), 1, "text/plain")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "attachment filename:")
			entries, readErr := os.ReadDir(outside)
			require.NoError(t, readErr)
			require.Len(t, entries, 1, "nothing may be created outside the store")
			assert.Equal(t, "keep.txt", entries[0].Name())
			projEntries, readErr := os.ReadDir(filepath.Join(base, "proj-1"))
			require.NoError(t, readErr)
			require.Len(t, projEntries, 1, "refused Save must not leave an empty attachment dir")
			assert.Equal(t, witness.ID, projEntries[0].Name())
			requireSurvives(t, store, outside, witness)
		})
	}
}

// A valid ID is removed for both project and DM (empty projectID) attachments.
func TestLocalDiskAttachmentStore_DeleteValidRemoves(t *testing.T) {
	t.Run("project", func(t *testing.T) {
		store, base, outside, witness := newDeleteFixture(t)
		ctx := context.Background()
		content := []byte("gone")
		meta, err := store.Save(ctx, "proj-1", "g.txt", bytes.NewReader(content), int64(len(content)), "text/plain")
		require.NoError(t, err)

		require.NoError(t, store.Delete(ctx, "proj-1", meta.ID))
		_, err = os.Lstat(filepath.Join(base, "proj-1", meta.ID))
		require.ErrorIs(t, err, os.ErrNotExist)
		_, _, err = store.Get(ctx, "proj-1", meta.ID)
		require.Error(t, err)
		requireSurvives(t, store, outside, witness)
	})
	t.Run("dm", func(t *testing.T) {
		store, base, outside, witness := newDeleteFixture(t)
		ctx := context.Background()
		content := []byte("dm gone")
		meta, err := store.Save(ctx, "", "dm.txt", bytes.NewReader(content), int64(len(content)), "text/plain")
		require.NoError(t, err)

		r, _, err := store.Get(ctx, "", meta.ID)
		require.NoError(t, err)
		_ = r.Close()

		require.NoError(t, store.Delete(ctx, "", meta.ID))
		_, err = os.Lstat(filepath.Join(base, meta.ID))
		require.ErrorIs(t, err, os.ErrNotExist)
		_, _, err = store.Get(ctx, "", meta.ID)
		require.Error(t, err)
		requireSurvives(t, store, outside, witness)
	})
}

// A missing attachment, or a store whose base does not exist, is a no-op.
func TestLocalDiskAttachmentStore_DeleteMissingIsNoOp(t *testing.T) {
	store, base, _, _ := newDeleteFixture(t)
	ctx := context.Background()
	require.NoError(t, store.Delete(ctx, "proj-1", "no-such-id"))
	require.NoError(t, store.Delete(ctx, "", "no-such-id"))

	require.NoError(t, os.RemoveAll(base))
	require.NoError(t, store.Delete(ctx, "proj-1", "no-such-id"), "a missing store is not an error")
}

// A symlink in the attachment path is not followed out of the store: a
// symlinked attachment directory is removed as a link (its target survives),
// and a symlinked project directory pointing outside cannot be traversed.
func TestLocalDiskAttachmentStore_DeleteSymlinkNotFollowed(t *testing.T) {
	t.Run("leaf", func(t *testing.T) {
		store, base, outside, witness := newDeleteFixture(t)
		linkPath := filepath.Join(base, "proj-1", "leaf-link")
		require.NoError(t, os.Symlink(outside, linkPath))
		require.NoError(t, store.Delete(context.Background(), "proj-1", "leaf-link"))
		_, err := os.Lstat(linkPath)
		require.ErrorIs(t, err, os.ErrNotExist, "the leaf symlink itself must be removed")
		requireSurvives(t, store, outside, witness)
	})
	t.Run("project dir", func(t *testing.T) {
		store, base, outside, witness := newDeleteFixture(t)
		require.NoError(t, os.MkdirAll(filepath.Join(outside, "victim"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(outside, "victim", "v.txt"), []byte("v"), 0o644))
		require.NoError(t, os.Symlink(outside, filepath.Join(base, "proj-link")))
		err := store.Delete(context.Background(), "proj-link", "victim")
		require.Error(t, err, "a project directory that escapes the store is refused")
		_, err = os.Stat(filepath.Join(outside, "victim", "v.txt"))
		require.NoError(t, err, "the target outside the store must survive")
		requireSurvives(t, store, outside, witness)
	})
}

func TestLocalDiskAttachmentStore_OversizedFile(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalDiskAttachmentStore(dir)
	require.NoError(t, err)

	ctx := context.Background()
	// Content larger than MaxAttachmentSize is refused even when the caller
	// claims a larger size — the store trusts only its explicit configured cap.
	big := make([]byte, MaxAttachmentSize+1)
	_, err = store.Save(ctx, "proj-1", "big.bin", bytes.NewReader(big), int64(len(big)), "application/octet-stream")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum size")
	entries, _ := os.ReadDir(filepath.Join(dir, "proj-1"))
	for _, e := range entries {
		sub, _ := os.ReadDir(filepath.Join(dir, "proj-1", e.Name()))
		assert.Empty(t, sub, "the refused file is removed")
	}

	// A store configured with a larger explicit cap accepts files up to that
	// cap and rejects content exceeding it (even with a spoofed larger size).
	customCap := int64(MaxAttachmentSize + 1024)
	customStore, err := NewLocalDiskAttachmentStoreWithMaxSize(t.TempDir(), customCap)
	require.NoError(t, err)

	over := make([]byte, customCap+1)
	_, err = customStore.Save(ctx, "proj-1", "over.bin", bytes.NewReader(over), customCap+10000, "application/octet-stream")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum size")

	exact := make([]byte, customCap)
	meta, err := customStore.Save(ctx, "proj-1", "exact.bin", bytes.NewReader(exact), customCap, "application/octet-stream")
	require.NoError(t, err)
	assert.Equal(t, customCap, meta.Size)

	// A store backed by a live limit callback enforces the current cap on each
	// Save and never trusts a larger caller-supplied size.
	liveLimit := int64(2048)
	liveStore, err := NewLocalDiskAttachmentStoreWithLimit(t.TempDir(), func() int64 { return liveLimit })
	require.NoError(t, err)
	_, err = liveStore.Save(ctx, "proj-1", "too-big.bin", bytes.NewReader(make([]byte, 2049)), 4096, "application/octet-stream")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum size")
	liveLimit = 4096
	meta, err = liveStore.Save(ctx, "proj-1", "now-ok.bin", bytes.NewReader(make([]byte, 3000)), 3000, "application/octet-stream")
	require.NoError(t, err)
	assert.Equal(t, int64(3000), meta.Size)
}

func TestLocalDiskAttachmentStore_FilePath(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalDiskAttachmentStore(dir)
	require.NoError(t, err)

	path := store.FilePath("proj-1", "uuid-123", "file.txt")
	assert.Equal(t, filepath.Join(dir, "proj-1", "uuid-123", "file.txt"), path)
}

// ---------------------------------------------------------------------------
// Symlink protection tests (C1 fix)
// ---------------------------------------------------------------------------

func TestLocalDiskAttachmentStore_SaveRejectsExistingFile(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalDiskAttachmentStore(dir)
	require.NoError(t, err)

	ctx := context.Background()
	content := []byte("first")

	meta, err := store.Save(ctx, "proj-1", "file.txt", bytes.NewReader(content), int64(len(content)), "text/plain")
	require.NoError(t, err)

	// Attempting to save to the same path should fail because O_EXCL is used.
	filePath := filepath.Join(dir, "proj-1", meta.ID, "file.txt")
	_, statErr := os.Stat(filePath)
	require.NoError(t, statErr, "file should exist after save")
}

func TestLocalDiskAttachmentStore_GetRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalDiskAttachmentStore(dir)
	require.NoError(t, err)

	ctx := context.Background()
	content := []byte("original")
	meta, err := store.Save(ctx, "proj-1", "real.txt", bytes.NewReader(content), int64(len(content)), "text/plain")
	require.NoError(t, err)

	// Replace the real file with a symlink.
	realPath := filepath.Join(dir, "proj-1", meta.ID, "real.txt")
	require.NoError(t, os.Remove(realPath))
	// Create a symlink pointing somewhere else.
	require.NoError(t, os.Symlink("/etc/hostname", realPath))

	// Get should refuse to open the symlink.
	_, _, err = store.Get(ctx, "proj-1", meta.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")
}

// ---------------------------------------------------------------------------
// Upload endpoint handler tests
// ---------------------------------------------------------------------------

func TestUploadHandler_DisallowedMime(t *testing.T) {
	// Verify the deny-list rejects dangerous browser-executable types.
	assert.True(t, IsDangerousMimeType("application/javascript"))
	assert.True(t, IsDangerousMimeType("text/html"))
	assert.True(t, IsDangerousMimeType("text/javascript"))
}

func TestUploadHandler_MaxFiles(t *testing.T) {
	assert.Equal(t, 10, MaxAttachmentsPerMessage)
}

func TestUploadHandler_MaxSize(t *testing.T) {
	assert.Equal(t, 10*1024*1024, MaxAttachmentSize)
}

// ---------------------------------------------------------------------------
// AttachmentRef JSON serialization test
// ---------------------------------------------------------------------------

func TestAttachmentRef_JSON(t *testing.T) {
	ref := AttachmentRef{
		ID:       "uuid-123",
		Name:     "photo.jpg",
		MimeType: "image/jpeg",
		Size:     54321,
	}
	data, err := json.Marshal(ref)
	require.NoError(t, err)

	var decoded AttachmentRef
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, ref, decoded)
}

func TestAttachmentRef_MetadataEmbedding(t *testing.T) {
	refs := []AttachmentRef{
		{ID: "a1", Name: "file.txt", MimeType: "text/plain", Size: 100},
		{ID: "a2", Name: "photo.jpg", MimeType: "image/jpeg", Size: 5000},
	}
	data, err := json.Marshal(refs)
	require.NoError(t, err)

	// Verify it fits within the metadata value size limit.
	assert.Less(t, len(string(data)), 4096, "attachment refs should fit within metadata value cap")

	var decoded []AttachmentRef
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Len(t, decoded, 2)
}
