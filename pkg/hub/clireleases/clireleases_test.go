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

package clireleases

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/maintenance"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// --- Test doubles ---

type memSettingStore struct {
	mu       sync.Mutex
	rows     map[string]*store.HubSetting
	failNext map[string]error
}

func newMemSettingStore() *memSettingStore {
	return &memSettingStore{
		rows:     map[string]*store.HubSetting{},
		failNext: map[string]error{},
	}
}

func (m *memSettingStore) GetHubSetting(_ context.Context, section string) (*store.HubSetting, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row, ok := m.rows[section]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := *row
	cp.Value = append(json.RawMessage(nil), row.Value...)
	return &cp, nil
}

func (m *memSettingStore) UpsertHubSetting(_ context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, source string) (*store.HubSetting, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err, ok := m.failNext[section]; ok {
		delete(m.failNext, section)
		return nil, err
	}
	cur, exists := m.rows[section]
	var curRev int64
	if exists {
		curRev = cur.Revision
	}
	if expectedRevision != curRev {
		return nil, store.ErrRevisionConflict
	}
	next := &store.HubSetting{
		Section:   section,
		Value:     append(json.RawMessage(nil), value...),
		Revision:  curRev + 1,
		UpdatedBy: updatedBy,
		UpdatedAt: time.Now().UTC(),
	}
	m.rows[section] = next
	cp := *next
	return &cp, nil
}

type spyStorage struct {
	storage.Storage
	mu        sync.Mutex
	calls     int
	downloadF func(ctx context.Context, objectPath string) (io.ReadCloser, *storage.Object, error)
}

func (s *spyStorage) touch() {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
}

func (s *spyStorage) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *spyStorage) Upload(ctx context.Context, objectPath string, reader io.Reader, opts storage.UploadOptions) (*storage.Object, error) {
	s.touch()
	return s.Storage.Upload(ctx, objectPath, reader, opts)
}

func (s *spyStorage) Download(ctx context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	s.touch()
	if s.downloadF != nil {
		return s.downloadF(ctx, objectPath)
	}
	return s.Storage.Download(ctx, objectPath)
}

func (s *spyStorage) DeletePrefix(ctx context.Context, prefix string) error {
	s.touch()
	return s.Storage.DeletePrefix(ctx, prefix)
}

type fakeReleaseSource struct {
	releases       map[string]*maintenance.Release
	err            error
	onReleaseByTag func(ctx context.Context, tag string)
}

func (f *fakeReleaseSource) ReleaseByTag(ctx context.Context, tag string) (*maintenance.Release, error) {
	if f.onReleaseByTag != nil {
		f.onReleaseByTag(ctx, tag)
	}
	if f.err != nil {
		return nil, f.err
	}
	rel, ok := f.releases[tag]
	if !ok {
		return nil, maintenance.ErrReleaseNotFound
	}
	return rel, nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type testDeps struct {
	expEnabled bool
	st         *memSettingStore
	stor       storage.Storage
	hubVersion string
	repo       string
	relSrc     maintenance.ReleaseSource
	dlClient   *http.Client
	mu         sync.Mutex
	audits     []*AuditEvent
	now        time.Time
}

func (d *testDeps) ExperimentEnabled(name string) bool {
	return name == experiments.HubCLIReleases && d.expEnabled
}
func (d *testDeps) Store() HubSettingStore                   { return d.st }
func (d *testDeps) Storage() storage.Storage                 { return d.stor }
func (d *testDeps) HubVersion() string                       { return d.hubVersion }
func (d *testDeps) GitHubRepo() string                       { return d.repo }
func (d *testDeps) ReleaseSource() maintenance.ReleaseSource { return d.relSrc }
func (d *testDeps) DownloadClient() *http.Client             { return d.dlClient }
func (d *testDeps) Logger() *slog.Logger                     { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
func (d *testDeps) Now() time.Time {
	if d.now.IsZero() {
		return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	}
	return d.now
}
func (d *testDeps) Audit(_ context.Context, ev *AuditEvent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cp := *ev
	d.audits = append(d.audits, &cp)
}

func (d *testDeps) AuditEvents() []*AuditEvent {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]*AuditEvent, len(d.audits))
	copy(out, d.audits)
	return out
}

type testHandlerDeps struct {
	userErr int
	caller  Caller
}

func (d testHandlerDeps) RequireUserIdentity(w http.ResponseWriter, _ *http.Request) (Caller, bool) {
	if d.userErr == http.StatusUnauthorized {
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "Authentication required")
		return Caller{}, false
	}
	if d.userErr == http.StatusForbidden {
		writeAPIError(w, http.StatusForbidden, "forbidden", "User identity required")
		return Caller{}, false
	}
	return d.caller, true
}

func (d testHandlerDeps) AdminCaller(_ *http.Request) Caller {
	return d.caller
}

// --- Archive builders ---

