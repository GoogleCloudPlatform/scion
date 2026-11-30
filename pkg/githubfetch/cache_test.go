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
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts/remotefetch"
)

func TestCacheKeyAndPrefixes(t *testing.T) {
	ep := DefaultEndpoint()
	ghe := Endpoint{APIBase: "https://GHE.Example.COM/api/v3"}

	const sha = "abcdef1234567890abcdef1234567890abcdef12"

	if got := RefCacheKey(ep.APIHost(), "Acme", "Skills", "Main", "app:42"); got != "ref:api.github.com/acme/skills@Main#app:42" {
		t.Fatalf("RefCacheKey = %q", got)
	}
	if got := TreeCacheKey(ep.APIHost(), "Acme", "Skills", sha, "/skills/Deploy/", "app:42"); got != "tree:api.github.com/acme/skills@"+sha+":skills/Deploy#app:42" {
		t.Fatalf("TreeCacheKey = %q", got)
	}
	if got := RefCacheKey(ghe.APIHost(), "Acme", "Skills", "feat/x/y", ""); got != "ref:ghe.example.com/acme/skills@feat/x/y#anon" {
		t.Fatalf("RefCacheKey(GHE, empty scope) = %q", got)
	}

	refPfx, treePfx := RepoCacheKeyPrefixes(ghe.APIHost(), "Acme", "Skills")
	if refPfx != "ref:ghe.example.com/acme/skills@" {
		t.Fatalf("refPrefix = %q", refPfx)
	}
	if treePfx != "tree:ghe.example.com/acme/skills@" {
		t.Fatalf("treePrefix = %q", treePfx)
	}
	// Sibling repo with shared name prefix must not match because of trailing '@'.
	siblingRef := RefCacheKey(ghe.APIHost(), "Acme", "Skills-Extra", "main", "app:1")
	if strings.HasPrefix(siblingRef, refPfx) {
		t.Fatalf("sibling repo %q must not match prefix %q", siblingRef, refPfx)
	}
}

func TestResolveRefConditional_NotModified(t *testing.T) {
	const sha = "1234567890abcdef1234567890abcdef12345678"

	cases := []struct {
		name string
		doer func(gotINM *string) Doer
	}{
		{
			name: "doer returns 304 response",
			doer: func(gotINM *string) Doer {
				return doerFunc(func(_ context.Context, r Request) (*Response, error) {
					*gotINM = r.Header.Get("If-None-Match")
					return &Response{
						Status: http.StatusNotModified,
						Header: http.Header{"Etag": {`"v2"`}},
						Body:   io.NopCloser(strings.NewReader("")),
					}, nil
				})
			},
		},
		{
			name: "remotefetch returns ReasonStatus 304 error",
			doer: func(gotINM *string) Doer {
				return doerFunc(func(_ context.Context, r Request) (*Response, error) {
					*gotINM = r.Header.Get("If-None-Match")
					return nil, &remotefetch.Error{
						Reason: remotefetch.ReasonStatus,
						Status: http.StatusNotModified,
						Header: http.Header{"Etag": {`"v2"`}},
					}
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotINM string
			c := New(Options{Doer: tc.doer(&gotINM), Cooldown: NewCooldown(nil)})
			src := Source{Owner: "acme", Repo: "skills", Ref: "feat/a", Path: "skills/x"}
			res, outSrc, notMod, err := c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, `"v1"`)
			if err != nil {
				t.Fatalf("ResolveRefConditional err = %v", err)
			}
			if !notMod {
				t.Fatalf("expected notModified = true")
			}
			if gotINM != `"v1"` {
				t.Fatalf("If-None-Match = %q, want %q", gotINM, `"v1"`)
			}
			if res.ETag != `"v2"` {
				t.Fatalf("ETag = %q, want %q", res.ETag, `"v2"`)
			}
			if outSrc.Owner != src.Owner || outSrc.Repo != src.Repo || outSrc.Ref != src.Ref || outSrc.Path != src.Path {
				t.Fatalf("outSrc = %+v, want %+v", outSrc, src)
			}
		})
	}

	t.Run("200 returns new SHA and ETag", func(t *testing.T) {
		var gotINM string
		c := New(Options{
			Doer: doerFunc(func(_ context.Context, r Request) (*Response, error) {
				gotINM = r.Header.Get("If-None-Match")
				return &Response{
					Status: http.StatusOK,
					Header: http.Header{"Etag": {`"v3"`}},
					Body:   io.NopCloser(strings.NewReader(sha + "\n")),
				}, nil
			}),
			Cooldown: NewCooldown(nil),
		})
		src := Source{Owner: "acme", Repo: "skills", Ref: "main", Path: "skills/x"}
		res, _, notMod, err := c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, `"v1"`)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if notMod {
			t.Fatalf("expected notModified = false")
		}
		if gotINM != `"v1"` || res.CommitSHA != sha || res.ETag != `"v3"` {
			t.Fatalf("got INM=%q SHA=%q ETag=%q", gotINM, res.CommitSHA, res.ETag)
		}
	})
}

