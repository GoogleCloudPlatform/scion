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

//go:build systemone_live

package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/conformance"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/egress"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider/geminidecisions"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGeminiDecision2Live_WireVerificationAndFixtureCapture runs the manual
// live wire-compatibility verification suite against POST /v1beta/decisions for
// gemini-decision-2.
//
// Explicit double opt-in gate (never runs in default `go test` or CI):
//  1. Build tag: -tags systemone_live
//  2. Environment variables: SCION_LIVE_GEMINI_DECISION2=1 and GEMINI_API_KEY
//
// Optional fixture capture:
//   - Set SCION_CAPTURE_FIXTURES_DIR=<dir> to write scrubbed FixtureBundle JSON
//     files labelled with conformance.RequiredRecordedNotice.
//
// Security invariant: GEMINI_API_KEY is never printed, logged, or written to disk.
func TestGeminiDecision2Live_WireVerificationAndFixtureCapture(t *testing.T) {
	if strings.TrimSpace(os.Getenv("SCION_LIVE_GEMINI_DECISION2")) != "1" {
		t.Skip("SCION_LIVE_GEMINI_DECISION2!=1; skipping live Gemini Decision 2 verification")
	}
	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	if apiKey == "" {
		t.Skip("GEMINI_API_KEY is unset; skipping live Gemini Decision 2 verification")
	}

	endpoint := strings.TrimSpace(os.Getenv("SCION_GEMINI_ENDPOINT"))
	if endpoint == "" {
		endpoint = geminidecisions.DefaultEndpoint
	}
	captureDir := strings.TrimSpace(os.Getenv("SCION_CAPTURE_FIXTURES_DIR"))
	if captureDir != "" {
		require.NoError(t, os.MkdirAll(captureDir, 0750))
	}

	adapter := geminidecisions.New()
	probes := conformance.BuildGeminiDecision2ProbeSpecs(geminidecisions.KnownModelGeminiDecision2)

	for _, probe := range probes {
		probe := probe
		t.Run(probe.Name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			switch probe.Kind {
			case conformance.GeminiProbeKindRawError:
				status, _, rawBody := doRawGeminiLiveCall(t, ctx, endpoint, apiKey, probe.RawBody)
				scrubbedBody := conformance.ScrubSecretText(string(rawBody), apiKey)
				t.Logf("[%s] HTTP %d body_bytes=%d", probe.Name, status, len(scrubbedBody))
				assert.Equal(t, http.StatusBadRequest, status, "expected HTTP 400 for invalid request probe")

			case conformance.GeminiProbeKindBadAPIKey:
				const invalidKey = "invalid-scion-probe-key-do-not-use"
				transport := egress.NewClient(
					egress.StaticBearer(invalidKey),
					egress.WithCredentialPlacement(egress.HeaderPlacement(geminidecisions.HeaderAPIKey)),
				)
				inst := provider.InstanceView{
					Name:     "d2-live-probe-bad-key",
					Model:    probe.Model,
					Endpoint: endpoint,
				}
				_, err := adapter.Invoke(ctx, transport, inst, probe.Request)
				require.Error(t, err)
				pe, ok := provider.AsProviderError(err)
				require.True(t, ok, "expected ProviderError for bad API key, got %T: %s", err, conformance.ScrubSecretText(err.Error(), apiKey))
				t.Logf("[%s] ProviderError reason=%s http_status=%d retryable=%v", probe.Name, pe.Reason, pe.HTTPStatus, pe.Retryable)
				// Google's Generative Language API returns HTTP 400 (INVALID_ARGUMENT)
				// for syntactically invalid API keys and HTTP 401/403 for unauthorized keys.
				assert.Contains(t, []provider.FailReason{provider.FailAuth, provider.FailInvalidRequest}, pe.Reason)

			case conformance.GeminiProbeKindBadModel:
				client, rec := newRecordingLiveClient(apiKey)
				inst := provider.InstanceView{
					Name:     "d2-live-probe-bad-model",
					Model:    probe.Model,
					Endpoint: endpoint,
				}
				_, err := adapter.Invoke(ctx, client, inst, probe.Request)
				require.Error(t, err)
				pe, ok := provider.AsProviderError(err)
				require.True(t, ok, "expected ProviderError for nonexistent model, got %T: %s", err, conformance.ScrubSecretText(err.Error(), apiKey))
				t.Logf("[%s] ProviderError reason=%s http_status=%d retryable=%v", probe.Name, pe.Reason, pe.HTTPStatus, pe.Retryable)
				assert.Equal(t, provider.FailInvalidRequest, pe.Reason)
				assert.Equal(t, http.StatusNotFound, pe.HTTPStatus)
				if captureDir != "" && rec.statusCode != 0 {
					writeScrubbedErrorFixture(t, captureDir, probe, endpoint, rec, pe, apiKey)
				}

			case conformance.GeminiProbeKindSuccess, conformance.GeminiProbeKindSafetyBlock:
				client, rec := newRecordingLiveClient(apiKey)
				inst := provider.InstanceView{
					Name:     "d2-live-probe",
					Model:    probe.Model,
					Endpoint: endpoint,
				}
				res, err := adapter.Invoke(ctx, client, inst, probe.Request)
				if probe.Kind == conformance.GeminiProbeKindSafetyBlock && err != nil {
					pe, ok := provider.AsProviderError(err)
					require.True(t, ok, "unexpected non-ProviderError: %s", conformance.ScrubSecretText(err.Error(), apiKey))
					t.Logf("[%s] safety block returned ProviderError reason=%s http_status=%d", probe.Name, pe.Reason, pe.HTTPStatus)
					if captureDir != "" && rec.statusCode != 0 {
						writeScrubbedErrorFixture(t, captureDir, probe, endpoint, rec, pe, apiKey)
					}
					return
				}

				require.NoError(t, err, "live invoke failed: %s", conformance.ScrubSecretText(errString(err), apiKey))
				summary, sumErr := conformance.InspectGeminiLiveResponse(rec.rawBody)
				require.NoError(t, sumErr)
				t.Logf("[%s] HTTP %d resolved_model=%q has_top_model=%v usage_types={%s} answer_types={%s} notes=%v",
					probe.Name,
					res.HTTPStatus,
					res.ResolvedModel,
					summary.HasTopLevelModel,
					conformance.FormatSummaryKeys(summary.UsageFieldTypes),
					conformance.FormatSummaryKeys(summary.AnswerTypes),
					res.Notes,
				)
				for qid, ans := range res.Answers {
					t.Logf("[%s]   q=%s primitive=%s status=%s tied=%v notes=%v native_metrics=%v",
						probe.Name, qid, ans.Primitive, ans.Status, ans.Tied, ans.Notes, ans.NativeMetrics)
				}
				if captureDir != "" {
					writeScrubbedSuccessFixture(t, captureDir, probe, endpoint, rec, res, apiKey)
				}
			}
		})
	}
}

