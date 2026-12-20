package main

import "testing"

func validPerformancePolicy() PerformancePolicy {
	return PerformancePolicy{
		SchemaVersion: 1,
		DefaultPolicy: "deny-unregistered-performance-target",
		ScopeKinds:    []string{"engineering-control-plane", "product-runtime"},
		MetricKinds:   []string{"latency", "throughput", "cpu-time", "memory", "allocation", "utilization"},
		MetricUnits: map[string][]string{
			"latency":     {"ns", "us", "ms", "s"},
			"throughput":  {"ops/s", "events/s", "bytes/s"},
			"cpu-time":    {"ns/op", "us/op", "ms/op"},
			"memory":      {"bytes", "MiB"},
			"allocation":  {"bytes/op", "allocs/op"},
			"utilization": {"percent"},
		},
		Aggregations:     []string{"median", "p95", "batch-mean-p95", "p99", "max", "mean"},
		Comparators:      []string{"upper-bound", "lower-bound"},
		EnvironmentKinds: []string{"shared-ci", "dedicated", "local-calibrated"},
		Stages:           []string{"pr", "nightly", "release", "on-demand"},
		WorkloadKeys:     []string{"cmdr-dev-metadata-audit-v1"},
	}
}

func validPerformanceEnvironment() PerformanceEnvironment {
	return PerformanceEnvironment{
		ID: "PERF-ENV-TEST", Kind: "dedicated", OS: "linux", Arch: "amd64",
		RunnerClass: "test-runner", RelativeRegressionAllowed: true,
		Rationale: "stable synthetic unit-test environment",
	}
}

func performanceArchitecture(withRuntime bool) ArchitectureRegistry {
	registry := validArchitectureRegistry()
	if withRuntime {
		registry.Boundaries = append(registry.Boundaries, ArchitectureBoundary{
			ID: "runtime-a", Kind: "product-runtime", Roots: []string{"runtime/a/**"},
			MutableByImplementation: true, MayDependOn: []string{"engineering"},
		})
	}
	return registry
}

func validRuntimePerformanceTarget() PerformanceTarget {
	return PerformanceTarget{
		ID: "PERF-TGT-RUNTIME-A", ScopeKind: "product-runtime", BoundaryID: "runtime-a",
		OwnerPath: "runtime/a/**", WorkloadKey: "cmdr-dev-metadata-audit-v1",
		WorkloadDescription: "representative deterministic workload", EnvironmentID: "PERF-ENV-TEST",
		Stages: []string{"pr", "release"}, TriggerPaths: []string{"runtime/a/**"},
		Metrics: []PerformanceMetricBudget{{
			ID: "latency-p95", Kind: "latency", Unit: "ms", Aggregation: "p95",
			Comparator: "upper-bound", Budget: 100, MaxRelativeRegressionPercent: 10,
		}},
		Rationale: "protect runtime latency before release",
	}
}

func TestPerformanceRegistryNoRuntimeIsNotApplicable(t *testing.T) {
	registry := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
	}
	summary, err := validatePerformanceRegistry(validPerformancePolicy(), registry, performanceArchitecture(false))
	if err != nil {
		t.Fatal(err)
	}
	if summary.RuntimeCoverageStatus != "not-applicable" || summary.RuntimeBoundaries != 0 {
		t.Fatalf("unexpected no-runtime summary: %#v", summary)
	}
}

func TestPerformanceRegistryRequiresTargetForRuntimeBoundary(t *testing.T) {
	registry := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
	}
	if _, err := validatePerformanceRegistry(validPerformancePolicy(), registry, performanceArchitecture(true)); err == nil {
		t.Fatal("expected missing runtime target rejection")
	}
}

func TestPerformanceRegistryAcceptsOwnedRuntimeTarget(t *testing.T) {
	registry := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
		Targets:      []PerformanceTarget{validRuntimePerformanceTarget()},
	}
	summary, err := validatePerformanceRegistry(validPerformancePolicy(), registry, performanceArchitecture(true))
	if err != nil {
		t.Fatal(err)
	}
	if summary.RuntimeCoverageStatus != "complete" || summary.RuntimeTargetedBoundaries != 1 {
		t.Fatalf("unexpected runtime coverage: %#v", summary)
	}
}

