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

package pricing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// plainNonNegativeDecimalPattern enforces the documented public decimal
// contract (plain base-10 digits with optional fractional part; no sign,
// exponent, leading/trailing dot, or whitespace) shared by import and row CRUD.
var plainNonNegativeDecimalPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

const (
	// ConfigFormat is the required top-level "format" identifier for portable
	// Scion pricing configuration documents.
	ConfigFormat = "scion.pricing-config"

	// ConfigVersion is the current supported schema version for portable
	// pricing configuration documents.
	ConfigVersion = 1

	// MaxConfigDocumentBytes caps the raw JSON size of a portable pricing
	// configuration document (2 MiB).
	MaxConfigDocumentBytes = 2 << 20

	// MaxConfigOverrides caps the number of override entries in one document.
	MaxConfigOverrides = 2000

	// MaxConfigAliases caps the number of alias entries in one document.
	MaxConfigAliases = 2000

	// MaxConfigNestingDepth caps JSON container nesting depth in one document
	// (v1 requires depth <= 4 outside source).
	MaxConfigNestingDepth = 16

	// MaxConfigTokens caps the total number of JSON tokens in one document.
	MaxConfigTokens = 100000

	// MaxConfigStringBytes caps the decoded byte length of any single JSON
	// string or object key in one document.
	MaxConfigStringBytes = 4096

	// MaxConfigProblems caps the number of validation problems reported for
	// one document (plus at most one truncation summary entry). Together with
	// MaxConfigProblemLocationBytes and MaxConfigProblemMessageBytes, this
	// guarantees serialized validation-error JSON bodies remain well under the
	// 1 MiB hubclient error read cap even for adversarial inputs.
	MaxConfigProblems             = 100
	MaxConfigProblemLocationBytes = 256
	MaxConfigProblemMessageBytes  = 512

	// Field length bounds shared by portable config import and Hub CRUD handlers.
	MaxConfigDecimalFieldLen = 64
	MaxConfigModelKeyLen     = 256
	MaxConfigProviderLen     = 128
	MaxConfigNotesLen        = 2000
)

// parseLimits centralizes every resource bound enforced by the single
// bounded-parse choke point before typed decoding.
type parseLimits struct {
	MaxBodyBytes    int
	MaxNestingDepth int
	MaxTokens       int
	MaxStringBytes  int
	MaxOverrides    int
	MaxAliases      int
	MaxProblems     int
}

var defaultConfigParseLimits = parseLimits{
	MaxBodyBytes:    MaxConfigDocumentBytes,
	MaxNestingDepth: MaxConfigNestingDepth,
	MaxTokens:       MaxConfigTokens,
	MaxStringBytes:  MaxConfigStringBytes,
	MaxOverrides:    MaxConfigOverrides,
	MaxAliases:      MaxConfigAliases,
	MaxProblems:     MaxConfigProblems,
}

// ErrConfigDocumentTooLarge is returned when a raw pricing configuration
// document exceeds MaxConfigDocumentBytes.
var ErrConfigDocumentTooLarge = errors.New("pricing config document exceeds maximum size")

// ConfigSource is optional read-only provenance metadata emitted on export
// and ignored on import.
type ConfigSource struct {
	HubRevision int64  `json:"hub_revision"`
	ExportedAt  string `json:"exported_at"`
	ConfigValid *bool  `json:"config_valid,omitempty"`
	ConfigError string `json:"config_error,omitempty"`
}

// ConfigOverride represents one user-authored operator pricing override in the
// portable v1 format. It carries no database IDs, timestamps, or actor metadata.
type ConfigOverride struct {
	ModelKey                   string  `json:"model_key"`
	Provider                   string  `json:"provider"`
	ServiceTier                string  `json:"service_tier,omitempty"`
	ContextTierThresholdTokens int64   `json:"context_tier_threshold_tokens"`
	EffectiveFrom              string  `json:"effective_from"`
	EffectiveTo                *string `json:"effective_to,omitempty"`
	InputPer1M                 string  `json:"input_per_1m"`
	OutputPer1M                string  `json:"output_per_1m"`
	CacheReadPer1M             *string `json:"cache_read_per_1m,omitempty"`
	CacheWrite5mPer1M          *string `json:"cache_write_5m_per_1m,omitempty"`
	CacheWrite1hPer1M          *string `json:"cache_write_1h_per_1m,omitempty"`
	SpeedMultiplier            *string `json:"speed_multiplier,omitempty"`
	Priority                   *int    `json:"priority,omitempty"`
	PricingSource              string  `json:"pricing_source,omitempty"`
	Notes                      string  `json:"notes,omitempty"`
}

// ConfigAlias represents one user-authored operator model alias in the
// portable v1 format. It carries no database IDs, timestamps, or actor metadata.
type ConfigAlias struct {
	Alias    string `json:"alias"`
	ModelKey string `json:"model_key"`
	Notes    string `json:"notes,omitempty"`
}

// ConfigDocument is the portable JSON v1 representation of Hub operator
// pricing configuration (overrides and aliases).
type ConfigDocument struct {
	Format    string           `json:"format"`
	Version   int              `json:"version"`
	Source    *ConfigSource    `json:"source,omitempty"`
	Overrides []ConfigOverride `json:"overrides"`
	Aliases   []ConfigAlias    `json:"aliases"`
}

// ConfigProblem describes a single validation issue at a JSON Pointer
// (RFC 6901) location inside a ConfigDocument.
type ConfigProblem struct {
	Location string `json:"location"`
	Message  string `json:"message"`
}

// ConfigValidationError aggregates one or more ConfigProblems produced while
// parsing or validating a portable pricing configuration document.
type ConfigValidationError struct {
	Problems []ConfigProblem
}