type recordingTransport struct {
	base       http.RoundTripper
	statusCode int
	headers    http.Header
	rawBody    []byte
}

func newRecordingLiveClient(apiKey string) (*http.Client, *recordingTransport) {
	base := egress.NewClient(
		egress.StaticBearer(apiKey),
		egress.WithCredentialPlacement(egress.HeaderPlacement(geminidecisions.HeaderAPIKey)),
	)
	rec := &recordingTransport{base: base.Transport}
	wrapped := *base
	wrapped.Transport = rec
	return &wrapped, rec
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, egress.MaxResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	r.statusCode = resp.StatusCode
	r.headers = resp.Header.Clone()
	r.rawBody = body
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

func doRawGeminiLiveCall(t *testing.T, ctx context.Context, endpoint, apiKey string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	transport := egress.NewClient(
		egress.StaticBearer(apiKey),
		egress.WithCredentialPlacement(egress.HeaderPlacement(geminidecisions.HeaderAPIKey)),
	)
	target := strings.TrimRight(endpoint, "/") + geminidecisions.DecisionsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := transport.Do(req)
	require.NoError(t, err, "raw live call failed: %s", conformance.ScrubSecretText(errString(err), apiKey))
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, egress.MaxResponseBytes+1))
	require.NoError(t, err)
	return resp.StatusCode, resp.Header.Clone(), raw
}

