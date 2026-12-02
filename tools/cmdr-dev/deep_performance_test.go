package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validDeepPerformanceCaps() DeepPerformanceCaps {
	return DeepPerformanceCaps{
		MaxTargetDurationSeconds: 600,
		MaxTargetMemoryMiB:       2048,
		MaxConcurrency:           64,
		MaxTargetsPerRun:         2,
	}
}

func validDeepPerformanceTarget() DeepPerformanceTarget {
	return DeepPerformanceTarget{
		ID:                  "PERF-DEEP-RUNTIME-A-PROFILE",
		PerformanceTargetID: "PERF-TGT-RUNTIME-A",
		Kind:                "profile",
		HandlerKey:          "builtin-cmdr-dev-deep-metadata-v1",
		Stages:              []string{"nightly", "release", "on-demand"},
		TriggerPaths:        []string{"runtime/a/**"},
		TimeoutSeconds:      30,
		MemoryLimitMiB:      256,
		Concurrency:         1,
		Iterations:          3,
		Rationale:           "synthetic representative deep performance target",
	}
}

func validDeepPerformancePolicy(targets ...DeepPerformanceTarget) DeepPerformancePolicy {
	return DeepPerformancePolicy{
		SchemaVersion:     1,
		DefaultPolicy:     "deny-unregistered-deep-performance-target",
		EvidenceDirectory: "engineering/testing/deep-performance-evidence",
		ControlPlanePaths: []string{"engineering/performance/**", "engineering/architecture/**"},
		Caps:              validDeepPerformanceCaps(),
		Targets:           targets,
	}
}

func runtimePerformanceRegistry() PerformanceRegistry {
	return PerformanceRegistry{
		SchemaVersion: 1,
		RegistryKind:  "performance-targets",
		Environments:  []PerformanceEnvironment{validPerformanceEnvironment()},
		Targets:       []PerformanceTarget{validRuntimePerformanceTarget()},
	}
}

func TestDeepPerformanceNoRuntimeNoTargetsIsValid(t *testing.T) {
	if err := validateDeepPerformancePolicy(
		validDeepPerformancePolicy(),
		PerformanceRegistry{SchemaVersion: 1, RegistryKind: "performance-targets", Environments: []PerformanceEnvironment{validPerformanceEnvironment()}},
		performanceArchitecture(false),
	); err != nil {
		t.Fatal(err)
	}
}

func TestDeepPerformanceRuntimeTargetRequiresDeepCoverage(t *testing.T) {
	err := validateDeepPerformancePolicy(validDeepPerformancePolicy(), runtimePerformanceRegistry(), performanceArchitecture(true))
	if err == nil || !strings.Contains(err.Error(), "has no deep performance target") {
		t.Fatalf("expected missing deep coverage rejection, got %v", err)
	}
}

func TestDeepPerformanceAcceptsBoundedRuntimeTarget(t *testing.T) {
	if err := validateDeepPerformancePolicy(
		validDeepPerformancePolicy(validDeepPerformanceTarget()),
		runtimePerformanceRegistry(),
		performanceArchitecture(true),
	); err != nil {
		t.Fatal(err)
	}
}

func TestDeepPerformanceRejectsResourceCapViolations(t *testing.T) {
	for _, mutate := range []func(*DeepPerformanceTarget){
		func(target *DeepPerformanceTarget) { target.TimeoutSeconds = 601 },
		func(target *DeepPerformanceTarget) { target.MemoryLimitMiB = 2049 },
		func(target *DeepPerformanceTarget) { target.Concurrency = 65 },
	} {
		target := validDeepPerformanceTarget()
		mutate(&target)
		if err := validateDeepPerformancePolicy(
			validDeepPerformancePolicy(target),
			runtimePerformanceRegistry(),
			performanceArchitecture(true),
		); err == nil {
			t.Fatal("expected resource cap rejection")
		}
	}
}

func TestDeepPerformanceLoadAndSoakSemantics(t *testing.T) {
	load := validDeepPerformanceTarget()
	load.Kind = "load"
	load.Concurrency = 1
	if err := validateDeepPerformancePolicy(validDeepPerformancePolicy(load), runtimePerformanceRegistry(), performanceArchitecture(true)); err == nil {
		t.Fatal("expected load concurrency rejection")
	}

	soak := validDeepPerformanceTarget()
	soak.Kind = "soak"
	soak.DurationSeconds = 0
	if err := validateDeepPerformancePolicy(validDeepPerformancePolicy(soak), runtimePerformanceRegistry(), performanceArchitecture(true)); err == nil {
		t.Fatal("expected soak duration rejection")
	}
}

