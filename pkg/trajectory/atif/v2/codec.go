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
	"strconv"
	"strings"
)

// MaxReaderLineBytes is the ATIF v2.0 normative minimum single-line reader
// floor (16 MiB, SPEC.md §Universal Reader Requirements).
const MaxReaderLineBytes = 16 << 20

// ErrLineTooLong is returned when an NDJSON line exceeds the configured
// MaxLineBytes cap without buffering unbounded input into memory.
var ErrLineTooLong = errors.New("atif v2 NDJSON line exceeds maximum allowed byte length")

// ParseRecord decodes a single strict ATIF v2.0 NDJSON record line using
// json.Decoder with UseNumber and DisallowUnknownFields, rejecting lone
// UTF-16 surrogates and trailing tokens.
//
// Callers decoding untrusted or external ATIF records MUST call
// ValidateRecordJSON before ParseRecord: Go's encoding/json matches struct
// field names case-insensitively even under DisallowUnknownFields, whereas
// JSON Schema enforces exact-case additionalProperties: false.
func ParseRecord(data []byte) (*AtifRecord, error) {
	var rec AtifRecord
	if err := decodeUseNumberStrict(data, &rec); err != nil {
		return nil, fmt.Errorf("parse ATIF v2 record: %w", err)
	}
	return &rec, nil
}

// ParseStep decodes a single strict ATIF v2.0 Step JSON object using
// json.Decoder with UseNumber and DisallowUnknownFields.
func ParseStep(data []byte) (*Step, error) {
	var s Step
	if err := decodeUseNumberStrict(data, &s); err != nil {
		return nil, fmt.Errorf("parse ATIF v2 step: %w", err)
	}
	return &s, nil
}

// EncodeRecord encodes an AtifRecord to canonical deterministic single-line
// JSON (no trailing newline). It rejects lone UTF-16 surrogates and always
// emits strict JSON numbers (never stringified int64s).
func EncodeRecord(rec *AtifRecord) ([]byte, error) {
	if rec == nil {
		return nil, errors.New("encode ATIF v2 record: nil record")
	}
	var out []byte
	var err error
	if rec.Type == RecordTypeMeta && rec.Meta != nil && len(rec.UnknownMetaFields) > 0 {
		out, err = marshalMetaWithUnknownFields(rec)
	} else {
		out, err = json.Marshal(rec)
	}
	if err != nil {
		return nil, fmt.Errorf("encode ATIF v2 record: %w", err)
	}
	if err := rejectLoneUTF16Surrogates(out); err != nil {
		return nil, fmt.Errorf("encode ATIF v2 record: %w", err)
	}
	return out, nil
}

// EncodeStep encodes a single Step using the canonical Go JSON encoder.
func EncodeStep(s *Step) ([]byte, error) {
	if s == nil {
		return nil, errors.New("encode ATIF v2 step: nil step")
	}
	out, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("encode ATIF v2 step: %w", err)
	}
	if err := rejectLoneUTF16Surrogates(out); err != nil {
		return nil, fmt.Errorf("encode ATIF v2 step: %w", err)
	}
	return out, nil
}

// Encoder writes canonical deterministic ATIF v2.0 NDJSON records terminated
// by '\n' to an io.Writer.
type Encoder struct {
	w io.Writer
}

// NewEncoder creates a streaming ATIF v2.0 NDJSON Encoder writing to w.
func NewEncoder(w io.Writer) *Encoder {
	return &Encoder{w: w}
}

// EncodeRecord encodes rec as a single deterministic JSON line followed by '\n'.
func (e *Encoder) EncodeRecord(rec *AtifRecord) error {
	if e == nil || e.w == nil {
		return errors.New("encode ATIF v2 record: nil writer")
	}
	b, err := EncodeRecord(rec)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	_, err = e.w.Write(b)
	return err
}

// EncodeMetaRecord writes a type="meta" header record line.
func (e *Encoder) EncodeMetaRecord(meta *DocumentMeta) error {
	if meta == nil {
		return errors.New("encode ATIF v2 meta record: nil meta")
	}
	return e.EncodeRecord(&AtifRecord{
		Type: RecordTypeMeta,
		Meta: meta,
	})
}

