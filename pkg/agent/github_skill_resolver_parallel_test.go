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

package agent

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
	"github.com/GoogleCloudPlatform/scion/pkg/githubfetch"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// fakeSkillTransport serves the GitHub git trees and raw endpoints in
// process, without any network. Each skill's directory listing takes
// delay(name) to answer, and the transport records how many listings are
// in flight at once and the order in which they complete. A skill named
// "missing-*" answers 404.
type fakeSkillTransport struct {
	delay func(name string) time.Duration
	// onList, when set, runs at the start of each listing request.
	onList func(name string)

	mu          sync.Mutex
	inFlight    int
	maxInFlight int
	listed      []string
	completed   []string
}

func (f *fakeSkillTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	path := req.URL.Path
	const listPrefix = "/repos/owner/repo/git/trees/" + testCommitSHA + ":skills/"
	switch {
	case strings.HasPrefix(path, listPrefix):
		name := strings.TrimPrefix(path, listPrefix)
		f.mu.Lock()
		f.inFlight++
		if f.inFlight > f.maxInFlight {
			f.maxInFlight = f.inFlight
		}
		f.listed = append(f.listed, name)
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.inFlight--
			f.completed = append(f.completed, name)
			f.mu.Unlock()
		}()
		if f.onList != nil {
			f.onList(name)
		}
		var d time.Duration
		if f.delay != nil {
			d = f.delay(name)
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		if strings.HasPrefix(name, "missing-") {
			return fakeResponse(req, http.StatusNotFound, []byte(`{"message":"Not Found"}`)), nil
		}
		content := "# " + name
		body, _ := testTreeJSON([]fakeTreeFile{{
			Name: "SKILL.md", Path: "skills/" + name + "/SKILL.md", Type: "file", Size: len(content),
		}})
		return fakeResponse(req, http.StatusOK, body), nil
	case strings.HasPrefix(path, "/raw/owner/repo/"+testCommitSHA+"/skills/"):
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/raw/owner/repo/"+testCommitSHA+"/skills/"), "/SKILL.md")
		return fakeResponse(req, http.StatusOK, []byte("# "+name)), nil
	}
	return fakeResponse(req, http.StatusNotFound, nil), nil
}

func fakeResponse(req *http.Request, status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     http.StatusText(status),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
		Request:    req,
	}
}

func newFakeTransportResolver(ft *fakeSkillTransport) *GitHubSkillResolver {
	return &GitHubSkillResolver{
		httpClient: &http.Client{Transport: ft},
		token:      "test-token",
		apiBase:    "http://github.invalid",
		rawBase:    "http://github.invalid/raw",
	}
}

// skillRef returns a ref pinned to testCommitSHA, so resolving it costs one
// directory listing plus one raw download and no commit lookup.
func skillRef(name string) api.SkillReference {
	return api.SkillReference{URI: "gh://owner/repo/" + name + "@" + testCommitSHA}
}

func resolvedNames(res *ResolveResult) []string {
	names := make([]string, 0, len(res.Resolved))
	for _, s := range res.Resolved {
		names = append(names, s.Name)
	}
	return names
}

func TestGitHubSkillResolver_Parallel_PreservesOrder(t *testing.T) {
	const n = 8
	ft := &fakeSkillTransport{delay: func(name string) time.Duration {
		// Earlier refs take longer, so they complete after later ones.
		var i int
		_, _ = fmt.Sscanf(name, "skill-%d", &i)
		return time.Duration(n-i) * 15 * time.Millisecond
	}}
	r := newFakeTransportResolver(ft)

	var refs []api.SkillReference
	var want []string
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("skill-%d", i)
		refs = append(refs, skillRef(name))
		want = append(want, name)
	}

	res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(res.Errors) != 0 {
		t.Fatalf("unexpected errors: %+v", res.Errors)
	}
	if got := resolvedNames(res); !reflect.DeepEqual(got, want) {
		t.Errorf("resolved order = %v, want %v", got, want)
	}
	ft.mu.Lock()
	completed := append([]string(nil), ft.completed...)
	ft.mu.Unlock()
	if reflect.DeepEqual(completed, want) {
		t.Errorf("refs completed in input order %v; the test needs out-of-order completion", completed)
	}
}

func TestGitHubSkillResolver_Parallel_RespectsBound(t *testing.T) {
	for _, bound := range []int{0, 1, 2, 4} {
		t.Run(fmt.Sprintf("bound=%d", bound), func(t *testing.T) {
			want := bound
			if want == 0 {
				want = githubResolveConcurrency
			}
			ft := &fakeSkillTransport{delay: func(string) time.Duration { return 20 * time.Millisecond }}
			// Hold each listing until the bound has been reached once (or
			// a timeout passes), so reaching it does not depend on timing.
			ft.onList = func(string) {
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					ft.mu.Lock()
					reached := ft.maxInFlight >= want
					ft.mu.Unlock()
					if reached {
						return
					}
					time.Sleep(time.Millisecond)
				}
			}
			r := newFakeTransportResolver(ft)
			r.maxConcurrent = bound

			var refs []api.SkillReference
			for i := 0; i < 12; i++ {
				refs = append(refs, skillRef(fmt.Sprintf("skill-%d", i)))
			}
			res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if len(res.Resolved) != len(refs) {
				t.Fatalf("resolved %d of %d refs; errors: %+v", len(res.Resolved), len(refs), res.Errors)
			}
			ft.mu.Lock()
			defer ft.mu.Unlock()
			if ft.maxInFlight > want {
				t.Errorf("max in flight = %d, want at most %d", ft.maxInFlight, want)
			}
			if ft.maxInFlight != want {
				t.Errorf("max in flight = %d, want the bound %d to be reached", ft.maxInFlight, want)
			}
		})
	}
}

