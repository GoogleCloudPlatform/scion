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

package bitbucketfetch

import (
	"context"
	"errors"
	"net/url"
	"os"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/scmfetch"
)

func TestCleanupNewRootEntries_NilSnapshotPreservesExisting(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()

	if err := root.WriteFile("existing.txt", []byte("keep me"), 0o644); err != nil {
		t.Fatal(err)
	}

	cleanupNewRootEntries(root, nil)

	got, err := root.ReadFile("existing.txt")
	if err != nil {
		t.Fatalf("existing.txt was deleted when snapshot was nil: %v", err)
	}
	if string(got) != "keep me" {
		t.Fatalf("existing.txt content = %q, want %q", string(got), "keep me")
	}
}

func TestValidateNextURL(t *testing.T) {
	expectedBase, err := url.Parse("https://api.bitbucket.org/2.0/repositories/myws/myrepo/src/53b64fde053dfd7df41aa4c2ed8e5a57bfbe4158/")
	if err != nil {
		t.Fatal(err)
	}

	valid := "https://api.bitbucket.org/2.0/repositories/myws/myrepo/src/53b64fde053dfd7df41aa4c2ed8e5a57bfbe4158/?max_depth=100&pagelen=100&page=2"
	if got, err := validateNextURL(valid, expectedBase); err != nil || got != valid {
		t.Fatalf("validateNextURL(valid) = (%q, %v), want (%q, nil)", got, err, valid)
	}

	// Subfolder with characters like '(', ')', '!' encoded in expectedBase but raw in server next link.
	specialBase, err := url.Parse("https://api.bitbucket.org/2.0/repositories/myws/myrepo/src/53b64fde053dfd7df41aa4c2ed8e5a57bfbe4158/a%28b%29%21c")
	if err != nil {
		t.Fatal(err)
	}
	specialNext := "https://api.bitbucket.org/2.0/repositories/myws/myrepo/src/53b64fde053dfd7df41aa4c2ed8e5a57bfbe4158/a(b)!c?max_depth=100&page=2"
	if got, err := validateNextURL(specialNext, specialBase); err != nil || got != specialNext {
		t.Fatalf("validateNextURL(specialNext) = (%q, %v), want (%q, nil)", got, err, specialNext)
	}

	for _, bad := range []string{
		"https://evil.example/2.0/repositories/myws/myrepo/src/53b64fde053dfd7df41aa4c2ed8e5a57bfbe4158/?page=2",
		"http://api.bitbucket.org/2.0/repositories/myws/myrepo/src/53b64fde053dfd7df41aa4c2ed8e5a57bfbe4158/?page=2",
		"https://api.bitbucket.org/2.0/repositories/other/repo/src/53b64fde053dfd7df41aa4c2ed8e5a57bfbe4158/?page=2",
		"https://user:pass@api.bitbucket.org/2.0/repositories/myws/myrepo/src/53b64fde053dfd7df41aa4c2ed8e5a57bfbe4158/?page=2",
	} {
		if _, err := validateNextURL(bad, expectedBase); err == nil {
			t.Errorf("validateNextURL(%q) = nil, want error", bad)
		}
	}
}

func TestEscapeBitbucketQueryValue(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`main`, `main`},
		{`a"b`, `a\"b`},
		{`a\b`, `a\\b`},
		{`x" OR name~"a`, `x\" OR name~\"a`},
		{`path\"quote`, `path\\\"quote`},
	}
	for _, tc := range cases {
		if got := escapeBitbucketQueryValue(tc.in); got != tc.want {
			t.Errorf("escapeBitbucketQueryValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

type failDoer struct {
	t *testing.T
}

func (d failDoer) Open(ctx context.Context, r scmfetch.Request) (*scmfetch.Response, error) {
	d.t.Fatalf("unexpected transport call to %s", r.URL)
	return nil, errors.New("unexpected call")
}

func TestDoAPI_RefusesCredentialToWebHost(t *testing.T) {
	c := New(Options{
		Doer:     failDoer{t: t},
		Cooldown: scmfetch.NewCooldown(nil),
	})
	cred := scmfetch.Credential{Token: "bb-secret-tok", Kind: scmfetch.CredSecret}
	_, err := c.doAPI(context.Background(), scmfetch.Request{
		URL: "https://bitbucket.org/myws/myrepo/get/1111111111111111111111111111111111111111.tar.gz",
	}, "myws/myrepo", cred)
	var se *scmfetch.Error
	if !errors.As(err, &se) || se.Kind != scmfetch.KindUnreachable {
		t.Fatalf("doAPI(bitbucket.org, cred) = %v, want KindUnreachable", err)
	}
}
