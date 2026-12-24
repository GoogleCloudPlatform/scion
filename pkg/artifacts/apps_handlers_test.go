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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agentcontrol"
	"github.com/GoogleCloudPlatform/scion/pkg/keyring"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/google/uuid"
)

type stubExecAppHost struct {
	stubAppHost
	execTargetErr error
}

func (h *stubExecAppHost) CheckExecTargetReady(context.Context, string, string) error {
	return h.execTargetErr
}

func createTestAppArtifactWithActions(t *testing.T, ctx context.Context, st Store, projectID, agentID string, actionNames []string) (string, string, string) {
	t.Helper()
	artID := uuid.NewString()
	verID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	actions := make([]map[string]any, 0, len(actionNames))
	for _, name := range actionNames {
		actions = append(actions, map[string]any{
			"name":   name,
			"label":  "Run " + name,
			"mode":   "typed",
			"input":  map[string]any{"q": map[string]any{"type": "string", "maxLength": 100}},
			"output": map[string]any{"ok": map[string]any{"type": "boolean"}},
		})
	}
	manifestBytes, err := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"entry":         "index.html",
		"actions":       actions,
	})
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	_, digest, contractJSON, err := ParseAndValidateAppManifest(manifestBytes, "index.html")
	if err != nil {
		t.Fatalf("ParseAndValidateAppManifest: %v", err)
	}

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
		Title:     "Exec App",
		OwnerKind: PrincipalKindAgent,
		OwnerRef:  agentID,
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
	claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Minute))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, 0, &AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: digest,
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}
	return artID, verID, digest
}

