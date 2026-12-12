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

package secret

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// faultSMClient is a versionedMockSMClient whose reads and writes can be made
// to fail, or whose reads can return a substituted value, per secret path.
// Embedding versionedMockSMClient gives migration tests real per-version
// ENABLED/DISABLED state and /versions/latest resolution (latest = newest
// created version regardless of state).
type faultSMClient struct {
	*versionedMockSMClient
	fmu        sync.Mutex
	accessData map[string][]byte // full secret path -> substituted read-back
	accessErr  map[string]error  // full secret path -> read-back error
	addErr     map[string]error  // full secret path -> AddSecretVersion error
	adds       int               // AddSecretVersion calls
	disables   int               // DisableSecretVersion calls
}

func trimVersion(name string) string {
	if i := strings.Index(name, "/versions/"); i >= 0 {
		return name[:i]
	}
	return name
}

func (f *faultSMClient) AccessSecretVersion(ctx context.Context, req *smpb.AccessSecretVersionRequest) (*smpb.AccessSecretVersionResponse, error) {
	path := trimVersion(req.Name)
	f.fmu.Lock()
	err, hasErr := f.accessErr[path]
	data, hasData := f.accessData[path]
	f.fmu.Unlock()
	if hasErr {
		return nil, err
	}
	if hasData {
		return &smpb.AccessSecretVersionResponse{Name: req.Name, Payload: &smpb.SecretPayload{Data: data}}, nil
	}
	return f.versionedMockSMClient.AccessSecretVersion(ctx, req)
}

func (f *faultSMClient) AddSecretVersion(ctx context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	f.fmu.Lock()
	err, hasErr := f.addErr[req.Parent]
	f.adds++
	f.fmu.Unlock()
	if hasErr {
		return nil, err
	}
	return f.versionedMockSMClient.AddSecretVersion(ctx, req)
}

func (f *faultSMClient) DisableSecretVersion(ctx context.Context, req *smpb.DisableSecretVersionRequest) (*smpb.SecretVersion, error) {
	f.fmu.Lock()
	f.disables++
	f.fmu.Unlock()
	return f.versionedMockSMClient.DisableSecretVersion(ctx, req)
}

func (f *faultSMClient) disableCount() int {
	f.fmu.Lock()
	defer f.fmu.Unlock()
	return f.disables
}

func (f *faultSMClient) latestValue(path string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.versions[path]
	if len(list) == 0 {
		return "", false
	}
	latest := list[len(list)-1]
	if latest.state != smpb.SecretVersion_ENABLED {
		return "", false
	}
	return string(latest.data), true
}

func (f *faultSMClient) versionStates(path string) []smpb.SecretVersion_State {
	f.mu.Lock()
	defer f.mu.Unlock()
	list := f.versions[path]
	out := make([]smpb.SecretVersion_State, len(list))
	for i, v := range list {
		out[i] = v.state
	}
	return out
}

func (f *faultSMClient) clearFaults() {
	f.fmu.Lock()
	defer f.fmu.Unlock()
	f.accessData = map[string][]byte{}
	f.accessErr = map[string]error{}
	f.addErr = map[string]error{}
}

// migrationFixture is a Hub database whose secrets are written by a
// LocalBackend with a real (legacy-mode, encrypting) cipher, and a
// GCPBackend over the same database with a fault-injecting mock Secret
// Manager.
type migrationFixture struct {
	st     store.Store
	cipher *ValueCipher
	local  *LocalBackend
	gcp    *GCPBackend
	sm     *faultSMClient
}

const migScopeID = "user-1"

func newMigrationFixture(t *testing.T) *migrationFixture {
	t.Helper()
	return newMigrationFixtureWith(t, NewLegacyValueCipher("migration-test-shared-secret"))
}

func newMigrationFixtureWith(t *testing.T, c *ValueCipher) *migrationFixture {
	t.Helper()
	st, err := newTestStore(":memory:")
	if err != nil {
		t.Fatalf("failed to create test store: %v", err)
	}
	sm := &faultSMClient{versionedMockSMClient: newVersionedMockSMClient()}
	sm.clearFaults()
	return &migrationFixture{
		st:     st,
		cipher: c,
		local:  NewLocalBackendWithCipher(st, "test-hub-id", c),
		gcp:    NewGCPBackendWithClient(st, sm, "test-project", "test-hub-id"),
		sm:     sm,
	}
}

// seed stores value for name in user scope through the LocalBackend, checks
// that the row holds an encrypted at-rest form, and returns that form.
func (f *migrationFixture) seed(t *testing.T, name, value string) string {
	t.Helper()
	return f.seedAs(t, name, value, store.SecretTypeEnvironment, store.ScopeUser, migScopeID)
}

func (f *migrationFixture) seedAs(t *testing.T, name, value, secretType, scope, scopeID string) string {
	t.Helper()
	ctx := context.Background()
	if _, _, err := f.local.Set(ctx, &SetSecretInput{
		Name: name, Value: value, SecretType: secretType, Scope: scope, ScopeID: scopeID,
	}); err != nil {
		t.Fatalf("seeding %s: %v", name, err)
	}
	raw, err := f.st.GetSecretValue(ctx, name, scope, scopeID)
	if err != nil {
		t.Fatalf("reading seeded %s: %v", name, err)
	}
	if raw == value || raw == "" {
		t.Fatalf("precondition: %s must be stored encrypted at rest", name)
	}
	return raw
}

// path is the full Secret Manager path the backend writes name to.
func (f *migrationFixture) path(name, scope, scopeID string) string {
	return "projects/test-project/secrets/" + f.gcp.gcpSecretName(name, scope, scopeID)
}

// smValue is the latest enabled Secret Manager value written for name in user
// scope, and whether one exists.
func (f *migrationFixture) smValue(name string) (string, bool) {
	return f.smValueFor(name, store.ScopeUser, migScopeID)
}

func (f *migrationFixture) smValueFor(name, scope, scopeID string) (string, bool) {
	return f.sm.latestValue(f.path(name, scope, scopeID))
}

func (f *migrationFixture) run(t *testing.T, dryRun bool) (MigrationReport, string, error) {
	t.Helper()
	var log bytes.Buffer
	report, err := MigrateLocalToGCP(context.Background(), f.st, f.cipher, f.gcp, dryRun, &log)
	return report, log.String(), err
}

// assertKeptLocal checks that name's row is untouched: no Secret Manager
// reference, the same stored form as before, and still readable through
// the local backend (so under the local key).
func (f *migrationFixture) assertKeptLocal(t *testing.T, name, rawBefore, plain string) {
	t.Helper()
	ctx := context.Background()
	row, err := f.st.GetSecret(ctx, name, store.ScopeUser, migScopeID)
	if err != nil {
		t.Fatalf("GetSecret %s: %v", name, err)
	}
	if row.SecretRef != "" {
		t.Errorf("%s: row was marked migrated (has a reference)", name)
	}
	raw, err := f.st.GetSecretValue(ctx, name, store.ScopeUser, migScopeID)
	if err != nil {
		t.Fatalf("GetSecretValue %s: %v", name, err)
	}
	if raw != rawBefore {
		t.Errorf("%s: stored local form changed", name)
	}
	sv, err := f.local.Get(ctx, name, store.ScopeUser, migScopeID)
	if err != nil {
		t.Fatalf("%s: no longer readable under the local key: %v", name, err)
	}
	if sv.Value != plain {
		t.Errorf("%s: local read returned a different value", name)
	}
}

// assertNoLeak fails when any of the outputs contains any of the
// sensitive strings. It never prints a sensitive string itself.
func assertNoLeak(t *testing.T, report MigrationReport, err error, log string, sensitive ...string) {
	t.Helper()
	rj, mErr := json.Marshal(report)
	if mErr != nil {
		t.Fatalf("marshal report: %v", mErr)
	}
	outputs := map[string]string{"log": log, "report": string(rj)}
	if err != nil {
		outputs["error"] = err.Error()
	}
	for where, text := range outputs {
		for i, s := range sensitive {
			if s != "" && strings.Contains(text, s) {
				t.Errorf("%s contains sensitive string #%d", where, i)
			}
		}
	}
}

func TestMigrateLocalToGCP_NoSecrets(t *testing.T) {
	f := newMigrationFixture(t)
	t.Cleanup(func() { _ = f.st.Close() })
	report, _, err := f.run(t, false)
	if err != nil {
		t.Fatal(err)
	}
	if report.Migrated != 0 || report.Repaired != 0 || report.Verified != 0 ||
		report.Gone != 0 || report.incomplete() != 0 || len(report.DecodeFailedIDs) != 0 || report.DryRun {
		t.Errorf("expected a completed migration with no work, got %+v", report)
	}
	if added, disabled := f.addCount(), f.sm.disableCount(); added != 0 || disabled != 0 {
		t.Errorf("empty migration attempted to add %d and disable %d secret versions", added, disabled)
	}
}

func TestMigrateLocalToGCP_WritesDecodedValue(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-api-key-value-1"
	raw := f.seed(t, "API_KEY", plain)

	report, log, err := f.run(t, false)
	if err != nil {
		t.Fatalf("MigrateLocalToGCP: %v", err)
	}
	if report.Migrated != 1 {
		t.Fatalf("Migrated = %d, want 1", report.Migrated)
	}
	got, ok := f.smValue("API_KEY")
	if !ok {
		t.Fatal("no Secret Manager value written")
	}
	if got != plain {
		t.Fatal("Secret Manager holds a value other than the decoded original")
	}
	row, err := f.st.GetSecret(context.Background(), "API_KEY", store.ScopeUser, migScopeID)
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	if row.SecretRef == "" {
		t.Fatal("migrated row has no Secret Manager reference")
	}
	assertNoLeak(t, report, nil, log, plain, raw)
}

func TestMigrateLocalToGCP_ReadBackMismatchKeepsRowAndIncomplete(t *testing.T) {
	f := newMigrationFixture(t)
	const plainA, plainB, substituted = "plain-value-a", "plain-value-b", "substituted-readback-value"
	rawA := f.seed(t, "KEY_A", plainA)
	rawB := f.seed(t, "KEY_B", plainB)
	f.sm.accessData[f.path("KEY_B", store.ScopeUser, migScopeID)] = []byte(substituted)

	report, log, err := f.run(t, false)
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Migrated != 1 || report.Unverified != 1 {
		t.Fatalf("report = %+v, want 1 migrated and 1 unverified", report)
	}
	f.assertKeptLocal(t, "KEY_B", rawB, plainB)
	if got, _ := f.smValue("KEY_A"); got != plainA {
		t.Error("KEY_A was not migrated with its decoded value")
	}
	if !strings.Contains(log, "UNVERIFIED  KEY_B") {
		t.Error("log does not report KEY_B as unverified")
	}
	assertNoLeak(t, report, err, log, plainA, plainB, substituted, rawA, rawB)

	// Clearing the fault, a re-run verifies the remaining row and completes.
	f.sm.clearFaults()
	report, log, err = f.run(t, false)
	if err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if report.Migrated != 1 || report.Verified != 1 {
		t.Fatalf("re-run report = %+v, want 1 migrated and 1 verified", report)
	}
	if got, _ := f.smValue("KEY_B"); got != plainB {
		t.Error("re-run did not migrate KEY_B with its decoded value")
	}
	assertNoLeak(t, report, err, log, plainA, plainB, rawA, rawB)
}

func TestMigrateLocalToGCP_ReadBackErrorKeepsRowAndIncomplete(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-value-readback-error"
	raw := f.seed(t, "KEY_R", plain)
	f.sm.accessErr[f.path("KEY_R", store.ScopeUser, migScopeID)] = status.Error(codes.Unavailable, "backend unavailable")

	report, log, err := f.run(t, false)
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Unverified != 1 || report.Migrated != 0 {
		t.Fatalf("report = %+v, want 1 unverified", report)
	}
	f.assertKeptLocal(t, "KEY_R", raw, plain)
	assertNoLeak(t, report, err, log, plain, raw)
}