func TestGitHubSkillResolver_Parallel_WallTime(t *testing.T) {
	const (
		n       = 8
		latency = 100 * time.Millisecond
	)
	ft := &fakeSkillTransport{delay: func(string) time.Duration { return latency }}
	r := newFakeTransportResolver(ft)

	var refs []api.SkillReference
	for i := 0; i < n; i++ {
		refs = append(refs, skillRef(fmt.Sprintf("skill-%d", i)))
	}
	start := time.Now()
	res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(res.Resolved) != n {
		t.Fatalf("resolved %d of %d refs; errors: %+v", len(res.Resolved), n, res.Errors)
	}
	// With a bound of 4, 8 refs take about 2 rounds of latency; resolving
	// them one after another would take 8. The margin is wide on purpose:
	// RespectsBound pins the bound itself without relying on the clock.
	if serial := n * latency; elapsed >= serial*3/4 {
		t.Errorf("Resolve took %v, want well under the serial %v", elapsed, serial)
	}
}

// TestGitHubSkillResolver_Parallel_ErrorsMatchBoundOne checks that with a
// bound of 4 each ref's error is reported with the same code and message,
// in the same order, as with a bound of 1, and pins the expected codes.
func TestGitHubSkillResolver_Parallel_ErrorsMatchBoundOne(t *testing.T) {
	refs := []api.SkillReference{
		skillRef("missing-a"),
		skillRef("skill-1"),
		{URI: "not-a-github-uri"},
		skillRef("missing-b"),
		{URI: "gh://owner/repo/secret-skill@" + testCommitSHA + "?token=NO_SUCH_SECRET"},
		skillRef("skill-5"),
	}
	run := func(bound int) *ResolveResult {
		ft := &fakeSkillTransport{delay: func(name string) time.Duration {
			if name == "missing-a" {
				return 40 * time.Millisecond
			}
			return 5 * time.Millisecond
		}}
		r := newFakeTransportResolver(ft)
		r.maxConcurrent = bound
		res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
		if err != nil {
			t.Fatalf("Resolve (bound %d): %v", bound, err)
		}
		return res
	}
	one := run(1)
	parallel := run(4)

	if !reflect.DeepEqual(parallel.Errors, one.Errors) {
		t.Errorf("bound 4 errors = %+v\nbound 1 errors = %+v", parallel.Errors, one.Errors)
	}
	if got, want := resolvedNames(parallel), resolvedNames(one); !reflect.DeepEqual(got, want) {
		t.Errorf("bound 4 resolved = %v, bound 1 resolved = %v", got, want)
	}

	wantCodes := []string{SkillErrCodeNotFound, "invalid_uri", SkillErrCodeNotFound, "resolve_failed"}
	if len(parallel.Errors) != len(wantCodes) {
		t.Fatalf("got %d errors, want %d: %+v", len(parallel.Errors), len(wantCodes), parallel.Errors)
	}
	for i, e := range parallel.Errors {
		if e.Code != wantCodes[i] {
			t.Errorf("error %d (%s): code = %q, want %q", i, e.URI, e.Code, wantCodes[i])
		}
	}
	if got, want := resolvedNames(parallel), []string{"skill-1", "skill-5"}; !reflect.DeepEqual(got, want) {
		t.Errorf("resolved = %v, want %v", got, want)
	}
}

// TestGitHubSkillResolver_Parallel_CancelFailsQueuedRefsFast cancels the
// ctx while the first ref is in flight. The refs queued behind it still
// run, as they would one at a time, but fail at once with the cancellation,
// and Resolve returns only after all of them have finished.
func TestGitHubSkillResolver_Parallel_CancelFailsQueuedRefsFast(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ft := &fakeSkillTransport{
		delay:  func(string) time.Duration { return time.Minute },
		onList: func(string) { cancel() },
	}
	r := newFakeTransportResolver(ft)
	r.maxConcurrent = 1

	refs := []api.SkillReference{skillRef("skill-0"), skillRef("skill-1"), skillRef("skill-2"), skillRef("skill-3")}
	done := make(chan *ResolveResult, 1)
	go func() {
		res, _ := r.Resolve(ctx, refs, ResolveOpts{})
		done <- res
	}()

	var res *ResolveResult
	select {
	case res = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Resolve did not return after ctx was canceled")
	}

	ft.mu.Lock()
	inFlight := ft.inFlight
	listed := append([]string(nil), ft.listed...)
	ft.mu.Unlock()
	if inFlight != 0 {
		t.Errorf("Resolve returned with %d requests still in flight", inFlight)
	}
	// Every queued ref was attempted, as it would be one at a time, rather
	// than skipped.
	if want := []string{"skill-0", "skill-1", "skill-2", "skill-3"}; !reflect.DeepEqual(listed, want) {
		t.Errorf("listings attempted = %v, want %v", listed, want)
	}
	if len(res.Resolved) != 0 {
		t.Errorf("resolved = %v, want none", resolvedNames(res))
	}
	if len(res.Errors) != len(refs) {
		t.Fatalf("got %d errors, want %d: %+v", len(res.Errors), len(refs), res.Errors)
	}
	for i, e := range res.Errors {
		if e.URI != refs[i].URI {
			t.Errorf("error %d URI = %q, want %q", i, e.URI, refs[i].URI)
		}
		if e.Code != "resolve_failed" || !strings.Contains(e.Message, context.Canceled.Error()) {
			t.Errorf("error %d = %+v, want a resolve_failed error carrying %q", i, e, context.Canceled)
		}
	}
}

