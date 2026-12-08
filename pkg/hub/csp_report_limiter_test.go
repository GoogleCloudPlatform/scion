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

package hub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func cspLimiterRequest(remoteAddr string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/csp-reports", nil)
	r.RemoteAddr = remoteAddr
	return r
}

// TestCSPReportLimiterPerClientIP: one client IP gets its burst, then is
// refused, while another IP is still served.
func TestCSPReportLimiterPerClientIP(t *testing.T) {
	l := newCSPReportLimiter(nil)
	now := time.Unix(1_700_000_000, 0)
	l.perIP.nowFunc = func() time.Time { return now }
	l.global.nowFunc = func() time.Time { return now }

	for i := 0; i < cspReportBurst; i++ {
		if !l.Allow(cspLimiterRequest("192.0.2.1:1234")) {
			t.Fatalf("request %d within the burst was refused", i+1)
		}
	}
	if l.Allow(cspLimiterRequest("192.0.2.1:1234")) {
		t.Fatal("request past the per-IP burst was allowed")
	}
	// Positive control: another client is unaffected.
	if !l.Allow(cspLimiterRequest("192.0.2.2:1234")) {
		t.Fatal("another client IP was refused")
	}
	// And the first client is served again once its bucket refills.
	now = now.Add(time.Duration(float64(time.Second) / cspReportRatePerSecond))
	if !l.Allow(cspLimiterRequest("192.0.2.1:1234")) {
		t.Fatal("the first client was still refused after the refill interval")
	}
}

// TestCSPReportLimiterReadCeiling: the read ceiling gives one client its
// burst, then refuses it, while another client is served; it refills at
// its rate, and it is charged apart from the per-client budget.
func TestCSPReportLimiterReadCeiling(t *testing.T) {
	l := newCSPReportLimiter(nil)
	now := time.Unix(1_700_000_000, 0)
	l.read.nowFunc = func() time.Time { return now }
	l.perIP.nowFunc = func() time.Time { return now }

	if cspReportReadRatePerSecond <= cspReportRatePerSecond || cspReportReadBurst <= cspReportBurst {
		t.Fatalf("the read ceiling (%v/s, burst %d) must be above the per-client budget (%v/s, burst %d)",
			cspReportReadRatePerSecond, cspReportReadBurst, cspReportRatePerSecond, cspReportBurst)
	}
	for i := 0; i < cspReportReadBurst; i++ {
		if !l.AllowRead(cspLimiterRequest("192.0.2.1:1234")) {
			t.Fatalf("read %d within the burst was refused", i+1)
		}
	}
	if l.AllowRead(cspLimiterRequest("192.0.2.1:1234")) {
		t.Fatal("a read past the burst was allowed")
	}
	if !l.AllowRead(cspLimiterRequest("192.0.2.2:1234")) {
		t.Fatal("another client was refused")
	}
	// The per-client budget is untouched by reads.
	if !l.Allow(cspLimiterRequest("192.0.2.1:1234")) {
		t.Fatal("the per-client budget was charged by reads")
	}
	now = now.Add(time.Duration(float64(time.Second) / cspReportReadRatePerSecond))
	if !l.AllowRead(cspLimiterRequest("192.0.2.1:1234")) {
		t.Fatal("the read ceiling did not refill")
	}
}

// TestCSPReportLimiterHubWide: the hub-wide record budget gives its burst
// and then refuses, whatever the clients; client requests are charged to
// the per-client buckets only.
func TestCSPReportLimiterHubWide(t *testing.T) {
	l := newCSPReportLimiter(nil)
	now := time.Unix(1_700_000_000, 0)
	l.perIP.nowFunc = func() time.Time { return now }
	l.global.nowFunc = func() time.Time { return now }

	for i := 0; i < cspReportGlobalBurst; i++ {
		if !l.AllowRecord() {
			t.Fatalf("record %d within the hub-wide burst was refused", i+1)
		}
	}
	if l.AllowRecord() {
		t.Fatal("a record past the hub-wide burst was allowed")
	}
	// Positive control: a client request still passes its own bucket.
	if !l.Allow(cspLimiterRequest("192.0.2.200:80")) {
		t.Fatal("a client request was refused by the exhausted record budget")
	}
	// And the record budget refills at its rate.
	now = now.Add(time.Duration(float64(time.Second) / cspReportGlobalRatePerSecond))
	if !l.AllowRecord() {
		t.Fatal("the record budget did not refill")
	}
}

