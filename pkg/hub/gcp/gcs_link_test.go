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

//go:build !no_sqlite

package gcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Fakes (in-memory only, live in _test.go, with call counters for the
// zero-call and zero-mint assertions).
// ---------------------------------------------------------------------------

// fakeGCSBlockingTokenGenerator simulates a hung IAM call: GenerateAccessToken
// blocks until its ctx is done, then returns ctx.Err(), instead of returning
// immediately like fakeGCSTokenGenerator. Unblock forces any in-flight or
// future call to return even if ctx is never canceled, so a test can
// guarantee (e.g. via t.Cleanup) that no call outlives it.
type fakeGCSBlockingTokenGenerator struct {
	mu              sync.Mutex
	calls           int
	inFlight        int
	maxInFlightSeen int
	entered         chan struct{}
	unblock         chan struct{}
	unblockOnce     sync.Once
}

var _ gcpclient.GCPTokenGenerator = (*fakeGCSBlockingTokenGenerator)(nil)

func newFakeGCSBlockingTokenGenerator() *fakeGCSBlockingTokenGenerator {
	return &fakeGCSBlockingTokenGenerator{
		entered: make(chan struct{}, 64),
		unblock: make(chan struct{}),
	}
}

func (f *fakeGCSBlockingTokenGenerator) Unblock() {
	f.unblockOnce.Do(func() { close(f.unblock) })
}

func (f *fakeGCSBlockingTokenGenerator) GenerateAccessToken(ctx context.Context, _ string, _ []string) (*gcpclient.GCPAccessToken, error) {
	f.mu.Lock()
	f.calls++
	f.inFlight++
	if f.inFlight > f.maxInFlightSeen {
		f.maxInFlightSeen = f.inFlight
	}
	f.mu.Unlock()
	select {
	case f.entered <- struct{}{}:
	default:
	}
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.unblock:
		return nil, errors.New("fakeGCSBlockingTokenGenerator: unblocked by test cleanup")
	}
}

func (f *fakeGCSBlockingTokenGenerator) GenerateIDToken(context.Context, string, string) (*gcpclient.GCPIDToken, error) {
	return nil, errors.New("fakeGCSBlockingTokenGenerator: GenerateIDToken not implemented")
}

func (f *fakeGCSBlockingTokenGenerator) VerifyImpersonation(context.Context, string) error {
	return nil
}

func (f *fakeGCSBlockingTokenGenerator) ServiceAccountEmail() string {
	return "hub-sa@test-hub-project.iam.gserviceaccount.com"
}

func (f *fakeGCSBlockingTokenGenerator) mintCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeGCSBlockingTokenGenerator) maxInFlight() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxInFlightSeen
}

// ---------------------------------------------------------------------------
// Parity vector table: one table of {body, bucket, object, linked,
// serverAllowed} cases, present verbatim in this file and in
// web/src/utils/chat-file-links.test.ts.
// ---------------------------------------------------------------------------

type gcsParityVector struct {
	name          string
	body          string
	bucket        string
	object        string
	linked        bool // documented for cross-reference; asserted in chat-file-links.test.ts
	serverAllowed bool // asserted here via BodyReferencesGCSURI
}

var gcsParityVectors = []gcsParityVector{
	{
		name:          "cross-project-exchange-uri",
		body:          "see gs://scion-xproject-exchange/workspace-volumes/dev-brief.md",
		bucket:        "scion-xproject-exchange",
		object:        "workspace-volumes/dev-brief.md",
		linked:        true,
		serverAllowed: true,
	},
	{name: "exact-object", body: "gs://bkt/abc.md", bucket: "bkt", object: "abc.md", linked: true, serverAllowed: true},
	{name: "prefix-single-char", body: "gs://bkt/abc.md", bucket: "bkt", object: "a", linked: false, serverAllowed: false},
	{name: "prefix-stem", body: "gs://bkt/abc.md", bucket: "bkt", object: "abc", linked: false, serverAllowed: false},
	{name: "prefix-partial-extension", body: "gs://bkt/abc.md", bucket: "bkt", object: "abc.m", linked: false, serverAllowed: false},
	{name: "scheme-prefixed-not-a-link", body: "xgs://bkt/o", bucket: "bkt", object: "o", linked: false, serverAllowed: false},
	{name: "leading-slash-not-a-link", body: "/gs://bkt/o", bucket: "bkt", object: "o", linked: false, serverAllowed: false},
	{name: "parenthesized-trailing-dot", body: "(gs://bkt/o.md).", bucket: "bkt", object: "o.md", linked: true, serverAllowed: true},
	{name: "nested-workspace-path-no-collision", body: "gs://bkt/workspace/x.md, ok", bucket: "bkt", object: "workspace/x.md", linked: true, serverAllowed: true},
	{name: "trailing-slash-directory", body: "gs://bkt/dir/", bucket: "bkt", object: "dir", linked: false, serverAllowed: false},
	{name: "backtick-wrapped", body: "`gs://scion-xproject-exchange/workspace-volumes/dev-brief.md`", bucket: "scion-xproject-exchange", object: "workspace-volumes/dev-brief.md", linked: true, serverAllowed: true},
	{name: "underscore-blocks-right-boundary", body: "gs://bkt/abc.md_extra", bucket: "bkt", object: "abc.md", linked: false, serverAllowed: false},
	{name: "underscore-blocks-left-boundary", body: "x_gs://bkt/o.txt", bucket: "bkt", object: "o.txt", linked: false, serverAllowed: false},
	{name: "trailing-tilde-full-object", body: "gs://bkt/secret~", bucket: "bkt", object: "secret~", linked: true, serverAllowed: true},
	{name: "trailing-tilde-truncated-object", body: "gs://bkt/secret~", bucket: "bkt", object: "secret", linked: false, serverAllowed: false},
	{name: "trailing-plus-full-object", body: "gs://bkt/data+", bucket: "bkt", object: "data+", linked: true, serverAllowed: true},
	{name: "trailing-plus-truncated-object", body: "gs://bkt/data+", bucket: "bkt", object: "data", linked: false, serverAllowed: false},
	{name: "trailing-double-equals-full-object", body: "gs://bkt/key==", bucket: "bkt", object: "key==", linked: true, serverAllowed: true},
	{name: "trailing-double-equals-truncated-object", body: "gs://bkt/key==", bucket: "bkt", object: "key", linked: false, serverAllowed: false},
	{name: "trailing-percent-full-object", body: "gs://bkt/report%", bucket: "bkt", object: "report%", linked: true, serverAllowed: true},
	{name: "trailing-percent-truncated-object", body: "gs://bkt/report%", bucket: "bkt", object: "report", linked: false, serverAllowed: false},
	{name: "trailing-at-full-object", body: "gs://bkt/a@", bucket: "bkt", object: "a@", linked: true, serverAllowed: true},
	{name: "trailing-at-truncated-object", body: "gs://bkt/a@", bucket: "bkt", object: "a", linked: false, serverAllowed: false},
	{name: "fragment-continuation-hash", body: "gs://bkt/a#frag", bucket: "bkt", object: "a", linked: false, serverAllowed: false},
	{name: "fragment-continuation-query", body: "gs://bkt/a?x=1", bucket: "bkt", object: "a", linked: false, serverAllowed: false},
	{name: "fragment-continuation-amp", body: "gs://bkt/a&b", bucket: "bkt", object: "a", linked: false, serverAllowed: false},
	{name: "trailing-question-end-of-sentence", body: "see gs://bkt/o.md?", bucket: "bkt", object: "o.md", linked: true, serverAllowed: true},
	{name: "double-quoted-wrapping", body: `"gs://bkt/o.md"`, bucket: "bkt", object: "o.md", linked: true, serverAllowed: true},
	{name: "parenthesized-wrapping", body: "(gs://bkt/o.md)", bucket: "bkt", object: "o.md", linked: true, serverAllowed: true},
	{name: "space-in-name-accepted-edge", body: "gs://bkt/my file.txt", bucket: "bkt", object: "my", linked: true, serverAllowed: true},
	{name: "nested-tilde-inner-never-a-candidate", body: "gs://b1b/a~gs://b1b/c", bucket: "b1b", object: "c", linked: false, serverAllowed: false},
	{name: "nested-tilde-outer-allowed", body: "gs://b1b/a~gs://b1b/c", bucket: "b1b", object: "a~gs://b1b/c", linked: true, serverAllowed: true},
	{name: "nested-comma-inner-never-a-candidate", body: "gs://b1b/a,gs://b1b/c", bucket: "b1b", object: "c", linked: false, serverAllowed: false},
	{name: "nested-comma-outer-allowed", body: "gs://b1b/a,gs://b1b/c", bucket: "b1b", object: "a,gs://b1b/c", linked: true, serverAllowed: true},
	{name: "nested-cross-bucket-inner-never-a-candidate", body: "gs://pub/x=gs://sec/key", bucket: "sec", object: "key", linked: false, serverAllowed: false},
	{name: "nested-cross-bucket-outer-allowed", body: "gs://pub/x=gs://sec/key", bucket: "pub", object: "x=gs://sec/key", linked: true, serverAllowed: true},
	{name: "multiple-independent-occurrences-first", body: "gs://bkt/a gs://bkt/b", bucket: "bkt", object: "a", linked: true, serverAllowed: true},
	{name: "multiple-independent-occurrences-second", body: "gs://bkt/a gs://bkt/b", bucket: "bkt", object: "b", linked: true, serverAllowed: true},
	{name: "backslash-voids-candidate", body: `gs://bkt/secret\_v2`, bucket: "bkt", object: "secret", linked: true, serverAllowed: false},
	{name: "backslash-voids-candidate-unescaped-object", body: `gs://bkt/secret\_v2`, bucket: "bkt", object: "secret_v2", linked: false, serverAllowed: false},
	{name: "bucket-not-followed-by-slash-colon", body: "gs://bkt:o.txt", bucket: "bkt", object: "o.txt", linked: false, serverAllowed: false},
	{name: "bucket-not-followed-by-slash-tilde", body: "gs://bkt~o.txt", bucket: "bkt", object: "o.txt", linked: false, serverAllowed: false},
	{name: "trailing-question-then-whitespace", body: "is it gs://bkt/o.md? next", bucket: "bkt", object: "o.md", linked: true, serverAllowed: true},
	{name: "trimmed-punct-then-fragment-hash", body: "gs://bkt/a.#frag", bucket: "bkt", object: "a", linked: true, serverAllowed: true},
	{name: "trimmed-punct-then-fragment-query", body: "gs://bkt/a,?x", bucket: "bkt", object: "a", linked: true, serverAllowed: true},
}