func (e *ConfigValidationError) Error() string {
	if len(e.Problems) == 0 {
		return "pricing config validation failed"
	}
	if len(e.Problems) == 1 {
		p := e.Problems[0]
		if p.Location == "" {
			return p.Message
		}
		return fmt.Sprintf("%s: %s", p.Location, p.Message)
	}
	first := e.Problems[0]
	if first.Location == "" {
		return fmt.Sprintf("%s (and %d more problem(s))", first.Message, len(e.Problems)-1)
	}
	return fmt.Sprintf("%s: %s (and %d more problem(s))", first.Location, first.Message, len(e.Problems)-1)
}

// CanonicalOverride is a validated, canonicalized override ready for storage
// or resolver construction.
type CanonicalOverride struct {
	ModelKey                   string
	Provider                   string
	ServiceTier                string
	ContextTierThresholdTokens int64
	EffectiveFrom              time.Time
	EffectiveTo                *time.Time
	InputPer1M                 string
	OutputPer1M                string
	CacheReadPer1M             *string
	CacheWrite5mPer1M          *string
	CacheWrite1hPer1M          *string
	SpeedMultiplier            *string
	Priority                   int
	PricingSource              string
	Notes                      string
}

// ToPriceRow converts a CanonicalOverride to a PriceRow for Resolver construction.
func (o CanonicalOverride) ToPriceRow() PriceRow {
	var effTo *string
	if o.EffectiveTo != nil {
		s := o.EffectiveTo.UTC().Format(time.RFC3339)
		effTo = &s
	}
	return PriceRow{
		ModelKey:                   o.ModelKey,
		Provider:                   o.Provider,
		ServiceTier:                o.ServiceTier,
		ContextTierThresholdTokens: o.ContextTierThresholdTokens,
		EffectiveFrom:              o.EffectiveFrom.UTC().Format(time.RFC3339),
		EffectiveTo:                effTo,
		InputPer1M:                 o.InputPer1M,
		OutputPer1M:                o.OutputPer1M,
		CacheReadPer1M:             o.CacheReadPer1M,
		CacheWrite5mPer1M:          o.CacheWrite5mPer1M,
		CacheWrite1hPer1M:          o.CacheWrite1hPer1M,
		SpeedMultiplier:            o.SpeedMultiplier,
		PricingSource:              o.PricingSource,
		Priority:                   o.Priority,
	}
}

// CanonicalConfig is the fully validated, canonicalized result of parsing and
// validating a portable ConfigDocument.
type CanonicalConfig struct {
	Overrides []CanonicalOverride
	Aliases   []ConfigAlias
}

// HasDisallowedControlOrFormatRune reports whether s contains any Unicode
// control character (Cc, including ESC, NUL, CR, LF, TAB, C1), format
// character (Cf, including bidi overrides like U+202E and zero-width
// characters like U+200B), or Unicode line/paragraph separator (U+2028,
// U+2029). Shared by portable config import and Hub CRUD.
func HasDisallowedControlOrFormatRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

