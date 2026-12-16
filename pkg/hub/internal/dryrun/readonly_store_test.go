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

package dryrun

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// loadAllowedReadMethods loads the single-source-of-truth read allow-list from
// readonly_reads.txt (shared with hack/genreadonlystore). Every store.Store
// method NOT in this set (other than structural no-op Close) MUST fail closed
// with ErrReadOnly without touching the underlying store.
func loadAllowedReadMethods(t *testing.T) map[string]bool {
	t.Helper()
	data, err := os.ReadFile("readonly_reads.txt")
	if err != nil {
		t.Fatalf("read readonly_reads.txt: %v", err)
	}
	reads := make(map[string]bool)
	scanner := bufio.NewScanner(bytes.NewReader(data))
	lineNum := 0
	var prev string
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == "Close" || line == "WithTx" {
			t.Fatalf("readonly_reads.txt:%d: structural method %q must not be listed", lineNum, line)
		}
		if reads[line] {
			t.Fatalf("readonly_reads.txt:%d: duplicate entry %q", lineNum, line)
		}
		if prev != "" && line < prev {
			t.Fatalf("readonly_reads.txt:%d: %q is out of sorted order (after %q)", lineNum, line, prev)
		}
		prev = line
		reads[line] = true
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan readonly_reads.txt: %v", err)
	}
	if len(reads) == 0 {
		t.Fatal("readonly_reads.txt contains no read methods")
	}
	return reads
}

func TestReadOnlyStore_DoesNotEmbedStore(t *testing.T) {
	rt := reflect.TypeOf(ReadOnlyStore{})
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if f.Anonymous {
			t.Fatalf("ReadOnlyStore must not embed %s (field %s)", f.Type, f.Name)
		}
	}
}

func TestReadOnlyStore_MethodCountMatchesInterface(t *testing.T) {
	storeIface := reflect.TypeOf((*store.Store)(nil)).Elem()
	roType := reflect.TypeOf((*ReadOnlyStore)(nil))

	matched := 0
	for i := 0; i < roType.NumMethod(); i++ {
		m := roType.Method(i)
		if _, ok := storeIface.MethodByName(m.Name); ok {
			matched++
		}
	}
	if storeIface.NumMethod() == 0 {
		t.Fatal("store.Store has 0 methods")
	}
	if matched != storeIface.NumMethod() {
		t.Fatalf("ReadOnlyStore implements %d store.Store methods, want %d", matched, storeIface.NumMethod())
	}
}

// failOnCallStore is a non-nil store.Store whose embedded nil interface panics
// immediately if any method is invoked on it. Wrapping it in ReadOnlyStore
// proves that fail-closed methods return ErrReadOnly without touching inner
// (defeating guarded delegates that only pass when inner == nil) and that
// allow-listed read methods actually delegate to inner.
type failOnCallStore struct {
	store.Store
}

func callStoreMethod(rm reflect.Value, args []reflect.Value) (res []reflect.Value, calledInner bool) {
	defer func() {
		if r := recover(); r != nil {
			calledInner = true
		}
	}()
	return rm.Call(args), false
}

func zeroArgsForMethod(mt reflect.Type, ctxType reflect.Type) []reflect.Value {
	numIn := mt.NumIn()
	if mt.IsVariadic() {
		numIn--
	}
	args := make([]reflect.Value, numIn)
	for j := 0; j < numIn; j++ {
		pt := mt.In(j)
		if pt.Implements(ctxType) {
			args[j] = reflect.ValueOf(context.Background())
		} else {
			args[j] = reflect.Zero(pt)
		}
	}
	return args
}