// EncodeSessionRecord writes a type="session" record line.
func (e *Encoder) EncodeSessionRecord(sessionID string, session *Session) error {
	if session == nil {
		return errors.New("encode ATIF v2 session record: nil session")
	}
	sid := sessionID
	return e.EncodeRecord(&AtifRecord{
		Type:      RecordTypeSession,
		SessionID: &sid,
		Session:   session,
	})
}

// EncodeTrajectoryRecord writes a type="trajectory" record line.
func (e *Encoder) EncodeTrajectoryRecord(sessionID *string, trajectoryID string, traj *Trajectory) error {
	if traj == nil {
		return errors.New("encode ATIF v2 trajectory record: nil trajectory")
	}
	tid := trajectoryID
	return e.EncodeRecord(&AtifRecord{
		Type:         RecordTypeTrajectory,
		SessionID:    sessionID,
		TrajectoryID: &tid,
		Trajectory:   traj,
	})
}

// EncodeStepRecord writes a type="step" record line.
func (e *Encoder) EncodeStepRecord(sessionID *string, trajectoryID string, step *Step) error {
	if step == nil {
		return errors.New("encode ATIF v2 step record: nil step")
	}
	tid := trajectoryID
	return e.EncodeRecord(&AtifRecord{
		Type:         RecordTypeStep,
		SessionID:    sessionID,
		TrajectoryID: &tid,
		Step:         step,
	})
}

// EncodeEventRecord writes a type="event" record line.
func (e *Encoder) EncodeEventRecord(sessionID, trajectoryID *string, ev *TrajectoryEvent) error {
	if ev == nil {
		return errors.New("encode ATIF v2 event record: nil event")
	}
	return e.EncodeRecord(&AtifRecord{
		Type:         RecordTypeEvent,
		SessionID:    sessionID,
		TrajectoryID: trajectoryID,
		Event:        ev,
	})
}

// EncodeExtensionRecord writes a type="extension" record line.
func (e *Encoder) EncodeExtensionRecord(sessionID, trajectoryID *string, ext *ExtensionPayload) error {
	if ext == nil {
		return errors.New("encode ATIF v2 extension record: nil extension")
	}
	return e.EncodeRecord(&AtifRecord{
		Type:         RecordTypeExtension,
		SessionID:    sessionID,
		TrajectoryID: trajectoryID,
		Extension:    ext,
	})
}

// Decoder reads ATIF v2.0 NDJSON records from an io.Reader using bufio.Reader
// (never bufio.Scanner) while enforcing a configurable single-line byte cap
// defaulting to MaxReaderLineBytes (16 MiB).
type Decoder struct {
	br           *bufio.Reader
	maxLineBytes int
	lenient      bool

	lineNum      int
	sawMeta      bool
	documentType string
	queued       *AtifRecord
}

// NewDecoder returns an ATIF v2.0 NDJSON Decoder with a 16 MiB line cap.
// NewDecoder decodes JSON lines without rejecting unknown record types or
// case-insensitive keys; strict write-side schema enforcement lives in the
// Validate* functions (ValidateRecordJSON, ValidateStepJSON,
// ValidateTrajectoriesStream, ValidateEventsStream).
func NewDecoder(r io.Reader) *Decoder {
	return &Decoder{
		br:           bufio.NewReaderSize(r, 64*1024),
		maxLineBytes: MaxReaderLineBytes,
	}
}

// NewLenientDecoder returns a lenient forward-compatible ATIF v2.x NDJSON
// Decoder that:
//   - accepts any ATIF-v2.x minor version,
//   - preserves/ignores unknown DocumentMeta fields,
//   - skips unknown AtifRecord.type lines,
//   - normalizes protojson decimal-string int64 fields to JSON numbers,
//   - synthesizes a canonical meta header for headerless events streams,
//   - ignores repeated compatible meta lines in concatenated events shards, and
//   - ignores an unterminated, unparseable final line in events streams.
func NewLenientDecoder(r io.Reader) *Decoder {
	d := NewDecoder(r)
	d.lenient = true
	return d
}

// SetMaxLineBytes overrides the per-line byte limit (default 16 MiB).
func (d *Decoder) SetMaxLineBytes(n int) {
	if n > 0 {
		d.maxLineBytes = n
	}
}

