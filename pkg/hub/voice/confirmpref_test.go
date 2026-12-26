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

package voice

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestDecodeConfirmPref(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr bool
		set     bool
		val     *bool
	}{
		{"true", `true`, false, true, ptrBool(true)},
		{"false", `false`, false, true, ptrBool(false)},
		{"null resets", `null`, false, true, nil},
		{"string rejected", `"off"`, true, false, nil},
		{"number rejected", `0`, true, false, nil},
		{"object rejected", `{}`, true, false, nil},
		{"empty rejected", ``, true, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var p ConfirmPrefPatch
			err := p.DecodeValue(json.RawMessage(tc.raw))
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if p.ValueSet != tc.set || (p.Value == nil) != (tc.val == nil) || (p.Value != nil && *p.Value != *tc.val) {
				t.Fatalf("got %+v", p)
			}
		})
	}
}

func TestConfirmPrefValidate(t *testing.T) {
	off := ptrBool(false)
	on := ptrBool(true)
	rev := func(n int64) *int64 { return &n }
	cases := []struct {
		name  string
		p     ConfirmPrefPatch
		cur   int64
		live  bool
		wantE error
	}{
		{"on with revision", ConfirmPrefPatch{ValueSet: true, Value: on, ExpectedRevision: rev(3)}, 3, true, nil},
		{"reset with revision", ConfirmPrefPatch{ValueSet: true, ExpectedRevision: rev(3)}, 3, true, nil},
		{"missing revision", ConfirmPrefPatch{ValueSet: true, Value: on}, 3, true, ErrConfirmPrefRevisionRequired},
		{"stale revision", ConfirmPrefPatch{ValueSet: true, Value: on, ExpectedRevision: rev(2)}, 3, true, ErrConfirmPrefRevisionConflict},
		{"off without ack", ConfirmPrefPatch{ValueSet: true, Value: off, ExpectedRevision: rev(3)}, 3, true, ErrConfirmPrefAckRequired},
		{"off with wrong ack", ConfirmPrefPatch{ValueSet: true, Value: off, ExpectedRevision: rev(3), OptOutAck: "x"}, 3, true, ErrConfirmPrefAckRequired},
		{"off with ack", ConfirmPrefPatch{ValueSet: true, Value: off, ExpectedRevision: rev(3), OptOutAck: OptOutAckToken}, 3, true, nil},
		{"live disabled", ConfirmPrefPatch{ValueSet: true, Value: on, ExpectedRevision: rev(3)}, 3, false, ErrConfirmPrefLiveDisabled},
		{"ack alone is not a write", ConfirmPrefPatch{OptOutAck: OptOutAckToken}, 3, true, ErrConfirmPrefAckWithoutValue},
		{"no fields", ConfirmPrefPatch{}, 3, true, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.p.Validate(tc.cur, tc.live)
			if !errors.Is(err, tc.wantE) {
				t.Fatalf("err=%v want=%v", err, tc.wantE)
			}
		})
	}
}

func TestDeniedWriteAuditLimiter(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewDeniedWriteAuditLimiter(2, time.Minute, 5, 8)
	l.now = func() time.Time { return now }
	// per actor+target cap
	first, second, third := l.Allow("a", "t"), l.Allow("a", "t"), l.Allow("a", "t")
	if !first || !second || third {
		t.Fatal("per-pair cap of 2 not enforced")
	}
	// window rolls
	now = now.Add(61 * time.Second)
	if !l.Allow("a", "t") {
		t.Fatal("window did not roll")
	}
	// global ceiling across many targets (5 per window)
	l = NewDeniedWriteAuditLimiter(2, time.Minute, 5, 8)
	l.now = func() time.Time { return now }
	allowed := 0
	for i := 0; i < 100; i++ {
		if l.Allow("a", fmt.Sprintf("t%d", i)) {
			allowed++
		}
	}
	if allowed != 5 {
		t.Fatalf("global ceiling allowed=%d want 5", allowed)
	}
	// bounded memory
	if n := l.tracked(); n > 8 {
		t.Fatalf("tracked=%d exceeds bound 8", n)
	}
}

func ptrBool(b bool) *bool { return &b }