func TestSelectDeepPerformanceTargetsByStageAndRequest(t *testing.T) {
	target := validDeepPerformanceTarget()
	policy := validDeepPerformancePolicy(target)

	selected, err := selectDeepPerformanceTargets(policy, "nightly", "")
	if err != nil || len(selected) != 1 || selected[0].ID != target.ID {
		t.Fatalf("unexpected nightly selection: %#v %v", selected, err)
	}
	selected, err = selectDeepPerformanceTargets(policy, "on-demand", target.ID)
	if err != nil || len(selected) != 1 || selected[0].ID != target.ID {
		t.Fatalf("unexpected on-demand selection: %#v %v", selected, err)
	}
	if _, err := selectDeepPerformanceTargets(policy, "release", target.ID); err == nil {
		t.Fatal("expected requested target outside on-demand to fail")
	}
}

func TestDeepPerformanceSensitiveChange(t *testing.T) {
	target := validDeepPerformanceTarget()
	policy := validDeepPerformancePolicy(target)
	if !deepPerformanceSensitiveChange([]string{"runtime/a/service.go"}, policy) {
		t.Fatal("expected runtime trigger to be sensitive")
	}
	if deepPerformanceSensitiveChange([]string{"docs/readme.md"}, policy) {
		t.Fatal("unrelated path must not trigger deep performance")
	}
}

func TestDeepPerformanceTimeoutFailsClosed(t *testing.T) {
	target := validDeepPerformanceTarget()
	handler := func(context.Context, string, DeepPerformanceTarget) (DeepPerformanceObservation, error) {
		time.Sleep(100 * time.Millisecond)
		return DeepPerformanceObservation{DurationMS: 100, PeakHeapBytes: 1, Operations: 1}, nil
	}
	_, err := executeDeepPerformanceTargetWithHandler("", validDeepPerformanceCaps(), target, 10*time.Millisecond, handler)
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected timeout failure, got %v", err)
	}
}

func TestDeepPerformanceMemoryExhaustionFailsClosed(t *testing.T) {
	target := validDeepPerformanceTarget()
	observation := DeepPerformanceObservation{
		DurationMS:    10,
		PeakHeapBytes: uint64(target.MemoryLimitMiB+1) * 1024 * 1024,
		Operations:    1,
	}
	if err := validateDeepPerformanceObservation(target, observation); err == nil {
		t.Fatal("expected memory limit rejection")
	}
}

func TestDeepPerformanceProfileRequiresArtifact(t *testing.T) {
	target := validDeepPerformanceTarget()
	observation := DeepPerformanceObservation{DurationMS: 10, PeakHeapBytes: 1, Operations: 1}
	if err := validateDeepPerformanceObservation(target, observation); err == nil {
		t.Fatal("expected missing profile artifact rejection")
	}
}

func TestPilotDeepPerformanceHandlerExecutesRealRuntime(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	target := DeepPerformanceTarget{
		ID:                  "PERF-DEEP-PILOT-CONTEXT-PROJECTION",
		PerformanceTargetID: "PERF-TGT-PILOT-CONTEXT-PROJECTION",
		Kind:                "resource",
		HandlerKey:          "builtin-pilot-context-projection-v1",
		TimeoutSeconds:      30,
		MemoryLimitMiB:      128,
		Concurrency:         1,
		Iterations:          1000,
	}
	observation, err := runDeepPerformanceHandler(context.Background(), root, target)
	if err != nil {
		t.Fatal(err)
	}
	if observation.Operations != int64(target.Iterations) || observation.PeakHeapBytes == 0 ||
		observation.ThroughputOpsPerSec <= 0 {
		t.Fatalf("unexpected pilot deep performance observation: %#v", observation)
	}
}

