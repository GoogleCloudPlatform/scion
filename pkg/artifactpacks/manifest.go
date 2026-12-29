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

// Package artifactpacks implements the portable HTML artifact build-pack
// format, bounded USTAR tar.gz reader/exporter, canonical SHA-256 content
// digest, static content validator, and root-confined materializer.
package artifactpacks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// ManifestFilename is the required root descriptor file inside a pack.
	ManifestFilename = "scion-build-pack.json"

	// SourcePrefix is the required directory prefix for starter source files.
	SourcePrefix = "source/"

	// ArchiveSuffix is the canonical filename suffix for exported packs.
	ArchiveSuffix = ".scion-build-pack.tgz"

	// SchemaVersionV1 is the only supported pack manifest schemaVersion.
	SchemaVersionV1 = 1

	// MaxCompressedBytes caps compressed .scion-build-pack.tgz uploads and exports (8 MiB).
	MaxCompressedBytes = 8 << 20

	// MaxExpandedBytes caps total decompressed tar stream bytes including headers and padding (16 MiB).
	MaxExpandedBytes = 16 << 20

	// MaxFiles caps regular files inside a pack (including scion-build-pack.json).
	MaxFiles = 256

	// MaxHeaders caps total physical 512-byte tar headers in an archive.
	MaxHeaders = 512

	// MaxFileBytes caps a single source file's uncompressed size (4 MiB).
	MaxFileBytes = 4 << 20

	// MaxPathBytes caps the length of any relative path inside the archive.
	MaxPathBytes = 240

	// MaxManifestBytes caps scion-build-pack.json size (64 KiB).
	MaxManifestBytes = 64 << 10

	// MaxIDLength caps pack ID length in ASCII bytes.
	MaxIDLength = 64

	// MaxTitleRunes caps pack title length in Unicode code points.
	MaxTitleRunes = 120

	// MaxVersionComponent is the inclusive upper bound on each semver component.
	MaxVersionComponent = 65535
)

// Kind identifies the build-pack kind.
type Kind string

const (
	KindHTML   Kind = "html"
	KindReview Kind = "review"
	KindApp    Kind = "app"
)

// Valid reports whether k is one of the supported build-pack kinds.
func (k Kind) Valid() bool {
	switch k {
	case KindHTML, KindReview, KindApp:
		return true
	default:
		return false
	}
}

// Manifest is the canonical scion-build-pack.json descriptor.
// Field order matches the canonical JSON serialization specified by design.md.
type Manifest struct {
	SchemaVersion int    `json:"schemaVersion"`
	ID            string `json:"id"`
	Version       string `json:"version"`
	Title         string `json:"title"`
	Kind          Kind   `json:"kind"`
	Entry         string `json:"entry"`
}

// SemVer holds the three numeric components of a validated pack version.
type SemVer struct {
	Major int
	Minor int
	Patch int
}

// Compare returns -1 if a < b, 0 if a == b, or +1 if a > b.
func (a SemVer) Compare(b SemVer) int {
	if a.Major != b.Major {
		if a.Major < b.Major {
			return -1
		}
		return 1
	}
	if a.Minor != b.Minor {
		if a.Minor < b.Minor {
			return -1
		}
		return 1
	}
	if a.Patch != b.Patch {
		if a.Patch < b.Patch {
			return -1
		}
		return 1
	}
	return 0
}

// CompareVersions compares two validated version strings numerically.
func CompareVersions(a, b string) int {
	va, errA := ParseVersion(a)
	vb, errB := ParseVersion(b)
	if errA != nil || errB != nil {
		return strings.Compare(a, b)
	}
	return va.Compare(vb)
}

// ErrTooLarge indicates an archive exceeded compressed or expanded byte budgets.
var ErrTooLarge = errors.New("build pack exceeds size limit")

// ErrInvalidPack indicates a build pack failed structural or content validation.
var ErrInvalidPack = errors.New("invalid build pack")

// ValidationIssue describes one structured validation error or warning.
type ValidationIssue struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ValidationError collects one or more ValidationIssues from pack validation.
type ValidationError struct {
	Issues []ValidationIssue
}

