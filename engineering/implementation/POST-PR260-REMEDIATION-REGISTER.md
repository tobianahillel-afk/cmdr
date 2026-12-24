# CMDR — Post-PR-#260 Remediation & Recertification Register (`E11-REMED-000`)

**Audited Reference Baseline:** `e359af88c269b289f36e5c6bfc1591c337aac79c` (PR #260).
**Canonical Product Spec Baseline:** `82e630fce3a7f6236e03709116eca6dd0a1acd40` (`cmdr-product-spec/**`, 0-byte diff invariant).
**Certification State:** `CERTIFICATION_REOPENED_REMEDIATION_IN_PROGRESS` (until Lot 8 atomic recertification completes).

This register tracks all **64 independent audit finding families**, **2 newly discovered preflight P1 permission-catalog findings (`NEW-01`, `NEW-02`)**, and **15 historical reserves (`R-01..R-15`)** across Lots 1–8 (`E11-REMED-001A-ENG` through `E11-REMED-008A-CERT`).

---

## 1. Engineering Proof & Gate Findings (`ENG-01`..`ENG-08` — Lot 1)

| ID | Priority | Scope | Summary | Lot | Status |
|---|---|---|---|---|---|
| `ENG-01` | P1 | `tools/cmdr-dev/implementation_ledger.go`, `work/lots/*/HANDOFF.json` | Old attestations reused via `runtime_tree_digest` without commit/tree/run binding; historical handoffs mutated. | Lot 1 | `FIXED_AND_MERGED (PR #261 / 916baf5d)` |
| `ENG-02` | P1 | `engineering/implementation/FUNCTIONAL-CERTIFICATION-MATRIX.md` | Aggregated 12-row matrix claiming 304 obligations & 100% conformance; wrong Investigate canonical spec paths (`search-and-hunting`). | Lot 1 (reopen + fix paths) / Lot 8 (atomic matrix) | `PARTIAL_LOT1_MERGED_PENDING_LOT8 (PR #261 / 916baf5d)` |
| `ENG-03` | P1 | `tools/cmdr-dev/runtime_security_node.go` | Node negative tests only checked exit code 0; zero-match filters pass silently (reproduced independently). | Lot 1 | `FIXED_AND_MERGED (PR #261 / 916baf5d)` |
| `ENG-04` | P2 | `tools/cmdr-dev/security_tests.go`, `runtime_security_node.go` | Frontend coverage excluded `inspection.mjs`, `inspection-http.mjs`, and their test files with no fail-closed unmeasured-file discovery. | Lot 1 | `FIXED_AND_MERGED (PR #261 / 916baf5d)` |
| `ENG-05` | P1 | `tools/cmdr-dev/security_tests.go` | Overly permissive `.*` regexes and identical auth/tenant selectors across boundaries. | Lot 1 | `FIXED_AND_MERGED (PR #261 / 916baf5d)` |
| `ENG-06` | P2 | `engineering/state/current.json`, `work/graph.json`, `work/reconciliation/*` | Stale `current.json` (PR #241–#245 / `CAP-STD-015`), missing PR #260 and active remediation lots. | Lot 1 | `FIXED_AND_MERGED (PR #261 / 916baf5d)` |
| `ENG-07` | P2 | `studio_catalog_performance.go`, `performance_benchmark.go`, `performance-registry.json` | Studio browse benchmark only seeded 25 same-scope assets with `Limit: 25` (no pagination/filtering); `p95` computed over batch means without honest distinction. | Lot 1 | `FIXED_AND_MERGED (PR #261 / 916baf5d)` |
| `ENG-08` | P2 | `performance_benchmark.go`, `performance_registry.go`, `deep_performance.go` | Cross-boundary dependency changes (`event-search`, `case-queue`, `investigation-timeline`, etc.) did not trigger dependent benchmarks (`case-search-workbench`, hosts, Studio). | Lot 1 | `FIXED_AND_MERGED (PR #261 / 916baf5d)` |

## 2. Preflight-Discovered Findings (`NEW-01`..`NEW-02` — Lot 2)

| ID | Priority | Scope | Summary | Lot | Status |
|---|---|---|---|---|---|
| `NEW-01` | P1 | `product-runtime/studio-catalog/auth.go` | 15 non-canonical `perm.*` identifiers absent from `permission-catalog.md` and `cmdr-product-spec/**` (`perm.studio.{runtime-health.report,tool.invoke,tool.sensitive-invoke,tool-call.*,version.*}`, `perm.cmdr-studio.{artifact.manage,runtime-health.report,tool.invoke,tool.sensitive-invoke,tool-call.*}`). | Lot 2 | `FIXED_AND_MERGED (PR #262 / e72b7a65)` |
| `NEW-02` | P1 | `product-runtime/work-queue/command_store.go` | 5 non-canonical `perm.*` identifiers absent from `permission-catalog.md` and `cmdr-product-spec/**` (`perm.command.sla.{read,manage}`, `perm.shared-capabilities.ownership.{read,manage}`, `perm.shared-capabilities.export.create`). | Lot 2 | `FIXED_AND_MERGED (PR #262 / e72b7a65)` |

## 3. Platform Settings Findings (`SET-01`..`SET-07` — Lots 2–3)

| ID | Priority | Scope | Lot | Status |
|---|---|---|---|---|
| `SET-01` | P1 | `platform-settings/secret_reference_service.go` — fail-open when governance/SoD/step-up port is nil; test/action-ID gaps. | Lot 2 | `FIXED_AND_MERGED (PR #262 / e72b7a65)` |
| `SET-02` | P1 | `platform-settings/secret_reference_service.go` — unverified/non-durable external secret handoffs. | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |
| `SET-03` | P1 | `platform-settings/{secret_reference_store,dependency_projection}.go` — cross-instance lock/CAS/durability & restart-unsafe IDs. | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |
| `SET-04` | P1 | `platform-settings/types.go` — 3 invented `perm.platform-settings.{dependency.read,dependency.manage,health.report}` IDs. | Lot 2 | `FIXED_AND_MERGED (PR #262 / e72b7a65)` |
| `SET-05` | P1 | `platform-settings/dependency_projection.go` — conflated health reporting and dependency admin authority. | Lot 2 | `FIXED_AND_MERGED (PR #262 / e72b7a65)` |
| `SET-06` | P1 | `platform-settings/secret_reference_service.go` — fail-open consumer/secret resolution & empty `AllowedConsumers`. | Lot 2 | `FIXED_AND_MERGED (PR #262 / e72b7a65)` |
| `SET-07` | P2 | `platform-settings/*` — existence oracle / audit scoping consistency. | Lot 2 | `FIXED_AND_MERGED (PR #262 / e72b7a65)` |

## 4. CMDR Studio Findings (`STD-01`..`STD-10` — Lots 3–4)

| ID | Priority | Scope | Lot | Status |
|---|---|---|---|---|
| `STD-01` | P1 | `studio-catalog/tool_output.go` — caller-supplied `OutputDigest`/`ProducedRefs` not bound to execution authority. | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `STD-02` | P1 | `studio-catalog/{catalog,tool,unified_store}.go` — multi-file `UnifiedStudioStore` non-atomic commit/recovery & cross-instance locking. | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |
| `STD-03` | P1 | `studio-catalog/{tool_call,dependency_boundary,context_bridge}.go` — cross-instance persistence, locking, fsync, reload validation. | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |
| `STD-04` | P1 | `studio-catalog/dependency_boundary.go` — mandatory dependency validation bypassed when port nil / duplicate normalization. | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `STD-05` | P1 | `studio-catalog/{dependency_boundary,eligibility}.go` — Asset/version/env/perm validation in bindings not wired to eligibility. | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `STD-06` | P1 | `studio-catalog/tool_call.go` — secret references not re-verified at `Ready -> Queued`. | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `STD-07` | P1 | `studio-catalog/tool_call.go` — unauthenticated runtime transitions / `Reconcile` bypass. | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `STD-08` | P2 | `studio-catalog/tool_call.go` — `CompletedAt` vs `ObservedAt` contradiction on partial results. | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `STD-09` | P2 | `studio-catalog/{tool,dependency_boundary}.go` — runtime health proof version/dependency binding & fake expiry extension. | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `STD-10` | P2 | `studio-catalog/*` — store reload invariant validation & durable corruption guards. | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |

## 5. Investigate Search & Inspection Findings (`INV-S01`..`INV-S12` — Lots 5 & 7)

| ID | Priority | Scope | Lot | Status |
|---|---|---|---|---|
| `INV-S01` | P1 | `event-search/*`, `event-inspection/*`, `event-inspection-host/*` — unified read/redaction/raw/aggregation authority. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S02` | P1 | `event-search/*` — explicit freshness/unavailable states; never swallow `GetEvent` errors. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S03` | P1 | `event-search/engine.go` — strict unified query grammar & dialect-neutral validation. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S04` | P1 | `event-search/*`, `event-inspection/*` — composite `(source, eventRef)` event identity across Go backend. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S05` | P1 | `event-search-frontend/results.mjs` — `normalizeResultCollection` rejects distinct sources sharing `ref` (reproduced independently). | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S06` | P1 | `event-inspection/*`, `event-inspection-host/*` — expiry & provenance verification before inspection/pivot. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S07` | P1 | `event-search-frontend/inspection.mjs` — cached sensitive payload republished after ambiguous/unavailable denial (reproduced independently). | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S08` | P1 | `event-search-frontend/{results,inspection,inspection-http}.mjs` — Go/JS contract drift (`partial` 0 results, `missingFields: null`, allowed raw without text — reproduced independently). | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S09` | P2 | `event-search/*` — async `execute/status/cancel/retry/results` & job lifecycle parity. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S10` | P2 | `event-search/*` — `QueryExecutionRecord` / `SearchJob` atomic binding. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S11` | P1 | `event-search/coordinator.go` — coordinator auth/fencing & fail-closed final `Get`. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-S12` | P2 | `event-inspection/*`, `event-inspection-host/*`, `event-search-frontend/*` — wired Inspection actions & UI integration. | Lots 5 & 7 | `IN_PROGRESS (Lot 7 — backend PR #266 + frontend/UI Lot 7)` |

## 6. Investigate Hunt, Cases, Evidence, Findings & Timeline Findings (`INV-C01`..`INV-C10` — Lots 3 & 5)

| ID | Priority | Scope | Lot | Status |
|---|---|---|---|---|
| `INV-C01` | P1 | `hunt-management/*`, `case-search-workbench/*` — complete `WorkspaceReferenceResolver` (`QueryRef`/`QueryVersion`/`ProvenanceRef`, ad-hoc + Saved Query ACLs). | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-C02` | P1 | `case-queue/*`, `hunt-management/*` — server-verified durable Case handoffs. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-C03` | P1 | `case-queue/services.go` — Artifact withdrawal propagation to supporting & contradicting Evidence/Findings, mandatory re-review, pre-ActionRequest check. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-C04` | P1 | `case-search-workbench/context_and_adapters.go` — unified per-actor source revocations. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-C05` | P2 | `event-search/*`, `saved-query-assets/*` — environment+job-filtered `ListExecutionHistory`. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-C06` | P1 | `case-queue/*`, `case-search-workbench/*` — canonical Case–Incident link verification. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-C07` | P2 | `case-search-workbench/context_and_adapters.go` — env-aware `FileSourceSchemaCatalog` key respecting `CAP-SET-012`. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-C08` | P2 | `investigation-timeline/*` — explicit Timeline uncertainty/omission vs temporal gap. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-C09` | P2 | `case-queue/*` — exact Saved View versioning & revalidation. | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `INV-C10` | P1 | `case-queue/*`, `hunt-management/*`, `saved-query-assets/*`, `investigation-timeline/*`, `event-search/*` — cross-instance store locking/durability. | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |

## 7. Command Findings (`CMD-01`..`CMD-12` — Lots 3, 6 & 7)

| ID | Priority | Scope | Lot | Status |
|---|---|---|---|---|
| `CMD-01` | P1 | `work-queue/*` — live auth/ACL/governance/freshness checks on all individual mutations. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-02` | P1 | `work-queue/*` — consistent masking on mutation/dedup/SLA-filter responses. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-03` | P1 | `work-queue/*` — eliminate simulated Govern/Shared receipts; real durable handoffs or explicit `BLOCKED`/`UNAVAILABLE`. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-04` | P1 | `work-queue/*` — durable outbox/idempotency/reconciliation. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-05` | P1 | `work-queue/*` — persist Bulk Job before mutations + per-item results + strict preview/retry binding. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-06` | P2 | `work-queue/*` — owner-authenticated freshness & real refresh/contest requests. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-07` | P1 | `work-queue/*` — identity-verified assignees, mandatory revisions, stale proposal invalidation. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-08` | P2 | `work-queue/*` — versioned SLA policies, calendar/timezone/closure/overflow. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-09` | P1 | `work-queue/*` — authenticated escalation recipients, deadlines, transitions, honest delivery. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-10` | P2 | `work-queue/*` — canonical Task/Incident/Result/SLA link verification & backlinks. | Lot 6 | `FIXED_AND_MERGED (PR #267 / 7e6cb640)` |
| `CMD-11` | P1 | `work-queue/command_store.go` — cross-instance file locking, CAS, fsync, reload invariants. | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |
| `CMD-12` | P2 | `work-queue/*`, `command-investigate-host/*` — real HTTP wiring & filter/pagination/selection/focus restore without GET mutations. | Lot 7 | `IN_PROGRESS (Lot 7)` |

## 8. Context Envelope & Cross-Product Integration Findings (`CTX-01`..`CTX-05` — Lots 2 & 7)

| ID | Priority | Scope | Lot | Status |
|---|---|---|---|---|
| `CTX-01` | P1 | `context-envelope/*`, hosts — server-side owner-derived destination & return authorization even when `ReturnOrigin == ""`. | Lot 7 | `IN_PROGRESS (Lot 7)` |
| `CTX-02` | P1 | `context-envelope/*`, hosts — route registry bound to real mounted routes/handlers. | Lot 7 | `IN_PROGRESS (Lot 7)` |
| `CTX-03` | P1 | `event-inspection-host/*`, `case-search-workbench/*` — `TelemetryRead` + live source revocation + per-object URL ref auth on returns. | Lot 7 | `IN_PROGRESS (Lot 7)` |
| `CTX-04` | P1 | `platform-settings/types.go`, `studio-catalog/{auth,context_bridge}.go` — fail-closed explicitly empty `AuthorizedTenants`/`AuthorizedEnvironments`. | Lot 2 | `FIXED_AND_MERGED (PR #262 / e72b7a65)` |
| `CTX-05` | P1 | `command-investigate-host/*`, `event-inspection-host/*` — unambiguous session credentials, token immutability, revocation durability. | Lot 2 | `FIXED_AND_MERGED (PR #262 / e72b7a65)` |

## 9. Historical Reserves (`R-01`..`R-15`)

| Reserve | Description | Target Lot | Status |
|---|---|---|---|
| `R-01` | Cross-instance file store locking & crash durability | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |
| `R-02` | Multi-file store atomicity & recovery (`UnifiedStudioStore`) | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |
| `R-03` | Lossless structured audit diffs (`OwnerType`, `DisplayName`, lists, explicit errors) | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `R-04` | Runtime health proof version/dependency binding & honest expiry | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `R-05` | Restart-safe unique IDs & monotonic versioning across durable stores | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |
| `R-06` | Composite `(source, eventRef)` identity across Investigate | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `R-07` | Durable server-verified cross-product handoff registries | Lot 3 | `FIXED_AND_MERGED (PR #263 / 74d27b15)` |
| `R-08` | Go/JS Event Search & Inspection contract parity + live durable tests | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `R-09` | Artifact withdrawal propagation & pre-ActionRequest re-check | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `R-10` | Unified per-actor source revocation enforcement | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `R-11` | Canonical Case–Incident bidirectional link validation | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `R-12` | Exact Saved View version pinning & re-evaluation | Lot 5 | `FIXED_AND_MERGED (PR #266 / f308e08a)` |
| `R-13` | Execution-authority-bound `OutputDigest` & `ProducedRefs` | Lot 4 | `FIXED_AND_MERGED (PR #264 / 4c267afa; anchor PR #265 / b50dd3a0)` |
| `R-14` | Honest scoped UX/accessibility claims (no blanket WCAG 2.2 AA claim) & real owning services integrated | Lot 7 | `IN_PROGRESS (Lot 7)` |
| `R-15` | Route registry bound to real mounted HTTP handlers vs domain contracts | Lot 7 | `IN_PROGRESS (Lot 7)` |