func TestGCSLink_StrikethroughServerAllowsLiteralTildes(t *testing.T) {
	require.True(t, BodyReferencesGCSURI("~~gs://b1b/o~~", "b1b", "o~~"))
	require.False(t, BodyReferencesGCSURI("~~gs://b1b/o~~", "b1b", "o"))
}

func TestGCSLink_ClientWiderMismatches_ServerRejectsEntirely(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		object string
	}{
		{name: "emphasis", body: "_gs://bkt/o_ done", object: "o"},
		{name: "tag-split-question", body: "gs://bkt/a?`x` done", object: "a"},
		{name: "raw-entity-amp", body: "gs://bkt/a&amp; done", object: "a"},
		{name: "strong-emphasis-after-question", body: "gs://bkt/a?**x** done", object: "a"},
		{name: "raw-entity-lt", body: "gs://bkt/a&lt;x done", object: "a"},
		{name: "raw-entity-quot", body: `gs://bkt/a&quot;x done`, object: "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, BodyReferencesGCSURI(tc.body, "bkt", tc.object))
		})
	}
}

func TestGCSLink_ParityVectors(t *testing.T) {
	for _, v := range gcsParityVectors {
		t.Run(v.name, func(t *testing.T) {
			got := BodyReferencesGCSURI(v.body, v.bucket, v.object)
			if got != v.serverAllowed {
				t.Errorf("BodyReferencesGCSURI(%q, %q, %q) = %v, want %v", v.body, v.bucket, v.object, got, v.serverAllowed)
			}
		})
	}
}

func TestGCSLink_EveryWhitespaceByteTerminatesContinuation(t *testing.T) {
	for _, b := range []byte{' ', '\t', '\n', '\r', '\f', '\v'} {
		body := "gs://bkt/o.md?" + string(b) + "next"
		t.Run(fmt.Sprintf("byte_%#x", b), func(t *testing.T) {
			require.True(t, BodyReferencesGCSURI(body, "bkt", "o.md"))
		})
	}
}

func TestGCSLink_EveryTrimByteIsTrimmed(t *testing.T) {
	for _, b := range []byte{'.', ',', ':', '!', '$', '*', '(', ')', '-'} {
		body := "gs://bkt/a" + string(b)
		t.Run(fmt.Sprintf("byte_%c", b), func(t *testing.T) {
			require.True(t, BodyReferencesGCSURI(body, "bkt", "a"))
		})
	}
}

func TestGCSLink_UppercaseObjectBytesAreObjectClass(t *testing.T) {
	require.True(t, BodyReferencesGCSURI("gs://bkt/ABC", "bkt", "ABC"))
}

func TestGCSLink_ParityVector_RequiredExchangeURIEndToEnd(t *testing.T) {
	f := newGCSFixture(t)
	const bucket = "scion-xproject-exchange"
	const object = "workspace-volumes/dev-brief.md"
	viewer, msg := gcsHappyPathFixture(t, f, "xproject", "gs://"+bucket+"/"+object)
	f.source.putObject(bucket, object, &storage.ObjectAttrs{Size: 5, Generation: 1, ContentType: "text/markdown"}, []byte("# hi\n"))

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, bucket, object))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "# hi\n", rec.Body.String())
}

// ---------------------------------------------------------------------------
// Feature off.
// ---------------------------------------------------------------------------

func TestGCSLink_FeatureOff(t *testing.T) {
	f := newGCSFixture(t)
	f.deps.tokenGenerator = nil
	viewer := gcsTestUser(t, f.store, "off-viewer")

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(hubtestutil.TID("off-msg"), "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, `{"error":{"code":"not_found","message":"Object not found"}}`, rec.Body.String())
}

func TestGCSLink_Deny_FeatureOffDespiteValidFixture(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "featureoffvalid", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))

	f.deps.tokenGenerator = nil

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonFeatureOff, events[0].Reason)
}

func TestGCSLink_MintFailure_502(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "mintfail", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))
	f.gen.failMint = true

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonMintFailed, events[0].Reason)
}

func TestGCSLink_MintBoundedByRequestDeadlineAndReleasesSlot(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "minttimeout", "gs://bkt/o.txt")

	before := goroutineBaseline()

	gen := newFakeGCSBlockingTokenGenerator()
	t.Cleanup(gen.Unblock)
	f.deps.tokenGenerator = gen
	f.deps.gcsLink.SourceFactory = nil

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reqCtx = f.deps.env.Callers.WithContext(reqCtx, userIdentityFor(viewer))
	req := httptest.NewRequest(http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"), nil).WithContext(reqCtx)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	start := time.Now()
	go func() {
		f.handler().ServeHTTP(rec, req)
		close(done)
	}()

	select {
	case <-gen.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the mint was never entered within 5s")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not complete within 5s of the request ctx being canceled: the mint is not bounded by the request ctx")
	}
	elapsed := time.Since(start)

	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.Less(t, elapsed, 2*time.Second, "the mint should return promptly once its ctx is canceled")
	require.Equal(t, 1, gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonMintFailed, events[0].Reason)

	require.Equal(t, 0, len(f.deps.gcsLink.Sem), "the concurrency slot held by the mint-failure request must be released")

	gen.Unblock()
	requireNoGoroutineLeak(t, before)
}

func TestGCSLink_RealSource_MintFailureSurfacesEagerly(t *testing.T) {
	gen := &fakeGCSTokenGenerator{failMint: true}
	deps := newUnitDeps()
	deps.tokenGenerator = gen

	svc := New(deps)
	_, release, err := svc.GcsObjectSourceFor(context.Background(), "sa@test.iam.gserviceaccount.com")
	release()
	require.Error(t, err)
	require.Equal(t, 1, gen.mintCount())
}