func TestMigrateLocalToGCP_WriteFailureKeepsRowAndIncomplete(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-value-write-failure"
	raw := f.seed(t, "KEY_W", plain)
	f.sm.addErr[f.path("KEY_W", store.ScopeUser, migScopeID)] = status.Error(codes.Internal, "write rejected")

	report, log, err := f.run(t, false)
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Failed != 1 || report.Migrated != 0 {
		t.Fatalf("report = %+v, want 1 failed", report)
	}
	if strings.Contains(log, "write rejected") {
		t.Error("log carries the Secret Manager error text")
	}
	f.assertKeptLocal(t, "KEY_W", raw, plain)
	assertNoLeak(t, report, err, log, plain, raw)
}

// undecodable is a well-formed enc:v1: envelope that no key opens.
func undecodable() string {
	return "enc:v1:" + base64.StdEncoding.EncodeToString(make([]byte, 48))
}

func TestMigrateLocalToGCP_DecodeFailureSkipsRowByID(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-value-good"
	rawGood := f.seed(t, "GOOD_KEY", plain)
	badID := tid("undecodable-row")
	bad := undecodable()
	if _, err := f.st.UpsertSecret(context.Background(), &store.Secret{
		ID: badID, Key: "BAD_KEY", EncryptedValue: bad, SecretType: store.SecretTypeEnvironment,
		Scope: store.ScopeUser, ScopeID: migScopeID,
	}); err != nil {
		t.Fatalf("UpsertSecret: %v", err)
	}

	report, log, err := f.run(t, false)
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.DecodeFailed != 1 || len(report.DecodeFailedIDs) != 1 || report.DecodeFailedIDs[0] != badID {
		t.Fatalf("report = %+v, want the one decode failure reported by row ID", report)
	}
	if report.Migrated != 1 {
		t.Fatalf("Migrated = %d, want 1 (the good row)", report.Migrated)
	}
	if _, ok := f.smValue("BAD_KEY"); ok {
		t.Error("an undecodable row was written to Secret Manager")
	}
	row, gErr := f.st.GetSecret(context.Background(), "BAD_KEY", store.ScopeUser, migScopeID)
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef != "" {
		t.Error("an undecodable row was marked migrated")
	}
	var decodeLine string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "SKIP-DECODE") {
			decodeLine = line
		}
	}
	if !strings.Contains(decodeLine, badID) {
		t.Error("the decode-failure line does not name the row ID")
	}
	if strings.Contains(decodeLine, "BAD_KEY") || strings.Contains(decodeLine, store.ScopeUser) {
		t.Error("the decode-failure line names more than the row ID")
	}
	assertNoLeak(t, report, err, log, plain, rawGood, bad)
}

func TestMigrateLocalToGCP_DryRunDecodesAndWritesNothing(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-value-dry-run"
	raw := f.seed(t, "DRY_KEY", plain)
	badID := tid("dry-undecodable-row")
	if _, err := f.st.UpsertSecret(context.Background(), &store.Secret{
		ID: badID, Key: "DRY_BAD", EncryptedValue: undecodable(), SecretType: store.SecretTypeEnvironment,
		Scope: store.ScopeUser, ScopeID: migScopeID,
	}); err != nil {
		t.Fatalf("UpsertSecret: %v", err)
	}

	report, log, err := f.run(t, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if report.Migrated != 1 || report.DecodeFailed != 1 || !report.DryRun {
		t.Fatalf("report = %+v, want 1 would-migrate and 1 decode failure", report)
	}
	f.sm.mu.Lock()
	n := len(f.sm.versions)
	f.sm.mu.Unlock()
	if n != 0 {
		t.Fatalf("dry run wrote %d Secret Manager value(s)", n)
	}
	f.assertKeptLocal(t, "DRY_KEY", raw, plain)
	assertNoLeak(t, report, err, log, plain, raw)
}

func TestMigrateLocalToGCP_InternalSecretKeepsLocalBackup(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-internal-key"
	raw := f.seedAs(t, "INTERNAL_KEY", plain, store.SecretTypeInternal, store.ScopeHub, "test-hub-id")

	report, log, err := f.run(t, false)
	if err != nil {
		t.Fatalf("MigrateLocalToGCP: %v", err)
	}
	if report.Migrated != 1 {
		t.Fatalf("Migrated = %d, want 1", report.Migrated)
	}
	got, ok := f.smValueFor("INTERNAL_KEY", store.ScopeHub, "test-hub-id")
	if !ok || got != plain {
		t.Error("Secret Manager holds a value other than the decoded original")
	}
	row, gErr := f.st.GetSecret(context.Background(), "INTERNAL_KEY", store.ScopeHub, "test-hub-id")
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef == "" || row.EncryptedValue != raw {
		t.Error("an internal secret must gain a reference and keep its local backup")
	}
	assertNoLeak(t, report, err, log, plain, raw)
}

func TestMigrateLocalToGCP_RefusesWithoutCipher(t *testing.T) {
	for name, c := range map[string]*ValueCipher{"nil": nil, "zero": {}} {
		t.Run(name, func(t *testing.T) {
			f := newMigrationFixture(t)
			f.seed(t, "API_KEY", "plain-value-no-cipher")
			var log bytes.Buffer
			_, err := MigrateLocalToGCP(context.Background(), f.st, c, f.gcp, false, &log)
			if !errors.Is(err, ErrCipherNotConfigured) {
				t.Fatalf("err = %v, want ErrCipherNotConfigured", err)
			}
			f.sm.mu.Lock()
			n := len(f.sm.versions)
			f.sm.mu.Unlock()
			if n != 0 {
				t.Fatalf("wrote %d Secret Manager value(s) without a cipher", n)
			}
		})
	}
}

func TestGCPBackendSetVerifiedIfMatches_MismatchLeavesRowUntouched(t *testing.T) {
	f := newMigrationFixture(t)
	const plain, substituted = "plain-set-verified", "other-value"
	raw := f.seed(t, "SV_KEY", plain)
	row, err := f.st.GetSecret(context.Background(), "SV_KEY", store.ScopeUser, migScopeID)
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}
	f.sm.accessData[f.path("SV_KEY", store.ScopeUser, migScopeID)] = []byte(substituted)

	applied, err := f.gcp.SetVerifiedIfMatches(context.Background(), &SetSecretInput{
		Name: "SV_KEY", Value: plain, SecretType: store.SecretTypeEnvironment, Scope: store.ScopeUser, ScopeID: migScopeID,
	}, store.SecretRefCondition{ID: row.ID, Ref: "", Version: row.Version, SecretType: row.SecretType})
	if applied || !errors.Is(err, ErrSecretVerify) {
		t.Fatalf("applied=%v err=%v, want false and ErrSecretVerify", applied, err)
	}
	if strings.Contains(err.Error(), plain) || strings.Contains(err.Error(), substituted) {
		t.Error("the verify error carries a value")
	}
	f.assertKeptLocal(t, "SV_KEY", raw, plain)

	// Clear read-back fault and verify each CAS predicate field independently
	// rejects a mismatch without modifying the DB row.
	f.sm.clearFaults()
	input := &SetSecretInput{
		Name: "SV_KEY", Value: plain, SecretType: store.SecretTypeEnvironment, Scope: store.ScopeUser, ScopeID: migScopeID,
	}
	for _, tc := range []struct {
		name string
		cond store.SecretRefCondition
	}{
		{name: "wrong-id", cond: store.SecretRefCondition{ID: tid("wrong-row-id"), Ref: "", Version: row.Version, SecretType: row.SecretType}},
		{name: "wrong-ref", cond: store.SecretRefCondition{ID: row.ID, Ref: "gcpsm:projects/p/secrets/other", Version: row.Version, SecretType: row.SecretType}},
		{name: "wrong-version", cond: store.SecretRefCondition{ID: row.ID, Ref: "", Version: row.Version + 1, SecretType: row.SecretType}},
		{name: "wrong-secret-type", cond: store.SecretRefCondition{ID: row.ID, Ref: "", Version: row.Version, SecretType: store.SecretTypeFile}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			applied, err := f.gcp.SetVerifiedIfMatches(context.Background(), input, tc.cond)
			if err != nil || applied {
				t.Fatalf("SetVerifiedIfMatches(%s) = (%v, %v), want (false, nil)", tc.name, applied, err)
			}
			f.assertKeptLocal(t, "SV_KEY", raw, plain)
		})
	}
}

// seedOldRawCopy reproduces a migration made before values were decoded:
// value is stored at rest through the LocalBackend, then that stored form
// is written to Secret Manager with Set, exactly as the old migration did.
// It returns the stored form, which is now Secret Manager's value.
func (f *migrationFixture) seedOldRawCopy(t *testing.T, name, value string) string {
	t.Helper()
	raw := f.seed(t, name, value)
	if _, _, err := f.gcp.Set(context.Background(), &SetSecretInput{
		Name: name, Value: raw, SecretType: store.SecretTypeEnvironment, Scope: store.ScopeUser, ScopeID: migScopeID,
	}); err != nil {
		t.Fatalf("old raw copy of %s: %v", name, err)
	}
	if got, _ := f.smValue(name); got != raw {
		t.Fatalf("precondition: Secret Manager must hold the at-rest form of %s", name)
	}
	return raw
}

// seedRef stores value in Secret Manager for name, the way a correct
// migration or a direct write leaves it.
func (f *migrationFixture) seedRef(t *testing.T, name, value string) {
	t.Helper()
	if _, _, err := f.gcp.Set(context.Background(), &SetSecretInput{
		Name: name, Value: value, SecretType: store.SecretTypeEnvironment, Scope: store.ScopeUser, ScopeID: migScopeID,
	}); err != nil {
		t.Fatalf("seeding %s in Secret Manager: %v", name, err)
	}
}

func (f *migrationFixture) addCount() int {
	f.sm.fmu.Lock()
	defer f.sm.fmu.Unlock()
	return f.sm.adds
}

func TestMigrateLocalToGCP_RepairsEnvelopeFromOldRawCopy(t *testing.T) {
	for name, c := range map[string]*ValueCipher{
		"legacy":  NewLegacyValueCipher("migration-test-shared-secret"),
		"managed": ciphertestRing(t, "k1"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newMigrationFixtureWith(t, c)
			const plain = "plain-value-old-run"
			raw := f.seedOldRawCopy(t, "OLD_KEY", plain)

			report, log, err := f.run(t, false)
			if err != nil {
				t.Fatalf("MigrateLocalToGCP: %v", err)
			}
			if report.Repaired != 1 || report.Verified != 0 {
				t.Fatalf("report = %+v, want 1 repaired", report)
			}
			if got, _ := f.smValue("OLD_KEY"); got != plain {
				t.Fatal("Secret Manager does not hold the decoded original after the repair")
			}
			row, gErr := f.st.GetSecret(context.Background(), "OLD_KEY", store.ScopeUser, migScopeID)
			if gErr != nil {
				t.Fatalf("GetSecret: %v", gErr)
			}
			if row.SecretRef == "" {
				t.Fatal("repaired row lost its Secret Manager reference")
			}
			assertNoLeak(t, report, err, log, plain, raw)

			// A second run finds nothing left to repair.
			report, _, err = f.run(t, false)
			if err != nil || report.Repaired != 0 || report.Verified != 1 {
				t.Fatalf("second run: report = %+v, err = %v; want 1 verified", report, err)
			}
		})
	}
}

