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

package runtime

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtime/substrate"
)

func TestNewSubstrateImageDigestError_AllKinds(t *testing.T) {
	const rawSecret = "secret-internal-path=/var/run/secrets/tok-999"

	cases := []struct {
		name        string
		kind        substrate.DigestErrorKind
		wantStatus  int
		wantReason  string
		wantContain string
	}{
		{
			name:        "invalid reference",
			kind:        substrate.DigestErrInvalidReference,
			wantStatus:  http.StatusUnprocessableEntity,
			wantReason:  string(substrate.DigestErrInvalidReference),
			wantContain: "not a valid container image reference",
		},
		{
			name:        "invalid digest",
			kind:        substrate.DigestErrInvalidDigest,
			wantStatus:  http.StatusUnprocessableEntity,
			wantReason:  string(substrate.DigestErrInvalidDigest),
			wantContain: "invalid digest format",
		},
		{
			name:        "unpinned",
			kind:        substrate.DigestErrUnpinned,
			wantStatus:  http.StatusUnprocessableEntity,
			wantReason:  string(substrate.DigestErrUnpinned),
			wantContain: "not pinned by digest",
		},
		{
			name:        "bare image",
			kind:        substrate.DigestErrBareImage,
			wantStatus:  http.StatusUnprocessableEntity,
			wantReason:  string(substrate.DigestErrBareImage),
			wantContain: "has no registry host",
		},
		{
			name:        "registry disallowed",
			kind:        substrate.DigestErrRegistryDisallowed,
			wantStatus:  http.StatusUnprocessableEntity,
			wantReason:  string(substrate.DigestErrRegistryDisallowed),
			wantContain: "allowed digest-resolution registries",
		},
		{
			name:        "unsafe registry",
			kind:        substrate.DigestErrUnsafeRegistry,
			wantStatus:  http.StatusUnprocessableEntity,
			wantReason:  string(substrate.DigestErrUnsafeRegistry),
			wantContain: "not a valid public registry hostname",
		},
		{
			name:        "not found",
			kind:        substrate.DigestErrNotFound,
			wantStatus:  http.StatusUnprocessableEntity,
			wantReason:  string(substrate.DigestErrNotFound),
			wantContain: "not found in the registry",
		},
		{
			name:        "unauthorized",
			kind:        substrate.DigestErrUnauthorized,
			wantStatus:  http.StatusUnprocessableEntity,
			wantReason:  string(substrate.DigestErrUnauthorized),
			wantContain: "registry authentication failed",
		},
		{
			name:        "invalid registry response",
			kind:        substrate.DigestErrInvalidRegistryResponse,
			wantStatus:  http.StatusUnprocessableEntity,
			wantReason:  string(substrate.DigestErrInvalidRegistryResponse),
			wantContain: "did not return a valid sha256 digest",
		},
		{
			name:        "registry unavailable",
			kind:        substrate.DigestErrRegistryUnavailable,
			wantStatus:  http.StatusBadGateway,
			wantReason:  string(substrate.DigestErrRegistryUnavailable),
			wantContain: "could not reach the container registry",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dre := &substrate.DigestResolutionError{
				Kind:  tc.kind,
				Image: "us-docker.pkg.dev/proj/img:v1",
				Err:   errors.New(rawSecret),
			}
			err := newSubstrateImageDigestError("us-docker.pkg.dev/proj/img:v1", dre)
			var imgErr *ImageDigestError
			if !errors.As(err, &imgErr) {
				t.Fatalf("errors.As(*ImageDigestError) failed for %v", err)
			}
			var lf *LaunchFailure
			if !errors.As(err, &lf) {
				t.Fatalf("errors.As(*LaunchFailure) failed for %v", err)
			}
			if lf.Code != api.LaunchCodeImageDigestRequired || lf.Step != api.LaunchStepLaunching || lf.Reason != tc.wantReason {
				t.Errorf("LaunchFailure = (%q, %q, %q), want (%q, %q, %q)",
					lf.Code, lf.Step, lf.Reason, api.LaunchCodeImageDigestRequired, api.LaunchStepLaunching, tc.wantReason)
			}
			if imgErr.HTTPStatus != tc.wantStatus || imgErr.Reason != tc.wantReason {
				t.Errorf("ImageDigestError = (%d, %q), want (%d, %q)", imgErr.HTTPStatus, imgErr.Reason, tc.wantStatus, tc.wantReason)
			}
			pub := imgErr.PublicMessage()
			if !strings.HasPrefix(pub, imageDigestRequiredLead) {
				t.Errorf("PublicMessage %q missing lead %q", pub, imageDigestRequiredLead)
			}
			if !strings.Contains(pub, tc.wantContain) {
				t.Errorf("PublicMessage %q missing %q", pub, tc.wantContain)
			}
			if strings.Contains(pub, rawSecret) {
				t.Errorf("PublicMessage %q leaked raw underlying error", pub)
			}
		})
	}

	t.Run("non-DigestResolutionError fallback maps to 502 without leaking raw error", func(t *testing.T) {
		err := newSubstrateImageDigestError("us-docker.pkg.dev/proj/img:v1", errors.New(rawSecret))
		var imgErr *ImageDigestError
		if !errors.As(err, &imgErr) {
			t.Fatalf("errors.As(*ImageDigestError) failed")
		}
		if imgErr.HTTPStatus != http.StatusBadGateway || imgErr.Reason != string(substrate.DigestErrRegistryUnavailable) {
			t.Errorf("got (%d, %q), want (502, %q)", imgErr.HTTPStatus, imgErr.Reason, substrate.DigestErrRegistryUnavailable)
		}
		if strings.Contains(imgErr.PublicMessage(), rawSecret) {
			t.Errorf("PublicMessage %q leaked raw error", imgErr.PublicMessage())
		}
	})
}