func TestGCSLink_WriteDeadlineBoundsStalledClientWrite(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "writedeadline", "gs://bkt/big.txt")

	body := bytes.Repeat([]byte("x"), 8*1024*1024)
	f.source.putObject("bkt", "big.txt", &storage.ObjectAttrs{Size: int64(len(body)), Generation: 1}, body)
	f.deps.gcsLink.RequestDeadlineOverride = 300 * time.Millisecond

	authedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := f.deps.env.Callers.WithContext(r.Context(), userIdentityFor(viewer))
		f.handler().ServeHTTP(w, r.WithContext(ctx))
	})
	hubTS := httptest.NewServer(authedHandler)
	defer hubTS.Close()

	before := goroutineBaseline()

	conn, err := net.Dial("tcp", hubTS.Listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(1024))

	req, err := http.NewRequest(http.MethodGet, hubTS.URL+gcsRequestPath(msg.ID, "bkt", "big.txt"), nil)
	require.NoError(t, err)
	require.NoError(t, req.Write(conn))

	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	start := time.Now()
	deadlineHit := make(chan struct{})
	go func() {
		for len(f.deps.gcsLink.Sem) > 0 {
			time.Sleep(10 * time.Millisecond)
		}
		close(deadlineHit)
	}()
	select {
	case <-deadlineHit:
	case <-time.After(5 * time.Second):
		t.Fatal("the concurrency slot was not released within 5s: the stalled write is not bounded")
	}
	elapsed := time.Since(start)
	require.Less(t, elapsed, 3*time.Second, "the write should be bounded by the ~300ms request-deadline override, not the stalled connection")

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, "allow", events[0].Decision, "the response had already started (200, headers sent) by the time the write stalled")
	require.Equal(t, GCSLinkReasonUpstreamError, events[0].Reason, "a write that fails partway through is audited the same way a failed read partway through is")

	_ = conn.Close()
	requireNoGoroutineLeak(t, before)
}

func gcsConcurrentSourceCalls(t *testing.T, svc *Service, email string, n int, ctxTimeout time.Duration) []error {
	t.Helper()
	results := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), ctxTimeout)
			defer cancel()
			_, release, err := svc.GcsObjectSourceFor(ctx, email)
			release()
			results[i] = err
		}(i)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent GcsObjectSourceFor calls did not complete within 5s")
	}
	return results
}

func TestGCSLink_ConcurrentSameSARequestsDoNotSerialize(t *testing.T) {
	before := goroutineBaseline()
	const email = "sa-concurrent@test.iam.gserviceaccount.com"
	gen := newFakeGCSBlockingTokenGenerator()
	t.Cleanup(gen.Unblock)
	deps := newUnitDeps()
	deps.tokenGenerator = gen
	svc := New(deps)

	start := time.Now()
	results := gcsConcurrentSourceCalls(t, &svc, email, 4, 300*time.Millisecond)
	elapsed := time.Since(start)

	require.Less(t, elapsed, 2*time.Second, "every call should return around its own ~300ms ctx deadline, not serialize behind the others")
	for i, err := range results {
		require.ErrorIs(t, err, context.DeadlineExceeded, "call %d", i)
	}
	require.Equal(t, 4, gen.mintCount(), "each request mints its own token independently; nothing is deduped")
	require.Equal(t, 4, gen.maxInFlight(), "all 4 mints must be in progress at once, not serialized behind one another")

	gen.Unblock()
	requireNoGoroutineLeak(t, before)
}

// ---------------------------------------------------------------------------
// Allowed fetches (project topic, agent<->user DM).
// ---------------------------------------------------------------------------

func TestGCSLink_Allowed_ProjectTopic(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "topic-ok", "gs://bkt/dir/o.txt")
	f.source.putObject("bkt", "dir/o.txt", &storage.ObjectAttrs{Size: 11, Generation: 42}, []byte("hello world"))

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "dir/o.txt"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "hello world", rec.Body.String())
	require.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Equal(t, "11", rec.Header().Get("Content-Length"))
	require.Equal(t, `attachment; filename*=UTF-8''o.txt`, rec.Header().Get("Content-Disposition"))
	require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
	require.Equal(t, gcsUntrustedContentSandboxCSP, rec.Header().Get("Content-Security-Policy"))
	require.Equal(t, gcsUntrustedContentPermissionsPolicy, rec.Header().Get("Permissions-Policy"))
	require.Equal(t, "no-referrer", rec.Header().Get("Referrer-Policy"))
	require.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
	require.Equal(t, "42", rec.Header().Get("X-Scion-Gcs-Generation"))

	call, ok := f.gen.lastCall()
	require.True(t, ok, "expected a mint call")
	require.Equal(t, "sa-a-topic-ok@test.iam.gserviceaccount.com", call.email)
	require.Equal(t, []string{"https://www.googleapis.com/auth/devstorage.read_only"}, call.scopes)
}

func TestGCSLink_Allowed_AgentUserDM(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "dm-project")
	sa := gcsTestSA(t, f.store, project, "dm-sa", "sa-dm@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "dm-agent", gcsAssignedIdentity(sa))
	viewer := gcsTestUser(t, f.store, "dm-viewer")
	conv := gcsTestDM(t, f.store, "dm-conv", "dm:agent:"+agent.ID+":user:"+viewer.ID)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "dm-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/note.txt", agentID: agent.ID, conversationID: conv.ID,
	})
	f.source.putObject("bkt", "note.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "note.txt"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "hi", rec.Body.String())
}

// ---------------------------------------------------------------------------
// Identical 404 across every deny path.
// ---------------------------------------------------------------------------

func TestGCSLink_Deny_MessageIDUnknown(t *testing.T) {
	f := newGCSFixture(t)
	viewer, _ := gcsHappyPathFixture(t, f, "unknown-msg", "gs://bkt/o.txt")

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(hubtestutil.TID("does-not-exist"), "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)
	require.Zero(t, f.gen.mintCount())
}

func TestGCSLink_Deny_ViewerWithoutProjectRead(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "noread-project")
	sa := gcsTestSA(t, f.store, project, "noread-sa", "sa-noread@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "noread-agent", gcsAssignedIdentity(sa))
	conv := gcsTestTopic(t, f.store, project, "noread-topic")
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "noread-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: conv.ID,
	})
	memberViewer := gcsTestUser(t, f.store, "noread-member")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, memberViewer.ID, store.GroupMemberRoleMember)
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))
	okRec := f.doAsUser(t, memberViewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())

	outsider := gcsTestUser(t, f.store, "noread-outsider")
	before := len(f.audit.all())
	rec := f.doAsUser(t, outsider, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())

	events := f.audit.all()
	require.Len(t, events, before+1)
	require.Equal(t, GCSLinkReasonMessageNotReadable, events[before].Reason)
}

func TestGCSLink_Deny_ViewerNotDMParticipant(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "dmnp-project")
	sa := gcsTestSA(t, f.store, project, "dmnp-sa", "sa-dmnp@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "dmnp-agent", gcsAssignedIdentity(sa))
	participant := gcsTestUser(t, f.store, "dmnp-participant")
	conv := gcsTestDM(t, f.store, "dmnp-conv", "dm:agent:"+agent.ID+":user:"+participant.ID)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "dmnp-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: conv.ID,
	})
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))

	okRec := f.doAsUser(t, participant, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())

	outsider := gcsTestUser(t, f.store, "dmnp-outsider")
	before := len(f.audit.all())
	rec := f.doAsUser(t, outsider, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())

	events := f.audit.all()
	require.Len(t, events, before+1)
	require.Equal(t, GCSLinkReasonMessageNotReadable, events[before].Reason)
}

func TestGCSLink_Deny_UserSentMessage(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "usersent-project")
	conv := gcsTestTopic(t, f.store, project, "usersent-topic")
	sender := gcsTestUser(t, f.store, "usersent-sender")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, sender.ID, store.GroupMemberRoleMember)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "usersent-msg", projectID: project.ID, sender: "user:" + sender.Email, senderID: sender.ID,
		body: "gs://bkt/o.txt", conversationID: conv.ID,
	})

	rec := f.doAsUser(t, sender, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonSenderNotAgent, events[0].Reason)
}

