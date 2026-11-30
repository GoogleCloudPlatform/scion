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

package githubfetch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func pktLine(payload string) string {
	return fmt.Sprintf("%04x%s", len(payload)+4, payload)
}

func buildSmartHTTPAdv(lines ...string) string {
	var b strings.Builder
	b.WriteString(pktLine("# service=git-upload-pack\n"))
	b.WriteString("0000")
	for _, l := range lines {
		b.WriteString(pktLine(l))
	}
	b.WriteString("0000")
	return b.String()
}

func TestEndpoint_InfoRefsURL(t *testing.T) {
	src := Source{Owner: "acme-org", Repo: "my-repo"}

	t.Run("default endpoint uses github.com and is in AllowedHosts", func(t *testing.T) {
		ep := DefaultEndpoint()
		got := ep.InfoRefsURL(src)
		want := "https://github.com/acme-org/my-repo.git/info/refs?service=git-upload-pack"
		if got != want {
			t.Fatalf("InfoRefsURL = %q, want %q", got, want)
		}
		u, err := url.Parse(got)
		if err != nil {
			t.Fatalf("url.Parse: %v", err)
		}
		allowed := false
		for _, h := range ep.AllowedHosts() {
			if strings.EqualFold(h, u.Hostname()) {
				allowed = true
				break
			}
		}
		if !allowed {
			t.Fatalf("InfoRefsURL host %q not in AllowedHosts %v", u.Hostname(), ep.AllowedHosts())
		}
	})

	t.Run("custom WebHost with scheme is preserved", func(t *testing.T) {
		ep := Endpoint{
			APIBase: "http://127.0.0.1:9999",
			WebHost: "http://127.0.0.1:9999/",
		}
		got := ep.InfoRefsURL(src)
		want := "http://127.0.0.1:9999/acme-org/my-repo.git/info/refs?service=git-upload-pack"
		if got != want {
			t.Fatalf("InfoRefsURL = %q, want %q", got, want)
		}
	})

	t.Run("custom APIBase with default WebHost disables smart-HTTP to avoid leaking repo names to github.com", func(t *testing.T) {
		ep := Endpoint{
			APIBase: "https://ghe.example.com/api/v3",
		}
		if got := ep.InfoRefsURL(src); got != "" {
			t.Fatalf("InfoRefsURL = %q, want empty string", got)
		}
		epExplicitDefault := Endpoint{
			APIBase: "http://127.0.0.1:12345",
			WebHost: "github.com",
		}
		if got := epExplicitDefault.InfoRefsURL(src); got != "" {
			t.Fatalf("InfoRefsURL = %q, want empty string", got)
		}
	})
}

