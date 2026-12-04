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

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubPricingService struct {
	exportCalls int
	exportRes   *hubclient.PricingExportResult
	exportErr   error
	importCalls []hubclient.PricingImportOptions
	importRes   func(ctx context.Context, opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error)
}

func (s *stubPricingService) ExportConfig(_ context.Context) (*hubclient.PricingExportResult, error) {
	s.exportCalls++
	return s.exportRes, s.exportErr
}

func (s *stubPricingService) ImportConfig(ctx context.Context, _ []byte, opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
	s.importCalls = append(s.importCalls, opts)
	if s.importRes != nil {
		return s.importRes(ctx, opts)
	}
	return &hubclient.PricingImportResponse{DryRun: opts.DryRun}, nil
}

func withStubPricingClient(t *testing.T, stub hubclient.PricingService) {
	t.Helper()
	prev := pricingAdminClientLoader
	pricingAdminClientLoader = func() (hubclient.PricingService, error) {
		return stub, nil
	}
	t.Cleanup(func() { pricingAdminClientLoader = prev })
}

func newTestAdminPricingCmd(in string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	var outBuf, errBuf bytes.Buffer
	c := &cobra.Command{}
	c.SetOut(&outBuf)
	c.SetErr(&errBuf)
	c.SetIn(strings.NewReader(in))
	c.SetContext(context.Background())
	return c, &outBuf, &errBuf
}

func TestAdminPricingExport_StdoutFileAndInvalidWarning(t *testing.T) {
	valid := false
	raw := []byte(`{"format":"scion.pricing-config","version":1,"source":{"hub_revision":3,"exported_at":"2026-12-03T00:00:00Z","config_valid":false,"config_error":"dangling alias"},"overrides":[],"aliases":[]}`)
	stub := &stubPricingService{
		exportRes: &hubclient.PricingExportResult{
			Document: &pricing.ConfigDocument{
				Format:  pricing.ConfigFormat,
				Version: pricing.ConfigVersion,
				Source: &pricing.ConfigSource{
					HubRevision: 3,
					ConfigValid: &valid,
					ConfigError: "dangling\x1b[31m alias",
				},
			},
			Raw:         raw,
			ETag:        `"rev-3"`,
			ConfigValid: false,
		},
	}
	withStubPricingClient(t, stub)

	// 1. Export to stdout prints pretty JSON and warns on stderr.
	adminPricingExportOutput = ""
	c, outBuf, errBuf := newTestAdminPricingCmd("")
	require.NoError(t, runAdminPricingExport(c, nil))
	assert.Contains(t, outBuf.String(), `"scion.pricing-config"`)
	assert.Contains(t, errBuf.String(), "Warning:")
	assert.Contains(t, errBuf.String(), `"dangling\x1b[31m alias"`)
	assert.NotContains(t, errBuf.String(), "\x1b[31m", "config_error must be quoted to prevent ANSI escape injection")

	// 2. Export to -o file writes via privatefs.
	outFile := filepath.Join(t.TempDir(), "pricing.json")
	adminPricingExportOutput = outFile
	t.Cleanup(func() { adminPricingExportOutput = "" })
	c2, outBuf2, errBuf2 := newTestAdminPricingCmd("")
	require.NoError(t, runAdminPricingExport(c2, nil))
	assert.Empty(t, outBuf2.String())
	assert.Contains(t, errBuf2.String(), outFile)
	written, err := os.ReadFile(outFile)
	require.NoError(t, err)
	assert.Contains(t, string(written), `"scion.pricing-config"`)
}