func TestGCSLink_Deny_UserUserDM(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "uu-project")
	alice := gcsTestUser(t, f.store, "uu-alice")
	bob := gcsTestUser(t, f.store, "uu-bob")
	conv := gcsTestDM(t, f.store, "uu-conv", "dm:user:"+alice.ID+":user:"+bob.ID)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "uu-msg", projectID: project.ID, sender: "user:" + alice.Email, senderID: alice.ID,
		body: "gs://bkt/o.txt", conversationID: conv.ID,
	})

	rec := f.doAsUser(t, bob, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonSenderNotAgent, events[0].Reason)
}

func TestGCSLink_Deny_AgentPassthroughMode(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "passthrough-project")
	agent := gcsTestAgent(t, f.store, project, "passthrough-agent", &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModePassthrough})
	conv := gcsTestTopic(t, f.store, project, "passthrough-topic")
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "passthrough-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: conv.ID,
	})
	viewer := gcsTestUser(t, f.store, "passthrough-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonNoSA, events[0].Reason)
}

func TestGCSLink_Deny_PassthroughWithStaleSAFields(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "stalesa-project")
	sa := gcsTestSA(t, f.store, project, "stalesa-sa", "sa-stalesa@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "stalesa-agent", &store.GCPIdentityConfig{
		MetadataMode: store.GCPMetadataModePassthrough, ServiceAccountID: sa.ID, ServiceAccountEmail: sa.Email,
	})
	conv := gcsTestTopic(t, f.store, project, "stalesa-topic")
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "stalesa-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: conv.ID,
	})
	viewer := gcsTestUser(t, f.store, "stalesa-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonNoSA, events[0].Reason)
}

func TestGCSLink_Deny_AgentNoGCPIdentity(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "noidentity-project")
	agent := gcsTestAgent(t, f.store, project, "noidentity-agent", nil)
	conv := gcsTestTopic(t, f.store, project, "noidentity-topic")
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "noidentity-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: conv.ID,
	})
	viewer := gcsTestUser(t, f.store, "noidentity-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonNoSA, events[0].Reason)
}

func TestGCSLink_Deny_SARecordDeleted(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "sadeleted", "gs://bkt/o.txt")
	require.NoError(t, f.store.DeleteGCPServiceAccount(context.Background(), hubtestutil.TID("sadeleted-sa-a")))

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonNoSA, events[0].Reason)
}

func TestGCSLink_Deny_AgentDeleted(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "agentdeleted", "gs://bkt/o.txt")
	require.NoError(t, f.store.DeleteAgent(context.Background(), hubtestutil.TID("agentdeleted-agent")))

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonSenderNotAgent, events[0].Reason)
}

func TestGCSLink_Deny_ForgedSender_BrokerInboundEmptySenderID(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "forged-project")
	conv := gcsTestTopic(t, f.store, project, "forged-topic")
	viewer := gcsTestUser(t, f.store, "forged-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "forged-msg", projectID: project.ID, sender: "agent:x", senderID: "",
		body: "gs://bkt/o.txt", conversationID: conv.ID,
	})

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())
}

func TestGCSLink_Deny_SenderIDSlugMismatch(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "slugmismatch-project")
	sa := gcsTestSA(t, f.store, project, "slugmismatch-sa", "sa-slugmismatch@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "slugmismatch-agent", gcsAssignedIdentity(sa))
	conv := gcsTestTopic(t, f.store, project, "slugmismatch-topic")
	viewer := gcsTestUser(t, f.store, "slugmismatch-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "slugmismatch-msg", projectID: project.ID, sender: "agent:someone-else", senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: conv.ID,
	})

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())
}

func TestGCSLink_Deny_SenderNoAgentPrefixAtAll(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "noprefix-project")
	sa := gcsTestSA(t, f.store, project, "noprefix-sa", "sa-noprefix@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "noprefix-agent", gcsAssignedIdentity(sa))
	conv := gcsTestTopic(t, f.store, project, "noprefix-topic")
	viewer := gcsTestUser(t, f.store, "noprefix-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "noprefix-msg", projectID: project.ID, sender: "not-agent-shaped", senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: conv.ID,
	})

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())
}

func TestGCSLink_Deny_EmptyConversationID(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "emptyconv-project")
	sa := gcsTestSA(t, f.store, project, "emptyconv-sa", "sa-emptyconv@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "emptyconv-agent", gcsAssignedIdentity(sa))
	viewer := gcsTestUser(t, f.store, "emptyconv-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "emptyconv-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: "",
	})

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())
}

func TestGCSLink_Deny_AgentTokenCaller(t *testing.T) {
	f := newGCSFixture(t)
	_, msg := gcsHappyPathFixture(t, f, "agenttoken", "gs://bkt/o.txt")
	project := gcsTestProject(t, f, "agenttoken-caller-project")
	callerAgent := gcsTestAgent(t, f.store, project, "agenttoken-caller", nil)

	rec := f.doAsIdentity(t, &fakeAgentIdentity{id: callerAgent.ID, projectID: project.ID}, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonNotUser, events[0].Reason)
}

// ---------------------------------------------------------------------------
// URI-in-body boundary, with a positive control per row.
// ---------------------------------------------------------------------------

func TestGCSLink_URIBoundary(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "boundary-project")
	sa := gcsTestSA(t, f.store, project, "boundary-sa", "sa-boundary@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "boundary-agent", gcsAssignedIdentity(sa))
	conv := gcsTestTopic(t, f.store, project, "boundary-topic")
	viewer := gcsTestUser(t, f.store, "boundary-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "boundary-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/abc.md", agentID: agent.ID, conversationID: conv.ID,
	})
	f.source.putObject("bkt", "abc.md", &storage.ObjectAttrs{Size: 1, Generation: 1}, []byte("x"))
	for _, object := range []string{"a", "abc", "abc.m"} {
		f.source.putObject("bkt", object, &storage.ObjectAttrs{Size: 6, Generation: 1}, []byte("canary"))
	}

	okRec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "abc.md"))
	require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())

	for _, object := range []string{"a", "abc", "abc.m"} {
		t.Run("prefix_"+object, func(t *testing.T) {
			before := len(f.audit.all())
			rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", object))
			require.Equal(t, http.StatusNotFound, rec.Code)
			require.JSONEq(t, gcsExpected404Body, rec.Body.String())
			require.NotContains(t, rec.Body.String(), "canary")

			events := f.audit.all()
			require.Len(t, events, before+1)
			require.Equal(t, GCSLinkReasonURINotInBody, events[before].Reason)
		})
	}

	xgsMsg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "boundary-xgs-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "xgs://bkt/o", agentID: agent.ID, conversationID: conv.ID,
	})
	f.source.putObject("bkt", "o", &storage.ObjectAttrs{Size: 6, Generation: 1}, []byte("canary"))
	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(xgsMsg.ID, "bkt", "o"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())

	parenMsg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "boundary-paren-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "(gs://bkt/o.md).", agentID: agent.ID, conversationID: conv.ID,
	})
	f.source.putObject("bkt", "o.md", &storage.ObjectAttrs{Size: 1, Generation: 1}, []byte("x"))
	parenRec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(parenMsg.ID, "bkt", "o.md"))
	require.Equal(t, http.StatusOK, parenRec.Code, parenRec.Body.String())
}

