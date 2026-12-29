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

//go:build !no_sqlite

package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/google/uuid"
)

func TestAppManifestV1_ValidAndRejections(t *testing.T) {
	valid := `{
		"schemaVersion": 1,
		"entry": "index.html",
		"actions": [{
			"name": "explainVariance",
			"label": "Explain variance",
			"mode": "typed",
			"input": {
				"quarter": {"enum": ["Q1", "Q2", "Q3", "Q4"]},
				"includeNotes": {"type": "boolean"},
				"limit": {"type": "integer", "minimum": 1, "maximum": 100},
				"filter": {"type": "string", "maxLength": 120}
			},
			"output": {
				"explanation": {"type": "string", "maxLength": 2000}
			}
		}]
	}`
	contract, digest, contractJSON, err := ParseAndValidateAppManifest([]byte(valid), "index.html")
	if err != nil {
		t.Fatalf("expected valid manifest, got error: %v", err)
	}
	wantSum := sha256.Sum256([]byte(valid))
	if digest != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("digest mismatch: got %s", digest)
	}
	if contractJSON == "" || len(contract.Actions) != 1 || contract.Actions[0].Name != "explainVariance" {
		t.Fatalf("unexpected contract: %+v", contract)
	}

	// Valid payload + deterministic intent digest regardless of key order.
	p1, _, err := ValidateAppPayload([]byte(`{"filter":"seats","limit":10,"includeNotes":true,"quarter":"Q4"}`), contract.Actions[0].Input)
	if err != nil {
		t.Fatalf("ValidateAppPayload p1: %v", err)
	}
	p2, _, err := ValidateAppPayload([]byte(`{"quarter":"Q4","includeNotes":true,"limit":10,"filter":"seats"}`), contract.Actions[0].Input)
	if err != nil {
		t.Fatalf("ValidateAppPayload p2: %v", err)
	}
	if p1 != p2 {
		t.Fatalf("canonical payload not deterministic: %s vs %s", p1, p2)
	}
	d1 := ComputeAppIntentDigest("ver-1", "agent-1", digest, "explainVariance", p1)
	d2 := ComputeAppIntentDigest("ver-1", "agent-1", digest, "explainVariance", p2)
	if d1 != d2 {
		t.Fatalf("intent digest mismatch: %s vs %s", d1, d2)
	}

	cases := []struct {
		name string
		raw  string
	}{
		{"wrong schemaVersion", `{"schemaVersion":2,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`},
		{"entry mismatch", `{"schemaVersion":1,"entry":"other.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`},
		{"unknown root member", `{"schemaVersion":1,"entry":"index.html","extra":true,"actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`},
		{"duplicate root key", `{"schemaVersion":1,"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`},
		{"duplicate action name", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}},{"name":"a","label":"B","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`},
		{"invalid identifier", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"1bad","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`},
		{"external ref", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"$ref":"https://evil.example/schema"}},"output":{"y":{"type":"boolean"}}}]}`},
		{"invalid int range", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"integer","minimum":10,"maximum":5}},"output":{"y":{"type":"boolean"}}}]}`},
		{"int out of 32-bit bounds", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"integer","minimum":0,"maximum":2147483648}},"output":{"y":{"type":"boolean"}}}]}`},
		{"duplicate enum values", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"enum":["Q1","Q1"]}},"output":{"y":{"type":"boolean"}}}]}`},
		{"both type and enum", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"string","enum":["Q1"]}},"output":{"y":{"type":"boolean"}}}]}`},
		{"string maxLength > 2000", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"string","maxLength":2001}},"output":{"y":{"type":"boolean"}}}]}`},
		{"empty output object", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","input":{},"output":{}}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := ParseAndValidateAppManifest([]byte(tc.raw), "index.html"); !errors.Is(err, ErrInvalidAppManifest) {
				t.Fatalf("expected ErrInvalidAppManifest, got %v", err)
			}
		})
	}

	// Duplicate JSON key in payload must be rejected.
	if _, _, err := ValidateAppPayload([]byte(`{"explanation":"a","explanation":"b"}`), contract.Actions[0].Output); !errors.Is(err, ErrInvalidAppPayload) {
		t.Fatalf("expected duplicate payload key error, got %v", err)
	}
	// Nested object in payload must be rejected.
	if _, _, err := ValidateAppPayload([]byte(`{"explanation":{"nested":true}}`), contract.Actions[0].Output); !errors.Is(err, ErrInvalidAppPayload) {
		t.Fatalf("expected nested payload error, got %v", err)
	}
	// Oversized payload (>16 KiB) must return ErrAppPayloadTooLarge.
	huge := `{"explanation":"` + strings.Repeat("a", MaxAppPayloadBytes+10) + `"}`
	if _, _, err := ValidateAppPayload([]byte(huge), contract.Actions[0].Output); !errors.Is(err, ErrAppPayloadTooLarge) {
		t.Fatalf("expected ErrAppPayloadTooLarge, got %v", err)
	}
}