// HasDisallowedNoteRune reports whether a notes string contains any disallowed
// control character (all Unicode control characters except '\n' and '\t'),
// any Unicode format character (Cf, such as bidi overrides or zero-width
// characters), or Unicode line/paragraph separators (U+2028, U+2029). Shared
// by portable config import and Hub CRUD.
func HasDisallowedNoteRune(s string) bool {
	for _, r := range s {
		if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}
func joinJSONPointer(base, token string) string {
	escaped := strings.ReplaceAll(strings.ReplaceAll(token, "~", "~0"), "/", "~1")
	return base + "/" + escaped
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}

func capProblems(problems []ConfigProblem, maxProblems int) []ConfigProblem {
	if len(problems) == 0 {
		return problems
	}
	limit := len(problems)
	truncated := 0
	if maxProblems > 0 && len(problems) > maxProblems {
		limit = maxProblems
		truncated = len(problems) - maxProblems
	}
	outLen := limit
	if truncated > 0 {
		outLen++
	}
	out := make([]ConfigProblem, outLen)
	for i := 0; i < limit; i++ {
		out[i] = ConfigProblem{
			Location: truncateUTF8(problems[i].Location, MaxConfigProblemLocationBytes),
			Message:  truncateUTF8(problems[i].Message, MaxConfigProblemMessageBytes),
		}
	}
	if truncated > 0 {
		out[limit] = ConfigProblem{
			Location: "",
			Message:  fmt.Sprintf("%d additional problem(s) omitted (limit of %d reached)", truncated, maxProblems),
		}
	}
	return out
}

type precheckFrame struct {
	isObject  bool
	seen      map[string]struct{}
	expectKey bool
	curKey    string
	arrCount  int
}

// buildStackPointer constructs an RFC 6901 JSON Pointer lazily from the active
// container stack only when reporting a problem, avoiding per-frame string
// allocation during token scanning.
func buildStackPointer(stack []precheckFrame, leafKey string) string {
	var b strings.Builder
	for i := range stack {
		f := &stack[i]
		if f.isObject {
			if !f.expectKey && f.curKey != "" {
				b.WriteByte('/')
				b.WriteString(strings.ReplaceAll(strings.ReplaceAll(f.curKey, "~", "~0"), "/", "~1"))
			}
		} else if f.arrCount > 0 {
			b.WriteByte('/')
			b.WriteString(strconv.Itoa(f.arrCount - 1))
		}
	}
	if leafKey != "" {
		b.WriteByte('/')
		b.WriteString(strings.ReplaceAll(strings.ReplaceAll(leafKey, "~", "~0"), "/", "~1"))
	}
	return b.String()
}

// precheckBoundedJSON is the single bounded-parse streaming pre-pass enforced
// before any typed JSON decode. It bounds nesting depth, token count, string
// and key lengths, top-level entry counts, duplicate keys (everywhere
// including source), syntax/trailing tokens, and problem list size.
func precheckBoundedJSON(trimmed []byte, lim parseLimits) []ConfigProblem {
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	stack := make([]precheckFrame, 0, lim.MaxNestingDepth)
	var problems []ConfigProblem
	tokens := 0
	rootDone := false

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return []ConfigProblem{{Location: "", Message: "invalid JSON syntax"}}
		}
		if rootDone {
			return []ConfigProblem{{Location: "", Message: "unexpected trailing data after JSON document"}}
		}

		tokens++
		if tokens > lim.MaxTokens {
			return []ConfigProblem{{
				Location: buildStackPointer(stack, ""),
				Message:  fmt.Sprintf("document exceeds maximum JSON token count of %d", lim.MaxTokens),
			}}
		}

		// Handle closing delimiters first.
		if d, ok := tok.(json.Delim); ok && (d == '}' || d == ']') {
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				rootDone = true
			} else {
				parent := &stack[len(stack)-1]
				if parent.isObject {
					parent.expectKey = true
				}
			}
			continue
		}

		// Inside an object expecting a key name.
		if len(stack) > 0 && stack[len(stack)-1].isObject && stack[len(stack)-1].expectKey {
			key, ok := tok.(string)
			if !ok {
				return []ConfigProblem{{Location: buildStackPointer(stack, ""), Message: "invalid JSON object key"}}
			}
			if len(key) > lim.MaxStringBytes {
				return []ConfigProblem{{
					Location: buildStackPointer(stack, ""),
					Message:  fmt.Sprintf("JSON object key exceeds maximum length of %d bytes", lim.MaxStringBytes),
				}}
			}
			top := &stack[len(stack)-1]
			if _, dup := top.seen[key]; dup {
				if len(problems) >= lim.MaxProblems {
					problems = append(problems, ConfigProblem{
						Location: "",
						Message:  fmt.Sprintf("additional problems omitted (limit of %d reached)", lim.MaxProblems),
					})
					return problems
				}
				problems = append(problems, ConfigProblem{
					Location: buildStackPointer(stack, key),
					Message:  fmt.Sprintf("duplicate key %q", key),
				})
			} else {
				top.seen[key] = struct{}{}
			}
			top.curKey = key
			top.expectKey = false
			continue
		}

		// Reading a value (at root, as an object property value, or as an array element).
		if len(stack) > 0 && !stack[len(stack)-1].isObject {
			parent := &stack[len(stack)-1]
			parent.arrCount++
			if len(stack) == 2 && stack[0].isObject {
				if stack[0].curKey == "overrides" && parent.arrCount > lim.MaxOverrides {
					return []ConfigProblem{{
						Location: "/overrides",
						Message:  fmt.Sprintf("overrides count exceeds maximum of %d", lim.MaxOverrides),
					}}
				}
				if stack[0].curKey == "aliases" && parent.arrCount > lim.MaxAliases {
					return []ConfigProblem{{
						Location: "/aliases",
						Message:  fmt.Sprintf("aliases count exceeds maximum of %d", lim.MaxAliases),
					}}
				}
			}
		}

		if s, ok := tok.(string); ok && len(s) > lim.MaxStringBytes {
			return []ConfigProblem{{
				Location: buildStackPointer(stack, ""),
				Message:  fmt.Sprintf("JSON string value exceeds maximum length of %d bytes", lim.MaxStringBytes),
			}}
		}

		if d, ok := tok.(json.Delim); ok {
			if len(stack) >= lim.MaxNestingDepth {
				return []ConfigProblem{{
					Location: buildStackPointer(stack, ""),
					Message:  fmt.Sprintf("maximum JSON nesting depth of %d exceeded", lim.MaxNestingDepth),
				}}
			}
			switch d {
			case '{':
				stack = append(stack, precheckFrame{
					isObject:  true,
					seen:      make(map[string]struct{}),
					expectKey: true,
				})
			case '[':
				stack = append(stack, precheckFrame{
					isObject: false,
				})
			}
			continue
		}

		// Primitive value finished.
		if len(stack) == 0 {
			rootDone = true
		} else if stack[len(stack)-1].isObject {
			stack[len(stack)-1].expectKey = true
		}
	}

	return problems
}

var allowedTopLevelKeys = map[string]struct{}{
	"format":    {},
	"version":   {},
	"source":    {},
	"overrides": {},
	"aliases":   {},
}

var allowedOverrideKeys = map[string]struct{}{
	"model_key":                     {},
	"provider":                      {},
	"service_tier":                  {},
	"context_tier_threshold_tokens": {},
	"effective_from":                {},
	"effective_to":                  {},
	"input_per_1m":                  {},
	"output_per_1m":                 {},
	"cache_read_per_1m":             {},
	"cache_write_5m_per_1m":         {},
	"cache_write_1h_per_1m":         {},
	"speed_multiplier":              {},
	"priority":                      {},
	"pricing_source":                {},
	"notes":                         {},
}

var allowedAliasKeys = map[string]struct{}{
	"alias":     {},
	"model_key": {},
	"notes":     {},
}

func sortedMapKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func decodeStrictString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", false
	}
	return s, true
}

func decodeStrictOptionalString(raw json.RawMessage) (*string, bool) {
	if isJSONNull(raw) {
		return nil, true
	}
	s, ok := decodeStrictString(raw)
	if !ok {
		return nil, false
	}
	return &s, true
}