func TestAppHandlers_StoreCRUDCapPruneAndLifecycle(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}
			now := time.Now().UTC().Truncate(time.Microsecond)

			artID, _, _ := createTestAppArtifactWithActions(t, ctx, st, "proj-1", "agent-1", []string{"toggle", "clear"})

			// Register exact and wildcard handlers.
			argv1 := []string{"/home/scion/handlers/toggle.sh"}
			h1, err := st.UpsertAppHandler(ctx, UpsertAppHandlerInput{
				ArtifactID:   artID,
				Action:       "toggle",
				OwnerAgentID: "agent-1",
				ProjectID:    "proj-1",
				Argv:         argv1,
				ArgvDigest:   agentcontrol.ExecArgvDigest(argv1),
				Workdir:      DefaultAppHandlerWorkdir,
				TimeoutS:     DefaultAppHandlerTimeoutS,
				Now:          now,
			})
			if err != nil {
				t.Fatalf("UpsertAppHandler toggle: %v", err)
			}
			if h1.Workdir != "~" || h1.TimeoutS != 30 {
				t.Fatalf("unexpected defaults: %+v", h1)
			}

			argvWild := []string{"/home/scion/handlers/default.sh"}
			if _, err := st.UpsertAppHandler(ctx, UpsertAppHandlerInput{
				ArtifactID:   artID,
				Action:       AppHandlerWildcardAction,
				OwnerAgentID: "agent-1",
				ProjectID:    "proj-1",
				Argv:         argvWild,
				ArgvDigest:   agentcontrol.ExecArgvDigest(argvWild),
				Workdir:      "~",
				TimeoutS:     60,
				Now:          now,
			}); err != nil {
				t.Fatalf("UpsertAppHandler wildcard: %v", err)
			}

			// Exact match beats wildcard; undeclared action falls back to wildcard.
			gotExact, err := st.ResolveAppHandler(ctx, artID, "toggle")
			if err != nil || gotExact.Action != "toggle" {
				t.Fatalf("ResolveAppHandler(toggle) = (%+v, %v)", gotExact, err)
			}
			gotWild, err := st.ResolveAppHandler(ctx, artID, "clear")
			if err != nil || gotWild.Action != "*" {
				t.Fatalf("ResolveAppHandler(clear) = (%+v, %v)", gotWild, err)
			}

			// Unknown action on UpsertAppHandler is rejected.
			if _, err := st.UpsertAppHandler(ctx, UpsertAppHandlerInput{
				ArtifactID: artID, Action: "not_in_manifest", OwnerAgentID: "agent-1", ProjectID: "proj-1",
				Argv: argv1, ArgvDigest: agentcontrol.ExecArgvDigest(argv1), Workdir: "~", TimeoutS: 30, Now: now,
			}); !errors.Is(err, ErrAppUnknownAction) {
				t.Fatalf("unknown action err = %v, want ErrAppUnknownAction", err)
			}

			// Publish v2 dropping "toggle" and keeping "clear": stale-action prune removes "toggle", keeps "*".
			manifestV2 := `{"schemaVersion":1,"entry":"index.html","actions":[{"name":"clear","label":"Clear","mode":"typed","input":{},"output":{"ok":{"type":"boolean"}}}]}`
			_, digest2, contract2, err := ParseAndValidateAppManifest([]byte(manifestV2), "index.html")
			if err != nil {
				t.Fatalf("ParseAndValidateAppManifest v2: %v", err)
			}
			v2ID := uuid.NewString()
			v2 := &Version{
				ID: v2ID, ArtifactID: artID, Seq: 2, Kind: VersionKindPublish, EntryPath: "index.html",
				State: VersionStatePending, CreatedByKind: PrincipalKindAgent, CreatedByRef: "agent-1", CreatedAt: now,
			}
			if err := st.CreateVersion(ctx, v2, []File{{
				VersionID: v2ID, Path: "index.html", Size: 10, SHA256: strings.Repeat("b", 64),
				MediaType: "text/html", Origin: FileOriginUpload, Pending: false,
			}}, 10); err != nil {
				t.Fatalf("CreateVersion v2: %v", err)
			}
			claim2, err := st.ClaimFinalize(ctx, artID, v2.Seq, now.Add(-time.Minute))
			if err != nil {
				t.Fatalf("ClaimFinalize v2: %v", err)
			}
			if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v2.Seq, claim2, nil, 0, &AppVersionDecl{
				ProjectID: "proj-1", OwnerAgentID: "agent-1", ManifestDigest: digest2, ContractJSON: contract2,
			}); err != nil {
				t.Fatalf("FinalizeVersionWithApp v2: %v", err)
			}
			listed, err := st.ListAppHandlers(ctx, artID)
			if err != nil {
				t.Fatalf("ListAppHandlers: %v", err)
			}
			if len(listed) != 1 || listed[0].Action != "*" {
				t.Fatalf("after v2 prune: got %+v, want only wildcard '*'", listed)
			}

			// Enforce <= 32 handler cap per artifact (SEC-12474-4).
			// Seed 31 more rows directly via SQL to test the cap independently of MaxAppActions.
			sqlSt := st.(*sqlStore)
			for i := 0; i < MaxAppHandlersPerArtifact-1; i++ {
				act := fmt.Sprintf("act_%02d", i)
				if _, err := db.ExecContext(ctx, sqlSt.rebind(`INSERT INTO artifact_app_handlers (
					artifact_id, action, owner_agent_id, project_id, argv_json, argv_digest, workdir, timeout_s, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`),
					artID, act, "agent-1", "proj-1", `["/bin/true"]`, agentcontrol.ExecArgvDigest([]string{"/bin/true"}), "~", 30, sqlSt.timeArg(now)); err != nil {
					t.Fatalf("seed handler %d: %v", i, err)
				}
			}
			if _, err := st.UpsertAppHandler(ctx, UpsertAppHandlerInput{
				ArtifactID: artID, Action: "clear", OwnerAgentID: "agent-1", ProjectID: "proj-1",
				Argv: argv1, ArgvDigest: agentcontrol.ExecArgvDigest(argv1), Workdir: "~", TimeoutS: 30, Now: now,
			}); !errors.Is(err, ErrAppHandlerCapExceeded) {
				t.Fatalf("33rd handler err = %v, want ErrAppHandlerCapExceeded", err)
			}
			// Updating an existing action ("*") still succeeds at the cap.
			if _, err := st.UpsertAppHandler(ctx, UpsertAppHandlerInput{
				ArtifactID: artID, Action: "*", OwnerAgentID: "agent-1", ProjectID: "proj-1",
				Argv: argv1, ArgvDigest: agentcontrol.ExecArgvDigest(argv1), Workdir: "~", TimeoutS: 30, Now: now,
			}); err != nil {
				t.Fatalf("update existing handler at cap: %v", err)
			}

			// Lifecycle purge: TransferOwner atomically deletes artifact_app_handlers.
			if _, _, err := st.TransferOwner(ctx, artID, TransferOptions{
				ExpectOwner: Owner{Kind: PrincipalKindAgent, Ref: "agent-1"},
				To:          Owner{Kind: PrincipalKindAgent, Ref: "agent-2"},
				Sponsor:     "user-ada",
			}, &Actor{Kind: PrincipalKindUser, Ref: "user-ada", Authority: AuthorityOwner}, now.Add(time.Minute)); err != nil {
				t.Fatalf("TransferOwner: %v", err)
			}
			afterTransfer, err := st.ListAppHandlers(ctx, artID)
			if err != nil {
				t.Fatalf("ListAppHandlers after transfer: %v", err)
			}
			if len(afterTransfer) != 0 {
				t.Fatalf("expected 0 handlers after TransferOwner, got %d", len(afterTransfer))
			}

			// Lifecycle purge: RetireScope atomically purges artifact_app_handlers.
			artID2, _, _ := createTestAppArtifactWithActions(t, ctx, st, "proj-retire", "agent-1", []string{"toggle"})
			if _, err := st.UpsertAppHandler(ctx, UpsertAppHandlerInput{
				ArtifactID: artID2, Action: "toggle", OwnerAgentID: "agent-1", ProjectID: "proj-retire",
				Argv: argv1, ArgvDigest: agentcontrol.ExecArgvDigest(argv1), Workdir: "~", TimeoutS: 30, Now: now,
			}); err != nil {
				t.Fatalf("UpsertAppHandler artID2: %v", err)
			}
			if _, err := st.RetireScope(ctx, ScopeKindProject, "proj-retire", &Actor{Kind: PrincipalKindUser, Ref: "user-ada", Authority: AuthorityOwner}, 100); err != nil {
				t.Fatalf("RetireScope: %v", err)
			}
			afterRetire, err := st.ListAppHandlers(ctx, artID2)
			if err != nil {
				t.Fatalf("ListAppHandlers after retire: %v", err)
			}
			if len(afterRetire) != 0 {
				t.Fatalf("expected 0 handlers after RetireScope, got %d", len(afterRetire))
			}
		})
	}
}