// TestCSPReportLimiterGroupsIPv6By64: the addresses of one IPv6 /64 share
// a bucket, so one host cannot get a fresh bucket per address; another
// /64 has its own.
func TestCSPReportLimiterGroupsIPv6By64(t *testing.T) {
	l := newCSPReportLimiter(nil)
	now := time.Unix(1_700_000_000, 0)
	l.perIP.nowFunc = func() time.Time { return now }
	l.global.nowFunc = func() time.Time { return now }

	for i := 0; i < cspReportBurst; i++ {
		addr := fmt.Sprintf("[2001:db8:1:2::%x]:443", i+1)
		if !l.Allow(cspLimiterRequest(addr)) {
			t.Fatalf("request %d within the burst was refused", i+1)
		}
	}
	if l.Allow(cspLimiterRequest("[2001:db8:1:2:ffff::1]:443")) {
		t.Fatal("another address in the same /64 got a fresh bucket")
	}
	// Positive control: an address in another /64 is served.
	if !l.Allow(cspLimiterRequest("[2001:db8:1:3::1]:443")) {
		t.Fatal("an address in another /64 was refused")
	}
	if got := l.perIP.Len(); got != 2 {
		t.Errorf("tracked %d buckets, want 2 (one per /64)", got)
	}
}

// TestCSPReportHandlerRawSamplesFollowsSetting checks that the report
// handler logs raw samples only when server.hub.csp_report_raw_samples is
// on: off by default, on when the setting is.
func TestCSPReportHandlerRawSamplesFollowsSetting(t *testing.T) {
	l := newCSPReportLimiter(nil)
	if newCSPReportHandler(l, false).RawSamples {
		t.Fatal("RawSamples is on with the setting off")
	}
	if !newCSPReportHandler(l, true).RawSamples {
		t.Fatal("RawSamples is off with the setting on")
	}
}

// TestCSPReportLimiterFairShareTwoHeavyOneLight: two heavy clients exhausting
// their per-client shares and the shared remainder cannot starve a light
// client in the same period, and total allowed records never exceed the
// hub-wide budget.
func TestCSPReportLimiterFairShareTwoHeavyOneLight(t *testing.T) {
	l := newCSPReportLimiter(nil)
	now := time.Unix(1_700_000_000, 0)
	setNow := func() time.Time { return now }
	l.read.nowFunc = setNow
	l.perIP.nowFunc = setNow
	l.recordShare.nowFunc = setNow
	l.recordShared.nowFunc = setNow
	l.global.nowFunc = setNow

	heavy1 := "192.0.2.10:1234"
	heavy2 := "192.0.2.11:1234"
	light := "192.0.2.12:1234"

	heavy1Allowed, heavy2Allowed := 0, 0
	for i := 0; i < cspReportGlobalBurst; i++ {
		if l.AllowRecordFor(cspLimiterRequest(heavy1)) {
			heavy1Allowed++
		}
		if l.AllowRecordFor(cspLimiterRequest(heavy2)) {
			heavy2Allowed++
		}
	}
	wantHeavyTotal := 2*cspReportRecordShareBurst + cspReportSharedRecordBurst
	if heavy1Allowed+heavy2Allowed != wantHeavyTotal {
		t.Fatalf("heavy clients allowed %d + %d = %d, want %d",
			heavy1Allowed, heavy2Allowed, heavy1Allowed+heavy2Allowed, wantHeavyTotal)
	}
	if heavy1Allowed+heavy2Allowed >= cspReportGlobalBurst {
		t.Fatalf("two heavy clients exhausted the hub-wide budget (%d >= %d)",
			heavy1Allowed+heavy2Allowed, cspReportGlobalBurst)
	}

	// Light client in the same period still receives its full per-client share.
	lightAllowed := 0
	for i := 0; i < cspReportRecordShareBurst+5; i++ {
		if l.AllowRecordFor(cspLimiterRequest(light)) {
			lightAllowed++
		}
	}
	if lightAllowed != cspReportRecordShareBurst {
		t.Fatalf("light client allowed %d, want %d", lightAllowed, cspReportRecordShareBurst)
	}
	if total := heavy1Allowed + heavy2Allowed + lightAllowed; total > cspReportGlobalBurst {
		t.Fatalf("total allowed %d exceeds hub-wide burst %d", total, cspReportGlobalBurst)
	}

	// Advancing the clock refills the buckets for the next period.
	now = now.Add(time.Duration(float64(time.Second) * float64(cspReportGlobalBurst) / cspReportGlobalRatePerSecond))
	if !l.AllowRecordFor(cspLimiterRequest(light)) {
		t.Fatal("light client was still refused after a full refill period")
	}
}