func TestAppManifestV1_PreferredPlacement(t *testing.T) {
	baseAction := `[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]`

	// Omitted preferredPlacement must stay empty and be omitted from canonical JSON.
	omittedRaw := `{"schemaVersion":1,"entry":"index.html","actions":` + baseAction + `}`
	omittedContract, _, omittedJSON, err := ParseAndValidateAppManifest([]byte(omittedRaw), "index.html")
	if err != nil {
		t.Fatalf("omitted preferredPlacement: %v", err)
	}
	if omittedContract.PreferredPlacement != "" {
		t.Fatalf("expected empty PreferredPlacement when omitted, got %q", omittedContract.PreferredPlacement)
	}
	if strings.Contains(omittedJSON, "preferredPlacement") {
		t.Fatalf("expected preferredPlacement omitted from canonical JSON, got %s", omittedJSON)
	}

	// Each allowlisted value must parse, serialize, and round-trip cleanly.
	for _, want := range []string{
		AppPreferredPlacementInline,
		AppPreferredPlacementSidePanel,
		AppPreferredPlacementFullscreen,
	} {
		t.Run("valid/"+want, func(t *testing.T) {
			raw := `{"schemaVersion":1,"entry":"index.html","preferredPlacement":"` + want + `","actions":` + baseAction + `}`
			contract, _, contractJSON, err := ParseAndValidateAppManifest([]byte(raw), "index.html")
			if err != nil {
				t.Fatalf("ParseAndValidateAppManifest(%q): %v", want, err)
			}
			if contract.PreferredPlacement != want {
				t.Fatalf("PreferredPlacement = %q, want %q", contract.PreferredPlacement, want)
			}
			v := &AppVersion{ContractJSON: contractJSON}
			rt, err := v.ParseContract()
			if err != nil {
				t.Fatalf("ParseContract: %v", err)
			}
			if rt.PreferredPlacement != want {
				t.Fatalf("round-trip PreferredPlacement = %q, want %q", rt.PreferredPlacement, want)
			}
		})
	}

	// Invalid, null, empty, duplicate, and non-string values must be rejected.
	invalidCases := []struct {
		name string
		raw  string
	}{
		{"null", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":null,"actions":` + baseAction + `}`},
		{"empty", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":"","actions":` + baseAction + `}`},
		{"whitespace", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":" inline ","actions":` + baseAction + `}`},
		{"uppercase", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":"INLINE","actions":` + baseAction + `}`},
		{"hyphenated", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":"side-panel","actions":` + baseAction + `}`},
		{"unrecognized", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":"modal","actions":` + baseAction + `}`},
		{"tool_name", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":"open_app","actions":` + baseAction + `}`},
		{"url", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":"https://example.com","actions":` + baseAction + `}`},
		{"number", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":1,"actions":` + baseAction + `}`},
		{"boolean", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":true,"actions":` + baseAction + `}`},
		{"object", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":{},"actions":` + baseAction + `}`},
		{"array", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":["inline"],"actions":` + baseAction + `}`},
		{"duplicate", `{"schemaVersion":1,"entry":"index.html","preferredPlacement":"inline","preferredPlacement":"fullscreen","actions":` + baseAction + `}`},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if _, _, _, err := ParseAndValidateAppManifest([]byte(tc.raw), "index.html"); !errors.Is(err, ErrInvalidAppManifest) {
				t.Fatalf("expected ErrInvalidAppManifest for %s, got %v", tc.name, err)
			}
		})
	}
}

func TestAppManifestV1_ActionConfirmation(t *testing.T) {
	// 1. Omitted confirmation produces byte-identical contract_json and manifest_digest.
	omittedRaw := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]}`
	omittedContract, omittedDigest, omittedJSON, err := ParseAndValidateAppManifest([]byte(omittedRaw), "index.html")
	if err != nil {
		t.Fatalf("omitted confirmation: %v", err)
	}
	wantSum := sha256.Sum256([]byte(omittedRaw))
	if omittedDigest != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("omitted manifest_digest = %q, want %q", omittedDigest, hex.EncodeToString(wantSum[:]))
	}
	wantOmittedJSON := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"kind":"boolean","type":"boolean"}}}]}`
	if omittedJSON != wantOmittedJSON {
		t.Fatalf("omitted contract_json = %s, want %s", omittedJSON, wantOmittedJSON)
	}
	if omittedContract.Actions[0].Confirmation != "" {
		t.Fatalf("expected empty Confirmation when omitted, got %q", omittedContract.Actions[0].Confirmation)
	}
	if got := omittedContract.Actions[0].EffectiveConfirmation(); got != AppActionConfirmationDefault {
		t.Fatalf("EffectiveConfirmation() = %q, want %q", got, AppActionConfirmationDefault)
	}

	// 2. Each allowlisted confirmation value parses, serializes, and round-trips cleanly.
	for _, want := range []string{
		AppActionConfirmationDefault,
		AppActionConfirmationNone,
		AppActionConfirmationAlways,
	} {
		t.Run("valid/"+want, func(t *testing.T) {
			raw := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","confirmation":"` + want + `","input":{},"output":{"ok":{"type":"boolean"}}}]}`
			contract, digest, contractJSON, err := ParseAndValidateAppManifest([]byte(raw), "index.html")
			if err != nil {
				t.Fatalf("ParseAndValidateAppManifest(%q): %v", want, err)
			}
			if digest == omittedDigest {
				t.Fatalf("expected distinct manifest_digest when confirmation=%q is added", want)
			}
			if contract.Actions[0].Confirmation != want {
				t.Fatalf("Confirmation = %q, want %q", contract.Actions[0].Confirmation, want)
			}
			if got := contract.Actions[0].EffectiveConfirmation(); got != want {
				t.Fatalf("EffectiveConfirmation() = %q, want %q", got, want)
			}
			v := &AppVersion{ContractJSON: contractJSON}
			rt, err := v.ParseContract()
			if err != nil {
				t.Fatalf("ParseContract: %v", err)
			}
			if rt.Actions[0].Confirmation != want || rt.Actions[0].EffectiveConfirmation() != want {
				t.Fatalf("round-trip Confirmation = %q (effective %q), want %q", rt.Actions[0].Confirmation, rt.Actions[0].EffectiveConfirmation(), want)
			}
		})
	}

	// 3. EffectiveConfirmation fails closed to "always" on any unrecognized non-empty value.
	for _, unexpected := range []string{"never", "NONE", "prompt", "optional"} {
		a := AppActionContract{Name: "ping", Confirmation: unexpected}
		if got := a.EffectiveConfirmation(); got != AppActionConfirmationAlways {
			t.Fatalf("EffectiveConfirmation(%q) = %q, want %q", unexpected, got, AppActionConfirmationAlways)
		}
	}

	// 4. ModifyAppActionContract explicitly declares "always".
	mod := ModifyAppActionContract()
	if mod.Confirmation != AppActionConfirmationAlways || mod.EffectiveConfirmation() != AppActionConfirmationAlways {
		t.Fatalf("ModifyAppActionContract().Confirmation = %q (effective %q), want %q",
			mod.Confirmation, mod.EffectiveConfirmation(), AppActionConfirmationAlways)
	}

	// 5. Invalid values and unknown action members fail publish with ErrInvalidAppManifest.
	invalidCases := []struct {
		name    string
		raw     string
		wantSub string
	}{
		{"empty", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":"","input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"never", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":"never","input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"prompt", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":"prompt","input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"optional", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":"optional","input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"uppercase", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":"NONE","input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"whitespace", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":" none ","input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"null", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":null,"input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"bool_true", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":true,"input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"bool_false", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":false,"input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"number", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":123,"input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"object", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":{},"input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"array", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":["none"],"input":{},"output":{"ok":{"type":"boolean"}}}]}`, `actions[0].confirmation must be "default", "none", or "always"`},
		{"duplicate", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirmation":"none","confirmation":"always","input":{},"output":{"ok":{"type":"boolean"}}}]}`, `duplicate`},
		{"unknown_action_key", `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"a","label":"A","mode":"typed","confirm":"none","input":{},"output":{"ok":{"type":"boolean"}}}]}`, `unknown member`},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			_, _, _, err := ParseAndValidateAppManifest([]byte(tc.raw), "index.html")
			if !errors.Is(err, ErrInvalidAppManifest) {
				t.Fatalf("expected ErrInvalidAppManifest for %s, got %v", tc.name, err)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestAppHTTP_LoadProjectsActionConfirmation(t *testing.T) {
	ctx := context.Background()
	db, _ := testBackends()[0].open(t)
	st := NewStore(db, testBackends()[0].driver)
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	artID := uuid.NewString()
	verID := uuid.NewString()
	v := &Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: PrincipalKindAgent,
		CreatedByRef:  "agent-1",
		CreatedAt:     now,
		State:         VersionStatePending,
	}
	if err := st.CreatePending(ctx, &Artifact{
		ID:        artID,
		ScopeKind: ScopeKindProject,
		ScopeRef:  "proj-1",
		OwnerKind: PrincipalKindAgent,
		OwnerRef:  "agent-1",
		Title:     "Tic-Tac-Toe",
		CreatedAt: now,
		UpdatedAt: now,
	}, v, []File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("a", 64),
		MediaType: "text/html",
		Origin:    FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	manifestRaw := `{
		"schemaVersion": 1,
		"entry": "index.html",
		"actions": [
			{"name":"make_move","label":"Play cell","mode":"typed","confirmation":"none","input":{},"output":{"ok":{"type":"boolean"}}},
			{"name":"new_game","label":"New game","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}},
			{"name":"rematch","label":"Rematch","mode":"typed","confirmation":"default","input":{},"output":{"ok":{"type":"boolean"}}},
			{"name":"reset_scores","label":"Reset board & scores","mode":"typed","confirmation":"always","input":{},"output":{"ok":{"type":"boolean"}}}
		]
	}`
	_, digest, contractJSON, err := ParseAndValidateAppManifest([]byte(manifestRaw), "index.html")
	if err != nil {
		t.Fatalf("ParseAndValidateAppManifest: %v", err)
	}
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, 0, &AppVersionDecl{
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ManifestDigest: digest,
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}

	appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
		sum := sha256.Sum256(append([]byte("app:"), s...))
		return sum[:]
	})
	keys := AppBindingKeys{
		Ring:    keyring.Legacy("super-secret-ring-material-32bytes").Signing(),
		Purpose: appPurpose,
	}
	local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}
	host := &appTestHost{
		kind: PrincipalKindUser,
		ref:  "user-ada",
		perms: map[string]bool{
			PermissionRead:      true,
			PermissionAppInvoke: true,
		},
	}
	svc := NewService(host)
	svc.SetStore(st)
	svc.SetBlobStorage(local, "hub-1")
	svc.SetAppHost(&stubAppHost{enabled: true, keys: keys, ownerAvailability: AppOwnerAvailabilityAvailable})

	// 1. Unaware client (omitting capabilities) loading a policy-bearing version
	// must NOT receive an actionable binding.
	unawareReq := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load", bytes.NewBufferString(`{"seq":1,"mountId":"m1","surface":"web"}`))
	unawareRec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(unawareRec, unawareReq)
	if unawareRec.Code != http.StatusOK {
		t.Fatalf("unaware POST /app/load status = %d %s, want 200", unawareRec.Code, unawareRec.Body.String())
	}
	var unawareResp appLoadResponse
	if err := json.Unmarshal(unawareRec.Body.Bytes(), &unawareResp); err != nil {
		t.Fatalf("decode unaware load response: %v", err)
	}
	if unawareResp.Enabled || unawareResp.Binding != "" || len(unawareResp.Actions) != 0 {
		t.Fatalf("expected unaware client to get enabled=false with no binding/actions, got enabled=%v binding=%q actions=%d",
			unawareResp.Enabled, unawareResp.Binding, len(unawareResp.Actions))
	}

	// 2. Invalid capabilities payload is rejected with 400 bad_request.
	for _, badBody := range []string{
		`{"seq":1,"mountId":"m1","surface":"web","capabilities":"action_confirmation_v1"}`,
		`{"seq":1,"mountId":"m1","surface":"web","capabilities":[123]}`,
		`{"seq":1,"mountId":"m1","surface":"web","capabilities":[""]}`,
	} {
		badReq := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load", bytes.NewBufferString(badBody))
		badRec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("bad capabilities %s: status = %d, want 400", badBody, badRec.Code)
		}
	}

	// 3. Aware client advertising action_confirmation_v1 receives binding and projected policies.
	req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load", bytes.NewBufferString(`{"seq":1,"mountId":"m1","surface":"web","capabilities":["action_confirmation_v1"]}`))
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /app/load status = %d %s, want 200", rec.Code, rec.Body.String())
	}
	var resp appLoadResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode load response: %v", err)
	}
	if !resp.Enabled || resp.Binding == "" {
		t.Fatalf("expected aware client to get enabled=true with binding, got enabled=%v binding=%q", resp.Enabled, resp.Binding)
	}
	wantPolicies := map[string]string{
		"make_move":    AppActionConfirmationNone,
		"new_game":     "",
		"rematch":      AppActionConfirmationDefault,
		"reset_scores": AppActionConfirmationAlways,
	}
	if len(resp.Actions) != len(wantPolicies) {
		t.Fatalf("got %d actions, want %d", len(resp.Actions), len(wantPolicies))
	}
	for _, a := range resp.Actions {
		want, ok := wantPolicies[a.Name]
		if !ok {
			t.Fatalf("unexpected action %q", a.Name)
		}
		if a.Confirmation != want {
			t.Fatalf("action %q confirmation = %q, want %q", a.Name, a.Confirmation, want)
		}
	}
}

func TestAppManifestV1_RequiresActionConfirmationCapability(t *testing.T) {
	var nilContract *AppManifestContract
	if nilContract.RequiresActionConfirmationCapability() {
		t.Fatalf("nil contract must not require capability")
	}

	cases := []struct {
		name    string
		actions []AppActionContract
		want    bool
	}{
		{"empty", nil, false},
		{"omitted_only", []AppActionContract{{Name: "a"}}, false},
		{"default_only", []AppActionContract{{Name: "a", Confirmation: AppActionConfirmationDefault}}, false},
		{"omitted_and_default", []AppActionContract{{Name: "a"}, {Name: "b", Confirmation: AppActionConfirmationDefault}}, false},
		{"none_only", []AppActionContract{{Name: "a", Confirmation: AppActionConfirmationNone}}, true},
		{"always_only", []AppActionContract{{Name: "a", Confirmation: AppActionConfirmationAlways}}, true},
		{"unrecognized_fails_closed", []AppActionContract{{Name: "a", Confirmation: "unknown"}}, true},
		{"default_plus_always", []AppActionContract{{Name: "a", Confirmation: AppActionConfirmationDefault}, {Name: "b", Confirmation: AppActionConfirmationAlways}}, true},
		{"default_plus_none", []AppActionContract{{Name: "a", Confirmation: AppActionConfirmationDefault}, {Name: "b", Confirmation: AppActionConfirmationNone}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &AppManifestContract{Actions: tc.actions}
			if got := c.RequiresActionConfirmationCapability(); got != tc.want {
				t.Fatalf("RequiresActionConfirmationCapability() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAppHTTP_LoadActionConfirmationCapabilityGate(t *testing.T) {
	ctx := context.Background()
	db, _ := testBackends()[0].open(t)
	st := NewStore(db, testBackends()[0].driver)
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
		sum := sha256.Sum256(append([]byte("app:"), s...))
		return sum[:]
	})
	keys := AppBindingKeys{
		Ring:    keyring.Legacy("super-secret-ring-material-32bytes").Signing(),
		Purpose: appPurpose,
	}
	local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}
	host := &appTestHost{
		kind: PrincipalKindUser,
		ref:  "user-ada",
		perms: map[string]bool{
			PermissionRead:      true,
			PermissionAppInvoke: true,
		},
	}
	svc := NewService(host)
	svc.SetStore(st)
	svc.SetBlobStorage(local, "hub-1")
	svc.SetAppHost(&stubAppHost{enabled: true, keys: keys, ownerAvailability: AppOwnerAvailabilityAvailable})
	handler := svc.Handler()

	publishSingleAction := func(t *testing.T, manifestRaw string) string {
		t.Helper()
		now := time.Now().UTC().Truncate(time.Microsecond)
		artID := uuid.NewString()
		verID := uuid.NewString()
		v := &Version{
			ID:            verID,
			ArtifactID:    artID,
			Seq:           1,
			Kind:          VersionKindPublish,
			EntryPath:     "index.html",
			CreatedByKind: PrincipalKindAgent,
			CreatedByRef:  "agent-1",
			CreatedAt:     now,
			State:         VersionStatePending,
		}
		if err := st.CreatePending(ctx, &Artifact{
			ID:        artID,
			ScopeKind: ScopeKindProject,
			ScopeRef:  "proj-1",
			OwnerKind: PrincipalKindAgent,
			OwnerRef:  "agent-1",
			Title:     "Capability Gate Test",
			CreatedAt: now,
			UpdatedAt: now,
		}, v, []File{{
			VersionID: verID,
			Path:      "index.html",
			Size:      10,
			SHA256:    strings.Repeat("a", 64),
			MediaType: "text/html",
			Origin:    FileOriginUpload,
		}}, nil); err != nil {
			t.Fatalf("CreatePending: %v", err)
		}
		claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Hour))
		if err != nil {
			t.Fatalf("ClaimFinalize: %v", err)
		}
		_, digest, contractJSON, err := ParseAndValidateAppManifest([]byte(manifestRaw), "index.html")
		if err != nil {
			t.Fatalf("ParseAndValidateAppManifest: %v", err)
		}
		if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, 0, &AppVersionDecl{
			ProjectID:      "proj-1",
			OwnerAgentID:   "agent-1",
			ManifestDigest: digest,
			ContractJSON:   contractJSON,
		}); err != nil {
			t.Fatalf("FinalizeVersionWithApp: %v", err)
		}
		return artID
	}

	manifests := []struct {
		name          string
		raw           string
		requiresCap   bool
		wantProjected string
	}{
		{
			name:          "always_only",
			raw:           `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"reset_scores","label":"Reset","mode":"typed","confirmation":"always","input":{},"output":{"ok":{"type":"boolean"}}}]}`,
			requiresCap:   true,
			wantProjected: AppActionConfirmationAlways,
		},
		{
			name:          "none_only",
			raw:           `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"make_move","label":"Move","mode":"typed","confirmation":"none","input":{},"output":{"ok":{"type":"boolean"}}}]}`,
			requiresCap:   true,
			wantProjected: AppActionConfirmationNone,
		},
		{
			name:          "default_only",
			raw:           `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"rematch","label":"Rematch","mode":"typed","confirmation":"default","input":{},"output":{"ok":{"type":"boolean"}}}]}`,
			requiresCap:   false,
			wantProjected: AppActionConfirmationDefault,
		},
		{
			name:          "omitted_only",
			raw:           `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"new_game","label":"New game","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]}`,
			requiresCap:   false,
			wantProjected: "",
		},
	}

	capCases := []struct {
		name   string
		body   string
		hasCap bool
	}{
		{"absent", `{"seq":1,"mountId":"m1","surface":"web"}`, false},
		{"null", `{"seq":1,"mountId":"m1","surface":"web","capabilities":null}`, false},
		{"empty", `{"seq":1,"mountId":"m1","surface":"web","capabilities":[]}`, false},
		{"unknown", `{"seq":1,"mountId":"m1","surface":"web","capabilities":["other_cap"]}`, false},
		{"valid", `{"seq":1,"mountId":"m1","surface":"web","capabilities":["action_confirmation_v1"]}`, true},
		{"mixed_valid", `{"seq":1,"mountId":"m1","surface":"web","capabilities":["other_cap","action_confirmation_v1"]}`, true},
	}

	for _, mf := range manifests {
		artID := publishSingleAction(t, mf.raw)
		for _, cc := range capCases {
			t.Run(mf.name+"/"+cc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load", bytes.NewBufferString(cc.body))
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("POST /app/load status = %d %s, want 200", rec.Code, rec.Body.String())
				}
				var resp appLoadResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("decode load response: %v", err)
				}
				wantEnabled := !mf.requiresCap || cc.hasCap
				if resp.Enabled != wantEnabled {
					t.Fatalf("enabled = %v, want %v", resp.Enabled, wantEnabled)
				}
				if wantEnabled {
					if resp.Binding == "" {
						t.Fatalf("expected non-empty binding when enabled=true")
					}
					if len(resp.Actions) != 1 || resp.Actions[0].Confirmation != mf.wantProjected {
						t.Fatalf("actions = %+v, want 1 action with confirmation=%q", resp.Actions, mf.wantProjected)
					}
				} else {
					if resp.Binding != "" || len(resp.Actions) != 0 {
						t.Fatalf("expected empty binding and 0 actions when enabled=false, got binding=%q actions=%d",
							resp.Binding, len(resp.Actions))
					}
				}
			})
		}
	}
}

func TestAppManifestV1_ZeroInputAction(t *testing.T) {
	raw := `{
		"schemaVersion": 1,
		"entry": "index.html",
		"actions": [{
			"name": "get_state",
			"label": "Get state",
			"mode": "typed",
			"input": {},
			"output": {
				"status": {"type": "string", "maxLength": 200}
			}
		}]
	}`
	contract, digest, contractJSON, err := ParseAndValidateAppManifest([]byte(raw), "index.html")
	if err != nil {
		t.Fatalf("expected zero-input manifest to be valid, got error: %v", err)
	}
	if len(contract.Actions) != 1 || contract.Actions[0].Name != "get_state" {
		t.Fatalf("unexpected actions: %+v", contract.Actions)
	}
	if contract.Actions[0].Input == nil || len(contract.Actions[0].Input) != 0 {
		t.Fatalf("expected non-nil empty input schema, got %#v", contract.Actions[0].Input)
	}

	// Stored contract JSON must round-trip with a non-nil empty input map.
	var roundTrip AppManifestContract
	if err := json.Unmarshal([]byte(contractJSON), &roundTrip); err != nil {
		t.Fatalf("unmarshal contractJSON: %v", err)
	}
	if roundTrip.Actions[0].Input == nil || len(roundTrip.Actions[0].Input) != 0 {
		t.Fatalf("expected round-tripped empty input schema, got %#v", roundTrip.Actions[0].Input)
	}

	// Empty object payload validates to canonical "{}".
	canonical, validated, err := ValidateAppPayload([]byte(`{}`), roundTrip.Actions[0].Input)
	if err != nil {
		t.Fatalf("ValidateAppPayload empty object: %v", err)
	}
	if canonical != "{}" || len(validated) != 0 {
		t.Fatalf("unexpected canonical/validated: %q / %#v", canonical, validated)
	}

	// Deterministic intent digest for zero-input action.
	d1 := ComputeAppIntentDigest("ver-1", "agent-1", digest, "get_state", canonical)
	d2 := ComputeAppIntentDigest("ver-1", "agent-1", digest, "get_state", "{}")
	if d1 == "" || d1 != d2 {
		t.Fatalf("intent digest mismatch: %q vs %q", d1, d2)
	}

	// Extra fields must still be rejected on a zero-input action.
	if _, _, err := ValidateAppPayload([]byte(`{"extra":true}`), roundTrip.Actions[0].Input); !errors.Is(err, ErrInvalidAppPayload) {
		t.Fatalf("expected ErrInvalidAppPayload for extra field, got %v", err)
	}
	// Nil payload or nil schema must still be rejected.
	if _, _, err := ValidateAppPayloadMap(nil, roundTrip.Actions[0].Input); !errors.Is(err, ErrInvalidAppPayload) {
		t.Fatalf("expected ErrInvalidAppPayload for nil payload, got %v", err)
	}
	if _, _, err := ValidateAppPayloadMap(map[string]any{}, nil); !errors.Is(err, ErrInvalidAppPayload) {
		t.Fatalf("expected ErrInvalidAppPayload for nil schema, got %v", err)
	}
}

func TestAppBinding_SignVerifyRotateAndKeySeparation(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	// Missing / unconfigured key refuses signing and verifying.
	if _, _, err := SignAppBinding(AppBindingKeys{}, AppBindingClaims{}); !errors.Is(err, ErrAppBindingUnconfigured) {
		t.Fatalf("expected ErrAppBindingUnconfigured, got %v", err)
	}

	appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
		sum := sha256.Sum256(append([]byte("app:"), s...))
		return sum[:]
	})
	viewPurpose := keyring.NewPurpose("artifact_view_signing_key", func(s []byte) []byte {
		sum := sha256.Sum256(append([]byte("view:"), s...))
		return sum[:]
	})

	ring := keyring.Legacy("super-secret-ring-material-32bytes").Signing()
	appKeys := AppBindingKeys{Ring: ring, Purpose: appPurpose, Now: clock}
	viewKeysAsApp := AppBindingKeys{Ring: ring, Purpose: viewPurpose, Now: clock}

	claims := AppBindingClaims{
		ViewerID:       "user-ada",
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ArtifactID:     uuid.NewString(),
		VersionID:      uuid.NewString(),
		Seq:            1,
		ManifestDigest: "deadbeef",
		MountID:        "mount-1",
		Surface:        AppSurfaceWeb,
	}
	tok, exp, err := SignAppBinding(appKeys, claims)
	if err != nil {
		t.Fatalf("SignAppBinding: %v", err)
	}
	if exp.Sub(now) != AppBindingTTL {
		t.Fatalf("unexpected ttl: %v", exp.Sub(now))
	}

	got, err := VerifyAppBinding(appKeys, tok)
	if err != nil {
		t.Fatalf("VerifyAppBinding: %v", err)
	}
	if got.ViewerID != "user-ada" || got.MountID != "mount-1" {
		t.Fatalf("unexpected claims: %+v", got)
	}

	// Reused view key cannot verify app binding!
	if _, err := VerifyAppBinding(viewKeysAsApp, tok); !errors.Is(err, ErrAppBindingInvalid) {
		t.Fatalf("expected view key to fail verification, got %v", err)
	}

	// Expired binding is refused.
	now = now.Add(AppBindingTTL + time.Second)
	if _, err := VerifyAppBinding(appKeys, tok); !errors.Is(err, ErrAppBindingExpired) {
		t.Fatalf("expected ErrAppBindingExpired, got %v", err)
	}
}

func TestAppStore_LifecycleQuotasClaimsAndPurge(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)

			artID := uuid.NewString()
			verID := uuid.NewString()
			v := &Version{
				ID:            verID,
				ArtifactID:    artID,
				Seq:           1,
				Kind:          VersionKindPublish,
				EntryPath:     "index.html",
				CreatedByKind: PrincipalKindAgent,
				CreatedByRef:  "agent-1",
				CreatedAt:     now,
				State:         VersionStatePending,
			}
			if err := st.CreatePending(ctx, &Artifact{
				ID:        artID,
				ScopeKind: ScopeKindProject,
				ScopeRef:  "proj-1",
				OwnerKind: PrincipalKindAgent,
				OwnerRef:  "agent-1",
				Title:     "Dashboard",
				CreatedAt: now,
				UpdatedAt: now,
			}, v, []File{{
				VersionID: verID,
				Path:      "index.html",
				Size:      10,
				SHA256:    strings.Repeat("a", 64),
				MediaType: "text/html",
				Origin:    FileOriginUpload,
				Pending:   false,
			}}, nil); err != nil {
				t.Fatalf("CreatePending: %v", err)
			}
			claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Hour))
			if err != nil {
				t.Fatalf("ClaimFinalize: %v", err)
			}
			_, _, err = st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, 0, &AppVersionDecl{
				ProjectID:      "proj-1",
				OwnerAgentID:   "agent-1",
				ManifestDigest: "digest-1",
				ContractJSON:   `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"kind":"enum","enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"kind":"string","type":"string","maxLength":2000}}}]}`,
			})
			if err != nil {
				t.Fatalf("FinalizeVersionWithApp: %v", err)
			}

			// Admit request + idempotent replay + conflict.
			opID := uuid.NewString()
			in := AdmitAppRequestInput{
				ArtifactID:        artID,
				VersionID:         verID,
				Seq:               v.Seq,
				ProjectID:         "proj-1",
				ViewerID:          "user-ada",
				TargetAgentID:     "agent-1",
				ManifestDigest:    "digest-1",
				AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
				OperationID:       opID,
				IntentDigest:      "intent-q4",
				Action:            "explainVariance",
				InputJSON:         `{"quarter":"Q4"}`,
				Now:               now,
			}
			req1, replayed, err := st.AdmitAppRequest(ctx, in)
			if err != nil || replayed {
				t.Fatalf("AdmitAppRequest first: req=%v replayed=%v err=%v", req1, replayed, err)
			}
			reqReplay, replayed, err := st.AdmitAppRequest(ctx, in)
			if err != nil || !replayed || reqReplay.ID != req1.ID {
				t.Fatalf("AdmitAppRequest replay: req=%v replayed=%v err=%v", reqReplay, replayed, err)
			}
			gotByOp, err := st.GetAppRequestByOperation(ctx, artID, "user-ada", opID)
			if err != nil || gotByOp.ID != req1.ID {
				t.Fatalf("GetAppRequestByOperation: got=%v err=%v", gotByOp, err)
			}
			if _, err := st.GetAppRequestByOperation(ctx, artID, "user-ada", uuid.NewString()); !errors.Is(err, ErrNotFound) {
				t.Fatalf("GetAppRequestByOperation missing op: got err=%v, want ErrNotFound", err)
			}
			if _, err := st.GetAppRequestByOperation(ctx, artID, "user-other", opID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("GetAppRequestByOperation wrong viewer: got err=%v, want ErrNotFound", err)
			}
			conflictIn := in
			conflictIn.IntentDigest = "intent-q3"
			if _, _, err := st.AdmitAppRequest(ctx, conflictIn); !errors.Is(err, ErrConflict) {
				t.Fatalf("expected ErrConflict on different intent, got %v", err)
			}

			// Claim -> at most one claimed head per target -> Fetch atomically marks sent -> Respond wins.
			claimed, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", 30*time.Second, now)
			if err != nil || claimed == nil || claimed.ID != req1.ID || claimed.State != AppRequestStateClaimed {
				t.Fatalf("ClaimNextAppRequest: %+v err=%v", claimed, err)
			}
			// Second claim while head is claimed returns nil.
			secondClaim, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", 30*time.Second, now)
			if err != nil || secondClaim != nil {
				t.Fatalf("expected nil second claim, got %+v err=%v", secondClaim, err)
			}
			// Owner fetch while claimed moves state -> sent.
			fetched, err := st.FetchAppRequestForOwner(ctx, artID, req1.ID, "agent-1", now)
			if err != nil || fetched.State != AppRequestStateSent {
				t.Fatalf("FetchAppRequestForOwner: %+v err=%v", fetched, err)
			}
			// Respond with typed result + identical replay + conflicting replay.
			respDigest := ComputeAppResponseDigest(`{"explanation":"20 seats above plan"}`, "", "")
			answered, replayResp, err := st.RespondAppRequest(ctx, artID, req1.ID, "agent-1", `{"explanation":"20 seats above plan"}`, "", respDigest, now)
			if err != nil || replayResp || answered.State != AppRequestStateCompleted {
				t.Fatalf("RespondAppRequest: %+v replay=%v err=%v", answered, replayResp, err)
			}
			_, replayResp, err = st.RespondAppRequest(ctx, artID, req1.ID, "agent-1", `{"explanation":"20 seats above plan"}`, "", respDigest, now)
			if err != nil || !replayResp {
				t.Fatalf("RespondAppRequest replay: replay=%v err=%v", replayResp, err)
			}
			if _, _, err := st.RespondAppRequest(ctx, artID, req1.ID, "agent-1", `{"explanation":"different"}`, "", ComputeAppResponseDigest(`{"explanation":"different"}`, "", ""), now); !errors.Is(err, ErrConflict) {
				t.Fatalf("expected ErrConflict on conflicting response, got %v", err)
			}
			// Late MarkAppRequestSent cannot overwrite terminal state.
			if ok, err := st.MarkAppRequestSent(ctx, req1.ID, claimed.LeaseID, claimed.Revision, now); err != nil || ok {
				t.Fatalf("late MarkAppRequestSent must not overwrite terminal: ok=%v err=%v", ok, err)
			}

			// Scrub after 24h clears bodies, authority, and error_code.
			scrubbed, err := st.ScrubCompletedAppRequests(ctx, now.Add(time.Second), now.Add(25*time.Hour), 100)
			if err != nil || scrubbed != 1 {
				t.Fatalf("ScrubCompletedAppRequests: %d err=%v", scrubbed, err)
			}
			gotScrubbed, err := st.GetAppRequest(ctx, artID, req1.ID)
			if err != nil || gotScrubbed.ScrubbedAt == nil || gotScrubbed.InputJSON != "" || gotScrubbed.ResultJSON != "" || gotScrubbed.AuthoritySnapshot != "" {
				t.Fatalf("expected scrubbed row, got %+v err=%v", gotScrubbed, err)
			}

			// Admit another open request, then TransferOwner invalidates app version and cancels open request.
			in2 := in
			in2.OperationID = uuid.NewString()
			req2, _, err := st.AdmitAppRequest(ctx, in2)
			if err != nil {
				t.Fatalf("AdmitAppRequest 2: %v", err)
			}
			_, _, err = st.TransferOwner(ctx, artID, TransferOptions{
				ExpectOwner: Owner{Kind: PrincipalKindAgent, Ref: "agent-1"},
				To:          Owner{Kind: PrincipalKindAgent, Ref: "agent-2"},
				Sponsor:     "user-owner",
			}, &Actor{Kind: PrincipalKindUser, Ref: "user-owner", Authority: AuthorityOwner}, now.Add(time.Minute))
			if err != nil {
				t.Fatalf("TransferOwner: %v", err)
			}
			appVerAfter, err := st.GetAppVersion(ctx, artID, v.Seq)
			if err != nil || appVerAfter.DisabledAt == nil {
				t.Fatalf("expected app version disabled after transfer: %+v err=%v", appVerAfter, err)
			}
			req2After, err := st.GetAppRequest(ctx, artID, req2.ID)
			if err != nil || req2After.State != AppRequestStateCanceled || req2After.ErrorCode != AppErrorAppInvalidated {
				t.Fatalf("expected open request canceled after transfer: %+v err=%v", req2After, err)
			}

			// DeleteArtifact purges requests before versions.
			_, err = st.DeleteArtifact(ctx, artID, DeleteOptions{
				Actor: &Actor{Kind: PrincipalKindUser, Ref: "user-owner", Authority: AuthorityOwner},
			})
			if err != nil {
				t.Fatalf("DeleteArtifact: %v", err)
			}
			if _, err := st.GetAppVersion(ctx, artID, v.Seq); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected app version purged on delete, got %v", err)
			}
			if _, err := st.GetAppRequest(ctx, artID, req1.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected app request purged on delete, got %v", err)
			}
		})
	}
}