func TestParseSmartHTTPInfoRefs_ValidAndHostile(t *testing.T) {
	const (
		shaMain      = "1111111111111111111111111111111111111111"
		shaFeatX     = "2222222222222222222222222222222222222222"
		shaFeatXY    = "3333333333333333333333333333333333333333"
		shaTagObj    = "4444444444444444444444444444444444444444"
		shaTagCommit = "5555555555555555555555555555555555555555"
		shaLightTag  = "6666666666666666666666666666666666666666"
		shaPull      = "7777777777777777777777777777777777777777"
		zeroSHA      = "0000000000000000000000000000000000000000"
	)

	t.Run("valid advertisement with symref, branches, peeled tags, and ignored namespaces", func(t *testing.T) {
		body := buildSmartHTTPAdv(
			shaMain+" HEAD\x00multi_ack thin-pack symref=HEAD:refs/heads/main agent=git/github-2026\n",
			shaMain+" refs/heads/main\n",
			shaFeatX+" refs/heads/feat/x\n",
			shaFeatXY+" refs/heads/feat/x/y\n",
			shaPull+" refs/pull/42/head\n",
			shaLightTag+" refs/tags/v1.0.0\n",
			shaTagObj+" refs/tags/releases/v2\n",
			shaTagCommit+" refs/tags/releases/v2^{}\n",
			shaTagCommit+" refs/tags/orphan^{}\n",
		)
		adv, err := parseSmartHTTPInfoRefs(strings.NewReader(body), SmartHTTPInfoRefsMaxBytes)
		if err != nil {
			t.Fatalf("parseSmartHTTPInfoRefs: %v", err)
		}
		if adv.headSHA != shaMain || adv.headSymref != "main" {
			t.Fatalf("head = (%q, symref=%q), want (%q, %q)", adv.headSHA, adv.headSymref, shaMain, "main")
		}
		if adv.heads["main"] != shaMain || adv.heads["feat/x"] != shaFeatX || adv.heads["feat/x/y"] != shaFeatXY {
			t.Fatalf("heads = %+v", adv.heads)
		}
		if adv.tags["v1.0.0"] != shaLightTag || adv.tags["releases/v2"] != shaTagObj {
			t.Fatalf("tags = %+v", adv.tags)
		}
		if adv.peeledTags["releases/v2"] != shaTagCommit {
			t.Fatalf("peeledTags = %+v", adv.peeledTags)
		}
		if _, ok := adv.tags["orphan"]; ok {
			t.Fatalf("orphan peeled tag must not create a tag entry")
		}
		if _, ok := adv.peeledTags["orphan"]; ok {
			t.Fatalf("orphan peeled tag must not be stored")
		}
	})

	t.Run("empty repo flush-only after service header", func(t *testing.T) {
		body := buildSmartHTTPAdv()
		adv, err := parseSmartHTTPInfoRefs(strings.NewReader(body), SmartHTTPInfoRefsMaxBytes)
		if err != nil {
			t.Fatalf("parseSmartHTTPInfoRefs: %v", err)
		}
		if len(adv.heads) != 0 || len(adv.tags) != 0 || adv.headSHA != "" {
			t.Fatalf("expected empty advertisement, got %+v", adv)
		}
	})

	t.Run("empty repo capabilities^{} sentinel", func(t *testing.T) {
		body := buildSmartHTTPAdv(zeroSHA + " capabilities^{}\x00symref=HEAD:refs/heads/main\n")
		adv, err := parseSmartHTTPInfoRefs(strings.NewReader(body), SmartHTTPInfoRefsMaxBytes)
		if err != nil {
			t.Fatalf("parseSmartHTTPInfoRefs: %v", err)
		}
		if len(adv.heads) != 0 || len(adv.tags) != 0 {
			t.Fatalf("expected no refs for capabilities sentinel, got %+v", adv)
		}
	})

	const secretMarker = "SECRET_BODY_MARKER_999"
	hostileCases := []struct {
		name    string
		body    string
		maxSize int64
		wantErr error
	}{
		{
			name: "empty body",
			body: "",
		},
		{
			name: "truncated 4-byte length",
			body: "00",
		},
		{
			name: "non-hex length",
			body: "zzzz" + secretMarker,
		},
		{
			name: "uppercase hex length rejected",
			body: "001E# service=git-upload-pack\n00000000",
		},
		{
			name: "delim-pkt 0001 rejected",
			body: pktLine("# service=git-upload-pack\n") + "000000010000",
		},
		{
			name: "response-end 0002 rejected",
			body: pktLine("# service=git-upload-pack\n") + "000000020000",
		},
		{
			name: "invalid length 0003 rejected",
			body: "0003",
		},
		{
			name: "empty data pkt-line 0004 rejected",
			body: pktLine("# service=git-upload-pack\n") + "000000040000",
		},
		{
			name: "oversized pkt-line fff1 (> 65520)",
			body: pktLine("# service=git-upload-pack\n") + "0000fff1" + shaMain + " refs/heads/main\x00" + strings.Repeat("a", 0xfff1-4-len(shaMain+" refs/heads/main\x00")-1) + "\n0000",
		},
		{
			name: "oversized pkt-line ffff",
			body: "ffff" + secretMarker,
		},
		{
			name: "truncated payload",
			body: pktLine("# service=git-upload-pack\n") + "00000040" + shaMain + " refs/heads/m",
		},
		{
			name: "wrong service header",
			body: pktLine("# service=git-receive-pack\n") + "00000000",
		},
		{
			name: "HTML login page",
			body: "<html><body>" + secretMarker + "</body></html>",
		},
		{
			name: "EOF before first flush",
			body: pktLine("# service=git-upload-pack\n"),
		},
		{
			name: "non-comment line before first flush",
			body: pktLine("# service=git-upload-pack\n") + pktLine(secretMarker+"\n") + "00000000",
		},
		{
			name: "truncated ref list missing terminating flush",
			body: pktLine("# service=git-upload-pack\n") + "0000" + pktLine(shaMain+" refs/heads/main\n"),
		},
		{
			name: "missing space between SHA and ref",
			body: buildSmartHTTPAdv(shaMain + secretMarker + "\n"),
		},
		{
			name: "invalid SHA length",
			body: buildSmartHTTPAdv("12345 refs/heads/main\n"),
		},
		{
			name: "uppercase SHA rejected",
			body: buildSmartHTTPAdv(strings.ToUpper("abcdef1234567890abcdef1234567890abcdef12") + " refs/heads/main\n"),
		},
		{
			name: "unexpected NUL on second ref line",
			body: buildSmartHTTPAdv(
				shaMain+" HEAD\x00symref=HEAD:refs/heads/main\n",
				shaMain+" refs/heads/main\x00"+secretMarker+"\n",
			),
		},
		{
			name: "control character in ref name",
			body: buildSmartHTTPAdv(shaMain + " refs/heads/bad\rname\n"),
		},
		{
			name: "space in ref name",
			body: buildSmartHTTPAdv(shaMain + " refs/heads/bad name\n"),
		},
		{
			name: "overlong ref name",
			body: buildSmartHTTPAdv(shaMain + " refs/heads/" + strings.Repeat("a", smartHTTPMaxRefNameBytes+1) + "\n"),
		},
		{
			name:    "oversize response body",
			body:    buildSmartHTTPAdv(shaMain+" refs/heads/main\n", shaFeatX+" refs/heads/other\n"),
			maxSize: 64,
			wantErr: errSmartHTTPOversize,
		},
	}

	for _, tc := range hostileCases {
		t.Run(tc.name, func(t *testing.T) {
			limit := tc.maxSize
			if limit == 0 {
				limit = SmartHTTPInfoRefsMaxBytes
			}
			_, err := parseSmartHTTPInfoRefs(strings.NewReader(tc.body), limit)
			if err == nil {
				t.Fatalf("expected error for hostile input %q, got nil", tc.name)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), secretMarker) {
				t.Fatalf("error message must never echo response body content: %q", err.Error())
			}
		})
	}

	t.Run("exact byte boundary passes at len(body) and fails at len(body)-1", func(t *testing.T) {
		body := buildSmartHTTPAdv(shaMain + " refs/heads/main\n")
		if _, err := parseSmartHTTPInfoRefs(strings.NewReader(body), int64(len(body))); err != nil {
			t.Fatalf("expected exact-limit body (%d bytes) to pass, got %v", len(body), err)
		}
		if _, err := parseSmartHTTPInfoRefs(strings.NewReader(body), int64(len(body)-1)); !errors.Is(err, errSmartHTTPOversize) {
			t.Fatalf("expected len(body)-1 (%d bytes) to fail with errSmartHTTPOversize, got %v", len(body)-1, err)
		}
	})

	t.Run("huge ref count exceeds smartHTTPMaxRefs bound", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(pktLine("# service=git-upload-pack\n"))
		b.WriteString("0000")
		for i := 0; i <= smartHTTPMaxRefs; i++ {
			b.WriteString(pktLine(fmt.Sprintf("%s refs/heads/b%d\n", shaMain, i)))
		}
		b.WriteString("0000")
		// Pass a large byte limit so we specifically exercise the ref-count cap.
		_, err := parseSmartHTTPInfoRefs(strings.NewReader(b.String()), 64<<20)
		if !errors.Is(err, errSmartHTTPTooManyRefs) {
			t.Fatalf("err = %v, want %v", err, errSmartHTTPTooManyRefs)
		}
	})

	t.Run("huge tag ref count exceeds smartHTTPMaxRefs bound", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(pktLine("# service=git-upload-pack\n"))
		b.WriteString("0000")
		for i := 0; i <= smartHTTPMaxRefs; i++ {
			b.WriteString(pktLine(fmt.Sprintf("%s refs/tags/t%d\n", shaLightTag, i)))
		}
		b.WriteString("0000")
		// Pass a large byte limit so we specifically exercise the tags-side ref-count cap.
		_, err := parseSmartHTTPInfoRefs(strings.NewReader(b.String()), 64<<20)
		if !errors.Is(err, errSmartHTTPTooManyRefs) {
			t.Fatalf("err = %v, want %v", err, errSmartHTTPTooManyRefs)
		}
	})

	t.Run("excessive pkt-lines in ref loop exceeds smartHTTPMaxPktLines bound", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(pktLine("# service=git-upload-pack\n"))
		b.WriteString("0000")
		// Use an ignored namespace (refs/pull/*) so len(heads)+len(tags) stays 0
		// and only the pkt-line cap in the ref loop can reject the stream.
		for i := 0; i < smartHTTPMaxPktLines; i++ {
			b.WriteString(pktLine(fmt.Sprintf("%s refs/pull/%d/head\n", shaPull, i)))
		}
		b.WriteString("0000")
		_, err := parseSmartHTTPInfoRefs(strings.NewReader(b.String()), 64<<20)
		if !errors.Is(err, errSmartHTTPTooManyRefs) {
			t.Fatalf("err = %v, want %v", err, errSmartHTTPTooManyRefs)
		}
	})
}