// LineNumber returns the 1-based line number of the most recently read line.
func (d *Decoder) LineNumber() int {
	return d.lineNum
}

// Decode reads and returns the next AtifRecord, or io.EOF when the stream ends.
func (d *Decoder) Decode() (*AtifRecord, error) {
	if d.queued != nil {
		rec := d.queued
		d.queued = nil
		return rec, nil
	}
	for {
		line, hasNewline, err := readBoundedLine(d.br, d.maxLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.EOF
			}
			return nil, fmt.Errorf("line %d: %w", d.lineNum+1, err)
		}
		d.lineNum++
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}

		if !d.lenient {
			rec, err := ParseRecord(trimmed)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", d.lineNum, err)
			}
			return rec, nil
		}

		rec, skipped, err := ParseRecordLenient(trimmed)
		if err != nil {
			// Crash-tolerant events reader: ignore an unterminated, unparseable
			// final line at EOF (SPEC.md reader/truncated-final-line).
			if !hasNewline && d.documentType == DocumentTypeEvents {
				if _, peekErr := d.br.Peek(1); errors.Is(peekErr, io.EOF) {
					return nil, io.EOF
				}
			}
			return nil, fmt.Errorf("line %d: %w", d.lineNum, err)
		}
		if skipped {
			continue
		}

		if rec.Type == RecordTypeMeta && rec.Meta != nil {
			if !d.sawMeta {
				d.sawMeta = true
				d.documentType = rec.Meta.DocumentType
				return rec, nil
			}
			// In events mode, tolerate repeated compatible meta headers from
			// concatenated shards (conformance/v2/reader/repeated-meta).
			if d.documentType == DocumentTypeEvents && rec.Meta.DocumentType == DocumentTypeEvents {
				continue
			}
			return nil, fmt.Errorf("line %d: duplicate meta record", d.lineNum)
		}

		// Headerless events stream: line 1 is type="event" without a preceding
		// meta header. Synthesize canonical meta header and queue this event.
		if !d.sawMeta && rec.Type == RecordTypeEvent {
			d.sawMeta = true
			d.documentType = DocumentTypeEvents
			d.queued = rec
			return &AtifRecord{
				Type: RecordTypeMeta,
				Meta: &DocumentMeta{
					SchemaVersion: SchemaVersionV20,
					DocumentType:  DocumentTypeEvents,
				},
			}, nil
		}

		return rec, nil
	}
}

