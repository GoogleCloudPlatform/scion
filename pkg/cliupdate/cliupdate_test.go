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

package cliupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/util/privatefs"
	"github.com/GoogleCloudPlatform/scion/pkg/version/update"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildTarGz(t *testing.T, entries []struct {
	hdr  tar.Header
	body []byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := e.hdr
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Typeflag == tar.TypeReg && h.Size == 0 {
			h.Size = int64(len(e.body))
		}
		require.NoError(t, tw.WriteHeader(&h))
		if len(e.body) > 0 {
			_, err := tw.Write(e.body)
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

func buildZip(t *testing.T, entries []struct {
	name string
	mode os.FileMode
	body []byte
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		fh := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			fh.SetMode(e.mode)
		} else {
			fh.SetMode(0o755)
		}
		w, err := zw.CreateHeader(fh)
		require.NoError(t, err)
		_, err = w.Write(e.body)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func fakeShellBinary(versionTag string) []byte {
	return []byte(fmt.Sprintf("#!/bin/sh\necho '{\"version\":\"%s\"}'\n", versionTag))
}

func TestResolveConfig_PrecedenceAndFailClosed(t *testing.T) {
	globalCfg := &config.V1CLIUpdateConfig{
		Source:     "hub",
		Channel:    "preview",
		Pin:        "v0.9.0",
		GitHubRepo: "org/from-global",
	}
	envMap := map[string]string{
		"SCION_CLI_UPDATE_SOURCE":      "github",
		"SCION_CLI_UPDATE_CHANNEL":     "nightly",
		"SCION_CLI_UPDATE_GITHUB_REPO": "org/from-env",
	}
	getenv := func(k string) string { return envMap[k] }

	// Env overrides global; CLI flags override env.
	cfg, err := ResolveConfig("v0.10.0", FlagOverrides{
		Channel: "stable",
		Version: "v0.11.0",
	}, getenv, globalCfg)
	require.NoError(t, err)
	assert.Equal(t, "github", cfg.Source)
	assert.Equal(t, "stable", cfg.Channel)
	assert.Equal(t, "v0.9.0", cfg.Pin)
	assert.Equal(t, "v0.11.0", cfg.Version)
	assert.Equal(t, "org/from-env", cfg.GitHubRepo)

	// custom_url fails closed (never falls back to github).
	customCfg, err := ResolveConfig("v0.10.0", FlagOverrides{Source: "custom_url"}, nil, nil)
	require.NoError(t, err)
	_, err = NewSource(customCfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "custom_url")
	assert.Contains(t, err.Error(), "no silent fallback")

	// hub fails closed in Phase 1 (never falls back to github).
	hubCfg, err := ResolveConfig("v0.10.0", FlagOverrides{Source: "hub"}, nil, nil)
	require.NoError(t, err)
	_, err = NewSource(hubCfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "hub")
	assert.Contains(t, err.Error(), "no silent fallback")
}

func TestResolveConfig_RejectsInvalidInputs(t *testing.T) {
	// Invalid github_repo.
	for _, badRepo := range []string{
		"owner/../evil",
		"-bad/repo",
		"owner/repo%20x",
		"owner/repo?a=1",
		"owner/repo#frag",
	} {
		_, err := ResolveConfig("v1.0.0", FlagOverrides{}, func(k string) string {
			if k == "SCION_CLI_UPDATE_GITHUB_REPO" {
				return badRepo
			}
			return ""
		}, nil)
		assert.Error(t, err, "badRepo=%q", badRepo)
	}

	// file:// and userinfo in custom_url rejected.
	for _, badURL := range []string{
		"file:///tmp/releases",
		"https://user:secret@example.com/releases",
		"http://example.com/releases",
	} {
		_, err := ResolveConfig("v1.0.0", FlagOverrides{CustomURL: badURL}, nil, nil)
		assert.Error(t, err, "badURL=%q", badURL)
	}
}

func TestGitHubSource_FetchManifestRefusesRedirectsAndBadHosts(t *testing.T) {
	// 302 redirect on LATEST.json must be refused.
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"channels":{"stable":{"version":"v1.2.0"}}}`))
	}))
	defer targetSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL, http.StatusFound)
	}))
	defer redirSrv.Close()

	src := &GitHubSource{
		Repo:              DefaultGitHubRepo,
		ManifestURL:       redirSrv.URL + "/LATEST.json",
		DownloadBaseURL:   redirSrv.URL,
		AllowLoopbackHTTP: true,
	}
	_, err := src.Resolve(context.Background(), ResolveRequest{
		CurrentVersion: "v1.0.0",
		Channel:        "stable",
		GOOS:           "linux",
		GOARCH:         "amd64",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "302")

	// Non-raw.githubusercontent.com host must be rejected when not loopback.
	badHostSrc := &GitHubSource{
		Repo:        DefaultGitHubRepo,
		ManifestURL: "https://evil.example.com/LATEST.json",
	}
	_, err = badHostSrc.Resolve(context.Background(), ResolveRequest{
		CurrentVersion: "v1.0.0",
		Channel:        "stable",
		GOOS:           "linux",
		GOARCH:         "amd64",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "raw.githubusercontent.com")

	// file:// manifest URL rejected.
	fileSrc := &GitHubSource{
		Repo:        DefaultGitHubRepo,
		ManifestURL: "file:///etc/passwd",
	}
	_, err = fileSrc.Resolve(context.Background(), ResolveRequest{
		CurrentVersion: "v1.0.0",
		Channel:        "stable",
		GOOS:           "linux",
		GOARCH:         "amd64",
	})
	require.Error(t, err)
}

func TestGitHubSource_DownloadRedirectStripsSensitiveHeadersAndPinsHost(t *testing.T) {
	var seenHeaders http.Header
	finalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeaders = r.Header.Clone()
		_, _ = w.Write([]byte("ok"))
	}))
	defer finalSrv.Close()

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, finalSrv.URL+"/asset", http.StatusFound)
	}))
	defer redirSrv.Close()

	src := &GitHubSource{AllowLoopbackHTTP: true}
	client := src.hardenedDownloadClient()

	req, err := http.NewRequest(http.MethodGet, redirSrv.URL+"/start", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("Proxy-Authorization", "Basic secret")
	req.Header.Set("Referer", "https://internal.example/")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("X-Scion-Token", "agent-secret")

	resp, err := client.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()

	assert.Empty(t, seenHeaders.Get("Authorization"))
	assert.Empty(t, seenHeaders.Get("Proxy-Authorization"))
	assert.Empty(t, seenHeaders.Get("Referer"))
	assert.Empty(t, seenHeaders.Get("Cookie"))
	assert.Empty(t, seenHeaders.Get("X-Scion-Token"))

	// Production client refuses redirect to non-githubusercontent host.
	prodSrc := &GitHubSource{AllowLoopbackHTTP: false}
	prodClient := prodSrc.hardenedDownloadClient()
	rReq, _ := http.NewRequest(http.MethodGet, "https://evil.example.com/payload", nil)
	err = prodClient.CheckRedirect(rReq, []*http.Request{{}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "githubusercontent.com")

	// Production client allows https://objects.githubusercontent.com up to 5 redirects.
	goodReq, _ := http.NewRequest(http.MethodGet, "https://objects.githubusercontent.com/blob", nil)
	assert.NoError(t, prodClient.CheckRedirect(goodReq, make([]*http.Request, 5)))
	assert.Error(t, prodClient.CheckRedirect(goodReq, make([]*http.Request, 6)))
}

func TestExpectedChecksum_StrictParse(t *testing.T) {
	validHash := sha256Hex([]byte("real-binary"))
	sums := []byte(validHash + "  scion-linux-amd64.tar.gz\n")
	got, err := ExpectedChecksum(sums, "scion-linux-amd64.tar.gz")
	require.NoError(t, err)
	assert.Equal(t, validHash, got)

	// Missing entry.
	_, err = ExpectedChecksum(sums, "scion-darwin-arm64.tar.gz")
	assert.ErrorIs(t, err, ErrChecksumMissing)

	// Conflicting duplicates.
	otherHash := sha256Hex([]byte("different-binary"))
	dup := []byte(validHash + "  scion-linux-amd64.tar.gz\n" + otherHash + " *scion-linux-amd64.tar.gz\n")
	_, err = ExpectedChecksum(dup, "scion-linux-amd64.tar.gz")
	assert.ErrorIs(t, err, ErrChecksumBad)

	// Empty-file hash refused.
	empty := []byte(emptySHA256 + "  scion-linux-amd64.tar.gz\n")
	_, err = ExpectedChecksum(empty, "scion-linux-amd64.tar.gz")
	assert.ErrorIs(t, err, ErrChecksumBad)
}

func TestArchiveExtraction_RejectsUnsafeEntries(t *testing.T) {
	tree, err := privatefs.OpenTree(t.TempDir(), privatefs.TreeOptions{CreateAnchor: true})
	require.NoError(t, err)
	defer func() { _ = tree.Close() }()

	tarCases := []struct {
		name    string
		entries []struct {
			hdr  tar.Header
			body []byte
		}
	}{
		{
			name: "FIFO entry",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "scion", Typeflag: tar.TypeFifo, Mode: 0o600}},
			},
		},
		{
			name: "symlink entry",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "scion", Typeflag: tar.TypeSymlink, Linkname: "/bin/sh"}},
			},
		},
		{
			name: "hardlink entry",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "scion", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"}},
			},
		},
		{
			name: "path traversal",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "../scion", Typeflag: tar.TypeReg, Mode: 0o755}, body: []byte("bad")},
			},
		},
		{
			name: "subdirectory entry",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "bin/scion", Typeflag: tar.TypeReg, Mode: 0o755}, body: []byte("bad")},
			},
		},
		{
			name: "multiple entries",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "scion", Typeflag: tar.TypeReg, Mode: 0o755}, body: []byte("one")},
				{hdr: tar.Header{Name: "extra", Typeflag: tar.TypeReg, Mode: 0o644}, body: []byte("two")},
			},
		},
		{
			name: "exceeds size cap (bomb)",
			entries: []struct {
				hdr  tar.Header
				body []byte
			}{
				{hdr: tar.Header{Name: "scion", Typeflag: tar.TypeReg, Mode: 0o755}, body: bytes.Repeat([]byte("A"), 2048)},
			},
		},
	}

	for i, tc := range tarCases {
		t.Run("tar/"+tc.name, func(t *testing.T) {
			data := buildTarGz(t, tc.entries)
			archivePath := filepath.Join(t.TempDir(), "test.tar.gz")
			require.NoError(t, os.WriteFile(archivePath, data, 0o600))
			err := extractTarGzSingleBinary(archivePath, tree, fmt.Sprintf("tar-%d", i), "scion", 1024)
			assert.ErrorIs(t, err, ErrArchiveInvalid)
		})
	}

	// Zip unsafe entries.
	zipCases := []struct {
		name    string
		entries []struct {
			name string
			mode os.FileMode
			body []byte
		}
	}{
		{
			name: "zip symlink",
			entries: []struct {
				name string
				mode os.FileMode
				body []byte
			}{
				{name: "scion.exe", mode: os.ModeSymlink | 0o777, body: []byte("target")},
			},
		},
		{
			name: "zip traversal",
			entries: []struct {
				name string
				mode os.FileMode
				body []byte
			}{
				{name: "../scion.exe", mode: 0o755, body: []byte("bad")},
			},
		},
		{
			name: "zip multi-entry",
			entries: []struct {
				name string
				mode os.FileMode
				body []byte
			}{
				{name: "scion.exe", mode: 0o755, body: []byte("one")},
				{name: "readme.txt", mode: 0o644, body: []byte("two")},
			},
		},
		{
			name: "zip bomb exceeds cap",
			entries: []struct {
				name string
				mode os.FileMode
				body []byte
			}{
				{name: "scion.exe", mode: 0o755, body: bytes.Repeat([]byte("Z"), 2048)},
			},
		},
	}

	for i, tc := range zipCases {
		t.Run("zip/"+tc.name, func(t *testing.T) {
			data := buildZip(t, tc.entries)
			archivePath := filepath.Join(t.TempDir(), "test.zip")
			require.NoError(t, os.WriteFile(archivePath, data, 0o600))
			err := extractZipSingleBinary(archivePath, tree, fmt.Sprintf("zip-%d", i), "scion.exe", 1024)
			assert.ErrorIs(t, err, ErrArchiveInvalid)
		})
	}
}

func TestYesDoesNotBypassAllowDowngrade(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"channels":{"stable":{"version":"v1.0.0"}}}`))
	}))
	defer srv.Close()

	src := &GitHubSource{
		Repo:              DefaultGitHubRepo,
		ManifestURL:       srv.URL + "/LATEST.json",
		DownloadBaseURL:   srv.URL,
		AllowLoopbackHTTP: true,
	}
	cfg := &EffectiveConfig{
		Source:     SourceGitHub,
		Channel:    "stable",
		GitHubRepo: DefaultGitHubRepo,
	}
	targetPath := filepath.Join(t.TempDir(), "scion")
	require.NoError(t, os.WriteFile(targetPath, []byte("cur"), 0o755))

	// --yes alone MUST NOT bypass --allow-downgrade, even if ConfirmDowngrade returns true.
	_, err := Run(context.Background(), UpdateOptions{
		CurrentVersion: "v2.0.0",
		Config:         cfg,
		Source:         src,
		UpdateDir:      filepath.Join(t.TempDir(), "update"),
		TargetPath:     targetPath,
		Yes:            true,
		AllowDowngrade: false,
		ConfirmDowngrade: func(current, target string) (bool, error) {
			t.Fatal("ConfirmDowngrade must not be called when --yes is set")
			return true, nil
		},
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrDowngradeRefused)
}

