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

package analyticsexport

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"path"
	"time"
)

// ContentTypeNDJSON is the Content-Type set on exported analytics objects.
// Content-Encoding is intentionally NOT set so BigQuery DTS reads raw gzip.
const ContentTypeNDJSON = "application/x-ndjson"

// ObjectPath constructs the canonical analytics export object key:
//
//	{hub_id}/analytics/v1/{stream}/dt=YYYY-MM-DD/{export_ulid}.jsonl.gz
//
// dt is the UTC date of the export write (not of the events).
func ObjectPath(hubID, streamName string, writtenAt time.Time, exportULID string) string {
	dt := writtenAt.UTC().Format("2006-01-02")
	return path.Join(hubID, "analytics", "v1", streamName, "dt="+dt, exportULID+".jsonl.gz")
}

// EncodeNDJSON joins compact JSON row slices with LF newlines (including a
// trailing LF). Returns an error if any row is empty or contains an embedded
// newline.
func EncodeNDJSON(rows [][]byte) ([]byte, error) {
	if len(rows) == 0 {
		return nil, fmt.Errorf("encode ndjson: empty batch")
	}
	total := 0
	for _, r := range rows {
		total += len(r) + 1
	}
	buf := bytes.NewBuffer(make([]byte, 0, total))
	for i, r := range rows {
		if len(r) == 0 {
			return nil, fmt.Errorf("encode ndjson: row %d is empty", i)
		}
		if bytes.IndexByte(r, '\n') >= 0 || bytes.IndexByte(r, '\r') >= 0 {
			return nil, fmt.Errorf("encode ndjson: row %d contains embedded newline", i)
		}
		buf.Write(r)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// GzipDeterministic compresses data with a fixed gzip header (zero mtime,
// empty name/comment, nil extra, OS=255) so identical inputs always produce
// byte-identical gzip output.
func GzipDeterministic(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	gz.ModTime = time.Time{}
	gz.Name = ""
	gz.Comment = ""
	gz.Extra = nil
	gz.OS = 255
	if _, err := gz.Write(data); err != nil {
		_ = gz.Close()
		return nil, fmt.Errorf("gzip write: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("gzip close: %w", err)
	}
	return buf.Bytes(), nil
}