func TestQuoteImageValue_RedactsAndBoundsBytes(t *testing.T) {
	t.Run("redacts embedded userinfo credentials", func(t *testing.T) {
		got := quoteImageValue("https://alice:super-secret-pass@registry.example.com/org/img:v1")
		if strings.Contains(got, "super-secret-pass") || strings.Contains(got, "alice") {
			t.Errorf("quoteImageValue leaked credentials: %s", got)
		}
	})

	t.Run("bounds escaped control and unicode byte length below Hub cap", func(t *testing.T) {
		// 128 control/non-ASCII chars expand dramatically under strconv.Quote;
		// ensure the quoted form stays strictly bounded so Hub's 512-byte
		// maxBrokerMessageBytes cap never truncates the remediation text.
		hostile := strings.Repeat("\x1b\u202e\U0001f680", 60)
		got := quoteImageValue(hostile)
		if len(got) > maxEchoedImageBytes+2 {
			t.Errorf("len(quoteImageValue(hostile)) = %d, want <= %d (%s)", len(got), maxEchoedImageBytes+2, got)
		}
		err := newUnpinnedImageDigestError(hostile, "strict")
		var imgErr *ImageDigestError
		if !errors.As(err, &imgErr) {
			t.Fatal("expected *ImageDigestError")
		}
		if len(imgErr.PublicMessage()) >= 512 {
			t.Errorf("len(PublicMessage) = %d, want < 512: %q", len(imgErr.PublicMessage()), imgErr.PublicMessage())
		}
	})

	t.Run("truncates long inputs with a single trailing ellipsis", func(t *testing.T) {
		exact := strings.Repeat("a", maxEchoedImageBytes)
		if got := quoteImageValue(exact); got != `"`+exact+`"` {
			t.Errorf("quoteImageValue(exact) = %q, want unclipped quoted string", got)
		}

		for _, tc := range []struct {
			name string
			raw  string
		}{
			{
				name: "long pure ASCII",
				raw:  strings.Repeat("a", 200),
			},
			{
				name: "long mixed escaped characters",
				raw:  strings.Repeat("a", 120) + "\n\x1b" + strings.Repeat("b", 20),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := quoteImageValue(tc.raw)
				if len(got) > maxEchoedImageBytes+2 {
					t.Errorf("len(quoteImageValue) = %d, want <= %d (%s)", len(got), maxEchoedImageBytes+2, got)
				}
				if !strings.HasSuffix(got, `..."`) {
					t.Errorf("quoteImageValue = %s, want single trailing ellipsis", got)
				}
				if strings.Contains(got, "......") {
					t.Errorf("quoteImageValue = %s, unexpectedly contains double ellipsis", got)
				}
			})
		}
	})
}