func TestPerformanceRegistryRejectsUnknownRuntimeBoundary(t *testing.T) {
	target := validRuntimePerformanceTarget()
	target.BoundaryID = "missing"
	registry := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
		Targets:      []PerformanceTarget{target},
	}
	if _, err := validatePerformanceRegistry(validPerformancePolicy(), registry, performanceArchitecture(false)); err == nil {
		t.Fatal("expected unknown runtime boundary rejection")
	}
}

func TestPerformanceRegistryRejectsOwnerOutsideBoundary(t *testing.T) {
	target := validRuntimePerformanceTarget()
	target.OwnerPath = "elsewhere/**"
	registry := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
		Targets:      []PerformanceTarget{target},
	}
	if _, err := validatePerformanceRegistry(validPerformancePolicy(), registry, performanceArchitecture(true)); err == nil {
		t.Fatal("expected owner-path rejection")
	}
}

func TestPerformanceRegistryRejectsInvalidMetricUnitAndBudget(t *testing.T) {
	for _, mutate := range []func(*PerformanceTarget){
		func(target *PerformanceTarget) { target.Metrics[0].Unit = "bananas" },
		func(target *PerformanceTarget) { target.Metrics[0].Budget = 0 },
	} {
		target := validRuntimePerformanceTarget()
		mutate(&target)
		registry := PerformanceRegistry{
			SchemaVersion: 1, RegistryKind: "performance-targets",
			Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
			Targets:      []PerformanceTarget{target},
		}
		if _, err := validatePerformanceRegistry(validPerformancePolicy(), registry, performanceArchitecture(true)); err == nil {
			t.Fatal("expected invalid metric rejection")
		}
	}
}

func TestSharedCIRejectsRelativeRegressionBudget(t *testing.T) {
	env := validPerformanceEnvironment()
	env.Kind = "shared-ci"
	env.RelativeRegressionAllowed = false
	target := validRuntimePerformanceTarget()
	registry := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{env},
		Targets:      []PerformanceTarget{target},
	}
	if _, err := validatePerformanceRegistry(validPerformancePolicy(), registry, performanceArchitecture(true)); err == nil {
		t.Fatal("expected relative-regression rejection on shared CI")
	}
}

func TestPerformanceRegistryIncludesAndEnforcesProductModuleBoundaries(t *testing.T) {
	arch := performanceArchitecture(true)
	arch.Boundaries = append(arch.Boundaries, ArchitectureBoundary{
		ID: "module-a", Kind: "product-module", Roots: []string{"module/a/**"},
		MutableByImplementation: true, MayDependOn: []string{"engineering"},
	})

	missingModuleRegistry := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
		Targets:      []PerformanceTarget{validRuntimePerformanceTarget()},
	}
	if _, err := validatePerformanceRegistry(validPerformancePolicy(), missingModuleRegistry, arch); err == nil {
		t.Fatal("expected missing product-module performance target rejection")
	}

	moduleTarget := validRuntimePerformanceTarget()
	moduleTarget.ID = "PERF-TGT-MODULE-A"
	moduleTarget.BoundaryID = "module-a"
	moduleTarget.OwnerPath = "module/a/**"
	moduleTarget.TriggerPaths = []string{"module/a/**"}
	completeRegistry := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
		Targets:      []PerformanceTarget{validRuntimePerformanceTarget(), moduleTarget},
	}
	summary, err := validatePerformanceRegistry(validPerformancePolicy(), completeRegistry, arch)
	if err != nil {
		t.Fatalf("expected product-module boundary coverage to pass: %v", err)
	}
	if summary.RuntimeBoundaries != 2 || summary.RuntimeTargetedBoundaries != 2 || summary.RuntimeCoverageStatus != "complete" {
		t.Fatalf("unexpected product-module coverage summary: %#v", summary)
	}
}