func TestGCSLink_URIBoundary_TrailingFinalCharRun(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "trailingfinal-project")
	sa := gcsTestSA(t, f.store, project, "trailingfinal-sa", "sa-trailingfinal@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "trailingfinal-agent", gcsAssignedIdentity(sa))
	conv := gcsTestTopic(t, f.store, project, "trailingfinal-topic")
	viewer := gcsTestUser(t, f.store, "trailingfinal-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)

	for _, c := range []struct {
		name              string
		posted, truncated string
	}{
		{"tilde", "secret~", "secret"},
		{"plus", "data+", "data"},
		{"double-equals", "key==", "key"},
		{"percent", "report%", "report"},
		{"at", "a@", "a"},
	} {
		t.Run(c.name, func(t *testing.T) {
			msg := gcsTestMessage(t, f.store, gcsMessageSpec{
				seed: "trailingfinal-" + c.name, projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
				body: "gs://bkt/" + c.posted, agentID: agent.ID, conversationID: conv.ID,
			})
			f.source.putObject("bkt", c.posted, &storage.ObjectAttrs{Size: 1, Generation: 1}, []byte("x"))
			f.source.putObject("bkt", c.truncated, &storage.ObjectAttrs{Size: 6, Generation: 1}, []byte("canary"))

			okRec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", c.posted))
			require.Equal(t, http.StatusOK, okRec.Code, okRec.Body.String())

			truncRec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", c.truncated))
			require.Equal(t, http.StatusNotFound, truncRec.Code)
			require.JSONEq(t, gcsExpected404Body, truncRec.Body.String())
			require.NotContains(t, truncRec.Body.String(), "canary")
		})
	}
}

func TestGCSLink_URIBoundary_FragmentContinuation(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "fragcont-project")
	sa := gcsTestSA(t, f.store, project, "fragcont-sa", "sa-fragcont@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "fragcont-agent", gcsAssignedIdentity(sa))
	conv := gcsTestTopic(t, f.store, project, "fragcont-topic")
	viewer := gcsTestUser(t, f.store, "fragcont-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)

	for _, c := range []struct {
		name, body string
	}{
		{"hash", "gs://bkt/a#frag"},
		{"query", "gs://bkt/a?x=1"},
		{"amp", "gs://bkt/a&b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			msg := gcsTestMessage(t, f.store, gcsMessageSpec{
				seed: "fragcont-" + c.name, projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
				body: c.body, agentID: agent.ID, conversationID: conv.ID,
			})
			f.source.putObject("bkt", "a", &storage.ObjectAttrs{Size: 6, Generation: 1}, []byte("canary"))

			rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "a"))
			require.Equal(t, http.StatusNotFound, rec.Code)
			require.JSONEq(t, gcsExpected404Body, rec.Body.String())
			require.NotContains(t, rec.Body.String(), "canary")
		})
	}
}

// ---------------------------------------------------------------------------
// Extra or duplicate query params.
// ---------------------------------------------------------------------------

func TestGCSLink_ExtraOrDuplicateParams(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "params", "gs://bkt/o.txt")

	cases := map[string]string{
		"extra_agent_param": gcsRequestPath(msg.ID, "bkt", "o.txt") + "&agent=someone",
		"extra_sa_param":    gcsRequestPath(msg.ID, "bkt", "o.txt") + "&sa=sa-a@test.iam.gserviceaccount.com",
		"extra_email_param": gcsRequestPath(msg.ID, "bkt", "o.txt") + "&email=sa-a@test.iam.gserviceaccount.com",
		"duplicate_object":  gcsRequestPath(msg.ID, "bkt", "o.txt") + "&object=other.txt",
		"duplicate_message": gcsRequestPath(msg.ID, "bkt", "o.txt") + "&message=" + hubtestutil.TID("other-msg"),
		"missing_object":    "/api/v1/gcs/object?" + url.Values{"message": {msg.ID}, "bucket": {"bkt"}}.Encode(),
		"wrong_key_name":    "/api/v1/gcs/object?" + url.Values{"message": {msg.ID}, "bucket": {"bkt"}, "evil": {"o.txt"}}.Encode(),
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			before := len(f.audit.all())
			rec := f.doAsUser(t, viewer, http.MethodGet, path)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var body apierr.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Equal(t, apierr.ErrCodeInvalidRequest, body.Error.Code)

			events := f.audit.all()
			require.Len(t, events, before+1)
			require.Equal(t, GCSLinkReasonBadRequest, events[before].Reason)
		})
	}
	attrsCalls, openCalls := f.source.counts()
	require.Zero(t, attrsCalls)
	require.Zero(t, openCalls)
	require.Zero(t, f.gen.mintCount())
}

// ---------------------------------------------------------------------------
// SA reassignment and unassignment at request time.
// ---------------------------------------------------------------------------

func TestGCSLink_SAReassignment(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "reassign-project")
	saA := gcsTestSA(t, f.store, project, "reassign-sa-a", "sa-a-reassign@test.iam.gserviceaccount.com")
	saB := gcsTestSA(t, f.store, project, "reassign-sa-b", "sa-b-reassign@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "reassign-agent", gcsAssignedIdentity(saA))
	conv := gcsTestTopic(t, f.store, project, "reassign-topic")
	viewer := gcsTestUser(t, f.store, "reassign-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "reassign-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: conv.ID,
	})
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))

	agent.AppliedConfig.GCPIdentity = gcsAssignedIdentity(saB)
	require.NoError(t, f.store.UpdateAgent(context.Background(), agent))
	gcsRecordAssignment(t, f.store, agent, saB.ID)

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	call, ok := f.gen.lastCall()
	require.True(t, ok)
	require.Equal(t, saB.Email, call.email)

	agent.AppliedConfig.GCPIdentity = &store.GCPIdentityConfig{MetadataMode: store.GCPMetadataModeBlock}
	require.NoError(t, f.store.UpdateAgent(context.Background(), agent))

	denyRec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, denyRec.Code)
	require.JSONEq(t, gcsExpected404Body, denyRec.Body.String())
}

func TestGCSLink_Deny_CachedEmailStaleAgainstSARecord(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "staleemail-project")
	sa := gcsTestSA(t, f.store, project, "staleemail-sa", "sa-current@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "staleemail-agent", &store.GCPIdentityConfig{
		MetadataMode: store.GCPMetadataModeAssign, ServiceAccountID: sa.ID, ServiceAccountEmail: "sa-stale-cached@test.iam.gserviceaccount.com",
	})
	conv := gcsTestTopic(t, f.store, project, "staleemail-topic")
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "staleemail-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: conv.ID,
	})
	viewer := gcsTestUser(t, f.store, "staleemail-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonNoSA, events[0].Reason)
}

// ---------------------------------------------------------------------------
// GCS 404 and 403 map to the same 404* body; audit reason differs.
// ---------------------------------------------------------------------------

func TestGCSLink_GCS404And403_SameBodyDifferentAuditReason(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "gcs404403", "gs://bkt/o.txt")

	f.source.attrsErr = storage.ErrObjectNotExist
	notFoundRec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, notFoundRec.Code)

	f.source.attrsErr = &googleapi.Error{Code: http.StatusForbidden}
	forbiddenRec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, forbiddenRec.Code)

	require.Equal(t, notFoundRec.Body.String(), forbiddenRec.Body.String())
	require.JSONEq(t, gcsExpected404Body, notFoundRec.Body.String())

	events := f.audit.all()
	require.Len(t, events, 2)
	require.Equal(t, GCSLinkReasonGCSNotFound, events[0].Reason)
	require.Equal(t, GCSLinkReasonGCSDenied, events[1].Reason)
}

func TestGCSLink_AttrsUpstreamError_502(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "gcs_5xx", err: &googleapi.Error{Code: http.StatusInternalServerError}},
		{name: "plain_network_error", err: errors.New("boom")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGCSFixture(t)
			viewer, msg := gcsHappyPathFixture(t, f, "attrsupstream-"+tc.name, "gs://bkt/o.txt")
			f.source.attrsErr = tc.err

			rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
			require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())

			_, openCalls := f.source.counts()
			require.Zero(t, openCalls)

			events := f.audit.all()
			require.Len(t, events, 1)
			require.Equal(t, GCSLinkReasonUpstreamError, events[0].Reason)
		})
	}
}

// ---------------------------------------------------------------------------
// Oversized objects: 413 before the reader opens.
// ---------------------------------------------------------------------------

