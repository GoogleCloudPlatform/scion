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

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

var (
	regMu sync.RWMutex
	// converters maps harness -> parserVersion -> Converter.
	converters = map[string]map[string]Converter{}
	// defaultByATIF maps harness -> atifSchemaVersion -> default Converter.
	defaultByATIF = map[string]map[string]Converter{}
)

// Register registers a built-in harness converter by its (Harness(), ParserVersion())
// pair and records it as the default converter for (Harness(), ATIFSchemaVersion()).
// Panics if c is nil, has an empty harness/parser version/ATIF schema version,
// or duplicates an already-registered (harness, parserVersion) or
// (harness, atifSchemaVersion) pair.
func Register(c Converter) {
	if c == nil {
		panic("convert.Register: nil converter")
	}
	h := c.Harness()
	pv := c.ParserVersion()
	av := c.ATIFSchemaVersion()
	if h == "" || pv == "" || av == "" {
		panic(fmt.Sprintf("convert.Register: harness (%q), parser version (%q), and ATIF schema version (%q) must be non-empty", h, pv, av))
	}
	regMu.Lock()
	defer regMu.Unlock()
	if converters[h] == nil {
		converters[h] = make(map[string]Converter)
	}
	if _, exists := converters[h][pv]; exists {
		panic(fmt.Sprintf("convert.Register: duplicate converter for harness %q parser_version %q", h, pv))
	}
	if defaultByATIF[h] == nil {
		defaultByATIF[h] = make(map[string]Converter)
	}
	if _, exists := defaultByATIF[h][av]; exists {
		panic(fmt.Sprintf("convert.Register: duplicate converter for harness %q atif_schema_version %q", h, av))
	}
	converters[h][pv] = c
	defaultByATIF[h][av] = c
}

// RegisterTemporary registers c for (harness, parserVersion) and as the
// temporary default for (harness, ATIFSchemaVersion), returning a cleanup
// function that restores the previous registration (if any). Intended for tests
// that register a temporary fake harness converter without leaking global state.
func RegisterTemporary(c Converter) (cleanup func()) {
	if c == nil {
		panic("convert.RegisterTemporary: nil converter")
	}
	h := c.Harness()
	pv := c.ParserVersion()
	av := c.ATIFSchemaVersion()
	if h == "" || pv == "" || av == "" {
		panic(fmt.Sprintf("convert.RegisterTemporary: harness (%q), parser version (%q), and ATIF schema version (%q) must be non-empty", h, pv, av))
	}
	regMu.Lock()
	if converters[h] == nil {
		converters[h] = make(map[string]Converter)
	}
	if defaultByATIF[h] == nil {
		defaultByATIF[h] = make(map[string]Converter)
	}
	prevPV, hadPrevPV := converters[h][pv]
	prevATIF, hadPrevATIF := defaultByATIF[h][av]
	converters[h][pv] = c
	defaultByATIF[h][av] = c
	regMu.Unlock()
	return func() {
		regMu.Lock()
		defer regMu.Unlock()
		if hadPrevPV {
			converters[h][pv] = prevPV
		} else {
			delete(converters[h], pv)
			if len(converters[h]) == 0 {
				delete(converters, h)
			}
		}
		if hadPrevATIF {
			defaultByATIF[h][av] = prevATIF
		} else {
			delete(defaultByATIF[h], av)
			if len(defaultByATIF[h]) == 0 {
				delete(defaultByATIF, h)
			}
		}
	}
}

// Lookup returns the registered converter for harness. If parserVersion is
// non-empty, it returns the exact (harness, parserVersion) converter. If
// parserVersion is empty, it returns the default ATIF-v1.8 converter for
// harness.
func Lookup(harness, parserVersion string) (Converter, bool) {
	regMu.RLock()
	defer regMu.RUnlock()
	if parserVersion != "" {
		byPV, ok := converters[harness]
		if !ok {
			return nil, false
		}
		c, ok := byPV[parserVersion]
		return c, ok
	}
	byATIF, ok := defaultByATIF[harness]
	if !ok {
		return nil, false
	}
	c, ok := byATIF[telemetrycontract.ATIFSchemaVersionV18]
	return c, ok
}

// LookupForATIFVersion returns the default registered converter for
// (harness, atifSchemaVersion). An empty atifSchemaVersion defaults to
// telemetrycontract.ATIFSchemaVersionV18.
func LookupForATIFVersion(harness, atifSchemaVersion string) (Converter, bool) {
	if atifSchemaVersion == "" {
		atifSchemaVersion = telemetrycontract.ATIFSchemaVersionV18
	}
	regMu.RLock()
	defer regMu.RUnlock()
	byATIF, ok := defaultByATIF[harness]
	if !ok {
		return nil, false
	}
	c, ok := byATIF[atifSchemaVersion]
	return c, ok
}

// SupportedParserVersionsForATIF returns a map of harness -> sorted slice of
// registered parser_version strings whose ATIFSchemaVersion() equals
// atifSchemaVersion. An empty atifSchemaVersion defaults to
// telemetrycontract.ATIFSchemaVersionV18.
func SupportedParserVersionsForATIF(atifSchemaVersion string) map[string][]string {
	if atifSchemaVersion == "" {
		atifSchemaVersion = telemetrycontract.ATIFSchemaVersionV18
	}
	regMu.RLock()
	defer regMu.RUnlock()
	out := make(map[string][]string)
	for h, byPV := range converters {
		var pvs []string
		for pv, c := range byPV {
			if c.ATIFSchemaVersion() == atifSchemaVersion {
				pvs = append(pvs, pv)
			}
		}
		if len(pvs) > 0 {
			sort.Strings(pvs)
			out[h] = pvs
		}
	}
	return out
}

// RegisteredHarnesses returns the sorted list of harness names with registered
// converters.
func RegisteredHarnesses() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(converters))
	for h, byPV := range converters {
		if len(byPV) > 0 {
			out = append(out, h)
		}
	}
	sort.Strings(out)
	return out
}
