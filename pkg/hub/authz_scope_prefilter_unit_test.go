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
	"context"
	"sync"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBindingsForProject_SliceIsolationAndRace verifies concurrent
// BindingsForProject calls are race-free and returned slices are clipped so
// caller appends cannot mutate cached memo backing arrays.
func TestBindingsForProject_SliceIsolationAndRace(t *testing.T) {
	bs := []*store.RoleBinding{
		{ID: "s", ScopeType: ScopeTypeSystem},
		{ID: "a", ScopeType: ScopeTypeProject, ScopeID: "p1"},
		{ID: "b", ScopeType: ScopeTypeProject, ScopeID: "p2"},
	}
	m := &authzInputMemo{principals: map[principalKey]*memoEntry{}}
	e := &memoEntry{bindings: bs, bindingsOK: true}
	mk := func() *principalInputs {
		return &principalInputs{
			ctx:              context.Background(),
			memo:             m,
			principalsLoaded: true,
			bindingsLoaded:   true,
			bindingsVal:      bs,
			bindingsEntry:    e,
		}
	}

	var wg sync.WaitGroup
	targets := []string{"p1", "p2", "", "p9"}
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out, err := mk().BindingsForProject(targets[i%len(targets)])
			assert.NoError(t, err)
			assert.Equal(t, len(out), cap(out), "returned slice must be clipped")
			_ = append(out, &store.RoleBinding{ID: "evil", ScopeType: ScopeTypeSystem})
		}(i)
	}
	wg.Wait()

	out, err := mk().BindingsForProject("p1")
	require.NoError(t, err)
	assert.Equal(t, len(out), cap(out))
	for _, b := range out {
		assert.NotEqual(t, "evil", b.ID, "caller append must not leak into cached memo slice")
	}

	// Done ctx must return unfiltered slice cleanly without panicking.
	doneCtx, cancel := context.WithCancel(context.Background())
	cancel()
	h := mk()
	h.ctx = doneCtx
	outDone, err := h.BindingsForProject("p1")
	require.NoError(t, err)
	assert.Len(t, outDone, len(bs))
}