func TestENG08_PerformanceRegistryRequiresTransitiveDependencyTriggers(t *testing.T) {
	arch := performanceArchitecture(true)
	arch.Boundaries = append(arch.Boundaries, ArchitectureBoundary{
		ID: "module-composite", Kind: "product-module", Roots: []string{"module/composite/**"},
		MutableByImplementation: true, MayDependOn: []string{"runtime-a"},
	})
	compositeTarget := validRuntimePerformanceTarget()
	compositeTarget.ID = "PERF-TGT-COMPOSITE"
	compositeTarget.BoundaryID = "module-composite"
	compositeTarget.OwnerPath = "module/composite/**"
	compositeTarget.TriggerPaths = []string{"module/composite/**"} // missing runtime/a/**

	reg := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
		Targets:      []PerformanceTarget{validRuntimePerformanceTarget(), compositeTarget},
	}
	if _, err := validatePerformanceRegistry(validPerformancePolicy(), reg, arch); err == nil {
		t.Fatal("expected missing transitive runtime dependency trigger root to fail closed")
	}
	compositeTarget.TriggerPaths = append(compositeTarget.TriggerPaths, "runtime/a/**")
	reg.Targets[1] = compositeTarget
	if _, err := validatePerformanceRegistry(validPerformancePolicy(), reg, arch); err != nil {
		t.Fatalf("expected target covering transitive dependency root to pass: %v", err)
	}

	// P2-5: validateDeepPerformancePolicy MUST also reject missing transitive dependency roots.
	deepPolicy := DeepPerformancePolicy{
		SchemaVersion:     1,
		DefaultPolicy:     "deny-unregistered-deep-performance-target",
		EvidenceDirectory: "engineering/testing/deep-performance-evidence",
		ControlPlanePaths: []string{"engineering/performance/deep-performance-policy.json"},
		Caps: DeepPerformanceCaps{
			MaxTargetsPerRun:         6,
			MaxTargetDurationSeconds: 120,
			MaxTargetMemoryMiB:       512,
			MaxConcurrency:           8,
		},
		Targets: []DeepPerformanceTarget{
			{
				ID:                  "PERF-DEEP-RUNTIME-A",
				PerformanceTargetID: "PERF-TGT-RUNTIME-A",
				Kind:                "load",
				HandlerKey:          "builtin-platform-settings-secret-check-v1",
				Stages:              []string{"nightly", "on-demand"},
				TriggerPaths:        []string{"runtime/a/**"},
				DurationSeconds:     5,
				TimeoutSeconds:      60,
				MemoryLimitMiB:      256,
				Concurrency:         2,
				Iterations:          10,
				Rationale:           "test runtime-a",
			},
			{
				ID:                  "PERF-DEEP-COMPOSITE",
				PerformanceTargetID: "PERF-TGT-COMPOSITE",
				Kind:                "load",
				HandlerKey:          "builtin-studio-catalog-browse-v1",
				Stages:              []string{"nightly", "on-demand"},
				TriggerPaths:        []string{"module/composite/**"}, // missing runtime/a/**
				DurationSeconds:     5,
				TimeoutSeconds:      60,
				MemoryLimitMiB:      256,
				Concurrency:         2,
				Iterations:          10,
				Rationale:           "test composite",
			},
		},
	}
	if err := validateDeepPerformancePolicy(deepPolicy, reg, arch); err == nil {
		t.Fatal("expected validateDeepPerformancePolicy to reject deep target omitting transitive runtime dependency root")
	}
	deepPolicy.Targets[1].TriggerPaths = append(deepPolicy.Targets[1].TriggerPaths, "runtime/a/**")
	if err := validateDeepPerformancePolicy(deepPolicy, reg, arch); err != nil {
		t.Fatalf("expected validateDeepPerformancePolicy with transitive dependency root to pass: %v", err)
	}
}