func TestReadOnlyStore_WriteMethodsFailClosed(t *testing.T) {
	allowedReadMethods := loadAllowedReadMethods(t)
	storeIface := reflect.TypeOf((*store.Store)(nil)).Elem()
	inner := &failOnCallStore{}
	roWithInner := &ReadOnlyStore{inner: inner}
	roVal := reflect.ValueOf(roWithInner)
	roNilInnerVal := reflect.ValueOf(&ReadOnlyStore{inner: nil})

	// Every allow-listed method must exist on store.Store (no stale entries).
	for name := range allowedReadMethods {
		if _, ok := storeIface.MethodByName(name); !ok {
			t.Errorf("readonly_reads.txt contains %q which is not on store.Store", name)
		}
	}

	// Explicitly verify locking reads and credential-bearing reads are NOT allow-listed.
	for _, forbidden := range []string{
		"GetProjectForUpdate",
		"CountActiveSCIMTokens",
		"GetActiveSecrets",
		"GetSecretValue",
		"GetBrokerSecret",
		"GetJoinToken",
		"GetJoinTokenByBrokerID",
		"GetSCIMToken",
		"GetSCIMTokenByHash",
		"ListSCIMTokens",
		// De-listed uncalled credential/invite/pending-secret/registry reads (#11931).
		"GetAgentCredentialByID",
		"GetAgentCredentialByJTIHash",
		"GetAgentDelegatedCredential",
		"GetAgentDelegatedCredentialByKeyHash",
		"GetInviteCode",
		"GetInviteCodeByHash",
		"GetPendingSecret",
		"GetSkillRegistry",
		"GetSkillRegistryByName",
		"GetUserAccessTokenByHash",
		"ListActiveAgentDelegatedCredentials",
		"ListSkillRegistries",
		"ListUserAccessTokens",
		// MCPAuthAttemptStore (main-red hotfix after #6971).
		"CreateMCPAuthAttempt",
		"ExpireMCPAuthAttempts",
		"GetMCPAuthAttempt",
		"GetMCPAuthAttemptByRequestID",
		"ListActiveMCPAuthAttempts",
		"ListMCPAuthAttemptsForOwner",
		"PurgeTerminalMCPAuthAttempts",
		"TransitionMCPAuthAttempt",
	} {
		if allowedReadMethods[forbidden] {
			t.Fatalf("%s must not be allow-listed in ReadOnlyStore", forbidden)
		}
	}

	// Close must be a safe no-op returning nil without touching inner.
	closeRes, closeCalledInner := callStoreMethod(roVal.MethodByName("Close"), nil)
	if closeCalledInner {
		t.Fatal("Close() must not delegate to inner store")
	}
	if err, _ := closeRes[0].Interface().(error); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}

	errType := reflect.TypeOf((*error)(nil)).Elem()
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	checkedWrites := 0
	checkedReads := 0

	for i := 0; i < storeIface.NumMethod(); i++ {
		m := storeIface.Method(i)
		if m.Name == "Close" {
			continue
		}

		rm := roVal.MethodByName(m.Name)
		if !rm.IsValid() {
			t.Fatalf("ReadOnlyStore missing method %s", m.Name)
		}
		mt := rm.Type()
		args := zeroArgsForMethod(mt, ctxType)

		if allowedReadMethods[m.Name] {
			checkedReads++
			_, calledInner := callStoreMethod(rm, args)
			if !calledInner {
				t.Errorf("allow-listed read %s did not delegate to inner store", m.Name)
			}
			// With nil inner, allow-listed reads must fail closed with ErrReadOnly.
			nilRes, nilPanicked := callStoreMethod(roNilInnerVal.MethodByName(m.Name), args)
			if nilPanicked {
				t.Errorf("allow-listed read %s panicked with nil inner", m.Name)
			} else if len(nilRes) > 0 && mt.Out(len(nilRes)-1).Implements(errType) {
				errVal, _ := nilRes[len(nilRes)-1].Interface().(error)
				if !errors.Is(errVal, ErrReadOnly) {
					t.Errorf("allow-listed read %s with nil inner returned %v, want ErrReadOnly", m.Name, errVal)
				}
			}
			continue
		}

		checkedWrites++
		res, calledInner := callStoreMethod(rm, args)
		if calledInner {
			t.Errorf("%s delegated to inner store (must fail closed with ErrReadOnly)", m.Name)
			continue
		}
		if len(res) == 0 || !mt.Out(len(res)-1).Implements(errType) {
			t.Fatalf("%s does not return error", m.Name)
		}
		errVal, _ := res[len(res)-1].Interface().(error)
		if !errors.Is(errVal, ErrReadOnly) {
			t.Errorf("%s returned %v, want ErrReadOnly", m.Name, errVal)
		}
	}

	if checkedWrites == 0 {
		t.Fatal("expected non-zero write methods checked on store.Store")
	}
	if checkedReads != len(allowedReadMethods) {
		t.Fatalf("checked %d allow-listed reads, want %d", checkedReads, len(allowedReadMethods))
	}
}

// countingReadFake overrides representative read methods (standard, variadic,
// struct-returning, error-only) to verify exact single-call delegation and
// argument/return passthrough at runtime.
type countingReadFake struct {
	store.Store
	calls        map[string]int
	variadicArgs []string
}

func (f *countingReadFake) GetAgent(_ context.Context, id string) (*store.Agent, error) {
	f.calls["GetAgent"]++
	return &store.Agent{ID: id}, nil
}

func (f *countingReadFake) CountTriggerFiresSince(_ context.Context, _ string, _ time.Time, statuses ...string) (int, error) {
	f.calls["CountTriggerFiresSince"]++
	f.variadicArgs = append([]string(nil), statuses...)
	return len(statuses), nil
}

func (f *countingReadFake) StoreClock(_ context.Context) (time.Time, error) {
	f.calls["StoreClock"]++
	return time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC), nil
}