func TestEventSearchOrchestrationDeepHandlerExecutesRealRuntime(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		handlerKey string
	}{
		{name: "validation", handlerKey: "builtin-event-search-validation-v1"},
		{name: "orchestration", handlerKey: "builtin-event-search-orchestration-v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := DeepPerformanceTarget{
				ID:                  "PERF-DEEP-EVENT-SEARCH-TEST",
				PerformanceTargetID: "PERF-TGT-EVENT-SEARCH-TEST",
				Kind:                "resource",
				HandlerKey:          tc.handlerKey,
				Stages:              []string{"on-demand"},
				TriggerPaths:        []string{"product-runtime/event-search/**"},
				TimeoutSeconds:      30,
				MemoryLimitMiB:      128,
				Concurrency:         1,
				Iterations:          1000,
				Rationale:           "real Event Search deep-handler test",
			}
			got, err := runDeepPerformanceHandler(context.Background(), root, target)
			if err != nil {
				t.Fatal(err)
			}
			if got.Operations != 1000 || got.PeakHeapBytes == 0 || got.TotalAllocationBytes == 0 {
				t.Fatalf("unexpected deep observation: %#v", got)
			}
		})
	}
}

func TestCommandWorkQueueDeepResourceHandlerExecutesActualRuntime(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	target := DeepPerformanceTarget{
		ID:                  "PERF-DEEP-COMMAND-WORK-QUEUE-PROJECTION",
		PerformanceTargetID: "PERF-TGT-COMMAND-WORK-QUEUE-PROJECTION",
		Kind:                "resource", HandlerKey: "builtin-command-work-queue-projection-v1",
		Stages: []string{"on-demand"}, TriggerPaths: []string{"product-runtime/work-queue/**"},
		TimeoutSeconds: 30, MemoryLimitMiB: 128, Concurrency: 1, Iterations: 1000,
		Rationale: "real resource-probe integration of authorized Command Work Queue",
	}
	result, err := runDeepPerformanceHandler(context.Background(), root, target)
	if err != nil {
		t.Fatalf("Command Work Queue deep target not executable: %v", err)
	}
	if result.Operations != int64(target.Iterations) || result.PeakHeapBytes == 0 ||
		result.PeakHeapBytes > 128*1024*1024 || result.TotalAllocationBytes == 0 ||
		result.ThroughputOpsPerSec <= 0 {
		t.Fatalf("deep target produced no actual Command heap/allocation metrics: %+v", result)
	}
	if err := validateDeepPerformanceObservation(target, result); err != nil {
		t.Fatalf("valid Command observation failed common deep gate: %v", err)
	}
}

func TestDeepPerformanceIncludesAndEnforcesProductModuleBoundaries(t *testing.T) {
	arch := performanceArchitecture(true)
	arch.Boundaries = append(arch.Boundaries, ArchitectureBoundary{
		ID: "module-a", Kind: "product-module", Roots: []string{"module/a/**"},
		MutableByImplementation: true, MayDependOn: []string{"engineering"},
	})
	moduleTarget := validRuntimePerformanceTarget()
	moduleTarget.ID = "PERF-TGT-MODULE-A"
	moduleTarget.BoundaryID = "module-a"
	moduleTarget.OwnerPath = "module/a/**"
	moduleTarget.TriggerPaths = []string{"module/a/**"}
	registry := PerformanceRegistry{
		SchemaVersion: 1, RegistryKind: "performance-targets",
		Environments: []PerformanceEnvironment{validPerformanceEnvironment()},
		Targets:      []PerformanceTarget{validRuntimePerformanceTarget(), moduleTarget},
	}

	if err := validateDeepPerformancePolicy(
		validDeepPerformancePolicy(validDeepPerformanceTarget()),
		registry,
		arch,
	); err == nil || !strings.Contains(err.Error(), "has no deep performance target") {
		t.Fatalf("expected missing deep coverage rejection for product-module, got %v", err)
	}

	moduleDeep := validDeepPerformanceTarget()
	moduleDeep.ID = "PERF-DEEP-MODULE-A"
	moduleDeep.PerformanceTargetID = "PERF-TGT-MODULE-A"
	moduleDeep.TriggerPaths = []string{"module/a/**"}
	if err := validateDeepPerformancePolicy(
		validDeepPerformancePolicy(validDeepPerformanceTarget(), moduleDeep),
		registry,
		arch,
	); err != nil {
		t.Fatalf("expected product-module deep coverage to pass: %v", err)
	}
}