func makeValidTarGz(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     name,
		Mode:     0o755,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeValidZip(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
	hdr.SetMode(0o755)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func newLocalTestEnv(t *testing.T) (*Service, *Handlers, *testDeps, *spyStorage) {
	t.Helper()
	local, err := storage.NewLocal(storage.Config{
		Provider:  storage.ProviderLocal,
		LocalPath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	spy := &spyStorage{Storage: local}
	deps := &testDeps{
		expEnabled: true,
		st:         newMemSettingStore(),
		stor:       spy,
		hubVersion: "v0.12.0",
		repo:       "GoogleCloudPlatform/scion",
	}
	svc := NewService(deps)
	h := NewHandlers(svc, testHandlerDeps{caller: Caller{UserID: "u-1", Email: "admin@example.com"}})
	return svc, h, deps, spy
}

// --- Tests ---

func TestInputValidation_RejectsTraversalBeforeStorage(t *testing.T) {
	svc, h, _, spy := newLocalTestEnv(t)
	ctx := context.Background()

	badTags := []string{
		"",
		"../v0.12.0",
		"v0.12.0/../secret",
		`v0.12.0\..\secret`,
		"v0.12.0%2fsecret",
		"v0.12.0+build1",
		"v0.12.0\x00evil",
		"dev",
		"latest",
	}
	for _, tag := range badTags {
		if err := ValidateTag(tag); err == nil {
			t.Errorf("ValidateTag(%q) = nil, want error", tag)
		}
		if _, _, err := svc.OpenChecksums(ctx, tag); !errors.Is(err, ErrInvalidTag) {
			t.Errorf("OpenChecksums(%q) err = %v, want ErrInvalidTag", tag, err)
		}
		if _, _, _, _, err := svc.OpenAsset(ctx, tag, "linux", "amd64"); !errors.Is(err, ErrInvalidTag) {
			t.Errorf("OpenAsset(%q) err = %v, want ErrInvalidTag", tag, err)
		}
		if _, _, err := svc.UploadAsset(ctx, tag, "linux", "amd64", bytes.NewReader([]byte("x")), "a", "u"); !errors.Is(err, ErrInvalidTag) {
			t.Errorf("UploadAsset(%q) err = %v, want ErrInvalidTag", tag, err)
		}
		if err := svc.DeleteRelease(ctx, tag, true, "a", "u"); !errors.Is(err, ErrInvalidTag) {
			t.Errorf("DeleteRelease(%q) err = %v, want ErrInvalidTag", tag, err)
		}
		if _, err := svc.MirrorRelease(ctx, tag, "a", "u"); tag != "" && !errors.Is(err, ErrInvalidTag) {
			t.Errorf("MirrorRelease(%q) err = %v, want ErrInvalidTag", tag, err)
		}

		// HTTP manifest ?tag=
		if tag != "" && !strings.ContainsAny(tag, "\x00") {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/cli-releases/manifest?tag="+tag, nil)
			h.HandleManifest(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("HandleManifest(tag=%q) status = %d, want 400", tag, rec.Code)
			}
		}
	}

	badTargets := [][2]string{
		{"", "amd64"},
		{"linux", ""},
		{"freebsd", "amd64"},
		{"linux", "386"},
		{"../linux", "amd64"},
		{"linux", "amd64/../../etc"},
		{"windows", "arm"},
	}
	for _, pair := range badTargets {
		if _, ok := LookupTarget(pair[0], pair[1]); ok {
			t.Errorf("LookupTarget(%q, %q) = true, want false", pair[0], pair[1])
		}
		if _, _, _, _, err := svc.OpenAsset(ctx, "v0.12.0", pair[0], pair[1]); !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("OpenAsset(v0.12.0, %q, %q) err = %v, want ErrInvalidTarget", pair[0], pair[1], err)
		}
		if _, _, err := svc.UploadAsset(ctx, "v0.12.0", pair[0], pair[1], bytes.NewReader([]byte("x")), "a", "u"); !errors.Is(err, ErrInvalidTarget) {
			t.Errorf("UploadAsset(v0.12.0, %q, %q) err = %v, want ErrInvalidTarget", pair[0], pair[1], err)
		}
	}

	if got := spy.CallCount(); got != 0 {
		t.Fatalf("storage was called %d times on invalid inputs; want 0", got)
	}
}

func TestValidateArchive_RejectsMaliciousEntriesAndBombs(t *testing.T) {
	linuxTarget, _ := LookupTarget("linux", "amd64")
	winTarget, _ := LookupTarget("windows", "amd64")

	// Valid archives pass.
	validTgz := makeValidTarGz(t, "scion", []byte("#!/bin/sh\necho v0.12.0\n"))
	if err := ValidateArchive(bytes.NewReader(validTgz), int64(len(validTgz)), linuxTarget); err != nil {
		t.Fatalf("valid tar.gz rejected: %v", err)
	}
	validZip := makeValidZip(t, "scion.exe", []byte("MZ-fake-pe"))
	if err := ValidateArchive(bytes.NewReader(validZip), int64(len(validZip)), winTarget); err != nil {
		t.Fatalf("valid zip rejected: %v", err)
	}

	// Wrong format (zip uploaded for linux).
	if err := ValidateArchive(bytes.NewReader(validZip), int64(len(validZip)), linuxTarget); !errors.Is(err, ErrInvalidArchive) {
		t.Errorf("zip for linux: err = %v, want ErrInvalidArchive", err)
	}

	// Tar malicious entry types: symlink, hardlink, FIFO, char device, traversal, multi-entry.
	tarCases := []struct {
		name  string
		build func(*tar.Writer)
	}{
		{
			name: "symlink",
			build: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "scion", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
			},
		},
		{
			name: "hardlink",
			build: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "scion", Typeflag: tar.TypeLink, Linkname: "/etc/passwd"})
			},
		},
		{
			name: "fifo",
			build: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "scion", Typeflag: tar.TypeFifo, Mode: 0o600})
			},
		},
		{
			name: "path_traversal",
			build: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "../scion", Typeflag: tar.TypeReg, Mode: 0o755, Size: 3})
				_, _ = tw.Write([]byte("abc"))
			},
		},
		{
			name: "subdirectory",
			build: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "bin/scion", Typeflag: tar.TypeReg, Mode: 0o755, Size: 3})
				_, _ = tw.Write([]byte("abc"))
			},
		},
		{
			name: "multi_entry",
			build: func(tw *tar.Writer) {
				_ = tw.WriteHeader(&tar.Header{Name: "scion", Typeflag: tar.TypeReg, Mode: 0o755, Size: 3})
				_, _ = tw.Write([]byte("abc"))
				_ = tw.WriteHeader(&tar.Header{Name: "extra", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3})
				_, _ = tw.Write([]byte("xyz"))
			},
		},
	}
	for _, tc := range tarCases {
		t.Run("tar_"+tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			tc.build(tw)
			_ = tw.Close()
			_ = gz.Close()
			if err := ValidateArchive(bytes.NewReader(buf.Bytes()), int64(buf.Len()), linuxTarget); !errors.Is(err, ErrInvalidArchive) {
				t.Errorf("%s: err = %v, want ErrInvalidArchive", tc.name, err)
			}
		})
	}

	// Zip symlink and multi-entry.
	t.Run("zip_symlink", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		hdr := &zip.FileHeader{Name: "scion.exe", Method: zip.Deflate}
		hdr.SetMode(os.ModeSymlink | 0o777)
		w, _ := zw.CreateHeader(hdr)
		_, _ = w.Write([]byte("/etc/passwd"))
		_ = zw.Close()
		if err := ValidateArchive(bytes.NewReader(buf.Bytes()), int64(buf.Len()), winTarget); !errors.Is(err, ErrInvalidArchive) {
			t.Errorf("zip symlink: err = %v, want ErrInvalidArchive", err)
		}
	})
	t.Run("zip_multi_entry", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, n := range []string{"scion.exe", "README.txt"} {
			hdr := &zip.FileHeader{Name: n, Method: zip.Deflate}
			hdr.SetMode(0o755)
			w, _ := zw.CreateHeader(hdr)
			_, _ = w.Write([]byte("data"))
		}
		_ = zw.Close()
		if err := ValidateArchive(bytes.NewReader(buf.Bytes()), int64(buf.Len()), winTarget); !errors.Is(err, ErrInvalidArchive) {
			t.Errorf("zip multi-entry: err = %v, want ErrInvalidArchive", err)
		}
	})

	// Zip bomb: 256 MiB + 4 KiB of zeroes compresses tiny (~260 KiB) but exceeds MaxUncompressedBytes.
	t.Run("zip_bomb", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		hdr := &zip.FileHeader{Name: "scion.exe", Method: zip.Deflate}
		hdr.SetMode(0o755)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		chunk := make([]byte, 1<<20) // 1 MiB of zeroes
		for i := 0; i < 257; i++ {
			if _, err := w.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := ValidateArchive(bytes.NewReader(buf.Bytes()), int64(buf.Len()), winTarget); !errors.Is(err, ErrInvalidArchive) {
			t.Errorf("zip bomb: err = %v, want ErrInvalidArchive", err)
		}
	})
}

