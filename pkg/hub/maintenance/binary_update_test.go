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

package maintenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/version"
)

const testRepo = "GoogleCloudPlatform/scion"

// fakeGitHub serves the GitHub API (single-tag lookups and the release list
// the catalog reads) and release downloads (github.com redirecting to
// objects.githubusercontent.com), through an
// http.RoundTripper, so requests keep their real https URLs and the
// executor's URL pinning and redirect policy are exercised unchanged.
type fakeGitHub struct {
	t *testing.T

	mu       sync.Mutex
	requests []string

	releases map[string]string // tag → release JSON
	files    map[string][]byte // github.com download path → body
	// unlisted tags are served by single-tag lookups but left out of the
	// release list (an old release past the list's pages).
	unlisted map[string]bool
	// listStatus, when set, is the status of every release list request.
	listStatus int
	// redirectHost is where github.com download requests are redirected.
	redirectHost string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	return &fakeGitHub{
		t:            t,
		releases:     map[string]string{},
		files:        map[string][]byte{},
		unlisted:     map[string]bool{},
		redirectHost: "objects.githubusercontent.com",
	}
}

func (f *fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.requests = append(f.requests, r.URL.String())
	f.mu.Unlock()
	rec := httptest.NewRecorder()
	f.serve(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

func (f *fakeGitHub) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Host == "api.github.com" && strings.HasPrefix(r.URL.Path, "/repos/"+testRepo+"/releases/tags/"):
		tag := strings.TrimPrefix(r.URL.Path, "/repos/"+testRepo+"/releases/tags/")
		body, ok := f.releases[tag]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	case r.URL.Host == "api.github.com" && r.URL.Path == "/repos/"+testRepo+"/releases":
		// One page with every listed release; the catalog orders them itself.
		if f.listStatus != 0 {
			http.Error(w, "list failed", f.listStatus)
			return
		}
		tags := make([]string, 0, len(f.releases))
		for tag := range f.releases {
			if !f.unlisted[tag] {
				tags = append(tags, tag)
			}
		}
		sort.Strings(tags)
		bodies := make([]string, 0, len(tags))
		for _, tag := range tags {
			bodies = append(bodies, f.releases[tag])
		}
		_, _ = w.Write([]byte("[" + strings.Join(bodies, ",") + "]"))
	case r.URL.Host == "github.com":
		if _, ok := f.files[r.URL.Path]; !ok {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "https://"+f.redirectHost+r.URL.Path, http.StatusFound)
	case strings.HasSuffix(r.URL.Host, "githubusercontent.com") && r.URL.Host != "raw.githubusercontent.com",
		r.URL.Host == "evil.example.com":
		body, ok := f.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	default:
		f.t.Errorf("unexpected request %s", r.URL)
		http.NotFound(w, r)
	}
}

func (f *fakeGitHub) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeGitHub) requested(substr string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.requests {
		if strings.Contains(r, substr) {
			return true
		}
	}
	return false
}

func downloadPath(tag, name string) string {
	return fmt.Sprintf("/%s/releases/download/%s/%s", testRepo, tag, name)
}

// addRelease publishes tag with a tarball whose `scion version` reports
// reportVersion, and a SHA256SUMS listing it (plus a bogus self-entry).
// It returns the tarball.
func (f *fakeGitHub) addRelease(tag, published, reportVersion string) []byte {
	f.t.Helper()
	script := fmt.Sprintf("#!/bin/sh\necho '{\"version\":\"%s\"}'\n", reportVersion)
	tarball := createTestTarball(f.t, map[string][]byte{
		"scion":   []byte(script),
		"LICENSE": []byte("license"),
	})
	sum := sha256.Sum256(tarball)
	asset := BinaryAssetName()
	sums := fmt.Sprintf("%s  SHA256SUMS\n%s  %s\n", emptySHA256, hex.EncodeToString(sum[:]), asset)
	f.files[downloadPath(tag, asset)] = tarball
	f.files[downloadPath(tag, ChecksumsAssetName)] = []byte(sums)
	f.setRelease(tag, published,
		"https://github.com"+downloadPath(tag, asset),
		"https://github.com"+downloadPath(tag, ChecksumsAssetName))
	return tarball
}

func (f *fakeGitHub) setRelease(tag, published, binURL, sumsURL string) {
	f.releases[tag] = fmt.Sprintf(`{"tag_name":%q,"draft":false,"published_at":%q,"assets":[
		{"name":%q,"browser_download_url":%q},
		{"name":"SHA256SUMS","browser_download_url":%q}]}`,
		tag, published, BinaryAssetName(), binURL, sumsURL)
}