func (e *ValidationError) Error() string {
	if len(e.Issues) == 0 {
		return ErrInvalidPack.Error()
	}
	first := e.Issues[0]
	if len(e.Issues) == 1 {
		return fmt.Sprintf("%s: %s (%s): %s", ErrInvalidPack.Error(), first.Path, first.Code, first.Message)
	}
	return fmt.Sprintf("%s: %s (%s): %s (+%d more)", ErrInvalidPack.Error(), first.Path, first.Code, first.Message, len(e.Issues)-1)
}

func (e *ValidationError) Unwrap() error {
	return ErrInvalidPack
}

// ValidID reports whether id is 1-64 lowercase ASCII letters, digits, and
// internal hyphens, starting with a letter and ending with a letter or digit.
func ValidID(id string) bool {
	if len(id) < 1 || len(id) > MaxIDLength {
		return false
	}
	if id[0] < 'a' || id[0] > 'z' {
		return false
	}
	if id[len(id)-1] == '-' {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '-' {
			return false
		}
	}
	return true
}

// ParseVersion validates and parses a 3-component decimal version (0-65535 per
// component, no leading zeroes except "0").
func ParseVersion(v string) (SemVer, error) {
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return SemVer{}, fmt.Errorf("version %q must have exactly three dot-separated decimal components", v)
	}
	var nums [3]int
	for i, p := range parts {
		if len(p) == 0 {
			return SemVer{}, fmt.Errorf("version %q has empty component", v)
		}
		if len(p) > 1 && p[0] == '0' {
			return SemVer{}, fmt.Errorf("version %q component %q must not have leading zeroes", v, p)
		}
		for j := 0; j < len(p); j++ {
			if p[j] < '0' || p[j] > '9' {
				return SemVer{}, fmt.Errorf("version %q component %q must be ASCII decimal digits", v, p)
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > MaxVersionComponent {
			return SemVer{}, fmt.Errorf("version %q component %q out of range 0..%d", v, p, MaxVersionComponent)
		}
		nums[i] = n
	}
	return SemVer{Major: nums[0], Minor: nums[1], Patch: nums[2]}, nil
}

// ValidTitle reports whether title is 1-120 printable Unicode characters with
// non-whitespace content.
func ValidTitle(title string) bool {
	if !utf8.ValidString(title) {
		return false
	}
	runes := utf8.RuneCountInString(title)
	if runes < 1 || runes > MaxTitleRunes {
		return false
	}
	if strings.TrimSpace(title) == "" {
		return false
	}
	for _, r := range title {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// IsHTMLPath reports whether p ends with .html or .htm (case-insensitive).
func IsHTMLPath(p string) bool {
	ext := strings.ToLower(path.Ext(p))
	return ext == ".html" || ext == ".htm"
}

// ParseManifest strictly parses and validates scion-build-pack.json bytes,
// returning the validated Manifest and its canonical compact JSON encoding.
func ParseManifest(raw []byte) (Manifest, []byte, error) {
	if len(raw) == 0 {
		return Manifest{}, nil, &ValidationError{Issues: []ValidationIssue{{
			Path: ManifestFilename, Code: "empty_manifest", Message: "manifest is empty",
		}}}
	}
	if len(raw) > MaxManifestBytes {
		return Manifest{}, nil, &ValidationError{Issues: []ValidationIssue{{
			Path: ManifestFilename, Code: "manifest_too_large",
			Message: fmt.Sprintf("manifest exceeds %d bytes", MaxManifestBytes),
		}}}
	}
	if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
		return Manifest{}, nil, &ValidationError{Issues: []ValidationIssue{{
			Path: ManifestFilename, Code: "invalid_utf8",
			Message: "manifest must be valid UTF-8 without NUL bytes",
		}}}
	}

	fields, err := decodeStrictTopLevelObject(raw)
	if err != nil {
		return Manifest{}, nil, &ValidationError{Issues: []ValidationIssue{{
			Path: ManifestFilename, Code: "invalid_json", Message: err.Error(),
		}}}
	}

	var issues []ValidationIssue
	allowed := map[string]bool{
		"schemaVersion": true,
		"id":            true,
		"version":       true,
		"title":         true,
		"kind":          true,
		"entry":         true,
	}
	for k := range fields {
		if !allowed[k] {
			issues = append(issues, ValidationIssue{
				Path:    ManifestFilename,
				Code:    "unknown_field",
				Message: fmt.Sprintf("unknown manifest field %q", k),
			})
		}
	}

	var m Manifest

	// schemaVersion
	if svRaw, ok := fields["schemaVersion"]; !ok {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "missing_field", Message: "schemaVersion is required"})
	} else if sv, err := parseStrictInt(svRaw); err != nil || sv != SchemaVersionV1 {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "invalid_schema_version", Message: fmt.Sprintf("schemaVersion must be integer %d", SchemaVersionV1)})
	} else {
		m.SchemaVersion = sv
	}

	// id
	if idRaw, ok := fields["id"]; !ok {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "missing_field", Message: "id is required"})
	} else if id, ok := idRaw.(string); !ok || !ValidID(id) {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "invalid_id", Message: "id must be 1-64 lowercase ASCII letters, digits, and internal hyphens starting with a letter"})
	} else {
		m.ID = id
	}

	// version
	if verRaw, ok := fields["version"]; !ok {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "missing_field", Message: "version is required"})
	} else if ver, ok := verRaw.(string); !ok {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "invalid_version", Message: "version must be a string"})
	} else if _, err := ParseVersion(ver); err != nil {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "invalid_version", Message: err.Error()})
	} else {
		m.Version = ver
	}

	// title
	if titleRaw, ok := fields["title"]; !ok {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "missing_field", Message: "title is required"})
	} else if title, ok := titleRaw.(string); !ok || !ValidTitle(title) {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "invalid_title", Message: "title must be 1-120 printable Unicode characters"})
	} else {
		m.Title = title
	}

	// kind
	if kindRaw, ok := fields["kind"]; !ok {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "missing_field", Message: "kind is required"})
	} else if kindStr, ok := kindRaw.(string); !ok || !Kind(kindStr).Valid() {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "invalid_kind", Message: "kind must be one of html, review, or app"})
	} else {
		m.Kind = Kind(kindStr)
	}

	// entry
	if entryRaw, ok := fields["entry"]; !ok {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "missing_field", Message: "entry is required"})
	} else if entry, ok := entryRaw.(string); !ok {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "invalid_entry", Message: "entry must be a string"})
	} else if err := ValidateRelativePath(SourcePrefix + entry); err != nil {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "invalid_entry", Message: fmt.Sprintf("invalid entry path %q: %v", entry, err)})
	} else if !IsHTMLPath(entry) {
		issues = append(issues, ValidationIssue{Path: ManifestFilename, Code: "invalid_entry", Message: fmt.Sprintf("entry %q must be an .html or .htm file", entry)})
	} else {
		m.Entry = entry
	}

	if len(issues) > 0 {
		return Manifest{}, nil, &ValidationError{Issues: issues}
	}

	canonical, err := CanonicalManifestJSON(m)
	if err != nil {
		return Manifest{}, nil, err
	}
	return m, canonical, nil
}

// CanonicalManifestJSON encodes m as compact UTF-8 JSON in the canonical field
// order with minimal JSON escaping and no trailing newline.
func CanonicalManifestJSON(m Manifest) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return out, nil
}

// decodeStrictTopLevelObject parses a single JSON object rejecting duplicate
// keys and trailing tokens.
func decodeStrictTopLevelObject(raw []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, errors.New("manifest must be a JSON object")
	}

	out := make(map[string]any, 6)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("invalid JSON key: %w", err)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("object key must be a string")
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate key %q", key)
		}
		var val any
		if err := dec.Decode(&val); err != nil {
			return nil, fmt.Errorf("invalid value for key %q: %w", key, err)
		}
		out[key] = val
	}

	endTok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("unterminated JSON object: %w", err)
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, errors.New("expected closing brace")
	}

	if extra, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing JSON token %v", extra)
	}
	return out, nil
}

func parseStrictInt(v any) (int, error) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, errors.New("must be an integer")
	}
	s := num.String()
	if strings.ContainsAny(s, ".eE+-") {
		return 0, errors.New("must be a plain unsigned integer")
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	return n, nil
}
