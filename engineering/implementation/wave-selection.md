# Bounded implementation wave selection

E10 selects implementation work from the live readiness compiler rather than from a manually maintained backlog snapshot.

## Policy: multi-dimensional-v1

The first bounded wave contains exactly one capability.

1. Recompute implementation readiness from the canonical Product Spec and verified runtime ledger.
2. Consider only records whose state is exactly `READY`.
3. Derive capability families from verified `IMPLEMENTED` records.
4. Prioritize spec-`READY` capabilities already backed by an executable `READY` work-graph node and schema-v2 manifest (`work/graph.json` + `work/lots/<id>/manifest.json`) when present, so work-graph selection (`cmdr-dev next`) and wave selection remain aligned.
5. Score each `READY` candidate across 5 deterministic dimensions (`TotalScore`, max `120`):
   - **Reuse (`0–40`)**: `40` if its capability family already has `IMPLEMENTED` records;
   - **Priority (`0–30`)**: canonical family base weight (`CAP-STD` `25`, `CAP-CMD` `22`, `CAP-SET` `20`, `CAP-INV` `18`, `CAP-GOV` `16`, `CAP-EPT` `14`, default `10`) plus `5` when `delivery_status` is `defined` or `ready`;
   - **Security (`0–20`)**: `20` for security/tenant/secret/permission/audit-sensitive capabilities or `CAP-SET`/`CAP-GOV`, else `10`;
   - **Risk (`0–15`)**: `10` for an explicit `canonical_file` anchor plus `5` for zero blockers;
   - **Dependency posture (`0–15`)**: `10` base plus `5` for foundational numeric sequence `<= 10`.
6. Order candidates within each readiness tier by `TotalScore` descending, then implemented-family reuse preference, then lowest stable capability ID alphabetically.
7. Require a non-empty canonical capability file and prove it resolves inside the read-only Product Spec before returning PASS.

This policy does not imply that an existing runtime boundary can be reused. The selected canonical capability contract must be reviewed before any architecture boundary or runtime path is created.

Blocked, proposed, or already implemented capabilities can never enter the wave.