func TestResolveRefConditional_RefAmbiguous(t *testing.T) {
	const sha1 = "1111111111111111111111111111111111111111"
	const sha2 = "2222222222222222222222222222222222222222"

	src, err := ParseURL("https://github.com/acme/repo/tree/main/templates/my-tmpl")
	if err != nil {
		t.Fatalf("ParseURL err = %v", err)
	}
	if len(src.RefAmbiguous) == 0 {
		t.Fatalf("expected RefAmbiguous to be populated")
	}

	t.Run("first call returns ETag and disambiguates; second call sends If-None-Match and handles 304", func(t *testing.T) {
		var inmHeaders []string
		calls := 0
		c := New(Options{
			Doer: doerFunc(func(_ context.Context, r Request) (*Response, error) {
				calls++
				inm := r.Header.Get("If-None-Match")
				inmHeaders = append(inmHeaders, inm)
				if inm == `"e1"` {
					return &Response{
						Status: http.StatusNotModified,
						Header: http.Header{"Etag": {`"e1"`}},
						Body:   io.NopCloser(strings.NewReader("")),
					}, nil
				}
				return &Response{
					Status: http.StatusOK,
					Header: http.Header{"Etag": {`"e1"`}},
					Body: io.NopCloser(strings.NewReader(
						`[{"ref":"refs/heads/main","object":{"type":"commit","sha":"` + sha1 + `"}}]`,
					)),
				}, nil
			}),
			Cooldown: NewCooldown(nil),
		})

		res1, out1, notMod1, err := c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, "")
		if err != nil {
			t.Fatalf("first call err = %v", err)
		}
		if notMod1 {
			t.Fatalf("first call expected notModified=false")
		}
		if res1.CommitSHA != sha1 || res1.Ref != "main" || res1.ETag != `"e1"` {
			t.Fatalf("first call res = %+v", res1)
		}
		if out1.Ref != "main" || out1.Path != "templates/my-tmpl" || len(out1.RefAmbiguous) != 0 {
			t.Fatalf("first call out = %+v", out1)
		}

		res2, _, notMod2, err := c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, res1.ETag)
		if err != nil {
			t.Fatalf("second call err = %v", err)
		}
		if !notMod2 {
			t.Fatalf("second call expected notModified=true")
		}
		if res2.ETag != `"e1"` {
			t.Fatalf("second call ETag = %q, want %q", res2.ETag, `"e1"`)
		}
		if len(inmHeaders) != 2 || inmHeaders[0] != "" || inmHeaders[1] != `"e1"` {
			t.Fatalf("If-None-Match headers = %v", inmHeaders)
		}
	})

	t.Run("remotefetch 304 error on RefAmbiguous", func(t *testing.T) {
		var gotINM string
		c := New(Options{
			Doer: doerFunc(func(_ context.Context, r Request) (*Response, error) {
				gotINM = r.Header.Get("If-None-Match")
				return nil, &remotefetch.Error{
					Reason: remotefetch.ReasonStatus,
					Status: http.StatusNotModified,
					Header: http.Header{"Etag": {`"e1-rf"`}},
				}
			}),
			Cooldown: NewCooldown(nil),
		})
		res, _, notMod, err := c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, `"e1"`)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if !notMod || gotINM != `"e1"` || res.ETag != `"e1-rf"` {
			t.Fatalf("got notMod=%v INM=%q ETag=%q", notMod, gotINM, res.ETag)
		}
	})

	t.Run("200 on RefAmbiguous updates SHA and ETag", func(t *testing.T) {
		var gotINM string
		c := New(Options{
			Doer: doerFunc(func(_ context.Context, r Request) (*Response, error) {
				gotINM = r.Header.Get("If-None-Match")
				return &Response{
					Status: http.StatusOK,
					Header: http.Header{"Etag": {`"e2"`}},
					Body: io.NopCloser(strings.NewReader(
						`[{"ref":"refs/heads/main","object":{"type":"commit","sha":"` + sha2 + `"}}]`,
					)),
				}, nil
			}),
			Cooldown: NewCooldown(nil),
		})
		res, out, notMod, err := c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, `"e1"`)
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if notMod {
			t.Fatalf("expected notModified=false")
		}
		if gotINM != `"e1"` || res.CommitSHA != sha2 || res.ETag != `"e2"` || out.Path != "templates/my-tmpl" {
			t.Fatalf("got INM=%q res=%+v out=%+v", gotINM, res, out)
		}
	})

	t.Run("annotated tag preserves matching-refs ETag", func(t *testing.T) {
		tagSrc, err := ParseURL("https://github.com/acme/repo/tree/v1.0/templates/my-tmpl")
		if err != nil {
			t.Fatalf("ParseURL err = %v", err)
		}
		c := New(Options{
			Doer: doerFunc(func(_ context.Context, r Request) (*Response, error) {
				switch {
				case strings.Contains(r.URL, "/git/matching-refs/heads/"):
					return &Response{
						Status: http.StatusOK,
						Header: http.Header{},
						Body:   io.NopCloser(strings.NewReader(`[]`)),
					}, nil
				case strings.Contains(r.URL, "/git/matching-refs/tags/"):
					if r.Header.Get("If-None-Match") == `"tag-e1"` {
						return &Response{
							Status: http.StatusNotModified,
							Header: http.Header{"Etag": {`"tag-e1"`}},
							Body:   io.NopCloser(strings.NewReader("")),
						}, nil
					}
					return &Response{
						Status: http.StatusOK,
						Header: http.Header{"Etag": {`"tag-e1"`}},
						Body: io.NopCloser(strings.NewReader(
							`[{"ref":"refs/tags/v1.0","object":{"type":"tag","sha":"` + sha1 + `"}}]`,
						)),
					}, nil
				case strings.Contains(r.URL, "/commits/v1.0"):
					return &Response{
						Status: http.StatusOK,
						Header: http.Header{"Etag": {`"commit-e1"`}},
						Body:   io.NopCloser(strings.NewReader(sha2 + "\n")),
					}, nil
				default:
					t.Fatalf("unexpected URL: %s", r.URL)
					return nil, nil
				}
			}),
			Cooldown: NewCooldown(nil),
		})
		res1, out1, notMod1, err := c.ResolveRefConditional(context.Background(), tagSrc, Credential{Scope: AnonScope}, "")
		if err != nil {
			t.Fatalf("first call err = %v", err)
		}
		if notMod1 || res1.CommitSHA != sha2 || res1.ETag != `"tag-e1"` || out1.Ref != "v1.0" {
			t.Fatalf("first call got notMod=%v res=%+v out=%+v", notMod1, res1, out1)
		}
		res2, _, notMod2, err := c.ResolveRefConditional(context.Background(), tagSrc, Credential{Scope: AnonScope}, res1.ETag)
		if err != nil {
			t.Fatalf("second call err = %v", err)
		}
		if !notMod2 || res2.ETag != `"tag-e1"` {
			t.Fatalf("second call got notMod=%v res=%+v", notMod2, res2)
		}
	})
}