func decodeStrictInt64(raw json.RawMessage) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	// Reject strings, booleans, null, floats, arrays, objects.
	if trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9') {
		return 0, false
	}
	v, err := strconv.ParseInt(string(trimmed), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func decodeStrictOptionalInt(raw json.RawMessage) (*int, bool) {
	if isJSONNull(raw) {
		return nil, true
	}
	v64, ok := decodeStrictInt64(raw)
	if !ok {
		return nil, false
	}
	v := int(v64)
	if int64(v) != v64 {
		return nil, false
	}
	return &v, true
}

// ParseConfigDocument strictly decodes a portable pricing configuration JSON
// document, enforcing MaxConfigDocumentBytes, rejecting UTF-8 BOMs, duplicate
// keys, unknown fields, type mismatches (with RFC 6901 JSON Pointer locations
// and neutral messages), trailing tokens, unsupported format/version, and entry
// count limits, while discarding the read-only source block.
func ParseConfigDocument(data []byte) (*ConfigDocument, error) {
	return parseConfigDocumentWithLimits(data, defaultConfigParseLimits)
}

func parseConfigDocumentWithLimits(data []byte, lim parseLimits) (*ConfigDocument, error) {
	if len(data) > lim.MaxBodyBytes {
		return nil, fmt.Errorf("%w (%d bytes > limit %d bytes)", ErrConfigDocumentTooLarge, len(data), lim.MaxBodyBytes)
	}
	if bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}) {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "UTF-8 byte order mark (BOM) is not allowed"}},
		}
	}
	if !utf8.Valid(data) {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "document must be valid UTF-8"}},
		}
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "document is empty"}},
		}
	}
	if trimmed[0] != '{' {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "document must be a JSON object"}},
		}
	}

	if preProblems := precheckBoundedJSON(trimmed, lim); len(preProblems) > 0 {
		return nil, &ConfigValidationError{Problems: capProblems(preProblems, lim.MaxProblems)}
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "invalid JSON syntax"}},
		}
	}

	var problems []ConfigProblem

	// Reject unknown top-level keys with exact JSON Pointer locations.
	for _, k := range sortedMapKeys(top) {
		if _, ok := allowedTopLevelKeys[k]; !ok {
			problems = append(problems, ConfigProblem{
				Location: joinJSONPointer("", k),
				Message:  fmt.Sprintf("unknown field %q", k),
			})
		}
	}

	// format
	var formatVal string
	if rawFmt, ok := top["format"]; !ok {
		problems = append(problems, ConfigProblem{
			Location: "/format",
			Message:  fmt.Sprintf("format is required and must be %q", ConfigFormat),
		})
	} else if s, ok := decodeStrictString(rawFmt); !ok {
		problems = append(problems, ConfigProblem{
			Location: "/format",
			Message:  "must be a string",
		})
	} else if strings.TrimSpace(s) == "" {
		problems = append(problems, ConfigProblem{
			Location: "/format",
			Message:  fmt.Sprintf("format is required and must be %q", ConfigFormat),
		})
	} else if s != ConfigFormat {
		problems = append(problems, ConfigProblem{
			Location: "/format",
			Message:  fmt.Sprintf("unsupported format %q (expected %q)", s, ConfigFormat),
		})
	} else {
		formatVal = s
	}

	// version
	var versionVal int
	if rawVer, ok := top["version"]; !ok {
		problems = append(problems, ConfigProblem{
			Location: "/version",
			Message:  fmt.Sprintf("version is required and must be %d", ConfigVersion),
		})
	} else if v64, ok := decodeStrictInt64(rawVer); !ok {
		problems = append(problems, ConfigProblem{
			Location: "/version",
			Message:  "must be an integer",
		})
	} else if v64 != ConfigVersion {
		problems = append(problems, ConfigProblem{
			Location: "/version",
			Message:  fmt.Sprintf("unsupported version %d (expected %d)", v64, ConfigVersion),
		})
	} else {
		versionVal = int(v64)
	}

	// source (read-only metadata; ignored on import, must be object or null if present)
	if rawSrc, ok := top["source"]; ok && !isJSONNull(rawSrc) {
		srcTrimmed := bytes.TrimSpace(rawSrc)
		if len(srcTrimmed) == 0 || srcTrimmed[0] != '{' {
			problems = append(problems, ConfigProblem{
				Location: "/source",
				Message:  "must be a JSON object or null",
			})
		}
	}

	// overrides (when present, must be a JSON array, not null)
	overrides := []ConfigOverride{}
	if rawOverridesField, ok := top["overrides"]; ok {
		if isJSONNull(rawOverridesField) {
			problems = append(problems, ConfigProblem{
				Location: "/overrides",
				Message:  "must be an array",
			})
		} else {
			var rawItems []json.RawMessage
			if err := json.Unmarshal(rawOverridesField, &rawItems); err != nil {
				problems = append(problems, ConfigProblem{
					Location: "/overrides",
					Message:  "must be an array",
				})
			} else if len(rawItems) > lim.MaxOverrides {
				problems = append(problems, ConfigProblem{
					Location: "/overrides",
					Message:  fmt.Sprintf("overrides count %d exceeds maximum of %d", len(rawItems), lim.MaxOverrides),
				})
			} else {
				overrides = make([]ConfigOverride, 0, len(rawItems))
				for i, rawItem := range rawItems {
					ov, itemProbs := decodeOverrideEntry(i, rawItem)
					problems = append(problems, itemProbs...)
					if len(itemProbs) == 0 {
						overrides = append(overrides, ov)
					}
				}
			}
		}
	}

	// aliases (when present, must be a JSON array, not null)
	aliases := []ConfigAlias{}
	if rawAliasesField, ok := top["aliases"]; ok {
		if isJSONNull(rawAliasesField) {
			problems = append(problems, ConfigProblem{
				Location: "/aliases",
				Message:  "must be an array",
			})
		} else {
			var rawItems []json.RawMessage
			if err := json.Unmarshal(rawAliasesField, &rawItems); err != nil {
				problems = append(problems, ConfigProblem{
					Location: "/aliases",
					Message:  "must be an array",
				})
			} else if len(rawItems) > lim.MaxAliases {
				problems = append(problems, ConfigProblem{
					Location: "/aliases",
					Message:  fmt.Sprintf("aliases count %d exceeds maximum of %d", len(rawItems), lim.MaxAliases),
				})
			} else {
				aliases = make([]ConfigAlias, 0, len(rawItems))
				for i, rawItem := range rawItems {
					al, itemProbs := decodeAliasEntry(i, rawItem)
					problems = append(problems, itemProbs...)
					if len(itemProbs) == 0 {
						aliases = append(aliases, al)
					}
				}
			}
		}
	}

	if len(problems) > 0 {
		return nil, &ConfigValidationError{Problems: capProblems(problems, lim.MaxProblems)}
	}

	return &ConfigDocument{
		Format:    formatVal,
		Version:   versionVal,
		Source:    nil, // source is read-only and ignored on import
		Overrides: overrides,
		Aliases:   aliases,
	}, nil
}