func TestAdminPricingImport_DryRunConfirmYesAndCancel(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(cfgFile, []byte(`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[]}`), 0o600))

	makeStub := func() *stubPricingService {
		return &stubPricingService{
			exportRes: &hubclient.PricingExportResult{
				ETag:        `"rev-4"`,
				ConfigValid: true,
			},
			importRes: func(_ context.Context, opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
				nextRev := int64(4)
				if !opts.DryRun {
					nextRev = 5
				}
				return &hubclient.PricingImportResponse{
					DryRun:           opts.DryRun,
					PreviousRevision: 4,
					PricingRevision:  nextRev,
					Diff: hubclient.PricingImportDiff{
						Overrides: hubclient.PricingImportDiffSection{
							Added:     1,
							AddedKeys: []string{"claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z"},
						},
						Aliases: hubclient.PricingImportDiffSection{
							Removed:     1,
							RemovedKeys: []string{"old-alias"},
						},
					},
				}, nil
			},
		}
	}

	// 1. --dry-run calls dry-run only and prints diff.
	stub := makeStub()
	withStubPricingClient(t, stub)
	adminPricingImportDryRun = true
	adminPricingImportYes = false
	c, outBuf, _ := newTestAdminPricingCmd("")
	require.NoError(t, runAdminPricingImport(c, []string{cfgFile}))
	require.Len(t, stub.importCalls, 1)
	assert.True(t, stub.importCalls[0].DryRun)
	assert.Equal(t, `"rev-4"`, stub.importCalls[0].IfMatch)
	assert.Contains(t, outBuf.String(), "+1 added")
	assert.Contains(t, outBuf.String(), "-1 removed")
	assert.Contains(t, outBuf.String(), "Dry run complete")

	// 2. Interactive cancel ("n") does NOT apply.
	stub = makeStub()
	withStubPricingClient(t, stub)
	adminPricingImportDryRun = false
	adminPricingImportYes = false
	c, outBuf, _ = newTestAdminPricingCmd("n\n")
	require.NoError(t, runAdminPricingImport(c, []string{cfgFile}))
	require.Len(t, stub.importCalls, 1)
	assert.Contains(t, outBuf.String(), "Apply pricing configuration? [y/N]:")
	assert.Contains(t, outBuf.String(), "Import cancelled")

	// 3. Interactive confirm ("y") runs dry-run then apply.
	stub = makeStub()
	withStubPricingClient(t, stub)
	adminPricingImportDryRun = false
	adminPricingImportYes = false
	c, outBuf, _ = newTestAdminPricingCmd("y\n")
	require.NoError(t, runAdminPricingImport(c, []string{cfgFile}))
	require.Len(t, stub.importCalls, 2)
	assert.True(t, stub.importCalls[0].DryRun)
	assert.False(t, stub.importCalls[1].DryRun)
	assert.Equal(t, `"rev-4"`, stub.importCalls[1].IfMatch)
	assert.Contains(t, outBuf.String(), "revision 4 -> 5")
	assert.Contains(t, outBuf.String(), "prospectively")

	// 4. --yes skips confirmation prompt and applies.
	stub = makeStub()
	withStubPricingClient(t, stub)
	adminPricingImportDryRun = false
	adminPricingImportYes = true
	t.Cleanup(func() {
		adminPricingImportDryRun = false
		adminPricingImportYes = false
	})
	c, outBuf, _ = newTestAdminPricingCmd("")
	require.NoError(t, runAdminPricingImport(c, []string{cfgFile}))
	require.Len(t, stub.importCalls, 2)
	assert.NotContains(t, outBuf.String(), "Apply pricing configuration?")
	assert.Contains(t, outBuf.String(), "revision 4 -> 5")
}

func TestAdminPricingImport_RendersValidationLocations(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "bad.json")
	require.NoError(t, os.WriteFile(cfgFile, []byte(`{}`), 0o600))

	stub := &stubPricingService{
		exportRes: &hubclient.PricingExportResult{ETag: `"rev-0"`, ConfigValid: true},
		importRes: func(_ context.Context, opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
			return nil, &hubclient.PricingImportValidationError{
				StatusCode: 400,
				Code:       "validation_error",
				Message:    "validation failed",
				Problems: []pricing.ConfigProblem{
					{Location: "", Message: "document must be a JSON object"},
					{Location: "/overrides/0/input_per_1m", Message: "negative rate"},
					{Location: "/aliases/1/model_key", Message: "unknown model"},
				},
			}
		},
	}
	withStubPricingClient(t, stub)
	adminPricingImportDryRun = false
	adminPricingImportYes = true
	t.Cleanup(func() { adminPricingImportYes = false })

	c, _, errBuf := newTestAdminPricingCmd("")
	err := runAdminPricingImport(c, []string{cfgFile})
	require.Error(t, err)
	assert.Contains(t, errBuf.String(), `(document): "document must be a JSON object"`)
	assert.Contains(t, errBuf.String(), `"/overrides/0/input_per_1m": "negative rate"`)
	assert.Contains(t, errBuf.String(), `"/aliases/1/model_key": "unknown model"`)
}

