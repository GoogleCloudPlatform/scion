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

package hubclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
)

const (
	adminPricingExportPath = "/api/v1/admin/pricing/export"
	adminPricingImportPath = "/api/v1/admin/pricing/import"

	headerPricingConfigValid = "X-Scion-Pricing-Config-Valid"

	// maxPricingExportReadBytes caps client-side export reads generously
	// (64 MiB) so exporting a large CRUD-created configuration—or fetching the
	// current revision to import a smaller repair document—does not fail at
	// the 2 MiB import document cap.
	maxPricingExportReadBytes = 64 << 20
)

// PricingService provides Hub administrative pricing configuration export and
// import operations (/api/v1/admin/pricing/{export,import}).
type PricingService interface {
	// ExportConfig fetches the Hub's current pricing configuration in the
	// portable v1 JSON format along with its strong revision ETag and validity
	// flag.
	ExportConfig(ctx context.Context) (*PricingExportResult, error)

	// ImportConfig validates and (unless DryRun is true) atomically replaces
	// the Hub's pricing configuration with rawJSON, guarded by If-Match.
	ImportConfig(ctx context.Context, rawJSON []byte, opts PricingImportOptions) (*PricingImportResponse, error)
}

// PricingExportResult holds the parsed document, raw JSON bytes, strong ETag,
// and validity flag returned by GET /api/v1/admin/pricing/export.
type PricingExportResult struct {
	Document    *pricing.ConfigDocument
	Raw         []byte
	ETag        string
	ConfigValid bool
}

// PricingImportOptions configures POST /api/v1/admin/pricing/import.
type PricingImportOptions struct {
	// IfMatch is the strong config revision ETag (e.g. `"rev-0"`) required for
	// compare-and-swap concurrency control.
	IfMatch string
	// DryRun validates and computes the diff without persisting changes.
	DryRun bool
}

// PricingImportFieldChange describes a single field value change on a modified row.
type PricingImportFieldChange struct {
	Field    string `json:"field"`
	Old      string `json:"old"`
	New      string `json:"new"`
	ZeroRate bool   `json:"zero_rate,omitempty"`
}

// PricingImportRowChange describes the field-level changes for one modified row.
type PricingImportRowChange struct {
	Key     string                     `json:"key"`
	Changes []PricingImportFieldChange `json:"changes"`
}

// PricingImportAddedField describes a single field value on an added row.
type PricingImportAddedField struct {
	Field    string `json:"field"`
	Value    string `json:"value"`
	ZeroRate bool   `json:"zero_rate,omitempty"`
}

// PricingImportAddedRow describes the key fields (such as rates) for one added row.
type PricingImportAddedRow struct {
	Key    string                    `json:"key"`
	Fields []PricingImportAddedField `json:"fields"`
}

// PricingImportDiffSection summarizes changes for overrides or aliases.
type PricingImportDiffSection struct {
	Added          int                      `json:"added"`
	Changed        int                      `json:"changed"`
	Removed        int                      `json:"removed"`
	Unchanged      int                      `json:"unchanged"`
	AddedKeys      []string                 `json:"added_keys,omitempty"`
	ChangedKeys    []string                 `json:"changed_keys,omitempty"`
	RemovedKeys    []string                 `json:"removed_keys,omitempty"`
	AddedDetails   []PricingImportAddedRow  `json:"added_details,omitempty"`
	ChangedDetails []PricingImportRowChange `json:"changed_details,omitempty"`
	ZeroRateKeys   []string                 `json:"zero_rate_keys,omitempty"`
}

// PricingImportDiff summarizes the full change set of a pricing config import.
type PricingImportDiff struct {
	Overrides PricingImportDiffSection `json:"overrides"`
	Aliases   PricingImportDiffSection `json:"aliases"`
}

// PricingImportResponse is returned by POST /api/v1/admin/pricing/import.
type PricingImportResponse struct {
	DryRun           bool              `json:"dry_run"`
	PreviousRevision int64             `json:"previous_revision"`
	PricingRevision  int64             `json:"pricing_revision"`
	Diff             PricingImportDiff `json:"diff"`
	ETag             string            `json:"-"`
}

// PricingImportValidationError is returned when the Hub rejects an imported
// pricing configuration with structured per-location validation problems.
type PricingImportValidationError struct {
	StatusCode int
	Code       string
	Message    string
	Problems   []pricing.ConfigProblem
	APIError   *apiclient.APIError
}

func (e *PricingImportValidationError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("pricing config validation failed (%d problem(s))", len(e.Problems))
}

func (e *PricingImportValidationError) Unwrap() error {
	if e.APIError != nil {
		return e.APIError
	}
	return nil
}

type pricingService struct {
	c *client
}

func (s *pricingService) ExportConfig(ctx context.Context) (*PricingExportResult, error) {
	resp, err := s.c.get(ctx, adminPricingExportPath, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, apiclient.ParseErrorResponse(resp)
	}
	if isProxyIntercepted(resp) {
		return nil, fmt.Errorf("unexpected content type %q from %s", resp.Header.Get("Content-Type"), adminPricingExportPath)
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPricingExportReadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read pricing export response: %w", err)
	}
	if len(raw) > maxPricingExportReadBytes {
		return nil, fmt.Errorf("pricing export response exceeds maximum size of %d bytes", maxPricingExportReadBytes)
	}

	var doc pricing.ConfigDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode pricing export response: %w", err)
	}

	valid := true
	if hdr := strings.TrimSpace(resp.Header.Get(headerPricingConfigValid)); hdr != "" {
		valid = strings.EqualFold(hdr, "true")
	} else if doc.Source != nil && doc.Source.ConfigValid != nil {
		valid = *doc.Source.ConfigValid
	}

	return &PricingExportResult{
		Document:    &doc,
		Raw:         raw,
		ETag:        resp.Header.Get("ETag"),
		ConfigValid: valid,
	}, nil
}

func (s *pricingService) ImportConfig(ctx context.Context, rawJSON []byte, opts PricingImportOptions) (*PricingImportResponse, error) {
	path := adminPricingImportPath
	if opts.DryRun {
		path += "?dry_run=true"
	}

	reqURL := strings.TrimSuffix(s.c.transport.BaseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(rawJSON))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if opts.IfMatch != "" {
		req.Header.Set("If-Match", opts.IfMatch)
	}

	resp, err := s.c.transport.DoNoRetry(ctx, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parsePricingImportError(resp)
	}
	if isProxyIntercepted(resp) {
		return nil, fmt.Errorf("unexpected content type %q from %s", resp.Header.Get("Content-Type"), adminPricingImportPath)
	}

	var out PricingImportResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxPricingExportReadBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode pricing import response: %w", err)
	}
	out.ETag = resp.Header.Get("ETag")
	return &out, nil
}

func parsePricingImportError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var envelope struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			RequestID string `json:"requestId"`
			Details   struct {
				Problems []pricing.ConfigProblem `json:"problems"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err == nil && len(envelope.Error.Details.Problems) > 0 {
		apiErr := &apiclient.APIError{
			StatusCode: resp.StatusCode,
			Code:       envelope.Error.Code,
			Message:    envelope.Error.Message,
			RequestID:  envelope.Error.RequestID,
		}
		return &PricingImportValidationError{
			StatusCode: resp.StatusCode,
			Code:       envelope.Error.Code,
			Message:    envelope.Error.Message,
			Problems:   envelope.Error.Details.Problems,
			APIError:   apiErr,
		}
	}

	// Re-wrap body for standard apiclient.ParseErrorResponse.
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return apiclient.ParseErrorResponse(resp)
}