func TestURLRedaction(t *testing.T) {
	raw := "https://alice:supersecret@objects.githubusercontent.com/dl/file.tar.gz?jwt=eyJ123&sig=deadbeef&token=tok999#frag"
	redacted := RedactURL(raw)
	assert.Equal(t, "https://objects.githubusercontent.com/dl/file.tar.gz", redacted)
	assert.NotContains(t, redacted, "supersecret")
	assert.NotContains(t, redacted, "eyJ123")
	assert.NotContains(t, redacted, "deadbeef")
	assert.NotContains(t, redacted, "tok999")

	errText := fmt.Sprintf(`Get "%s": dial tcp: i/o timeout`, raw)
	clean := RedactURLInText(errText)
	assert.NotContains(t, clean, "supersecret")
	assert.NotContains(t, clean, "eyJ123")
	assert.NotContains(t, clean, "deadbeef")
	assert.NotContains(t, clean, "tok999")
	assert.Contains(t, clean, "https://objects.githubusercontent.com/dl/file.tar.gz")

	// RedactURL strips ANSI escape sequences and control characters.
	ansiURL := "https://example.com/\x1b[31mred"
	assert.Equal(t, "https://example.com/red", RedactURL(ansiURL))
	assert.NotContains(t, RedactURL(ansiURL), "\x1b")
}