func TestGCSLink_OversizedObject(t *testing.T) {
	require.EqualValues(t, 10485760, GcsLinkMaxBytes, "the size cap must be exactly 10 MiB")

	t.Run("exactly_at_the_cap_is_served", func(t *testing.T) {
		f := newGCSFixture(t)
		viewer, msg := gcsHappyPathFixture(t, f, "atcap", "gs://bkt/atcap.bin")
		body := bytes.Repeat([]byte("x"), 1024)
		f.source.putObject("bkt", "atcap.bin", &storage.ObjectAttrs{Size: 10485760, Generation: 1}, body)

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "atcap.bin"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "10485760", rec.Header().Get("Content-Length"))

		_, openCalls := f.source.counts()
		require.Equal(t, 1, openCalls, "an object exactly at the cap must be read, not refused")
	})

	t.Run("one_byte_over_the_cap_is_refused", func(t *testing.T) {
		f := newGCSFixture(t)
		viewer, msg := gcsHappyPathFixture(t, f, "overcap", "gs://bkt/overcap.bin")
		f.source.putObject("bkt", "overcap.bin", &storage.ObjectAttrs{Size: 10485761, Generation: 1}, nil)

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "overcap.bin"))
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
		var body apierr.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, GcsErrCodeTooLarge, body.Error.Code)
		require.Equal(t, float64(10485761), body.Error.Details["size"])
		require.Equal(t, float64(10485760), body.Error.Details["limit"])

		_, openCalls := f.source.counts()
		require.Zero(t, openCalls, "the reader must never open for an oversized object")

		events := f.audit.all()
		require.Len(t, events, 1)
		require.Equal(t, GCSLinkReasonTooLarge, events[0].Reason)
	})
}

func TestGCSLink_StreamNeverExceedsAttrsSize(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "overstream", "gs://bkt/o.txt")
	const claimedSize = 5
	actualBody := []byte("hello, this is far more than five bytes")
	require.Greater(t, len(actualBody), claimedSize)
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: claimedSize, Generation: 1}, actualBody)

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, actualBody[:claimedSize], rec.Body.Bytes(), "the response body must be truncated to attrs.Size, never the reader's actual length")
	require.Equal(t, strconv.Itoa(claimedSize), rec.Header().Get("Content-Length"))

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, "allow", events[0].Decision)
	require.EqualValues(t, claimedSize, events[0].Bytes, "the audited byte count must match the capped stream, not the reader's actual length")
}

// ---------------------------------------------------------------------------
// Generation pinning: a concurrent overwrite is a 502, never different bytes.
// ---------------------------------------------------------------------------

func TestGCSLink_GenerationPinned_ConcurrentOverwrite(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "genpin", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 3, Generation: 1}, []byte("old"))
	overwrittenGeneration := int64(2)
	f.source.mu.Lock()
	f.source.openRequiredGeneration = &overwrittenGeneration
	f.source.mu.Unlock()

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), "old")
	require.NotContains(t, rec.Body.String(), "new")

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, GCSLinkReasonUpstreamError, events[0].Reason)
}

// ---------------------------------------------------------------------------
// Content typing never trusts stored metadata.
// ---------------------------------------------------------------------------

func TestGCSLink_ContentType_NeverFromMetadata(t *testing.T) {
	f := newGCSFixture(t)

	t.Run("html_metadata_html_body_served_as_text", func(t *testing.T) {
		viewer, msg := gcsHappyPathFixture(t, f, "xsstype", "gs://bkt/evil.html")
		f.source.putObject("bkt", "evil.html", &storage.ObjectAttrs{
			Size: int64(len("<script>alert(1)</script>")), Generation: 1, ContentType: "text/html",
		}, []byte("<script>alert(1)</script>"))

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "evil.html"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotEqual(t, "text/html", rec.Header().Get("Content-Type"))
		require.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
		require.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
		require.Contains(t, rec.Header().Get("Content-Disposition"), "attachment")
	})

	t.Run("content_encoding_forces_octet_stream", func(t *testing.T) {
		viewer, msg := gcsHappyPathFixture(t, f, "gziptype", "gs://bkt/data.gz")
		f.source.putObject("bkt", "data.gz", &storage.ObjectAttrs{
			Size: 4, Generation: 1, ContentEncoding: "gzip",
		}, []byte("data"))

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "data.gz"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
		require.Equal(t, "data", rec.Body.String(), "stored bytes must be served as-is, never inflated")
	})

	t.Run("binary_prefix_is_octet_stream", func(t *testing.T) {
		viewer, msg := gcsHappyPathFixture(t, f, "binarytype", "gs://bkt/raw.bin")
		binary := []byte{0x00, 0xFF, 0x00, 0xFF}
		f.source.putObject("bkt", "raw.bin", &storage.ObjectAttrs{Size: int64(len(binary)), Generation: 1}, binary)

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "raw.bin"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	})

	t.Run("multibyte_rune_split_exactly_at_the_sniff_window_boundary_is_still_text", func(t *testing.T) {
		viewer, msg := gcsHappyPathFixture(t, f, "runesplit", "gs://bkt/unicode.txt")
		body := []byte(strings.Repeat("a", 511) + "é tail")
		f.source.putObject("bkt", "unicode.txt", &storage.ObjectAttrs{Size: int64(len(body)), Generation: 1}, body)

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "unicode.txt"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
		require.Equal(t, body, rec.Body.Bytes(), "stored bytes must be served as-is regardless of the sniff decision")
	})
}

func gcsPNGBytes() []byte {
	return append([]byte("\x89PNG\x0D\x0A\x1A\x0A"), bytes.Repeat([]byte{0}, 16)...)
}

func gcsJPEGBytes() []byte {
	return append([]byte("\xFF\xD8\xFF\xE0"), bytes.Repeat([]byte{0}, 16)...)
}

func gcsGIFBytes() []byte {
	return append([]byte("GIF89a"), bytes.Repeat([]byte{0}, 16)...)
}

func gcsWebPBytes() []byte {
	return append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), bytes.Repeat([]byte{0}, 16)...)
}