func TestAppHTMLAnchorAllowlist_EnforcedEvenWhenAppsDisabled(t *testing.T) {
	files := []File{{Path: "index.html", MediaType: "text/html"}}
	idx := &ValidatedHTMLIndex{
		ByTag: map[string]HTMLReviewTarget{
			"variance-q4": {Tag: "variance-q4", File: "index.html", Label: "Explain variance"},
		},
	}

	// Non-app version allows excerpts.
	cleanNormal, code, _ := validateHTMLAnchor(HTMLAnchor{
		Kind:    "element",
		File:    "index.html",
		Tag:     "variance-q4",
		Excerpt: "Q4 actual 120",
	}, files, idx, false)
	if code != "" || cleanNormal.Excerpt != "Q4 actual 120" {
		t.Fatalf("non-app anchor failed: code=%s anchor=%+v", code, cleanNormal)
	}

	// App version rejects live excerpt.
	if _, code, _ := validateHTMLAnchor(HTMLAnchor{
		Kind:    "element",
		File:    "index.html",
		Tag:     "variance-q4",
		Excerpt: "private explanation leaked",
	}, files, idx, true); code != "invalid_anchor" {
		t.Fatalf("expected invalid_anchor for live excerpt on app version, got %q", code)
	}

	// App version keeps only verified public target label and file on tagged element.
	cleanApp, code, _ := validateHTMLAnchor(HTMLAnchor{
		Kind:  "element",
		File:  "index.html",
		Tag:   "variance-q4",
		Label: "spoofed private label",
	}, files, idx, true)
	if code != "" || cleanApp.Label != "Explain variance" || cleanApp.Excerpt != "" {
		t.Fatalf("unexpected app tagged anchor: code=%s anchor=%+v", code, cleanApp)
	}

	// App version text quote requires explicit quoteConsent.
	start, end := 0, 5
	if _, code, _ := validateHTMLAnchor(HTMLAnchor{
		Kind:        "text",
		File:        "index.html",
		Quote:       "hello",
		StartOffset: &start,
		EndOffset:   &end,
	}, files, idx, true); code != "quote_consent_required" {
		t.Fatalf("expected quote_consent_required, got %q", code)
	}
	cleanQuote, code, _ := validateHTMLAnchor(HTMLAnchor{
		Kind:         "text",
		File:         "index.html",
		Quote:        "hello",
		StartOffset:  &start,
		EndOffset:    &end,
		QuoteConsent: true,
	}, files, idx, true)
	if code != "" || cleanQuote.Quote != "hello" || cleanQuote.Label != "" {
		t.Fatalf("unexpected consented quote anchor: code=%s anchor=%+v", code, cleanQuote)
	}
}

