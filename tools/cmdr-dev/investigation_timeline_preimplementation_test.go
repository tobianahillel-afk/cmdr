package main

import (
	"context"
	"path/filepath"
	"testing"
)

func TestInvestigationTimelineNavigationExecutesRealRuntime(t *testing.T) {
	const key = "builtin-investigation-timeline-navigation-v1"
	if !knownBenchmarkHandlerKeys[key] || !knownDeepPerformanceHandlerKeys[key] {
		t.Fatalf("missing explicit handler allowlist %s", key)
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	sampleHandler, cleanup, err := prepareBenchmarkHandler(root, BenchmarkWorkloadDefinition{HandlerKey: key})
	if err != nil {
		t.Fatalf("prepare benchmark %s failed: %v", key, err)
	}
	defer cleanup()
	sample, err := sampleHandler()
	if err != nil {
		t.Fatalf("benchmark %s sample failed: %v", key, err)
	}
	if len(sample.Measurements) != 1 || sample.Measurements[0].Kind != "latency" || sample.Measurements[0].Value <= 0 {
		t.Fatalf("unexpected benchmark %s sample: %#v", key, sample)
	}

	target := DeepPerformanceTarget{
		ID:                  "PERF-DEEP-INV-TIMELINE-NAVIGATION",
		PerformanceTargetID: "PERF-TGT-INV-TIMELINE-NAVIGATION",
		Kind:                "resource",
		HandlerKey:          key,
		Stages:              []string{"nightly", "release", "on-demand"},
		TriggerPaths:        []string{"product-runtime/investigation-timeline/**"},
		TimeoutSeconds:      30,
		MemoryLimitMiB:      128,
		Concurrency:         1,
		Iterations:          200,
		Rationale:           "real Investigation Timeline navigation deep-handler test",
	}
	observation, err := runDeepPerformanceHandler(context.Background(), root, target)
	if err != nil {
		t.Fatalf("deep benchmark %s failed: %v", key, err)
	}
	if observation.Operations != int64(target.Iterations) || observation.PeakHeapBytes == 0 ||
		observation.PeakHeapBytes > 128*1024*1024 || observation.TotalAllocationBytes == 0 ||
		observation.ThroughputOpsPerSec <= 0 {
		t.Fatalf("unexpected deep %s observation: %#v", key, observation)
	}
	if err := validateDeepPerformanceObservation(target, observation); err != nil {
		t.Fatalf("deep %s observation failed validation: %v", key, err)
	}
}