// TestCSPReportLimiterFairShareSteadyState: after bursts are exhausted,
// advancing the clock in 1s steps while two heavy clients saturate still gives
// a light client its per-second share and keeps total allowed records within
// the hub-wide rate.
func TestCSPReportLimiterFairShareSteadyState(t *testing.T) {
	l := newCSPReportLimiter(nil)
	now := time.Unix(1_700_000_000, 0)
	setNow := func() time.Time { return now }
	l.read.nowFunc = setNow
	l.perIP.nowFunc = setNow
	l.recordShare.nowFunc = setNow
	l.recordShared.nowFunc = setNow
	l.global.nowFunc = setNow

	heavy1 := "192.0.2.10:1234"
	heavy2 := "192.0.2.11:1234"
	light := "192.0.2.12:1234"
	primer := "192.0.2.13:1234"

	// Drain all bursts at t=0 so each 1s step exercises steady-state rates only.
	for i := 0; i < cspReportGlobalBurst; i++ {
		l.AllowRecordFor(cspLimiterRequest(heavy1))
		l.AllowRecordFor(cspLimiterRequest(heavy2))
	}
	for i := 0; i < cspReportRecordShareBurst; i++ {
		l.AllowRecordFor(cspLimiterRequest(light))
		l.AllowRecordFor(cspLimiterRequest(primer))
	}

	wantHeavyPerSec := 2*int(cspReportRecordShareRatePerSecond) + int(cspReportSharedRecordRatePerSecond)
	wantLightPerSec := int(cspReportRecordShareRatePerSecond)
	globalRatePerSec := int(cspReportGlobalRatePerSecond)

	for sec := 1; sec <= 5; sec++ {
		now = now.Add(time.Second)

		heavyAllowed := 0
		for i := 0; i < globalRatePerSec*2; i++ {
			if l.AllowRecordFor(cspLimiterRequest(heavy1)) {
				heavyAllowed++
			}
			if l.AllowRecordFor(cspLimiterRequest(heavy2)) {
				heavyAllowed++
			}
		}
		if heavyAllowed != wantHeavyPerSec {
			t.Fatalf("second %d: heavy clients allowed %d, want %d", sec, heavyAllowed, wantHeavyPerSec)
		}

		lightAllowed := 0
		for i := 0; i < wantLightPerSec+3; i++ {
			if l.AllowRecordFor(cspLimiterRequest(light)) {
				lightAllowed++
			}
		}
		if lightAllowed != wantLightPerSec {
			t.Fatalf("second %d: light client allowed %d, want %d", sec, lightAllowed, wantLightPerSec)
		}

		// Extra distinct clients compete for any remaining hub-wide headroom;
		// total allowed in the second must never exceed the global rate.
		extraAllowed := 0
		for i := 0; i < globalRatePerSec; i++ {
			addr := fmt.Sprintf("198.51.100.%d:443", (sec-1)*globalRatePerSec+i+1)
			if l.AllowRecordFor(cspLimiterRequest(addr)) {
				extraAllowed++
			}
		}
		if total := heavyAllowed + lightAllowed + extraAllowed; total > globalRatePerSec {
			t.Fatalf("second %d: total allowed %d exceeds global rate %d/s", sec, total, globalRatePerSec)
		}
	}
}