// fakeInstaller records the executor's calls.
type fakeInstaller struct {
	preflightErr error
	calls        []string
	stagedBin    []byte
}

func (f *fakeInstaller) Name() string { return "fake" }
func (f *fakeInstaller) Preflight(context.Context) error {
	f.calls = append(f.calls, "preflight")
	return f.preflightErr
}
func (f *fakeInstaller) Stage(_ context.Context, tag, bin string) (string, error) {
	f.calls = append(f.calls, "stage:"+tag)
	b, err := os.ReadFile(bin)
	f.stagedBin = b
	return "staged-" + tag, err
}
func (f *fakeInstaller) Activate(_ context.Context, staged string) error {
	f.calls = append(f.calls, "activate:"+staged)
	return nil
}
func (f *fakeInstaller) Restart(context.Context) error {
	f.calls = append(f.calls, "restart")
	return nil
}
func (f *fakeInstaller) Retained() []InstalledRelease { return nil }
func (f *fakeInstaller) Status() InstallerStatus {
	return InstallerStatus{Strategy: "fake", Supported: true}
}

// ctxAwareDeactivator is a fakeInstaller that can roll back, and whose
// Deactivate fails like a real ctx-honouring rollback (a sudo command, a
// store write) would when its context is already done.
type ctxAwareDeactivator struct {
	fakeInstaller
	deactivated bool
	sawDeadline time.Duration // time left on the rollback ctx
	sawValue    any
	restartErr  error
}

type testCtxKey struct{}

func (f *ctxAwareDeactivator) Restart(context.Context) error {
	f.calls = append(f.calls, "restart")
	return f.restartErr
}

func (f *ctxAwareDeactivator) Deactivate(ctx context.Context) error {
	f.calls = append(f.calls, "deactivate")
	if err := ctx.Err(); err != nil {
		return err
	}
	if dl, ok := ctx.Deadline(); ok {
		f.sawDeadline = time.Until(dl)
	}
	f.sawValue = ctx.Value(testCtxKey{})
	f.deactivated = true
	return nil
}

func newTestExecutor(gh *fakeGitHub, inst Installer, current string) *BinaryUpdateExecutor {
	client := &http.Client{Transport: gh}
	return NewBinaryUpdateExecutor(BinaryUpdateOptions{
		GitHubRepo:     testRepo,
		Installer:      inst,
		Releases:       &GitHubReleases{Repo: testRepo, Client: client},
		HTTPClient:     client,
		CurrentVersion: current,
	})
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	re, ok := IsRequestError(err)
	if !ok || re.Code != code {
		t.Fatalf("err = %v, want request error %q", err, code)
	}
}