// TestGitHubSkillResolver_Parallel_DeadlineKeepsSerialOutcomes: when the
// deadline passes while refs are still queued behind a slow one, each
// queued ref gets the outcome it would get one at a time. A ref that needs
// GitHub fails as a timeout, and a ref with a fresh cache entry is still
// served.
func TestGitHubSkillResolver_Parallel_DeadlineKeepsSerialOutcomes(t *testing.T) {
	cache, err := newTestResolutionCache(t.TempDir(), time.Hour)
	if err != nil {
		t.Fatalf("NewGitHubResolutionCache: %v", err)
	}
	// A cold ref's fetch runs in a shared flight detached from the caller's
	// ctx (see coalesceFetchAccept), and the caller returns on whichever of
	// the flight's result or its own ctx.Done is ready first. A cold ref
	// reaches the transport only after the deadline, so its listing is held
	// until Resolve returns: otherwise a zero-delay fetch can finish before
	// the caller looks, and the caller's select then picks between the two
	// at random, serving cold-a instead of timing it out.
	releaseCold := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseCold) }) }
	defer release()
	ft := &fakeSkillTransport{
		delay: func(name string) time.Duration {
			if name == "slow" {
				return time.Minute
			}
			return 0
		},
		onList: func(name string) {
			if strings.HasPrefix(name, "cold-") {
				<-releaseCold
			}
		},
	}
	r := newFakeTransportResolver(ft)
	r.resolutionCache = cache
	r.maxConcurrent = 1

	// Warm the cache for the "warm" ref.
	warm, err := r.Resolve(context.Background(), []api.SkillReference{skillRef("warm")}, ResolveOpts{})
	if err != nil || len(warm.Resolved) != 1 {
		t.Fatalf("warming the cache: err=%v result=%+v", err, warm)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	// The slow ref holds the only slot until the deadline. cold-a queues
	// before it passes; warm and cold-b are reached only after it.
	res, err := r.Resolve(ctx, []api.SkillReference{
		skillRef("slow"), skillRef("cold-a"), skillRef("warm"), skillRef("cold-b"),
	}, ResolveOpts{})
	release()
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if got := resolvedNames(res); !reflect.DeepEqual(got, []string{"warm"}) {
		t.Errorf("resolved = %v, want [warm] served from the cache", got)
	}
	wantErrs := []string{"slow", "cold-a", "cold-b"}
	if len(res.Errors) != len(wantErrs) {
		t.Fatalf("got %d errors, want %d: %+v", len(res.Errors), len(wantErrs), res.Errors)
	}
	for i, name := range wantErrs {
		e := res.Errors[i]
		if e.URI != skillRef(name).URI {
			t.Errorf("error %d URI = %q, want the %s ref", i, e.URI, name)
		}
		if e.Code != SkillErrCodeTimeout {
			t.Errorf("%s ref: code = %q (%s), want %q", name, e.Code, e.Message, SkillErrCodeTimeout)
		}
	}
}

// panicSkillTransport panics on the listing of the skill named "boom" and
// otherwise serves like fakeSkillTransport.
type panicSkillTransport struct{ fakeSkillTransport }

func (p *panicSkillTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, ":skills/boom") {
		panic("credential-value-must-not-leak")
	}
	return p.fakeSkillTransport.RoundTrip(req)
}

// TestGitHubSkillResolver_Parallel_RecoversPanic checks that a panic while
// resolving one ref is reported as that ref's error, with a generic message
// that carries nothing from the panic value, and the other refs resolve.
func TestGitHubSkillResolver_Parallel_RecoversPanic(t *testing.T) {
	pt := &panicSkillTransport{}
	r := &GitHubSkillResolver{
		httpClient: &http.Client{Transport: pt},
		token:      "test-token",
		apiBase:    "http://github.invalid",
		rawBase:    "http://github.invalid/raw",
	}

	refs := []api.SkillReference{skillRef("skill-0"), skillRef("boom"), skillRef("skill-2")}
	res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got, want := resolvedNames(res), []string{"skill-0", "skill-2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("resolved = %v, want %v", got, want)
	}
	if len(res.Errors) != 1 {
		t.Fatalf("got %d errors, want 1: %+v", len(res.Errors), res.Errors)
	}
	e := res.Errors[0]
	if e.URI != refs[1].URI || e.Code != "resolve_failed" {
		t.Errorf("error = %+v, want resolve_failed for %s", e, refs[1].URI)
	}
	if strings.Contains(e.Message, "credential-value") || strings.Contains(e.Message, "test-token") {
		t.Errorf("error message carries panic or credential material: %q", e.Message)
	}
}