func decodeOverrideEntry(idx int, raw json.RawMessage) (ConfigOverride, []ConfigProblem) {
	prefix := fmt.Sprintf("/overrides/%d", idx)
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ConfigOverride{}, []ConfigProblem{{Location: prefix, Message: "must be a JSON object"}}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return ConfigOverride{}, []ConfigProblem{{Location: prefix, Message: "must be a JSON object"}}
	}

	var probs []ConfigProblem
	var ov ConfigOverride

	for _, k := range sortedMapKeys(fields) {
		if _, ok := allowedOverrideKeys[k]; !ok {
			probs = append(probs, ConfigProblem{
				Location: joinJSONPointer(prefix, k),
				Message:  fmt.Sprintf("unknown field %q", k),
			})
			continue
		}
		v := fields[k]
		loc := joinJSONPointer(prefix, k)
		switch k {
		case "model_key":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				ov.ModelKey = s
			}
		case "provider":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				ov.Provider = s
			}
		case "service_tier":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				ov.ServiceTier = s
			}
		case "context_tier_threshold_tokens":
			if n, ok := decodeStrictInt64(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be an integer"})
			} else {
				ov.ContextTierThresholdTokens = n
			}
		case "effective_from":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				ov.EffectiveFrom = s
			}
		case "effective_to":
			if sp, ok := decodeStrictOptionalString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string or null"})
			} else {
				ov.EffectiveTo = sp
			}
		case "input_per_1m":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				ov.InputPer1M = s
			}
		case "output_per_1m":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				ov.OutputPer1M = s
			}
		case "cache_read_per_1m":
			if sp, ok := decodeStrictOptionalString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string or null"})
			} else {
				ov.CacheReadPer1M = sp
			}
		case "cache_write_5m_per_1m":
			if sp, ok := decodeStrictOptionalString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string or null"})
			} else {
				ov.CacheWrite5mPer1M = sp
			}
		case "cache_write_1h_per_1m":
			if sp, ok := decodeStrictOptionalString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string or null"})
			} else {
				ov.CacheWrite1hPer1M = sp
			}
		case "speed_multiplier":
			if sp, ok := decodeStrictOptionalString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string or null"})
			} else {
				ov.SpeedMultiplier = sp
			}
		case "priority":
			if ip, ok := decodeStrictOptionalInt(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be an integer or null"})
			} else {
				ov.Priority = ip
			}
		case "pricing_source":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				ov.PricingSource = s
			}
		case "notes":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				ov.Notes = s
			}
		}
	}

	return ov, probs
}

func decodeAliasEntry(idx int, raw json.RawMessage) (ConfigAlias, []ConfigProblem) {
	prefix := fmt.Sprintf("/aliases/%d", idx)
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ConfigAlias{}, []ConfigProblem{{Location: prefix, Message: "must be a JSON object"}}
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return ConfigAlias{}, []ConfigProblem{{Location: prefix, Message: "must be a JSON object"}}
	}

	var probs []ConfigProblem
	var al ConfigAlias

	for _, k := range sortedMapKeys(fields) {
		if _, ok := allowedAliasKeys[k]; !ok {
			probs = append(probs, ConfigProblem{
				Location: joinJSONPointer(prefix, k),
				Message:  fmt.Sprintf("unknown field %q", k),
			})
			continue
		}
		v := fields[k]
		loc := joinJSONPointer(prefix, k)
		switch k {
		case "alias":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				al.Alias = s
			}
		case "model_key":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				al.ModelKey = s
			}
		case "notes":
			if s, ok := decodeStrictString(v); !ok {
				probs = append(probs, ConfigProblem{Location: loc, Message: "must be a string"})
			} else {
				al.Notes = s
			}
		}
	}

	return al, probs
}

// ParseAndValidateConfigDocument parses and fully validates data against the
// embedded default pricing snapshots.
func ParseAndValidateConfigDocument(data []byte) (*CanonicalConfig, error) {
	doc, err := ParseConfigDocument(data)
	if err != nil {
		return nil, err
	}
	return ValidateConfigDocumentDefault(doc)
}

// ValidateConfigDocumentDefault validates doc against the embedded default
// pricing snapshots.
func ValidateConfigDocumentDefault(doc *ConfigDocument) (*CanonicalConfig, error) {
	snaps, err := DefaultSnapshots()
	if err != nil {
		return nil, err
	}
	return ValidateConfigDocument(doc, snaps)
}

