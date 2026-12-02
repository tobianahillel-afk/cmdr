# Representative benchmark and regression engine

`performance-benchmark-audit` executes registered targets selected for the current stage, environment and changed paths.

## Closed executable registry

A performance target contains a `workload_key`, not an arbitrary shell command. `benchmark-policy.json` maps each of the `19` registered workload keys to a compiled `handler_key` in `tools/cmdr-dev`. Unknown workload keys or unknown handler keys fail closed.

The registered targets cover:

- `18` Go `1.26.11` targets across `12` Go `product-runtime` and `product-module` boundaries (`10` `product-runtime` + `2` `product-module`, `0` `engineering-control-plane` targets);
- `1` Node `24.21.0` ES-module target (`event-search-frontend-state-update-v1` / `PERF-TGT-EVENT-SEARCH-FRONTEND-STATE`) executed via `engineering/performance/event-search/frontend-runtime-probe.mjs`.

## Measurement identity

Every executed result binds:

- exact Git source SHA;
- target ID and canonical target digest;
- environment ID and canonical environment digest;
- workload policy digest;
- toolchain version (`go1.26.11` for Go targets, `node24.21.0` for the Event Search frontend target);
- explicit warmup count and sample count through the workload policy.

A relative baseline is reusable only when target, environment, workload and toolchain identity still match exactly.

## Regression semantics

Absolute budgets always apply. Upper-bound metrics fail above budget. Throughput lower-bound metrics fail below budget.

Relative regression is evaluated only when the target requests it and its environment permits it. Missing or stale baselines fail closed. Improvements clamp relative regression to zero rather than appearing as negative regressions.

Shared GitHub CI is intentionally configured as non-authoritative for relative regression; it supports coarse absolute smoke budgets only.
