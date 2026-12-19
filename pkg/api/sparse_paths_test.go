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

package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateSparsePath(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{in: "services/api", want: "services/api"},
		{in: "services/api/", want: "services/api"},
		{in: "services/api///", want: "services/api"},
		{in: "pkg/foo/bar", want: "pkg/foo/bar"},
		{in: "docs", want: "docs"},
		{in: ".github/workflows", want: ".github/workflows"},
		{in: "src/my-service_v1.2+beta", want: "src/my-service_v1.2+beta"},
		{in: "docs/my dir/sub", want: "docs/my dir/sub"},
	}
	for _, tt := range valid {
		t.Run("valid/"+tt.in, func(t *testing.T) {
			got, err := ValidateSparsePath(tt.in)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			// Normalized output must itself remain valid (idempotent round-trip).
			got2, err := ValidateSparsePath(got)
			require.NoError(t, err)
			assert.Equal(t, got, got2)
		})
	}

	invalid := []struct {
		name string
		in   string
	}{
		{name: "empty", in: ""},
		{name: "spaces only", in: "   "},
		{name: "leading space", in: " services/api"},
		{name: "trailing space", in: "services/api "},
		{name: "space before trailing slash", in: "services/api /"},
		{name: "nbsp before trailing slash", in: "services/api\u00a0/"},
		{name: "segment leading space", in: "services/ api"},
		{name: "segment trailing space", in: "services/api /sub"},
		{name: "leading dash flag", in: "-foo"},
		{name: "double dash flag", in: "--no-cone"},
		{name: "leading slash", in: "/abs"},
		{name: "root slash", in: "/"},
		{name: "dot", in: "."},
		{name: "dot slash", in: "./services"},
		{name: "mid dot", in: "services/./api"},
		{name: "dotdot", in: ".."},
		{name: "leading traversal", in: "../escape"},
		{name: "mid traversal", in: "a/../../b"},
		{name: "trailing traversal", in: "services/.."},
		{name: "double slash", in: "services//api"},
		{name: "backslash", in: `services\api`},
		{name: "null byte", in: "services/api\x00"},
		{name: "newline", in: "services/api\nfoo"},
		{name: "carriage return", in: "services/api\rfoo"},
		{name: "tab", in: "services\tapi"},
		{name: "del control", in: "services/api\x7f"},
		{name: "glob star", in: "services/*"},
		{name: "glob question", in: "services/a?b"},
		{name: "glob lbracket", in: "services/[ab]"},
		{name: "glob rbracket", in: "services/a]"},
		{name: "dotgit root", in: ".git"},
		{name: "dotgit subpath", in: ".git/hooks"},
		{name: "dotgit nested", in: "services/.git"},
		{name: "dotgit uppercase", in: "services/.GIT/config"},
		{name: "invalid utf8", in: "services/\xff\xfe"},
		{name: "too long", in: strings.Repeat("a", MaxSparsePathLen+1)},
	}
	for _, tt := range invalid {
		t.Run("invalid/"+tt.name, func(t *testing.T) {
			got, err := ValidateSparsePath(tt.in)
			assert.Error(t, err, "expected error for %q, got %q", tt.in, got)
		})
	}
}

func TestNormalizeSparsePaths(t *testing.T) {
	got, err := NormalizeSparsePaths(nil)
	require.NoError(t, err)
	assert.Nil(t, got)

	got, err = NormalizeSparsePaths([]string{})
	require.NoError(t, err)
	assert.Nil(t, got)

	got, err = NormalizeSparsePaths([]string{"services/api/", "pkg/foo/bar", "services/api", "services/api///"})
	require.NoError(t, err)
	assert.Equal(t, []string{"services/api", "pkg/foo/bar"}, got)

	_, err = NormalizeSparsePaths([]string{"services/api", "../escape"})
	assert.Error(t, err)

	tooMany := make([]string, MaxSparsePaths+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("dir-%d", i)
	}
	_, err = NormalizeSparsePaths(tooMany)
	assert.Error(t, err)
}

func TestSparsePathsEnvRoundTrip(t *testing.T) {
	enc, err := EncodeSparsePathsEnv(nil)
	require.NoError(t, err)
	assert.Equal(t, "", enc)

	parsed, err := ParseSparsePathsEnv("")
	require.NoError(t, err)
	assert.Nil(t, parsed)

	enc, err = EncodeSparsePathsEnv([]string{"services/api/", "pkg/foo", "services/api"})
	require.NoError(t, err)
	assert.Equal(t, `["services/api","pkg/foo"]`, enc)

	parsed, err = ParseSparsePathsEnv(enc)
	require.NoError(t, err)
	assert.Equal(t, []string{"services/api", "pkg/foo"}, parsed)

	_, err = ParseSparsePathsEnv("not-json")
	assert.Error(t, err)

	_, err = ParseSparsePathsEnv(`["-flag"]`)
	assert.Error(t, err)

	_, err = ParseSparsePathsEnv(`["../escape"]`)
	assert.Error(t, err)
}

func TestScionConfig_SparsePathsJSONRoundTrip(t *testing.T) {
	in := ScionConfig{SparsePaths: []string{"services/api", "pkg/core"}}
	b, err := json.Marshal(in)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"sparse_paths":["services/api","pkg/core"]`)

	var out ScionConfig
	require.NoError(t, json.Unmarshal(b, &out))
	assert.Equal(t, []string{"services/api", "pkg/core"}, out.SparsePaths)

	emptyB, err := json.Marshal(ScionConfig{})
	require.NoError(t, err)
	assert.NotContains(t, string(emptyB), "sparse_paths")
}