func TestAdminPricingImport_QuotesDiffKeysAgainstTerminalInjection(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(cfgFile, []byte(`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[]}`), 0o600))

	stub := &stubPricingService{
		exportRes: &hubclient.PricingExportResult{ETag: `"rev-0"`, ConfigValid: true},
		importRes: func(_ context.Context, opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
			return &hubclient.PricingImportResponse{
				DryRun:           true,
				PreviousRevision: 0,
				PricingRevision:  0,
				Diff: hubclient.PricingImportDiff{
					Aliases: hubclient.PricingImportDiffSection{
						Added:     1,
						AddedKeys: []string{"evil\x1b[1A\x1b[2K\nfake"},
					},
				},
			}, nil
		},
	}
	withStubPricingClient(t, stub)
	adminPricingImportDryRun = true
	adminPricingImportYes = false
	t.Cleanup(func() { adminPricingImportDryRun = false })

	c, outBuf, _ := newTestAdminPricingCmd("")
	require.NoError(t, runAdminPricingImport(c, []string{cfgFile}))
	out := outBuf.String()
	assert.NotContains(t, out, "\x1b", "CLI output must never emit raw ESC bytes")
	assert.Contains(t, out, `"evil\x1b[1A\x1b[2K\nfake"`)
}

type delayedReader struct {
	delay time.Duration
	r     *strings.Reader
	slept bool
}

func (d *delayedReader) Read(p []byte) (int, error) {
	if !d.slept {
		time.Sleep(d.delay)
		d.slept = true
	}
	return d.r.Read(p)
}

func TestAdminPricingImport_FreshContextAfterSlowConfirmation(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(cfgFile, []byte(`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[]}`), 0o600))

	prevTimeout := adminPricingRequestTimeout
	adminPricingRequestTimeout = 50 * time.Millisecond
	t.Cleanup(func() {
		adminPricingRequestTimeout = prevTimeout
		adminPricingImportDryRun = false
		adminPricingImportYes = false
		adminPricingImportUseCurrentRev = false
	})

	stub := &stubPricingService{
		exportRes: &hubclient.PricingExportResult{ETag: `"rev-2"`, ConfigValid: true},
		importRes: func(ctx context.Context, opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			next := int64(2)
			if !opts.DryRun {
				next = 3
			}
			return &hubclient.PricingImportResponse{DryRun: opts.DryRun, PreviousRevision: 2, PricingRevision: next}, nil
		},
	}
	withStubPricingClient(t, stub)
	adminPricingImportDryRun = false
	adminPricingImportYes = false
	adminPricingImportUseCurrentRev = false

	c, outBuf, _ := newTestAdminPricingCmd("")
	// Delay confirmation longer than adminPricingRequestTimeout (120ms > 50ms).
	c.SetIn(&delayedReader{delay: 120 * time.Millisecond, r: strings.NewReader("y\n")})

	require.NoError(t, runAdminPricingImport(c, []string{cfgFile}))
	require.Len(t, stub.importCalls, 2)
	assert.Contains(t, outBuf.String(), "revision 2 -> 3")
}

func TestAdminPricingImport_SourceHubRevisionCASAndOverrideFlag(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "exported.json")
	require.NoError(t, os.WriteFile(cfgFile, []byte(`{
		"format": "scion.pricing-config",
		"version": 1,
		"source": {"hub_revision": 7, "exported_at": "2026-12-03T00:00:00Z"},
		"overrides": [],
		"aliases": []
	}`), 0o600))

	t.Cleanup(func() {
		adminPricingImportDryRun = false
		adminPricingImportYes = false
		adminPricingImportUseCurrentRev = false
	})

	// 1. Default uses source.hub_revision ("rev-7") without calling ExportConfig,
	// and translates 412 into actionable guidance.
	stub := &stubPricingService{
		exportRes: &hubclient.PricingExportResult{ETag: `"rev-9"`, ConfigValid: true},
		importRes: func(_ context.Context, opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
			if opts.IfMatch == `"rev-7"` {
				return nil, &apiclient.APIError{StatusCode: 412, Code: "revision_conflict", Message: "stale"}
			}
			return &hubclient.PricingImportResponse{DryRun: opts.DryRun, PreviousRevision: 9, PricingRevision: 10}, nil
		},
	}
	withStubPricingClient(t, stub)
	adminPricingImportDryRun = false
	adminPricingImportYes = true
	adminPricingImportUseCurrentRev = false

	c, _, _ := newTestAdminPricingCmd("")
	err := runAdminPricingImport(c, []string{cfgFile})
	require.Error(t, err)
	assert.Equal(t, 0, stub.exportCalls, "should not fetch export when source.hub_revision is used")
	assert.Contains(t, err.Error(), "changed on the Hub since this file was exported")
	assert.Contains(t, err.Error(), "--use-current-revision")

	// 2. --use-current-revision fetches current revision ("rev-9") and succeeds.
	adminPricingImportUseCurrentRev = true
	c2, outBuf2, _ := newTestAdminPricingCmd("")
	require.NoError(t, runAdminPricingImport(c2, []string{cfgFile}))
	assert.Equal(t, 1, stub.exportCalls)
	assert.Contains(t, outBuf2.String(), "revision 9 -> 10")
}