type stubAppHost struct {
	enabled           bool
	keys              AppBindingKeys
	viewerErr         error
	snapshotErr       error
	stoppedOwner      bool
	ownerAvailability string
	ownerWaking       bool
	canResumeOwner    bool
	policyErr         error
	deferredAllowed   bool
	deferredTempErr   error
	notifiedTargets   []string
}

func (h *stubAppHost) AppFeatureEnabled(context.Context) bool { return h.enabled }
func (h *stubAppHost) AppBindingKeys() AppBindingKeys         { return h.keys }
func (h *stubAppHost) CheckViewerCanInvoke(_ context.Context, _, _ string, requireRunning bool) (AppViewerCheckResult, error) {
	res := AppViewerCheckResult{
		OwnerDisplayName:  "Analyst Agent",
		OwnerAvailability: h.ownerAvailability,
		OwnerWaking:       h.ownerWaking,
		CanResumeOwner:    h.canResumeOwner,
	}
	if h.stoppedOwner && requireRunning {
		return res, ErrAppAgentTemporarilyUnavailable
	}
	return res, h.viewerErr
}
func (h *stubAppHost) EvaluateAppInputPolicy(context.Context, string, string, string, string) error {
	return h.policyErr
}
func (h *stubAppHost) SnapshotViewerAuthority(_ context.Context, projectID string) (AppAuthoritySnapshot, error) {
	if h.snapshotErr != nil {
		return AppAuthoritySnapshot{}, h.snapshotErr
	}
	return AppAuthoritySnapshot{
		PrincipalKind:  PrincipalKindUser,
		PrincipalID:    "user-ada",
		CredentialKind: "session",
		ProjectID:      projectID,
	}, nil
}
func (h *stubAppHost) RevalidateDeferredViewer(context.Context, string, string, AppAuthoritySnapshot) (bool, error) {
	return h.deferredAllowed, h.deferredTempErr
}
func (h *stubAppHost) NotifyAppRequestAdmitted(targetAgentID string) {
	h.notifiedTargets = append(h.notifiedTargets, targetAgentID)
}

type appTestHost struct {
	kind, ref, home string
	perms           map[string]bool
}

func (h *appTestHost) Principal(context.Context) (string, string, string, bool) {
	if h.kind == "" || h.ref == "" {
		return "", "", "", false
	}
	return h.kind, h.ref, h.home, true
}
func (h *appTestHost) Authorize(_ context.Context, _, perm string) bool { return h.perms[perm] }
func (h *appTestHost) Permits(_ context.Context, _, perm string) bool   { return h.perms[perm] }
func (h *appTestHost) MemberScopes(context.Context) ([]string, error)   { return nil, nil }
func (h *appTestHost) SealCursor(_ context.Context, pos, _ string) (string, error) {
	return pos, nil
}
func (h *appTestHost) OpenCursor(_ context.Context, cur, _ string) (string, error) {
	return cur, nil
}

func TestAppHTTP_DisabledAndUnauthenticated(t *testing.T) {
	host := &appTestHost{}
	svc := NewService(host)
	ah := &stubAppHost{enabled: false}
	svc.SetAppHost(ah)
	h := svc.Handler()

	artID := uuid.NewString()
	// Unauthenticated gets 401 before revealing experiment state.
	req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load", bytes.NewBufferString(`{"seq":1,"mountId":"m1","surface":"web"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}

	// Authenticated with experiment off gets 404 experiment_disabled.
	host.kind, host.ref = PrincipalKindUser, "user-ada"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "experiment_disabled") {
		t.Fatalf("experiment off = %d %s, want 404 experiment_disabled", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		t.Fatalf("Cache-Control = %q, want private, no-store", cc)
	}
	var parsed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("response not valid JSON: %v", err)
	}
}

