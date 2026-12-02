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

package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// BatchAttestationKey uniquely identifies a provider configuration before
// dispatch (A2.1 §9 addendum 4a, arch-policy-chain I-2 ruling). Any change to
// Adapter, AdapterVersion, Model, Endpoint, Location, or request-shaping
// instance options invalidates the match and reverts the configuration to
// singleton evaluation until re-attested.
type BatchAttestationKey struct {
	Adapter        string `json:"adapter"`
	AdapterVersion string `json:"adapter_version"`
	Model          string `json:"model"`
	Endpoint       string `json:"endpoint,omitempty"`
	Location       string `json:"location,omitempty"`
	OptionsDigest  string `json:"options_digest,omitempty"`
}

// BatchAttestation records benchmark-backed multi-question batching eligibility
// for one pre-dispatch configuration (A2.1 §9.4, 4a–4c).
type BatchAttestation struct {
	Key                 BatchAttestationKey `json:"key"`
	MaxQuestions        int                 `json:"max_questions"`
	ManifestSHA256      string              `json:"manifest_sha256"`
	ExpectedServedModel string              `json:"expected_served_model,omitempty"`
}

// BatchAttester is an optional interface implemented by provider Adapters that
// declare attested multi-question batching configurations.
type BatchAttester interface {
	BatchAttestations() []BatchAttestation
}

// isNonRequestShapingOption reports whether an instance Option key is reviewed
// transport/auth metadata that does not shape the outbound model request.
// Fail-closed: every other key (including unknown options) enters OptionsDigest.
func isNonRequestShapingOption(key string) bool {
	return key == OptionSecretScope
}

// CanonicalRequestShapingOptions returns a canonical sha256 hex digest of all
// request-shaping options in opts (excluding the explicit non-shaping allow-list),
// or "" when no request-shaping options are present. Fail-closed (R2): any
// unknown extra option produces a non-empty digest so unattested option
// combinations run singleton.
func CanonicalRequestShapingOptions(opts map[string]string) string {
	if len(opts) == 0 {
		return ""
	}
	keys := make([]string, 0, len(opts))
	for k := range opts {
		if isNonRequestShapingOption(k) {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		v := opts[k]
		_, _ = fmt.Fprintf(h, "%d:%s=%d:%s;", len(k), k, len(v), v)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NormalizeAttestationEndpoint returns the canonical origin for configuredEndpoint,
// falling back to adapter's DefaultEndpoint (when adapter implements
// EndpointDefaulter and configuredEndpoint is empty). Returns "" when neither
// is set.
func NormalizeAttestationEndpoint(adapter Adapter, configuredEndpoint string) string {
	raw := strings.TrimSpace(configuredEndpoint)
	if raw == "" && adapter != nil {
		if defaulter, ok := adapter.(EndpointDefaulter); ok {
			raw = strings.TrimSpace(defaulter.DefaultEndpoint())
		}
	}
	if raw == "" {
		return ""
	}
	if canon, err := CanonicalOrigin(raw); err == nil {
		return canon
	}
	return strings.TrimRight(raw, "/")
}

// PreDispatchAttestationKey builds the pre-dispatch BatchAttestationKey for
// adapter and inst.
func PreDispatchAttestationKey(adapter Adapter, inst InstanceView) BatchAttestationKey {
	if adapter == nil {
		return BatchAttestationKey{}
	}
	return BatchAttestationKey{
		Adapter:        strings.TrimSpace(adapter.Name()),
		AdapterVersion: strings.TrimSpace(adapter.Version()),
		Model:          strings.TrimSpace(inst.Model),
		Endpoint:       NormalizeAttestationEndpoint(adapter, inst.Endpoint),
		Location:       strings.ToLower(strings.TrimSpace(inst.Location)),
		OptionsDigest:  CanonicalRequestShapingOptions(inst.Options),
	}
}

// LookupBatchAttestation returns the matching BatchAttestation for (adapter, inst),
// or (zero, false) when adapter does not implement BatchAttester or no record
// matches the pre-dispatch key with a positive MaxQuestions.
func LookupBatchAttestation(adapter Adapter, inst InstanceView) (BatchAttestation, bool) {
	if adapter == nil {
		return BatchAttestation{}, false
	}
	attester, ok := adapter.(BatchAttester)
	if !ok {
		return BatchAttestation{}, false
	}
	want := PreDispatchAttestationKey(adapter, inst)
	if want.Adapter == "" || want.AdapterVersion == "" || want.Model == "" {
		return BatchAttestation{}, false
	}
	for _, rec := range attester.BatchAttestations() {
		if rec.Key == want && rec.MaxQuestions > 0 {
			return rec, true
		}
	}
	return BatchAttestation{}, false
}