// ParseRecordLenient parses a single NDJSON line with ATIF v2.x lenient reader
// rules:
//   - Rejects lone UTF-16 surrogates and non-object JSON.
//   - Accepts any ATIF-v2.x minor schema_version on meta records and preserves
//     unrecognized DocumentMeta fields in rec.UnknownMetaFields.
//   - Returns (nil, true, nil) when AtifRecord.type is an unrecognized
//     forward-compatible record type.
//   - Normalizes protojson decimal-string integer fields (and token ID arrays)
//     to JSON numbers before decoding into AtifRecord, while still rejecting
//     non-integer strings.
func ParseRecordLenient(data []byte) (*AtifRecord, bool, error) {
	if err := rejectLoneUTF16Surrogates(data); err != nil {
		return nil, false, fmt.Errorf("parse ATIF v2 record (lenient): %w", err)
	}
	rawObj, err := decodeObjectUseNumber(data)
	if err != nil {
		return nil, false, fmt.Errorf("parse ATIF v2 record (lenient): %w", err)
	}

	typeVal, ok := rawObj["type"].(string)
	if !ok || typeVal == "" {
		return nil, false, errors.New("parse ATIF v2 record (lenient): missing or non-string type")
	}

	switch typeVal {
	case RecordTypeMeta:
		metaRaw, ok := rawObj["meta"].(map[string]any)
		if !ok {
			return nil, false, errors.New("parse ATIF v2 record (lenient): meta must be an object")
		}
		sv, ok := metaRaw["schema_version"].(string)
		if !ok || !isATIFV2MinorVersion(sv) {
			return nil, false, fmt.Errorf("parse ATIF v2 record (lenient): unsupported schema_version %q", sv)
		}
		// Separate known DocumentMeta keys from forward-compat unknown keys.
		knownMeta := make(map[string]any, len(metaRaw))
		var unknownMeta map[string]any
		for k, v := range metaRaw {
			switch k {
			case "schema_version", "document_type", "create_time", "manifest", "extensions":
				knownMeta[k] = v
			default:
				if unknownMeta == nil {
					unknownMeta = make(map[string]any)
				}
				unknownMeta[k] = v
			}
		}
		if err := normalizeProtojsonInts(knownMeta); err != nil {
			return nil, false, fmt.Errorf("parse ATIF v2 record (lenient): %w", err)
		}
		cleaned := map[string]any{
			"type": RecordTypeMeta,
			"meta": knownMeta,
		}
		normBytes, err := json.Marshal(cleaned)
		if err != nil {
			return nil, false, err
		}
		var rec AtifRecord
		if err := decodeUseNumberStrict(normBytes, &rec); err != nil {
			return nil, false, fmt.Errorf("parse ATIF v2 record (lenient): %w", err)
		}
		rec.UnknownMetaFields = unknownMeta
		return &rec, false, nil

	case RecordTypeEvent, RecordTypeSession, RecordTypeTrajectory, RecordTypeStep, RecordTypeExtension:
		if err := normalizeProtojsonInts(rawObj); err != nil {
			return nil, false, fmt.Errorf("parse ATIF v2 record (lenient): %w", err)
		}
		normBytes, err := json.Marshal(rawObj)
		if err != nil {
			return nil, false, err
		}
		var rec AtifRecord
		// In lenient mode, allow forward-compatible unknown fields inside
		// future minor-version payloads without failing decoding.
		if err := decodeUseNumberLenient(normBytes, &rec); err != nil {
			return nil, false, fmt.Errorf("parse ATIF v2 record (lenient): %w", err)
		}
		return &rec, false, nil

	default:
		// Forward-compat: skip unrecognized AtifRecord.type lines.
		return nil, true, nil
	}
}

func isATIFV2MinorVersion(sv string) bool {
	if !strings.HasPrefix(sv, "ATIF-v2.") {
		return false
	}
	minor := strings.TrimPrefix(sv, "ATIF-v2.")
	if minor == "" {
		return false
	}
	for i := 0; i < len(minor); i++ {
		if minor[i] < '0' || minor[i] > '9' {
			return false
		}
	}
	return true
}

// protojsonIntScalarFields lists every integer field in ATIF v2.0 schemas that
// proto3 protojson encoders may serialize as a decimal string.
var protojsonIntScalarFields = map[string]bool{
	"seq":                      true,
	"step_id":                  true,
	"step_count":               true,
	"first_step_id":            true,
	"parent_step_id":           true,
	"trajectory_depth":         true,
	"step_id_start":            true,
	"step_id_end":              true,
	"tokens_before":            true,
	"tokens_after":             true,
	"input_tokens":             true,
	"output_tokens":            true,
	"cache_read_tokens":        true,
	"cache_write_tokens":       true,
	"reasoning_tokens":         true,
	"retry_count":              true,
	"total_input_tokens":       true,
	"total_output_tokens":      true,
	"total_cache_read_tokens":  true,
	"total_cache_write_tokens": true,
	"total_reasoning_tokens":   true,
	"total_steps":              true,
	"total_llm_calls":          true,
	"context_window_tokens":    true,
	"size_bytes":               true,
	"original_bytes":           true,
	"count":                    true,
	"exit_code":                true,
	"line_start":               true,
	"line_end":                 true,
	"lines_added":              true,
	"lines_deleted":            true,
	"response_status":          true,
	"candidate_count":          true,
}

// protojsonIntArrayFields lists integer array fields that protojson may encode
// as arrays of decimal strings.
var protojsonIntArrayFields = map[string]bool{
	"prompt_token_ids":     true,
	"completion_token_ids": true,
}

// opaqueMapKeys lists arbitrary user/extension JSON object keys whose contents
// must never have string values coerced by protojson normalization.
var opaqueMapKeys = map[string]bool{
	"arguments":        true,
	"extensions":       true,
	"data":             true,
	"parameters":       true,
	"input_schema":     true,
	"output_schema":    true,
	"annotations":      true,
	"requested_schema": true,
	"headers":          true,
}