func TestAppHTTP_LoadExposesOwnerAvailability(t *testing.T) {
	ctx := context.Background()
	db, _ := testBackends()[0].open(t)
	st := NewStore(db, testBackends()[0].driver)
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	artID := uuid.NewString()
	verID := uuid.NewString()
	v := &Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: PrincipalKindAgent,
		CreatedByRef:  "agent-1",
		CreatedAt:     now,
		State:         VersionStatePending,
	}
	if err := st.CreatePending(ctx, &Artifact{
		ID:        artID,
		ScopeKind: ScopeKindProject,
		ScopeRef:  "proj-1",
		OwnerKind: PrincipalKindAgent,
		OwnerRef:  "agent-1",
		Title:     "Dashboard",
		CreatedAt: now,
		UpdatedAt: now,
	}, v, []File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("a", 64),
		MediaType: "text/html",
		Origin:    FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	const contractJSON = `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"kind":"enum","enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"kind":"string","type":"string","maxLength":2000}}}]}`
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, 0, &AppVersionDecl{
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ManifestDigest: "digest-1",
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}

	appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
		sum := sha256.Sum256(append([]byte("app:"), s...))
		return sum[:]
	})
	keys := AppBindingKeys{
		Ring:    keyring.Legacy("super-secret-ring-material-32bytes").Signing(),
		Purpose: appPurpose,
	}
	local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}

	host := &appTestHost{
		kind: PrincipalKindUser,
		ref:  "user-ada",
		perms: map[string]bool{
			PermissionRead:      true,
			PermissionAppInvoke: true,
		},
	}
	svc := NewService(host)
	svc.SetStore(st)
	svc.SetBlobStorage(local, "hub-1")
	ah := &stubAppHost{enabled: true, keys: keys}
	svc.SetAppHost(ah)
	h := svc.Handler()

	for _, avail := range []string{
		AppOwnerAvailabilityAvailable,
		AppOwnerAvailabilityAutoWake,
		AppOwnerAvailabilitySuspended,
		AppOwnerAvailabilityUnavailable,
	} {
		t.Run(avail, func(t *testing.T) {
			ah.ownerAvailability = avail
			req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load", bytes.NewBufferString(`{"seq":1,"mountId":"m1","surface":"web"}`))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("POST /app/load status = %d %s, want 200", rec.Code, rec.Body.String())
			}
			var resp appLoadResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode load response: %v", err)
			}
			if resp.OwnerAvailability != avail {
				t.Fatalf("ownerAvailability = %q, want %q", resp.OwnerAvailability, avail)
			}
			if resp.OwnerAgentID != "agent-1" {
				t.Fatalf("ownerAgentId = %q, want %q", resp.OwnerAgentID, "agent-1")
			}
			if !resp.Enabled || resp.Binding == "" {
				t.Fatalf("expected enabled=true with binding, got enabled=%v binding=%q", resp.Enabled, resp.Binding)
			}
		})
	}

	t.Run("waking_and_canResumeOwner", func(t *testing.T) {
		ah.ownerAvailability = AppOwnerAvailabilityAutoWake
		ah.ownerWaking = true
		ah.canResumeOwner = true
		req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load", bytes.NewBufferString(`{"seq":1,"mountId":"m1","surface":"web"}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /app/load status = %d %s, want 200", rec.Code, rec.Body.String())
		}
		var resp appLoadResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode load response: %v", err)
		}
		if !resp.OwnerWaking {
			t.Fatalf("expected ownerWaking=true")
		}
		if !resp.CanResumeOwner {
			t.Fatalf("expected canResumeOwner=true")
		}
		if resp.OwnerAgentID != "agent-1" {
			t.Fatalf("ownerAgentId = %q, want %q", resp.OwnerAgentID, "agent-1")
		}
	})
}

func TestAppHTTP_StoppedOwnerReplayBeyond50Requests(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			artID := uuid.NewString()
			verID := uuid.NewString()
			v := &Version{
				ID:            verID,
				ArtifactID:    artID,
				Seq:           1,
				Kind:          VersionKindPublish,
				EntryPath:     "index.html",
				CreatedByKind: PrincipalKindAgent,
				CreatedByRef:  "agent-1",
				CreatedAt:     now,
				State:         VersionStatePending,
			}
			if err := st.CreatePending(ctx, &Artifact{
				ID:        artID,
				ScopeKind: ScopeKindProject,
				ScopeRef:  "proj-1",
				OwnerKind: PrincipalKindAgent,
				OwnerRef:  "agent-1",
				Title:     "Dashboard",
				CreatedAt: now,
				UpdatedAt: now,
			}, v, []File{{
				VersionID: verID,
				Path:      "index.html",
				Size:      10,
				SHA256:    strings.Repeat("a", 64),
				MediaType: "text/html",
				Origin:    FileOriginUpload,
				Pending:   false,
			}}, nil); err != nil {
				t.Fatalf("CreatePending: %v", err)
			}
			claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Hour))
			if err != nil {
				t.Fatalf("ClaimFinalize: %v", err)
			}
			const contractJSON = `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"kind":"enum","enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"kind":"string","type":"string","maxLength":2000}}}]}`
			if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, 0, &AppVersionDecl{
				ProjectID:      "proj-1",
				OwnerAgentID:   "agent-1",
				ManifestDigest: "digest-1",
				ContractJSON:   contractJSON,
			}); err != nil {
				t.Fatalf("FinalizeVersionWithApp: %v", err)
			}

			// Admit an initial request op0, then 55 newer requests so op0 falls
			// outside the 50-row ListViewerAppRequests page.
			t0 := now.Add(-2 * time.Hour)
			op0 := uuid.NewString()
			canonicalQ4 := `{"quarter":"Q4"}`
			intentQ4 := ComputeAppIntentDigest(verID, "agent-1", "digest-1", "explainVariance", canonicalQ4)
			req0, replayed, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
				ArtifactID:        artID,
				VersionID:         verID,
				Seq:               v.Seq,
				ProjectID:         "proj-1",
				ViewerID:          "user-ada",
				TargetAgentID:     "agent-1",
				ManifestDigest:    "digest-1",
				AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
				OperationID:       op0,
				IntentDigest:      intentQ4,
				Action:            "explainVariance",
				InputJSON:         canonicalQ4,
				Now:               t0,
			})
			if err != nil || replayed {
				t.Fatalf("admit op0: req=%v replayed=%v err=%v", req0, replayed, err)
			}
			if ok, err := st.FailOrCancelAppRequest(ctx, req0.ID, req0.Revision, AppRequestStateCanceled, "", t0); err != nil || !ok {
				t.Fatalf("cancel op0: ok=%v err=%v", ok, err)
			}

			for i := 1; i <= 55; i++ {
				ts := t0.Add(time.Duration(i) * time.Minute)
				r, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
					ArtifactID:        artID,
					VersionID:         verID,
					Seq:               v.Seq,
					ProjectID:         "proj-1",
					ViewerID:          "user-ada",
					TargetAgentID:     "agent-1",
					ManifestDigest:    "digest-1",
					AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
					OperationID:       uuid.NewString(),
					IntentDigest:      intentQ4,
					Action:            "explainVariance",
					InputJSON:         canonicalQ4,
					Now:               ts,
				})
				if err != nil {
					t.Fatalf("admit req %d: %v", i, err)
				}
				if ok, err := st.FailOrCancelAppRequest(ctx, r.ID, r.Revision, AppRequestStateCanceled, "", ts); err != nil || !ok {
					t.Fatalf("cancel req %d: ok=%v err=%v", i, ok, err)
				}
			}

			// Wire Service + stopped owner + valid app binding token.
			appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
				sum := sha256.Sum256(append([]byte("app:"), s...))
				return sum[:]
			})
			ring := keyring.Legacy("super-secret-ring-material-32bytes").Signing()
			keys := AppBindingKeys{Ring: ring, Purpose: appPurpose}
			bindingToken, _, err := SignAppBinding(keys, AppBindingClaims{
				ViewerID:       "user-ada",
				ProjectID:      "proj-1",
				OwnerAgentID:   "agent-1",
				ArtifactID:     artID,
				VersionID:      verID,
				Seq:            v.Seq,
				ManifestDigest: "digest-1",
				MountID:        "mount-1",
				Surface:        AppSurfaceWeb,
			})
			if err != nil {
				t.Fatalf("SignAppBinding: %v", err)
			}

			host := &appTestHost{
				kind: PrincipalKindUser,
				ref:  "user-ada",
				perms: map[string]bool{
					PermissionRead:      true,
					PermissionAppInvoke: true,
				},
			}
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			svc.SetAppHost(&stubAppHost{
				enabled:      true,
				keys:         keys,
				stoppedOwner: true,
			})
			h := svc.Handler()

			postReq := func(opID, quarter string) *httptest.ResponseRecorder {
				t.Helper()
				payload, err := json.Marshal(map[string]any{
					"binding":     bindingToken,
					"mountId":     "mount-1",
					"operationId": opID,
					"action":      "explainVariance",
					"input":       map[string]any{"quarter": quarter},
				})
				if err != nil {
					t.Fatalf("marshal payload: %v", err)
				}
				req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests", bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec
			}

			// 1. Replay of op0 (older than 50 recent requests) succeeds with 202 and original ID.
			rec := postReq(op0, "Q4")
			if rec.Code != http.StatusAccepted {
				t.Fatalf("stopped-owner replay status = %d body=%s, want 202", rec.Code, rec.Body.String())
			}
			var resp appCreateRequestResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal replay response: %v", err)
			}
			if resp.ID != req0.ID {
				t.Fatalf("replay id = %q, want %q", resp.ID, req0.ID)
			}

			// 2. Replay of op0 with different intent returns 409 conflict.
			recConflict := postReq(op0, "Q3")
			if recConflict.Code != http.StatusConflict {
				t.Fatalf("stopped-owner intent conflict status = %d body=%s, want 409", recConflict.Code, recConflict.Body.String())
			}

			// 3. Brand-new operationId against stopped owner returns 503.
			recNew := postReq(uuid.NewString(), "Q4")
			if recNew.Code != http.StatusServiceUnavailable {
				t.Fatalf("stopped-owner new op status = %d body=%s, want 503", recNew.Code, recNew.Body.String())
			}
		})
	}
}

func TestIsValidPlainLabel_RejectsUnicodeControlAndFormat(t *testing.T) {
	invalid := []struct {
		name string
		val  string
	}{
		{"c0_control", "hello\x07world"},
		{"del", "hello\x7fworld"},
		{"c1_nel", "hello\u0085world"},
		{"c1_apc", "hello\u009fworld"},
		{"zwsp", "hello\u200bworld"},
		{"bidi_rlo", "hello\u202eworld"},
	}
	for _, tc := range invalid {
		if isValidPlainLabel(tc.val, 64) {
			t.Errorf("%s: isValidPlainLabel(%q) = true, want false", tc.name, tc.val)
		}
	}
	for _, okVal := range []string{"Explain variance", "Q4 — Summary", "日本語ラベル"} {
		if !isValidPlainLabel(okVal, 64) {
			t.Errorf("isValidPlainLabel(%q) = false, want true", okVal)
		}
	}
}

type getAppVersionErrStore struct {
	Store
	err error
}

func (s *getAppVersionErrStore) GetAppVersion(ctx context.Context, artifactID string, seq int) (*AppVersion, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.Store.GetAppVersion(ctx, artifactID, seq)
}

func TestHTMLPending_GetAppVersionTransientErrorFailsClosed(t *testing.T) {
	f, artID := newHTMLPhase3Fixture(t, nil)
	faultSt := &getAppVersionErrStore{Store: f.store}
	f.svc.SetStore(faultSt)

	doJSON := func(method, path string, payload map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		return f.do(&userU, method, path, b, map[string]string{"Content-Type": "application/json"})
	}

	// Create a valid pending item first while GetAppVersion works normally.
	createRec := doJSON(http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		map[string]any{
			"operationId": uuid.NewString(),
			"viewedSeq":   1,
			"anchor":      map[string]any{"kind": "element", "file": "index.html", "tag": "card"},
			"body":        "Initial comment",
		})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("seed pending create status = %d body=%s, want 201", createRec.Code, createRec.Body.String())
	}
	var created struct {
		ID  string `json:"id"`
		Rev int    `json:"rev"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created pending: %v", err)
	}
	if created.ID == "" {
		t.Fatalf("expected non-empty pending id, body=%s", createRec.Body.String())
	}

	// Inject a transient DB error on GetAppVersion.
	faultSt.err = errors.New("transient db failure")

	// 1. handleCreateHTMLPending must fail closed with 500.
	recCreate := doJSON(http.MethodPost, "/api/v1/artifacts/"+artID+"/html-discussion/pending",
		map[string]any{
			"operationId": uuid.NewString(),
			"viewedSeq":   1,
			"anchor":      map[string]any{"kind": "element", "file": "index.html", "tag": "card", "excerpt": "secret"},
			"body":        "Should not bypass app version check",
		})
	if recCreate.Code != http.StatusInternalServerError {
		t.Fatalf("create pending on transient GetAppVersion error: status = %d body=%s, want 500", recCreate.Code, recCreate.Body.String())
	}

	// 2. handleUpdateHTMLPending must fail closed with 500 when advancing viewedSeq.
	recUpdate := doJSON(http.MethodPut, "/api/v1/artifacts/"+artID+"/html-discussion/pending/"+created.ID,
		map[string]any{
			"expectedRev": created.Rev,
			"viewedSeq":   1,
			"tag":         "card",
			"excerpt":     "secret",
			"body":        "Updated comment",
		})
	if recUpdate.Code != http.StatusInternalServerError {
		t.Fatalf("update pending on transient GetAppVersion error: status = %d body=%s, want 500", recUpdate.Code, recUpdate.Body.String())
	}
}

func seedPublishedAppForTest(t *testing.T, st Store, projectID, agentID string, now time.Time) (string, string) {
	t.Helper()
	ctx := context.Background()
	artID := uuid.NewString()
	verID := uuid.NewString()
	v := &Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: PrincipalKindAgent,
		CreatedByRef:  agentID,
		CreatedAt:     now,
		State:         VersionStatePending,
	}
	if err := st.CreatePending(ctx, &Artifact{
		ID:        artID,
		ScopeKind: ScopeKindProject,
		ScopeRef:  projectID,
		OwnerKind: PrincipalKindAgent,
		OwnerRef:  agentID,
		Title:     "Dashboard",
		CreatedAt: now,
		UpdatedAt: now,
	}, v, []File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("a", 64),
		MediaType: "text/html",
		Origin:    FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	const contractJSON = `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"kind":"enum","enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"kind":"string","type":"string","maxLength":2000}}}]}`
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, 0, &AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: "digest-1",
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}
	return artID, verID
}

