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

package grant

import (
	"context"
	"testing"
	"time"
)

func desktopTarget() Target {
	return Target{Kind: "desktop", ID: "alloc-1", EndpointIncarnation: "7", SessionID: "sess-d", ConnectionEpoch: 3}
}

// watchClaims is a valid desktop-watch open grant. The literals follow the
// desktop pairing rule as specified, not the package's constants.
func watchClaims() Claims {
	return Claims{
		Issuer: "scion-hub", Subject: "user:viewer-1", ProjectID: "proj-1",
		Target:    desktopTarget(),
		Stream:    StreamHeader{Kind: "desktop-watch", Params: map[string]string{"source": "capture"}},
		NotBefore: t0, Expiry: t0.Add(30 * time.Second),
		AuthzUntil: t0.Add(time.Minute), AuthzInterval: time.Minute, Via: "watch",
	}
}

// signUnchecked signs c's wire form without Mint's validation, as a forger
// holding the key (or a buggy minter) could, so Verify's own checks are
// exercised.
func signUnchecked(t *testing.T, f *fixture, c Claims) []byte {
	t.Helper()
	tok, err := sign(f.signer, TokenType, wireClaims{
		Issuer: c.Issuer, Audience: Audience, KeyID: f.signer.KeyID, JTI: "jti-pairing", Subject: c.Subject,
		ProjectID: c.ProjectID, Target: c.Target, Stream: c.Stream,
		NotBefore: c.NotBefore.Unix(), Expiry: c.Expiry.Unix(),
		AuthzUntil: unixOrZero(c.AuthzUntil), AuthzInterval: int64(c.AuthzInterval / time.Second),
		Via: c.Via, Scope: c.Scope,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// A scope claim never exempts a grant from the desktop pairing rule: scoped
// grants outside it are refused at Mint and at Verify, and Verify consumes
// no jti for them.
func TestDesktopPairingAppliesToScopedGrants(t *testing.T) {
	scoped := func(c Claims) Claims { c.Scope = testScope(); return c }
	desktopTCP := watchClaims()
	desktopTCP.Stream = StreamHeader{Kind: "tcp", Params: map[string]string{"host": "127.0.0.1", "port": "5900"}}
	desktopTCP.Via = "tunnel"
	agentWatch := watchClaims()
	agentWatch.Target = baseTarget()
	noDeadline := watchClaims()
	noDeadline.AuthzUntil, noDeadline.AuthzInterval = time.Time{}, 0
	extraParams := watchClaims()
	extraParams.Stream.Params = map[string]string{"source": "capture", "port": "22"}
	for name, c := range map[string]Claims{
		"scoped desktop target with tcp":         scoped(desktopTCP),
		"scoped agent target with desktop-watch": scoped(agentWatch),
		"scoped desktop-watch without deadline":  scoped(noDeadline),
		"scoped desktop-watch with extra params": scoped(extraParams),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if _, err := Mint(f.signer, c); err == nil {
				t.Fatal("Mint accepted a scoped grant outside the desktop pairing")
			}
			cache := newCache()
			expect := Expectation{Target: c.Target, ProjectID: c.ProjectID, Header: c.Stream}
			if _, err := Verify(context.Background(), signUnchecked(t, f, c), f.keys, expect, cache, t0.Add(time.Second)); err == nil {
				t.Fatal("Verify accepted a scoped grant outside the desktop pairing")
			}
			if cache.Len() != 0 {
				t.Fatal("a refused grant consumed its jti")
			}
		})
	}
	// Control: a scoped grant inside the pairing still mints and verifies.
	f := newFixture(t)
	c := scoped(watchClaims())
	expect := Expectation{Target: c.Target, ProjectID: c.ProjectID, Header: c.Stream}
	if _, err := Verify(context.Background(), f.mint(t, c), f.keys, expect, newCache(), t0.Add(time.Second)); err != nil {
		t.Fatalf("scoped desktop-watch grant: %v", err)
	}
}
