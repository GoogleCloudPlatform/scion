# Wave A A3-p2 Test Classification (`pkg/hub/authz*_test.go`)

Status: Committed in `A3-p2b` (`ptone/scion#10359`, part of `ptone/scion#4277`).

## Summary

This document classifies every `pkg/hub/authz*_test.go` file for the upcoming mechanical move (`A3-p4`: `pkg/hub` -> `pkg/hub/internal/authz` via `hack/pkgmove`) and post-`A3-p4` test waves (`t1..tN`), matching design §3.5 (`wavea-step4-a3-a4-design.md`).

### Class definitions (design §3.5)
- **I (internal-pure — moves in A3-p4):** Touches unexported authz symbols, needs no hub-owned type, `*Server`, or `testServer`. Uses real migrated SQLite stores (`hubtestutil.OpenMigratedTestStore`) and `newAuthzServiceWithSeams(..., noOpTestSeams(), ...)` (fail-closed no-op sentinels required because `newAuthzServiceWithSeams` panics on nil seams per `authz.go:548`) with no fake classifier, attestor, or hub identity types. Verified at **0 ERRORs** by `hack/pkgmove -dry-run` (without `-allow-field-export`).
- **E (exported-pure — moves after A3-p4 in waves `t1..tN`):** Uses only exported authz API (via aliases) and no hub-owned type, `*Server`, or `testServer`.
- **W (wiring — stays in `pkg/hub` permanently):** Needs a hub-owned type, `*Server`, `testServer`, `hubSeams()`, the real middleware, or is an AST/source-scanning guard over `pkg/hub`.
- **W->split:** Originally exercised both wiring/hub-typed paths and pure internal authz paths; split in `A3-p2b` into a Class-I `*_unit_test.go` file and a staying Class-W remainder.

### Counts
- **Total `pkg/hub/authz*_test.go` files:** 83 (80 `authz_*` + 3 `authzop_*` out-of-scope)
- **I (internal-pure):** 12
- **E (exported-pure):** 3
- **W (wiring):** 51
- **W (guard):** 5
- **W->split:** 9
- **Out of scope (`authzop`):** 3

### Non-`authz*_test.go` pure unit tests split to Class-I in `A3-p2b`
- `admin_delegation_adoption_test.go` -> `authz_adoption_details_test.go` (`TestUnrecordedHopAdoptableOnlyForAdoptedCeilingPermissions`, `TestDecisionAdoptionDetailsCause`)
- `rule_proposals_test.go` -> `authz_with_store_test.go` (`TestAuthzService_WithStorePreservesWiringAndFields`)
- `material_delivery_test.go` -> `authz_material_association_test.go` (`TestMaterialAssociation_FactDefensiveBranches`)
- `decisions_bell_preload_test.go` -> `authz_preload_unit_test.go` (`TestPreloadUserAuthzInputs_SkipsPartiallyPopulatedMemoEntry`)
- `test_admin_policy_test.go` -> `authz_test_admin_policy_unit_test.go` (`TestTestAdminPolicy_CageWithoutKindCache`)
- `delegation_ceiling_test.go` -> `authz_delegation_ceiling_cache_test.go` (`TestDelegationCeiling_RequestScopedCache`, `TestDelegationCeiling_EffectivePermissionsCacheNotAliased`)

## Exact A3-p4 `hack/pkgmove` File List (66 files: 54 non-test + 12 Class-I tests)

- **Non-test (54 files):** `ls pkg/hub/authz*.go | grep -v '_test\.go$' | grep -v '^pkg/hub/authzop_'`
- **Class-I test files (12 files):**
  1. `pkg/hub/authz_adoption_details_test.go`
  2. `pkg/hub/authz_agent_delegation_hooks_test.go`
  3. `pkg/hub/authz_with_store_test.go`
  4. `pkg/hub/authz_material_association_test.go`
  5. `pkg/hub/authz_preload_unit_test.go`
  6. `pkg/hub/authz_scope_prefilter_unit_test.go`
  7. `pkg/hub/authz_test_admin_policy_unit_test.go`
  8. `pkg/hub/authz_delegation_ceiling_cache_test.go`
  9. `pkg/hub/authz_delivery_corrupted_unit_test.go`
  10. `pkg/hub/authz_execution_project_resolver_unit_test.go`
  11. `pkg/hub/authz_relationship_stage_unit_test.go`
  12. `pkg/hub/authz_progeny_adapter_unit_test.go`