func TestUploadAsset_OversizedRejectedBeforeStorage(t *testing.T) {
	_, h, _, spy := newLocalTestEnv(t)

	// Streaming reader of MaxUploadBytes + 1024 zeroes (no large RAM allocation).
	bigBody := io.LimitReader(zeroReader{}, MaxUploadBytes+1024)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/maintenance/cli-releases/v0.12.0/assets/linux/amd64", bigBody)
	req.SetPathValue("tag", "v0.12.0")
	req.SetPathValue("os", "linux")
	req.SetPathValue("arch", "amd64")
	rec := httptest.NewRecorder()
	h.HandleAdminUploadAsset(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload status = %d, want 413; body=%s", rec.Code, rec.Body.String())
	}
	if spy.CallCount() != 0 {
		t.Fatalf("storage called %d times on oversized upload; want 0", spy.CallCount())
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestUploadDownloadAndHeaders_LocalStorage(t *testing.T) {
	svc, h, deps, _ := newLocalTestEnv(t)
	ctx := context.Background()

	// Enable hosting.
	enabled := true
	_, _, err := svc.UpdateConfig(ctx, UpdateConfigRequest{Enabled: &enabled}, "admin@example.com", "u-1")
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	tgz := makeValidTarGz(t, "scion", []byte("fake-scion-linux-amd64-v0.12.0"))
	rec, asset, err := svc.UploadAsset(ctx, "v0.12.0", "linux", "amd64", bytes.NewReader(tgz), "admin@example.com", "u-1")
	if err != nil {
		t.Fatalf("UploadAsset: %v", err)
	}
	if rec.Origin != OriginAdminUpload {
		t.Errorf("origin = %q, want %q", rec.Origin, OriginAdminUpload)
	}
	if asset.SHA256 != sha256Hex(tgz) {
		t.Errorf("sha256 = %q, want %q", asset.SHA256, sha256Hex(tgz))
	}

	// Verify manifest response.
	mRec := httptest.NewRecorder()
	h.HandleManifest(mRec, httptest.NewRequest(http.MethodGet, "/api/v1/cli-releases/manifest", nil))
	if mRec.Code != http.StatusOK {
		t.Fatalf("HandleManifest status = %d, want 200; body=%s", mRec.Code, mRec.Body.String())
	}
	var manifest ManifestResponse
	if err := json.Unmarshal(mRec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if manifest.Version != "v0.12.0" || manifest.Origin != OriginAdminUpload {
		t.Errorf("manifest = %+v", manifest)
	}
	if manifest.ChecksumsURL != "/api/v1/cli-releases/v0.12.0/SHA256SUMS" {
		t.Errorf("checksums_url = %q", manifest.ChecksumsURL)
	}

	// Verify SHA256SUMS hardened headers & content.
	sRec := httptest.NewRecorder()
	sReq := httptest.NewRequest(http.MethodGet, "/api/v1/cli-releases/v0.12.0/SHA256SUMS", nil)
	sReq.SetPathValue("tag", "v0.12.0")
	h.HandleChecksums(sRec, sReq)
	if sRec.Code != http.StatusOK {
		t.Fatalf("HandleChecksums status = %d, want 200", sRec.Code)
	}
	assertHardenedHeaders(t, sRec.Header(), "SHA256SUMS")
	if !strings.Contains(sRec.Body.String(), asset.SHA256+"  scion-linux-amd64.tar.gz") {
		t.Errorf("SHA256SUMS body missing expected line: %q", sRec.Body.String())
	}

	// Verify asset download hardened headers & exact bytes.
	aRec := httptest.NewRecorder()
	aReq := httptest.NewRequest(http.MethodGet, "/api/v1/cli-releases/v0.12.0/assets/linux/amd64", nil)
	aReq.SetPathValue("tag", "v0.12.0")
	aReq.SetPathValue("os", "linux")
	aReq.SetPathValue("arch", "amd64")
	h.HandleAssetDownload(aRec, aReq)
	if aRec.Code != http.StatusOK {
		t.Fatalf("HandleAssetDownload status = %d, want 200", aRec.Code)
	}
	assertHardenedHeaders(t, aRec.Header(), "scion-linux-amd64.tar.gz")
	if aRec.Header().Get("ETag") != fmt.Sprintf("%q", asset.SHA256) {
		t.Errorf("ETag = %q, want %q", aRec.Header().Get("ETag"), fmt.Sprintf("%q", asset.SHA256))
	}
	if !bytes.Equal(aRec.Body.Bytes(), tgz) {
		t.Errorf("downloaded bytes mismatch")
	}

	// Verify audit events emitted (config_changed + asset_uploaded).
	events := deps.AuditEvents()
	if len(events) != 2 {
		t.Fatalf("audit events = %d, want 2", len(events))
	}
	if events[0].Kind != AuditKindConfigChanged || events[1].Kind != AuditKindAssetUploaded {
		t.Errorf("unexpected audit kinds: %+v, %+v", events[0], events[1])
	}
	if events[1].SHA256 != asset.SHA256 || events[1].OS != "linux" || events[1].Arch != "amd64" {
		t.Errorf("unexpected asset_uploaded audit fields: %+v", events[1])
	}
}

func assertHardenedHeaders(t *testing.T, hdr http.Header, wantFilename string) {
	t.Helper()
	wantCD := fmt.Sprintf("attachment; filename=%q", wantFilename)
	if got := hdr.Get("Content-Disposition"); got != wantCD {
		t.Errorf("Content-Disposition = %q, want %q", got, wantCD)
	}
	if got := hdr.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := hdr.Get("Content-Security-Policy"); got != "sandbox" {
		t.Errorf("Content-Security-Policy = %q, want sandbox", got)
	}
	if got := hdr.Get("Cache-Control"); got != "private, no-store" {
		t.Errorf("Cache-Control = %q, want private, no-store", got)
	}
}

func TestMirrorRelease_VerifiesChecksumsAndNeverOverwritesAdminUpload(t *testing.T) {
	svc, _, deps, _ := newLocalTestEnv(t)
	ctx := context.Background()

	tag := "v0.12.0"
	prefix := fmt.Sprintf("https://github.com/GoogleCloudPlatform/scion/releases/download/%s/", tag)
	payloads := map[string][]byte{}
	var sumsBuf bytes.Buffer
	ghAssets := make([]maintenance.ReleaseAsset, 0, len(AllowedTargets)+1)

	for _, target := range AllowedTargets {
		var data []byte
		if target.ArchiveFormat == "tar.gz" {
			data = makeValidTarGz(t, target.BinaryName, []byte("bin-"+target.Key()))
		} else {
			data = makeValidZip(t, target.BinaryName, []byte("bin-"+target.Key()))
		}
		payloads[target.Filename] = data
		fmt.Fprintf(&sumsBuf, "%s  %s\n", sha256Hex(data), target.Filename)
		ghAssets = append(ghAssets, maintenance.ReleaseAsset{
			Name: target.Filename,
			URL:  prefix + target.Filename,
			Size: int64(len(data)),
		})
	}
	payloads["SHA256SUMS"] = sumsBuf.Bytes()
	ghAssets = append(ghAssets, maintenance.ReleaseAsset{
		Name: "SHA256SUMS",
		URL:  prefix + "SHA256SUMS",
		Size: int64(sumsBuf.Len()),
	})

	deps.relSrc = &fakeReleaseSource{
		releases: map[string]*maintenance.Release{
			tag: {
				Tag:         tag,
				PublishedAt: time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC),
				Assets:      ghAssets,
			},
		},
	}

	// Simulate github.com -> objects.githubusercontent.com redirect.
	deps.dlClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "github.com" {
				name := strings.TrimPrefix(r.URL.Path, "/GoogleCloudPlatform/scion/releases/download/"+tag+"/")
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://objects.githubusercontent.com/assets/" + name}},
					Body:       io.NopCloser(bytes.NewReader(nil)),
				}, nil
			}
			if r.URL.Host == "objects.githubusercontent.com" {
				if r.Header.Get("Authorization") != "" {
					t.Errorf("Authorization header leaked to objects.githubusercontent.com")
				}
				name := strings.TrimPrefix(r.URL.Path, "/assets/")
				b, ok := payloads[name]
				if !ok {
					return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(bytes.NewReader(nil))}, nil
				}
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(b)),
					Body:          io.NopCloser(bytes.NewReader(b)),
				}, nil
			}
			return nil, fmt.Errorf("unexpected host %s", r.URL.Host)
		}),
	}

	rec, err := svc.MirrorRelease(ctx, tag, "admin@example.com", "u-1")
	if err != nil {
		t.Fatalf("MirrorRelease: %v", err)
	}
	if rec.Origin != OriginGitHubMirror || len(rec.Assets) != len(AllowedTargets) {
		t.Fatalf("unexpected mirrored release: %+v", rec)
	}

	// Now upload an admin asset for v0.12.1 and verify MirrorRelease refuses to overwrite it.
	adminTag := "v0.12.1"
	adminTgz := makeValidTarGz(t, "scion", []byte("custom-admin-build"))
	if _, _, err := svc.UploadAsset(ctx, adminTag, "linux", "amd64", bytes.NewReader(adminTgz), "admin@example.com", "u-1"); err != nil {
		t.Fatalf("UploadAsset: %v", err)
	}
	if _, err := svc.MirrorRelease(ctx, adminTag, "admin@example.com", "u-1"); !errors.Is(err, ErrAdminUploadProtected) {
		t.Fatalf("MirrorRelease over admin_upload err = %v, want ErrAdminUploadProtected", err)
	}
}