func TestGCSLink_ContentType_ImageSniffing(t *testing.T) {
	f := newGCSFixture(t)

	imageCases := []struct {
		name  string
		body  func() []byte
		ctype string
	}{
		{"png", gcsPNGBytes, "image/png"},
		{"jpeg", gcsJPEGBytes, "image/jpeg"},
		{"gif", gcsGIFBytes, "image/gif"},
		{"webp", gcsWebPBytes, "image/webp"},
	}
	for _, tc := range imageCases {
		t.Run(tc.name+"_sniffed_as_image", func(t *testing.T) {
			seed := "img-" + tc.name
			object := "pic." + tc.name
			viewer, msg := gcsHappyPathFixture(t, f, seed, "gs://bkt/"+object)
			body := tc.body()
			f.source.putObject("bkt", object, &storage.ObjectAttrs{Size: int64(len(body)), Generation: 1}, body)

			rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", object))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, tc.ctype, rec.Header().Get("Content-Type"))
			require.Equal(t, body, rec.Body.Bytes())
		})
	}

	nonAllowListedImageCases := []struct {
		name          string
		signature     string
		detectedImage string
	}{
		{"bmp", "BM", "image/bmp"},
		{"ico", "\x00\x00\x01\x00", "image/x-icon"},
		{"cur", "\x00\x00\x02\x00", "image/x-icon"},
	}
	for _, tc := range nonAllowListedImageCases {
		t.Run(tc.name+"_signature_is_not_an_image", func(t *testing.T) {
			body := append([]byte(tc.signature), bytes.Repeat([]byte{0xFF}, 16)...)
			require.Equal(t, tc.detectedImage, http.DetectContentType(body),
				"the vector must be one the standard sniffer classifies as an image")

			object := "pic." + tc.name
			viewer, msg := gcsHappyPathFixture(t, f, "img-"+tc.name, "gs://bkt/"+object)
			f.source.putObject("bkt", object, &storage.ObjectAttrs{Size: int64(len(body)), Generation: 1}, body)

			rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", object))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			ct := rec.Header().Get("Content-Type")
			require.False(t, strings.HasPrefix(ct, "image/"), "content type %q must not be an image type", ct)
			require.Equal(t, "application/octet-stream", ct)
		})
	}

	t.Run("png_extension_with_html_bytes_is_not_an_image", func(t *testing.T) {
		viewer, msg := gcsHappyPathFixture(t, f, "img-fake-png", "gs://bkt/fake.png")
		body := []byte("<html><body>not a png</body></html>")
		f.source.putObject("bkt", "fake.png", &storage.ObjectAttrs{Size: int64(len(body)), Generation: 1}, body)

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "fake.png"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		ct := rec.Header().Get("Content-Type")
		require.NotContains(t, ct, "image/", "a .png object whose bytes are HTML must not be served as an image")
		require.NotEqual(t, "text/html", ct)
		require.Equal(t, "text/plain; charset=utf-8", ct)
	})

	t.Run("svg_bytes_are_never_an_image_or_svg_xml", func(t *testing.T) {
		viewer, msg := gcsHappyPathFixture(t, f, "img-svg", "gs://bkt/pic.svg")
		body := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle r="1"/></svg>`)
		f.source.putObject("bkt", "pic.svg", &storage.ObjectAttrs{Size: int64(len(body)), Generation: 1}, body)

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "pic.svg"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		ct := rec.Header().Get("Content-Type")
		require.NotContains(t, ct, "image/", "an svg object must never be served as an image type")
		require.NotEqual(t, "image/svg+xml", ct)
		require.Equal(t, "text/plain; charset=utf-8", ct)
	})

	t.Run("xml_declared_svg_bytes_are_never_an_image_or_svg_xml", func(t *testing.T) {
		viewer, msg := gcsHappyPathFixture(t, f, "img-svg-xmldecl", "gs://bkt/pic2.svg")
		body := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"></svg>`)
		f.source.putObject("bkt", "pic2.svg", &storage.ObjectAttrs{Size: int64(len(body)), Generation: 1}, body)

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "pic2.svg"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		ct := rec.Header().Get("Content-Type")
		require.NotContains(t, ct, "image/")
		require.NotEqual(t, "image/svg+xml", ct)
	})

	t.Run("content_encoding_overrides_an_otherwise_valid_image_signature", func(t *testing.T) {
		body := gcsPNGBytes()
		viewer, msg := gcsHappyPathFixture(t, f, "img-gzip-png", "gs://bkt/weird.png.gz")
		f.source.putObject("bkt", "weird.png.gz", &storage.ObjectAttrs{
			Size: int64(len(body)), Generation: 1, ContentEncoding: "gzip",
		}, body)

		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "weird.png.gz"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "application/octet-stream", rec.Header().Get("Content-Type"))
	})
}

// ---------------------------------------------------------------------------
// Exactly one audit event per request, with the listed fields.
// ---------------------------------------------------------------------------

func TestGCSLink_AuditEvent_Allow(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "audit-allow", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 7}, []byte("hi"))

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	events := f.audit.all()
	require.Len(t, events, 1)
	e := events[0]
	require.Equal(t, "allow", e.Decision)
	require.Equal(t, GCSLinkReasonOK, e.Reason)
	require.Equal(t, http.StatusOK, e.Status)
	require.Equal(t, viewer.ID, e.ViewerUserID)
	require.Equal(t, msg.ID, e.MessageID)
	require.Equal(t, msg.ConversationID, e.ConversationID)
	require.Equal(t, hubtestutil.TID("audit-allow-agent"), e.SenderAgentID)
	require.Equal(t, "sa-a-audit-allow@test.iam.gserviceaccount.com", e.SAEmail)
	require.Equal(t, "bkt", e.Bucket)
	require.Equal(t, "o.txt", e.Object)
	require.Equal(t, int64(2), e.Bytes)
	require.Equal(t, int64(7), e.Generation)
	require.GreaterOrEqual(t, e.DurationMS, int64(0))
}

func TestGCSLink_AuditEvent_Deny(t *testing.T) {
	f := newGCSFixture(t)
	viewer, _ := gcsHappyPathFixture(t, f, "audit-deny", "gs://bkt/o.txt")

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(hubtestutil.TID("audit-deny-nope"), "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, "deny", events[0].Decision)
	require.Equal(t, GCSLinkReasonMessageNotFound, events[0].Reason)
	require.Equal(t, http.StatusNotFound, events[0].Status)
	require.Equal(t, viewer.ID, events[0].ViewerUserID)
}

func TestGCSLink_AuditEvent_StreamFailurePartway(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "streamfail", "gs://bkt/o.txt")
	body := bytes.Repeat([]byte("x"), 600)
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 700, Generation: 1}, body)
	f.source.mu.Lock()
	f.source.openStreamFailErr = errors.New("simulated mid-stream network failure")
	f.source.mu.Unlock()

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusOK, rec.Code)

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, "allow", events[0].Decision)
	require.Equal(t, GCSLinkReasonUpstreamError, events[0].Reason)
	require.Equal(t, http.StatusOK, events[0].Status)
	require.Less(t, events[0].Bytes, int64(700), "a partial stream must not be audited as the full object size")
}

// ---------------------------------------------------------------------------
// Rate limit (61st/min -> 429) and concurrency (17th -> 429).
// ---------------------------------------------------------------------------

func TestGCSLink_RateLimit_61stRequestPerMinute(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "ratelimit", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))

	f.deps.gcsLink.RateLimiter = NewGCPTokenRateLimiter(1e-9, GcsLinkRateLimitPerMinute)

	for i := 0; i < GcsLinkRateLimitPerMinute; i++ {
		rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
		require.Equal(t, http.StatusOK, rec.Code, "request %d should be allowed: %s", i+1, rec.Body.String())
	}
	before := len(f.audit.all())
	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusTooManyRequests, rec.Code, "the 61st request in the same minute must be rate limited")

	events := f.audit.all()
	require.Len(t, events, before+1)
	require.Equal(t, GCSLinkReasonRateLimited, events[before].Reason)
}

func TestGCSLink_ConcurrencyLimit_17thConcurrentRequest(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "concurrency", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))

	block := make(chan struct{})
	f.source.mu.Lock()
	f.source.attrsBlock = block
	f.source.mu.Unlock()

	const n = GcsLinkGlobalConcurrency
	results := make(chan int, n)
	for i := 0; i < n; i++ {
		go func() {
			rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
			results <- rec.Code
		}()
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		attrsCalls, _ := f.source.counts()
		if attrsCalls >= n {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d concurrent Attrs calls, saw %d", n, attrsCalls)
		}
		time.Sleep(5 * time.Millisecond)
	}

	overflowRec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusTooManyRequests, overflowRec.Code, "the 17th concurrent request must be rejected")

	close(block)
	for i := 0; i < n; i++ {
		code := <-results
		require.Equal(t, http.StatusOK, code, "a blocked request should complete once the slot frees up")
	}
}

// ---------------------------------------------------------------------------
// Enumeration: byte-identical 404 body AND headers across every deny path.
// ---------------------------------------------------------------------------

func TestGCSLink_Enumeration_ByteIdenticalAcrossDenyPaths(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "enum", "gs://bkt/o.txt")
	f.source.putObject("bkt", "o.txt", &storage.ObjectAttrs{Size: 2, Generation: 1}, []byte("hi"))

	unknownMsg := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(hubtestutil.TID("enum-unknown"), "bkt", "o.txt"))

	f.source.attrsErr = storage.ErrObjectNotExist
	gcsNotFound := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	f.source.attrsErr = &googleapi.Error{Code: http.StatusForbidden}
	gcsDenied := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	f.source.attrsErr = nil

	outsider := gcsTestUser(t, f.store, "enum-outsider")
	unreadable := f.doAsUser(t, outsider, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))

	recorders := []*httptest.ResponseRecorder{unknownMsg, gcsNotFound, gcsDenied, unreadable}
	for i, r := range recorders {
		require.Equal(t, http.StatusNotFound, r.Code, "recorder %d", i)
		require.JSONEq(t, gcsExpected404Body, r.Body.String(), "recorder %d body", i)
	}
	base := recorders[0]
	for i, r := range recorders[1:] {
		require.Equal(t, base.Body.String(), r.Body.String(), "recorder %d body differs from base", i+1)
		require.Equal(t, base.Header().Get("Content-Type"), r.Header().Get("Content-Type"), "recorder %d Content-Type differs", i+1)
		require.Empty(t, r.Header().Get("Content-Disposition"), "a deny response must never carry a disposition header")
		require.Empty(t, r.Header().Get("X-Scion-Gcs-Generation"), "a deny response must never carry a generation header")
	}
}