## A3-p4 Handoff Notes

1. **`userAccountActive` export:** `userAccountActive(*store.User) bool` is declared in `pkg/hub/authz_principal_status.go` (moved to `pkg/hub/internal/authz` at A3-p4) and called from staying `pkg/hub` code (e.g. `artifacts_host.go`). `hack/pkgmove` automatically exports it as `UserAccountActive` and aliases it in `pkg/hub` at A3-p4.
2. **`p2a-security-audit.md` item I2 (`setDelegatedListAdmission` / `delegatedListScope`):** `A3-p2b` does **not** export `setDelegatedListAdmission` or `delegatedListScope` (both remain unexported in `pkg/hub/authz_delegated_list_state.go`). At A3-p4, `hack/pkgmove` will export `SetDelegatedListAdmission` (called from staying `pkg/hub/agent_delegation_list.go`); A3-p4 MUST pin `SetDelegatedListAdmission` in `authzInternalSetters` (`pkg/hub/authz_internal_setters_guard_test.go`) to `pkg/hub/agent_delegation_list.go:(*Server).delegatedListScope` with a planted self-test in the same commit.

## Complete Classification Table

| File | Class | Notes |
|---|---|---|
| `authz_actor_status_view_helpers_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_adoption_details_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_agent_assign_baseline_test.go` | W | Uses `testServer` / hub fixtures (`newAgentBaselineFixture`); stays in `pkg/hub` |
| `authz_agent_baseline_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_agent_delegation_hooks_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_bearer_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_before_read_c2_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_before_read_c3_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_before_read_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_boundary_group_sa_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_boundary_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_broker_obo_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_bypass_agents_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_candelegate_dg1_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_candelegate_hub_delivery_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_candelegate_r4_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_candelegate_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_ceiling_project_access_test.go` | W->split | Split cached authority fault subtest -> `authz_delegation_ceiling_cache_test.go` (Class I); remainder stays in `pkg/hub` |
| `authz_ceiling_store_error_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_cross_member_attach_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_delegation_ceiling_cache_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_delegator_execution_admission_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_delivery_admission_test.go` | W->split | Split nil-evidence / wrong-bound subtests -> `authz_delivery_corrupted_unit_test.go` (Class I); remainder stays in `pkg/hub` |
| `authz_delivery_corrupted_unit_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_delivery_credential_test.go` | W->split | Split corrupted-credential subtests -> `authz_delivery_corrupted_unit_test.go` (Class I); stage-2 real-attestor check and remainder stay in `pkg/hub` |
| `authz_delivery_gate_test.go` | W->split | Split `TestDeliveryGate_Part2WrongBoundAgentDenied` -> `authz_delivery_corrupted_unit_test.go` (Class I); remainder stays in `pkg/hub` |
| `authz_delivery_held_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_effect_ceiling_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_execution_project_resolver_test.go` | W->split | Split `TestProvenanceRootSourceResolverInstalled` -> `authz_execution_project_resolver_unit_test.go` (Class I); remainder stays in `pkg/hub` |
| `authz_execution_project_resolver_unit_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_execution_project_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_explain_canonicalization_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_explain_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_fixtures_pure_test.go` | W | Shared hub-side authz test fixture (`hubSeams()`, `tid`, hub identities); stays in `pkg/hub` |
| `authz_gcp_service_account_use_chain_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_gcp_service_account_use_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_golden_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_helpers_test.go` | E (moved in A3-t1) | Exported-pure helper file; copied to `pkg/hub/internal/authz/authz_helpers_test.go` in `A3-t1`, retaining shared `testNow`/`closureOf` in `pkg/hub/authz_helpers_test.go` for staying hub tests (`authz_list_test.go`, `authz_test.go`) |
| `authz_hub_target_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_integration_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_internal_setters_guard_test.go` | W (guard) | AST / source-scanning guard over `pkg/hub`; stays in `pkg/hub` |
| `authz_list_test.go` | W | Uses hub-owned `agentIdentityWrapper`; stays in `pkg/hub` |
| `authz_material_association_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_no_hub_types_guard_test.go` | W (guard) | AST / source-scanning guard over `pkg/hub`; stays in `pkg/hub` |
| `authz_parent_ceiling_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_policy_determinism_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_preload_unit_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_progeny_adapter_unit_test.go` | I | Internal-pure `authz` unit test (`TestRegisterProgenyAdapter_BuiltinKindsRefused`, `TestRegisterProgenyAdapter_ExactPairs`; no hub types or fake seams); moves at A3-p4 |
| `authz_project_owner_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_provenance_root_test.go` | W (guard) | AST / source-scanning guard over `pkg/hub`; stays in `pkg/hub` |
| `authz_provenance_test.go` | E -> split (moved in A3-t1) | 18 pure provenance tests moved to `pkg/hub/internal/authz/authz_provenance_test.go` in `A3-t1`; 2 redaction tests (`TestRedactCrossPrincipalProvenance`, `TestRedactPathElement`) stay in `pkg/hub/authz_provenance_test.go` because they test unexported `audit_authz.go` helpers |
| `authz_relationship_characterization_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_relationship_policy_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_relationship_progeny_pairs_test.go` | W->split | Split `TestRegisterProgenyAdapter_ExactPairs` -> `authz_progeny_adapter_unit_test.go` (Class I); remainder uses `newGoldenFixture` / real `hubSeams()` and stays in `pkg/hub` |
| `authz_relationship_project_access_federated_test.go` | W | Uses `Server` / `testServer` / hub-owned federated identities; stays in `pkg/hub` |
| `authz_relationship_project_access_test.go` | W->split | Split `TestRelationshipProjectAccess_StagePlacement` -> `authz_relationship_stage_unit_test.go` (Class I); remainder stays in `pkg/hub` |
| `authz_relationship_rules_test.go` | W->split | Split `TestRegisterProgenyAdapter_BuiltinKindsRefused` -> `authz_progeny_adapter_unit_test.go` (Class I); remainder stays in `pkg/hub` |
| `authz_relationship_stage_unit_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_relationship_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_request_done_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_request_inputs_install_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_request_inputs_parity_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_request_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_resolution_error_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_scope_prefilter_test.go` | W->split | Split `TestBindingsForProject_SliceIsolationAndRace` -> `authz_scope_prefilter_unit_test.go` (Class I); remainder stays in `pkg/hub` |
| `authz_scope_prefilter_unit_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_scope_test.go` | E (moved in A3-t1) | Exported-pure (no hub-owned types, `*Server`, or `testServer`); moved to `pkg/hub/internal/authz/authz_scope_test.go` in `A3-t1` |
| `authz_seams_guard_test.go` | W (guard) | AST / source-scanning guard over `pkg/hub`; stays in `pkg/hub` |
| `authz_seams_wiring_sqlite_test.go` | W | Uses `Server` / `testServer` / `hubSeams()`; stays in `pkg/hub` |
| `authz_seams_wiring_test.go` | W | Uses `hubSeams()` / hub-owned identity types; stays in `pkg/hub` |
| `authz_self_scope_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_skill_progeny_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_sqlite_helpers_test.go` | W | Uses `Server` / `testServer`; stays in `pkg/hub` |
| `authz_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_test_admin_policy_unit_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authz_unrecorded_consumers_test.go` | W | Uses `Server` / `testServer` / HTTP middleware; stays in `pkg/hub` |
| `authz_view_as_member_clamp_paths_test.go` | W (guard) | AST / source-scanning guard over `pkg/hub`; stays in `pkg/hub` |
| `authz_walk_hop_ceiling_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_wiring_test.go` | W | Uses hub fixtures/identities/seams; stays in `pkg/hub` |
| `authz_with_store_test.go` | I | Internal-pure `authz` unit test (no hub types or fake seams); moves at A3-p4 |
| `authzop_catalog_method_inventory_test.go` | Out of scope (`authzop`) | Belongs to `pkg/hub/authzop` catalog/route suite; stays in `pkg/hub` |
| `authzop_catalog_routes_test.go` | Out of scope (`authzop`) | Belongs to `pkg/hub/authzop` catalog/route suite; stays in `pkg/hub` |
| `authzop_sqlite_helpers_test.go` | Out of scope (`authzop`) | Belongs to `pkg/hub/authzop` catalog/route suite; stays in `pkg/hub` |