// ValidateConfigDocument validates every override and alias in doc against
// snapshots, reporting all problems found with JSON Pointer locations. It
// finishes with a full NewResolver check as a fail-closed safety net.
func ValidateConfigDocument(doc *ConfigDocument, snapshots []*Snapshot) (*CanonicalConfig, error) {
	if doc == nil {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: "document is nil"}},
		}
	}
	if err := validateSnapshotSequence(snapshots); err != nil {
		return nil, err
	}

	var problems []ConfigProblem
	if doc.Format != ConfigFormat {
		problems = append(problems, ConfigProblem{
			Location: "/format",
			Message:  fmt.Sprintf("unsupported format %q (expected %q)", doc.Format, ConfigFormat),
		})
	}
	if doc.Version != ConfigVersion {
		problems = append(problems, ConfigProblem{
			Location: "/version",
			Message:  fmt.Sprintf("unsupported version %d (expected %d)", doc.Version, ConfigVersion),
		})
	}
	if len(doc.Overrides) > MaxConfigOverrides {
		problems = append(problems, ConfigProblem{
			Location: "/overrides",
			Message:  fmt.Sprintf("overrides count %d exceeds maximum of %d", len(doc.Overrides), MaxConfigOverrides),
		})
	}
	if len(doc.Aliases) > MaxConfigAliases {
		problems = append(problems, ConfigProblem{
			Location: "/aliases",
			Message:  fmt.Sprintf("aliases count %d exceeds maximum of %d", len(doc.Aliases), MaxConfigAliases),
		})
	}
	if len(problems) > 0 {
		return nil, &ConfigValidationError{Problems: problems}
	}

	// Build shared snapshot index (identical to NewResolver).
	idx, err := buildSnapshotIndex(snapshots)
	if err != nil {
		return nil, err
	}
	allKnownModels := make(map[string]struct{}, len(idx.knownModels)+len(doc.Overrides))
	for m := range idx.knownModels {
		allKnownModels[m] = struct{}{}
	}
	allUnpriceable := idx.unpriceable

	type indexedOverride struct {
		idx int
		ov  CanonicalOverride
	}
	canonicalOverrides := make([]CanonicalOverride, 0, len(doc.Overrides))
	validOverrides := make([]indexedOverride, 0, len(doc.Overrides))

	for i, ov := range doc.Overrides {
		prefix := fmt.Sprintf("/overrides/%d", i)
		entryProblems := 0
		addProb := func(field, msg string) {
			entryProblems++
			loc := prefix
			if field != "" {
				loc = prefix + "/" + field
			}
			problems = append(problems, ConfigProblem{Location: loc, Message: msg})
		}

		// model_key
		if strings.TrimSpace(ov.ModelKey) == "" {
			addProb("model_key", "model_key is required")
		} else if len(ov.ModelKey) > MaxConfigModelKeyLen {
			addProb("model_key", fmt.Sprintf("model_key exceeds maximum length of %d bytes", MaxConfigModelKeyLen))
		} else if HasDisallowedControlOrFormatRune(ov.ModelKey) {
			addProb("model_key", "model_key must not contain control or format characters")
		} else if norm := normalizeModelKey(ov.ModelKey); ov.ModelKey != norm {
			addProb("model_key", fmt.Sprintf("model_key %q must be lowercase and trimmed (%q)", ov.ModelKey, norm))
		} else if _, isUnpriceable := allUnpriceable[norm]; isUnpriceable {
			addProb("model_key", fmt.Sprintf("model_key %q targets an unpriceable model", ov.ModelKey))
		}

		// provider
		if strings.TrimSpace(ov.Provider) == "" {
			addProb("provider", "provider is required")
		} else if len(ov.Provider) > MaxConfigProviderLen {
			addProb("provider", fmt.Sprintf("provider exceeds maximum length of %d bytes", MaxConfigProviderLen))
		} else if HasDisallowedControlOrFormatRune(ov.Provider) {
			addProb("provider", "provider must not contain control or format characters")
		}

		// service_tier
		serviceTier := ov.ServiceTier
		if serviceTier == "" {
			serviceTier = ServiceTierDefault
		}
		if len(serviceTier) > MaxConfigProviderLen {
			addProb("service_tier", fmt.Sprintf("service_tier exceeds maximum length of %d bytes", MaxConfigProviderLen))
		} else if HasDisallowedControlOrFormatRune(serviceTier) {
			addProb("service_tier", "service_tier must not contain control or format characters")
		} else {
			normTier := strings.ToLower(strings.TrimSpace(serviceTier))
			if serviceTier != normTier || normTier == "standard" {
				addProb("service_tier", fmt.Sprintf("service_tier %q must be canonical lowercase (use %q instead of %q)", serviceTier, ServiceTierDefault, "standard"))
			}
		}

		// context_tier_threshold_tokens
		if ov.ContextTierThresholdTokens < 0 {
			addProb("context_tier_threshold_tokens", fmt.Sprintf("context_tier_threshold_tokens %d must be >= 0", ov.ContextTierThresholdTokens))
		}

		// effective_from / effective_to (shared canonicalizers)
		effFrom, effFromErr := ParseWholeSecondRFC3339("effective_from", ov.EffectiveFrom)
		effFromOK := effFromErr == nil
		if effFromErr != nil {
			addProb("effective_from", effFromErr.Error())
		}

		effTo, effToErr := ParseOptionalWholeSecondRFC3339("effective_to", ov.EffectiveTo)
		if effToErr != nil {
			addProb("effective_to", effToErr.Error())
		} else if effTo != nil && effFromOK && !effTo.After(effFrom) {
			addProb("effective_to", fmt.Sprintf("effective_to %q must be after effective_from %q", *ov.EffectiveTo, ov.EffectiveFrom))
		}

		// priority
		priority := PriorityOverride
		if ov.Priority != nil {
			priority = *ov.Priority
		}
		if priority < PriorityOverride {
			addProb("priority", fmt.Sprintf("priority %d must be >= %d", priority, PriorityOverride))
		}

		// pricing_source
		pricingSource := PricingSourceOverride
		if ov.PricingSource != "" && ov.PricingSource != PricingSourceOverride {
			addProb("pricing_source", fmt.Sprintf("pricing_source must be %q", PricingSourceOverride))
		}

		// notes
		notes := strings.TrimSpace(ov.Notes)
		if len(notes) > MaxConfigNotesLen {
			addProb("notes", fmt.Sprintf("notes exceeds maximum length of %d bytes", MaxConfigNotesLen))
		} else if HasDisallowedNoteRune(notes) {
			addProb("notes", "notes must not contain control or format characters")
		}

		// decimal rates (shared canonicalizers)
		inputPer1M, err := CanonicalizeDecimalField("input_per_1m", ov.InputPer1M, true)
		if err != nil {
			addProb("input_per_1m", err.Error())
		}
		outputPer1M, err := CanonicalizeDecimalField("output_per_1m", ov.OutputPer1M, true)
		if err != nil {
			addProb("output_per_1m", err.Error())
		}
		cacheRead, err := CanonicalizeOptionalDecimalField("cache_read_per_1m", ov.CacheReadPer1M, true)
		if err != nil {
			addProb("cache_read_per_1m", err.Error())
		}
		cacheWrite5m, err := CanonicalizeOptionalDecimalField("cache_write_5m_per_1m", ov.CacheWrite5mPer1M, true)
		if err != nil {
			addProb("cache_write_5m_per_1m", err.Error())
		}
		cacheWrite1h, err := CanonicalizeOptionalDecimalField("cache_write_1h_per_1m", ov.CacheWrite1hPer1M, true)
		if err != nil {
			addProb("cache_write_1h_per_1m", err.Error())
		}
		speedMult, err := CanonicalizeOptionalDecimalField("speed_multiplier", ov.SpeedMultiplier, false)
		if err != nil {
			addProb("speed_multiplier", err.Error())
		}

		if entryProblems == 0 {
			co := CanonicalOverride{
				ModelKey:                   ov.ModelKey,
				Provider:                   ov.Provider,
				ServiceTier:                serviceTier,
				ContextTierThresholdTokens: ov.ContextTierThresholdTokens,
				EffectiveFrom:              effFrom,
				EffectiveTo:                effTo,
				InputPer1M:                 inputPer1M,
				OutputPer1M:                outputPer1M,
				CacheReadPer1M:             cacheRead,
				CacheWrite5mPer1M:          cacheWrite5m,
				CacheWrite1hPer1M:          cacheWrite1h,
				SpeedMultiplier:            speedMult,
				Priority:                   priority,
				PricingSource:              pricingSource,
				Notes:                      notes,
			}
			canonicalOverrides = append(canonicalOverrides, co)
			validOverrides = append(validOverrides, indexedOverride{idx: i, ov: co})
			allKnownModels[co.ModelKey] = struct{}{}
		}
	}

	// Check effective-window overlaps across valid override rows.
	type overlapKey struct {
		modelKey  string
		tier      string
		threshold int64
		priority  int
	}
	groups := make(map[overlapKey][]indexedOverride)
	for _, item := range validOverrides {
		k := overlapKey{
			modelKey:  item.ov.ModelKey,
			tier:      item.ov.ServiceTier,
			threshold: item.ov.ContextTierThresholdTokens,
			priority:  item.ov.Priority,
		}
		groups[k] = append(groups[k], item)
	}
	// Deterministic key order for stable error reporting.
	keys := make([]overlapKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].modelKey != keys[j].modelKey {
			return keys[i].modelKey < keys[j].modelKey
		}
		if keys[i].tier != keys[j].tier {
			return keys[i].tier < keys[j].tier
		}
		if keys[i].threshold != keys[j].threshold {
			return keys[i].threshold < keys[j].threshold
		}
		return keys[i].priority > keys[j].priority
	})
	for _, k := range keys {
		list := groups[k]
		if len(list) < 2 {
			continue
		}
		sort.Slice(list, func(i, j int) bool {
			if !list[i].ov.EffectiveFrom.Equal(list[j].ov.EffectiveFrom) {
				return list[i].ov.EffectiveFrom.Before(list[j].ov.EffectiveFrom)
			}
			return list[i].idx < list[j].idx
		})
		for j := 1; j < len(list); j++ {
			prev := list[j-1]
			curr := list[j]
			if prev.ov.EffectiveTo == nil || curr.ov.EffectiveFrom.Before(*prev.ov.EffectiveTo) {
				reportIdx := curr.idx
				otherIdx := prev.idx
				if reportIdx < otherIdx {
					reportIdx, otherIdx = otherIdx, reportIdx
				}
				problems = append(problems, ConfigProblem{
					Location: fmt.Sprintf("/overrides/%d", reportIdx),
					Message: fmt.Sprintf(
						"overlapping effective window with /overrides/%d for (%s, service_tier=%s, context_tier_threshold_tokens=%d, priority=%d)",
						otherIdx, k.modelKey, k.tier, k.threshold, k.priority,
					),
				})
			}
		}
	}

	// Validate aliases via the single canonical validateAliasRule shared with NewResolver.
	seenAliases := make(map[string]int, len(doc.Aliases))
	canonicalAliases := make([]ConfigAlias, 0, len(doc.Aliases))
	for i, al := range doc.Aliases {
		prefix := fmt.Sprintf("/aliases/%d", i)
		entryProblems := 0
		addProb := func(field, msg string) {
			entryProblems++
			problems = append(problems, ConfigProblem{Location: prefix + "/" + field, Message: msg})
		}

		if strings.TrimSpace(al.Alias) == "" {
			addProb("alias", "alias is required")
		} else if len(al.Alias) > MaxConfigModelKeyLen {
			addProb("alias", fmt.Sprintf("alias exceeds maximum length of %d bytes", MaxConfigModelKeyLen))
		} else if HasDisallowedControlOrFormatRune(al.Alias) {
			addProb("alias", "alias must not contain control or format characters")
		}
		if strings.TrimSpace(al.ModelKey) == "" {
			addProb("model_key", "model_key is required")
		} else if len(al.ModelKey) > MaxConfigModelKeyLen {
			addProb("model_key", fmt.Sprintf("model_key exceeds maximum length of %d bytes", MaxConfigModelKeyLen))
		} else if HasDisallowedControlOrFormatRune(al.ModelKey) {
			addProb("model_key", "model_key must not contain control or format characters")
		}
		notes := strings.TrimSpace(al.Notes)
		if len(notes) > MaxConfigNotesLen {
			addProb("notes", fmt.Sprintf("notes exceeds maximum length of %d bytes", MaxConfigNotesLen))
		} else if HasDisallowedNoteRune(notes) {
			addProb("notes", "notes must not contain control or format characters")
		}

		if entryProblems == 0 {
			nk := normalizeModelKey(al.Alias)
			if firstIdx, dup := seenAliases[nk]; dup {
				addProb("alias", fmt.Sprintf("duplicate alias %q (first defined at /aliases/%d)", al.Alias, firstIdx))
			} else {
				seenAliases[nk] = i
				if field, ruleErr := validateAliasRule(idx, allKnownModels, al.Alias, al.ModelKey); ruleErr != nil {
					addProb(field, ruleErr.Error())
				}
			}
		}

		if entryProblems == 0 {
			canonicalAliases = append(canonicalAliases, ConfigAlias{
				Alias:    al.Alias,
				ModelKey: al.ModelKey,
				Notes:    notes,
			})
		}
	}

	if len(problems) > 0 {
		return nil, &ConfigValidationError{Problems: capProblems(problems, defaultConfigParseLimits.MaxProblems)}
	}

	// Fail-closed safety net: verify the canonical candidate builds a valid
	// Resolver through the single canonical NewResolver path.
	rows := make([]PriceRow, len(canonicalOverrides))
	for i, ov := range canonicalOverrides {
		rows[i] = ov.ToPriceRow()
	}
	aliasMap := make(map[string]string, len(canonicalAliases))
	for _, al := range canonicalAliases {
		aliasMap[al.Alias] = al.ModelKey
	}
	if _, err := NewResolver(snapshots, WithOverrides(rows), WithAliases(aliasMap)); err != nil {
		return nil, &ConfigValidationError{
			Problems: []ConfigProblem{{Location: "", Message: err.Error()}},
		}
	}

	return &CanonicalConfig{
		Overrides: canonicalOverrides,
		Aliases:   canonicalAliases,
	}, nil
}

