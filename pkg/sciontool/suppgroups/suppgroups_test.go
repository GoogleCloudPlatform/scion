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

package suppgroups

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
)

func withGranted(t *testing.T, granted []int, err error) {
	t.Helper()
	prev := getgroups
	getgroups = func() ([]int, error) { return granted, err }
	t.Cleanup(func() { getgroups = prev })
}

func TestFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		env     string
		granted []int
		want    []uint32
	}{
		{"unset keeps today's empty set", "", []int{0, 1500}, nil},
		{"granted gid is kept", "1500", []int{0, 1500}, []uint32{1500}},
		// The env var alone is not trusted: a gid the runtime did not grant
		// with --group-add (for example set via template or user env) is dropped.
		{"gid in env but not granted is dropped", "1500,2000", []int{0, 1500}, []uint32{1500}},
		{"nothing granted", "2000", []int{0, 10}, nil},
		{"zero is never kept even if granted", "0,1500", []int{0, 1500}, []uint32{1500}},
		{"malformed entries ignored, order kept, no duplicates", "x, 1600 ,1500,1600,-1,", []int{1500, 1600}, []uint32{1600, 1500}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvVar, tt.env)
			withGranted(t, tt.granted, nil)
			assert.Equal(t, tt.want, FromEnv())
		})
	}
}

func TestFromEnv_GetgroupsError(t *testing.T) {
	t.Setenv(EnvVar, "1500")
	withGranted(t, nil, errors.New("boom"))
	assert.Nil(t, FromEnv())
}

func TestCredential(t *testing.T) {
	t.Run("granted groups kept", func(t *testing.T) {
		t.Setenv(EnvVar, "1500,2000")
		withGranted(t, []int{0, 1500}, nil)
		c := Credential(1000, 1001)
		assert.Equal(t, uint32(1000), c.Uid)
		assert.Equal(t, uint32(1001), c.Gid)
		assert.Equal(t, []uint32{1500}, c.Groups)
		assert.False(t, c.NoSetGroups)
	})
	t.Run("no groups gives a non-nil empty slice", func(t *testing.T) {
		t.Setenv(EnvVar, "")
		withGranted(t, []int{0, 1500}, nil)
		c := Credential(1000, 1001)
		assert.NotNil(t, c.Groups)
		assert.Empty(t, c.Groups)
	})
	t.Run("ungranted env value dropped", func(t *testing.T) {
		t.Setenv(EnvVar, "27")
		withGranted(t, []int{0}, nil)
		assert.Empty(t, Credential(1000, 1001).Groups)
	})
}

func TestShouldDropPrivileges(t *testing.T) {
	tests := []struct {
		name     string
		uid, gid int
		want     bool
	}{
		{name: "both positive", uid: 1000, gid: 1000, want: true},
		{name: "min positive boundary", uid: 1, gid: 1, want: true},
		{name: "both zero", uid: 0, gid: 0, want: false},
		{name: "uid zero", uid: 0, gid: 1000, want: false},
		{name: "gid zero", uid: 1000, gid: 0, want: false},
		{name: "uid negative", uid: -1, gid: 1000, want: false},
		{name: "gid negative", uid: 1000, gid: -1, want: false},
		{name: "both negative", uid: -1, gid: -1, want: false},
		{name: "uid negative gid zero", uid: -1, gid: 0, want: false},
		{name: "uid zero gid negative", uid: 0, gid: -1, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ShouldDropPrivileges(tt.uid, tt.gid))
		})
	}
}