func TestGitHubSource_ResolveValidatesManifestReleaseURL(t *testing.T) {
	badURLs := []string{
		"https://github.com/GoogleCloudPlatform/scion/releases/tag/\x1b[31mv1.2.0",
		"file:///etc/passwd",
		"https://evil.example/releases/v1.2.0",
		"https://user:secret@github.com/GoogleCloudPlatform/scion/releases/tag/v1.2.0",
		"https://github.com/GoogleCloudPlatform/scion/releases/tag/v1.2.0?token=xyz",
		"https://github.com/GoogleCloudPlatform/scion/releases/tag/v1.2.0#frag",
	}

	for _, bad := range badURLs {
		t.Run(StripControlChars(bad), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				encodedURL, mErr := json.Marshal(bad)
				require.NoError(t, mErr)
				payload := fmt.Sprintf(`{"channels":{"stable":{"version":"v1.2.0","url":%s}}}`, encodedURL)
				_, _ = w.Write([]byte(payload))
			}))
			defer srv.Close()

			src := &GitHubSource{
				Repo:              DefaultGitHubRepo,
				ManifestURL:       srv.URL + "/LATEST.json",
				DownloadBaseURL:   srv.URL,
				AllowLoopbackHTTP: true,
			}
			rel, err := src.Resolve(context.Background(), ResolveRequest{
				CurrentVersion: "v1.0.0",
				Channel:        "stable",
				GOOS:           "linux",
				GOARCH:         "amd64",
			})
			require.NoError(t, err)
			expectedFallback := srv.URL + "/" + DefaultGitHubRepo + "/releases/tag/v1.2.0"
			assert.Equal(t, expectedFallback, rel.ReleaseURL)
		})
	}
}

