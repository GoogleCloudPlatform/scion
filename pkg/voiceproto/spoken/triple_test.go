// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package spoken

import (
	"context"
	"errors"
	"testing"
)

type fakeAuthority struct {
	t   Triple
	err error
}

func (f *fakeAuthority) ReadTriple(context.Context, string) (Triple, error) { return f.t, f.err }

func TestEffectiveMode(t *testing.T) {
	f, tr := false, true
	cases := []struct {
		name   string
		pref   *bool
		forced bool
		want   Mode
	}{
		{"absent is on", nil, false, ModeOn},
		{"explicit on", &tr, false, ModeOn},
		{"explicit off", &f, false, ModeOff},
		{"off under hub restriction stays on", &f, true, ModeOn},
		{"absent under restriction", nil, true, ModeOn},
	}
	for _, tc := range cases {
		if got := EffectiveMode(tc.pref, tc.forced); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestRecheck(t *testing.T) {
	bound := Triple{Mode: ModeOff, PrefRev: 3, PolicyRev: 5}
	ctx := context.Background()
	if err := Recheck(ctx, &fakeAuthority{t: bound}, "u", bound); err != nil {
		t.Fatalf("same triple: %v", err)
	}
	for name, cur := range map[string]Triple{
		"pref rev bumped (changed and changed back)": {Mode: ModeOff, PrefRev: 4, PolicyRev: 5},
		"policy rev bumped":                          {Mode: ModeOff, PrefRev: 3, PolicyRev: 6},
		"mode flipped":                               {Mode: ModeOn, PrefRev: 3, PolicyRev: 5},
	} {
		if err := Recheck(ctx, &fakeAuthority{t: cur}, "u", bound); !errors.Is(err, ErrTripleChanged) {
			t.Errorf("%s: err=%v", name, err)
		}
	}
	if err := Recheck(ctx, &fakeAuthority{err: errors.New("db")}, "u", bound); !errors.Is(err, ErrAuthorityUnknown) {
		t.Errorf("read error: %v", err)
	}
	if err := Recheck(ctx, &fakeAuthority{}, "u", bound); !errors.Is(err, ErrAuthorityUnknown) {
		t.Errorf("zero triple must be unverified: %v", err)
	}
	if err := Recheck(ctx, nil, "u", bound); !errors.Is(err, ErrAuthorityUnknown) {
		t.Errorf("nil authority: %v", err)
	}
}
