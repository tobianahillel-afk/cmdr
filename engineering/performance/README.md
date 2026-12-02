# Performance engineering

This directory is the machine-readable performance control plane for CMDR engineering.

## Current runtime status

All 13 `product-runtime` and `product-module` boundaries defined in `engineering/architecture/boundaries.json` are covered by registered performance targets (`19` targets total in `performance-registry.json`, `19` compiled workloads in `benchmark-policy.json`, and `19` deep resource targets in `deep-performance-policy.json`).

All 19 deep targets map to real executable handlers (no preimplementation stubs remain). Eighteen Go targets across `12` Go `product-runtime` and `product-module` boundaries (`10` `product-runtime` + `2` `product-module`, `0` `engineering-control-plane` targets) run standalone Go probes or compiled module binaries under Go `1.26.11`; `PERF-TGT-EVENT-SEARCH-FRONTEND-STATE` / `PERF-DEEP-EVENT-SEARCH-FRONTEND-STATE` executes the first-party ES-module probe (`engineering/performance/event-search/frontend-runtime-probe.mjs`) under Node `24.21.0` (`19` targets across `13` boundaries total).

`performance-registry-audit` continues to fail closed for any `product-runtime` or `product-module` boundary that lacks a registered target.

## Measurement contract

Every target binds:

- an architecture boundary and owner path;
- a closed workload key;
- a declared execution environment;
- one or more PR/nightly/release/on-demand stages;
- change-trigger paths;
- metric kind, unit, aggregation, comparator and absolute budget;
- an optional relative-regression limit only on environments explicitly approved for relative comparisons.

Throughput metrics use lower bounds. Latency, CPU, memory, allocation and utilization metrics use upper bounds.

## Noise policy

Shared CI environments are useful for coarse bounded smoke budgets, but they are not authoritative for tight relative regression claims. Relative baselines require a dedicated or explicitly calibrated environment.

The Product Spec remains read-only. Performance evidence is an engineering implementation concern unless a product-owned requirement explicitly states otherwise.

## Deep performance validation

`deep-performance-audit` adds bounded profiling, load, soak and resource validation without making performance tooling a product-runtime dependency. Every deep target must reference an already registered performance target and a compiled handler key.

Global caps are machine-readable in `deep-performance-policy.json`: `600` seconds per target (`max_target_duration_seconds: 600`), `2048` MiB of runtime memory (`max_target_memory_mib: 2048`), concurrency `64` (`max_concurrency: 64`), and at most `3` deep targets per run (`max_targets_per_run: 3`).

For `nightly`, `release`, and un-targeted `on-demand` runs across all `19` targets, `.github/workflows/performance-deep.yml` sets up both Go (`tools/cmdr-dev/go.mod`) and Node (`24.21.0`) and loops `--target-group 1..ceil(19/3)` so each invocation executes at most `3` targets (`max_targets_per_run: 3`). Direct ungrouped invocations that select more than `3` targets continue to fail closed.

PR validation remains lightweight: it validates policy and change sensitivity (`deep-performance-audit --stage pr`) without executing deep workloads. Heavy execution happens only in the separate `performance-deep` workflow (bounded to `25` minutes) or explicit `--stage on-demand --requested-performance-target ...` / `--target-group ...` runs. Evidence output is written under `engineering/testing/deep-performance-evidence` (gitignored locally, uploaded as CI artifacts) and is never linked into the CMDR product runtime.