func (f *countingReadFake) Ping(_ context.Context) error {
	f.calls["Ping"]++
	return nil
}

func (f *countingReadFake) GetSecret(_ context.Context, key, scope, scopeID string) (*store.Secret, error) {
	f.calls["GetSecret"]++
	return &store.Secret{
		ID:         "sec-1",
		Key:        key,
		Scope:      scope,
		ScopeID:    scopeID,
		SecretType: store.SecretTypeEnvironment,
	}, nil
}

func (f *countingReadFake) GetActiveSecrets(_ context.Context, _ string) ([]*store.BrokerSecret, error) {
	f.calls["GetActiveSecrets"]++
	return []*store.BrokerSecret{{BrokerID: "broker-1"}}, nil
}

func (f *countingReadFake) GetUserAccessToken(_ context.Context, id string) (*store.UserAccessToken, error) {
	f.calls["GetUserAccessToken"]++
	return &store.UserAccessToken{ID: id}, nil
}

func (f *countingReadFake) GetSkillRegistry(_ context.Context, id string) (*store.SkillRegistry, error) {
	f.calls["GetSkillRegistry"]++
	return &store.SkillRegistry{ID: id}, nil
}

func (f *countingReadFake) GetUserAccessTokenByHash(_ context.Context, _ string) (*store.UserAccessToken, error) {
	f.calls["GetUserAccessTokenByHash"]++
	return &store.UserAccessToken{ID: "uat-hash"}, nil
}

func (f *countingReadFake) GetAgentDelegatedCredentialByKeyHash(_ context.Context, _ string) (*store.AgentDelegatedCredential, error) {
	f.calls["GetAgentDelegatedCredentialByKeyHash"]++
	return &store.AgentDelegatedCredential{ID: "adc-hash"}, nil
}

func (f *countingReadFake) GetInviteCodeByHash(_ context.Context, _ string) (*store.InviteCode, error) {
	f.calls["GetInviteCodeByHash"]++
	return &store.InviteCode{ID: "inv-hash"}, nil
}

func (f *countingReadFake) GetPendingSecret(_ context.Context, id string) (*store.PendingSecret, error) {
	f.calls["GetPendingSecret"]++
	return &store.PendingSecret{ID: id}, nil
}

// TestReadOnlyStore_SecretReadsPolicy pins the read policy under dry-run:
// GetSecret and GetUserAccessToken forward metadata reads required by authz
// under ReadOnlyView, while GetActiveSecrets and representative de-listed
// credential/invite/pending-secret/registry reads fail closed with ErrReadOnly.
func TestReadOnlyStore_SecretReadsPolicy(t *testing.T) {
	fake := &countingReadFake{calls: make(map[string]int)}
	ro := NewReadOnlyStore(fake)
	ctx := context.Background()

	sec, err := ro.GetSecret(ctx, "API_KEY", store.ScopeProject, "proj-1")
	if err != nil {
		t.Fatalf("GetSecret returned unexpected error: %v", err)
	}
	if sec == nil || sec.ID != "sec-1" || sec.Scope != store.ScopeProject || sec.ScopeID != "proj-1" || sec.SecretType != store.SecretTypeEnvironment {
		t.Fatalf("GetSecret returned unexpected metadata: %+v", sec)
	}
	if fake.calls["GetSecret"] != 1 {
		t.Fatalf("GetSecret delegated %d times, want 1", fake.calls["GetSecret"])
	}

	uat, err := ro.GetUserAccessToken(ctx, "uat-1")
	if err != nil {
		t.Fatalf("GetUserAccessToken returned unexpected error: %v", err)
	}
	if uat == nil || uat.ID != "uat-1" {
		t.Fatalf("GetUserAccessToken returned unexpected record: %+v", uat)
	}
	if fake.calls["GetUserAccessToken"] != 1 {
		t.Fatalf("GetUserAccessToken delegated %d times, want 1", fake.calls["GetUserAccessToken"])
	}

	active, err := ro.GetActiveSecrets(ctx, "broker-1")
	if !errors.Is(err, ErrReadOnly) {
		t.Fatalf("GetActiveSecrets error = %v, want ErrReadOnly", err)
	}
	if active != nil {
		t.Fatalf("GetActiveSecrets result = %v, want nil", active)
	}
	if fake.calls["GetActiveSecrets"] != 0 {
		t.Fatalf("GetActiveSecrets delegated %d times, want 0", fake.calls["GetActiveSecrets"])
	}

	if reg, err := ro.GetSkillRegistry(ctx, "reg-1"); !errors.Is(err, ErrReadOnly) || reg != nil || fake.calls["GetSkillRegistry"] != 0 {
		t.Fatalf("GetSkillRegistry = (%v, %v, calls=%d), want (nil, ErrReadOnly, 0)", reg, err, fake.calls["GetSkillRegistry"])
	}
	if tok, err := ro.GetUserAccessTokenByHash(ctx, "hash-1"); !errors.Is(err, ErrReadOnly) || tok != nil || fake.calls["GetUserAccessTokenByHash"] != 0 {
		t.Fatalf("GetUserAccessTokenByHash = (%v, %v, calls=%d), want (nil, ErrReadOnly, 0)", tok, err, fake.calls["GetUserAccessTokenByHash"])
	}
	if adc, err := ro.GetAgentDelegatedCredentialByKeyHash(ctx, "hash-1"); !errors.Is(err, ErrReadOnly) || adc != nil || fake.calls["GetAgentDelegatedCredentialByKeyHash"] != 0 {
		t.Fatalf("GetAgentDelegatedCredentialByKeyHash = (%v, %v, calls=%d), want (nil, ErrReadOnly, 0)", adc, err, fake.calls["GetAgentDelegatedCredentialByKeyHash"])
	}
	if inv, err := ro.GetInviteCodeByHash(ctx, "hash-1"); !errors.Is(err, ErrReadOnly) || inv != nil || fake.calls["GetInviteCodeByHash"] != 0 {
		t.Fatalf("GetInviteCodeByHash = (%v, %v, calls=%d), want (nil, ErrReadOnly, 0)", inv, err, fake.calls["GetInviteCodeByHash"])
	}
	if ps, err := ro.GetPendingSecret(ctx, "ps-1"); !errors.Is(err, ErrReadOnly) || ps != nil || fake.calls["GetPendingSecret"] != 0 {
		t.Fatalf("GetPendingSecret = (%v, %v, calls=%d), want (nil, ErrReadOnly, 0)", ps, err, fake.calls["GetPendingSecret"])
	}
}