func TestAdminPricing_CLIModeAndWindowsGate(t *testing.T) {
	assert.False(t, agentAllowed["admin"], "admin must remain human-mode only")
	assert.False(t, agentAllowed["admin.pricing"], "admin.pricing must remain human-mode only")
	assert.False(t, agentAllowed["admin.pricing.export"], "admin.pricing.export must remain human-mode only")
	assert.False(t, agentAllowed["admin.pricing.import"], "admin.pricing.import must remain human-mode only")

	assert.True(t, windowsAllowed["admin.pricing"])
	assert.True(t, windowsAllowed["admin.pricing.export"])
	assert.True(t, windowsAllowed["admin.pricing.import"])
}

func TestAdminPricingImport_RendersChangedDetailsAndZeroRateWarningsQuoted(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "pricing.json")
	require.NoError(t, os.WriteFile(cfgFile, []byte(`{"format":"scion.pricing-config","version":1,"overrides":[],"aliases":[]}`), 0o600))
	stub := &stubPricingService{
		exportRes: &hubclient.PricingExportResult{ETag: `"rev-1"`, ConfigValid: true},
		importRes: func(_ context.Context, opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
			return &hubclient.PricingImportResponse{
				DryRun:           opts.DryRun,
				PreviousRevision: 1,
				PricingRevision:  1,
				Diff: hubclient.PricingImportDiff{
					Overrides: hubclient.PricingImportDiffSection{
						Added:       1,
						Changed:     1,
						AddedKeys:   []string{"added-zero|default|0|100|2026-12-01T00:00:00Z"},
						ChangedKeys: []string{"claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z"},
						AddedDetails: []hubclient.PricingImportAddedRow{
							{
								Key: "added-zero|default|0|100|2026-12-01T00:00:00Z",
								Fields: []hubclient.PricingImportAddedField{
									{Field: "input_per_1m", Value: "15"},
									{Field: "output_per_1m", Value: "0", ZeroRate: true},
								},
							},
						},
						ChangedDetails: []hubclient.PricingImportRowChange{
							{
								Key: "claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z",
								Changes: []hubclient.PricingImportFieldChange{
									{Field: "input_per_1m", Old: "3", New: "0", ZeroRate: true},
									{Field: "notes", Old: "old\x1b[31mnote", New: "new\nnote"},
								},
							},
						},
						ZeroRateKeys: []string{
							"added-zero|default|0|100|2026-12-01T00:00:00Z",
							"claude-sonnet-4-6|default|0|100|2026-12-01T00:00:00Z",
						},
					},
				},
			}, nil
		},
	}
	withStubPricingClient(t, stub)
	adminPricingImportDryRun = true
	adminPricingImportYes = false
	adminPricingImportUseCurrentRev = false

	c, outBuf, _ := newTestAdminPricingCmd("")
	require.NoError(t, runAdminPricingImport(c, []string{cfgFile}))

	out := outBuf.String()
	assert.Contains(t, out, `+ "added-zero|default|0|100|2026-12-01T00:00:00Z" [WARNING: rate set to 0]`)
	assert.Contains(t, out, `      input_per_1m: "15"`)
	assert.Contains(t, out, `      output_per_1m: "0" [WARNING: rate set to 0]`)
	assert.Contains(t, out, `input_per_1m: "3" -> "0" [WARNING: rate set to 0]`)
	assert.Contains(t, out, `notes: "old\x1b[31mnote" -> "new\nnote"`)
	assert.NotContains(t, out, "\x1b[31m", "raw ANSI escape must not appear in rendered diff values")
}