// ParseWholeSecondRFC3339 parses a required whole-second RFC3339 timestamp
// (without fractional seconds) and returns it in UTC. Shared by portable
// config import and Hub CRUD handlers.
func ParseWholeSecondRFC3339(field, raw string) (time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return time.Time{}, fmt.Errorf("%s is required (RFC3339)", field)
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid %s %q (expected RFC3339)", field, truncateUTF8(raw, 64))
	}
	if parsed.Truncate(time.Second) != parsed {
		return time.Time{}, fmt.Errorf("%s %q must be whole-second RFC3339 without fractional seconds", field, truncateUTF8(raw, 64))
	}
	return parsed.UTC(), nil
}

// ParseOptionalWholeSecondRFC3339 parses an optional whole-second RFC3339
// timestamp (without fractional seconds) and returns it in UTC, or nil if raw
// is nil. Shared by portable config import and Hub CRUD handlers.
func ParseOptionalWholeSecondRFC3339(field string, raw *string) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	t, err := ParseWholeSecondRFC3339(field, *raw)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// CanonicalizeDecimalField parses, bounds-checks, and canonicalizes a required
// decimal rate/multiplier string using the strict plain decimal grammar
// (^[0-9]+(\.[0-9]+)?$, no sign, exponent, leading/trailing dot, or whitespace).
// When allowZero is true, values >= 0 are accepted; otherwise values must be
// strictly > 0. Shared by portable config import and Hub CRUD handlers.
func CanonicalizeDecimalField(field, raw string, allowZero bool) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%s is required", field)
	}
	if len(raw) > MaxConfigDecimalFieldLen {
		return "", fmt.Errorf("%s exceeds maximum length of %d bytes", field, MaxConfigDecimalFieldLen)
	}
	if strings.HasPrefix(raw, "-") {
		return "", fmt.Errorf("negative %s rate %q", field, raw)
	}
	if !plainNonNegativeDecimalPattern.MatchString(raw) {
		return "", fmt.Errorf("invalid %s %q: must be a plain base-10 decimal string (no sign, exponent, leading/trailing dot, or whitespace)", field, raw)
	}
	r, err := ParseDecimal(raw)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", field, err)
	}
	if allowZero {
		if r.Sign() < 0 {
			return "", fmt.Errorf("negative %s rate %q", field, raw)
		}
	} else {
		if r.Sign() <= 0 {
			return "", fmt.Errorf("%s %q must be > 0", field, raw)
		}
	}
	canon, err := FormatExactDecimal(r)
	if err != nil {
		return "", fmt.Errorf("invalid %s: %w", field, err)
	}
	return canon, nil
}

// CanonicalizeOptionalDecimalField canonicalizes an optional decimal string
// field, returning (nil, nil) when raw is nil. Shared by portable config
// import and Hub CRUD handlers.
func CanonicalizeOptionalDecimalField(field string, raw *string, allowZero bool) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	canon, err := CanonicalizeDecimalField(field, *raw, allowZero)
	if err != nil {
		return nil, err
	}
	return &canon, nil
}