func TestReadOnlyStore_ReadsForwardOnce(t *testing.T) {
	allowedReadMethods := loadAllowedReadMethods(t)

	// 1. Runtime single-call + argument/return passthrough check through a counting fake.
	fake := &countingReadFake{calls: make(map[string]int)}
	ro := NewReadOnlyStore(fake)
	ctx := context.Background()

	ag, err := ro.GetAgent(ctx, "agent-42")
	if err != nil || ag == nil || ag.ID != "agent-42" {
		t.Fatalf("GetAgent = (%v, %v), want (&Agent{ID: agent-42}, nil)", ag, err)
	}
	n, err := ro.CountTriggerFiresSince(ctx, "trig-1", time.Time{}, "fired", "completed")
	if err != nil || n != 2 || !reflect.DeepEqual(fake.variadicArgs, []string{"fired", "completed"}) {
		t.Fatalf("CountTriggerFiresSince = (%d, %v, args=%v), want (2, nil, [fired completed])", n, err, fake.variadicArgs)
	}
	clk, err := ro.StoreClock(ctx)
	if err != nil || clk.Year() != 2026 {
		t.Fatalf("StoreClock = (%v, %v), want (2026-12-15, nil)", clk, err)
	}
	if err := ro.Ping(ctx); err != nil {
		t.Fatalf("Ping = %v, want nil", err)
	}
	for _, m := range []string{"GetAgent", "CountTriggerFiresSince", "StoreClock", "Ping"} {
		if fake.calls[m] != 1 {
			t.Errorf("%s delegated %d times, want 1", m, fake.calls[m])
		}
	}

	// 2. AST single-delegate verification for EVERY listed read method in readonly_store_gen.go.
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "readonly_store_gen.go", nil, 0)
	if err != nil {
		t.Fatalf("parse readonly_store_gen.go: %v", err)
	}

	verified := make(map[string]bool, len(allowedReadMethods))
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Body == nil {
			continue
		}
		name := fn.Name.Name
		if !allowedReadMethods[name] {
			continue
		}
		verified[name] = true

		delegateCalls := 0
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.ForStmt, *ast.RangeStmt:
				t.Errorf("read method %s must not contain loops", name)
			case *ast.CallExpr:
				sel, ok := node.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				innerSel, ok := sel.X.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				recvIdent, ok := innerSel.X.(*ast.Ident)
				if !ok || recvIdent.Name != "r" || innerSel.Sel.Name != "inner" {
					return true
				}
				delegateCalls++
				if sel.Sel.Name != name {
					t.Errorf("read method %s delegates to r.inner.%s instead of r.inner.%s", name, sel.Sel.Name, name)
				}
			}
			return true
		})
		if delegateCalls != 1 {
			t.Errorf("read method %s has %d r.inner delegate calls, want 1", name, delegateCalls)
		}
	}

	if len(verified) != len(allowedReadMethods) {
		t.Fatalf("verified %d listed reads in readonly_store_gen.go, want %d", len(verified), len(allowedReadMethods))
	}
}
