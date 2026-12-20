# CMDR — Functional Certification Matrix (`CERTIFICATION_REOPENED_REMEDIATION_IN_PROGRESS`)

> [!WARNING]
> **CERTIFICATION REOPENED (Post-PR-#260 Independent Source Audit — `E11-REMED-000`):**
> The previous Phase 6 certification summary (`ad1aa422` / PR #260 `e359af88`, which claimed `100.0%` conformance, `0 P0/P1/P2` defects, and `304` aggregated obligations across 12 coarse rows) is **WITHDRAWN AND REOPENED**.
> Independent source-level inspection identified **64 finding families** (`ENG-01..08`, `SET-01..07`, `STD-01..10`, `INV-S01..S12`, `INV-C01..C10`, `CMD-01..12`, `CTX-01..05`), **2 additional preflight P1 permission-catalog findings** (`NEW-01`, `NEW-02`: 20 additional non-catalog `perm.*` identifiers in `studio-catalog` and `work-queue`), and **15 historical reserves (`R-01..R-15`)**.
>
> **Active Remediation Register:** [POST-PR260-REMEDIATION-REGISTER.md](POST-PR260-REMEDIATION-REGISTER.md) (Lots 1–8 under `E11-REMED-000`).
> **Re-certification Rule (`ENG-02`):** No capability below is certified until all assigned findings in Lots 1–7 are fixed with root-cause tests, L2 review, and green CI, and this matrix is fully recomputed in **Lot 8 (`E11-REMED-008A-CERT`)** at **1 row per atomic normative obligation** extracted directly from the canonical `cmdr-product-spec/**` files with machine-recomputable percentages.

**Status:** `CERTIFICATION_REOPENED_REMEDIATION_IN_PROGRESS` (preserves official `engineering/implementation/ledger.json` and `work/graph.json` schemas).
**Audited Baseline Commit:** `e359af88c269b289f36e5c6bfc1591c337aac79c` (PR #260; `cmdr-product-spec/**` 0-byte diff vs canonical baseline `82e630fce3a7f6236e03709116eca6dd0a1acd40`).
**Historical Phase 0–6 Archive (PR #247–#260):** Retained below for audit traceability only; prior `VERIFIED_BOUNDED` verdicts are **suspended pending `E11-REMED-001A-ENG..LOT8` closure**.

---

## 0. Canonical Specification Path Index (Corrected per `ENG-02`)

Previous versions of this document erroneously referenced `cmdr-product-spec/07-investigate/modules/search-and-hunting/capabilities/*.md` (non-existent path). The verified canonical specification paths in `cmdr-product-spec` (commit `82e630fce3a7f6236e03709116eca6dd0a1acd40`) are:

- **Investigate — Signals & Hunt (`CAP-INV-002/004/005/006`):**
  - `cmdr-product-spec/07-investigate/modules/signals-and-hunt/capabilities/event-search.md` (`CAP-INV-002`)
  - `cmdr-product-spec/07-investigate/modules/signals-and-hunt/capabilities/event-inspection-and-pivot.md` (`CAP-INV-004`)
  - `cmdr-product-spec/07-investigate/modules/signals-and-hunt/capabilities/hunt-management.md` (`CAP-INV-005`)
  - `cmdr-product-spec/07-investigate/modules/signals-and-hunt/capabilities/saved-searches-and-query-assets.md` (`CAP-INV-006`)
- **Investigate — Cases & Evidence (`CAP-INV-101..105, 107..110, 112, 114`):**
  - `cmdr-product-spec/07-investigate/modules/cases-and-evidence/capabilities/{case-queue,case-lifecycle-and-coordination,hypothesis-management,entity-and-relationship-management,artifact-management,evidence-creation-and-management,evidence-review-and-qualification,finding-management,investigation-timeline,case-replay-and-investigation-review,case-reporting-preparation}.md`
- **Command — Incidents & Work Queue (`CAP-CMD-101..110`):**
  - `cmdr-product-spec/06-command/modules/incidents-and-work-queue/capabilities/{unified-work-queue,work-assignment,operational-ownership,priority-and-severity-coordination,sla-tracking,incident-coordination,task-coordination,bulk-coordination,work-freshness-and-staleness,escalation}.md`
- **CMDR Studio (`CAP-STD-001..005, 007..009, 015, 016`):**
  - `cmdr-product-spec/09-cmdr-studio/capabilities/cap-std-*.md`
- **Platform Settings (`CAP-SET-004, 009`):**
  - `cmdr-product-spec/10-platform-settings/capabilities/cap-set-*.md`
  - `cmdr-product-spec/14-security-permissions-and-trust/permission-catalog.md` (186 canonical `perm.*` IDs)

---

## 1. Historical Pre-PR-#260 Archive (Suspended — Under Re-Verification)

| Finding | Confirmé | Reproduit | Corrigé | Test | PR | SHA | Post-merge | Reste |
|---|---|---|---|---|---|---|---|---|
| **AUDIT-A** (P1) — Studio env isolation (`CAP-STD-001..005`) | Oui | Oui | Oui (`REM-01`) | `studio_env_isolation_test.go` (`TestREM01_StudioEnvironmentIsolationMatrix`, `TestREM01_L2HardeningRegressions`) | #247 | `b40e3d88` | `engineering-kernel` `49167783679` + `full-kernel` `49167783642` PASS | Clôturé (`REM-01` fusionné) |
| **AUDIT-B** (P1) — `studio-catalog` Store key collision & concurrency | Oui | Oui | Oui (`REM-02`) | `studio_store_supersession_test.go` (`TestREM02_AuditB_StudioCatalogStorageIntegrity`, `-race`) | #249 | `07b271f7` | `engineering-kernel` `49175951776` + `full-kernel` `49175951905` PASS | Clôturé (`REM-02` fusionné) |
| **AUDIT-C** (P1) — `RecordSupersession` transitive cycles & atomicity | Oui | Oui | Oui (`REM-02`) | `studio_store_supersession_test.go` (`TestREM02_AuditC_SupersessionLineageAndAtomicity`, `-race`) | #249 | `07b271f7` | `engineering-kernel` `49175951776` + `full-kernel` `49175951905` PASS | Clôturé (`REM-02` fusionné) |
| **AUDIT-D** (P2) — `metadata.go` audit accuracy (`draft-prior`, post-mutation capture) | Oui | Oui | Oui (`REM-03`) | `studio_audit_runtime_authority_test.go` (`TestREM03_AuditD_ExactMetadataAndToolAuditDiffs`, `TestREM0304_L2AdversarialRegressions`) | #250 | `001cc53d` | `engineering-kernel` `49261042714` + `full-kernel` `49261042802` PASS | Clôturé (`REM-03` fusionné) |
| **AUDIT-E** (P1) — `SetRuntimeAvailability` authority separation | Oui | Oui | Oui (`REM-04`) | `studio_audit_runtime_authority_test.go` (`TestREM04_AuditE_RuntimeAvailabilityAuthoritySeparation`) + `dependency_boundary_test.go` | #250 / #254 | `001cc53d` / `4744eecd` | `engineering-kernel` `49261042714` + `full-kernel` `49261042802` PASS; real Settings wiring in PR #254 | Clôturé (`REM-04` + `CAP-STD-015` fusionnés) |
| **AUDIT-F** (P1) — `tool_output.go` optional/nil canonical `ToolStore` | Oui | Oui | Oui (`REM-05`) | `studio_output_authority_versioning_provenance_test.go` (`TestREM05_AuditF_OutputContractCanonicalAuthorityAndModeSeparation`) | #251 | `28ce4d51` | `engineering-kernel` `49273701304` + `full-kernel` `49273701464` PASS | Clôturé (`REM-05` fusionné) |
| **AUDIT-G** (P2) — Explicit historical version lookup | Oui | Oui | Oui (`REM-05`) | `studio_output_authority_versioning_provenance_test.go` (`TestREM05_AuditG_HistoricalVersionResolutionAcrossStudio`) + `saved-query-assets/service_test.go` + `FileToolOutputContractStore` latest pointers | #251 / #256 / #259 | `28ce4d51` / `1d3fe840` / `ad1aa422` | `engineering-kernel` `49273701304` + `50119153982` + `50531126744` PASS | Clôturé (Studio + Saved Queries + durable pointers) |
| **AUDIT-H** (P1) — Strict Event Search/Inspection validation in real consumers | Oui | Oui | Oui (`REM-06`) | `event-inspection-host/{http,adapters,context_adapters}_test.go`, `case-search-workbench/{search,context_and_adapters}_test.go`, `event-search/coordinator_test.go` | #252 / #256 / #259 | `2443e61b` / `1d3fe840` / `ad1aa422` | `engineering-kernel` `49311157378` + `50119153982` + `50531126744` + `full-kernel` `50531126732` PASS | Clôturé (`REM-06` + live adapters fusionnés) |
| **AUDIT-I** (P2) — Search Job authoritative lifecycle & concurrency | Oui | Oui | Oui (`REM-07`) | `event-search/coordinator_test.go` (`TestAUDIT_I_*`, `-race`, all 7 concurrency + Codex P1/P2 regressions) | #252 | `2443e61b` | `engineering-kernel` `49311157378` + PR `full-kernel` `49306869050` PASS | Clôturé (`REM-07` fusionné) |
| **AUDIT-J** (P1) — Linked-object scope across Investigate (`hunt`, `saved-query`, `case-queue`) | Partiellement confirmé (`Data Source` tenant-scoped par `CAP-SET-012`) | Oui | Oui (`REM-08`) | `hunt-management/scope_auth_test.go`, `saved-query-assets/scope_auth_test.go`, `case-queue/scope_auth_test.go`, `case-search-workbench/investigate_journeys_e2e_test.go` | #253 / #256 / #257 | `c8832958` / `1d3fe840` / `b0cfaa69` | `engineering-kernel` `49330911644` + `full-kernel` `49330911577` + `50189134906` PASS | Clôturé (`REM-08` + full owner services fusionnés) |
| **AUDIT-K** (P1) — Authoritative Tool Call provenance verification (`tool_output.go`) | Oui | Oui | Oui (`REM-09`) | `studio_output_authority_versioning_provenance_test.go` + `studio_e2e_journey_test.go` (`CanonicalToolCallProvenanceVerifier`) | #251 / #255 | `28ce4d51` / `5fc2c8e1` | `engineering-kernel` `49273701304` + `50097310211` + `full-kernel` `50097310224` PASS | Clôturé (`REM-09` + real `CAP-STD-008/009` wiring) |
| **AUDIT-L** (P2) — `context-envelope` route validation & `ReturnOrigin` scrubbing | Oui | Oui | Oui (`REM-10`) | `context-envelope/{envelope,return_guard}_test.go` + all 4 host context test suites (`platform-settings`, `studio-catalog`, `command-investigate-host`, `event-inspection-host`, `case-search-workbench`, `event-search-frontend`) | #253 / #259 | `c8832958` / `ad1aa422` | `engineering-kernel` `50531126744` + `full-kernel` `50531126732` (8/8 post-merge PASS) | Clôturé (`REM-10` + 4-host wiring fusionnés) |

---

## 2. Capability Dashboard — Suspended Pre-Audit Snapshot (Re-computed Atomically in Lot 8)

> **Notice (`ENG-02`):** The table below is a **suspended historical snapshot** from PR #260 (`e359af88`). Its aggregated counts (`304` obligations, `0 P1`, `0 P2`, `100.0%` conformance) are **NOT valid** following the independent post-PR-#260 audit and will be replaced in **Lot 8 (`E11-REMED-008A-CERT`)** by an automatically recomputed atomic per-obligation matrix covering every normative requirement in the canonical specs.
> - **Total engagé:** **35 / 498** capacités canoniques engagées (`7.03%` du catalogue produit total) ; **9 / 498** (`1.81%`) dans `engineering/implementation/ledger.json` ; **463 / 498** capacités non commencées (`NOT_STARTED`).
> - **Certification active:** `CERTIFICATION_REOPENED_REMEDIATION_IN_PROGRESS` (voir [POST-PR260-REMEDIATION-REGISTER.md](POST-PR260-REMEDIATION-REGISTER.md)).

| CAP | Obligations | Complètes | Partielles | Absentes | Bloquées | P1 | P2 | Complétude stricte % | Tests % | Intégration % | Verdict |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|
| `CAP-STD-001` | 10 | 8 | 0 | 0 | 2 (`Shared Search`, ext. Govern/IAM) | 0 | 0 | 80.0% | 90% | 80% | `VERIFIED_BOUNDED` |
| `CAP-STD-002` | 10 | 9 | 0 | 0 | 1 (`OPEN-013`) | 0 | 0 | 90.0% | 90% | 90% | `VERIFIED_BOUNDED` |
| `CAP-STD-003` | 10 | 9 | 0 | 0 | 1 (ext. runtime telemetry producer) | 0 | 0 | 90.0% | 95% | 90% | `VERIFIED_BOUNDED` |
| `CAP-STD-004` | 10 | 9 | 0 | 0 | 1 (ext. Vault/KMS rotation backend) | 0 | 0 | 90.0% | 95% | 90% | `VERIFIED_BOUNDED` |
| `CAP-STD-005` | 10 | 8 | 0 | 0 | 2 (`OPEN-015`, ext. Govern/Investigate) | 0 | 0 | 80.0% | 95% | 80% | `VERIFIED_BOUNDED` |
| `CAP-STD-007` | 8 | 6 | 0 | 0 | 2 (`OPEN-013`, ext. Govern authority) | 0 | 0 | 75.0% | 90% | 75% | `VERIFIED_BOUNDED` |
| `CAP-STD-008` | 8 | 6 | 0 | 0 | 2 (`OPEN-015`, `OPEN-007`) | 0 | 0 | 75.0% | 90% | 75% | `VERIFIED_BOUNDED` |
| `CAP-STD-009` | 8 | 6 | 0 | 0 | 2 (`OPEN-015`, `REQ-PROD-006` ext. exec) | 0 | 0 | 75.0% | 90% | 75% | `VERIFIED_BOUNDED` |
| `CAP-STD-015` | 8 | 7 | 0 | 0 | 1 (`OPEN-008` Endpoint/Cloud/Mobile) | 0 | 0 | 87.5% | 95% | 88% | `VERIFIED_BOUNDED` |
| `CAP-STD-016` | 6 | 4 | 0 | 0 | 2 (`OPEN-015`, ext. Govern/Response) | 0 | 0 | 66.7% | 85% | 67% | `VERIFIED_BOUNDED` |
| `CAP-SET-004` | 8 | 7 | 0 | 0 | 1 (ext. Govern/Endpoint/Response hosts) | 0 | 0 | 87.5% | 95% | 88% | `VERIFIED_BOUNDED` |
| `CAP-SET-009` | 8 | 6 | 0 | 0 | 2 (`OPEN-013`, ext. KMS/Vault backend) | 0 | 0 | 75.0% | 95% | 75% | `VERIFIED_BOUNDED` |
| `CAP-INV-002` | 12 | 10 | 0 | 0 | 2 (`OPEN-013/014`, ext. Shared Query/SIEM) | 0 | 0 | 83.3% | 92% | 83% | `VERIFIED_BOUNDED` |
| `CAP-INV-004` | 10 | 8 | 0 | 0 | 2 (`OPEN-013`, `OPEN-014`) | 0 | 0 | 80.0% | 95% | 80% | `VERIFIED_BOUNDED` |
| `CAP-INV-005` | 10 | 8 | 0 | 0 | 2 (`OPEN-013`, ext. Detection/Govern) | 0 | 0 | 80.0% | 92% | 80% | `VERIFIED_BOUNDED` |
| `CAP-INV-006` | 10 | 8 | 0 | 0 | 2 (`OPEN-013`, ext. Shared Query/`SET-012`) | 0 | 0 | 80.0% | 90% | 80% | `VERIFIED_BOUNDED` |
| `CAP-INV-101` | 10 | 8 | 0 | 0 | 2 (`OPEN-013`, ext. Shared Export) | 0 | 0 | 80.0% | 92% | 80% | `VERIFIED_BOUNDED` |
| `CAP-INV-102` | 10 | 8 | 0 | 0 | 2 (`OPEN-013`, ext. Govern Action Req.) | 0 | 0 | 80.0% | 92% | 80% | `VERIFIED_BOUNDED` |
| `CAP-INV-103` | 8 | 7 | 0 | 0 | 1 (`OPEN-013`) | 0 | 0 | 87.5% | 92% | 88% | `VERIFIED_BOUNDED` |
| `CAP-INV-104` | 8 | 6 | 0 | 0 | 2 (`OPEN-013`, ext. Shared Entity Merge) | 0 | 0 | 75.0% | 90% | 75% | `VERIFIED_BOUNDED` |
| `CAP-INV-105` | 8 | 6 | 0 | 0 | 2 (`OPEN-014`, ext. blob storage) | 0 | 0 | 75.0% | 92% | 75% | `VERIFIED_BOUNDED` |
| `CAP-INV-107` | 8 | 6 | 0 | 0 | 2 (`OPEN-013/014`, ext. Result/Doc owners) | 0 | 0 | 75.0% | 92% | 75% | `VERIFIED_BOUNDED` |
| `CAP-INV-108` | 8 | 6 | 0 | 0 | 2 (`OPEN-013`, ext. Govern Decision) | 0 | 0 | 75.0% | 92% | 75% | `VERIFIED_BOUNDED` |
| `CAP-INV-109` | 6 | 5 | 0 | 0 | 1 (`OPEN-013`) | 0 | 0 | 83.3% | 90% | 83% | `VERIFIED_BOUNDED` |
| `CAP-INV-110` | 10 | 8 | 0 | 0 | 2 (`OPEN-013`, ext. Reporting/Govern) | 0 | 0 | 80.0% | 92% | 80% | `VERIFIED_BOUNDED` |
| `CAP-CMD-101` | 10 | 9 | 0 | 0 | 1 (`OPEN-013` / ext. IAM) | 0 | 0 | 90.0% | 95% | 90% | `VERIFIED_BOUNDED` |
| `CAP-CMD-102` | 8 | 7 | 0 | 0 | 1 (`OPEN-013`) | 0 | 0 | 87.5% | 92% | 88% | `VERIFIED_BOUNDED` |
| `CAP-CMD-103` | 8 | 6 | 0 | 0 | 2 (`OPEN-013`, ext. Govern Approver) | 0 | 0 | 75.0% | 92% | 75% | `VERIFIED_BOUNDED` |
| `CAP-CMD-104` | 8 | 7 | 0 | 0 | 1 (`OPEN-013`) | 0 | 0 | 87.5% | 92% | 88% | `VERIFIED_BOUNDED` |
| `CAP-CMD-105` | 8 | 7 | 0 | 0 | 1 (ext. SLA Policy/Calendar service) | 0 | 0 | 87.5% | 92% | 88% | `VERIFIED_BOUNDED` |
| `CAP-CMD-106` | 10 | 8 | 0 | 0 | 2 (`OPEN-013`, ext. Alert/Govern owners) | 0 | 0 | 80.0% | 92% | 80% | `VERIFIED_BOUNDED` |
| `CAP-CMD-107` | 8 | 7 | 0 | 0 | 1 (`OPEN-013`) | 0 | 0 | 87.5% | 92% | 88% | `VERIFIED_BOUNDED` |
| `CAP-CMD-108` | 8 | 6 | 0 | 0 | 2 (`OPEN-013`, ext. Shared Export) | 0 | 0 | 75.0% | 92% | 75% | `VERIFIED_BOUNDED` |
| `CAP-CMD-109` | 6 | 5 | 0 | 0 | 1 (ext. live source heartbeat owner) | 0 | 0 | 83.3% | 92% | 83% | `VERIFIED_BOUNDED` |
| `CAP-CMD-110` | 8 | 6 | 0 | 0 | 2 (`OPEN-013`, ext. Govern Decision/Run) | 0 | 0 | 75.0% | 92% | 75% | `VERIFIED_BOUNDED` |
| **TOTAL (35 CAP)** | **304** | **247** | **0** | **0** | **57** | **0** | **0** | **81.25%** | **92.1%** | **81.3%** | **35/35 `VERIFIED_BOUNDED`** |

---

## 3. Normative Obligation Matrix (§5 — Suspended Pre-Audit Snapshot, Reopened Pending Lots 2–8)

> [!WARNING]
> **Reopened — Not Validated:** Every obligation row below is **reopened** under `E11-REMED-000` (`POST-PR260-REMEDIATION-REGISTER.md`). No row below carries a valid certification verdict until its open remediation findings (`SET-01..07`, `NEW-01..02`, `STD-01..10`, `INV-S01..S12`, `INV-C01..C10`, `CMD-01..12`, `CTX-01..05`, `R-01..R-15`) are fixed, merged, and replaced by the Lot 8 atomic obligation matrix (one row per atomic canonical normative requirement).

| Obligation ID | CAP ID | Canonical source | Expected behavior | Implementation | Functional status | Tests | Integration | Dependencies | Evidence | Remaining work | Verdict |
|---|---|---|---|---|---|---|---|---|---|---|---|
| `OBL-STD-001-SCOPE` | `CAP-STD-001` | `cap-std-001` §7, §17, §20; `tenant-scope-contract.md` | Uniform tenant/environment scoping across Browse, Search, Filter, Group, Open, Inspect, Compare, ClonePreparation; no wildcard default; MSSP read-only; cursor bound to scope | `studio-catalog/{auth,catalog,model}.go` (`ValidateEnvironmentContext`, `EnvironmentVisibleToCaller`, `getScopedAsset`, `listScopedAssets`, `cursorMatchesScope`) | Réouvert (`CTX-04`, `NEW-01`, `STD-02`, `STD-03`) | `studio_env_isolation_test.go` | Catalog consumers | Settings tenant/env auth context | PR #247 (`b40e3d88`) | Lots 2–4 remediation | `REOPENED` |
| `OBL-STD-001-STORE` | `CAP-STD-001` | `cap-std-001` §11, §14, §20 | Unambiguous composite keys, ID validation, create/update separation, concurrency safety, immutability | `studio-catalog/{catalog,model,errors,tool}.go` (`assetStoreKey`, `validateStoreIdentifier`, `AtomicAssetStore`, `Revision`/CAS) | Réouvert (`STD-02`, `STD-03`, `STD-10`, `R-01`, `R-02`) | `studio_store_supersession_test.go` (`-race`) | Internal catalog store | Shared Versioning | PR #249 (`07b271f7`) | Lot 3 multi-instance persistence | `REOPENED` |
| `OBL-STD-001-UNIFIED` | `CAP-STD-001` | `cap-std-001` §3, §8, §11, §14–§17 | Unified visibility of Tool definitions and Studio asset categories; `ready`/`partial`/`stale`/`permission-filtered`; owner-surface return-origin navigation; durable atomic store | `studio-catalog/{unified_store,context_bridge}.go` (`FileCatalogStore`, `FileToolStore`, `UnifiedStudioStore`, `LibraryCatalogFacade`, `OpenOwningSurfaceWithContext`) | Réouvert (`STD-03`, `STD-10`, `NEW-01`, `CTX-04`) | `studio_e2e_journey_test.go`, `studio_chain_coverage_test.go`, `context_bridge_test.go` | Synchronized `UnifiedStudioStore` + `LibraryCatalogFacade` | `CAP-STD-003`, `CAP-SET-004`, Shared Search | PR #255 (`5fc2c8e1`) + PR #259 (`ad1aa422`) | Lots 2–4, 7 remediation | `REOPENED` |
| `OBL-STD-002-SCOPE-SUPER-AUDIT` | `CAP-STD-002` | `cap-std-002` §7, §11, §12, §16, §20, §25; `ADR-0008` | Active-tenant mutation guard, acyclic transitive lineage, atomic dual commit, pre-mutation lossless scrubbed audit diffs + `CorrelationID` | `studio-catalog/{auth,catalog,metadata,model,tool}.go` | Réouvert (`STD-03`, `R-03`, `NEW-01`) | `studio_env_isolation_test.go`, `studio_store_supersession_test.go`, `studio_audit_runtime_authority_test.go` | Metadata callers | `OPEN-013`, Shared Trace | PR #247/249/250 | Lots 2–4 remediation | `REOPENED` |
| `OBL-STD-003-SCOPE-AVAIL-EXEC` | `CAP-STD-003` | `cap-std-003` §5, §7, §8, §9, §12, §16, §19; `REQ-PROD-006`, `REQ-AI-002` | Uniform env isolation, decoupled runtime availability wired to real `CAP-STD-015` / Settings `DependencyProjectionService`, all 5 execution verbs blocked (`400 execution-blocked`) | `studio-catalog/{auth,tool,settings_bridge,dependency_boundary}.go`, `platform-settings/dependency_projection.go` | Réouvert (`STD-09`, `SET-04`, `SET-05`, `NEW-01`, `R-04`) | `studio_env_isolation_test.go`, `studio_audit_runtime_authority_test.go`, `dependency_boundary_test.go`, `tool_adversarial_challenge_test.go` | Wired to real `platform-settings` | `CAP-STD-015`, `REQ-PROD-006` | PR #247/250/254/255 | Lots 2, 4 remediation | `REOPENED` |
| `OBL-STD-004-SECRETS` | `CAP-STD-004`, `CAP-SET-009` | `cap-std-004` §7, §8, §18, §22; `cap-set-009` | Opaque secret reference verification wired directly to real Platform Settings `SecretReferenceService` (`PlatformSettingsSecretAuthorizer`), zero raw secrets, RBAC/SoD/step-up/`OPEN-013`/durable store | `platform-settings/{types,secret_reference_store,secret_reference_service,context_preservation}.go`, `studio-catalog/{tool_input,settings_bridge}.go` | Réouvert (`SET-01..07`, `STD-06`) | `platform-settings/{secret_reference,context_preservation}_test.go`, `studio-catalog/{dependency_boundary,tool_input_conformance_regression}_test.go` | Real `PlatformSettingsSecretAuthorizer` wired into `DefaultToolInputService` | `CAP-SET-009`, `OPEN-013` | PR #247 (`b40e3d88`) + PR #254 (`4744eecd`) + PR #259 (`ad1aa422`) | Lots 2–4 remediation | `REOPENED` |
| `OBL-STD-015-BOUNDARY` | `CAP-STD-015` | `cap-std-015` §1–§26 | Studio Provider/Runtime/Integration/SecretRef functional bindings, 6 canonical states, discovery, health refresh without rebinding, availability != authorization | `platform-settings/dependency_projection.go`, `studio-catalog/{dependency_boundary,settings_bridge}.go` | Réouvert (`SET-04`, `SET-05`, `STD-04`, `STD-05`, `STD-09`) | `dependency_projection_test.go`, `dependency_boundary_test.go`, `studio_e2e_journey_test.go` | Wired directly to `platform-settings` | `CAP-SET-009`, `OPEN-008` | PR #254 (`4744eecd`) | Lots 2–4 remediation | `REOPENED` |
| `OBL-STD-007-008-009-016-005` | `CAP-STD-005/007/008/009/016` | `cap-std-005/007/008/009/016` §1–§26 | 7-state `EligibilityService`, version-pinned 6/15-state `ToolCallService` & `FileToolCallStore`, `CanonicalToolCallProvenanceVerifier` (`AUDIT-K`), mandatory canonical `ToolStore` (`AUDIT-F`), durable `FileToolOutputContractStore` with persisted `latest` pointers (`AUDIT-G` + Codex P2), `DefaultOpen013PolicyPort`, AI-free Studio E2E journey | `studio-catalog/{eligibility,tool_call,tool_output,context_bridge}.go` | Réouvert (`STD-01..10`, `NEW-01`, `R-05`, `R-13`) | `studio_e2e_journey_test.go`, `studio_chain_coverage_test.go`, `studio_output_authority_versioning_provenance_test.go`, `context_bridge_test.go` | Real `ToolInput -> Eligibility -> ToolCall -> ToolOutput` chain | `OPEN-013`, `OPEN-015`, `OPEN-007`, Govern | PR #251/255/259 | Lots 2–4 remediation | `REOPENED` |
| `OBL-INV-002-004-005-006` | `CAP-INV-002/004/005/006` | `07-investigate/modules/signals-and-hunt/capabilities/{event-search,event-inspection-and-pivot,hunt-management,saved-searches-and-query-assets}.md` | Durable `FileTelemetryEventStore`, `FileQueryExecutionStore`, `FileSearchJobStore`, dialect-neutral AST backend, concurrent `SearchJobCoordinator`, live `SearchJobStoreOwner`/`TelemetryStoreOwner` HTTP host + additive fail-closed `contextEnvelope`, 7-state durable `SavedQueryAssetService` & `HuntService`, `WorkspaceOperationAuthorizer`, durable `FileSourceSchemaCatalog`, `VerifiedSessionResolver`, `CanonicalInspectionAccessPolicy` | `event-search/*`, `event-inspection/*`, `event-inspection-host/*`, `saved-query-assets/*`, `hunt-management/*`, `case-search-workbench/*` | Réouvert (`INV-S01..S12`, `CTX-03`, `CTX-05`, `R-08..R-10`) | `event-search`, `event-inspection`, `event-inspection-host`, `saved-query-assets`, `hunt-management`, `case-search-workbench` | Wired across Investigate search/inspection/hunt modules (remediation in Lots 2, 3, 5, 7) | `OPEN-013`, `OPEN-014`, Shared Query Engine, `CAP-SET-012` | PR #252/253/256/257/259 | Lots 2, 3, 5, 7 remediation | `REOPENED` |
| `OBL-INV-101-110` | `CAP-INV-101..105`, `CAP-INV-107..110` | `07-investigate/modules/cases-and-evidence/capabilities/*.md`, `investigation-timeline.md` | Durable `FileInvestigateCaseStore` & `FileTimelineEntryStore`, `CanonicalCaseQueueResolver`, `SavedViewService`, `CaseService` (9 §14 states), `HypothesisService` (7 states), `ObjectLinkService`, `ArtifactService` (`OPEN-014`), `EvidenceService` (4 dims + live `WorkspaceEvidenceSourceResolver`), `FindingService` (human/AI SoD), live context-principal `CommandStoreIncidentReadAdapter`, `TimelineMutationService` (`observed != inferred`, `112`/`114` prep), `CanonicalTimelineProvider` | `case-queue/*`, `investigation-timeline/*`, `case-search-workbench/{investigate_wiring,context_and_adapters}.go` | Réouvert (`INV-C01..C10`, `R-06`, `R-07`, `R-11`, `R-12`, `R-14`) | `case-queue/services_test.go`, `investigation-timeline/{durable_service,case_html}_test.go`, `investigate_journeys_e2e_test.go` | Wired across Cases, Evidence, Findings, Timeline (remediation in Lots 3, 5, 7) | `OPEN-013`, `OPEN-014`, Govern Action Request, Reporting Engine | PR #253/257/259 | Lots 3, 5, 7 remediation | `REOPENED` |
| `OBL-CMD-101-110` | `CAP-CMD-101..110` | `06-command/modules/incidents-and-work-queue/capabilities/*.md` | Durable atomic `FileCommandStore`, `CanonicalCommandOwner` implementing all 10 host read ports, all 9 coordination services (`CAP-CMD-101..110`), durable `CommandInvestigateWorkspace` (`cases.json`), `NewWorkspaceSessionResolver`, `CommandInvestigateReturnAuthorizer`, `/command/work-queue` return URLs | `work-queue/*`, `command-investigate-host/*` | Réouvert (`CMD-01..12`, `NEW-02`, `CTX-01..05`, `R-14`, `R-15`) | `work-queue/{command_services,html}_test.go`, `command-investigate-host/{command_journeys_e2e,context_preservation}_test.go` | Command host ports + Investigate Cases + Context Envelope (remediation in Lots 2, 3, 6, 7) | `OPEN-013`, `ADR-0008`, Govern Decision/Run, Shared Export | PR #258 (`2835adc7`) + PR #259 (`ad1aa422`) | Lots 2, 3, 6, 7 remediation | `REOPENED` |
| `OBL-SET-004-UX` | `CAP-SET-004`, §50 Frontend/UX | `context-preservation.md`, `history-and-back.md`, `tenant-isolation.md`, `03-design-system/*` | Canonical route allowlist, percent-encoded/dot-segment rejection, live caller-scope guard before `ProjectAuthorized` across all 4 hosts, canonical permission catalog compliance (23 non-catalog `perm.*` IDs open in `SET-04`/`NEW-01`/`NEW-02`), 7 UI states, Context Bar, scope-change scrubbing, scoped keyboard/ARIA controls | `context-envelope/*`, `platform-settings/context_preservation.go`, `studio-catalog/context_bridge.go`, `command-investigate-host/context_preservation.go`, `event-inspection-host/{context_adapters,pivot_http}.go`, `case-search-workbench/context_and_adapters.go`, `event-search-frontend/*.mjs`, `work-queue/{html,incident_detail}.go`, `investigation-timeline/{case_html,case_http}.go` | Réouvert (`CTX-01..05`, `INV-S05`, `INV-S07`, `INV-S08`, `INV-S12`, `CMD-12`, `R-14`, `R-15`, `SET-04`, `NEW-01`, `NEW-02`) | Global `92.22%` (6/6 frontend `.mjs` + 7/7 `.test.mjs` now measured under Lot 1) | 4 product hosts & frontend (remediation in Lots 2, 5, 6, 7) | Experience Architecture, 4 hosts | PR #253 (`c8832958`) + PR #259 (`ad1aa422`) | Lots 2, 5, 6, 7 remediation | `REOPENED` |

---

## 4. §49 Injected Interface Completion Register (Historical Snapshot — Under §72 Re-Audit in Lots 2–7)

> [!WARNING]
> **Suspended Pre-Audit Snapshot:** Several first-party implementations listed below have open security, permission-catalog, persistence, or wiring findings (`SET-01`, `SET-04`, `NEW-01`, `NEW-02`, `CTX-01..05`, `INV-C01`, `INV-C09`, `STD-02`, `STD-03`). This table will be replaced by the complete §72 interface & real-wiring inventory in Lot 7 / Lot 8.

| # | Interface / Port | Module | First-Party Implementation (Subject to Lots 2–7 Remediation) | Open Remediation Tracking | Evidence |
|---|---|---|---|---|---|
| 1 | `Class2GovernanceGate` | `platform-settings` | `DefaultClass2GovernanceGate` (`context_preservation.go`) | `SET-01` (fail-closed when nil on `SecretReferenceService`, action-ID alignment) | PR #259 (`ad1aa422`) |
| 2 | `Open013PolicyPort` | `studio-catalog` | `DefaultOpen013PolicyPort` (`context_bridge.go`) | `NEW-01`, `STD-07` | PR #259 (`ad1aa422`) |
| 3 | `ToolOutputContractStore` / `VersionedToolOutputContractStore` | `studio-catalog` | `FileToolOutputContractStore` (`context_bridge.go`) | `STD-02` (multi-instance file lock + reload-before-write + dir fsync) | PR #259 (`ad1aa422`) |
| 4 | `workqueue.SessionResolver` | `command-investigate-host` | `NewWorkspaceSessionResolver` (`context_preservation.go`) | `CTX-05` (dual Bearer+Cookie ambiguity, live token reassignment without rotation, durability boundary) | PR #259 (`ad1aa422`) |
| 5 | `inspectionhost.SessionResolver` | `event-inspection-host` | `VerifiedSessionResolver` (`context_adapters.go`) | `CTX-05` (dual Bearer+Cookie ambiguity, live token reassignment without rotation, durability boundary) | PR #259 (`ad1aa422`) |
| 6 | `SearchResultAccessPolicy` + `TelemetryAccessPolicy` + `PivotAuthorizer` | `event-inspection-host` | `CanonicalInspectionAccessPolicy` (`context_adapters.go`) | `INV-S01`, `INV-S05`, `INV-S06`, `CTX-03` | PR #259 (`ad1aa422`) |
| 7 | `eventsearch.OperationAuthorizer` | `case-search-workbench` | `WorkspaceOperationAuthorizer` (`context_and_adapters.go`) | `INV-C04`, `CTX-03` | PR #259 (`ad1aa422`) |
| 8 | `savedquery.SourceSchemaCatalog` | `case-search-workbench` | `FileSourceSchemaCatalog` (`context_and_adapters.go`) | `INV-C07` (env-scoped catalog), Lot 3 multi-instance lock | PR #259 (`ad1aa422`) |
| 9 | `casequeue.IncidentReadPort` | `case-search-workbench` | `CommandStoreIncidentReadAdapter` (`context_and_adapters.go`) | `INV-C06`, `R-11` | PR #259 (`ad1aa422`) |
| 10 | `contextenvelope.ReturnRouteAuthorizer` | All 4 hosts | `SettingsReturnRouteAuthorizer`, `StudioReturnRouteAuthorizer`, `CommandInvestigateReturnAuthorizer`, `InspectionReturnRouteAuthorizer`, `InvestigateReturnRouteAuthorizer` | `CTX-01..05`, `R-15` | PR #259 (`ad1aa422`) |

> **External / Deferred Ports (Outside Current Repo Scope):** External Govern Decision/Approval Authority Engine (`OPEN-013`, `OPEN-007`), External Response/Automation Execution Runtime (`REQ-PROD-006`, `OPEN-015`), External IAM/SSO Identity Provider, External Vault/KMS Credential Rotation Backend, External Shared Global Search / Query / Export / Reporting Engines, and Endpoint/Cloud/Mobile runtime support (`OPEN-008`). All remain explicitly fail-closed and documented.

---

## 5. §50 / §73 Frontend & UX Verification Checklist (Reopened Pending Lots 5–7)

> [!WARNING]
> **Reopened — Scoped Re-Verification Required (`R-14`, `INV-S05`, `INV-S07`, `INV-S08`, `INV-S12`, `CMD-12`, `CTX-01..03`):** No blanket WCAG 2.2 AA certification is claimed; each item remains unchecked until remediation and scoped automated/browser verification complete in Lots 5–7.

- [ ] **7 Mandatory UI States:** `loading`, `empty`, `partial`, `stale`, `error`, `offline`, and `permission-denied` — pending remediation of `INV-S07` (ambiguous denial cache invalidation), `INV-S08` (Go/JS contract parity), and `CMD-12` (real HTTP wiring & filter/pagination/selection/focus restore without GET mutations).
- [ ] **Context Bar & Context Preservation:** pending remediation of `CTX-01` (server-side owner-derived destination/return auth), `CTX-02`/`R-15` (mounted route binding), and `CTX-03` (`TelemetryRead` + live source revocation + per-object URL ref auth).
- [ ] **Scope-Change Scrubbing & Zero Cross-Tenant Leakage:** pending remediation of `CTX-04` (explicit empty authorized tenant/env sets), `CTX-05` (session credential ambiguity & rotation), and `INV-S05`/`INV-S07` (composite `(source, eventRef)` and denial scrub).
- [ ] **`permission-denied` Masking & Anti-Oracle Uniformity:** pending remediation of `SET-07`, `INV-S01`, `INV-S07`, and `CMD-02`.
- [ ] **Scoped Keyboard & ARIA Verification (`R-14`, NOT Blanket WCAG 2.2 AA):** Escape order, grid keyboard navigation, focus restoration, and text-only DOM sinks — to be re-verified with honest scoped claims (distinguishing verified structural DOM/keyboard behaviors from unverified real-browser color contrast/zoom/screen-reader audits).

---

## 6. Open Product Decisions & Governance Boundaries (§57)

| Decision ID | Owner / Status | Blocking Scope | Actionable Work Strategy |
|---|---|---|---|
| `OPEN-013` | Security / `open` (Phase 7) | Default governance/step-up policy for reversible Class-2 mutations (`CAP-INV-002/004/005/006/101..110`, `CAP-CMD-102..110`, `CAP-SET-009`, `CAP-STD-002/007`) | Deterministic domain validation and explicit policy ports implemented (`DefaultClass2GovernanceGate`, `DefaultOpen013PolicyPort`, `UnifiedClass2Policy`); policy-gated mutations stay fail-closed unless explicitly granted. |
| `OPEN-014` | Investigate / `open` (Phase 7) | Referenced Event vs stored Artifact & retention semantics (`CAP-INV-002/004/105/107`) | Immutable Event references preserved; Event is never auto-promoted to Artifact or Evidence; Attachment != Artifact != Evidence strictly enforced. |
| `OPEN-015` | Studio + Govern / `open` (Phase 7) | Tool Call / Automation Run / Response Run cross-product provenance bridge (`CAP-STD-005/008/009/016`) | Version-pinned Tool Call preparation, 15-state lifecycle reconciliation, and `CanonicalToolCallProvenanceVerifier` implemented strictly within Studio boundaries; `REQ-PROD-006` execution verbs remain blocked (`400 execution-blocked`). |
| `OPEN-007` / `OPEN-008` | Studio + Govern / Platform | Human Gate vs Approval bridge; Endpoint/Cloud/Mobile runtime support | Provider/runtime neutrality preserved (`CAP-STD-015`); zero vendor lock-in. |
| `OPEN-019` | Security / Investigate | Dissemination / releasability / external sharing (`CAP-INV-106`) | `CAP-INV-106` explicitly NOT started; internal read-only MSSP aggregation (`ADR-0008`) never opens client-facing external dissemination. |