func TestAppViewerHistoryAndReads_VerifyOriginalProjectAfterMove(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			artID, verID := seedPublishedAppForTest(t, st, "proj-a", "agent-1", now)

			// Admit and complete a request for user-ada in proj-a.
			req, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
				ArtifactID:        artID,
				VersionID:         verID,
				Seq:               1,
				ProjectID:         "proj-a",
				ViewerID:          "user-ada",
				TargetAgentID:     "agent-1",
				ManifestDigest:    "digest-1",
				AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-a"}`,
				OperationID:       uuid.NewString(),
				IntentDigest:      "intent-q4",
				Action:            "explainVariance",
				InputJSON:         `{"quarter":"Q4"}`,
				Now:               now,
			})
			if err != nil {
				t.Fatalf("AdmitAppRequest: %v", err)
			}
			claimed, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", AppRequestLeaseTTL, now)
			if err != nil || claimed == nil {
				t.Fatalf("ClaimNextAppRequest: %v", err)
			}
			respDigest := ComputeAppResponseDigest(`{"explanation":"20 seats"}`, "", "")
			if _, _, err := st.RespondAppRequest(ctx, artID, req.ID, "agent-1", `{"explanation":"20 seats"}`, "", respDigest, now); err != nil {
				t.Fatalf("RespondAppRequest: %v", err)
			}

			// Move artifact from proj-a to proj-b via UpdateArtifact(HomeGrant).
			if _, err := st.UpdateArtifact(ctx, artID, ArtifactUpdate{
				HomeGrant: &Grant{
					ID:           uuid.NewString(),
					ArtifactID:   artID,
					SubjectKind:  SubjectScope,
					SubjectRef:   "proj-b",
					Permission:   GrantRead,
					CreatedByRef: "admin-1",
					CreatedAt:    now.Add(time.Second),
				},
				MaxGrants: 100,
				Actor: &Actor{
					Kind:      PrincipalKindUser,
					Ref:       "admin-1",
					Authority: AuthorityOwner,
				},
			}); err != nil {
				t.Fatalf("UpdateArtifact(move): %v", err)
			}

			// Even if user-ada has full permissions in proj-b, reading proj-a's
			// app history/request/wait must be rejected with 403 because
			// appVer.ProjectID ("proj-a") != a.ScopeRef ("proj-b").
			host := &appTestHost{
				kind: PrincipalKindUser,
				ref:  "user-ada",
				perms: map[string]bool{
					PermissionRead:      true,
					PermissionAppInvoke: true,
				},
			}
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			svc.SetAppHost(&stubAppHost{enabled: true, deferredAllowed: true})
			h := svc.Handler()

			for _, path := range []string{
				RouteByID + artID + "/app/requests/" + req.ID,
				RouteByID + artID + "/app/requests?version=1",
				RouteByID + artID + "/app/requests/" + req.ID + "/wait?after=0",
			} {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("GET %s after moveArtifact: status = %d body=%s, want 403", path, rec.Code, rec.Body.String())
				}
			}
		})
	}
}

func TestReserveAppRequestRelay_RestrictsAlreadySentToSentAndCompleted(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			artID, verID := seedPublishedAppForTest(t, st, "proj-1", "agent-1", now)

			admitAndClaim := func() *AppRequest {
				t.Helper()
				r, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
					ArtifactID:        artID,
					VersionID:         verID,
					Seq:               1,
					ProjectID:         "proj-1",
					ViewerID:          "user-ada",
					TargetAgentID:     "agent-1",
					ManifestDigest:    "digest-1",
					AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
					OperationID:       uuid.NewString(),
					IntentDigest:      "intent-q4",
					Action:            "explainVariance",
					InputJSON:         `{"quarter":"Q4"}`,
					Now:               now,
				})
				if err != nil {
					t.Fatalf("AdmitAppRequest: %v", err)
				}
				c, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", AppRequestLeaseTTL, now)
				if err != nil || c == nil || c.ID != r.ID {
					t.Fatalf("ClaimNextAppRequest: req=%v err=%v", c, err)
				}
				return c
			}

			// 1. Sent -> alreadySent=true, nil.
			cSent := admitAndClaim()
			if ok, err := st.MarkAppRequestSent(ctx, cSent.ID, cSent.LeaseID, 0, now); err != nil || !ok {
				t.Fatalf("MarkAppRequestSent: ok=%v err=%v", ok, err)
			}
			already, _, err := st.ReserveAppRequestRelay(ctx, cSent.ID, cSent.DeliveryID, cSent.LeaseID, "broker-1", "run-1", now)
			if err != nil || !already {
				t.Fatalf("ReserveAppRequestRelay(sent) = (%v, %v), want (true, nil)", already, err)
			}

			// 2. Completed -> alreadySent=true, nil.
			respDigest := ComputeAppResponseDigest(`{"explanation":"ok"}`, "", "")
			if _, _, err := st.RespondAppRequest(ctx, artID, cSent.ID, "agent-1", `{"explanation":"ok"}`, "", respDigest, now); err != nil {
				t.Fatalf("RespondAppRequest: %v", err)
			}
			already, _, err = st.ReserveAppRequestRelay(ctx, cSent.ID, cSent.DeliveryID, cSent.LeaseID, "broker-1", "run-1", now)
			if err != nil || !already {
				t.Fatalf("ReserveAppRequestRelay(completed) = (%v, %v), want (true, nil)", already, err)
			}

			// 3. Failed -> ErrConflict (not alreadySent=true).
			cFailed := admitAndClaim()
			if ok, err := st.FailClaimedAppRequest(ctx, cFailed.ID, cFailed.LeaseID, AppErrorDeliveryFailed, now); err != nil || !ok {
				t.Fatalf("FailClaimedAppRequest: ok=%v err=%v", ok, err)
			}
			already, _, err = st.ReserveAppRequestRelay(ctx, cFailed.ID, cFailed.DeliveryID, cFailed.LeaseID, "broker-1", "run-1", now)
			if !errors.Is(err, ErrConflict) || already {
				t.Fatalf("ReserveAppRequestRelay(failed) = (%v, %v), want (false, ErrConflict)", already, err)
			}

			// 4. Canceled -> ErrConflict.
			cCanceled := admitAndClaim()
			if ok, err := st.FailOrCancelAppRequest(ctx, cCanceled.ID, 0, AppRequestStateCanceled, AppErrorAuthorityRevoked, now); err != nil || !ok {
				t.Fatalf("FailOrCancelAppRequest(canceled): ok=%v err=%v", ok, err)
			}
			already, _, err = st.ReserveAppRequestRelay(ctx, cCanceled.ID, cCanceled.DeliveryID, cCanceled.LeaseID, "broker-1", "run-1", now)
			if !errors.Is(err, ErrConflict) || already {
				t.Fatalf("ReserveAppRequestRelay(canceled) = (%v, %v), want (false, ErrConflict)", already, err)
			}

			// 5. Expired -> ErrConflict.
			cExpired := admitAndClaim()
			if n, err := st.SweepExpiredAppRequests(ctx, now.Add(AppRequestDeadlineTTL+time.Second), 10); err != nil || n != 1 {
				t.Fatalf("SweepExpiredAppRequests: n=%d err=%v", n, err)
			}
			already, _, err = st.ReserveAppRequestRelay(ctx, cExpired.ID, cExpired.DeliveryID, cExpired.LeaseID, "broker-1", "run-1", now)
			if !errors.Is(err, ErrConflict) || already {
				t.Fatalf("ReserveAppRequestRelay(expired) = (%v, %v), want (false, ErrConflict)", already, err)
			}
		})
	}
}

func TestAppRespondRequest_IdempotentReplayAfterViewerAccessLoss(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			artID, verID := seedPublishedAppForTest(t, st, "proj-1", "agent-1", now)

			req, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
				ArtifactID:        artID,
				VersionID:         verID,
				Seq:               1,
				ProjectID:         "proj-1",
				ViewerID:          "user-ada",
				TargetAgentID:     "agent-1",
				ManifestDigest:    "digest-1",
				AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
				OperationID:       uuid.NewString(),
				IntentDigest:      "intent-q4",
				Action:            "explainVariance",
				InputJSON:         `{"quarter":"Q4"}`,
				Now:               now,
			})
			if err != nil {
				t.Fatalf("AdmitAppRequest: %v", err)
			}
			if _, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", AppRequestLeaseTTL, now); err != nil {
				t.Fatalf("ClaimNextAppRequest: %v", err)
			}

			host := &appTestHost{
				kind: PrincipalKindAgent,
				ref:  "agent-1",
				home: "proj-1",
				perms: map[string]bool{
					PermissionRead:       true,
					PermissionAppRespond: true,
				},
			}
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			ah := &stubAppHost{enabled: true, deferredAllowed: true}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			svc.SetAppHost(ah)
			h := svc.Handler()

			postResp := func(body string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests/"+req.ID+"/response", strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, r)
				return rec
			}

			// 1. Initial valid response succeeds with 200.
			rec1 := postResp(`{"result":{"explanation":"Q4 variance is +20 seats."}}`)
			if rec1.Code != http.StatusOK {
				t.Fatalf("initial respond status = %d body=%s, want 200", rec1.Code, rec1.Body.String())
			}

			// 2. Viewer subsequently loses access.
			ah.deferredAllowed = false

			// 3. Identical idempotent replay by owning agent still returns 200 (no spurious 403).
			recReplay := postResp(`{"result":{"explanation":"Q4 variance is +20 seats."}}`)
			if recReplay.Code != http.StatusOK {
				t.Fatalf("idempotent replay after viewer revocation status = %d body=%s, want 200", recReplay.Code, recReplay.Body.String())
			}

			// 4. Conflicting payload on already-completed request returns 409.
			recConflict := postResp(`{"result":{"explanation":"Different explanation"}}`)
			if recConflict.Code != http.StatusConflict {
				t.Fatalf("conflicting replay status = %d body=%s, want 409", recConflict.Code, recConflict.Body.String())
			}

			// 5. Non-owner agent is still rejected with 403.
			host.ref = "agent-other"
			recOther := postResp(`{"result":{"explanation":"Q4 variance is +20 seats."}}`)
			if recOther.Code != http.StatusForbidden {
				t.Fatalf("non-owner replay status = %d body=%s, want 403", recOther.Code, recOther.Body.String())
			}

			// 6. Active (non-terminal) request with revoked viewer still fails with 403.
			host.ref = "agent-1"
			req2, _, err := st.AdmitAppRequest(ctx, AdmitAppRequestInput{
				ArtifactID:        artID,
				VersionID:         verID,
				Seq:               1,
				ProjectID:         "proj-1",
				ViewerID:          "user-ada",
				TargetAgentID:     "agent-1",
				ManifestDigest:    "digest-1",
				AuthoritySnapshot: `{"principalKind":"user","principalId":"user-ada","credentialKind":"session","projectId":"proj-1"}`,
				OperationID:       uuid.NewString(),
				IntentDigest:      "intent-q4-2",
				Action:            "explainVariance",
				InputJSON:         `{"quarter":"Q4"}`,
				Now:               now,
			})
			if err != nil {
				t.Fatalf("AdmitAppRequest req2: %v", err)
			}
			if _, err := st.ClaimNextAppRequest(ctx, "agent-1", "run-1", "broker-1", AppRequestLeaseTTL, now); err != nil {
				t.Fatalf("ClaimNextAppRequest req2: %v", err)
			}
			rActive := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests/"+req2.ID+"/response", strings.NewReader(`{"result":{"explanation":"should be denied"}}`))
			rActive.Header.Set("Content-Type", "application/json")
			recActive := httptest.NewRecorder()
			h.ServeHTTP(recActive, rActive)
			if recActive.Code != http.StatusForbidden {
				t.Fatalf("active request with revoked viewer status = %d body=%s, want 403", recActive.Code, recActive.Body.String())
			}
		})
	}
}