// ---------------------------------------------------------------------------
// Method not allowed.
// ---------------------------------------------------------------------------

func TestGCSLink_MethodNotAllowed(t *testing.T) {
	f := newGCSFixture(t)
	viewer, msg := gcsHappyPathFixture(t, f, "method", "gs://bkt/o.txt")
	rec := f.doAsUser(t, viewer, http.MethodPost, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	require.Equal(t, "GET", rec.Header().Get("Allow"))

	events := f.audit.all()
	require.Len(t, events, 1)
	require.Equal(t, "deny", events[0].Decision)
	require.Equal(t, GCSLinkReasonBadRequest, events[0].Reason)
	require.Equal(t, http.StatusMethodNotAllowed, events[0].Status)
}

// ---------------------------------------------------------------------------
// Unit-level coverage for the standalone helpers.
// ---------------------------------------------------------------------------

func TestGCSLink_ValidateGCSObjectParams(t *testing.T) {
	validUUID := hubtestutil.TID("valid-message")
	cases := []struct {
		name                      string
		messageID, bucket, object string
		want                      bool
	}{
		{"valid", validUUID, "bkt", "o.txt", true},
		{"invalid-message-id", "not-a-uuid", "bkt", "o.txt", false},
		{"bucket-too-short", validUUID, "ab", "o.txt", false},
		{"bucket-uppercase", validUUID, "BKT", "o.txt", false},
		{"bucket-double-dot", validUUID, "bk..t", "o.txt", false},
		{"bucket-leading-dash", validUUID, "-bkt", "o.txt", false},
		{"object-trailing-dot", validUUID, "bkt", "o.txt.", false},
		{"object-too-long", validUUID, "bkt", strings.Repeat("a", 1025), false},
		{"object-space", validUUID, "bkt", "o file.txt", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := ValidateGCSObjectParams(c.messageID, c.bucket, c.object)
			require.Equal(t, c.want, got)
		})
	}
}

func TestGCSLink_ParseGCSObjectQuery(t *testing.T) {
	mk := func(raw string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, "/api/v1/gcs/object?"+raw, nil)
		require.NoError(t, err)
		return req
	}
	mid := hubtestutil.TID("parse-query-msg")

	_, _, _, ok := ParseGCSObjectQuery(mk("message=" + mid + "&bucket=b&object=o"))
	require.True(t, ok)

	_, _, _, ok = ParseGCSObjectQuery(mk("message=" + mid + "&bucket=b&object=o&agent=x"))
	require.False(t, ok, "an extra key must be rejected")

	_, _, _, ok = ParseGCSObjectQuery(mk("message=" + mid + "&bucket=b"))
	require.False(t, ok, "a missing key must be rejected")

	_, _, _, ok = ParseGCSObjectQuery(mk("message=" + mid + "&bucket=b&object=o&object=p"))
	require.False(t, ok, "a duplicated key must be rejected")
}

func TestGCSLink_ClassifyGCSError(t *testing.T) {
	require.Equal(t, GCSLinkReasonGCSNotFound, ClassifyGCSError(storage.ErrObjectNotExist))
	require.Equal(t, GCSLinkReasonGCSNotFound, ClassifyGCSError(&googleapi.Error{Code: http.StatusNotFound}))
	require.Equal(t, GCSLinkReasonGCSDenied, ClassifyGCSError(&googleapi.Error{Code: http.StatusForbidden}))
	require.Equal(t, GCSLinkReasonGCSDenied, ClassifyGCSError(&googleapi.Error{Code: http.StatusUnauthorized}))
	require.Equal(t, GCSLinkReasonUpstreamError, ClassifyGCSError(&googleapi.Error{Code: http.StatusPreconditionFailed}))
	require.Equal(t, GCSLinkReasonUpstreamError, ClassifyGCSError(errors.New("boom")))
}

func TestGCSLink_ContentDisposition_RFC5987Encoding(t *testing.T) {
	require.Equal(t, `attachment; filename*=UTF-8''o.txt`, GcsContentDisposition("o.txt"))
	require.Equal(t, `attachment; filename*=UTF-8''a%20b.txt`, GcsContentDisposition("a b.txt"))
	require.Equal(t, `attachment; filename*=UTF-8''a%22b.txt`, GcsContentDisposition(`a"b.txt`))
	require.Equal(t, `attachment; filename*=UTF-8''a%2Cb%40c.txt`, GcsContentDisposition("a,b@c.txt"))
}

func TestGCSLink_ObjectBasename(t *testing.T) {
	require.Equal(t, "o.txt", GcsObjectBasename("o.txt"))
	require.Equal(t, "o.txt", GcsObjectBasename("dir/sub/o.txt"))
	require.Equal(t, "", GcsObjectBasename("dir/"))
}

func TestGCSLink_Deny_ConversationLookupFails(t *testing.T) {
	f := newGCSFixture(t)
	project := gcsTestProject(t, f, "noconv-project")
	sa := gcsTestSA(t, f.store, project, "noconv-sa", "sa-noconv@test.iam.gserviceaccount.com")
	agent := gcsTestAgent(t, f.store, project, "noconv-agent", gcsAssignedIdentity(sa))
	viewer := gcsTestUser(t, f.store, "noconv-viewer")
	hubtestutil.AddProjectMemberWithRole(t, f.store, project, viewer.ID, store.GroupMemberRoleMember)
	msg := gcsTestMessage(t, f.store, gcsMessageSpec{
		seed: "noconv-msg", projectID: project.ID, sender: "agent:" + agent.Slug, senderID: agent.ID,
		body: "gs://bkt/o.txt", agentID: agent.ID, conversationID: hubtestutil.TID("noconv-nonexistent-conversation"),
	})

	rec := f.doAsUser(t, viewer, http.MethodGet, gcsRequestPath(msg.ID, "bkt", "o.txt"))
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.JSONEq(t, gcsExpected404Body, rec.Body.String())
	require.Zero(t, f.gen.mintCount())
}

// ---------------------------------------------------------------------------
// NewGCSLinkBaseTransport must not panic if http.DefaultTransport has been
// replaced or wrapped by something other than *http.Transport.
// ---------------------------------------------------------------------------

type fakeNonTransportRoundTripper struct{}

func (fakeNonTransportRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("fakeNonTransportRoundTripper: not implemented")
}

func TestGCSLink_NewBaseTransport_SurvivesReplacedDefaultTransport(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = fakeNonTransportRoundTripper{}
	t.Cleanup(func() { http.DefaultTransport = original })

	transport := NewGCSLinkBaseTransport()
	require.NotNil(t, transport)
	require.NotEqual(t, http.RoundTripper(fakeNonTransportRoundTripper{}), http.RoundTripper(transport))

	require.NotNil(t, transport.Proxy)
	require.True(t, transport.ForceAttemptHTTP2)
	require.Equal(t, 100, transport.MaxIdleConns)
	require.Equal(t, 90*time.Second, transport.IdleConnTimeout)
	require.Equal(t, 10*time.Second, transport.TLSHandshakeTimeout)
	require.Equal(t, time.Second, transport.ExpectContinueTimeout)
}

func TestGCSLink_NewBaseTransport_ClonesRealDefaultTransport(t *testing.T) {
	require.IsType(t, &http.Transport{}, http.DefaultTransport)
	transport := NewGCSLinkBaseTransport()
	require.NotNil(t, transport)
	require.NotSame(t, http.DefaultTransport.(*http.Transport), transport, "must be a Clone(), never the shared DefaultTransport itself")
}

func TestGCSLink_RequestDeadlineProductionValue(t *testing.T) {
	require.Equal(t, 60*time.Second, GcsLinkRequestDeadline, "the request deadline must be exactly 60s")
	f := newGCSFixture(t)
	require.Equal(t, 60*time.Second, GcsLinkEffectiveRequestDeadline(f.deps.GCSLink()))
}
