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

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/pricing"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubPricingService struct {
	exportRes   *hubclient.PricingExportResult
	exportErr   error
	importCalls []hubclient.PricingImportOptions
	importRes   func(opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error)
}

func (s *stubPricingService) ExportConfig(_ context.Context) (*hubclient.PricingExportResult, error) {
	return s.exportRes, s.exportErr
}

func (s *stubPricingService) ImportConfig(_ context.Context, _ []byte, opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
	s.importCalls = append(s.importCalls, opts)
	if s.importRes != nil {
		return s.importRes(opts)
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
					ConfigError: "dangling alias",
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
	assert.Contains(t, errBuf.String(), "dangling alias")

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
			importRes: func(opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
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
		importRes: func(opts hubclient.PricingImportOptions) (*hubclient.PricingImportResponse, error) {
			return nil, &hubclient.PricingImportValidationError{
				StatusCode: 400,
				Code:       "validation_error",
				Message:    "validation failed",
				Problems: []pricing.ConfigProblem{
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
	assert.Contains(t, errBuf.String(), "/overrides/0/input_per_1m: negative rate")
	assert.Contains(t, errBuf.String(), "/aliases/1/model_key: unknown model")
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