var stackSecretSink atomic.Uint64

// panicWithStackSecret is intentionally non-inlined and keeps secretWord live
// across the panic so its hex value appears verbatim in runtime/debug.Stack()
// if a recovery handler logs a raw stack trace.
//
//go:noinline
func panicWithStackSecret(secretWord uint64, panicVal any) {
	defer func() { stackSecretSink.Store(secretWord) }()
	panic(panicVal)
}

type stackSecretPanicTransport struct {
	fakeSkillTransport
	secretWord uint64
	panicVal   any
}

func (p *stackSecretPanicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, ":skills/boom") {
		panicWithStackSecret(p.secretWord, p.panicVal)
	}
	return p.fakeSkillTransport.RoundTrip(req)
}

// TestGitHubSkillResolver_PanicOutcome_NoSecretOrStackInLogs verifies that
// panicOutcome logs only the redacted skill ref and the panic type — never the
// panic value and never a raw stack trace that can embed scalar argument words.
func TestGitHubSkillResolver_PanicOutcome_NoSecretOrStackInLogs(t *testing.T) {
	const (
		stackSecretWord uint64 = 0x5345435245543031
		stackSecretHex         = "5345435245543031"
		tokenSecret            = "ghp_secretTokenValueMustNotLeak12345"
	)

	cases := []struct {
		name          string
		panicVal      any
		wantPanicType string
		forbidden     []string
	}{
		{
			name:          "string panic value",
			panicVal:      "auth failed with " + tokenSecret,
			wantPanicType: "string",
			forbidden:     []string{tokenSecret, stackSecretHex, "panicWithStackSecret", "test-token"},
		},
		{
			name:          "error panic value",
			panicVal:      errors.New("Bearer " + tokenSecret),
			wantPanicType: "*errors.errorString",
			forbidden:     []string{tokenSecret, stackSecretHex, "panicWithStackSecret", "test-token"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records := captureSlog(t)
			pt := &stackSecretPanicTransport{
				secretWord: stackSecretWord,
				panicVal:   tc.panicVal,
			}
			r := &GitHubSkillResolver{
				httpClient: &http.Client{Transport: pt},
				token:      "test-token",
				apiBase:    "http://github.invalid",
				rawBase:    "http://github.invalid/raw",
			}

			refs := []api.SkillReference{skillRef("skill-0"), skillRef("boom")}
			res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if got, want := resolvedNames(res), []string{"skill-0"}; !reflect.DeepEqual(got, want) {
				t.Errorf("resolved = %v, want %v", got, want)
			}
			if len(res.Errors) != 1 {
				t.Fatalf("got %d errors, want 1: %+v", len(res.Errors), res.Errors)
			}
			e := res.Errors[0]
			if e.URI != refs[1].URI || e.Code != SkillErrCodeResolveFailed {
				t.Errorf("error = %+v, want %s for %s", e, SkillErrCodeResolveFailed, refs[1].URI)
			}
			if e.Message != "internal error during GitHub skill resolution" {
				t.Errorf("error message = %q, want generic message", e.Message)
			}

			line, attrs := refLogFind(t, *records, "github: panic during skill resolution")
			refLogAssertAttr(t, attrs, "uri", refs[1].URI)
			refLogAssertAttr(t, attrs, "panic_type", tc.wantPanicType)
			if _, hasPanic := attrs["panic"]; hasPanic {
				t.Errorf("log record must not include raw panic attribute: %s", line)
			}
			if _, hasStack := attrs["stack"]; hasStack {
				t.Errorf("log record must not include raw stack attribute: %s", line)
			}
			for _, secret := range tc.forbidden {
				if strings.Contains(line, secret) {
					t.Errorf("log output contains forbidden material %q: %s", secret, line)
				}
				if strings.Contains(e.Message, secret) {
					t.Errorf("returned error contains forbidden material %q: %q", secret, e.Message)
				}
			}
		})
	}
}