func TestResolveRefConditional_StaleOrInvalidETagFallback(t *testing.T) {
	const sha = "3333333333333333333333333333333333333333"

	for _, status := range []int{http.StatusPreconditionFailed, http.StatusBadRequest} {
		t.Run("unambiguous fallback on status "+http.StatusText(status), func(t *testing.T) {
			var inmHeaders []string
			c := New(Options{
				Doer: doerFunc(func(_ context.Context, r Request) (*Response, error) {
					inm := r.Header.Get("If-None-Match")
					inmHeaders = append(inmHeaders, inm)
					if inm != "" {
						return &Response{
							Status: status,
							Header: http.Header{},
							Body:   io.NopCloser(strings.NewReader("invalid etag")),
						}, nil
					}
					return &Response{
						Status: http.StatusOK,
						Header: http.Header{"Etag": {`"fresh"`}},
						Body:   io.NopCloser(strings.NewReader(sha + "\n")),
					}, nil
				}),
				Cooldown: NewCooldown(nil),
			})
			src := Source{Owner: "acme", Repo: "repo", Ref: "main", Path: "templates/x"}
			res, out, notMod, err := c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, `"bad-etag"`)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if notMod {
				t.Fatalf("expected notModified=false on fallback")
			}
			if res.CommitSHA != sha || res.ETag != `"fresh"` || out.Ref != "main" {
				t.Fatalf("got res=%+v out=%+v", res, out)
			}
			if len(inmHeaders) != 2 || inmHeaders[0] != `"bad-etag"` || inmHeaders[1] != "" {
				t.Fatalf("If-None-Match headers = %v", inmHeaders)
			}
		})

		t.Run("ambiguous fallback on status "+http.StatusText(status), func(t *testing.T) {
			var inmHeaders []string
			c := New(Options{
				Doer: doerFunc(func(_ context.Context, r Request) (*Response, error) {
					inm := r.Header.Get("If-None-Match")
					inmHeaders = append(inmHeaders, inm)
					if inm != "" {
						return &Response{
							Status: status,
							Header: http.Header{},
							Body:   io.NopCloser(strings.NewReader("invalid etag")),
						}, nil
					}
					return &Response{
						Status: http.StatusOK,
						Header: http.Header{"Etag": {`"fresh-ambig"`}},
						Body: io.NopCloser(strings.NewReader(
							`[{"ref":"refs/heads/main","object":{"type":"commit","sha":"` + sha + `"}}]`,
						)),
					}, nil
				}),
				Cooldown: NewCooldown(nil),
			})
			src, err := ParseURL("https://github.com/acme/repo/tree/main/templates/x")
			if err != nil {
				t.Fatalf("ParseURL err = %v", err)
			}
			res, out, notMod, err := c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, `"bad-etag"`)
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if notMod {
				t.Fatalf("expected notModified=false on fallback")
			}
			if res.CommitSHA != sha || res.ETag != `"fresh-ambig"` || out.Ref != "main" || out.Path != "templates/x" {
				t.Fatalf("got res=%+v out=%+v", res, out)
			}
			if len(inmHeaders) != 2 || inmHeaders[0] != `"bad-etag"` || inmHeaders[1] != "" {
				t.Fatalf("If-None-Match headers = %v", inmHeaders)
			}
		})
	}

	t.Run("CRLF in ETag is stripped and sent unconditionally", func(t *testing.T) {
		var gotINM string
		c := New(Options{
			Doer: doerFunc(func(_ context.Context, r Request) (*Response, error) {
				gotINM = r.Header.Get("If-None-Match")
				return &Response{
					Status: http.StatusOK,
					Header: http.Header{"Etag": {`"clean"`}},
					Body:   io.NopCloser(strings.NewReader(sha + "\n")),
				}, nil
			}),
			Cooldown: NewCooldown(nil),
		})
		src := Source{Owner: "acme", Repo: "repo", Ref: "main"}
		res, _, notMod, err := c.ResolveRefConditional(context.Background(), src, Credential{Scope: AnonScope}, "\"bad\"\r\nX-Injected: 1")
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if notMod || gotINM != "" || res.CommitSHA != sha || res.ETag != `"clean"` {
			t.Fatalf("got notMod=%v INM=%q res=%+v", notMod, gotINM, res)
		}
	})
}

type doerFunc func(ctx context.Context, r Request) (*Response, error)

func (f doerFunc) Open(ctx context.Context, r Request) (*Response, error) {
	return f(ctx, r)
}
