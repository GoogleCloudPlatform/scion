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

package convert

import (
	"fmt"
	"sort"
	"sync"
)

var (
	regMu      sync.RWMutex
	converters = map[string]Converter{}
)

// Register registers a built-in harness converter by its Harness() name.
// Panics if c is nil, has an empty harness/parser version, or duplicates an
// already-registered harness.
func Register(c Converter) {
	if c == nil {
		panic("convert.Register: nil converter")
	}
	h := c.Harness()
	pv := c.ParserVersion()
	if h == "" || pv == "" {
		panic(fmt.Sprintf("convert.Register: harness (%q) and parser version (%q) must be non-empty", h, pv))
	}
	regMu.Lock()
	defer regMu.Unlock()
	if _, exists := converters[h]; exists {
		panic(fmt.Sprintf("convert.Register: duplicate converter for harness %q", h))
	}
	converters[h] = c
}

// RegisterTemporary registers c for harness and returns a cleanup function
// that restores the previous registration (if any). Intended for tests that
// register a temporary fake harness converter without leaking global state.
func RegisterTemporary(c Converter) (cleanup func()) {
	if c == nil {
		panic("convert.RegisterTemporary: nil converter")
	}
	h := c.Harness()
	pv := c.ParserVersion()
	if h == "" || pv == "" {
		panic(fmt.Sprintf("convert.RegisterTemporary: harness (%q) and parser version (%q) must be non-empty", h, pv))
	}
	regMu.Lock()
	prev, hadPrev := converters[h]
	converters[h] = c
	regMu.Unlock()
	return func() {
		regMu.Lock()
		defer regMu.Unlock()
		if hadPrev {
			converters[h] = prev
		} else {
			delete(converters, h)
		}
	}
}

// Lookup returns the registered converter for harness. If parserVersion is
// non-empty, it must match the converter's ParserVersion().
func Lookup(harness, parserVersion string) (Converter, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	c, ok := converters[harness]
	if !ok {
		return nil, false
	}
	if parserVersion != "" && c.ParserVersion() != parserVersion {
		return nil, false
	}
	return c, true
}

// RegisteredHarnesses returns the sorted list of harness names with registered
// converters.
func RegisteredHarnesses() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(converters))
	for h := range converters {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}
