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

//go:build windows

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/internal/testutil/wintest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWindowsResolveAttachmentPath verifies resolveAttachmentPath accepts
// legitimate Windows backslash, mixed-separator, and case-variant paths inside
// allowed roots while failing closed on out-of-root, traversal, prefix-collision,
// alternate-data-stream, and device-namespace paths.
func TestWindowsResolveAttachmentPath(t *testing.T) {
	work, scratchpad := withTempAttachmentDirs(t)
	volumes := filepath.Dir(scratchpad)
	base := filepath.Dir(work)

	existing := filepath.Join(work, "report.txt")
	require.NoError(t, os.WriteFile(existing, []byte("ok"), 0o644))

	t.Run("accepts existing backslash path under workspace root", func(t *testing.T) {
		require.Contains(t, existing, `\`)
		assert.Equal(t, existing, resolveAttachmentPath(existing))
	})

	t.Run("accepts relative backslash path under workspace root", func(t *testing.T) {
		assert.Equal(t, filepath.Join(work, "src", "main.go"), resolveAttachmentPath(`src\main.go`))
	})

	t.Run("accepts path under volumes root", func(t *testing.T) {
		p := filepath.Join(scratchpad, "notes.md")
		assert.Equal(t, p, resolveAttachmentPath(p))
	})

	t.Run("accepts forward-slash mixed separator path under workspace root", func(t *testing.T) {
		mixed := strings.ReplaceAll(work, `\`, `/`) + `/pkg/api/types.go`
		assert.Equal(t, filepath.Join(work, "pkg", "api", "types.go"), resolveAttachmentPath(mixed))
	})

	t.Run("accepts case-variant path under workspace root", func(t *testing.T) {
		upper := strings.ToUpper(work) + `\REPORT.TXT`
		got := resolveAttachmentPath(upper)
		require.NotEmpty(t, got)
		assert.True(t, strings.EqualFold(existing, got), "got %q, want case-insensitive match to %q", got, existing)
	})

	rejected := []struct {
		name string
		path string
	}{
		{
			name: "out-of-root sibling path",
			path: filepath.Join(base, "outside", "secret.txt"),
		},
		{
			name: "dot-dot traversal outside workspace",
			path: work + `\..\outside\secret.txt`,
		},
		{
			name: "workspace prefix collision without separator",
			path: work + `-evil\secret.txt`,
		},
		{
			name: "volumes prefix collision without separator",
			path: volumes + `-other\data.txt`,
		},
		{
			name: "alternate data stream under workspace",
			path: existing + `:hidden`,
		},
		{
			name: "device namespace path",
			path: `\\.\` + strings.TrimPrefix(existing, `\\?\`),
		},
		{
			name: "UNC path",
			path: `\\server\share\secret.txt`,
		},
		{
			name: "root-relative forward-slash path outside allowed roots",
			path: `/pkg/api/types.go`,
		},
		{
			name: "root-relative backslash path outside allowed roots",
			path: `\pkg\api\types.go`,
		},
		{
			name: "root-relative workspace path outside temp root",
			path: `\workspace\report.txt`,
		},
		{
			name: "different drive path with matching directory suffix",
			path: func() string {
				workVol := filepath.VolumeName(work)
				otherDrive := "Z:"
				if strings.EqualFold(workVol, otherDrive) {
					otherDrive = "Y:"
				}
				return otherDrive + strings.TrimPrefix(work, workVol) + `\report.txt`
			}(),
		},
	}

	for _, tc := range rejected {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			assert.Equal(t, "", resolveAttachmentPath(tc.path))
		})
	}

	t.Run("isRelativeAttachmentPath classifies Windows path forms", func(t *testing.T) {
		assert.True(t, isRelativeAttachmentPath(`src\main.go`))
		assert.True(t, isRelativeAttachmentPath(`src/main.go`))
		assert.True(t, isRelativeAttachmentPath(`file.txt`))
		assert.False(t, isRelativeAttachmentPath(``))
		assert.False(t, isRelativeAttachmentPath(`/pkg/api/types.go`))
		assert.False(t, isRelativeAttachmentPath(`\pkg\api\types.go`))
		assert.False(t, isRelativeAttachmentPath(`\workspace\report.txt`))
		assert.False(t, isRelativeAttachmentPath(`C:\workspace\report.txt`))
		assert.False(t, isRelativeAttachmentPath(`C:/workspace/report.txt`))
		assert.False(t, isRelativeAttachmentPath(`C:report.txt`))
	})

	t.Run("attachmentCheckRoot qualifies drive-less rooted roots with DOS drive only", func(t *testing.T) {
		assert.Equal(t, `C:/workspace`, attachmentCheckRoot(`/workspace`, `C:\workspace\report.txt`))
		assert.Equal(t, `D:/scion-volumes`, attachmentCheckRoot(`/scion-volumes`, `D:\scion-volumes\notes.md`))
		assert.Equal(t, `C:\workspace`, attachmentCheckRoot(`\workspace`, `C:\workspace\report.txt`))
		assert.Equal(t, `C:\workspace`, attachmentCheckRoot(`C:\workspace`, `D:\workspace\report.txt`))
		assert.Equal(t, `workspace`, attachmentCheckRoot(`workspace`, `C:\workspace\report.txt`))
		assert.Equal(t, `/workspace`, attachmentCheckRoot(`/workspace`, `\\server\share\workspace\secret.txt`))
		assert.Equal(t, `/workspace`, attachmentCheckRoot(`/workspace`, `\workspace\report.txt`))
	})

	t.Run("drive-less attachment roots accept drive-qualified paths under root and reject outside", func(t *testing.T) {
		workVol := filepath.VolumeName(work)
		volVol := filepath.VolumeName(volumes)
		require.True(t, isDOSDriveVolume(workVol), "expected DOS drive volume on %q", work)
		require.True(t, isDOSDriveVolume(volVol), "expected DOS drive volume on %q", volumes)

		origRoots := attachmentRoots
		attachmentRoots = []string{
			filepath.ToSlash(strings.TrimPrefix(work, workVol)),
			filepath.ToSlash(strings.TrimPrefix(volumes, volVol)),
		}
		t.Cleanup(func() { attachmentRoots = origRoots })

		assert.Equal(t, existing, resolveAttachmentPath(existing))
		assert.Equal(t, "", resolveAttachmentPath(filepath.Join(base, "outside", "secret.txt")))
		assert.Equal(t, "", resolveAttachmentPath(`/pkg/api/types.go`))
		assert.Equal(t, "", resolveAttachmentPath(`\pkg\api\types.go`))
	})

	outDir := filepath.Join(base, "outside")
	outSubDir := filepath.Join(outDir, "sub")
	require.NoError(t, os.MkdirAll(outSubDir, 0o755))
	outFile := filepath.Join(outDir, "secret.txt")
	require.NoError(t, os.WriteFile(outFile, []byte("secret"), 0o644))

	t.Run("rejects symlink escape and symlink dot-dot escape", func(t *testing.T) {
		linkOutFile := filepath.Join(work, "link-out.txt")
		wintest.MustSymlink(t, outFile, linkOutFile)
		assert.Equal(t, "", resolveAttachmentPath(linkOutFile))

		linkOutSub := filepath.Join(work, "link-out-sub")
		wintest.MustSymlink(t, outSubDir, linkOutSub)
		dotDotEscape := linkOutSub + `\..\secret.txt`
		assert.Equal(t, "", resolveAttachmentPath(dotDotEscape))
	})

	t.Run("rejects junction escape and collapses junction dot-dot lexically inside root", func(t *testing.T) {
		outSubFile := filepath.Join(outSubDir, "inside.txt")
		require.NoError(t, os.WriteFile(outSubFile, []byte("secret-sub"), 0o644))

		juncOutSub := filepath.Join(work, "junc-out-sub")
		wintest.MustJunction(t, outSubDir, juncOutSub)
		assert.Equal(t, "", resolveAttachmentPath(filepath.Join(juncOutSub, "inside.txt")))
		assert.Equal(t, "", resolveAttachmentPath(filepath.Join(juncOutSub, "nonexistent.txt")))

		// On Windows, Win32 path normalization collapses ".." lexically before
		// traversing reparse points, and Go 1.23+ reports junctions as
		// fs.ModeIrregular so EvalSymlinks falls back to filepath.Clean. The
		// path therefore collapses to <work>\secret.txt inside work rather than
		// escaping through the junction to <outside>\secret.txt.
		dotDot := juncOutSub + `\..\secret.txt`
		assert.Equal(t, filepath.Join(work, "secret.txt"), resolveAttachmentPath(dotDot))
	})
}