func TestExtractTarGzSingleBinary_BoundsTrailingDecompression(t *testing.T) {
	tree, err := privatefs.OpenTree(t.TempDir(), privatefs.TreeOptions{CreateAnchor: true})
	require.NoError(t, err)
	defer func() { _ = tree.Close() }()

	// Build a valid tar.gz with 3 well-formed PAX extended headers
	// (tar.TypeXHeader, ~512 KiB each, totaling ~1.5 MiB > maxBytes + 1 MiB)
	// preceding a single regular "scion" entry. tar.NewReader.Next() consumes
	// consecutive TypeXHeader blocks internally and yields only the regular
	// "scion" entry, so without the gzip LimitReader extraction decompresses
	// all 1.5 MiB and returns nil.
	const maxBytes int64 = 1024
	body := []byte("valid-binary")
	var singleTar bytes.Buffer
	tw := tar.NewWriter(&singleTar)
	require.NoError(t, tw.WriteHeader(&tar.Header{
		Name:       "scion",
		Typeflag:   tar.TypeReg,
		Mode:       0o755,
		Size:       int64(len(body)),
		Format:     tar.FormatPAX,
		PAXRecords: map[string]string{"SCHILY.xattr.pad": strings.Repeat("a", 512*1024)},
	}))
	_, err = tw.Write(body)
	require.NoError(t, err)
	require.NoError(t, tw.Close())

	// singleTar layout: [TypeXHeader block(s)] [512B scion hdr] [512B scion body] [1024B EOF]
	raw := singleTar.Bytes()
	const tailLen = 512 + 512 + 1024
	require.Greater(t, len(raw), tailLen)
	paxBlocks := raw[:len(raw)-tailLen]
	scionAndEOF := raw[len(raw)-tailLen:]

	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	for i := 0; i < 3; i++ {
		_, err = gz.Write(paxBlocks)
		require.NoError(t, err)
	}
	_, err = gz.Write(scionAndEOF)
	require.NoError(t, err)
	require.NoError(t, gz.Close())

	archivePath := filepath.Join(t.TempDir(), "pax-bomb.tar.gz")
	require.NoError(t, os.WriteFile(archivePath, gzBuf.Bytes(), 0o600))

	err = extractTarGzSingleBinary(archivePath, tree, "scion-out", "scion", maxBytes)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrArchiveInvalid)
}