func TestCASConflict_ReturnsErrConflict(t *testing.T) {
	svc, _, deps, _ := newLocalTestEnv(t)
	ctx := context.Background()

	// Seed config at rev 1.
	enabled := true
	_, rev, err := svc.UpdateConfig(ctx, UpdateConfigRequest{Enabled: &enabled}, "admin@example.com", "u-1")
	if err != nil || rev != 1 {
		t.Fatalf("seed UpdateConfig: rev=%d err=%v", rev, err)
	}
	// Passing stale ExpectedRevision=0 must fail with ErrConflict.
	stale := int64(0)
	if _, _, err := svc.UpdateConfig(ctx, UpdateConfigRequest{ExpectedRevision: &stale}, "admin@example.com", "u-1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale UpdateConfig err = %v, want ErrConflict", err)
	}

	// Inject CAS conflict on catalog commit during UploadAsset.
	deps.st.failNext[HubSettingSectionCatalog] = store.ErrRevisionConflict
	tgz := makeValidTarGz(t, "scion", []byte("v0.12.0"))
	if _, _, err := svc.UploadAsset(ctx, "v0.12.0", "linux", "amd64", bytes.NewReader(tgz), "admin@example.com", "u-1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("concurrent UploadAsset err = %v, want ErrConflict", err)
	}
}