func TestAppFinalize_InvalidManifestDiscardsPendingVersion(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			host := &appTestHost{
				kind: PrincipalKindAgent,
				ref:  "agent-1",
				home: "proj-1",
				perms: map[string]bool{
					PermissionCreate:     true,
					PermissionRead:       true,
					PermissionAppPublish: true,
					PermissionAppRespond: true,
				},
			}
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			svc.SetAppHost(&stubAppHost{enabled: true})
			h := svc.Handler()

			publishAttempt := func(key, entry string, files map[string][]byte) (string, int, *httptest.ResponseRecorder) {
				t.Helper()
				manifestFiles := make([]ManifestFile, 0, len(files))
				for name, body := range files {
					sum := sha256.Sum256(body)
					manifestFiles = append(manifestFiles, ManifestFile{
						Path:   name,
						Size:   int64(len(body)),
						SHA256: hex.EncodeToString(sum[:]),
					})
				}
				createBody, err := json.Marshal(CreateVersionRequest{
					Title: "Dashboard",
					Key:   key,
					Scope: "proj-1",
					Entry: entry,
					Files: manifestFiles,
				})
				if err != nil {
					t.Fatalf("marshal create request: %v", err)
				}
				req := httptest.NewRequest(http.MethodPost, RouteCollection, bytes.NewReader(createBody))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusCreated {
					t.Fatalf("POST %s (key=%s): status = %d body=%s, want 201", RouteCollection, key, rec.Code, rec.Body.String())
				}
				var pend PendingVersionResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &pend); err != nil {
					t.Fatalf("decode pending response: %v", err)
				}
				artID := pend.Artifact.ID
				seq := pend.Version.Seq

				for _, p := range pend.Upload.Required {
					body := files[p]
					sum := sha256.Sum256(body)
					putReq := httptest.NewRequest(http.MethodPut, RouteByID+artID+"/versions/"+itoa(seq)+"/files/"+p, bytes.NewReader(body))
					putReq.Header.Set("Content-Digest", "sha-256="+hex.EncodeToString(sum[:]))
					putRec := httptest.NewRecorder()
					h.ServeHTTP(putRec, putReq)
					if putRec.Code != http.StatusNoContent {
						t.Fatalf("PUT file %s: status = %d body=%s, want 204", p, putRec.Code, putRec.Body.String())
					}
				}

				finReq := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/versions/"+itoa(seq)+"/finalize", strings.NewReader(`{"app":true}`))
				finReq.Header.Set("Content-Type", "application/json")
				finRec := httptest.NewRecorder()
				h.ServeHTTP(finRec, finReq)
				return artID, seq, finRec
			}

			validHTML := []byte("<!doctype html><html><body>Dashboard</body></html>")
			validManifest := []byte(`{"schemaVersion":1,"entry":"index.html","actions":[{"name":"explainVariance","label":"Explain variance","mode":"typed","input":{"quarter":{"enum":["Q1","Q2","Q3","Q4"]}},"output":{"explanation":{"type":"string","maxLength":2000}}}]}`)

			invalidCases := []struct {
				name       string
				entry      string
				files      map[string][]byte
				wantStatus int
				wantCode   string
			}{
				{
					name:       "bad schemaVersion",
					entry:      "index.html",
					files:      map[string][]byte{"index.html": validHTML, AppManifestFilename: []byte(`{"schemaVersion":2,"entry":"index.html","actions":[]}`)},
					wantStatus: http.StatusBadRequest,
					wantCode:   "invalid_app_manifest",
				},
				{
					name:       "entry mismatch",
					entry:      "index.html",
					files:      map[string][]byte{"index.html": validHTML, AppManifestFilename: []byte(`{"schemaVersion":1,"entry":"other.html","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`)},
					wantStatus: http.StatusBadRequest,
					wantCode:   "invalid_app_manifest",
				},
				{
					name:       "missing scion-app.json",
					entry:      "index.html",
					files:      map[string][]byte{"index.html": validHTML},
					wantStatus: http.StatusBadRequest,
					wantCode:   "invalid_app_manifest",
				},
				{
					name:       "non-HTML entry",
					entry:      "README.md",
					files:      map[string][]byte{"README.md": []byte("# Hello"), AppManifestFilename: []byte(`{"schemaVersion":1,"entry":"README.md","actions":[{"name":"a","label":"A","mode":"typed","input":{"x":{"type":"boolean"}},"output":{"y":{"type":"boolean"}}}]}`)},
					wantStatus: http.StatusBadRequest,
					wantCode:   "invalid_app_manifest",
				},
				{
					name:       "oversized manifest",
					entry:      "index.html",
					files:      map[string][]byte{"index.html": validHTML, AppManifestFilename: bytes.Repeat([]byte(" "), MaxAppManifestBytes+1)},
					wantStatus: http.StatusRequestEntityTooLarge,
					wantCode:   "payload_too_large",
				},
			}

			// Exceed MaxPendingVersions (4) with 5 invalid attempts under the same key,
			// then verify a 6th valid attempt publishes cleanly without 409 too_many_pending.
			const key = "variance-app"
			var artID string
			for i, tc := range invalidCases {
				id, seq, finRec := publishAttempt(key, tc.entry, tc.files)
				if artID == "" {
					artID = id
				} else if id != artID {
					t.Fatalf("attempt %d (%s): artifact id = %s, want %s", i+1, tc.name, id, artID)
				}
				if finRec.Code != tc.wantStatus || errCode(t, finRec) != tc.wantCode {
					t.Fatalf("attempt %d (%s): finalize = %d %q (%s), want %d %q",
						i+1, tc.name, finRec.Code, errCode(t, finRec), finRec.Body.String(), tc.wantStatus, tc.wantCode)
				}
				v, err := st.GetVersion(ctx, artID, seq)
				if err != nil {
					t.Fatalf("attempt %d (%s): GetVersion(%d): %v", i+1, tc.name, seq, err)
				}
				if v.State != VersionStateFailed {
					t.Fatalf("attempt %d (%s): version state = %q, want %q", i+1, tc.name, v.State, VersionStateFailed)
				}
				if v.FailReason != "invalid_app_manifest" {
					t.Fatalf("attempt %d (%s): fail_reason = %q, want %q", i+1, tc.name, v.FailReason, "invalid_app_manifest")
				}
				verFiles, err := st.ListFiles(ctx, v.ID)
				if err != nil {
					t.Fatalf("attempt %d (%s): ListFiles: %v", i+1, tc.name, err)
				}
				if len(verFiles) != 0 {
					t.Fatalf("attempt %d (%s): expected manifest files to be dropped on discard, got %d", i+1, tc.name, len(verFiles))
				}
			}

			// 6th attempt with valid manifest succeeds under the same key.
			id, seq, finRec := publishAttempt(key, "index.html", map[string][]byte{
				"index.html":        validHTML,
				AppManifestFilename: validManifest,
			})
			if id != artID {
				t.Fatalf("valid attempt artifact id = %s, want %s", id, artID)
			}
			if finRec.Code != http.StatusOK {
				t.Fatalf("valid attempt finalize = %d %s, want 200", finRec.Code, finRec.Body.String())
			}
			if seq != len(invalidCases)+1 {
				t.Fatalf("valid attempt seq = %d, want %d", seq, len(invalidCases)+1)
			}
			a, err := st.GetArtifact(ctx, artID)
			if err != nil || a.CurrentSeq != seq {
				t.Fatalf("GetArtifact after valid publish: art=%+v err=%v, want CurrentSeq=%d", a, err, seq)
			}
			v, err := st.GetVersion(ctx, artID, seq)
			if err != nil || v.State != VersionStateReady {
				t.Fatalf("GetVersion(%d) = %+v err=%v, want ready", seq, v, err)
			}
			appVer, err := st.GetAppVersion(ctx, artID, seq)
			if err != nil || appVer == nil {
				t.Fatalf("GetAppVersion(%s, %d) = %+v err=%v, want registered app version", artID, seq, appVer, err)
			}

			// Version history reports the ready version and the 5 discarded attempts.
			listReq := httptest.NewRequest(http.MethodGet, RouteByID+artID+"/versions", nil)
			listRec := httptest.NewRecorder()
			h.ServeHTTP(listRec, listReq)
			if listRec.Code != http.StatusOK {
				t.Fatalf("GET versions: status = %d body=%s, want 200", listRec.Code, listRec.Body.String())
			}
			var hist VersionListResponse
			if err := json.Unmarshal(listRec.Body.Bytes(), &hist); err != nil {
				t.Fatalf("decode version history: %v", err)
			}
			if len(hist.Versions) != 1 || hist.Versions[0].Seq != seq {
				t.Fatalf("ready versions = %+v, want 1 version seq=%d", hist.Versions, seq)
			}
			if len(hist.Discarded) != len(invalidCases) {
				t.Fatalf("discarded versions = %d, want %d", len(hist.Discarded), len(invalidCases))
			}
			for _, d := range hist.Discarded {
				if d.Reason != "invalid_app_manifest" {
					t.Fatalf("discarded seq %d reason = %q, want %q", d.Seq, d.Reason, "invalid_app_manifest")
				}
			}
		})
	}
}

type appExplainingTestHost struct {
	*appTestHost
	missing map[string][]string
}

func (h *appExplainingTestHost) MissingScopes(_ context.Context, permission string) []string {
	return h.missing[permission]
}