func TestStripControlCharsAndSanitizeVersion(t *testing.T) {
	malicious := "\x1b[31mv1.0.0\x1b[0m\r\nFAKE\x1b]0;title\x07\x7f"
	stripped := StripControlChars(malicious)
	assert.Equal(t, "v1.0.0FAKE", stripped)
	assert.NotContains(t, stripped, "\x1b")
	assert.NotContains(t, stripped, "\r")
	assert.NotContains(t, stripped, "\n")

	assert.Equal(t, "v1.2.3", SanitizeVersionForDisplay("v1.2.3"))
	assert.Equal(t, "v1.0.0FAKE", SanitizeVersionForDisplay(malicious))
}

func TestBuildSelfCheckEnv_ScrubsLoaderVars(t *testing.T) {
	env := BuildSelfCheckEnv([]string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/user",
		"LD_PRELOAD=/tmp/evil.so",
		"LD_LIBRARY_PATH=/tmp/evil",
		"DYLD_INSERT_LIBRARIES=/tmp/evil.dylib",
		"DYLD_FRAMEWORK_PATH=/tmp/evil",
		"SCION_CLI_MODE=agent",
		"AWS_SECRET_ACCESS_KEY=secret",
	})

	joined := strings.Join(env, "\n")
	assert.Contains(t, joined, "SCION_CLI_MODE=human")
	assert.Contains(t, joined, "PATH=/usr/bin:/bin")
	assert.NotContains(t, joined, "LD_PRELOAD")
	assert.NotContains(t, joined, "LD_LIBRARY_PATH")
	assert.NotContains(t, joined, "DYLD_INSERT_LIBRARIES")
	assert.NotContains(t, joined, "DYLD_FRAMEWORK_PATH")
	assert.NotContains(t, joined, "AWS_SECRET_ACCESS_KEY")
	assert.NotContains(t, joined, "SCION_CLI_MODE=agent")
}