// TestGitHubSkillResolver_CachedFlightPanic_NoSecretInLogsOrError verifies
// that a panic recovered inside GitHubResolutionCache's singleflight goroutine
// (the default production path when resolutionCache != nil) logs only the
// redacted ref and panic type and returns a generic error without the panic
// value or stack.
func TestGitHubSkillResolver_CachedFlightPanic_NoSecretInLogsOrError(t *testing.T) {
	const (
		stackSecretWord uint64 = 0x5345435245543031
		stackSecretHex         = "5345435245543031"
		tokenSecret            = "ghp_cachedFlightSecretMustNotLeak67890"
	)

	cache, err := newTestResolutionCache(t.TempDir(), 5*time.Minute)
	if err != nil {
		t.Fatalf("NewGitHubResolutionCache: %v", err)
	}

	records := captureSlog(t)
	pt := &stackSecretPanicTransport{
		secretWord: stackSecretWord,
		panicVal:   "cached fetch failed with " + tokenSecret,
	}
	r := &GitHubSkillResolver{
		httpClient:      &http.Client{Transport: pt},
		token:           "test-token",
		apiBase:         "http://github.invalid",
		rawBase:         "http://github.invalid/raw",
		resolutionCache: cache,
	}

	refs := []api.SkillReference{skillRef("skill-0"), skillRef("boom")}
	res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got, want := resolvedNames(res), []string{"skill-0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("resolved = %v, want %v", got, want)
	}
	if len(res.Errors) != 1 {
		t.Fatalf("got %d errors, want 1: %+v", len(res.Errors), res.Errors)
	}
	e := res.Errors[0]
	if e.URI != refs[1].URI || e.Code != SkillErrCodeResolveFailed {
		t.Errorf("error = %+v, want %s for %s", e, SkillErrCodeResolveFailed, refs[1].URI)
	}
	if e.Message != "internal error during GitHub skill resolution" {
		t.Errorf("error message = %q, want generic message", e.Message)
	}

	line, attrs := refLogFind(t, *records, "github: panic during skill resolution")
	refLogAssertAttr(t, attrs, "uri", refs[1].URI+" (default)")
	refLogAssertAttr(t, attrs, "panic_type", "string")
	if _, hasPanic := attrs["panic"]; hasPanic {
		t.Errorf("log record must not include raw panic attribute: %s", line)
	}
	if _, hasStack := attrs["stack"]; hasStack {
		t.Errorf("log record must not include raw stack attribute: %s", line)
	}
	for _, secret := range []string{tokenSecret, stackSecretHex, "panicWithStackSecret", "test-token"} {
		if strings.Contains(line, secret) {
			t.Errorf("log output contains forbidden material %q: %s", secret, line)
		}
		if strings.Contains(e.Message, secret) {
			t.Errorf("returned error contains forbidden material %q: %q", secret, e.Message)
		}
	}
}