func TestAppHandlers_CRUDAndAuthz(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			artID, _, _ := createTestAppArtifactWithActions(t, ctx, st, "proj-1", "agent-owner", []string{"toggle"})

			host := &appTestHost{
				kind: PrincipalKindAgent,
				ref:  "agent-owner",
				home: "proj-1",
				perms: map[string]bool{
					PermissionRead:       true,
					PermissionAppPublish: true,
					PermissionAppRespond: true,
					PermissionAppInvoke:  true,
				},
			}
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
				sum := sha256.Sum256(append([]byte("app:"), s...))
				return sum[:]
			})
			ring := keyring.Legacy("super-secret-ring-material-32bytes").Signing()
			ah := &stubExecAppHost{
				stubAppHost: stubAppHost{
					enabled: true,
					keys: AppBindingKeys{
						Ring:    ring,
						Purpose: appPurpose,
					},
					deferredAllowed: true,
				},
			}
			svc.SetAppHost(ah)
			h := svc.Handler()

			// 1. Fail-closed when hub.artifacts_apps is off.
			ah.enabled = false
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/handlers", nil))
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "experiment_disabled") {
				t.Fatalf("disabled GET = %d %s, want 404 experiment_disabled", rec.Code, rec.Body.String())
			}
			ah.enabled = true

			// 2. Human user (even with all permissions) is rejected with 403.
			host.kind, host.ref, host.home = PrincipalKindUser, "user-admin", "proj-1"
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+artID+"/app/handlers",
				bytes.NewBufferString(`{"action":"toggle","argv":["/home/scion/secret-script.sh"]}`)))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("human PUT = %d %s, want 403", rec.Code, rec.Body.String())
			}

			// 3. Sibling agent is rejected with 403.
			host.kind, host.ref, host.home = PrincipalKindAgent, "agent-sibling", "proj-1"
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/handlers", nil))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("sibling GET = %d %s, want 403", rec.Code, rec.Body.String())
			}

			// 4. Owning agent missing PermissionAppPublish is rejected with 403.
			host.kind, host.ref, host.home = PrincipalKindAgent, "agent-owner", "proj-1"
			host.perms[PermissionAppPublish] = false
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+artID+"/app/handlers",
				bytes.NewBufferString(`{"action":"toggle","argv":["/home/scion/secret-script.sh"]}`)))
			if rec.Code != http.StatusForbidden {
				t.Fatalf("missing publish perm PUT = %d %s, want 403", rec.Code, rec.Body.String())
			}
			host.perms[PermissionAppPublish] = true

			// 5. Validation: timeout > 60 rejected; invalid workdir rejected; bad argv never echoes argv.
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+artID+"/app/handlers",
				bytes.NewBufferString(`{"action":"toggle","argv":["/home/scion/run.sh"],"timeoutS":61}`)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("timeout 61 PUT = %d %s, want 400", rec.Code, rec.Body.String())
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+artID+"/app/handlers",
				bytes.NewBufferString(`{"action":"toggle","argv":["/home/scion/run.sh"],"workdir":"relative/path"}`)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("relative workdir PUT = %d %s, want 400", rec.Code, rec.Body.String())
			}

			// 6. Valid PUT: omitted workdir defaults to "~", omitted timeoutS defaults to 30, raw argv NEVER exposed.
			secretArg := "/home/scion/private-handler-xyz.sh"
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+artID+"/app/handlers",
				bytes.NewBufferString(fmt.Sprintf(`{"action":"toggle","argv":[%q,"--flag"]}`, secretArg))))
			if rec.Code != http.StatusOK {
				t.Fatalf("valid PUT = %d %s, want 200", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), secretArg) || strings.Contains(rec.Body.String(), "--flag") {
				t.Fatalf("PUT response leaked raw argv: %s", rec.Body.String())
			}
			var putResp appHandlerSummary
			if err := json.Unmarshal(rec.Body.Bytes(), &putResp); err != nil {
				t.Fatalf("decode PUT resp: %v", err)
			}
			wantDigest := agentcontrol.ExecArgvDigest([]string{secretArg, "--flag"})
			if putResp.Workdir != "~" || putResp.TimeoutS != 30 || putResp.ArgvDigest != wantDigest {
				t.Fatalf("unexpected PUT resp: %+v", putResp)
			}

			// 7. GET lists handlers with argvDigest only (never raw argv).
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/handlers", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET handlers = %d %s, want 200", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), secretArg) || strings.Contains(rec.Body.String(), "argv\"") {
				t.Fatalf("GET response leaked raw argv: %s", rec.Body.String())
			}

			// 8. Viewer POST /load never exposes handlers, argv, or workdir.
			host.kind, host.ref, host.home = PrincipalKindUser, "user-ada", "proj-1"
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/load",
				bytes.NewBufferString(`{"seq":1,"mountId":"m1","surface":"web"}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("viewer load = %d %s, want 200", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), secretArg) || strings.Contains(rec.Body.String(), "handler") || strings.Contains(rec.Body.String(), "workdir") {
				t.Fatalf("viewer /load leaked handler details: %s", rec.Body.String())
			}
			var loadResp appLoadResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &loadResp); err != nil {
				t.Fatalf("decode loadResp: %v", err)
			}

			// 9. Admission for handled action fails closed (503) when exec target is unavailable.
			ah.execTargetErr = ErrAppAgentTemporarilyUnavailable
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests",
				bytes.NewBufferString(fmt.Sprintf(`{"binding":%q,"mountId":"m1","operationId":%q,"action":"toggle","input":{"q":"hi"}}`,
					loadResp.Binding, uuid.NewString()))))
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("exec unavailable admission = %d %s, want 503", rec.Code, rec.Body.String())
			}
			ah.execTargetErr = nil

			// 10. DELETE removes handler; second DELETE returns 404.
			host.kind, host.ref, host.home = PrincipalKindAgent, "agent-owner", "proj-1"
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, RouteByID+artID+"/app/handlers/toggle", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("DELETE handler = %d %s, want 200", rec.Code, rec.Body.String())
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, RouteByID+artID+"/app/handlers/toggle", nil))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("second DELETE = %d %s, want 404", rec.Code, rec.Body.String())
			}
		})
	}
}

type selfTestAppHost struct {
	stubExecAppHost
	onNotify func(targetAgentID string)
}

func (h *selfTestAppHost) NotifyAppRequestAdmitted(targetAgentID string) {
	h.stubExecAppHost.NotifyAppRequestAdmitted(targetAgentID)
	if h.onNotify != nil {
		h.onNotify(targetAgentID)
	}
}

func TestAppHandlers_SelfTest(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			artID, verID, _ := createTestAppArtifactWithActions(t, ctx, st, "proj-1", "agent-owner", []string{"toggle", "test"})

			host := &appTestHost{
				kind: PrincipalKindAgent,
				ref:  "agent-owner",
				home: "proj-1",
				perms: map[string]bool{
					PermissionRead:       true,
					PermissionAppPublish: true,
					PermissionAppRespond: true,
					PermissionAppInvoke:  true,
				},
			}
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
				sum := sha256.Sum256(append([]byte("app:"), s...))
				return sum[:]
			})
			ring := keyring.Legacy("super-secret-ring-material-32bytes").Signing()
			ah := &selfTestAppHost{
				stubExecAppHost: stubExecAppHost{
					stubAppHost: stubAppHost{
						enabled:         true,
						keys:            AppBindingKeys{Ring: ring, Purpose: appPurpose},
						deferredAllowed: true,
					},
				},
			}
			svc.SetAppHost(ah)
			h := svc.Handler()

			// Register deterministic handler for "toggle" and for an action named "test".
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+artID+"/app/handlers",
				bytes.NewBufferString(`{"action":"toggle","argv":["/home/scion/handlers/todo.sh"],"workdir":"~","timeoutS":10}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("PUT toggle handler = %d %s, want 200", rec.Code, rec.Body.String())
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+artID+"/app/handlers",
				bytes.NewBufferString(`{"action":"test","argv":["/home/scion/handlers/test.sh"],"workdir":"~","timeoutS":10}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("PUT test handler = %d %s, want 200", rec.Code, rec.Body.String())
			}

			// 1. Non-owner / human / missing-permission refusals (403).
			for _, tc := range []struct {
				name  string
				kind  string
				ref   string
				perms map[string]bool
			}{
				{"human", PrincipalKindUser, "user-ada", map[string]bool{PermissionRead: true, PermissionAppPublish: true, PermissionAppRespond: true}},
				{"sibling_agent", PrincipalKindAgent, "agent-sibling", map[string]bool{PermissionRead: true, PermissionAppPublish: true, PermissionAppRespond: true}},
				{"missing_publish", PrincipalKindAgent, "agent-owner", map[string]bool{PermissionRead: true, PermissionAppRespond: true}},
				{"missing_respond", PrincipalKindAgent, "agent-owner", map[string]bool{PermissionRead: true, PermissionAppPublish: true}},
			} {
				host.kind, host.ref, host.perms = tc.kind, tc.ref, tc.perms
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
					bytes.NewBufferString(`{"action":"toggle","input":{"q":"hello"}}`)))
				if rec.Code != http.StatusForbidden {
					t.Fatalf("%s POST /app/handlers/test = %d %s, want 403", tc.name, rec.Code, rec.Body.String())
				}
			}
			host.kind, host.ref = PrincipalKindAgent, "agent-owner"
			host.perms = map[string]bool{PermissionRead: true, PermissionAppPublish: true, PermissionAppRespond: true, PermissionAppInvoke: true}

			// 2. Unknown action -> 400 unknown_action.
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
				bytes.NewBufferString(`{"action":"nope","input":{}}`)))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unknown_action") {
				t.Fatalf("unknown action = %d %s, want 400 unknown_action", rec.Code, rec.Body.String())
			}

			// 3. Input schema validation error -> 400 invalid_input with field detail.
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
				bytes.NewBufferString(`{"action":"toggle","input":{"q":123}}`)))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_input") || !strings.Contains(rec.Body.String(), `field \"q\" must be a string`) {
				t.Fatalf("invalid input = %d %s, want 400 invalid_input naming field q", rec.Code, rec.Body.String())
			}

			// 4. Exec target unavailable -> 503 agent_temporarily_unavailable.
			ah.execTargetErr = ErrAppAgentTemporarilyUnavailable
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
				bytes.NewBufferString(`{"action":"toggle","input":{"q":"hi"}}`)))
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("exec unavailable = %d %s, want 503", rec.Code, rec.Body.String())
			}
			ah.execTargetErr = nil

			// 5. Happy path: simulates real dispatch (claim -> GET -> POST response -> cleanup).
			var capturedReqID string
			ah.onNotify = func(targetAgentID string) {
				go func() {
					claimed, err := st.ClaimNextAppRequest(ctx, targetAgentID, "run-1", "broker-1", AppRequestLeaseTTL, time.Now().UTC())
					if err != nil || claimed == nil {
						return
					}
					capturedReqID = claimed.ID
					// Handler fetches request via GET /app/requests/{reqID}.
					getRec := httptest.NewRecorder()
					h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests/"+claimed.ID, nil))
					if getRec.Code != http.StatusOK {
						return
					}
					// Handler responds via POST /app/requests/{reqID}/response.
					respRec := httptest.NewRecorder()
					h.ServeHTTP(respRec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests/"+claimed.ID+"/response",
						bytes.NewBufferString(`{"result":{"ok":true}}`)))
				}()
			}

			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
				bytes.NewBufferString(`{"action":"toggle","input":{"q":"hello"}}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("happy path self-test = %d %s, want 200", rec.Code, rec.Body.String())
			}
			var testResp appHandlerTestResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &testResp); err != nil {
				t.Fatalf("decode testResp: %v", err)
			}
			if testResp.State != AppRequestStateCompleted || string(testResp.Result) != `{"ok":true}` {
				t.Fatalf("testResp = %+v, want completed with {\"ok\":true}", testResp)
			}
			if testResp.ArgvDigest == "" || testResp.Action != "toggle" {
				t.Fatalf("unexpected metadata: %+v", testResp)
			}
			// Ephemeral self-test request row must be cleaned up (zero DB/viewer history residue).
			if _, err := st.GetAppRequest(ctx, artID, capturedReqID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected self-test row to be deleted, got err=%v", err)
			}
			rows, _, err := st.ListViewerAppRequests(ctx, artID, verID, "user-ada", 20, nil, "")
			if err != nil || len(rows) != 0 {
				t.Fatalf("expected zero viewer history rows, got len=%d err=%v", len(rows), err)
			}

			// 6. Output schema validation error captured and returned with detail.
			var invalidOutReqID string
			ah.onNotify = func(targetAgentID string) {
				go func() {
					claimed, err := st.ClaimNextAppRequest(ctx, targetAgentID, "run-1", "broker-1", AppRequestLeaseTTL, time.Now().UTC())
					if err != nil || claimed == nil {
						return
					}
					invalidOutReqID = claimed.ID
					getRec := httptest.NewRecorder()
					h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests/"+claimed.ID, nil))
					// Handler submits invalid output (unknown field) -> 400, then exits non-zero (PollSentExecOnce fails it).
					respRec := httptest.NewRecorder()
					h.ServeHTTP(respRec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests/"+claimed.ID+"/response",
						bytes.NewBufferString(`{"result":{"wrong":true}}`)))
					_, _ = st.FailOrCancelAppRequest(ctx, claimed.ID, 0, AppRequestStateFailed, AppErrorCannotAnswer, time.Now().UTC())
					svc.NotifyAppRequestChanged(claimed.ID)
				}()
			}

			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
				bytes.NewBufferString(`{"action":"toggle","input":{"q":"hello"}}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("invalid output self-test = %d %s, want 200", rec.Code, rec.Body.String())
			}
			var badOutResp appHandlerTestResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &badOutResp); err != nil {
				t.Fatalf("decode badOutResp: %v", err)
			}
			if badOutResp.State != AppRequestStateFailed || badOutResp.Error != "invalid_output" || !strings.Contains(badOutResp.Detail, "wrong") {
				t.Fatalf("badOutResp = %+v, want failed/invalid_output mentioning wrong", badOutResp)
			}
			if _, err := st.GetAppRequest(ctx, artID, invalidOutReqID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected invalid_output self-test row to be deleted, got err=%v", err)
			}

			// 7. Handler submits bounded cannot_answer error -> state=failed, error=cannot_answer.
			var cannotReqID string
			ah.onNotify = func(targetAgentID string) {
				go func() {
					claimed, err := st.ClaimNextAppRequest(ctx, targetAgentID, "run-1", "broker-1", AppRequestLeaseTTL, time.Now().UTC())
					if err != nil || claimed == nil {
						return
					}
					cannotReqID = claimed.ID
					getRec := httptest.NewRecorder()
					h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests/"+claimed.ID, nil))
					respRec := httptest.NewRecorder()
					h.ServeHTTP(respRec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests/"+claimed.ID+"/response",
						bytes.NewBufferString(`{"error":"cannot_answer"}`)))
				}()
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
				bytes.NewBufferString(`{"action":"toggle","input":{"q":"hello"}}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("cannot_answer self-test = %d %s, want 200", rec.Code, rec.Body.String())
			}
			var cannotResp appHandlerTestResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &cannotResp); err != nil {
				t.Fatalf("decode cannotResp: %v", err)
			}
			if cannotResp.State != AppRequestStateFailed || cannotResp.Error != AppErrorCannotAnswer {
				t.Fatalf("cannotResp = %+v, want failed/cannot_answer", cannotResp)
			}
			if _, err := st.GetAppRequest(ctx, artID, cannotReqID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected cannot_answer self-test row to be deleted, got err=%v", err)
			}

			// 8. Action literally named "test" can still be deleted via DELETE /app/handlers/test,
			// and afterward POST /app/handlers/test for "test" returns 404 handler_not_found.
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, RouteByID+artID+"/app/handlers/test", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("DELETE /app/handlers/test = %d %s, want 200", rec.Code, rec.Body.String())
			}
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
				bytes.NewBufferString(`{"action":"test","input":{"q":"hello"}}`)))
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "handler_not_found") {
				t.Fatalf("missing handler self-test = %d %s, want 404 handler_not_found", rec.Code, rec.Body.String())
			}
		})
	}
}

func createTestStatefulAppArtifact(t *testing.T, ctx context.Context, st Store, projectID, agentID, stateScope string) string {
	t.Helper()
	artID := uuid.NewString()
	verID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)

	manifestBytes, err := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"entry":         "index.html",
		"state": map[string]any{
			"scope": stateScope,
			"fields": map[string]any{
				"done": map[string]any{"type": "boolean"},
			},
		},
		"actions": []map[string]any{{
			"name":   "toggle",
			"label":  "Toggle",
			"mode":   "typed",
			"input":  map[string]any{"q": map[string]any{"type": "string", "maxLength": 100}},
			"output": map[string]any{"ok": map[string]any{"type": "boolean"}},
		}},
	})
	if err != nil {
		t.Fatalf("marshal stateful manifest: %v", err)
	}
	_, digest, contractJSON, err := ParseAndValidateAppManifest(manifestBytes, "index.html")
	if err != nil {
		t.Fatalf("ParseAndValidateAppManifest: %v", err)
	}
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
		Title:     "Stateful Exec App",
		OwnerKind: PrincipalKindAgent,
		OwnerRef:  agentID,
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
	claim, err := st.ClaimFinalize(ctx, artID, v.Seq, now.Add(-time.Minute))
	if err != nil {
		t.Fatalf("ClaimFinalize: %v", err)
	}
	if _, _, err := st.FinalizeVersionWithApp(ctx, artID, v.Seq, claim, nil, 0, &AppVersionDecl{
		ProjectID:      projectID,
		OwnerAgentID:   agentID,
		ManifestDigest: digest,
		ContractJSON:   contractJSON,
	}); err != nil {
		t.Fatalf("FinalizeVersionWithApp: %v", err)
	}
	return artID
}

func TestAppHandlers_SelfTest_StateNotPersisted(t *testing.T) {
	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			for _, scope := range []string{AppStateScopeShared, AppStateScopeViewer} {
				t.Run(scope, func(t *testing.T) {
					ctx := context.Background()
					db, _ := tb.open(t)
					st := NewStore(db, tb.driver)
					if err := st.Init(ctx); err != nil {
						t.Fatalf("Init: %v", err)
					}

					artID := createTestStatefulAppArtifact(t, ctx, st, "proj-1", "agent-owner", scope)

					host := &appTestHost{
						kind: PrincipalKindAgent,
						ref:  "agent-owner",
						home: "proj-1",
						perms: map[string]bool{
							PermissionRead:       true,
							PermissionAppPublish: true,
							PermissionAppRespond: true,
							PermissionAppInvoke:  true,
						},
					}
					local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
					if err != nil {
						t.Fatalf("storage.NewLocal: %v", err)
					}
					svc := NewService(host)
					svc.SetStore(st)
					svc.SetBlobStorage(local, "hub-1")
					appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
						sum := sha256.Sum256(append([]byte("app:"), s...))
						return sum[:]
					})
					ring := keyring.Legacy("super-secret-ring-material-32bytes").Signing()
					ah := &selfTestAppHost{
						stubExecAppHost: stubExecAppHost{
							stubAppHost: stubAppHost{
								enabled:         true,
								keys:            AppBindingKeys{Ring: ring, Purpose: appPurpose},
								deferredAllowed: true,
							},
						},
					}
					svc.SetAppHost(ah)
					h := svc.Handler()

					if scope == AppStateScopeShared {
						if _, err := st.PutSharedAppState(ctx, artID, "agent-owner", "proj-1", map[string]any{"done": false}, time.Now().UTC()); err != nil {
							t.Fatalf("seed shared state: %v", err)
						}
					}

					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+artID+"/app/handlers",
						bytes.NewBufferString(`{"action":"toggle","argv":["/home/scion/handlers/todo.sh"],"workdir":"~","timeoutS":10}`)))
					if rec.Code != http.StatusOK {
						t.Fatalf("PUT handler = %d %s, want 200", rec.Code, rec.Body.String())
					}

					// 1. Valid state is schema-validated, self-test completes, and Hub app state is NOT modified.
					var reqID string
					ah.onNotify = func(targetAgentID string) {
						go func() {
							claimed, err := st.ClaimNextAppRequest(ctx, targetAgentID, "run-1", "broker-1", AppRequestLeaseTTL, time.Now().UTC())
							if err != nil || claimed == nil {
								return
							}
							reqID = claimed.ID
							getRec := httptest.NewRecorder()
							h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests/"+claimed.ID, nil))
							respRec := httptest.NewRecorder()
							h.ServeHTTP(respRec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests/"+claimed.ID+"/response",
								bytes.NewBufferString(`{"result":{"ok":true},"state":{"done":true}}`)))
						}()
					}
					rec = httptest.NewRecorder()
					h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
						bytes.NewBufferString(`{"action":"toggle","input":{"q":"hello"}}`)))
					if rec.Code != http.StatusOK {
						t.Fatalf("stateful self-test = %d %s, want 200", rec.Code, rec.Body.String())
					}
					var resp appHandlerTestResponse
					if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
						t.Fatalf("decode resp: %v", err)
					}
					if resp.State != AppRequestStateCompleted || string(resp.Result) != `{"ok":true}` {
						t.Fatalf("resp = %+v, want completed with {\"ok\":true}", resp)
					}
					if _, err := st.GetAppRequest(ctx, artID, reqID); !errors.Is(err, ErrNotFound) {
						t.Fatalf("expected self-test request row deleted, got err=%v", err)
					}
					if scope == AppStateScopeShared {
						curState, err := st.GetAppState(ctx, artID, "")
						if err != nil {
							t.Fatalf("GetAppState shared: %v", err)
						}
						if curState.StateJSON != `{"done":false}` || curState.Revision != 1 {
							t.Fatalf("shared state mutated by self-test: state=%s rev=%d, want {\"done\":false} rev=1", curState.StateJSON, curState.Revision)
						}
					} else {
						if _, err := st.GetAppState(ctx, artID, AppSelfTestViewerPrefix+"agent-owner"); !errors.Is(err, ErrNotFound) {
							t.Fatalf("expected no viewer-scoped self-test state row, got err=%v", err)
						}
					}

					// 2. Invalid state still fails schema validation and surfaces invalid_state.
					ah.onNotify = func(targetAgentID string) {
						go func() {
							claimed, err := st.ClaimNextAppRequest(ctx, targetAgentID, "run-1", "broker-1", AppRequestLeaseTTL, time.Now().UTC())
							if err != nil || claimed == nil {
								return
							}
							getRec := httptest.NewRecorder()
							h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, RouteByID+artID+"/app/requests/"+claimed.ID, nil))
							respRec := httptest.NewRecorder()
							h.ServeHTTP(respRec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/requests/"+claimed.ID+"/response",
								bytes.NewBufferString(`{"result":{"ok":true},"state":{"done":"not-a-bool"}}`)))
							_, _ = st.FailOrCancelAppRequest(ctx, claimed.ID, 0, AppRequestStateFailed, AppErrorCannotAnswer, time.Now().UTC())
							svc.NotifyAppRequestChanged(claimed.ID)
						}()
					}
					rec = httptest.NewRecorder()
					h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
						bytes.NewBufferString(`{"action":"toggle","input":{"q":"hello"}}`)))
					if rec.Code != http.StatusOK {
						t.Fatalf("invalid state self-test = %d %s, want 200", rec.Code, rec.Body.String())
					}
					var badStateResp appHandlerTestResponse
					if err := json.Unmarshal(rec.Body.Bytes(), &badStateResp); err != nil {
						t.Fatalf("decode badStateResp: %v", err)
					}
					if badStateResp.State != AppRequestStateFailed || badStateResp.Error != "invalid_state" || !strings.Contains(badStateResp.Detail, "done") {
						t.Fatalf("badStateResp = %+v, want failed/invalid_state mentioning done", badStateResp)
					}
				})
			}
		})
	}
}

func TestAppHandlers_SelfTest_TimeoutAndCancelCleanup(t *testing.T) {
	origGrace := appSelfTestWaitGrace
	origPoll := appSelfTestPollInterval
	appSelfTestWaitGrace = -950 * time.Millisecond // with timeoutS=1 -> 50ms total wait
	appSelfTestPollInterval = 10 * time.Millisecond
	defer func() {
		appSelfTestWaitGrace = origGrace
		appSelfTestPollInterval = origPoll
	}()

	for _, tb := range testBackends() {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			db, _ := tb.open(t)
			st := NewStore(db, tb.driver)
			if err := st.Init(ctx); err != nil {
				t.Fatalf("Init: %v", err)
			}

			artID, _, _ := createTestAppArtifactWithActions(t, ctx, st, "proj-1", "agent-owner", []string{"toggle"})
			host := &appTestHost{
				kind: PrincipalKindAgent,
				ref:  "agent-owner",
				home: "proj-1",
				perms: map[string]bool{
					PermissionRead:       true,
					PermissionAppPublish: true,
					PermissionAppRespond: true,
					PermissionAppInvoke:  true,
				},
			}
			local, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, Bucket: "b", LocalPath: t.TempDir()})
			if err != nil {
				t.Fatalf("storage.NewLocal: %v", err)
			}
			svc := NewService(host)
			svc.SetStore(st)
			svc.SetBlobStorage(local, "hub-1")
			appPurpose := keyring.NewPurpose("artifact_app_binding_signing_key", func(s []byte) []byte {
				sum := sha256.Sum256(append([]byte("app:"), s...))
				return sum[:]
			})
			ring := keyring.Legacy("super-secret-ring-material-32bytes").Signing()
			ah := &selfTestAppHost{
				stubExecAppHost: stubExecAppHost{
					stubAppHost: stubAppHost{
						enabled:         true,
						keys:            AppBindingKeys{Ring: ring, Purpose: appPurpose},
						deferredAllowed: true,
					},
				},
			}
			svc.SetAppHost(ah)
			h := svc.Handler()

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, RouteByID+artID+"/app/handlers",
				bytes.NewBufferString(`{"action":"toggle","argv":["/home/scion/handlers/todo.sh"],"workdir":"~","timeoutS":1}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("PUT handler = %d %s, want 200", rec.Code, rec.Body.String())
			}

			// 1. Timeout path: handler never responds -> returns state=expired and deletes row.
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
				bytes.NewBufferString(`{"action":"toggle","input":{"q":"hello"}}`)))
			if rec.Code != http.StatusOK {
				t.Fatalf("timeout self-test = %d %s, want 200", rec.Code, rec.Body.String())
			}
			var expResp appHandlerTestResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &expResp); err != nil {
				t.Fatalf("decode expResp: %v", err)
			}
			if expResp.State != AppRequestStateExpired || expResp.Error != AppErrorExpired {
				t.Fatalf("expResp = %+v, want expired/expired", expResp)
			}
			if _, err := st.GetAppRequest(ctx, artID, expResp.RequestID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expected timed-out self-test row deleted, got err=%v", err)
			}

			// 2. Context cancellation path: caller cancels mid-wait -> row is deleted.
			appSelfTestWaitGrace = 5 * time.Second
			reqCtx, cancel := context.WithCancel(ctx)
			var cancelReqID string
			ah.onNotify = func(targetAgentID string) {
				go func() {
					claimed, err := st.ClaimNextAppRequest(ctx, targetAgentID, "run-1", "broker-1", AppRequestLeaseTTL, time.Now().UTC())
					if err == nil && claimed != nil {
						cancelReqID = claimed.ID
					}
					cancel()
				}()
			}
			req := httptest.NewRequest(http.MethodPost, RouteByID+artID+"/app/handlers/test",
				bytes.NewBufferString(`{"action":"toggle","input":{"q":"hello"}}`)).WithContext(reqCtx)
			rec = httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if cancelReqID != "" {
				if _, err := st.GetAppRequest(ctx, artID, cancelReqID); !errors.Is(err, ErrNotFound) {
					t.Fatalf("expected canceled self-test row deleted, got err=%v", err)
				}
			}
		})
	}
}
