// Copyright 2026 The Scion Authors.

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/scionfs"
)

const telemetryGCPCredentialsFileName = "telemetry-gcp-credentials.json"

// Only enabled Claude selects a native metrics exporter by receiver backend.
// Other provisioners and disabled Claude keep the original staged environment.
func nativeTelemetryProvisionEnvForHarness(name, home string, telemetry *api.TelemetryConfig, env map[string]string, secrets []api.ResolvedSecret) (map[string]string, error) {
	if name != "claude" || telemetry == nil || (telemetry.Enabled != nil && !*telemetry.Enabled) {
		return env, nil
	}
	return nativeTelemetryProvisionEnv(home, telemetry, env, secrets)
}

// nativeTelemetryProvisionEnv stages the effective backend for native harness
// provisioning. Runtime GCP credential projection happens after provisioners
// run, so a nonsecret hint is needed to prevent a logs-first harness from
// accidentally enabling metrics against a GCP receiver.
func nativeTelemetryProvisionEnv(home string, telemetry *api.TelemetryConfig, env map[string]string, secrets []api.ResolvedSecret) (map[string]string, error) {
	for _, secret := range secrets {
		if secret.Type == "file" && strings.HasSuffix(filepath.Clean(secret.Target), filepath.Join(".scion", telemetryGCPCredentialsFileName)) && secret.Name != "scion-telemetry-gcp-credentials" {
			// A differently named file secret can materialize the receiver's
			// well-known credential path after provisioner execution.
			return nil, fmt.Errorf("late telemetry credential file target")
		}
		if secret.Type != "environment" && secret.Type != "" {
			continue
		}
		if secret.Target == "SCION_TELEMETRY_CLOUD_PROVIDER" || secret.Target == "SCION_OTEL_GCP_CREDENTIALS" {
			// Runtime projects these values only after provisioning. Their
			// values cannot be used to choose a native exporter safely.
			return nil, fmt.Errorf("late telemetry backend secret target: %s", secret.Target)
		}
	}
	staged := make(map[string]string, len(env)+1)
	for key, value := range env {
		staged[key] = value
	}
	const providerKey = "SCION_TELEMETRY_CLOUD_PROVIDER"
	configured := ""
	if telemetry != nil && telemetry.Cloud != nil {
		configured = telemetry.Cloud.Provider
	}
	provided := staged[providerKey]
	if configured != "" && provided != "" && configured != provided {
		return nil, fmt.Errorf("conflicting telemetry cloud provider")
	}
	if provided != "" {
		return staged, nil
	}
	if configured != "" {
		staged[providerKey] = configured
		return staged, nil
	}
	for _, secret := range secrets {
		if secret.Name == "scion-telemetry-gcp-credentials" && secret.Type == "file" {
			staged[providerKey] = "gcp"
			return staged, nil
		}
	}
	hasCredFile := false
	if scionDir, err := scionfs.OpenBelow(home, ".scion", scionfs.Options{Policy: scionfs.PolicyProjectReadOnly}); err == nil {
		fi, statErr := scionDir.Lstat(telemetryGCPCredentialsFileName)
		_ = scionDir.Close()
		if statErr == nil {
			if scionfs.IsSymlinkOrReparse(fi.Mode()) {
				return nil, fmt.Errorf("cannot inspect telemetry credential indicator: %w", scionfs.ErrSymlink)
			}
			if !fi.Mode().IsRegular() {
				return nil, fmt.Errorf("cannot inspect telemetry credential indicator: %w", scionfs.ErrNotRegular)
			}
			hasCredFile = true
		} else if !errors.Is(statErr, fs.ErrNotExist) {
			return nil, fmt.Errorf("cannot inspect telemetry credential indicator: %w", statErr)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("cannot inspect telemetry credential indicator: %w", err)
	}
	if staged["SCION_OTEL_GCP_CREDENTIALS"] != "" || hasCredFile {
		staged[providerKey] = "gcp"
		return staged, nil
	}
	if (telemetry != nil && telemetry.Cloud != nil && telemetry.Cloud.Endpoint != "") || staged["SCION_OTEL_ENDPOINT"] != "" {
		staged[providerKey] = "otlp"
	}
	return staged, nil
}
