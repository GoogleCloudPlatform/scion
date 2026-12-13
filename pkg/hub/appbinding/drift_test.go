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

package appbinding

import (
	"context"
	"errors"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/scm"
	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type stubDriftFetcher struct {
	calls     atomic.Int32
	commitSHA string
	etag      string
	err       error
}

func (f *stubDriftFetcher) Provider() scm.Provider { return scm.GitHub }
func (f *stubDriftFetcher) ParseWebURL(string) (scmfetch.Source, error) {
	return scmfetch.Source{}, nil
}
func (f *stubDriftFetcher) ResolveRef(_ context.Context, s scmfetch.Source, _ scmfetch.Credential) (scmfetch.ResolvedRef, scmfetch.Source, error) {
	f.calls.Add(1)
	if f.err != nil {
		return scmfetch.ResolvedRef{}, s, f.err
	}
	return scmfetch.ResolvedRef{
		CommitSHA: f.commitSHA,
		Ref:       s.Ref,
		Kind:      scmfetch.RefBranch,
		ETag:      f.etag,
	}, s, nil
}
func (f *stubDriftFetcher) ListTree(context.Context, scmfetch.Source, string, scmfetch.Credential, scmfetch.Limits) (scmfetch.Tree, error) {
	return scmfetch.Tree{}, nil
}
func (f *stubDriftFetcher) FetchFile(context.Context, scmfetch.Source, string, scmfetch.File, scmfetch.Credential, io.Writer) error {
	return nil
}
func (f *stubDriftFetcher) FetchFolder(context.Context, scmfetch.Source, scmfetch.Credential, *os.Root, scmfetch.Limits) (scmfetch.FolderResult, error) {
	return scmfetch.FolderResult{}, nil
}
func (f *stubDriftFetcher) AllowedHosts() []string { return nil }

func TestDriftChecker_CachesFor10MinutesAndRefreshesAfterTTL(t *testing.T) {
	now := time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC)
	checker := &DriftChecker{
		Now: func() time.Time { return now },
	}
	fetcher := &stubDriftFetcher{
		commitSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		etag:      `"etag-1"`,
	}
	resolver := func(_ context.Context, _, ref string) (scmfetch.Fetcher, scmfetch.Source, scmfetch.Credential, error) {
		return fetcher, scmfetch.Source{
			Repo: scm.Repo{Provider: scm.GitHub, Host: "github.com", Path: []string{"org", "app"}},
			Ref:  ref,
		}, scmfetch.Credential{Scope: "proj:1"}, nil
	}
	binding := &store.ProjectAppBinding{
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/app/tree/main",
		Ref:        "main",
		Commit:     "1111111111111111111111111111111111111111",
	}

	got1 := checker.Check(context.Background(), binding, resolver)
	if got1 == nil || got1.Commit != fetcher.commitSHA || !got1.CheckedAt.Equal(now) {
		t.Fatalf("first Check = %+v, want commit=%s checkedAt=%v", got1, fetcher.commitSHA, now)
	}
	if fetcher.calls.Load() != 1 {
		t.Fatalf("ResolveRef calls = %d, want 1", fetcher.calls.Load())
	}

	// Within 10-minute TTL: cache hit, no new ResolveRef call.
	now = now.Add(9 * time.Minute)
	fetcher.commitSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	got2 := checker.Check(context.Background(), binding, resolver)
	if got2 == nil || got2.Commit != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("cached Check = %+v, want cached commit", got2)
	}
	if fetcher.calls.Load() != 1 {
		t.Fatalf("ResolveRef calls during TTL = %d, want 1", fetcher.calls.Load())
	}

	// Past 10-minute TTL: refreshes from SCM.
	now = now.Add(2 * time.Minute)
	got3 := checker.Check(context.Background(), binding, resolver)
	if got3 == nil || got3.Commit != "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" || !got3.CheckedAt.Equal(now) {
		t.Fatalf("refreshed Check = %+v, want new commit", got3)
	}
	if fetcher.calls.Load() != 2 {
		t.Fatalf("ResolveRef calls after TTL = %d, want 2", fetcher.calls.Load())
	}
}

func TestDriftChecker_SkipsNonSCMAndPinnedSHAAndFailsOpen(t *testing.T) {
	now := time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC)
	checker := &DriftChecker{Now: func() time.Time { return now }}
	fetcher := &stubDriftFetcher{err: errors.New("upstream down")}
	resolver := func(_ context.Context, _, ref string) (scmfetch.Fetcher, scmfetch.Source, scmfetch.Credential, error) {
		return fetcher, scmfetch.Source{
			Repo: scm.Repo{Provider: scm.GitHub, Host: "github.com", Path: []string{"org", "app"}},
			Ref:  ref,
		}, scmfetch.Credential{}, nil
	}

	// Upload and local bindings return nil without calling ResolveRef.
	for _, kind := range []string{store.AppSourceKindUpload, store.AppSourceKindLocal} {
		if got := checker.Check(context.Background(), &store.ProjectAppBinding{SourceKind: kind, SourceURL: "/tmp/app"}, resolver); got != nil {
			t.Fatalf("kind=%s Check = %+v, want nil", kind, got)
		}
	}
	if fetcher.calls.Load() != 0 {
		t.Fatalf("ResolveRef called %d times for non-SCM bindings", fetcher.calls.Load())
	}

	// Full 40-char SHA ref returns pinned commit without calling ResolveRef.
	const sha = "0123456789abcdef0123456789abcdef01234567"
	gotSHA := checker.Check(context.Background(), &store.ProjectAppBinding{
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/app/tree/" + sha,
		Ref:        sha,
		Commit:     sha,
	}, resolver)
	if gotSHA == nil || gotSHA.Commit != sha {
		t.Fatalf("pinned SHA Check = %+v, want %s", gotSHA, sha)
	}
	if fetcher.calls.Load() != 0 {
		t.Fatalf("ResolveRef called %d times for pinned SHA", fetcher.calls.Load())
	}

	// Upstream error fails open (nil).
	gotErr := checker.Check(context.Background(), &store.ProjectAppBinding{
		SourceKind: store.AppSourceKindSCM,
		SourceURL:  "https://github.com/org/app/tree/main",
		Ref:        "main",
	}, resolver)
	if gotErr != nil {
		t.Fatalf("error Check = %+v, want nil", gotErr)
	}
	if fetcher.calls.Load() != 1 {
		t.Fatalf("ResolveRef calls = %d, want 1", fetcher.calls.Load())
	}
}