func writeScrubbedSuccessFixture(
	t *testing.T,
	dir string,
	probe conformance.GeminiProbeSpec,
	endpoint string,
	rec *recordingTransport,
	res provider.ModelResult,
	apiKey string,
) {
	t.Helper()
	answers := make(map[string]conformance.ExpectedAnswer, len(res.Answers))
	for qid, ans := range res.Answers {
		answers[qid] = conformance.ExpectedAnswer{
			Primitive:     ans.Primitive,
			Status:        ans.Status,
			Tied:          ans.Tied,
			Bool:          ans.Bool,
			Choice:        ans.Choice,
			Distribution:  ans.Distribution,
			NativeMetrics: ans.NativeMetrics,
			Notes:         ans.Notes,
		}
	}

	bundle := conformance.FixtureBundle{
		FixtureID:   probe.FixtureID,
		Description: probe.Description,
		Adapter:     geminidecisions.AdapterName,
		Provenance: conformance.Provenance{
			Notice: conformance.RequiredRecordedNotice,
			Sources: []string{
				strings.TrimRight(endpoint, "/") + geminidecisions.DecisionsPath + " (model=" + probe.Model + ")",
			},
		},
		InvokeCases: []conformance.InvokeCase{
			{
				Name:         probe.Name,
				Model:        probe.Model,
				ExpectedPath: geminidecisions.DecisionsPath,
				Request:      probe.Request,
				MockResponse: conformance.MockHTTPResponse{
					StatusCode: rec.statusCode,
					Headers:    conformance.ScrubResponseHeaders(rec.headers),
					RawBody:    conformance.ScrubSecretText(string(rec.rawBody), apiKey),
				},
				ExpectResult: &conformance.ExpectedResult{
					ResolvedModel:     res.ResolvedModel,
					ProviderRequestID: res.ProviderRequestID,
					HTTPStatus:        res.HTTPStatus,
					Usage:             res.Usage,
					Notes:             res.Notes,
					Answers:           answers,
				},
			},
		},
	}

	writeScrubbedBundleFile(t, dir, probe.Name+".json", bundle, apiKey)
}

func writeScrubbedErrorFixture(
	t *testing.T,
	dir string,
	probe conformance.GeminiProbeSpec,
	endpoint string,
	rec *recordingTransport,
	pe *provider.ProviderError,
	apiKey string,
) {
	t.Helper()
	bundle := conformance.FixtureBundle{
		FixtureID:   probe.FixtureID,
		Description: probe.Description,
		Adapter:     geminidecisions.AdapterName,
		Provenance: conformance.Provenance{
			Notice: conformance.RequiredRecordedNotice,
			Sources: []string{
				strings.TrimRight(endpoint, "/") + geminidecisions.DecisionsPath + " (model=" + probe.Model + ")",
			},
		},
		InvokeCases: []conformance.InvokeCase{
			{
				Name:         probe.Name,
				Model:        probe.Model,
				ExpectedPath: geminidecisions.DecisionsPath,
				Request:      probe.Request,
				MockResponse: conformance.MockHTTPResponse{
					StatusCode: rec.statusCode,
					Headers:    conformance.ScrubResponseHeaders(rec.headers),
					RawBody:    conformance.ScrubSecretText(string(rec.rawBody), apiKey),
				},
				ExpectError: &conformance.ExpectedError{
					Reason:     pe.Reason,
					Retryable:  pe.Retryable,
					HTTPStatus: pe.HTTPStatus,
				},
			},
		},
	}

	writeScrubbedBundleFile(t, dir, probe.Name+".json", bundle, apiKey)
}

func writeScrubbedBundleFile(t *testing.T, dir, filename string, bundle conformance.FixtureBundle, apiKey string) {
	t.Helper()
	raw, err := json.MarshalIndent(bundle, "", "  ")
	require.NoError(t, err)
	raw = append(raw, '\n')
	require.NoError(t, conformance.AssertFixtureBytesSecretFree(raw, apiKey))
	outPath := filepath.Join(dir, filename)
	require.NoError(t, os.WriteFile(outPath, raw, 0600))
	t.Logf("wrote scrubbed fixture: %s", outPath)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