func TestBinaryUpdate_ValidateParams(t *testing.T) {
	e := NewBinaryUpdateExecutor(BinaryUpdateOptions{CurrentVersion: "nightly-20261022", Snapshotter: &fakeDBSnapshotter{}})
	tests := []struct {
		name   string
		params map[string]string
		code   string // "" = valid
	}{
		{"tag", map[string]string{"target_version": "nightly-20261023"}, ""},
		{"tag with channel and pin", map[string]string{"target_version": "nightly-20261023", "channel": "nightly", "pin": "latest"}, ""},
		{"cross-channel tag (order checked at run time)", map[string]string{"target_version": "v0.3.0-preview.4"}, ""},
		{"latest in current channel", map[string]string{"target_version": "latest:nightly"}, ""},
		{"latest in another channel", map[string]string{"target_version": "latest:preview", "channel": "preview"}, ""},
		{"latest pinned to latest", map[string]string{"target_version": "latest:stable", "pin": "latest"}, ""},
		{"tag pinned to itself", map[string]string{"target_version": "nightly-20261023", "pin": "nightly-20261023"}, ""},
		{"download_url", map[string]string{"target_version": "nightly-20261023", "download_url": "https://evil/x"}, CodeUnknownParam},
		{"checksums_url", map[string]string{"target_version": "nightly-20261023", "checksums_url": "x"}, CodeUnknownParam},
		{"current_version", map[string]string{"target_version": "nightly-20261023", "current_version": "dev"}, CodeUnknownParam},
		{"confirm_downgrade on an upgrade is ignored", map[string]string{"target_version": "nightly-20261023", "confirm_downgrade": "nightly-20261023"}, ""},
		{"confirm_downgrade not a tag", map[string]string{"target_version": "nightly-20261023", "confirm_downgrade": "yes"}, CodeInvalidParam},
		{"dryRun", map[string]string{"target_version": "nightly-20261023", "dryRun": "true"}, CodeUnknownParam},
		{"missing target", map[string]string{}, CodeInvalidParam},
		{"not a tag", map[string]string{"target_version": "latest"}, CodeInvalidParam},
		{"path in tag", map[string]string{"target_version": "nightly-../../x"}, CodeInvalidParam},
		{"channel mismatch", map[string]string{"target_version": "nightly-20261023", "channel": "preview"}, CodeInvalidParam},
		{"latest pinned to a tag", map[string]string{"target_version": "latest:nightly", "pin": "nightly-20261023"}, CodeInvalidParam},
		{"tag pinned to another tag", map[string]string{"target_version": "nightly-20261023", "pin": "nightly-20261024"}, CodeInvalidParam},
		{"tag pinned to garbage", map[string]string{"target_version": "nightly-20261023", "pin": "newest"}, CodeInvalidParam},
		{"latest unknown channel", map[string]string{"target_version": "latest:beta"}, CodeInvalidParam},
		{"latest channel mismatch", map[string]string{"target_version": "latest:nightly", "channel": "preview"}, CodeInvalidParam},
		{"same", map[string]string{"target_version": "nightly-20261022"}, CodeAlreadyRunning},
		{"older", map[string]string{"target_version": "nightly-20261021"}, CodeDowngradeRequiresConfirmation},
		{"older, confirmed", map[string]string{"target_version": "nightly-20261021", "confirm_downgrade": "nightly-20261021"}, ""},
		{"older, confirmation names another tag", map[string]string{"target_version": "nightly-20261021", "confirm_downgrade": "nightly-20261020"}, CodeDowngradeRequiresConfirmation},
		{"below the floor", map[string]string{"target_version": "nightly-20261008"}, CodeBelowDowngradeFloor},
		{"below the floor, confirmed", map[string]string{"target_version": "nightly-20261008", "confirm_downgrade": "nightly-20261008"}, CodeBelowDowngradeFloor},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := e.ValidateParams(tt.params)
			if tt.code == "" {
				if err != nil {
					t.Fatalf("ValidateParams: %v", err)
				}
				return
			}
			wantCode(t, err, tt.code)
		})
	}

	t.Run("status codes", func(t *testing.T) {
		if (&RequestError{Code: CodeUnknownParam}).HTTPStatus() != http.StatusBadRequest ||
			(&RequestError{Code: CodeInvalidParam}).HTTPStatus() != http.StatusBadRequest ||
			(&RequestError{Code: CodeAlreadyRunning}).HTTPStatus() != http.StatusConflict ||
			(&RequestError{Code: CodeDowngradeRequiresConfirmation}).HTTPStatus() != http.StatusConflict ||
			(&RequestError{Code: CodeBelowDowngradeFloor}).HTTPStatus() != http.StatusConflict ||
			(&RequestError{Code: CodeDowngradeUnsupportedDriver}).HTTPStatus() != http.StatusConflict {
			t.Fatal("unexpected status mapping")
		}
	})
}

func TestCheckAllowedParams(t *testing.T) {
	if err := CheckAllowedParams(map[string]string{"branch": "main"}, []string{"branch"}); err != nil {
		t.Fatal(err)
	}
	err := CheckAllowedParams(map[string]string{"branch": "x", "z": "", "a": ""}, []string{"branch"})
	wantCode(t, err, CodeUnknownParam)
	if !strings.Contains(err.Error(), "a, z") {
		t.Fatalf("message = %q, want sorted unknown names", err)
	}
}

func TestNewBinaryUpdateExecutor_DefaultsCurrentToRunningReleaseName(t *testing.T) {
	origVer, origCommit := version.Version, version.Commit
	t.Cleanup(func() {
		version.Version = origVer
		version.Commit = origCommit
	})

	cases := []struct {
		name           string
		ver, commit    string
		explicitOption string
		want           string
	}{
		{"release build", "nightly-20261023", testCommit, "", "nightly-20261023"},
		{"git build", "", testCommit, "", "git-0123456789ab"},
		{"unidentified build", "", "unknown", "", ""},
		{"explicit option overrides package globals", "", testCommit, "v0.4.0", "v0.4.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			version.Version = tc.ver
			version.Commit = tc.commit
			e := NewBinaryUpdateExecutor(BinaryUpdateOptions{CurrentVersion: tc.explicitOption})
			if e.current != tc.want {
				t.Fatalf("e.current = %q, want %q", e.current, tc.want)
			}
		})
	}
}