func TestRetentionGC_ProtectsActiveAndRunningVersion(t *testing.T) {
	svc, _, deps, _ := newLocalTestEnv(t)
	ctx := context.Background()

	// Configure retained_releases = 2, mode = pinned to v0.10.0, Hub running = v0.11.0.
	deps.hubVersion = "v0.11.0"
	enabled := true
	mode := ModePinned
	pin := "v0.10.0"
	retained := 2
	if _, _, err := svc.UpdateConfig(ctx, UpdateConfigRequest{
		Enabled:          &enabled,
		Mode:             &mode,
		PinnedTag:        &pin,
		RetainedReleases: &retained,
	}, "admin@example.com", "u-1"); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	// Upload 4 releases at staggered timestamps.
	tags := []string{"v0.9.0", "v0.10.0", "v0.11.0", "v0.12.0"}
	for i, tag := range tags {
		deps.now = time.Date(2026, 12, 10+i, 0, 0, 0, 0, time.UTC)
		tgz := makeValidTarGz(t, "scion", []byte("bin-"+tag))
		if _, _, err := svc.UploadAsset(ctx, tag, "linux", "amd64", bytes.NewReader(tgz), "admin@example.com", "u-1"); err != nil {
			t.Fatalf("UploadAsset(%s): %v", tag, err)
		}
	}

	cat, _, err := svc.GetCatalog(ctx)
	if err != nil {
		t.Fatalf("GetCatalog: %v", err)
	}
	// Protected tags v0.10.0 (active pinned) and v0.11.0 (running Hub version) must survive!
	if _, ok := cat.Releases["v0.10.0"]; !ok {
		t.Errorf("active pinned tag v0.10.0 was deleted by retention GC")
	}
	if _, ok := cat.Releases["v0.11.0"]; !ok {
		t.Errorf("running Hub version v0.11.0 was deleted by retention GC")
	}
	if _, ok := cat.Releases["v0.9.0"]; ok {
		t.Errorf("oldest unprotected tag v0.9.0 should have been GC'd")
	}

	// Verify release_deleted audit event emitted for every GC'd tag (and not protected tags).
	deletedTags := map[string]bool{}
	for _, ev := range deps.AuditEvents() {
		if ev.Kind == AuditKindReleaseDeleted {
			deletedTags[ev.Tag] = true
		}
	}
	if !deletedTags["v0.9.0"] {
		t.Errorf("expected release_deleted audit event for GC'd tag v0.9.0; got %v", deletedTags)
	}
	if deletedTags["v0.10.0"] || deletedTags["v0.11.0"] {
		t.Errorf("protected tags must not emit release_deleted audit events; got %v", deletedTags)
	}
}