// TestCSPReportLimiterFairShareKeyRotationAndMemoryBound: rotating across many
// distinct client keys can never exceed the hub-wide record budget, keeps the
// per-client share table within maxEntries, and expires idle entries on cleanup.
func TestCSPReportLimiterFairShareKeyRotationAndMemoryBound(t *testing.T) {
	l := newCSPReportLimiter(nil)
	now := time.Unix(1_700_000_000, 0)
	setNow := func() time.Time { return now }
	l.recordShare.nowFunc = setNow
	l.recordShared.nowFunc = setNow
	l.global.nowFunc = setNow
	const maxTracked = 16
	l.recordShare.maxEntries = maxTracked

	allowed := 0
	for i := 0; i < 300; i++ {
		addr := fmt.Sprintf("198.51.100.%d:5000", (i%254)+1)
		if i >= 254 {
			addr = fmt.Sprintf("203.0.113.%d:5000", (i%254)+1)
		}
		for j := 0; j < 2; j++ {
			if l.AllowRecordFor(cspLimiterRequest(addr)) {
				allowed++
			}
		}
		if got := l.recordShare.Len(); got > maxTracked {
			t.Fatalf("iteration %d: recordShare tracked %d entries, exceeds bound %d", i, got, maxTracked)
		}
	}
	if allowed != cspReportGlobalBurst {
		t.Fatalf("allowed %d records across rotating keys, want exact hub-wide cap %d", allowed, cspReportGlobalBurst)
	}

	// Idle entries expire after maxAge.
	l.recordShare.Cleanup(now.Add(cspReportRecordShareMaxAge + time.Second))
	if got := l.recordShare.Len(); got != 0 {
		t.Fatalf("recordShare still tracks %d entries after expiry cleanup, want 0", got)
	}
}

// TestCSPReportLimiterFairShareTrustedClientKey: untrusted clients cannot spoof
// X-Forwarded-For to mint fresh per-client shares, and IPv6 addresses in the
// same /64 share one record-share bucket.
func TestCSPReportLimiterFairShareTrustedClientKey(t *testing.T) {
	l := newCSPReportLimiter(nil)
	now := time.Unix(1_700_000_000, 0)
	setNow := func() time.Time { return now }
	l.recordShare.nowFunc = setNow
	l.recordShared.nowFunc = setNow
	l.global.nowFunc = setNow

	// Exhaust the shared remainder using one client, then verify a second
	// untrusted client cannot spoof XFF to exceed its per-client share.
	for i := 0; i < cspReportRecordShareBurst+cspReportSharedRecordBurst; i++ {
		if !l.AllowRecordFor(cspLimiterRequest("192.0.2.50:443")) {
			t.Fatalf("primer request %d refused unexpectedly", i+1)
		}
	}
	spoofAllowed := 0
	for i := 0; i < cspReportRecordShareBurst+10; i++ {
		r := cspLimiterRequest("192.0.2.51:443")
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", i+1))
		if l.AllowRecordFor(r) {
			spoofAllowed++
		}
	}
	if spoofAllowed != cspReportRecordShareBurst {
		t.Fatalf("untrusted XFF spoofing allowed %d records, want %d (single client share)",
			spoofAllowed, cspReportRecordShareBurst)
	}

	// IPv6 addresses within one /64 share a single per-client share bucket.
	v6Allowed := 0
	for i := 0; i < cspReportRecordShareBurst+5; i++ {
		r := cspLimiterRequest(fmt.Sprintf("[2001:db8:1:2::%x]:443", i+1))
		if l.AllowRecordFor(r) {
			v6Allowed++
		}
	}
	if v6Allowed != cspReportRecordShareBurst {
		t.Fatalf("IPv6 /64 rotation allowed %d records, want %d", v6Allowed, cspReportRecordShareBurst)
	}

	// An IPv4 client and its IPv4-mapped IPv6 form (::ffff:a.b.c.d) share a
	// single per-client share bucket. Use a fresh limiter with only the shared
	// remainder exhausted so global still has headroom (> 2*share) to catch
	// separate bucketing.
	lMapped := newCSPReportLimiter(nil)
	lMapped.recordShare.nowFunc = setNow
	lMapped.recordShared.nowFunc = setNow
	lMapped.global.nowFunc = setNow
	for i := 0; i < cspReportRecordShareBurst+cspReportSharedRecordBurst; i++ {
		if !lMapped.AllowRecordFor(cspLimiterRequest("192.0.2.50:443")) {
			t.Fatalf("mapped-IPv4 primer request %d refused unexpectedly", i+1)
		}
	}
	mappedAllowed := 0
	for i := 0; i < 2*cspReportRecordShareBurst; i++ {
		addr := "192.0.2.52:443"
		if i%2 == 1 {
			addr = "[::ffff:192.0.2.52]:443"
		}
		if lMapped.AllowRecordFor(cspLimiterRequest(addr)) {
			mappedAllowed++
		}
	}
	if mappedAllowed != cspReportRecordShareBurst {
		t.Fatalf("IPv4 and IPv4-mapped IPv6 allowed %d records, want %d (single client share)",
			mappedAllowed, cspReportRecordShareBurst)
	}
}