func FuzzParseSmartHTTPInfoRefs(f *testing.F) {
	const sha = "1111111111111111111111111111111111111111"
	f.Add([]byte(buildSmartHTTPAdv(
		sha+" HEAD\x00symref=HEAD:refs/heads/main\n",
		sha+" refs/heads/main\n",
		sha+" refs/tags/v1\n",
		sha+" refs/tags/v1^{}\n",
	)))
	f.Add([]byte(buildSmartHTTPAdv()))
	f.Add([]byte("0000"))
	f.Add([]byte("fff1garbage"))
	f.Add([]byte("001e# service=git-upload-pack\n0000"))

	f.Fuzz(func(t *testing.T, data []byte) {
		adv, err := parseSmartHTTPInfoRefs(bytes.NewReader(data), 64<<10)
		if err != nil {
			return
		}
		if adv.headSHA != "" && !IsFullCommitSHA(adv.headSHA) {
			t.Fatalf("invalid headSHA: %q", adv.headSHA)
		}
		for name, gotSHA := range adv.heads {
			if name == "" || !IsFullCommitSHA(gotSHA) {
				t.Fatalf("invalid head entry: %q -> %q", name, gotSHA)
			}
		}
		for name, gotSHA := range adv.tags {
			if name == "" || !IsFullCommitSHA(gotSHA) {
				t.Fatalf("invalid tag entry: %q -> %q", name, gotSHA)
			}
		}
		for name, gotSHA := range adv.peeledTags {
			if _, ok := adv.tags[name]; !ok || !IsFullCommitSHA(gotSHA) {
				t.Fatalf("invalid peeledTag entry: %q -> %q", name, gotSHA)
			}
		}
	})
}