// normalizeProtojsonInts recursively converts decimal-string integer values on
// known ATIF v2.0 integer fields (and token ID arrays) into json.Number values.
// Opaque JSON maps (arguments, extensions, data, etc.) are left untouched.
func normalizeProtojsonInts(obj map[string]any) error {
	for k, v := range obj {
		if opaqueMapKeys[k] {
			continue
		}
		if protojsonIntScalarFields[k] {
			if s, ok := v.(string); ok {
				num, err := parseStrictDecimalInt64(s)
				if err != nil {
					return fmt.Errorf("field %q: invalid protojson integer %q: %w", k, s, err)
				}
				obj[k] = num
				continue
			}
		}
		if protojsonIntArrayFields[k] {
			if arr, ok := v.([]any); ok {
				for i, elem := range arr {
					if s, ok := elem.(string); ok {
						num, err := parseStrictDecimalInt64(s)
						if err != nil {
							return fmt.Errorf("field %q[%d]: invalid protojson integer %q: %w", k, i, s, err)
						}
						arr[i] = num
					}
				}
				continue
			}
		}
		if err := normalizeProtojsonValue(v); err != nil {
			return err
		}
	}
	return nil
}

func normalizeProtojsonValue(v any) error {
	switch tv := v.(type) {
	case map[string]any:
		return normalizeProtojsonInts(tv)
	case []any:
		for _, elem := range tv {
			if err := normalizeProtojsonValue(elem); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseStrictDecimalInt64(s string) (json.Number, error) {
	if s == "" || strings.TrimSpace(s) != s {
		return "", errors.New("empty or padded string")
	}
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		return "", err
	}
	return json.Number(s), nil
}

func marshalMetaWithUnknownFields(rec *AtifRecord) ([]byte, error) {
	baseMetaBytes, err := json.Marshal(rec.Meta)
	if err != nil {
		return nil, err
	}
	metaMap, err := decodeObjectUseNumber(baseMetaBytes)
	if err != nil {
		return nil, err
	}
	for k, v := range rec.UnknownMetaFields {
		if _, exists := metaMap[k]; !exists {
			metaMap[k] = v
		}
	}
	return json.Marshal(struct {
		Type string         `json:"type"`
		Meta map[string]any `json:"meta"`
	}{
		Type: RecordTypeMeta,
		Meta: metaMap,
	})
}

// readBoundedLine reads a single '\n'-delimited line from br without exceeding
// maxLineBytes in memory. Returns (lineWithoutNewline, hasNewline, err).
func readBoundedLine(br *bufio.Reader, maxLineBytes int) ([]byte, bool, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if err == nil {
			// Completed a line ending in '\n'.
			trimmed := bytes.TrimSuffix(frag, []byte{'\n'})
			trimmed = bytes.TrimSuffix(trimmed, []byte{'\r'})
			if len(buf)+len(trimmed) > maxLineBytes {
				return nil, true, ErrLineTooLong
			}
			if len(buf) == 0 {
				out := make([]byte, len(trimmed))
				copy(out, trimmed)
				return out, true, nil
			}
			buf = append(buf, trimmed...)
			return buf, true, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(buf)+len(frag) > maxLineBytes {
				return nil, false, ErrLineTooLong
			}
			buf = append(buf, frag...)
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf)+len(frag) == 0 {
				return nil, false, io.EOF
			}
			frag = bytes.TrimSuffix(frag, []byte{'\r'})
			if len(buf)+len(frag) > maxLineBytes {
				return nil, false, ErrLineTooLong
			}
			buf = append(buf, frag...)
			return buf, false, nil
		}
		return nil, false, err
	}
}

func decodeObjectUseNumber(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, errors.New("unexpected trailing JSON content")
		}
		return nil, err
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, errors.New("expected JSON object")
	}
	return obj, nil
}

func decodeUseNumberStrict(data []byte, dst any) error {
	if err := rejectLoneUTF16Surrogates(data); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON content")
		}
		return err
	}
	return nil
}

func decodeUseNumberLenient(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON content")
		}
		return err
	}
	return nil
}