// TestGitHubSkillResolver_Parallel_SharedCacheSingleFlight checks that
// duplicate refs resolved in parallel through the resolution cache still
// share one fetch.
func TestGitHubSkillResolver_Parallel_SharedCacheSingleFlight(t *testing.T) {
	cache, err := newTestResolutionCache(t.TempDir(), 5*time.Minute)
	if err != nil {
		t.Fatalf("NewGitHubResolutionCache: %v", err)
	}
	ft := &fakeSkillTransport{delay: func(string) time.Duration { return 50 * time.Millisecond }}
	r := newFakeTransportResolver(ft)
	r.resolutionCache = cache

	refs := []api.SkillReference{skillRef("skill-0"), skillRef("skill-0"), skillRef("skill-0"), skillRef("skill-0")}
	res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if len(res.Resolved) != len(refs) {
		t.Fatalf("resolved %d of %d refs; errors: %+v", len(res.Resolved), len(refs), res.Errors)
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if len(ft.listed) != 1 {
		t.Errorf("listed %d times, want 1 shared fetch", len(ft.listed))
	}
}

func testGitBlobSHA1(content []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(content))
	_, _ = h.Write(content)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// parallelFileDoer is a githubfetch.Doer that serves multi-file skill trees
// and tracks concurrent raw-file downloads without network I/O.
type parallelFileDoer struct {
	fileCount int
	onRaw     func(ctx context.Context, skillName, fileName string) (*githubfetch.Response, error)

	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	rawStarts   atomic.Int32
}

func (d *parallelFileDoer) fileContent(skillName, fileName string) []byte {
	return []byte(fmt.Sprintf("content of %s/%s\n", skillName, fileName))
}

func (d *parallelFileDoer) fileNames() []string {
	names := make([]string, d.fileCount)
	for i := range names {
		names[i] = fmt.Sprintf("file-%02d.txt", i)
	}
	return names
}

func (d *parallelFileDoer) Open(ctx context.Context, req githubfetch.Request) (*githubfetch.Response, error) {
	u, err := url.Parse(req.URL)
	if err != nil {
		return nil, err
	}
	const listPrefix = "/repos/owner/repo/git/trees/" + testCommitSHA + ":skills/"
	const rawPrefix = "/raw/owner/repo/" + testCommitSHA + "/skills/"

	switch {
	case strings.HasPrefix(u.Path, listPrefix):
		skillName := strings.TrimPrefix(u.Path, listPrefix)
		files := make([]fakeTreeFile, 0, d.fileCount)
		for _, name := range d.fileNames() {
			content := d.fileContent(skillName, name)
			files = append(files, fakeTreeFile{
				Name: name,
				Path: "skills/" + skillName + "/" + name,
				Type: "file",
				Size: len(content),
				SHA:  testGitBlobSHA1(content),
			})
		}
		body, err := testTreeJSON(files)
		if err != nil {
			return nil, err
		}
		return &githubfetch.Response{
			Status: http.StatusOK,
			Header: http.Header{"Content-Type": []string{"application/json"}},
			Body:   io.NopCloser(bytes.NewReader(body)),
		}, nil

	case strings.HasPrefix(u.Path, rawPrefix):
		rest := strings.TrimPrefix(u.Path, rawPrefix)
		skillName, fileName, ok := strings.Cut(rest, "/")
		if !ok {
			return nil, &remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusNotFound}
		}

		d.rawStarts.Add(1)
		cur := d.inFlight.Add(1)
		for {
			prev := d.maxInFlight.Load()
			if cur <= prev || d.maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer d.inFlight.Add(-1)

		if d.onRaw != nil {
			resp, err := d.onRaw(ctx, skillName, fileName)
			if resp != nil || err != nil {
				return resp, err
			}
		}
		content := d.fileContent(skillName, fileName)
		return &githubfetch.Response{
			Status: http.StatusOK,
			Header: http.Header{"Content-Type": []string{"text/plain"}},
			Body:   io.NopCloser(bytes.NewReader(content)),
		}, nil
	}
	return nil, &remotefetch.Error{Reason: remotefetch.ReasonStatus, Status: http.StatusNotFound}
}

func TestGitHubSkillResolver_ParallelFileFetch_BoundedAndDeterministic(t *testing.T) {
	const fileCount = 30
	const expectedCap = 8

	var wantInfos []transfer.FileInfo
	for i := 0; i < fileCount; i++ {
		name := fmt.Sprintf("file-%02d.txt", i)
		content := []byte(fmt.Sprintf("content of big-skill/%s\n", name))
		hash := fmt.Sprintf("sha256:%x", sha256.Sum256(content))
		wantInfos = append(wantInfos, transfer.FileInfo{Path: name, Hash: hash})
	}
	wantBundleHash := transfer.ComputeContentHashV1(wantInfos)

	var firstRunHash string
	for run := 0; run < 3; run++ {
		// Barrier: release once at least 2 downloads are concurrently in flight,
		// so parallelism is proved deterministically without relying on sleep ratios.
		parallelSeen := make(chan struct{})
		var closeOnce sync.Once

		d := &parallelFileDoer{fileCount: fileCount}
		d.onRaw = func(ctx context.Context, _, fileName string) (*githubfetch.Response, error) {
			if d.inFlight.Load() >= 2 {
				closeOnce.Do(func() { close(parallelSeen) })
			}
			// Hold briefly until parallel execution is observed (or safety timeout).
			select {
			case <-parallelSeen:
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
			// Slightly delay even-indexed files so completions happen out of order.
			if strings.HasSuffix(fileName, "0.txt") || strings.HasSuffix(fileName, "2.txt") {
				select {
				case <-time.After(5 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return nil, nil
		}

		r := &GitHubSkillResolver{
			doer:    d,
			token:   "test-token",
			apiBase: "http://github.invalid",
			rawBase: "http://github.invalid/raw",
		}

		res, err := r.Resolve(context.Background(), []api.SkillReference{skillRef("big-skill")}, ResolveOpts{})
		if err != nil {
			t.Fatalf("run %d: Resolve: %v", run, err)
		}
		if len(res.Errors) != 0 {
			t.Fatalf("run %d: unexpected errors: %+v", run, res.Errors)
		}
		if len(res.Resolved) != 1 {
			t.Fatalf("run %d: resolved %d skills, want 1", run, len(res.Resolved))
		}

		maxInFlight := d.maxInFlight.Load()
		if maxInFlight <= 1 {
			t.Fatalf("run %d: maxInFlight = %d, want > 1 (files must download in parallel)", run, maxInFlight)
		}
		if maxInFlight > expectedCap {
			t.Fatalf("run %d: maxInFlight = %d, exceeds cap %d", run, maxInFlight, expectedCap)
		}

		skill := res.Resolved[0]
		if len(skill.Files) != fileCount {
			t.Fatalf("run %d: got %d files, want %d", run, len(skill.Files), fileCount)
		}
		for i, f := range skill.Files {
			if f.Path != wantInfos[i].Path {
				t.Fatalf("run %d: file[%d].Path = %q, want %q (must preserve tree.Files order)", run, i, f.Path, wantInfos[i].Path)
			}
			if f.Hash != wantInfos[i].Hash {
				t.Fatalf("run %d: file[%d].Hash = %q, want %q", run, i, f.Hash, wantInfos[i].Hash)
			}
		}
		if skill.Hash != wantBundleHash {
			t.Fatalf("run %d: bundle hash = %q, want %q", run, skill.Hash, wantBundleHash)
		}
		if run == 0 {
			firstRunHash = skill.Hash
		} else if skill.Hash != firstRunHash {
			t.Fatalf("run %d: bundle hash %q != run 0 hash %q", run, skill.Hash, firstRunHash)
		}
	}
}

func TestGitHubSkillResolver_ParallelFileFetch_ResolverWideCap(t *testing.T) {
	const skillsCount = 4
	const filesPerSkill = 8

	for _, bound := range []int{0, 5} {
		wantCap := bound
		if wantCap == 0 {
			wantCap = githubFileFetchConcurrency
		}
		t.Run(fmt.Sprintf("cap=%d", wantCap), func(t *testing.T) {
			capReached := make(chan struct{})
			var closeOnce sync.Once

			d := &parallelFileDoer{fileCount: filesPerSkill}
			d.onRaw = func(ctx context.Context, _, _ string) (*githubfetch.Response, error) {
				if int(d.inFlight.Load()) >= wantCap {
					closeOnce.Do(func() { close(capReached) })
				}
				select {
				case <-capReached:
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(2 * time.Second):
				}
				return nil, nil
			}

			r := &GitHubSkillResolver{
				doer:              d,
				token:             "test-token",
				apiBase:           "http://github.invalid",
				rawBase:           "http://github.invalid/raw",
				maxConcurrent:     skillsCount,
				maxFileConcurrent: bound,
			}

			refs := make([]api.SkillReference, skillsCount)
			for i := range refs {
				refs[i] = skillRef(fmt.Sprintf("skill-%d", i))
			}
			res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if len(res.Errors) != 0 {
				t.Fatalf("unexpected errors: %+v", res.Errors)
			}
			if len(res.Resolved) != skillsCount {
				t.Fatalf("resolved %d skills, want %d", len(res.Resolved), skillsCount)
			}
			got := int(d.maxInFlight.Load())
			if got != wantCap {
				t.Fatalf("maxInFlight = %d across %d concurrent skills, want %d (resolver-wide cap)", got, skillsCount, wantCap)
			}
		})
	}
}

func TestGitHubSkillResolver_ParallelFileFetch_CancelsOnFirstError(t *testing.T) {
	cases := []struct {
		name           string
		status         int
		headers        http.Header
		wantCode       string
		wantRetryAfter string
	}{
		{
			name:     "not found",
			status:   http.StatusNotFound,
			wantCode: SkillErrCodeNotFound,
		},
		{
			name:           "rate limited",
			status:         http.StatusTooManyRequests,
			headers:        http.Header{"Retry-After": []string{"42"}},
			wantCode:       SkillErrCodeRateLimited,
			wantRetryAfter: "42",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var canceledSiblings atomic.Int32
			siblingEntered := make(chan struct{})
			var enteredOnce sync.Once

			d := &parallelFileDoer{fileCount: 20}
			d.onRaw = func(ctx context.Context, _, fileName string) (*githubfetch.Response, error) {
				if fileName == "file-05.txt" {
					// Wait until at least one sibling is in flight so cancellation is exercised.
					select {
					case <-siblingEntered:
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(2 * time.Second):
					}
					return nil, &remotefetch.Error{
						Reason: remotefetch.ReasonStatus,
						Status: tc.status,
						Header: tc.headers,
						Detail: fmt.Sprintf("HTTP %d", tc.status),
					}
				}
				enteredOnce.Do(func() { close(siblingEntered) })
				<-ctx.Done()
				if errors.Is(ctx.Err(), context.Canceled) {
					canceledSiblings.Add(1)
				}
				return nil, ctx.Err()
			}

			r := &GitHubSkillResolver{
				doer:            d,
				token:           "test-token",
				apiBase:         "http://github.invalid",
				rawBase:         "http://github.invalid/raw",
				resolveBudget:   5 * time.Second,
				downloadTimeout: 5 * time.Second,
			}

			res, err := r.Resolve(context.Background(), []api.SkillReference{skillRef("err-skill")}, ResolveOpts{})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if len(res.Resolved) != 0 {
				t.Fatalf("expected 0 resolved skills, got %d", len(res.Resolved))
			}
			if len(res.Errors) != 1 {
				t.Fatalf("got %d errors, want 1: %+v", len(res.Errors), res.Errors)
			}
			re := res.Errors[0]
			if re.Code != tc.wantCode {
				t.Errorf("error code = %q, want %q (message: %s)", re.Code, tc.wantCode, re.Message)
			}
			if tc.wantRetryAfter != "" && re.RetryAfter != tc.wantRetryAfter {
				t.Errorf("RetryAfter = %q, want %q", re.RetryAfter, tc.wantRetryAfter)
			}
			if canceledSiblings.Load() == 0 {
				t.Errorf("expected sibling downloads to observe ctx cancellation, got 0")
			}
			if got := d.inFlight.Load(); got != 0 {
				t.Errorf("inFlight = %d after Resolve returned, want 0 (goroutine leak)", got)
			}
		})
	}
}

// TestGitHubSkillResolver_ParallelFileFetch_RecoversPanic checks that a panic
// inside a parallel raw-file download worker is recovered per ref, returns a
// generic resolve_failed error without leaking the panic value or credentials,
// cancels sibling workers, leaks no goroutines, and lets other refs resolve.
func TestGitHubSkillResolver_ParallelFileFetch_RecoversPanic(t *testing.T) {
	var canceledSiblings atomic.Int32
	siblingEntered := make(chan struct{})
	var enteredOnce sync.Once

	d := &parallelFileDoer{fileCount: 20}
	d.onRaw = func(ctx context.Context, skillName, fileName string) (*githubfetch.Response, error) {
		if skillName != "boom" {
			return nil, nil
		}
		if fileName == "file-05.txt" {
			select {
			case <-siblingEntered:
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(2 * time.Second):
			}
			panic("raw-download-secret-must-not-leak")
		}
		enteredOnce.Do(func() { close(siblingEntered) })
		<-ctx.Done()
		if errors.Is(ctx.Err(), context.Canceled) {
			canceledSiblings.Add(1)
		}
		return nil, ctx.Err()
	}

	r := &GitHubSkillResolver{
		doer:            d,
		token:           "test-token",
		apiBase:         "http://github.invalid",
		rawBase:         "http://github.invalid/raw",
		resolveBudget:   5 * time.Second,
		downloadTimeout: 5 * time.Second,
	}

	refs := []api.SkillReference{skillRef("skill-0"), skillRef("boom")}
	res, err := r.Resolve(context.Background(), refs, ResolveOpts{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got, want := resolvedNames(res), []string{"skill-0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("resolved = %v, want %v", got, want)
	}
	if len(res.Errors) != 1 {
		t.Fatalf("got %d errors, want 1: %+v", len(res.Errors), res.Errors)
	}
	e := res.Errors[0]
	if e.URI != refs[1].URI || e.Code != SkillErrCodeResolveFailed {
		t.Errorf("error = %+v, want %s for %s", e, SkillErrCodeResolveFailed, refs[1].URI)
	}
	if strings.Contains(e.Message, "raw-download-secret") || strings.Contains(e.Message, "test-token") {
		t.Errorf("error message carries panic or credential material: %q", e.Message)
	}
	if canceledSiblings.Load() == 0 {
		t.Errorf("expected sibling downloads to observe ctx cancellation, got 0")
	}
	if got := d.inFlight.Load(); got != 0 {
		t.Errorf("inFlight = %d after Resolve returned, want 0 (goroutine leak)", got)
	}
}

// httpCloseableDoer wraps an *http.Client backed by an *http.Transport and
// implements CloseIdleConnections so tests can verify whether Resolve closes
// idle keep-alive connections on its own defaultDoer vs an externally shared
// doer.
type httpCloseableDoer struct {
	client          *http.Client
	closeIdleCalled atomic.Int32
}

func (d *httpCloseableDoer) Open(ctx context.Context, req githubfetch.Request) (*githubfetch.Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.URL, nil)
	if err != nil {
		return nil, err
	}
	if req.Authorization != "" {
		httpReq.Header.Set("Authorization", req.Authorization)
	}
	for k, vals := range req.Header {
		for _, v := range vals {
			httpReq.Header.Add(k, v)
		}
	}
	resp, err := d.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	return &githubfetch.Response{
		Status: resp.StatusCode,
		Header: resp.Header,
		Body:   resp.Body,
	}, nil
}

func (d *httpCloseableDoer) CloseIdleConnections() {
	d.closeIdleCalled.Add(1)
	d.client.CloseIdleConnections()
}

func newSkillHTTPTestServer(t *testing.T) (*httptest.Server, *atomic.Int64, <-chan struct{}) {
	t.Helper()
	var newConns atomic.Int64
	closedCh := make(chan struct{}, 8)

	content := []byte("# hello skill\n")
	treeBody, err := testTreeJSON([]fakeTreeFile{{
		Name: "SKILL.md",
		Path: "skills/demo/SKILL.md",
		Type: "file",
		Size: len(content),
		SHA:  testGitBlobSHA1(content),
	}})
	if err != nil {
		t.Fatalf("testTreeJSON: %v", err)
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/git/trees/" + testCommitSHA + ":skills/demo":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(treeBody)
		case "/raw/owner/repo/" + testCommitSHA + "/skills/demo/SKILL.md":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(content)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			newConns.Add(1)
		case http.StateClosed:
			select {
			case closedCh <- struct{}{}:
			default:
			}
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, &newConns, closedCh
}

func TestGitHubSkillResolver_Resolve_ClosesOwnIdleConnectionsOnly(t *testing.T) {
	t.Run("closes owned defaultDoer idle connections on Resolve return", func(t *testing.T) {
		srv, newConns, closedCh := newSkillHTTPTestServer(t)
		client := srv.Client()
		t.Cleanup(client.CloseIdleConnections)
		doer := &httpCloseableDoer{client: client}

		r := &GitHubSkillResolver{
			defaultDoer: doer,
			token:       "test-token",
			apiBase:     srv.URL,
			rawBase:     srv.URL + "/raw",
		}

		res, err := r.Resolve(context.Background(), []api.SkillReference{skillRef("demo")}, ResolveOpts{})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if len(res.Errors) != 0 || len(res.Resolved) != 1 {
			t.Fatalf("unexpected result: resolved=%d errors=%+v", len(res.Resolved), res.Errors)
		}
		if got := newConns.Load(); got != 1 {
			t.Fatalf("newConns = %d, want 1 (connection reused across tree + raw)", got)
		}
		if got := doer.closeIdleCalled.Load(); got != 1 {
			t.Fatalf("CloseIdleConnections calls = %d, want 1", got)
		}
		select {
		case <-closedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for server to observe StateClosed after Resolve returned")
		}
	})

	t.Run("does not close externally injected shared doer", func(t *testing.T) {
		srv, newConns, _ := newSkillHTTPTestServer(t)
		client := srv.Client()
		t.Cleanup(client.CloseIdleConnections)
		sharedDoer := &httpCloseableDoer{client: client}

		r := &GitHubSkillResolver{
			doer:    sharedDoer,
			token:   "test-token",
			apiBase: srv.URL,
			rawBase: srv.URL + "/raw",
		}

		for i := 0; i < 2; i++ {
			res, err := r.Resolve(context.Background(), []api.SkillReference{skillRef("demo")}, ResolveOpts{})
			if err != nil {
				t.Fatalf("Resolve #%d: %v", i, err)
			}
			if len(res.Errors) != 0 || len(res.Resolved) != 1 {
				t.Fatalf("Resolve #%d unexpected result: resolved=%d errors=%+v", i, len(res.Resolved), res.Errors)
			}
		}
		if got := sharedDoer.closeIdleCalled.Load(); got != 0 {
			t.Fatalf("CloseIdleConnections called %d times on externally injected shared doer, want 0", got)
		}
		if got := newConns.Load(); got != 1 {
			t.Fatalf("newConns = %d across two Resolve calls on shared doer, want 1 (connection remained pooled)", got)
		}
	})
}