func TestMirrorRelease_ConcurrentAdminUpload_PreservesStorageAndChecksums(t *testing.T) {
	svc, _, deps, spy := newLocalTestEnv(t)
	ctx := context.Background()

	tag := "v0.13.0"
	prefix := fmt.Sprintf("https://github.com/GoogleCloudPlatform/scion/releases/download/%s/", tag)
	payloads := map[string][]byte{}
	var sumsBuf bytes.Buffer
	ghAssets := make([]maintenance.ReleaseAsset, 0, len(AllowedTargets)+1)

	for _, target := range AllowedTargets {
		var data []byte
		if target.ArchiveFormat == "tar.gz" {
			data = makeValidTarGz(t, target.BinaryName, []byte("mirror-bin-"+target.Key()))
		} else {
			data = makeValidZip(t, target.BinaryName, []byte("mirror-bin-"+target.Key()))
		}
		payloads[target.Filename] = data
		fmt.Fprintf(&sumsBuf, "%s  %s\n", sha256Hex(data), target.Filename)
		ghAssets = append(ghAssets, maintenance.ReleaseAsset{
			Name: target.Filename,
			URL:  prefix + target.Filename,
			Size: int64(len(data)),
		})
	}
	payloads["SHA256SUMS"] = sumsBuf.Bytes()
	ghAssets = append(ghAssets, maintenance.ReleaseAsset{
		Name: "SHA256SUMS",
		URL:  prefix + "SHA256SUMS",
		Size: int64(sumsBuf.Len()),
	})

	adminTgz := makeValidTarGz(t, "scion", []byte("authoritative-admin-upload-v0.13.0"))
	wantAdminSHA := sha256Hex(adminTgz)
	wantAdminSums := fmt.Sprintf("%s  scion-linux-amd64.tar.gz\n", wantAdminSHA)

	// Inject a concurrent admin UploadAsset between MirrorRelease's initial
	// catalog read and its download/upload phase.
	deps.relSrc = &fakeReleaseSource{
		releases: map[string]*maintenance.Release{
			tag: {
				Tag:         tag,
				PublishedAt: time.Date(2026, 12, 24, 3, 0, 0, 0, time.UTC),
				Assets:      ghAssets,
			},
		},
		onReleaseByTag: func(hookCtx context.Context, hookTag string) {
			if _, _, err := svc.UploadAsset(hookCtx, hookTag, "linux", "amd64", bytes.NewReader(adminTgz), "admin@example.com", "u-1"); err != nil {
				t.Errorf("concurrent UploadAsset failed: %v", err)
			}
		},
	}

	deps.dlClient = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			name := strings.TrimPrefix(r.URL.Path, "/GoogleCloudPlatform/scion/releases/download/"+tag+"/")
			b, ok := payloads[name]
			if !ok {
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(bytes.NewReader(nil))}, nil
			}
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(b)),
				Body:          io.NopCloser(bytes.NewReader(b)),
			}, nil
		}),
	}

	if _, err := svc.MirrorRelease(ctx, tag, "system:cli-release-mirror", "system:cli-release-mirror"); !errors.Is(err, ErrAdminUploadProtected) {
		t.Fatalf("MirrorRelease err = %v, want ErrAdminUploadProtected", err)
	}

	// Verify admin-uploaded archive bytes in storage are completely unchanged.
	assetKey, _, _ := StorageKeyAsset(tag, "linux", "amd64")
	rc, _, err := spy.Storage.Download(ctx, assetKey)
	if err != nil {
		t.Fatalf("download admin asset: %v", err)
	}
	gotAsset, _ := io.ReadAll(rc)
	_ = rc.Close()
	if !bytes.Equal(gotAsset, adminTgz) {
		t.Fatalf("admin-uploaded archive bytes were clobbered by concurrent mirror")
	}

	// Verify SHA256SUMS in storage is completely unchanged.
	sumsKey, _ := StorageKeyChecksums(tag)
	rc, _, err = spy.Storage.Download(ctx, sumsKey)
	if err != nil {
		t.Fatalf("download admin SHA256SUMS: %v", err)
	}
	gotSums, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(gotSums) != wantAdminSums {
		t.Fatalf("SHA256SUMS = %q, want %q", string(gotSums), wantAdminSums)
	}

	// Verify mirror did not write sibling platform archives into storage.
	winKey, _, _ := StorageKeyAsset(tag, "windows", "amd64")
	if exists, err := spy.Exists(ctx, winKey); err != nil || exists {
		t.Fatalf("mirror wrote sibling key %s despite admin_upload protection (exists=%v, err=%v)", winKey, exists, err)
	}
}