func TestMigrateLocalToGCP_RepairDryRunWritesNothing(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-value-old-run-dry"
	raw := f.seedOldRawCopy(t, "OLD_DRY", plain)
	before := f.addCount()

	report, log, err := f.run(t, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if report.Repaired != 1 {
		t.Fatalf("report = %+v, want 1 would-repair", report)
	}
	if f.addCount() != before {
		t.Fatal("dry run wrote to Secret Manager")
	}
	if got, _ := f.smValue("OLD_DRY"); got != raw {
		t.Fatal("dry run changed the Secret Manager value")
	}
	assertNoLeak(t, report, err, log, plain, raw)
}

// TestMigrateLocalToGCP_LeavesRealValuesAlone covers values that must not
// be taken for a local envelope: a plaintext value (which a legacy-mode
// cipher reads back unchanged, and a managed cipher refuses as unadmitted
// plaintext), a value that mentions the envelope prefix, and one that
// starts with it but does not parse as an envelope.
func TestMigrateLocalToGCP_LeavesRealValuesAlone(t *testing.T) {
	values := map[string]string{
		"plaintext":         "a-real-plaintext-secret-value",
		"mentions-envelope": "value-with-enc:v1:-inside",
		"does-not-parse":    "enc:v1:not-base64!",
	}
	for cname, c := range map[string]*ValueCipher{
		"legacy":  NewLegacyValueCipher("migration-test-shared-secret"),
		"managed": ciphertestRing(t, "k1"),
	} {
		for vname, value := range values {
			t.Run(cname+"/"+vname, func(t *testing.T) {
				f := newMigrationFixtureWith(t, c)
				f.seedRef(t, "REAL_KEY", value)
				before := f.addCount()

				report, log, err := f.run(t, false)
				if err != nil {
					t.Fatalf("MigrateLocalToGCP: %v", err)
				}
				if report.Verified != 1 || report.Repaired != 0 {
					t.Fatalf("report = %+v, want 1 verified and 0 repaired", report)
				}
				if f.addCount() != before {
					t.Fatal("a real value was rewritten")
				}
				if got, _ := f.smValue("REAL_KEY"); got != value {
					t.Fatal("the Secret Manager value changed")
				}
				assertNoLeak(t, report, err, log, value)
			})
		}
	}
}

func TestMigrateLocalToGCP_UnreadableRefIsIncomplete(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-value-unreadable-ref"
	f.seedRef(t, "REF_KEY", plain)
	f.sm.accessErr[f.path("REF_KEY", store.ScopeUser, migScopeID)] = status.Error(codes.PermissionDenied, "denied")

	report, log, err := f.run(t, false)
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Unverified != 1 {
		t.Fatalf("report = %+v, want 1 unverified", report)
	}
	if strings.Contains(log, "denied\n") {
		t.Error("log carries the Secret Manager error text")
	}
	assertNoLeak(t, report, err, log, plain)
}

// TestMigrateLocalToGCP_UnopenableEnvelopeIsIncomplete covers a Secret
// Manager value that parses as a local envelope but does not open under
// the local key (one sealed under a key absent from the cipher, and one
// that authenticates under no key): it is not a usable value, so the run
// must stay incomplete, and the value is not rewritten.
func TestMigrateLocalToGCP_UnopenableEnvelopeIsIncomplete(t *testing.T) {
	sealed, err := NewLegacyValueCipher("a-different-shared-secret").Encrypt("plain-under-absent-key")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	for cname, c := range map[string]*ValueCipher{
		"legacy":  NewLegacyValueCipher("migration-test-shared-secret"),
		"managed": ciphertestRing(t, "k1"),
	} {
		for vname, value := range map[string]string{
			"absent-key":   sealed,
			"no-key-opens": undecodable(),
		} {
			t.Run(cname+"/"+vname, func(t *testing.T) {
				f := newMigrationFixtureWith(t, c)
				f.seedRef(t, "GONE_KEY", value)
				before := f.addCount()

				report, log, err := f.run(t, false)
				if !errors.Is(err, ErrMigrationIncomplete) {
					t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
				}
				if report.Unverified != 1 || report.Verified != 0 || report.Repaired != 0 {
					t.Fatalf("report = %+v, want 1 unverified", report)
				}
				if f.addCount() != before {
					t.Fatal("an unopenable envelope was rewritten")
				}
				if !strings.Contains(log, "UNVERIFIED  GONE_KEY") {
					t.Error("log does not report the row as unverified")
				}
				assertNoLeak(t, report, err, log, value, "plain-under-absent-key")
			})
		}
	}
}

func TestMigrateLocalToGCP_RepairReadBackMismatchKeepsPreviousVersion(t *testing.T) {
	f := newMigrationFixture(t)
	const plain, substituted = "plain-value-repair-mismatch", "substituted-repair-readback"
	raw := f.seedOldRawCopy(t, "OLD_MISMATCH", plain)

	// The first read (the check) must see the envelope; only the read-back
	// after the write is substituted.
	hook := &readBackSubstitute{faultSMClient: f.sm, path: f.path("OLD_MISMATCH", store.ScopeUser, migScopeID), value: []byte(substituted)}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Unverified != 1 || report.Repaired != 0 {
		t.Fatalf("report = %+v, want 1 unverified", report)
	}
	if !strings.Contains(log, "UNVERIFIED  OLD_MISMATCH") || !strings.Contains(log, "the database row is left as it was") {
		t.Errorf("the unverified repair line does not report the row as unverified and left as it was: %s", log)
	}
	assertNoLeak(t, report, err, log, plain, raw, substituted)
}

// readBackSubstitute returns value for path on every read after the first.
type readBackSubstitute struct {
	*faultSMClient
	path  string
	value []byte
	reads int
}

func (r *readBackSubstitute) AccessSecretVersion(ctx context.Context, req *smpb.AccessSecretVersionRequest) (*smpb.AccessSecretVersionResponse, error) {
	if trimVersion(req.Name) == r.path {
		r.reads++
		if r.reads > 1 {
			return &smpb.AccessSecretVersionResponse{Name: req.Name, Payload: &smpb.SecretPayload{Data: r.value}}, nil
		}
	}
	return r.faultSMClient.AccessSecretVersion(ctx, req)
}

func TestMigrateLocalToGCP_NonSecretManagerRefIsUnverified(t *testing.T) {
	f := newMigrationFixture(t)
	if _, err := f.st.UpsertSecret(context.Background(), &store.Secret{
		ID: tid("other-ref-row"), Key: "OTHER_REF", SecretRef: "other:backend/path", SecretType: store.SecretTypeEnvironment,
		Scope: store.ScopeUser, ScopeID: migScopeID,
	}); err != nil {
		t.Fatalf("UpsertSecret: %v", err)
	}

	report, log, err := f.run(t, false)
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Unverified != 1 || report.Verified != 0 {
		t.Fatalf("report = %+v, want 1 unverified", report)
	}
	if !strings.Contains(log, "UNVERIFIED  OTHER_REF") {
		t.Error("log does not report the row as unverified")
	}
}

// TestMigrateLocalToGCP_KeepsInjectionModeAndAllowProgeny checks that a
// migration and a repair keep the row's injection mode and progeny
// opt-in instead of resetting them to their defaults.
func TestMigrateLocalToGCP_KeepsInjectionModeAndAllowProgeny(t *testing.T) {
	ctx := context.Background()
	input := func(name, value string) *SetSecretInput {
		return &SetSecretInput{
			Name: name, Value: value, SecretType: store.SecretTypeEnvironment, Scope: store.ScopeUser, ScopeID: migScopeID,
			InjectionMode: store.InjectionModeAlways, AllowProgeny: true,
		}
	}
	assertKept := func(t *testing.T, f *migrationFixture, name string) {
		t.Helper()
		row, err := f.st.GetSecret(ctx, name, store.ScopeUser, migScopeID)
		if err != nil {
			t.Fatalf("GetSecret %s: %v", name, err)
		}
		if row.SecretRef == "" {
			t.Fatalf("%s has no Secret Manager reference", name)
		}
		if row.InjectionMode != store.InjectionModeAlways || !row.AllowProgeny {
			t.Errorf("%s: injection mode %q, allow progeny %v; want %q and true", name, row.InjectionMode, row.AllowProgeny, store.InjectionModeAlways)
		}
	}

	t.Run("migrate", func(t *testing.T) {
		f := newMigrationFixture(t)
		if _, _, err := f.local.Set(ctx, input("FLAGS_KEY", "plain-flags-value")); err != nil {
			t.Fatalf("seeding: %v", err)
		}
		if report, _, err := f.run(t, false); err != nil || report.Migrated != 1 {
			t.Fatalf("report = %+v, err = %v; want 1 migrated", report, err)
		}
		assertKept(t, f, "FLAGS_KEY")
	})

	t.Run("repair", func(t *testing.T) {
		f := newMigrationFixture(t)
		if _, _, err := f.local.Set(ctx, input("FLAGS_OLD", "plain-flags-old")); err != nil {
			t.Fatalf("seeding: %v", err)
		}
		raw, err := f.st.GetSecretValue(ctx, "FLAGS_OLD", store.ScopeUser, migScopeID)
		if err != nil {
			t.Fatalf("GetSecretValue: %v", err)
		}
		// The old raw copy, with the row's flags.
		if _, _, err := f.gcp.Set(ctx, input("FLAGS_OLD", raw)); err != nil {
			t.Fatalf("old raw copy: %v", err)
		}
		if report, _, err := f.run(t, false); err != nil || report.Repaired != 1 {
			t.Fatalf("report = %+v, err = %v; want 1 repaired", report, err)
		}
		assertKept(t, f, "FLAGS_OLD")
		if got, _ := f.smValue("FLAGS_OLD"); got != "plain-flags-old" {
			t.Error("the repair did not write the decoded value")
		}
	})
}

// TestMigrateLocalToGCP_RepairWriteFailureLine: when a repair's write
// fails, no Secret Manager version was added, so the line says only that
// the row is left as it was.
func TestMigrateLocalToGCP_RepairWriteFailureLine(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-value-repair-write-failure"
	raw := f.seedOldRawCopy(t, "OLD_WRITE", plain)
	f.sm.addErr[f.path("OLD_WRITE", store.ScopeUser, migScopeID)] = status.Error(codes.Internal, "write rejected")

	report, log, err := f.run(t, false)
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Failed != 1 || report.Repaired != 0 {
		t.Fatalf("report = %+v, want 1 failed", report)
	}
	var line string
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, "ERROR  OLD_WRITE") {
			line = l
		}
	}
	if !strings.HasSuffix(line, "; the row is left as it was") {
		t.Errorf("the write-failure line must end with the row being left as it was, got %q", line)
	}
	if strings.Contains(line, "previous Secret Manager version") {
		t.Error("the write-failure line claims a kept previous version, but no version was added")
	}
	assertNoLeak(t, report, err, log, plain, raw)
}

// TestMigrateLocalToGCP_NilStoreAndLogger: a nil store is refused before
// anything is read or written, and a nil logger runs to completion with
// the log discarded.
func TestMigrateLocalToGCP_NilStoreAndLogger(t *testing.T) {
	for _, tc := range []struct {
		name    string
		nilSt   bool
		nilLog  bool
		wantErr string
	}{
		{name: "nil store", nilSt: true, wantErr: "secret migration needs a secret store"},
		{name: "nil logger", nilLog: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMigrationFixture(t)
			const plain = "plain-value-nil-guards"
			f.seed(t, "NIL_KEY", plain)
			var st store.SecretStore = f.st
			if tc.nilSt {
				st = nil
			}
			var log io.Writer = &bytes.Buffer{}
			if tc.nilLog {
				log = nil
			}

			report, err := MigrateLocalToGCP(context.Background(), st, f.cipher, f.gcp, false, log)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if f.addCount() != 0 {
					t.Fatal("a refused run wrote to Secret Manager")
				}
				return
			}
			if err != nil || report.Migrated != 1 {
				t.Fatalf("report = %+v, err = %v; want 1 migrated", report, err)
			}
			if got, _ := f.smValue("NIL_KEY"); got != plain {
				t.Error("Secret Manager does not hold the decoded original")
			}
		})
	}
}

// onAddSMClient runs a one-shot hook right after AddSecretVersion succeeds
// for targetPath, placing a deterministic concurrent DB mutation right inside
// the read->verify->switch TOCTOU window.
type onAddSMClient struct {
	*faultSMClient
	targetPath string
	once       sync.Once
	onAdd      func()
}

func (o *onAddSMClient) AddSecretVersion(ctx context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	v, err := o.faultSMClient.AddSecretVersion(ctx, req)
	if err == nil && req.Parent == o.targetPath && o.onAdd != nil {
		o.once.Do(o.onAdd)
	}
	return v, err
}

// onListStore wraps store.Store and runs a one-shot hook right after
// ListSecrets returns, placing a deterministic concurrent DB mutation in the
// list->read window.
type onListStore struct {
	store.Store
	once   sync.Once
	onList func()
}

func (o *onListStore) ListSecrets(ctx context.Context, filter store.SecretFilter) ([]store.Secret, error) {
	rows, err := o.Store.ListSecrets(ctx, filter)
	if err == nil && o.onList != nil {
		o.once.Do(o.onList)
	}
	return rows, err
}