func TestDetectPackageManager(t *testing.T) {
	assert.NotNil(t, DetectPackageManager("/opt/homebrew/Cellar/scion/1.0.0/bin/scion", "darwin"))
	assert.NotNil(t, DetectPackageManager("/usr/local/Cellar/scion/1.0.0/bin/scion", "darwin"))
	assert.NotNil(t, DetectPackageManager(`C:\Users\me\scoop\apps\scion\current\scion.exe`, "windows"))
	assert.NotNil(t, DetectPackageManager(`C:\Users\me\AppData\Local\Microsoft\WinGet\Packages\Scion\scion.exe`, "windows"))
	assert.NotNil(t, DetectPackageManager("/usr/bin/scion", "linux"))
	assert.Nil(t, DetectPackageManager("/home/me/.local/bin/scion", "linux"))
}

type staticUpdateSource struct {
	rel     *ResolvedRelease
	sums    []byte
	archive []byte
}

func (s *staticUpdateSource) Name() string { return s.rel.Source }
func (s *staticUpdateSource) Resolve(context.Context, ResolveRequest) (*ResolvedRelease, error) {
	return s.rel, nil
}
func (s *staticUpdateSource) OpenChecksums(context.Context, *ResolvedRelease) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.sums)), nil
}
func (s *staticUpdateSource) OpenAsset(context.Context, *ResolvedRelease) (io.ReadCloser, int64, error) {
	return io.NopCloser(bytes.NewReader(s.archive)), int64(len(s.archive)), nil
}

func TestVerifier_ChecksumMismatchAndExpectedSHADisagreement(t *testing.T) {
	archiveBytes := buildTarGz(t, []struct {
		hdr  tar.Header
		body []byte
	}{
		{hdr: tar.Header{Name: "scion", Mode: 0o755}, body: []byte("real-payload")},
	})
	wrongHash := sha256Hex([]byte("different-payload"))
	rightHash := sha256Hex(archiveBytes)

	// 1. SHA256SUMS hash disagrees with served archive bytes.
	t.Run("archive hash mismatch leaves target and staging clean", func(t *testing.T) {
		binDir := t.TempDir()
		targetPath := filepath.Join(binDir, "scion")
		origBytes := []byte("original-binary-bytes")
		require.NoError(t, os.WriteFile(targetPath, origBytes, 0o755))

		updateDir := filepath.Join(t.TempDir(), "update")
		src := &staticUpdateSource{
			rel: &ResolvedRelease{
				Source:    SourceGitHub,
				Origin:    "github",
				Tag:       "v1.1.0",
				Channel:   "stable",
				AssetName: "scion-linux-amd64.tar.gz",
			},
			sums:    []byte(wrongHash + "  scion-linux-amd64.tar.gz\n"),
			archive: archiveBytes,
		}
		_, err := Run(context.Background(), UpdateOptions{
			CurrentVersion: "v1.0.0",
			Config:         &EffectiveConfig{Source: SourceGitHub, Channel: "stable", GitHubRepo: DefaultGitHubRepo},
			Source:         src,
			UpdateDir:      updateDir,
			TargetPath:     targetPath,
			GOOS:           "linux",
			GOARCH:         "amd64",
			Yes:            true,
			Verifier: &Verifier{
				SelfCheckFn: func(context.Context, string, string) error { return nil },
			},
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrChecksumMismatch)

		got, rerr := os.ReadFile(targetPath)
		require.NoError(t, rerr)
		assert.Equal(t, origBytes, got, "target binary must remain unchanged")

		stagingEntries, _ := os.ReadDir(filepath.Join(updateDir, stagingSubdir))
		assert.Empty(t, stagingEntries, "no staged binary or run directory should be left behind")
	})

	// 2. Manifest ExpectedSHA disagrees with SHA256SUMS.
	t.Run("manifest ExpectedSHA disagrees with SHA256SUMS", func(t *testing.T) {
		tree, err := privatefs.OpenTree(t.TempDir(), privatefs.TreeOptions{CreateAnchor: true})
		require.NoError(t, err)
		defer func() { _ = tree.Close() }()

		src := &staticUpdateSource{
			rel: &ResolvedRelease{
				Source:      SourceHub,
				Origin:      "github_mirror",
				Tag:         "v1.1.0",
				Channel:     "stable",
				AssetName:   "scion-linux-amd64.tar.gz",
				ExpectedSHA: wrongHash,
			},
			sums:    []byte(rightHash + "  scion-linux-amd64.tar.gz\n"),
			archive: archiveBytes,
		}
		v := &Verifier{SelfCheckFn: func(context.Context, string, string) error { return nil }}
		_, err = v.VerifyAndStage(context.Background(), src, src.rel, tree, "run-mismatch", "scion")
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrChecksumMismatch)
	})
}

