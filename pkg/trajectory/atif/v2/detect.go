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

package v2

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// DetectedFormat identifies the ATIF wire format returned by the normative
// 4-step format detector (spec/v2.0/references/v1-migration.md).
type DetectedFormat int

const (
	// FormatUnknown indicates the input could not be classified as ATIF v1 or v2.
	FormatUnknown DetectedFormat = iota
	// FormatV2NDJSON indicates an ATIF v2.x NDJSON stream starting with a
	// type="meta" header line (DocumentType is "trajectories" or "events").
	FormatV2NDJSON
	// FormatV1JSON indicates an ATIF v1.x single JSON document (either minified
	// on line 1 or pretty-printed across multiple lines).
	FormatV1JSON
	// FormatV2EventsHeaderless indicates a headerless ATIF v2.x events stream
	// whose first non-empty line has type="event".
	FormatV2EventsHeaderless
)

// String returns a human-readable label for the detected format.
func (f DetectedFormat) String() string {
	switch f {
	case FormatV2NDJSON:
		return "atif-v2-ndjson"
	case FormatV1JSON:
		return "atif-v1-json"
	case FormatV2EventsHeaderless:
		return "atif-v2-events-headerless"
	default:
		return "unknown"
	}
}

// FormatDetection holds the result of the normative 4-step format detector.
type FormatDetection struct {
	Format        DetectedFormat
	DocumentType  string
	SchemaVersion string
}

// DetectFormat inspects the first non-empty line of r (bounded by
// MaxReaderLineBytes) and classifies the stream using ATIF v2.0's normative
// 4-step format detection algorithm without relying on file extensions:
//
//  1. First non-empty line is a JSON object with type == "meta" -> FormatV2NDJSON
//     (DocumentType from meta.document_type, SchemaVersion from meta.schema_version).
//  2. First non-empty line is a JSON object with schema_version starting with
//     "ATIF-v1" -> FormatV1JSON (minified).
//  3. First non-empty line is a JSON object with type == "event" ->
//     FormatV2EventsHeaderless (DocumentType == "events").
//  4. Otherwise, if the first non-empty line begins with '{' (pretty-printed
//     JSON object spanning multiple lines) -> FormatV1JSON.
func DetectFormat(r io.Reader) (FormatDetection, error) {
	return DetectFormatWithLimit(r, MaxReaderLineBytes)
}

// DetectFormatBytes classifies an in-memory ATIF payload using DetectFormat.
func DetectFormatBytes(data []byte) (FormatDetection, error) {
	return DetectFormat(bytes.NewReader(data))
}

// DetectFormatWithLimit runs DetectFormat with a custom maximum first-line
// byte budget.
func DetectFormatWithLimit(r io.Reader, maxLineBytes int) (FormatDetection, error) {
	if r == nil {
		return FormatDetection{}, errors.New("detect ATIF format: nil reader")
	}
	if maxLineBytes <= 0 {
		maxLineBytes = MaxReaderLineBytes
	}
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, _, err := readBoundedLine(br, maxLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return FormatDetection{}, errors.New("detect ATIF format: empty input")
			}
			return FormatDetection{}, fmt.Errorf("detect ATIF format: %w", err)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		return classifyFirstLine(trimmed)
	}
}

func classifyFirstLine(trimmed []byte) (FormatDetection, error) {
	if trimmed[0] != '{' {
		return FormatDetection{}, fmt.Errorf("detect ATIF format: expected JSON object on first non-empty line, got %q", trimmed[0])
	}

	var probe struct {
		Type          string `json:"type"`
		SchemaVersion string `json:"schema_version"`
		Meta          *struct {
			SchemaVersion string `json:"schema_version"`
			DocumentType  string `json:"document_type"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(trimmed, &probe); err == nil {
		// Step 1: line 1 has type == "meta".
		if probe.Type == RecordTypeMeta {
			res := FormatDetection{Format: FormatV2NDJSON}
			if probe.Meta != nil {
				res.DocumentType = probe.Meta.DocumentType
				res.SchemaVersion = probe.Meta.SchemaVersion
			}
			return res, nil
		}
		// Step 2: line 1 has schema_version starting with "ATIF-v1".
		if strings.HasPrefix(probe.SchemaVersion, "ATIF-v1") {
			return FormatDetection{
				Format:        FormatV1JSON,
				SchemaVersion: probe.SchemaVersion,
			}, nil
		}
		// Step 3: line 1 has type == "event" (headerless v2 events stream).
		if probe.Type == RecordTypeEvent {
			return FormatDetection{
				Format:       FormatV2EventsHeaderless,
				DocumentType: DocumentTypeEvents,
			}, nil
		}
	}

	// Step 4: fallback to pretty-printed single JSON document (ATIF v1.x).
	return FormatDetection{Format: FormatV1JSON}, nil
}