func TestResolveRef_SmartHTTPAnonymous(t *testing.T) {
	const (
		shaMain      = "1111111111111111111111111111111111111111"
		shaFeatX     = "2222222222222222222222222222222222222222"
		shaFeatXY    = "3333333333333333333333333333333333333333"
		shaLightTag  = "4444444444444444444444444444444444444444"
		shaTagObj    = "5555555555555555555555555555555555555555"
		shaTagCommit = "6666666666666666666666666666666666666666"
		shaBranchDup = "7777777777777777777777777777777777777777"
		shaTagDup    = "8888888888888888888888888888888888888888"
		shaRestOnly  = "9999999999999999999999999999999999999999"
	)

	var (
		mu             sync.Mutex
		smartHTTPCalls int
		restCalls      int
		smartAuths     []string
		smartHandler   func(w http.ResponseWriter, r *http.Request)
	)

	defaultSmartBody := buildSmartHTTPAdv(
		shaMain+" HEAD\x00multi_ack symref=HEAD:refs/heads/main\n",
		shaMain+" refs/heads/main\n",
		shaFeatX+" refs/heads/feat/x\n",
		shaFeatXY+" refs/heads/feat/x/y\n",
		shaBranchDup+" refs/heads/same-name\n",
		shaLightTag+" refs/tags/v1.0.0\n",
		shaTagObj+" refs/tags/releases/v2\n",
		shaTagCommit+" refs/tags/releases/v2^{}\n",
		shaTagDup+" refs/tags/same-name\n",
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/acme/repo.git/info/refs" && r.URL.Query().Get("service") == "git-upload-pack" {
			mu.Lock()
			smartHTTPCalls++
			smartAuths = append(smartAuths, r.Header.Get("Authorization"))
			h := smartHandler
			mu.Unlock()
			if h != nil {
				h(w, r)
				return
			}
			w.Header().Set("Content-Type", smartHTTPExpectedContentType)
			_, _ = io.WriteString(w, defaultSmartBody)
			return
		}
		mu.Lock()
		restCalls++
		mu.Unlock()
		switch r.URL.Path {
		case "/repos/acme/repo/commits/main":
			if r.Header.Get("If-None-Match") == `"etag-main"` {
				w.Header().Set("ETag", `"etag-main"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-main"`)
			_, _ = io.WriteString(w, shaRestOnly+"\n")
		case "/repos/acme/repo/commits/short123":
			_, _ = io.WriteString(w, shaRestOnly+"\n")
		case "/repos/acme/repo/commits/missing":
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	ep := Endpoint{APIBase: srv.URL, RawBase: srv.URL, WebHost: srv.URL, Codeload: srv.URL}
	reset := func(h func(w http.ResponseWriter, r *http.Request)) {
		mu.Lock()
		smartHTTPCalls = 0
		restCalls = 0
		smartAuths = nil
		smartHandler = h
		mu.Unlock()
	}

	newClient := func(cd *Cooldown) *Client {
		if cd == nil {
			cd = NewCooldown(nil)
		}
		return New(Options{
			Endpoint: ep,
			Doer:     newHTTPDoer(srv.Client(), nil),
			Cooldown: cd,
		})
	}

	anon := Credential{Scope: AnonScope}

	t.Run("unambiguous branch resolves with zero REST calls and no Authorization", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src, _ := ParseURL("https://github.com/acme/repo/tree/main")
		res, outSrc, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != shaMain || res.Ref != "main" || res.Kind != RefBranch || outSrc.Ref != "main" {
			t.Fatalf("got res=%+v src=%+v", res, outSrc)
		}
		if smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("calls: smart=%d rest=%d, want 1 and 0", smartHTTPCalls, restCalls)
		}
		if len(smartAuths) != 1 || smartAuths[0] != "" {
			t.Fatalf("smartAuths = %v, want single empty string", smartAuths)
		}
	})

	t.Run("default branch resolves via HEAD symref with zero REST calls", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src, _ := ParseURL("https://github.com/acme/repo")
		res, outSrc, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != shaMain || res.Ref != "main" || res.Kind != RefDefault || outSrc.Ref != "main" {
			t.Fatalf("got res=%+v src=%+v", res, outSrc)
		}
		if smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("calls: smart=%d rest=%d, want 1 and 0", smartHTTPCalls, restCalls)
		}
	})

	t.Run("explicit HEAD ref resolves with zero REST calls", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "HEAD"}
		res, _, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != shaMain || smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("got res=%+v smart=%d rest=%d", res, smartHTTPCalls, restCalls)
		}
	})

	t.Run("lightweight tag resolves with zero REST calls", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src, _ := ParseURL("https://github.com/acme/repo/tree/v1.0.0")
		res, _, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != shaLightTag || res.Kind != RefTag || smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("got res=%+v smart=%d rest=%d", res, smartHTTPCalls, restCalls)
		}
	})

	t.Run("annotated tag resolves to peeled commit SHA with zero REST calls", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "releases/v2"}
		res, _, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != shaTagCommit || res.Kind != RefTag || smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("got res=%+v smart=%d rest=%d (must use peeled commit SHA, not tag object SHA)", res, smartHTTPCalls, restCalls)
		}
	})

	t.Run("heads take precedence over tags with same name", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "same-name"}
		res, _, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != shaBranchDup || res.Kind != RefBranch {
			t.Fatalf("got res=%+v, want branch %q", res, shaBranchDup)
		}
	})

	t.Run("ambiguous slashed branch picks longest prefix with zero REST calls", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src, _ := ParseURL("https://github.com/acme/repo/tree/feat/x/y/templates/app")
		res, outSrc, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != shaFeatXY || res.Ref != "feat/x/y" || res.Kind != RefBranch {
			t.Fatalf("got res=%+v", res)
		}
		if outSrc.Ref != "feat/x/y" || outSrc.Path != "templates/app" || len(outSrc.RefAmbiguous) != 0 {
			t.Fatalf("got outSrc=%+v", outSrc)
		}
		if smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("calls: smart=%d rest=%d, want 1 and 0", smartHTTPCalls, restCalls)
		}
	})

	t.Run("ambiguous slashed annotated tag falls back from heads to tags and peels", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src, _ := ParseURL("https://github.com/acme/repo/tree/releases/v2/templates/app")
		res, outSrc, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != shaTagCommit || res.Ref != "releases/v2" || res.Kind != RefTag {
			t.Fatalf("got res=%+v", res)
		}
		if outSrc.Ref != "releases/v2" || outSrc.Path != "templates/app" || len(outSrc.RefAmbiguous) != 0 {
			t.Fatalf("got outSrc=%+v", outSrc)
		}
		if smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("calls: smart=%d rest=%d, want 1 and 0", smartHTTPCalls, restCalls)
		}
	})

	t.Run("authenticated credentials never call smart-HTTP", func(t *testing.T) {
		creds := []Credential{
			{Token: "ghp_secret_tok", Scope: "secret:xyz", Kind: CredSecret},
			{Token: "ghs_app_tok", Scope: "app:42:acme/repo", Kind: CredAppInstallation},
			{Token: "ghp_env_tok", Scope: "env:abc", Kind: CredEnv},
		}
		for _, cred := range creds {
			reset(nil)
			c := newClient(nil)
			src, _ := ParseURL("https://github.com/acme/repo/tree/main")
			res, _, err := c.ResolveRef(context.Background(), src, cred)
			if err != nil {
				t.Fatalf("ResolveRef (kind=%d): %v", cred.Kind, err)
			}
			if res.CommitSHA != shaRestOnly || smartHTTPCalls != 0 || restCalls != 1 {
				t.Fatalf("kind=%d: got res=%+v smart=%d rest=%d, want REST only", cred.Kind, res, smartHTTPCalls, restCalls)
			}
		}
	})

	t.Run("fallback logs never include response body bytes", func(t *testing.T) {
		const secretBody = "SENSITIVE_UPSTREAM_BODY_12345"
		var logBuf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(prev) })

		reset(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", smartHTTPExpectedContentType)
			_, _ = io.WriteString(w, "ffff"+secretBody)
		})
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "main"}
		res, _, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil || res.CommitSHA != shaRestOnly {
			t.Fatalf("ResolveRef: res=%+v err=%v", res, err)
		}
		if strings.Contains(logBuf.String(), secretBody) {
			t.Fatalf("debug logs leaked response body: %s", logBuf.String())
		}
	})

	t.Run("anonymous conditional If-None-Match tries smart-HTTP first and clears ETag", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "main"}
		res, outSrc, notMod, err := c.ResolveRefConditional(context.Background(), src, anon, `"etag-main"`)
		if err != nil {
			t.Fatalf("ResolveRefConditional: %v", err)
		}
		if notMod || res.CommitSHA != shaMain || res.ETag != "" || outSrc.Ref != "main" {
			t.Fatalf("got notMod=%v res=%+v src=%+v, want notMod=false sha=%q empty ETag", notMod, res, outSrc, shaMain)
		}
		if smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("calls: smart=%d rest=%d, want 1 and 0", smartHTTPCalls, restCalls)
		}
	})

	t.Run("anonymous conditional If-None-Match falls back to REST 304 when smart-HTTP fails", func(t *testing.T) {
		reset(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		})
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "main"}
		res, _, notMod, err := c.ResolveRefConditional(context.Background(), src, anon, `"etag-main"`)
		if err != nil {
			t.Fatalf("ResolveRefConditional: %v", err)
		}
		if !notMod || res.ETag != `"etag-main"` || smartHTTPCalls != 1 || restCalls != 1 {
			t.Fatalf("got notMod=%v res=%+v smart=%d rest=%d", notMod, res, smartHTTPCalls, restCalls)
		}
	})

	t.Run("anonymous row with ETag from fallback returns to smart-HTTP and clears ETag on next refresh", func(t *testing.T) {
		reset(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "main"}

		// First refresh: smart-HTTP fails, falls back to REST, row stores ETag.
		res1, _, notMod1, err := c.ResolveRefConditional(context.Background(), src, anon, "")
		if err != nil {
			t.Fatalf("first ResolveRefConditional: %v", err)
		}
		if notMod1 || res1.CommitSHA != shaRestOnly || res1.ETag != `"etag-main"` {
			t.Fatalf("first call: notMod=%v res=%+v", notMod1, res1)
		}
		if smartHTTPCalls != 1 || restCalls != 1 {
			t.Fatalf("first calls: smart=%d rest=%d, want 1 and 1", smartHTTPCalls, restCalls)
		}

		// Second refresh: smart-HTTP recovers; passing cached ETag still uses
		// smart-HTTP, spends zero REST calls, and returns empty ETag to clear it.
		reset(nil)
		res2, _, notMod2, err := c.ResolveRefConditional(context.Background(), src, anon, res1.ETag)
		if err != nil {
			t.Fatalf("second ResolveRefConditional: %v", err)
		}
		if notMod2 || res2.CommitSHA != shaMain || res2.ETag != "" {
			t.Fatalf("second call: notMod=%v res=%+v, want shaMain and cleared ETag", notMod2, res2)
		}
		if smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("second calls: smart=%d rest=%d, want 1 and 0", smartHTTPCalls, restCalls)
		}
	})

	t.Run("authenticated conditional If-None-Match uses REST 304 directly without smart-HTTP", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "main"}
		authCred := Credential{Token: "ghp_env_tok", Scope: "env:abc", Kind: CredEnv}
		res, _, notMod, err := c.ResolveRefConditional(context.Background(), src, authCred, `"etag-main"`)
		if err != nil {
			t.Fatalf("ResolveRefConditional: %v", err)
		}
		if !notMod || res.ETag != `"etag-main"` || smartHTTPCalls != 0 || restCalls != 1 {
			t.Fatalf("got notMod=%v res=%+v smart=%d rest=%d", notMod, res, smartHTTPCalls, restCalls)
		}
	})

	t.Run("succeeds via smart-HTTP even when anon REST cooldown is active", func(t *testing.T) {
		reset(nil)
		now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
		cd := NewCooldown(func() time.Time { return now })
		cd.Record(AnonScope, 60*time.Second)
		c := newClient(cd)
		src, _ := ParseURL("https://github.com/acme/repo/tree/main")
		res, _, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef during REST cooldown: %v", err)
		}
		if res.CommitSHA != shaMain || smartHTTPCalls != 1 || restCalls != 0 {
			t.Fatalf("got res=%+v smart=%d rest=%d", res, smartHTTPCalls, restCalls)
		}
	})

	fallbackCases := []struct {
		name    string
		handler func(w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "oversize (> 4 MiB)",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", smartHTTPExpectedContentType)
				_, _ = io.WriteString(w, pktLine("# service=git-upload-pack\n")+"0000")
				line := pktLine(shaMain + " refs/heads/pad-" + strings.Repeat("x", 1000) + "\n")
				for written := 0; written <= int(SmartHTTPInfoRefsMaxBytes)+len(line); written += len(line) {
					_, _ = io.WriteString(w, line)
				}
			},
		},
		{
			name: "wrong content-type (HTML login page)",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = io.WriteString(w, "<html>login</html>")
			},
		},
		{
			name: "wrong content-type (text/plain with valid pkt-line body)",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = io.WriteString(w, defaultSmartBody)
			},
		},
		{
			name: "malformed pkt-line",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", smartHTTPExpectedContentType)
				_, _ = io.WriteString(w, "ffffmalformed")
			},
		},
		{
			name: "truncated without terminating flush",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", smartHTTPExpectedContentType)
				_, _ = io.WriteString(w, pktLine("# service=git-upload-pack\n")+"0000"+pktLine(shaMain+" refs/heads/main\n"))
			},
		},
		{
			name: "HTTP 500 error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
			},
		},
		{
			name: "HTTP 429 does not poison REST cooldown",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
			},
		},
	}

	for _, tc := range fallbackCases {
		t.Run("fallback to REST on "+tc.name, func(t *testing.T) {
			reset(tc.handler)
			cd := NewCooldown(nil)
			c := newClient(cd)
			src := Source{Owner: "acme", Repo: "repo", Ref: "main"}
			res, _, err := c.ResolveRef(context.Background(), src, anon)
			if err != nil {
				t.Fatalf("expected REST fallback to succeed, got %v", err)
			}
			if res.CommitSHA != shaRestOnly || smartHTTPCalls != 1 || restCalls != 1 {
				t.Fatalf("got res=%+v smart=%d rest=%d, want shaRestOnly with 1 smart + 1 REST call", res, smartHTTPCalls, restCalls)
			}
			if _, active := cd.Active(AnonScope); active {
				t.Fatalf("smart-HTTP failure must not record REST cooldown")
			}
		})
	}

	t.Run("unadvertised ref (e.g. short SHA) falls back to REST", func(t *testing.T) {
		reset(nil)
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "short123"}
		res, _, err := c.ResolveRef(context.Background(), src, anon)
		if err != nil {
			t.Fatalf("ResolveRef: %v", err)
		}
		if res.CommitSHA != shaRestOnly || smartHTTPCalls != 1 || restCalls != 1 {
			t.Fatalf("got res=%+v smart=%d rest=%d", res, smartHTTPCalls, restCalls)
		}
	})

	t.Run("private repo 401 on smart-HTTP falls back to REST 404 KindNotFound", func(t *testing.T) {
		reset(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			w.WriteHeader(http.StatusUnauthorized)
		})
		c := newClient(nil)
		src := Source{Owner: "acme", Repo: "repo", Ref: "missing"}
		_, _, err := c.ResolveRef(context.Background(), src, anon)
		var ghe *Error
		if !errors.As(err, &ghe) || ghe.Kind != KindNotFound || ghe.CredKind != CredAnonymous {
			t.Fatalf("err = %v, want KindNotFound CredAnonymous", err)
		}
		if smartHTTPCalls != 1 || restCalls != 1 {
			t.Fatalf("calls: smart=%d rest=%d, want 1 and 1", smartHTTPCalls, restCalls)
		}
	})

	t.Run("cancelled context does not fall back to REST", func(t *testing.T) {
		var calls atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		c := New(Options{
			Endpoint: DefaultEndpoint(),
			Doer: doerFunc(func(_ context.Context, _ Request) (*Response, error) {
				calls.Add(1)
				cancel()
				return nil, context.Canceled
			}),
			Cooldown: NewCooldown(nil),
		})
		_, _, err := c.ResolveRef(ctx, Source{Owner: "acme", Repo: "repo", Ref: "main"}, anon)
		if err == nil {
			t.Fatal("expected error on cancelled context")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls = %d, want 1 (must not fall back to REST after ctx cancel)", got)
		}
	})
}