func TestVerifier_RejectsOversizedArchive(t *testing.T) {
	tree, err := privatefs.OpenTree(t.TempDir(), privatefs.TreeOptions{CreateAnchor: true})
	require.NoError(t, err)
	defer func() { _ = tree.Close() }()

	oversized := bytes.Repeat([]byte("X"), 1024)
	src := &staticUpdateSource{
		rel: &ResolvedRelease{
			Source:    SourceGitHub,
			Origin:    "github",
			Tag:       "v1.1.0",
			Channel:   "stable",
			AssetName: "scion-linux-amd64.tar.gz",
		},
		sums:    []byte(sha256Hex(oversized) + "  scion-linux-amd64.tar.gz\n"),
		archive: oversized,
	}
	v := &Verifier{
		MaxArchiveBytes: 512,
		SelfCheckFn:     func(context.Context, string, string) error { return nil },
	}
	_, err = v.VerifyAndStage(context.Background(), src, src.rel, tree, "run-oversize", "scion")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds size limit")
}

func TestRun_ConfirmApplyCancelLeavesTargetUntouched(t *testing.T) {
	binDir := t.TempDir()
	targetPath := filepath.Join(binDir, "scion")
	origBytes := []byte("original-binary")
	require.NoError(t, os.WriteFile(targetPath, origBytes, 0o755))

	src := &staticUpdateSource{
		rel: &ResolvedRelease{
			Source:    SourceGitHub,
			Origin:    "github",
			Tag:       "v1.1.0",
			Channel:   "stable",
			AssetName: "scion-linux-amd64.tar.gz",
		},
	}

	called := false
	_, err := Run(context.Background(), UpdateOptions{
		CurrentVersion: "v1.0.0",
		Config:         &EffectiveConfig{Source: SourceGitHub, Channel: "stable", GitHubRepo: DefaultGitHubRepo},
		Source:         src,
		UpdateDir:      filepath.Join(t.TempDir(), "update"),
		TargetPath:     targetPath,
		GOOS:           "linux",
		GOARCH:         "amd64",
		Yes:            false,
		ConfirmApply: func(current, target, source string) (bool, error) {
			called = true
			assert.Equal(t, "v1.0.0", current)
			assert.Equal(t, "v1.1.0", target)
			assert.Equal(t, SourceGitHub, source)
			return false, nil
		},
	})
	require.Error(t, err)
	assert.True(t, called)
	assert.Contains(t, err.Error(), "cancelled")

	got, rerr := os.ReadFile(targetPath)
	require.NoError(t, rerr)
	assert.Equal(t, origBytes, got)
}