func TestUploadAsset_ConcurrentAndCASConflict_PreservesBlobsAndChecksums(t *testing.T) {
	t.Run("concurrent_sibling_targets", func(t *testing.T) {
		svc, _, _, spy := newLocalTestEnv(t)
		ctx := context.Background()

		linuxTgz := makeValidTarGz(t, "scion", []byte("linux-amd64-payload"))
		darwinTgz := makeValidTarGz(t, "scion", []byte("darwin-arm64-payload"))

		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _, errs[0] = svc.UploadAsset(ctx, "v0.14.0", "linux", "amd64", bytes.NewReader(linuxTgz), "a1@example.com", "u-1")
		}()
		go func() {
			defer wg.Done()
			_, _, errs[1] = svc.UploadAsset(ctx, "v0.14.0", "darwin", "arm64", bytes.NewReader(darwinTgz), "a2@example.com", "u-2")
		}()
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent UploadAsset[%d] failed: %v", i, err)
			}
		}

		// Both targets must be present in catalog and SHA256SUMS with exact checksums.
		sumsKey, _ := StorageKeyChecksums("v0.14.0")
		rc, _, err := spy.Storage.Download(ctx, sumsKey)
		if err != nil {
			t.Fatalf("download SHA256SUMS: %v", err)
		}
		gotSums, _ := io.ReadAll(rc)
		_ = rc.Close()

		wantLinuxLine := fmt.Sprintf("%s  scion-linux-amd64.tar.gz\n", sha256Hex(linuxTgz))
		wantDarwinLine := fmt.Sprintf("%s  scion-darwin-arm64.tar.gz\n", sha256Hex(darwinTgz))
		if !strings.Contains(string(gotSums), wantLinuxLine) || !strings.Contains(string(gotSums), wantDarwinLine) {
			t.Fatalf("SHA256SUMS missing sibling target:\n%s", string(gotSums))
		}
	})

	t.Run("cas_conflict_preserves_checksums_and_removes_orphan", func(t *testing.T) {
		svc, _, deps, spy := newLocalTestEnv(t)
		ctx := context.Background()

		linuxTgz := makeValidTarGz(t, "scion", []byte("committed-linux-amd64"))
		if _, _, err := svc.UploadAsset(ctx, "v0.14.1", "linux", "amd64", bytes.NewReader(linuxTgz), "a@example.com", "u-1"); err != nil {
			t.Fatalf("seed UploadAsset: %v", err)
		}
		wantSums := fmt.Sprintf("%s  scion-linux-amd64.tar.gz\n", sha256Hex(linuxTgz))

		// Inject CAS conflict on sibling target upload.
		deps.st.failNext[HubSettingSectionCatalog] = store.ErrRevisionConflict
		darwinTgz := makeValidTarGz(t, "scion", []byte("uncommitted-darwin-arm64"))
		if _, _, err := svc.UploadAsset(ctx, "v0.14.1", "darwin", "arm64", bytes.NewReader(darwinTgz), "a@example.com", "u-1"); !errors.Is(err, ErrConflict) {
			t.Fatalf("conflicting UploadAsset err = %v, want ErrConflict", err)
		}

		// SHA256SUMS must remain untouched.
		sumsKey, _ := StorageKeyChecksums("v0.14.1")
		rc, _, err := spy.Storage.Download(ctx, sumsKey)
		if err != nil {
			t.Fatalf("download SHA256SUMS: %v", err)
		}
		gotSums, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(gotSums) != wantSums {
			t.Fatalf("SHA256SUMS was clobbered on CAS 409: got %q, want %q", string(gotSums), wantSums)
		}

		// Orphan blob from failed CAS upload must be cleaned up.
		darwinKey, _, _ := StorageKeyAsset("v0.14.1", "darwin", "arm64")
		if exists, err := spy.Exists(ctx, darwinKey); err != nil || exists {
			t.Fatalf("orphan blob %s left in storage after CAS 409 (exists=%v, err=%v)", darwinKey, exists, err)
		}
	})
}

func TestDeleteRelease_ActiveTagProtection(t *testing.T) {
	svc, _, _, _ := newLocalTestEnv(t)
	ctx := context.Background()

	enabled := true
	if _, _, err := svc.UpdateConfig(ctx, UpdateConfigRequest{Enabled: &enabled}, "admin@example.com", "u-1"); err != nil {
		t.Fatal(err)
	}
	tgz := makeValidTarGz(t, "scion", []byte("bin"))
	if _, _, err := svc.UploadAsset(ctx, "v0.12.0", "linux", "amd64", bytes.NewReader(tgz), "admin@example.com", "u-1"); err != nil {
		t.Fatal(err)
	}

	// Refuses active tag without force.
	if err := svc.DeleteRelease(ctx, "v0.12.0", false, "admin@example.com", "u-1"); !errors.Is(err, ErrActiveRelease) {
		t.Fatalf("DeleteRelease active without force: err = %v, want ErrActiveRelease", err)
	}
	// Succeeds with force=true.
	if err := svc.DeleteRelease(ctx, "v0.12.0", true, "admin@example.com", "u-1"); err != nil {
		t.Fatalf("DeleteRelease active with force: %v", err)
	}
}