// TestMigrateLocalToGCP_UserSecretClearsLocalPayloadOnSwitch checks that
// migrating a non-internal secret clears its local EncryptedValue in the Hub
// database while setting SecretRef.
func TestMigrateLocalToGCP_UserSecretClearsLocalPayloadOnSwitch(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-user-secret-clear-check"
	raw := f.seed(t, "CLEAR_KEY", plain)

	report, log, err := f.run(t, false)
	if err != nil {
		t.Fatalf("MigrateLocalToGCP: %v", err)
	}
	if report.Migrated != 1 {
		t.Fatalf("Migrated = %d, want 1", report.Migrated)
	}
	row, gErr := f.st.GetSecret(context.Background(), "CLEAR_KEY", store.ScopeUser, migScopeID)
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef == "" {
		t.Fatal("migrated row has no Secret Manager reference")
	}
	if row.EncryptedValue != "" {
		t.Error("migrated user secret kept its local EncryptedValue; want cleared")
	}
	assertNoLeak(t, report, err, log, plain, raw)
}

// TestMigrateLocalToGCP_ConcurrentRotationBetweenReadAndSwitch reproduces a
// concurrent local rotation landing between read and switch (same empty ref,
// bumped version). The migration must count the row as Unverified, keep the
// newer local value, continue migrating other rows, and pick up the newer
// value on a re-run.
func TestMigrateLocalToGCP_ConcurrentRotationBetweenReadAndSwitch(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain, goodPlain = "old-race-secret-val", "new-rotated-secret-val", "good-uncontended-val"
	rawOld := f.seed(t, "RACE_KEY", oldPlain)
	rawGood := f.seed(t, "GOOD_KEY", goodPlain)

	var rawNew string
	var rotateErr error
	hook := &onAddSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("RACE_KEY", store.ScopeUser, migScopeID),
		onAdd: func() {
			if _, _, err := f.local.Set(context.Background(), &SetSecretInput{
				Name: "RACE_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			}); err != nil {
				rotateErr = err
				return
			}
			rawNew, rotateErr = f.st.GetSecretValue(context.Background(), "RACE_KEY", store.ScopeUser, migScopeID)
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("concurrent rotate failed: %v", rotateErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Migrated != 1 || report.Unverified != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 migrated, 1 unverified, 0 failed", report)
	}
	// RACE_KEY must still hold the newer local value, untouched by the stale switch.
	f.assertKeptLocal(t, "RACE_KEY", rawNew, newPlain)
	// GOOD_KEY must still have been migrated normally.
	if got, _ := f.smValue("GOOD_KEY"); got != goodPlain {
		t.Error("GOOD_KEY was not migrated")
	}
	if !strings.Contains(log, "UNVERIFIED  RACE_KEY") {
		t.Error("log does not report RACE_KEY as unverified")
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, goodPlain, rawOld, rawNew, rawGood)

	// Re-run without contention: RACE_KEY is now migrated with its newer value.
	f.gcp = NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	report, log, err = f.run(t, false)
	if err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if report.Migrated != 1 || report.Verified != 1 || report.Unverified != 0 {
		t.Fatalf("re-run report = %+v, want 1 migrated, 1 verified, 0 unverified", report)
	}
	if got, _ := f.smValue("RACE_KEY"); got != newPlain {
		t.Error("re-run did not migrate RACE_KEY with its newer value")
	}
	row, gErr := f.st.GetSecret(context.Background(), "RACE_KEY", store.ScopeUser, migScopeID)
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef == "" || row.EncryptedValue != "" {
		t.Error("migrated user secret must have a ref and empty local payload")
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, goodPlain, rawOld, rawNew, rawGood)
}

// TestMigrateLocalToGCP_ConcurrentRotationInternalSecretKeepsNewerBackup checks
// that a concurrent rotation of a SecretTypeInternal row is preserved on CAS
// miss, and that a subsequent re-run migrates the newer value while keeping
// its local backup ciphertext.
func TestMigrateLocalToGCP_ConcurrentRotationInternalSecretKeepsNewerBackup(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-internal-secret-val", "new-internal-secret-val"
	rawOld := f.seedAs(t, "INT_RACE", oldPlain, store.SecretTypeInternal, store.ScopeHub, "test-hub-id")

	var rawNew string
	var rotateErr error
	hook := &onAddSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("INT_RACE", store.ScopeHub, "test-hub-id"),
		onAdd: func() {
			if _, _, err := f.local.Set(context.Background(), &SetSecretInput{
				Name: "INT_RACE", Value: newPlain, SecretType: store.SecretTypeInternal,
				Scope: store.ScopeHub, ScopeID: "test-hub-id",
			}); err != nil {
				rotateErr = err
				return
			}
			rawNew, rotateErr = f.st.GetSecretValue(context.Background(), "INT_RACE", store.ScopeHub, "test-hub-id")
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("concurrent rotate failed: %v", rotateErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Unverified != 1 || report.Migrated != 0 {
		t.Fatalf("report = %+v, want 1 unverified, 0 migrated", report)
	}
	row, gErr := f.st.GetSecret(context.Background(), "INT_RACE", store.ScopeHub, "test-hub-id")
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef != "" || row.EncryptedValue != rawNew {
		t.Error("concurrently rotated internal secret must keep no ref and its newer local payload")
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, rawNew)

	// Re-run migrates the newer value and preserves the newer local backup.
	f.gcp = NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	report, log, err = f.run(t, false)
	if err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if report.Migrated != 1 {
		t.Fatalf("re-run report = %+v, want 1 migrated", report)
	}
	gotSM, ok := f.smValueFor("INT_RACE", store.ScopeHub, "test-hub-id")
	if !ok || gotSM != newPlain {
		t.Error("Secret Manager does not hold the newer internal secret value")
	}
	row, gErr = f.st.GetSecret(context.Background(), "INT_RACE", store.ScopeHub, "test-hub-id")
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef == "" || row.EncryptedValue != rawNew {
		t.Error("migrated internal secret must gain a ref and keep its newer local backup")
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, rawNew)
}

// TestMigrateLocalToGCP_RepairConcurrentRotationBetweenReadAndSwitch checks
// that the repair path (checkRefRow) uses CAS on version and reference: a
// concurrent rotation that keeps the same SecretRef but bumps Version causes
// the repair switch to miss and be counted as Unverified rather than Repaired.
func TestMigrateLocalToGCP_RepairConcurrentRotationBetweenReadAndSwitch(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-repair-race-val", "new-repair-rotated-val"
	rawOld := f.seedOldRawCopy(t, "REPAIR_RACE", oldPlain)

	beforeRow, err := f.st.GetSecret(context.Background(), "REPAIR_RACE", store.ScopeUser, migScopeID)
	if err != nil {
		t.Fatalf("GetSecret: %v", err)
	}

	var rotateErr error
	var rotatedVersion int
	hook := &onAddSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("REPAIR_RACE", store.ScopeUser, migScopeID),
		onAdd: func() {
			// Concurrent rotation keeps the exact same SecretRef and bumps Version.
			upd := *beforeRow
			if err := f.st.UpdateSecret(context.Background(), &upd); err != nil {
				rotateErr = err
				return
			}
			cur, gErr := f.st.GetSecret(context.Background(), "REPAIR_RACE", store.ScopeUser, migScopeID)
			if gErr != nil {
				rotateErr = gErr
				return
			}
			rotatedVersion = cur.Version
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("concurrent rotate failed: %v", rotateErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Unverified != 1 || report.Repaired != 0 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 unverified, 0 repaired, 0 failed", report)
	}
	afterRow, gErr := f.st.GetSecret(context.Background(), "REPAIR_RACE", store.ScopeUser, migScopeID)
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if afterRow.Version != rotatedVersion {
		t.Errorf("row version = %d, want %d (repair switch must not have applied)", afterRow.Version, rotatedVersion)
	}
	if !strings.Contains(log, "UNVERIFIED  REPAIR_RACE") {
		t.Error("log does not report REPAIR_RACE as unverified")
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld)
}

// TestMigrateLocalToGCP_RepairInternalSecretKeepsLocalBackup verifies that
// repairing a SecretTypeInternal row preserves its local backup ciphertext.
func TestMigrateLocalToGCP_RepairInternalSecretKeepsLocalBackup(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "plain-internal-repair-backup"
	raw := f.seedAs(t, "INT_REPAIR", plain, store.SecretTypeInternal, store.ScopeHub, "test-hub-id")
	if _, _, err := f.gcp.Set(context.Background(), &SetSecretInput{
		Name: "INT_REPAIR", Value: raw, SecretType: store.SecretTypeInternal,
		Scope: store.ScopeHub, ScopeID: "test-hub-id",
	}); err != nil {
		t.Fatalf("old raw copy: %v", err)
	}

	report, log, err := f.run(t, false)
	if err != nil {
		t.Fatalf("MigrateLocalToGCP: %v", err)
	}
	if report.Repaired != 1 {
		t.Fatalf("report = %+v, want 1 repaired", report)
	}
	row, gErr := f.st.GetSecret(context.Background(), "INT_REPAIR", store.ScopeHub, "test-hub-id")
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef == "" || row.EncryptedValue != raw {
		t.Error("repaired internal secret must keep its ref and local backup ciphertext")
	}
	assertNoLeak(t, report, err, log, plain, raw)
}

// TestMigrateLocalToGCP_ConcurrentDeleteAndRecreateWithRefAtSameVersion kills
// a version-only CAS mutant: between read and switch, the row is deleted and
// recreated with a non-empty SecretRef at the SAME Version (1). Because the
// reference changed even though Version is still 1, the CAS must fail.
func TestMigrateLocalToGCP_ConcurrentDeleteAndRecreateWithRefAtSameVersion(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain = "old-aba-ref-secret"
	const otherRef = "gcpsm:projects/test-project/secrets/other-recreated-ref"
	rawOld := f.seed(t, "ABA_REF_KEY", oldPlain)

	var raceErr error
	hook := &onAddSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("ABA_REF_KEY", store.ScopeUser, migScopeID),
		onAdd: func() {
			ctx := context.Background()
			if err := f.st.DeleteSecret(ctx, "ABA_REF_KEY", store.ScopeUser, migScopeID); err != nil {
				raceErr = err
				return
			}
			raceErr = f.st.CreateSecret(ctx, &store.Secret{
				ID:         tid("aba-recreated-row"),
				Key:        "ABA_REF_KEY",
				SecretRef:  otherRef,
				SecretType: store.SecretTypeEnvironment,
				Scope:      store.ScopeUser,
				ScopeID:    migScopeID,
			})
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if raceErr != nil {
		t.Fatalf("race hook failed: %v", raceErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Unverified != 1 || report.Migrated != 0 {
		t.Fatalf("report = %+v, want 1 unverified, 0 migrated", report)
	}
	row, gErr := f.st.GetSecret(context.Background(), "ABA_REF_KEY", store.ScopeUser, migScopeID)
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef != otherRef || row.Version != 1 {
		t.Errorf("recreated row was overwritten: ref=%q version=%d; want ref=%q version=1", row.SecretRef, row.Version, otherRef)
	}
	assertNoLeak(t, report, err, log, oldPlain, rawOld)
}

// TestMigrateLocalToGCP_ConcurrentDeleteBetweenReadAndSwitchDoesNotResurrect
// verifies that deleting a row between read and switch does not cause the
// migration to recreate it via upsert.
func TestMigrateLocalToGCP_ConcurrentDeleteBetweenReadAndSwitchDoesNotResurrect(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "deleted-during-migration-val"
	raw := f.seed(t, "DEL_RACE_KEY", plain)

	var delErr error
	hook := &onAddSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("DEL_RACE_KEY", store.ScopeUser, migScopeID),
		onAdd: func() {
			delErr = f.st.DeleteSecret(context.Background(), "DEL_RACE_KEY", store.ScopeUser, migScopeID)
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if delErr != nil {
		t.Fatalf("delete hook failed: %v", delErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Unverified != 1 || report.Migrated != 0 {
		t.Fatalf("report = %+v, want 1 unverified, 0 migrated", report)
	}
	if _, gErr := f.st.GetSecret(context.Background(), "DEL_RACE_KEY", store.ScopeUser, migScopeID); !errors.Is(gErr, store.ErrNotFound) {
		t.Fatalf("deleted row was resurrected: GetSecret err = %v, want ErrNotFound", gErr)
	}
	assertNoLeak(t, report, err, log, plain, raw)
}

// TestMigrateLocalToGCP_ConcurrentRotationBetweenListAndRead checks that a
// local rotation landing between ListSecrets and acquiring the per-secret lock
// is safely picked up when processMigrationRow re-reads the row inside the
// lock: the newer value (never the stale listed value) is migrated cleanly.
func TestMigrateLocalToGCP_ConcurrentRotationBetweenListAndRead(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-list-race-val", "new-list-race-val"
	rawOld := f.seed(t, "LIST_RACE_KEY", oldPlain)

	var rawNew string
	var rotateErr error
	wrapped := &onListStore{
		Store: f.st,
		onList: func() {
			if _, _, err := f.local.Set(context.Background(), &SetSecretInput{
				Name: "LIST_RACE_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			}); err != nil {
				rotateErr = err
				return
			}
			rawNew, rotateErr = f.st.GetSecretValue(context.Background(), "LIST_RACE_KEY", store.ScopeUser, migScopeID)
		},
	}
	f.st = wrapped
	f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("list-race rotate failed: %v", rotateErr)
	}
	if err != nil {
		t.Fatalf("MigrateLocalToGCP: %v", err)
	}
	if report.Migrated != 1 || report.Unverified != 0 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 migrated, 0 unverified, 0 failed", report)
	}
	if got, ok := f.smValue("LIST_RACE_KEY"); !ok || got != newPlain {
		t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
	}
	row, gErr := f.st.GetSecret(context.Background(), "LIST_RACE_KEY", store.ScopeUser, migScopeID)
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef == "" || row.EncryptedValue != "" {
		t.Fatalf("migrated row = {ref:%q, encLen:%d}, want ref set and local value cleared", row.SecretRef, len(row.EncryptedValue))
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, rawNew)
}

// beforeAddSMClient runs a one-shot hook right BEFORE AddSecretVersion for
// targetPath, placing a deterministic concurrent live GCPBackend.Set or
// GCPBackend.Delete right in the read -> AddSecretVersion window.
type beforeAddSMClient struct {
	*faultSMClient
	targetPath string
	once       sync.Once
	beforeAdd  func()
}

func (b *beforeAddSMClient) AddSecretVersion(ctx context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	if req.Parent == b.targetPath && b.beforeAdd != nil {
		b.once.Do(b.beforeAdd)
	}
	return b.faultSMClient.AddSecretVersion(ctx, req)
}

// beforeGetSMClient runs a one-shot hook right BEFORE GetSecret for
// targetPath (the start of ensureSecretAndAddVersion), placing a deterministic
// concurrent GCPBackend.Delete before container creation and AddSecretVersion.
type beforeGetSMClient struct {
	*faultSMClient
	targetPath string
	once       sync.Once
	beforeGet  func()
}

func (b *beforeGetSMClient) GetSecret(ctx context.Context, req *smpb.GetSecretRequest) (*smpb.Secret, error) {
	if req.Name == b.targetPath && b.beforeGet != nil {
		b.once.Do(b.beforeGet)
	}
	return b.faultSMClient.GetSecret(ctx, req)
}

// beforeCASSwitchStore wraps store.Store and runs a one-shot hook right BEFORE
// UpdateSecretRefAndClearValueIfMatches or UpdateSecretRefIfMatches, placing a
// deterministic concurrent live GCPBackend.Set between read-back verification
// and the DB CAS.
type beforeCASSwitchStore struct {
	store.Store
	once     sync.Once
	beforeOK func()
}

func (b *beforeCASSwitchStore) UpdateSecretRefAndClearValueIfMatches(ctx context.Context, key, scope, scopeID string, expected store.SecretRefCondition, newRef string) (bool, error) {
	if b.beforeOK != nil {
		b.once.Do(b.beforeOK)
	}
	return b.Store.UpdateSecretRefAndClearValueIfMatches(ctx, key, scope, scopeID, expected, newRef)
}

func (b *beforeCASSwitchStore) UpdateSecretRefIfMatches(ctx context.Context, key, scope, scopeID string, expected store.SecretRefCondition, newRef string) (bool, error) {
	if b.beforeOK != nil {
		b.once.Do(b.beforeOK)
	}
	return b.Store.UpdateSecretRefIfMatches(ctx, key, scope, scopeID, expected, newRef)
}

// afterCASSwitchStore wraps store.Store and runs a one-shot hook right AFTER
// UpdateSecretRefAndClearValueIfMatches or UpdateSecretRefIfMatches succeeds,
// placing a deterministic concurrent live GCPBackend.Set right after the CAS.
type afterCASSwitchStore struct {
	store.Store
	once    sync.Once
	afterOK func()
}

func (a *afterCASSwitchStore) UpdateSecretRefAndClearValueIfMatches(ctx context.Context, key, scope, scopeID string, expected store.SecretRefCondition, newRef string) (bool, error) {
	applied, err := a.Store.UpdateSecretRefAndClearValueIfMatches(ctx, key, scope, scopeID, expected, newRef)
	if err == nil && applied && a.afterOK != nil {
		a.once.Do(a.afterOK)
	}
	return applied, err
}

func (a *afterCASSwitchStore) UpdateSecretRefIfMatches(ctx context.Context, key, scope, scopeID string, expected store.SecretRefCondition, newRef string) (bool, error) {
	applied, err := a.Store.UpdateSecretRefIfMatches(ctx, key, scope, scopeID, expected, newRef)
	if err == nil && applied && a.afterOK != nil {
		a.once.Do(a.afterOK)
	}
	return applied, err
}

// errSwitchStore wraps store.Store and returns a synthetic error from both
// conditional ref-switch methods for targetKey.
type errSwitchStore struct {
	store.Store
	targetKey string
	switchErr error
}

func (e *errSwitchStore) UpdateSecretRefAndClearValueIfMatches(ctx context.Context, key, scope, scopeID string, expected store.SecretRefCondition, newRef string) (bool, error) {
	if key == e.targetKey {
		return false, e.switchErr
	}
	return e.Store.UpdateSecretRefAndClearValueIfMatches(ctx, key, scope, scopeID, expected, newRef)
}

func (e *errSwitchStore) UpdateSecretRefIfMatches(ctx context.Context, key, scope, scopeID string, expected store.SecretRefCondition, newRef string) (bool, error) {
	if key == e.targetKey {
		return false, e.switchErr
	}
	return e.Store.UpdateSecretRefIfMatches(ctx, key, scope, scopeID, expected, newRef)
}

// barrierSMClient synchronizes exactly two callers inside AddSecretVersion so
// both read (SecretRef="", Version=1) before either executes the DB CAS.
type barrierSMClient struct {
	*faultSMClient
	targetPath string
	mu         sync.Mutex
	arrived    int
	release    chan struct{}
}

func newBarrierSMClient(base *faultSMClient, targetPath string) *barrierSMClient {
	return &barrierSMClient{
		faultSMClient: base,
		targetPath:    targetPath,
		release:       make(chan struct{}),
	}
}

func (b *barrierSMClient) AddSecretVersion(ctx context.Context, req *smpb.AddSecretVersionRequest) (*smpb.SecretVersion, error) {
	v, err := b.faultSMClient.AddSecretVersion(ctx, req)
	if err == nil && req.Parent == b.targetPath {
		b.mu.Lock()
		b.arrived++
		if b.arrived == 2 {
			close(b.release)
		}
		b.mu.Unlock()
		select {
		case <-b.release:
		case <-time.After(5 * time.Second):
		}
	}
	return v, err
}

const wantCASMissGuidance = "a live rotation between the read and the external write can leave a stale value as the latest Secret Manager version; re-set this secret"

// TestVersionedMockSMClient_LatestIsNewestCreatedRegardlessOfState pins our
// test fake to real GCP Secret Manager v1 semantics: versions/latest resolves
// strictly to the most recently created version regardless of state, returning
// FAILED_PRECONDITION if it is DISABLED (never falling back to an older
// ENABLED version).
func TestVersionedMockSMClient_LatestIsNewestCreatedRegardlessOfState(t *testing.T) {
	ctx := context.Background()
	sm := newVersionedMockSMClient()
	sec, err := sm.CreateSecret(ctx, &smpb.CreateSecretRequest{
		Parent:   "projects/test-project",
		SecretId: "latest-semantics",
		Secret:   &smpb.Secret{},
	})
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	if _, err := sm.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{
		Parent:  sec.Name,
		Payload: &smpb.SecretPayload{Data: []byte("v1-enabled")},
	}); err != nil {
		t.Fatalf("AddSecretVersion v1: %v", err)
	}
	v2, err := sm.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{
		Parent:  sec.Name,
		Payload: &smpb.SecretPayload{Data: []byte("v2-to-disable")},
	})
	if err != nil {
		t.Fatalf("AddSecretVersion v2: %v", err)
	}
	if _, err := sm.DisableSecretVersion(ctx, &smpb.DisableSecretVersionRequest{Name: v2.Name}); err != nil {
		t.Fatalf("DisableSecretVersion v2: %v", err)
	}
	_, err = sm.AccessSecretVersion(ctx, &smpb.AccessSecretVersionRequest{
		Name: sec.Name + "/versions/latest",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("AccessSecretVersion(latest) after disabling v2: err=%v (code=%s), want FailedPrecondition", err, status.Code(err))
	}
}

// TestMigrateLocalToGCP_TwoConcurrentMigrations verifies the defense-in-depth
// 4-field DB CAS when two migrations bypass the shared per-secret lock (e.g.
// two independent GCPBackend instances during a mixed-version rolling upgrade)
// and deterministically race at the CAS on the same row: the winner switches
// the row, the loser counts Unverified with operator guidance, no version is
// disabled, and neither leaks sensitive material.
func TestMigrateLocalToGCP_TwoConcurrentMigrations(t *testing.T) {
	f := newMigrationFixture(t)
	const plain = "concurrent-migrations-val"
	raw := f.seed(t, "CONC_KEY", plain)

	target := f.path("CONC_KEY", store.ScopeUser, migScopeID)
	barrier := newBarrierSMClient(f.sm, target)
	gcps := []*GCPBackend{
		NewGCPBackendWithClient(f.st, barrier, "test-project", "test-hub-id"),
		NewGCPBackendWithClient(f.st, barrier, "test-project", "test-hub-id"),
	}

	var wg sync.WaitGroup
	reports := make([]MigrationReport, 2)
	errs := make([]error, 2)
	logs := make([]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var buf bytes.Buffer
			reports[idx], errs[idx] = MigrateLocalToGCP(context.Background(), f.st, f.cipher, gcps[idx], false, &buf)
			logs[idx] = buf.String()
		}(i)
	}
	wg.Wait()

	if barrier.arrived != 2 {
		t.Fatalf("barrier arrived = %d, want 2 (deterministic CAS race did not happen)", barrier.arrived)
	}

	var winners, losers int
	for i := range 2 {
		if reports[i].Failed != 0 {
			t.Errorf("run %d: Failed = %d, want 0 (report: %+v, err: %v)", i, reports[i].Failed, reports[i], errs[i])
		}
		switch {
		case reports[i].Migrated == 1 && reports[i].Unverified == 0 && errs[i] == nil:
			winners++
		case reports[i].Migrated == 0 && reports[i].Unverified == 1 && errors.Is(errs[i], ErrMigrationIncomplete):
			losers++
			if !strings.Contains(logs[i], wantCASMissGuidance) {
				t.Errorf("loser log missing operator guidance: %s", logs[i])
			}
		default:
			t.Errorf("run %d: unexpected outcome report=%+v err=%v", i, reports[i], errs[i])
		}
		assertNoLeak(t, reports[i], errs[i], logs[i], plain, raw)
	}
	if winners != 1 || losers != 1 {
		t.Fatalf("winners=%d losers=%d, want 1 winner and 1 loser (reports: %+v, %+v)", winners, losers, reports[0], reports[1])
	}
	if f.sm.disableCount() != 0 {
		t.Errorf("DisableSecretVersion called %d time(s), want 0", f.sm.disableCount())
	}
	if got, ok := f.smValue("CONC_KEY"); !ok || got != plain {
		t.Errorf("Secret Manager latest = (%q, %v), want (%q, true)", got, ok, plain)
	}
	row, gErr := f.st.GetSecret(context.Background(), "CONC_KEY", store.ScopeUser, migScopeID)
	if gErr != nil {
		t.Fatalf("GetSecret: %v", gErr)
	}
	if row.SecretRef == "" || row.EncryptedValue != "" {
		t.Error("migrated row must have SecretRef set and EncryptedValue cleared")
	}
}

// TestMigrateLocalToGCP_LiveGCPSetBeforeAddSecretVersion reproduces the live
// GCP-backend rotation race on migrateRow: GCPBackend.Set(V_new) lands between
// GetSecret and AddSecretVersion.
//
// Asserted outcomes:
//   - DB row is NEVER overwritten: it keeps V_new's SecretRef, empty
//     EncryptedValue, and Version 2.
//   - Other rows in the same run still migrate (no abort).
//   - Counters: Unverified == 1, Failed == 0, ErrMigrationIncomplete.
//   - Operator guidance states the exact residual window and re-set action,
//     with zero leaks.
//   - Residual SM outcome (EXPECTED, documented in ptone/scion#11107): because
//     real GCP SM has no conditional add-version and disabling v2 would brick
//     versions/latest with FAILED_PRECONDITION, v2 (V_old) stays ENABLED as
//     versions/latest until the operator re-sets the secret as instructed.
func TestMigrateLocalToGCP_LiveGCPSetBeforeAddSecretVersion(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain, otherPlain = "old-live-gcp-val", "new-live-gcp-rotated-val", "other-row-stays-migrated"
	rawOld := f.seed(t, "LIVE_ROT_KEY", oldPlain)
	rawOther := f.seed(t, "OTHER_OK_KEY", otherPlain)

	directGCP := NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	var rotateErr error
	hook := &beforeAddSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("LIVE_ROT_KEY", store.ScopeUser, migScopeID),
		beforeAdd: func() {
			_, _, rotateErr = directGCP.Set(context.Background(), &SetSecretInput{
				Name: "LIVE_ROT_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			})
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("live GCPBackend.Set failed: %v", rotateErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Migrated != 1 || report.Unverified != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 migrated (OTHER_OK_KEY), 1 unverified (LIVE_ROT_KEY), 0 failed", report)
	}
	if !strings.Contains(log, wantCASMissGuidance) {
		t.Errorf("log missing required operator guidance %q:\n%s", wantCASMissGuidance, log)
	}
	if strings.Contains(log, "stays one version behind") || strings.Contains(log, "was disabled") {
		t.Errorf("log contains stale/false rollback wording:\n%s", log)
	}
	if f.sm.disableCount() != 0 {
		t.Errorf("DisableSecretVersion called %d time(s), want 0 (disabling latest bricks reads)", f.sm.disableCount())
	}
	// DB row must retain the concurrent rotation (not overwritten by migration).
	row, rErr := f.st.GetSecret(context.Background(), "LIVE_ROT_KEY", store.ScopeUser, migScopeID)
	if rErr != nil {
		t.Fatalf("GetSecret: %v", rErr)
	}
	if row.SecretRef == "" || row.EncryptedValue != "" || row.Version != 2 {
		t.Fatalf("DB row = {ref:%q, encLen:%d, ver:%d}, want ref set, enc empty, ver 2", row.SecretRef, len(row.EncryptedValue), row.Version)
	}
	// Expected residual SM state with corrected fake: v1=V_new ENABLED, v2=V_old
	// ENABLED, so versions/latest holds V_old (stale, NOT bricked with
	// FailedPrecondition).
	states := f.sm.versionStates(f.path("LIVE_ROT_KEY", store.ScopeUser, migScopeID))
	if len(states) != 2 || states[0] != smpb.SecretVersion_ENABLED || states[1] != smpb.SecretVersion_ENABLED {
		t.Fatalf("SM version states = %v, want [ENABLED, ENABLED]", states)
	}
	if got, ok := f.smValue("LIVE_ROT_KEY"); !ok || got != oldPlain {
		t.Fatalf("residual SM /versions/latest = (%q, %v), want (%q, true)", got, ok, oldPlain)
	}
	// Remaining row in the same run must still migrate.
	if got, ok := f.smValue("OTHER_OK_KEY"); !ok || got != otherPlain {
		t.Fatalf("OTHER_OK_KEY SM latest = (%q, %v), want (%q, true)", got, ok, otherPlain)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, otherPlain, rawOld, rawOther, row.SecretRef)

	// Operator follows the guidance and re-sets the secret; re-run then verifies
	// V_new and completes cleanly.
	if _, _, err := directGCP.Set(context.Background(), &SetSecretInput{
		Name: "LIVE_ROT_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
		Scope: store.ScopeUser, ScopeID: migScopeID,
	}); err != nil {
		t.Fatalf("operator re-set: %v", err)
	}
	f.gcp = directGCP
	report, log, err = f.run(t, false)
	if err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if report.Verified != 2 || report.Migrated != 0 || report.Unverified != 0 || report.Failed != 0 {
		t.Fatalf("re-run report = %+v, want 2 verified", report)
	}
	if got, ok := f.smValue("LIVE_ROT_KEY"); !ok || got != newPlain {
		t.Fatalf("after operator re-set SM /versions/latest = (%q, %v), want V_new", got, ok)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, otherPlain, rawOld, rawOther, row.SecretRef)
}

// TestMigrateLocalToGCP_LiveGCPSetBetweenAddAndCAS tests a live GCPBackend.Set
// landing between AddSecretVersion and read-back verification on migrateRow.
// Read-back sees V_new != V_old -> ErrSecretVerify -> Unverified, DB row keeps
// V_new, SM /versions/latest holds V_new (v2 ENABLED), and re-run verifies.
func TestMigrateLocalToGCP_LiveGCPSetBetweenAddAndCAS(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-between-add-cas-val", "new-between-add-cas-val"
	rawOld := f.seed(t, "BETWEEN_KEY", oldPlain)

	directGCP := NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	var rotateErr error
	hook := &onAddSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("BETWEEN_KEY", store.ScopeUser, migScopeID),
		onAdd: func() {
			_, _, rotateErr = directGCP.Set(context.Background(), &SetSecretInput{
				Name: "BETWEEN_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			})
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("live GCPBackend.Set failed: %v", rotateErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Migrated != 0 || report.Unverified != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 0 migrated, 1 unverified, 0 failed", report)
	}
	if f.sm.disableCount() != 0 {
		t.Errorf("DisableSecretVersion called %d time(s), want 0", f.sm.disableCount())
	}
	if got, ok := f.smValue("BETWEEN_KEY"); !ok || got != newPlain {
		t.Fatalf("SM /versions/latest = (%q, %v), want V_new", got, ok)
	}
	row, rErr := f.st.GetSecret(context.Background(), "BETWEEN_KEY", store.ScopeUser, migScopeID)
	if rErr != nil {
		t.Fatalf("GetSecret: %v", rErr)
	}
	if row.SecretRef == "" || row.EncryptedValue != "" || row.Version != 2 {
		t.Fatalf("DB row = {ref:%q, encLen:%d, ver:%d}, want ref set, enc empty, ver 2", row.SecretRef, len(row.EncryptedValue), row.Version)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, row.SecretRef)

	// Re-run verifies V_new and completes.
	f.gcp = directGCP
	report, log, err = f.run(t, false)
	if err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if report.Verified != 1 || report.Unverified != 0 {
		t.Fatalf("re-run report = %+v, want 1 verified", report)
	}
	if got, ok := f.smValue("BETWEEN_KEY"); !ok || got != newPlain {
		t.Fatalf("after re-run SM /versions/latest = (%q, %v), want V_new", got, ok)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, row.SecretRef)
}

// TestMigrateLocalToGCP_LiveGCPSetAfterCAS verifies that a live GCPBackend.Set
// landing after the migration's DB CAS succeeds cleanly wins /versions/latest
// and the DB row, and a re-run verifies V_new.
func TestMigrateLocalToGCP_LiveGCPSetAfterCAS(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-after-cas-val", "new-after-cas-val"
	rawOld := f.seed(t, "AFTER_CAS_KEY", oldPlain)

	directGCP := NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	var rotateErr error
	wrapped := &afterCASSwitchStore{
		Store: f.st,
		afterOK: func() {
			_, _, rotateErr = directGCP.Set(context.Background(), &SetSecretInput{
				Name: "AFTER_CAS_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			})
		},
	}
	f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("live GCPBackend.Set failed: %v", rotateErr)
	}
	if err != nil {
		t.Fatalf("MigrateLocalToGCP: %v", err)
	}
	if report.Migrated != 1 || report.Unverified != 0 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 migrated", report)
	}
	if f.sm.disableCount() != 0 {
		t.Errorf("DisableSecretVersion called %d time(s), want 0", f.sm.disableCount())
	}
	if got, ok := f.smValue("AFTER_CAS_KEY"); !ok || got != newPlain {
		t.Fatalf("SM /versions/latest = (%q, %v), want V_new", got, ok)
	}
	row, rErr := f.st.GetSecret(context.Background(), "AFTER_CAS_KEY", store.ScopeUser, migScopeID)
	if rErr != nil {
		t.Fatalf("GetSecret: %v", rErr)
	}
	if row.SecretRef == "" || row.EncryptedValue != "" || row.Version != 3 {
		t.Fatalf("DB row = {ref:%q, encLen:%d, ver:%d}, want ref set, enc empty, ver 3", row.SecretRef, len(row.EncryptedValue), row.Version)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, row.SecretRef)

	// Re-run verifies V_new.
	f.gcp = directGCP
	report, log, err = f.run(t, false)
	if err != nil || report.Verified != 1 {
		t.Fatalf("re-run: report=%+v err=%v, want 1 verified", report, err)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, row.SecretRef)
}

// TestMigrateLocalToGCP_RepairLiveGCPSetBeforeAddSecretVersion reproduces the
// live GCP-backend rotation race on checkRefRow (repair path): GCPBackend.Set
// rotates an envelope-in-SM secret to plaintext V_new right before
// AddSecretVersion. The repair DB CAS misses (leaving DB at rotatedVer), counts
// Unverified with operator guidance, does not disable v3, and documents the
// expected residual SM state (v3=V_old ENABLED as latest until operator re-set).
func TestMigrateLocalToGCP_RepairLiveGCPSetBeforeAddSecretVersion(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-repair-live-val", "new-repair-live-rotated-val"
	rawOld := f.seedOldRawCopy(t, "REPAIR_LIVE_KEY", oldPlain)

	directGCP := NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	var rotateErr error
	var rotatedVer int
	hook := &beforeAddSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("REPAIR_LIVE_KEY", store.ScopeUser, migScopeID),
		beforeAdd: func() {
			_, meta, err := directGCP.Set(context.Background(), &SetSecretInput{
				Name: "REPAIR_LIVE_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			})
			rotateErr = err
			if meta != nil {
				rotatedVer = meta.Version
			}
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("live GCPBackend.Set failed: %v", rotateErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Repaired != 0 || report.Unverified != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 0 repaired, 1 unverified, 0 failed", report)
	}
	if !strings.Contains(log, wantCASMissGuidance) {
		t.Errorf("log missing required operator guidance %q:\n%s", wantCASMissGuidance, log)
	}
	if f.sm.disableCount() != 0 {
		t.Errorf("DisableSecretVersion called %d time(s), want 0", f.sm.disableCount())
	}
	// Expected residual SM state: v1 (envelope), v2 (V_new), v3 (V_old) all
	// ENABLED; versions/latest holds V_old until operator re-sets.
	states := f.sm.versionStates(f.path("REPAIR_LIVE_KEY", store.ScopeUser, migScopeID))
	if len(states) != 3 || states[0] != smpb.SecretVersion_ENABLED || states[1] != smpb.SecretVersion_ENABLED || states[2] != smpb.SecretVersion_ENABLED {
		t.Fatalf("SM version states = %v, want [ENABLED, ENABLED, ENABLED]", states)
	}
	if got, ok := f.smValue("REPAIR_LIVE_KEY"); !ok || got != oldPlain {
		t.Fatalf("residual SM /versions/latest = (%q, %v), want (%q, true)", got, ok, oldPlain)
	}
	row, rErr := f.st.GetSecret(context.Background(), "REPAIR_LIVE_KEY", store.ScopeUser, migScopeID)
	if rErr != nil {
		t.Fatalf("GetSecret: %v", rErr)
	}
	if row.Version != rotatedVer {
		t.Fatalf("DB row version = %d, want %d", row.Version, rotatedVer)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, row.SecretRef)

	// Operator re-sets the secret per guidance; re-run verifies V_new and completes.
	if _, _, err := directGCP.Set(context.Background(), &SetSecretInput{
		Name: "REPAIR_LIVE_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
		Scope: store.ScopeUser, ScopeID: migScopeID,
	}); err != nil {
		t.Fatalf("operator re-set: %v", err)
	}
	f.gcp = directGCP
	report, log, err = f.run(t, false)
	if err != nil {
		t.Fatalf("re-run: %v", err)
	}
	if report.Verified != 1 || report.Repaired != 0 || report.Unverified != 0 {
		t.Fatalf("re-run report = %+v, want 1 verified", report)
	}
	if got, ok := f.smValue("REPAIR_LIVE_KEY"); !ok || got != newPlain {
		t.Fatalf("after operator re-set SM /versions/latest = (%q, %v), want V_new", got, ok)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, row.SecretRef)
}

// TestMigrateLocalToGCP_RepairLiveGCPSetBetweenAddAndCAS tests a live
// GCPBackend.Set landing between AddSecretVersion and read-back verification on
// checkRefRow.
func TestMigrateLocalToGCP_RepairLiveGCPSetBetweenAddAndCAS(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-repair-between-val", "new-repair-between-val"
	rawOld := f.seedOldRawCopy(t, "REPAIR_BETWEEN_KEY", oldPlain)

	directGCP := NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	var rotateErr error
	hook := &onAddSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("REPAIR_BETWEEN_KEY", store.ScopeUser, migScopeID),
		onAdd: func() {
			_, _, rotateErr = directGCP.Set(context.Background(), &SetSecretInput{
				Name: "REPAIR_BETWEEN_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			})
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("live GCPBackend.Set failed: %v", rotateErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Repaired != 0 || report.Unverified != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 0 repaired, 1 unverified, 0 failed", report)
	}
	if f.sm.disableCount() != 0 {
		t.Errorf("DisableSecretVersion called %d time(s), want 0", f.sm.disableCount())
	}
	if got, ok := f.smValue("REPAIR_BETWEEN_KEY"); !ok || got != newPlain {
		t.Fatalf("SM /versions/latest = (%q, %v), want V_new", got, ok)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld)

	// Re-run verifies V_new and completes.
	f.gcp = directGCP
	report, log, err = f.run(t, false)
	if err != nil || report.Verified != 1 {
		t.Fatalf("re-run: report=%+v err=%v, want 1 verified", report, err)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld)
}

// TestMigrateLocalToGCP_LiveGCPSetBetweenVerifyAndCAS tests a live
// GCPBackend.Set landing after writeAndVerifySM's read-back succeeds and right
// before the DB CAS executes. The DB CAS misses, leaves DB at V_new, leaves
// V_new as /versions/latest (v2 ENABLED), logs operator guidance, and re-run
// verifies V_new.
func TestMigrateLocalToGCP_LiveGCPSetBetweenVerifyAndCAS(t *testing.T) {
	f := newMigrationFixture(t)
	const oldPlain, newPlain = "old-between-verify-cas-val", "new-between-verify-cas-val"
	rawOld := f.seed(t, "BETWEEN_VC_KEY", oldPlain)

	directGCP := NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	var rotateErr error
	wrapped := &beforeCASSwitchStore{
		Store: f.st,
		beforeOK: func() {
			_, _, rotateErr = directGCP.Set(context.Background(), &SetSecretInput{
				Name: "BETWEEN_VC_KEY", Value: newPlain, SecretType: store.SecretTypeEnvironment,
				Scope: store.ScopeUser, ScopeID: migScopeID,
			})
		},
	}
	f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if rotateErr != nil {
		t.Fatalf("live GCPBackend.Set failed: %v", rotateErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Migrated != 0 || report.Unverified != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 0 migrated, 1 unverified, 0 failed", report)
	}
	if !strings.Contains(log, wantCASMissGuidance) {
		t.Errorf("log missing required operator guidance %q:\n%s", wantCASMissGuidance, log)
	}
	if f.sm.disableCount() != 0 {
		t.Errorf("DisableSecretVersion called %d time(s), want 0", f.sm.disableCount())
	}
	if got, ok := f.smValue("BETWEEN_VC_KEY"); !ok || got != newPlain {
		t.Fatalf("SM /versions/latest = (%q, %v), want V_new", got, ok)
	}
	// Version 1 (V_old, ENABLED), version 2 (V_new, ENABLED); latest is v2 (V_new).
	states := f.sm.versionStates(f.path("BETWEEN_VC_KEY", store.ScopeUser, migScopeID))
	if len(states) != 2 || states[0] != smpb.SecretVersion_ENABLED || states[1] != smpb.SecretVersion_ENABLED {
		t.Fatalf("SM version states = %v, want [ENABLED, ENABLED]", states)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld)

	// Re-run verifies V_new and completes.
	f.gcp = directGCP
	report, log, err = f.run(t, false)
	if err != nil || report.Verified != 1 {
		t.Fatalf("re-run: report=%+v err=%v, want 1 verified", report, err)
	}
	assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld)
}

// TestMigrateLocalToGCP_LiveGCPDeleteBeforeAddSecretVersion verifies that a
// live GCPBackend.Delete landing before ensureSecretAndAddVersion:
//   - Never resurrects the deleted DB row (DB CAS detects row-gone and returns
//     applied=false).
//   - Counts Unverified with ErrMigrationIncomplete and operator guidance,
//     without aborting remaining rows.
//   - Never disables the added SM version (no disabled orphan / no
//     FailedPrecondition outage) and never blindly calls DeleteSecret (which
//     could race with a concurrent recreate).
func TestMigrateLocalToGCP_LiveGCPDeleteBeforeAddSecretVersion(t *testing.T) {
	f := newMigrationFixture(t)
	const plain, otherPlain = "deleted-live-gcp-val", "other-after-delete-val"
	raw := f.seed(t, "LIVE_DEL_KEY", plain)
	rawOther := f.seed(t, "OTHER_AFTER_DEL", otherPlain)

	directGCP := NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
	var delErr error
	hook := &beforeGetSMClient{
		faultSMClient: f.sm,
		targetPath:    f.path("LIVE_DEL_KEY", store.ScopeUser, migScopeID),
		beforeGet: func() {
			delErr = directGCP.Delete(context.Background(), "LIVE_DEL_KEY", store.ScopeUser, migScopeID)
		},
	}
	f.gcp = NewGCPBackendWithClient(f.st, hook, "test-project", "test-hub-id")

	report, log, err := f.run(t, false)
	if delErr != nil {
		t.Fatalf("live GCPBackend.Delete failed: %v", delErr)
	}
	if !errors.Is(err, ErrMigrationIncomplete) {
		t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
	}
	if report.Migrated != 1 || report.Unverified != 1 || report.Failed != 0 {
		t.Fatalf("report = %+v, want 1 migrated, 1 unverified, 0 failed", report)
	}
	if !strings.Contains(log, wantCASMissGuidance) {
		t.Errorf("log missing required operator guidance %q:\n%s", wantCASMissGuidance, log)
	}
	if _, gErr := f.st.GetSecret(context.Background(), "LIVE_DEL_KEY", store.ScopeUser, migScopeID); !errors.Is(gErr, store.ErrNotFound) {
		t.Fatalf("DB row resurrected: err = %v, want ErrNotFound", gErr)
	}
	if f.sm.disableCount() != 0 {
		t.Errorf("DisableSecretVersion called %d time(s), want 0 (must not leave a disabled orphan)", f.sm.disableCount())
	}
	// No disabled version in SM (so reads never hit FailedPrecondition).
	states := f.sm.versionStates(f.path("LIVE_DEL_KEY", store.ScopeUser, migScopeID))
	for i, st := range states {
		if st == smpb.SecretVersion_DISABLED {
			t.Fatalf("SM version %d is DISABLED; must not leave disabled orphan", i+1)
		}
	}
	// Remaining row migrated cleanly.
	if got, ok := f.smValue("OTHER_AFTER_DEL"); !ok || got != otherPlain {
		t.Fatalf("OTHER_AFTER_DEL SM latest = (%q, %v), want (%q, true)", got, ok, otherPlain)
	}
	assertNoLeak(t, report, err, log, plain, otherPlain, raw, rawOther)
}

// TestMigrateLocalToGCP_StoreErrorOnCASSwitchReportsFailed kills the
// m6_swallow_err mutant for both UpdateSecretRefAndClearValueIfMatches (user
// secret) and UpdateSecretRefIfMatches (internal secret): an error returned by
// the store during the CAS switch must count as Failed, return
// ErrMigrationIncomplete, leave the row untouched, continue migrating other
// rows, and leak neither the secret nor the raw store error text.
func TestMigrateLocalToGCP_StoreErrorOnCASSwitchReportsFailed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		secretType string
		scope      string
		scopeID    string
	}{
		{name: "user-secret", secretType: store.SecretTypeEnvironment, scope: store.ScopeUser, scopeID: migScopeID},
		{name: "internal-secret", secretType: store.SecretTypeInternal, scope: store.ScopeHub, scopeID: "test-hub-id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMigrationFixture(t)
			const plain, goodPlain = "store-err-secret-val", "store-err-good-val"
			const errCanary = "synthetic-db-switch-canary-error"
			raw := f.seedAs(t, "ERR_SWITCH_KEY", plain, tc.secretType, tc.scope, tc.scopeID)
			rawGood := f.seed(t, "GOOD_AFTER_ERR", goodPlain)

			wrapped := &errSwitchStore{
				Store:     f.st,
				targetKey: "ERR_SWITCH_KEY",
				switchErr: errors.New(errCanary),
			}
			f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")

			report, log, err := f.run(t, false)
			if !errors.Is(err, ErrMigrationIncomplete) {
				t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
			}
			if report.Failed != 1 || report.Migrated != 1 || report.Unverified != 0 {
				t.Fatalf("report = %+v, want 1 failed, 1 migrated, 0 unverified", report)
			}
			if f.sm.disableCount() != 0 {
				t.Errorf("DisableSecretVersion called %d time(s), want 0", f.sm.disableCount())
			}
			// Row must remain unswitched in the DB.
			row, gErr := f.st.GetSecret(context.Background(), "ERR_SWITCH_KEY", tc.scope, tc.scopeID)
			if gErr != nil {
				t.Fatalf("GetSecret: %v", gErr)
			}
			if row.SecretRef != "" || row.EncryptedValue != raw {
				t.Fatalf("row changed on store switch error: ref=%q encMatches=%v", row.SecretRef, row.EncryptedValue == raw)
			}
			// Other rows in the same run must still migrate.
			if got, ok := f.smValue("GOOD_AFTER_ERR"); !ok || got != goodPlain {
				t.Error("GOOD_AFTER_ERR did not migrate after another row's store error")
			}
			// Log must accurately report metadata update failure, not SM write failure.
			if strings.Contains(log, "writing to Secret Manager failed") {
				t.Errorf("log misattributed DB switch error to Secret Manager write: %s", log)
			}
			if !strings.Contains(log, "ERROR  ERR_SWITCH_KEY") {
				t.Errorf("log does not report ERR_SWITCH_KEY as ERROR: %s", log)
			}
			assertNoLeak(t, report, err, log, plain, goodPlain, raw, rawGood, errCanary)
		})
	}
}

// TestMigrateLocalToGCP_DeleteAndRecreateABABetweenReadAndCAS kills a mutant
// that omits row ID from the DB CAS predicate: between GetSecret and the DB
// CAS, the row is deleted and recreated with a NEW row ID at the exact SAME
// (SecretRef, Version=1, SecretType) on both migrateRow and checkRefRow. The
// DB CAS must reject the stale row ID and count Unverified without overwriting
// the recreated row.
func TestMigrateLocalToGCP_DeleteAndRecreateABABetweenReadAndCAS(t *testing.T) {
	t.Run("migrateRow_same_empty_ref_version1_new_id", func(t *testing.T) {
		f := newMigrationFixture(t)
		const oldPlain, newPlain = "old-cas-aba-mig-val", "new-cas-aba-mig-val"
		rawOld := f.seed(t, "CAS_ABA_MIG", oldPlain)

		var newID, rawNew string
		var raceErr error
		wrapped := &beforeCASSwitchStore{
			Store: f.st,
			beforeOK: func() {
				ctx := context.Background()
				if err := f.st.DeleteSecret(ctx, "CAS_ABA_MIG", store.ScopeUser, migScopeID); err != nil {
					raceErr = err
					return
				}
				if _, _, err := f.local.Set(ctx, &SetSecretInput{
					Name: "CAS_ABA_MIG", Value: newPlain, SecretType: store.SecretTypeEnvironment,
					Scope: store.ScopeUser, ScopeID: migScopeID,
				}); err != nil {
					raceErr = err
					return
				}
				cur, err := f.st.GetSecret(ctx, "CAS_ABA_MIG", store.ScopeUser, migScopeID)
				if err != nil {
					raceErr = err
					return
				}
				newID = cur.ID
				rawNew = cur.EncryptedValue
			},
		}
		f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")

		report, log, err := f.run(t, false)
		if raceErr != nil {
			t.Fatalf("race hook failed: %v", raceErr)
		}
		if !errors.Is(err, ErrMigrationIncomplete) {
			t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
		}
		if report.Unverified != 1 || report.Migrated != 0 || report.Failed != 0 {
			t.Fatalf("report = %+v, want 1 unverified, 0 migrated, 0 failed", report)
		}
		if !strings.Contains(log, wantCASMissGuidance) {
			t.Errorf("log missing operator guidance:\n%s", log)
		}
		row, gErr := f.st.GetSecret(context.Background(), "CAS_ABA_MIG", store.ScopeUser, migScopeID)
		if gErr != nil {
			t.Fatalf("GetSecret: %v", gErr)
		}
		if row.ID != newID || row.SecretRef != "" || row.EncryptedValue != rawNew || row.Version != 1 {
			t.Fatalf("recreated row overwritten by stale CAS: id=%q (want %q) ref=%q ver=%d encMatches=%v",
				row.ID, newID, row.SecretRef, row.Version, row.EncryptedValue == rawNew)
		}
		assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, rawNew)
	})

	t.Run("checkRefRow_same_ref_version1_new_id", func(t *testing.T) {
		f := newMigrationFixture(t)
		const oldPlain, newPlain = "old-cas-aba-rep-val", "new-cas-aba-rep-val"
		rawOld := f.seedOldRawCopy(t, "CAS_ABA_REP", oldPlain)

		origRow, err := f.st.GetSecret(context.Background(), "CAS_ABA_REP", store.ScopeUser, migScopeID)
		if err != nil {
			t.Fatalf("GetSecret: %v", err)
		}
		// Seed a Version=1 ref row so delete+GCPBackend.Set reproduces exact
		// (SecretRef, Version=1) with a new row ID.
		if err := f.st.DeleteSecret(context.Background(), "CAS_ABA_REP", store.ScopeUser, migScopeID); err != nil {
			t.Fatalf("DeleteSecret: %v", err)
		}
		if err := f.st.CreateSecret(context.Background(), &store.Secret{
			ID:         tid("cas-aba-rep-v1-a"),
			Key:        "CAS_ABA_REP",
			SecretRef:  origRow.SecretRef,
			SecretType: store.SecretTypeEnvironment,
			Scope:      store.ScopeUser,
			ScopeID:    migScopeID,
		}); err != nil {
			t.Fatalf("CreateSecret: %v", err)
		}

		directGCP := NewGCPBackendWithClient(f.st, f.sm, "test-project", "test-hub-id")
		var newID string
		var raceErr error
		wrapped := &beforeCASSwitchStore{
			Store: f.st,
			beforeOK: func() {
				ctx := context.Background()
				if err := directGCP.Delete(ctx, "CAS_ABA_REP", store.ScopeUser, migScopeID); err != nil {
					raceErr = err
					return
				}
				if _, _, err := directGCP.Set(ctx, &SetSecretInput{
					Name: "CAS_ABA_REP", Value: newPlain, SecretType: store.SecretTypeEnvironment,
					Scope: store.ScopeUser, ScopeID: migScopeID,
				}); err != nil {
					raceErr = err
					return
				}
				cur, err := f.st.GetSecret(ctx, "CAS_ABA_REP", store.ScopeUser, migScopeID)
				if err != nil {
					raceErr = err
					return
				}
				newID = cur.ID
			},
		}
		f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")

		report, log, err := f.run(t, false)
		if raceErr != nil {
			t.Fatalf("race hook failed: %v", raceErr)
		}
		if !errors.Is(err, ErrMigrationIncomplete) {
			t.Fatalf("err = %v, want ErrMigrationIncomplete", err)
		}
		if report.Unverified != 1 || report.Repaired != 0 || report.Failed != 0 {
			t.Fatalf("report = %+v, want 1 unverified, 0 repaired, 0 failed", report)
		}
		if !strings.Contains(log, wantCASMissGuidance) {
			t.Errorf("log missing operator guidance:\n%s", log)
		}
		row, gErr := f.st.GetSecret(context.Background(), "CAS_ABA_REP", store.ScopeUser, migScopeID)
		if gErr != nil {
			t.Fatalf("GetSecret: %v", gErr)
		}
		// Recreated row must still be at Version 1 (CAS did not bump it to 2).
		if row.ID != newID || row.Version != 1 || row.SecretRef != origRow.SecretRef {
			t.Fatalf("recreated checkRefRow overwritten by stale CAS: id=%q (want %q) ver=%d (want 1) ref=%q",
				row.ID, newID, row.Version, row.SecretRef)
		}
		if got, ok := f.smValue("CAS_ABA_REP"); !ok || got != newPlain {
			t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
		}
		assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, origRow.SecretRef)
	})
}

// TestMigrateLocalToGCP_DeleteAndRecreateABABetweenListAndRead checks that a
// delete-and-recreate between ListSecrets and acquiring the per-secret lock is
// handled using the freshly re-read row inside the lock:
//   - migrateRow: a row recreated as SecretTypeInternal migrates its new value
//     and preserves SecretTypeInternal and its local backup ciphertext.
//   - checkRefRow: a row recreated with a new row ID and the same SecretRef
//     repairs the envelope using the new row ID in its DB CAS.
func TestMigrateLocalToGCP_DeleteAndRecreateABABetweenListAndRead(t *testing.T) {
	t.Run("migrateRow_same_empty_ref_version1_new_id_and_type", func(t *testing.T) {
		f := newMigrationFixture(t)
		const oldPlain, newPlain = "old-aba-id-val", "new-aba-id-internal-val"
		rawOld := f.seed(t, "ABA_ID_KEY", oldPlain)

		var rawNew string
		var raceErr error
		wrapped := &onListStore{
			Store: f.st,
			onList: func() {
				ctx := context.Background()
				if err := f.st.DeleteSecret(ctx, "ABA_ID_KEY", store.ScopeUser, migScopeID); err != nil {
					raceErr = err
					return
				}
				if _, _, err := f.local.Set(ctx, &SetSecretInput{
					Name: "ABA_ID_KEY", Value: newPlain, SecretType: store.SecretTypeInternal,
					Scope: store.ScopeUser, ScopeID: migScopeID,
				}); err != nil {
					raceErr = err
					return
				}
				rawNew, raceErr = f.st.GetSecretValue(ctx, "ABA_ID_KEY", store.ScopeUser, migScopeID)
			},
		}
		f.st = wrapped
		f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")

		report, log, err := f.run(t, false)
		if raceErr != nil {
			t.Fatalf("race hook failed: %v", raceErr)
		}
		if err != nil {
			t.Fatalf("MigrateLocalToGCP: %v", err)
		}
		if report.Migrated != 1 || report.Unverified != 0 || report.Failed != 0 {
			t.Fatalf("report = %+v, want 1 migrated, 0 unverified, 0 failed", report)
		}
		if got, ok := f.smValue("ABA_ID_KEY"); !ok || got != newPlain {
			t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, newPlain)
		}
		// The recreated internal secret must gain a SecretRef AND keep its local backup.
		row, gErr := f.st.GetSecret(context.Background(), "ABA_ID_KEY", store.ScopeUser, migScopeID)
		if gErr != nil {
			t.Fatalf("GetSecret: %v", gErr)
		}
		if row.SecretRef == "" || row.EncryptedValue != rawNew || row.SecretType != store.SecretTypeInternal {
			t.Fatalf("recreated internal row was clobbered: type=%q ref=%q encMatches=%v", row.SecretType, row.SecretRef, row.EncryptedValue == rawNew)
		}
		assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, rawNew)
	})

	t.Run("checkRefRow_same_ref_version1_new_id", func(t *testing.T) {
		f := newMigrationFixture(t)
		const oldPlain, newPlain = "old-repair-aba-id-val", "new-repair-aba-id-val"
		rawOld := f.seedOldRawCopy(t, "REPAIR_ABA_ID", oldPlain)

		origRow, err := f.st.GetSecret(context.Background(), "REPAIR_ABA_ID", store.ScopeUser, migScopeID)
		if err != nil {
			t.Fatalf("GetSecret: %v", err)
		}
		// Reset version to 1 via delete+create so we can reproduce Version=1 -> Version=1 ABA.
		if err := f.st.DeleteSecret(context.Background(), "REPAIR_ABA_ID", store.ScopeUser, migScopeID); err != nil {
			t.Fatalf("DeleteSecret: %v", err)
		}
		if err := f.st.CreateSecret(context.Background(), &store.Secret{
			ID:         tid("repair-aba-v1-a"),
			Key:        "REPAIR_ABA_ID",
			SecretRef:  origRow.SecretRef,
			SecretType: store.SecretTypeEnvironment,
			Scope:      store.ScopeUser,
			ScopeID:    migScopeID,
		}); err != nil {
			t.Fatalf("CreateSecret: %v", err)
		}

		var raceErr error
		wrapped := &onListStore{
			Store: f.st,
			onList: func() {
				ctx := context.Background()
				if err := f.st.DeleteSecret(ctx, "REPAIR_ABA_ID", store.ScopeUser, migScopeID); err != nil {
					raceErr = err
					return
				}
				raceErr = f.st.CreateSecret(ctx, &store.Secret{
					ID:         tid("repair-aba-v1-b"),
					Key:        "REPAIR_ABA_ID",
					SecretRef:  origRow.SecretRef,
					SecretType: store.SecretTypeEnvironment,
					Scope:      store.ScopeUser,
					ScopeID:    migScopeID,
				})
			},
		}
		f.st = wrapped
		f.gcp = NewGCPBackendWithClient(wrapped, f.sm, "test-project", "test-hub-id")

		report, log, err := f.run(t, false)
		if raceErr != nil {
			t.Fatalf("race hook failed: %v", raceErr)
		}
		if err != nil {
			t.Fatalf("MigrateLocalToGCP: %v", err)
		}
		if report.Repaired != 1 || report.Unverified != 0 || report.Verified != 0 {
			t.Fatalf("report = %+v, want 1 repaired, 0 unverified, 0 verified", report)
		}
		if got, ok := f.smValue("REPAIR_ABA_ID"); !ok || got != oldPlain {
			t.Fatalf("SM /versions/latest = (%q, %v), want (%q, true)", got, ok, oldPlain)
		}
		row, gErr := f.st.GetSecret(context.Background(), "REPAIR_ABA_ID", store.ScopeUser, migScopeID)
		if gErr != nil {
			t.Fatalf("GetSecret: %v", gErr)
		}
		if row.ID != tid("repair-aba-v1-b") || row.Version != 2 {
			t.Fatalf("repaired row = {id:%q, ver:%d}, want {id:%q, ver:2}", row.ID, row.Version, tid("repair-aba-v1-b"))
		}
		assertNoLeak(t, report, err, log, oldPlain, newPlain, rawOld, origRow.SecretRef)
	})
}