func TestCrossChannelAndDevBuild_FailClosedDowngradeGuardAndCheckConsistency(t *testing.T) {
	archiveBytes := buildTarGz(t, []struct {
		hdr  tar.Header
		body []byte
	}{
		{hdr: tar.Header{Name: "scion", Mode: 0o755}, body: []byte("new-binary")},
	})
	archiveHash := sha256Hex(archiveBytes)

	makeSource := func(tag, channel string, publishedAt time.Time) *staticUpdateSource {
		return &staticUpdateSource{
			rel: &ResolvedRelease{
				Source:      SourceGitHub,
				Origin:      "github",
				Tag:         tag,
				Channel:     channel,
				PublishedAt: publishedAt,
				AssetName:   "scion-linux-amd64.tar.gz",
			},
			sums:    []byte(archiveHash + "  scion-linux-amd64.tar.gz\n"),
			archive: archiveBytes,
		}
	}

	// 1. Stable -> older-dated nightly (PublishedAt < CurrentDate) with --yes and no --allow-downgrade -> refused.
	t.Run("stable to older-dated nightly refused without allow-downgrade", func(t *testing.T) {
		targetPath := filepath.Join(t.TempDir(), "scion")
		origBytes := []byte("stable-binary")
		require.NoError(t, os.WriteFile(targetPath, origBytes, 0o755))

		src := makeSource("nightly-20260101.1", "nightly", time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC))
		cfg := &EffectiveConfig{Source: SourceGitHub, Channel: "nightly", GitHubRepo: DefaultGitHubRepo}
		_, err := Run(context.Background(), UpdateOptions{
			CurrentVersion: "v1.2.0",
			CurrentDate:    time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
			Config:         cfg,
			Source:         src,
			UpdateDir:      filepath.Join(t.TempDir(), "update"),
			TargetPath:     targetPath,
			GOOS:           "linux",
			GOARCH:         "amd64",
			Yes:            true,
			AllowDowngrade: false,
			Verifier:       &Verifier{SelfCheckFn: func(context.Context, string, string) error { return nil }},
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDowngradeRefused)

		got, rerr := os.ReadFile(targetPath)
		require.NoError(t, rerr)
		assert.Equal(t, origBytes, got, "target binary must remain untouched")
	})

	// 2. Stable -> cross-channel preview without dates (ClassUnknown) refused fail-closed, allowed with --allow-downgrade.
	t.Run("stable to cross-channel preview ClassUnknown fail-closed and allowed with flag", func(t *testing.T) {
		targetPath := filepath.Join(t.TempDir(), "scion")
		origBytes := []byte("stable-binary")
		require.NoError(t, os.WriteFile(targetPath, origBytes, 0o755))

		src := makeSource("v1.1.0-preview.3", "preview", time.Time{})
		cfg := &EffectiveConfig{Source: SourceGitHub, Channel: "preview", GitHubRepo: DefaultGitHubRepo}
		baseOpts := UpdateOptions{
			CurrentVersion: "v1.2.0",
			Config:         cfg,
			Source:         src,
			UpdateDir:      filepath.Join(t.TempDir(), "update"),
			TargetPath:     targetPath,
			GOOS:           "linux",
			GOARCH:         "amd64",
			DryRun:         true,
			Yes:            true,
			Verifier:       &Verifier{SelfCheckFn: func(context.Context, string, string) error { return nil }},
		}

		// Refused without --allow-downgrade even when --yes is set.
		_, err := Run(context.Background(), baseOpts)
		require.Error(t, err)
		assert.ErrorIs(t, err, ErrDowngradeRefused)

		// Allowed with --allow-downgrade; Check and Run(DryRun) report consistent availability & class.
		baseOpts.AllowDowngrade = true
		dryRes, err := Run(context.Background(), baseOpts)
		require.NoError(t, err)
		assert.Equal(t, string(update.ClassUnknown), dryRes.CompareClass)
		assert.True(t, dryRes.UpdateAvailable)

		checkRes, err := Check(context.Background(), baseOpts)
		require.NoError(t, err)
		assert.Equal(t, dryRes.CompareClass, checkRes.CompareClass)
		assert.Equal(t, dryRes.UpdateAvailable, checkRes.UpdateAvailable)
	})

	// 3. Dev / empty build -> release refused fail-closed without --allow-downgrade, allowed with --allow-downgrade; Check and Run(DryRun) consistent.
	for _, devVer := range []string{"", "dev"} {
		t.Run("dev build ("+devVer+") fail-closed and Check/DryRun consistent", func(t *testing.T) {
			targetPath := filepath.Join(t.TempDir(), "scion")
			require.NoError(t, os.WriteFile(targetPath, []byte("dev-binary"), 0o755))

			src := makeSource("v1.2.0", "stable", time.Time{})
			cfg := &EffectiveConfig{Source: SourceGitHub, Channel: "stable", GitHubRepo: DefaultGitHubRepo}
			opts := UpdateOptions{
				CurrentVersion: devVer,
				Config:         cfg,
				Source:         src,
				UpdateDir:      filepath.Join(t.TempDir(), "update"),
				TargetPath:     targetPath,
				GOOS:           "linux",
				GOARCH:         "amd64",
				DryRun:         true,
				Yes:            true,
				Verifier:       &Verifier{SelfCheckFn: func(context.Context, string, string) error { return nil }},
			}

			_, err := Run(context.Background(), opts)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrDowngradeRefused)

			opts.AllowDowngrade = true
			dryRes, err := Run(context.Background(), opts)
			require.NoError(t, err)
			assert.Equal(t, string(update.ClassUnknown), dryRes.CompareClass)
			assert.True(t, dryRes.UpdateAvailable)

			checkRes, err := Check(context.Background(), opts)
			require.NoError(t, err)
			assert.Equal(t, dryRes.CompareClass, checkRes.CompareClass)
			assert.Equal(t, dryRes.UpdateAvailable, checkRes.UpdateAvailable)
		})
	}
}