func TestErrorBody_NeverLeaksStorageBasePath(t *testing.T) {
	svc, h, _, spy := newLocalTestEnv(t)
	ctx := context.Background()

	enabled := true
	if _, _, err := svc.UpdateConfig(ctx, UpdateConfigRequest{Enabled: &enabled}, "admin@example.com", "u-1"); err != nil {
		t.Fatal(err)
	}
	tgz := makeValidTarGz(t, "scion", []byte("bin"))
	if _, _, err := svc.UploadAsset(ctx, "v0.12.0", "linux", "amd64", bytes.NewReader(tgz), "admin@example.com", "u-1"); err != nil {
		t.Fatal(err)
	}

	const secretBasePath = "/var/lib/scion/internal-secret-base-path/cli-releases/v0.12.0"
	spy.downloadF = func(_ context.Context, _ string) (io.ReadCloser, *storage.Object, error) {
		return nil, nil, fmt.Errorf("open %s/scion-linux-amd64.tar.gz: permission denied", secretBasePath)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/cli-releases/v0.12.0/assets/linux/amd64", nil)
	req.SetPathValue("tag", "v0.12.0")
	req.SetPathValue("os", "linux")
	req.SetPathValue("arch", "amd64")
	h.HandleAssetDownload(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "internal-secret-base-path") {
		t.Fatalf("HTTP error response leaked internal storage basePath: %s", rec.Body.String())
	}
}

func TestRedactURLAndErrorString(t *testing.T) {
	in := "failed GET https://alice:s3cr3t@example.com/dl?jwt=eyJabc&sig=123&token=tok#frag with Authorization: Bearer ghp_secret123"
	got := RedactErrorString(in)
	for _, secret := range []string{"alice", "s3cr3t", "eyJabc", "sig=123", "tok", "ghp_secret123"} {
		if strings.Contains(got, secret) {
			t.Errorf("RedactErrorString leaked %q in %q", secret, got)
		}
	}
	if !strings.Contains(got, "https://example.com/dl") {
		t.Errorf("RedactErrorString stripped safe URL host/path: %q", got)
	}
}

func TestCheckReleaseDownloadRedirect_RejectsUserinfoNonASCIIAndPercentHost(t *testing.T) {
	// Plain allowed redirect succeeds.
	okReq := &http.Request{
		URL:    &url.URL{Scheme: "https", Host: "objects.githubusercontent.com", Path: "/asset"},
		Header: http.Header{"Authorization": []string{"Bearer secret"}},
	}
	if err := checkReleaseDownloadRedirect(okReq, []*http.Request{{}}); err != nil {
		t.Fatalf("allowed redirect rejected: %v", err)
	}
	if okReq.Header.Get("Authorization") != "" {
		t.Fatalf("Authorization header was not stripped on redirect")
	}

	cases := []struct {
		name string
		u    *url.URL
	}{
		{
			name: "userinfo",
			u:    &url.URL{Scheme: "https", User: url.UserPassword("user", "pass"), Host: "objects.githubusercontent.com", Path: "/asset"},
		},
		{
			name: "non_ascii_host",
			u:    &url.URL{Scheme: "https", Host: "objects.githubuserc\u00f6ntent.com", Path: "/asset"},
		},
		{
			name: "non_ascii_subdomain_on_allowed_suffix",
			u:    &url.URL{Scheme: "https", Host: "\u00fc.githubusercontent.com", Path: "/asset"},
		},
		{
			name: "percent_encoded_host",
			u:    &url.URL{Scheme: "https", Host: "objects%2egithubusercontent.com", Path: "/asset"},
		},
		{
			name: "percent_in_subdomain_on_allowed_suffix",
			u:    &url.URL{Scheme: "https", Host: "a%2fb.githubusercontent.com", Path: "/asset"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &http.Request{URL: tc.u, Header: http.Header{}}
			if err := checkReleaseDownloadRedirect(req, []*http.Request{{}}); err == nil {
				t.Errorf("checkReleaseDownloadRedirect(%s) = nil, want error", tc.u.String())
			}
		})
	}
}

func TestMirrorRelease_RejectsInvalidGitHubRepoBeforeDownload(t *testing.T) {
	badRepos := []string{
		"../evil",
		"owner/repo?x=1",
		"owner/..",
		"-bad/repo",
		"owner/repo/extra",
	}
	for _, repo := range badRepos {
		t.Run(repo, func(t *testing.T) {
			svc, _, deps, _ := newLocalTestEnv(t)
			deps.repo = repo
			deps.relSrc = &fakeReleaseSource{
				releases: map[string]*maintenance.Release{
					"v0.12.0": {
						Tag: "v0.12.0",
						Assets: []maintenance.ReleaseAsset{
							{Name: "SHA256SUMS", URL: "https://github.com/" + repo + "/releases/download/v0.12.0/SHA256SUMS"},
						},
					},
				},
			}
			downloads := 0
			deps.dlClient = &http.Client{
				Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
					downloads++
					return nil, fmt.Errorf("download should not be called")
				}),
			}
			if _, err := svc.MirrorRelease(context.Background(), "v0.12.0", "admin@example.com", "u-1"); err == nil {
				t.Fatalf("MirrorRelease(repo=%q) = nil, want error", repo)
			}
			if downloads != 0 {
				t.Fatalf("MirrorRelease(repo=%q) issued %d asset download(s); want 0", repo, downloads)
			}
		})
	}
}