func TestSelectDeepPerformanceTargetGroupBoundsAndRejectsInvalid(t *testing.T) {
	var targets []DeepPerformanceTarget
	for i := 0; i < 7; i++ {
		tTarget := validDeepPerformanceTarget()
		tTarget.ID = "PERF-DEEP-T-" + string(rune('A'+i))
		targets = append(targets, tTarget)
	}
	g1, err := selectDeepPerformanceTargetGroup(targets, 3, 1)
	if err != nil || len(g1) != 3 || g1[0].ID != "PERF-DEEP-T-A" || g1[2].ID != "PERF-DEEP-T-C" {
		t.Fatalf("unexpected group 1: %#v %v", g1, err)
	}
	g2, err := selectDeepPerformanceTargetGroup(targets, 3, 2)
	if err != nil || len(g2) != 3 || g2[0].ID != "PERF-DEEP-T-D" || g2[2].ID != "PERF-DEEP-T-F" {
		t.Fatalf("unexpected group 2: %#v %v", g2, err)
	}
	g3, err := selectDeepPerformanceTargetGroup(targets, 3, 3)
	if err != nil || len(g3) != 1 || g3[0].ID != "PERF-DEEP-T-G" {
		t.Fatalf("unexpected group 3: %#v %v", g3, err)
	}
	for _, bad := range []int{0, -1, 4} {
		if _, err := selectDeepPerformanceTargetGroup(targets, 3, bad); err == nil {
			t.Fatalf("expected group %d to fail", bad)
		}
	}

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runDeepPerformanceAuditWithGroup(root, "nightly", "", "", 0); err == nil || !strings.Contains(err.Error(), "exceeding cap 3") {
		t.Fatalf("expected ungrouped nightly audit (>3 targets) to fail closed, got %v", err)
	}
	if _, err := runDeepPerformanceAuditWithGroup(root, "pr", "", "", 1); err == nil {
		t.Fatal("expected target-group on pr stage to fail")
	}
	if _, err := runDeepPerformanceAuditWithGroup(root, "on-demand", "", "PERF-DEEP-PILOT-CONTEXT-PROJECTION", 1); err == nil {
		t.Fatal("expected target-group combined with requested-performance-target to fail")
	}
}

func TestUnstubbedAndProductModuleDeepHandlersExecuteRealRuntimes(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		id         string
		handlerKey string
		iterations int
		expectHeap bool
	}{
		{"PERF-DEEP-EVENT-INSPECTION-PROJECTION", "builtin-event-inspection-projection-v1", 200, true},
		{"PERF-DEEP-EVENT-INSPECTION-PIVOT", "builtin-event-inspection-pivot-v1", 200, true},
		{"PERF-DEEP-HUNT-MANAGEMENT-PROJECTION", "builtin-hunt-management-projection-v1", 200, true},
		{"PERF-DEEP-SAVED-QUERY-ASSETS-PROJECTION", "builtin-saved-query-assets-projection-v1", 200, true},
		{"PERF-DEEP-SAVED-QUERY-ASSETS-HANDOFF", "builtin-saved-query-assets-handoff-v1", 200, true},
		{"PERF-DEEP-INV-TIMELINE-NAVIGATION", "builtin-investigation-timeline-navigation-v1", 200, true},
		{"PERF-DEEP-STUDIO-CATALOG-BROWSE", "builtin-studio-catalog-browse-v1", 200, true},
		{"PERF-DEEP-CASE-SEARCH-WORKBENCH", "builtin-case-search-workbench-search-v1", 1, false},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			target := DeepPerformanceTarget{
				ID:                  tc.id,
				PerformanceTargetID: strings.Replace(tc.id, "PERF-DEEP-", "PERF-TGT-", 1),
				Kind:                "resource",
				HandlerKey:          tc.handlerKey,
				Stages:              []string{"nightly", "release", "on-demand"},
				TriggerPaths:        []string{"product-runtime/**"},
				TimeoutSeconds:      60,
				MemoryLimitMiB:      128,
				Concurrency:         1,
				Iterations:          tc.iterations,
				Rationale:           "real deep handler test",
			}
			obs, err := runDeepPerformanceHandler(context.Background(), root, target)
			if err != nil {
				t.Fatalf("%s failed: %v", tc.id, err)
			}
			if obs.Operations != int64(tc.iterations) || obs.ThroughputOpsPerSec <= 0 {
				t.Fatalf("%s invalid observation: %#v", tc.id, obs)
			}
			if tc.expectHeap && (obs.PeakHeapBytes == 0 || obs.PeakHeapBytes > 128*1024*1024 || obs.TotalAllocationBytes == 0) {
				t.Fatalf("%s missing heap/alloc metrics: %#v", tc.id, obs)
			}
			if err := validateDeepPerformanceObservation(target, obs); err != nil {
				t.Fatalf("%s validation failed: %v", tc.id, err)
			}
		})
	}
}