func TestAppCreatePreflight_MissingScopesFailsWithoutBurningVersion(t *testing.T) {
	validHTML := []byte("<!doctype html><html><body>App</body></html>")
	validManifest := []byte(`{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]}`)
	makeFiles := func() []ManifestFile {
		htmlSum := sha256.Sum256(validHTML)
		manSum := sha256.Sum256(validManifest)
		return []ManifestFile{
			{Path: "index.html", Size: int64(len(validHTML)), SHA256: hex.EncodeToString(htmlSum[:])},
			{Path: AppManifestFilename, Size: int64(len(validManifest)), SHA256: hex.EncodeToString(manSum[:])},
		}
	}

	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			baseHost := &appTestHost{
				kind: PrincipalKindAgent,
				ref:  "agent-1",
				home: "proj-1",
				perms: map[string]bool{
					PermissionCreate:     true,
					PermissionRead:       true,
					PermissionAppPublish: false,
					PermissionAppRespond: false,
				},
			}
			explainerHost := &appExplainingTestHost{
				appTestHost: baseHost,
				missing: map[string][]string{
					PermissionAppPublish: {"project:artifact:app:publish"},
					PermissionAppRespond: {"project:artifact:app:respond"},
				},
			}
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			svc := NewService(explainerHost)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			appHost := &stubAppHost{enabled: true}
			svc.SetAppHost(appHost)
			h := svc.Handler()

			postJSON := func(path string, body any) *httptest.ResponseRecorder {
				t.Helper()
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec
			}

			const key = "preflight-todo"
			createReq := CreateVersionRequest{
				Title: "Todo App",
				Key:   key,
				Scope: "proj-1",
				Entry: "index.html",
				Files: makeFiles(),
				App:   true,
			}

			// 1. Both app scopes missing on POST /api/v1/artifacts -> 403 missing_scope,
			// citing canonical scope names, and no artifact/version created.
			rec := postJSON(RouteCollection, createReq)
			if rec.Code != http.StatusForbidden || errCode(t, rec) != CodeMissingScope {
				t.Fatalf("both scopes missing: status=%d code=%q body=%s, want 403 %q", rec.Code, errCode(t, rec), rec.Body.String(), CodeMissingScope)
			}
			body := rec.Body.String()
			if !strings.Contains(body, "project:artifact:app:publish") || !strings.Contains(body, "project:artifact:app:respond") {
				t.Fatalf("missing canonical scope names in body: %s", body)
			}
			if strings.Contains(body, "artifact.app.publish") || strings.Contains(body, "artifact.app.respond") {
				t.Fatalf("legacy dot-style permission names leaked in body: %s", body)
			}
			if _, err := st.GetArtifactByKey(ctx, ScopeKindProject, "proj-1", PrincipalKindAgent, "agent-1", key); !errors.Is(err, ErrNotFound) {
				t.Fatalf("artifact must not be created on preflight failure, got err=%v", err)
			}

			// 2. Single scope missing (only respond) -> 403 missing_scope naming only respond.
			baseHost.perms[PermissionAppPublish] = true
			explainerHost.missing[PermissionAppPublish] = nil
			rec = postJSON(RouteCollection, createReq)
			if rec.Code != http.StatusForbidden || errCode(t, rec) != CodeMissingScope {
				t.Fatalf("respond scope missing: status=%d code=%q body=%s", rec.Code, errCode(t, rec), rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "project:artifact:app:respond") || strings.Contains(rec.Body.String(), "project:artifact:app:publish") {
				t.Fatalf("expected only respond scope in body: %s", rec.Body.String())
			}

			// 3. Non-explaining host -> 403 forbidden with canonical scope names (no artifact created).
			svc.host = baseHost
			rec = postJSON(RouteCollection, createReq)
			if rec.Code != http.StatusForbidden || errCode(t, rec) != "forbidden" {
				t.Fatalf("non-explaining host: status=%d code=%q body=%s", rec.Code, errCode(t, rec), rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "project:artifact:app:publish") || !strings.Contains(rec.Body.String(), "project:artifact:app:respond") {
				t.Fatalf("expected canonical scope names in forbidden body: %s", rec.Body.String())
			}
			svc.host = explainerHost

			// 4. Experiment disabled -> 404 experiment_disabled (no artifact created).
			appHost.enabled = false
			rec = postJSON(RouteCollection, createReq)
			if rec.Code != http.StatusNotFound || errCode(t, rec) != "experiment_disabled" {
				t.Fatalf("experiment disabled: status=%d code=%q body=%s", rec.Code, errCode(t, rec), rec.Body.String())
			}
			appHost.enabled = true

			// 5. Grant both app scopes: first successful publish gets v1 (not v2!).
			baseHost.perms[PermissionAppPublish] = true
			baseHost.perms[PermissionAppRespond] = true
			explainerHost.missing[PermissionAppPublish] = nil
			explainerHost.missing[PermissionAppRespond] = nil

			rec = postJSON(RouteCollection, createReq)
			if rec.Code != http.StatusCreated {
				t.Fatalf("create with scopes: status=%d body=%s, want 201", rec.Code, rec.Body.String())
			}
			var pend PendingVersionResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &pend); err != nil {
				t.Fatalf("decode pending: %v", err)
			}
			if pend.Version == nil || pend.Version.Seq != 1 {
				t.Fatalf("first publish seq = %+v, want 1 (no burned v1)", pend.Version)
			}
			artID := pend.Artifact.ID
			for name, data := range map[string][]byte{"index.html": validHTML, AppManifestFilename: validManifest} {
				putReq := httptest.NewRequest(http.MethodPut, RouteByID+artID+"/versions/1/files/"+name, bytes.NewReader(data))
				putRec := httptest.NewRecorder()
				h.ServeHTTP(putRec, putReq)
				if putRec.Code != http.StatusNoContent {
					t.Fatalf("PUT %s: %d %s", name, putRec.Code, putRec.Body.String())
				}
			}
			finRec := postJSON(RouteByID+artID+"/versions/1/finalize", FinalizeRequest{App: true})
			if finRec.Code != http.StatusOK {
				t.Fatalf("finalize v1: %d %s", finRec.Code, finRec.Body.String())
			}

			// 6. Revoke app scopes and attempt POST /{id}/versions with App: true -> 403 missing_scope,
			// no v2 allocated.
			baseHost.perms[PermissionAppPublish] = false
			baseHost.perms[PermissionAppRespond] = false
			explainerHost.missing[PermissionAppPublish] = []string{"project:artifact:app:publish"}
			explainerHost.missing[PermissionAppRespond] = []string{"project:artifact:app:respond"}

			verReq := CreateVersionRequest{
				Entry: "index.html",
				Files: makeFiles(),
				App:   true,
			}
			rec = postJSON(RouteByID+artID+"/versions", verReq)
			if rec.Code != http.StatusForbidden || errCode(t, rec) != CodeMissingScope {
				t.Fatalf("append version without app scopes: status=%d code=%q body=%s", rec.Code, errCode(t, rec), rec.Body.String())
			}
			if _, err := st.GetVersion(ctx, artID, 2); !errors.Is(err, ErrNotFound) {
				t.Fatalf("v2 must not be allocated when append preflight fails, got err=%v", err)
			}

			// 7. Direct caller that omits App: true on CreateVersion is still blocked at finalize
			// (server-side finalize check remains intact).
			verReqNoApp := CreateVersionRequest{
				Entry: "index.html",
				Files: makeFiles(),
				App:   false,
			}
			rec = postJSON(RouteByID+artID+"/versions", verReqNoApp)
			if rec.Code != http.StatusCreated {
				t.Fatalf("append non-app version: status=%d body=%s", rec.Code, rec.Body.String())
			}
			var pend2 PendingVersionResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &pend2); err != nil {
				t.Fatalf("decode pend2: %v", err)
			}
			if pend2.Version == nil || pend2.Version.Seq != 2 {
				t.Fatalf("expected seq=2 after failed preflight, got %+v", pend2.Version)
			}
			finRec2 := postJSON(RouteByID+artID+"/versions/2/finalize", FinalizeRequest{App: true})
			if finRec2.Code != http.StatusForbidden || errCode(t, finRec2) != CodeMissingScope {
				t.Fatalf("finalize without app scopes: status=%d code=%q body=%s, want 403 %q", finRec2.Code, errCode(t, finRec2), finRec2.Body.String(), CodeMissingScope)
			}
			if !strings.Contains(finRec2.Body.String(), "project:artifact:app:publish") || !strings.Contains(finRec2.Body.String(), "project:artifact:app:respond") {
				t.Fatalf("finalize error missing canonical scope names: %s", finRec2.Body.String())
			}
		})
	}
}

func TestAppHTTP_ViewerIneligibleReturns403DistinctFromRevoked(t *testing.T) {
	ctx := context.Background()
	db, _ := testBackends()[0].open(t)
	st := NewStore(db, testBackends()[0].driver)
	if err := st.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	artID := uuid.NewString()
	verID := uuid.NewString()
	v := &Version{
		ID:            verID,
		ArtifactID:    artID,
		Seq:           1,
		Kind:          VersionKindPublish,
		EntryPath:     "index.html",
		CreatedByKind: PrincipalKindAgent,
		CreatedByRef:  "agent-1",
		CreatedAt:     now,
		State:         VersionStatePending,
	}
	if err := st.CreatePending(ctx, &Artifact{
		ID:        artID,
		ScopeKind: ScopeKindProject,
		ScopeRef:  "proj-1",
		OwnerKind: PrincipalKindAgent,
		OwnerRef:  "agent-1",
		Title:     "Ineligible App",
		CreatedAt: now,
		UpdatedAt: now,
	}, v, []File{{
		VersionID: verID,
		Path:      "index.html",
		Size:      10,
		SHA256:    strings.Repeat("a", 64),
		MediaType: "text/html",
		Origin:    FileOriginUpload,
	}}, nil); err != nil {
		t.Fatalf("CreatePending: %v", err)
	}
	claim, err := st.ClaimFinalize(ctx, artID, 1, now.Add(-time.Hour))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, 1, claim, nil, 0, &AppVersionDecl{
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ManifestDigest: "digest-inelig",
		ContractJSON:   `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"ping","label":"Ping","mode":"typed","input":{},"output":{"ok":{"kind":"boolean","type":"boolean"}}}]}`,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}

	appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
		sum := sha256.Sum256(append([]byte("app:"), s...))
		return sum[:]
	})
	keys := AppBindingKeys{
		Ring:    keyring.Legacy("super-secret-ring-material-32bytes").Signing(),
		Purpose: appPurpose,
	}
	local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}

	host := &appTestHost{
		kind: PrincipalKindUser,
		ref:  "fixture-a",
		perms: map[string]bool{
			PermissionRead:      true,
			PermissionAppInvoke: true,
		},
	}
	svc := NewService(host)
	svc.SetStore(st)
	svc.SetBlobStorage(local, "hub-1")
	ah := &stubAppHost{
		enabled:   true,
		keys:      keys,
		viewerErr: ErrAppViewerIneligible,
	}
	svc.SetAppHost(ah)
	h := svc.Handler()

	// 1. POST /app/load returns 403 viewer_ineligible (no binding issued).
	loadRec := httptest.NewRecorder()
	loadReq := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load", bytes.NewBufferString(`{"seq":1,"mountId":"m1","surface":"web"}`))
	h.ServeHTTP(loadRec, loadReq)
	if loadRec.Code != http.StatusForbidden || errCode(t, loadRec) != "viewer_ineligible" {
		t.Fatalf("load status=%d code=%q body=%s, want 403 viewer_ineligible", loadRec.Code, errCode(t, loadRec), loadRec.Body.String())
	}
	if strings.Contains(loadRec.Body.String(), "authority_revoked") {
		t.Fatalf("load must not mislabel ineligible viewer as authority_revoked: %s", loadRec.Body.String())
	}

	// 2. POST /app/requests returns 403 viewer_ineligible even with a validly signed binding (never 202).
	binding, _, err := SignAppBinding(keys, AppBindingClaims{
		ViewerID:       "fixture-a",
		ProjectID:      "proj-1",
		OwnerAgentID:   "agent-1",
		ArtifactID:     artID,
		VersionID:      verID,
		Seq:            1,
		ManifestDigest: "digest-inelig",
		MountID:        "m1",
		Surface:        AppSurfaceWeb,
	})
	if err != nil {
		t.Fatalf("SignAppBinding: %v", err)
	}
	body, _ := json.Marshal(map[string]any{
		"binding":     binding,
		"mountId":     "m1",
		"operationId": uuid.NewString(),
		"action":      "ping",
		"input":       map[string]any{},
	})
	actRec := httptest.NewRecorder()
	actReq := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests", bytes.NewReader(body))
	h.ServeHTTP(actRec, actReq)
	if actRec.Code != http.StatusForbidden || errCode(t, actRec) != "viewer_ineligible" {
		t.Fatalf("action status=%d code=%q body=%s, want 403 viewer_ineligible", actRec.Code, errCode(t, actRec), actRec.Body.String())
	}

	// 3. GET /app/requests returns 403 viewer_ineligible.
	listRec := httptest.NewRecorder()
	listReq := httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests?version=1", nil)
	h.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusForbidden || errCode(t, listRec) != "viewer_ineligible" {
		t.Fatalf("list status=%d code=%q body=%s, want 403 viewer_ineligible", listRec.Code, errCode(t, listRec), listRec.Body.String())
	}

	// 4. SnapshotViewerAuthority returning ErrAppViewerIneligible also maps to 403 viewer_ineligible (never 500 or 202).
	ah.viewerErr = nil
	ah.snapshotErr = ErrAppViewerIneligible
	actRec2 := httptest.NewRecorder()
	actReq2 := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests", bytes.NewReader(body))
	h.ServeHTTP(actRec2, actReq2)
	if actRec2.Code != http.StatusForbidden || errCode(t, actRec2) != "viewer_ineligible" {
		t.Fatalf("snapshot ineligible status=%d code=%q body=%s, want 403 viewer_ineligible", actRec2.Code, errCode(t, actRec2), actRec2.Body.String())
	}
}
