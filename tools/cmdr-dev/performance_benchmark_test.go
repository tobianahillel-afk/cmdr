package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func benchmarkTargetForTest() PerformanceTarget {
	target := validRuntimePerformanceTarget()
	target.EnvironmentID = "PERF-ENV-TEST"
	target.Stages = []string{"pr"}
	target.TriggerPaths = []string{"runtime/a/**"}
	target.Metrics = []PerformanceMetricBudget{{
		ID: "latency-p95", Kind: "latency", Unit: "ms", Aggregation: "p95",
		Comparator: "upper-bound", Budget: 20, MaxRelativeRegressionPercent: 0,
	}}
	return target
}

func latencySamplesMS(values ...float64) []BenchmarkSample {
	var samples []BenchmarkSample
	for _, value := range values {
		samples = append(samples, BenchmarkSample{Measurements: []BenchmarkMeasurement{{
			Kind: "latency", Unit: "ms", Value: value,
		}}})
	}
	return samples
}

func TestAggregateBenchmarkValues(t *testing.T) {
	values := []float64{1, 2, 3, 4, 100}
	cases := map[string]float64{"median": 3, "p95": 100, "batch-mean-p95": 100, "p99": 100, "max": 100, "mean": 22}
	for aggregation, want := range cases {
		got, err := aggregateBenchmarkValues(values, aggregation)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s: got %v want %v", aggregation, got, want)
		}
	}
}

func TestAbsoluteUpperBoundRegressionFails(t *testing.T) {
	target := benchmarkTargetForTest()
	target.Metrics[0].Budget = 5
	_, err := evaluatePerformanceMetrics(target, validPerformanceEnvironment(), latencySamplesMS(6, 7, 8), nil)
	if err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("expected absolute budget failure, got %v", err)
	}
}

func TestAbsoluteLowerBoundRegressionFails(t *testing.T) {
	target := benchmarkTargetForTest()
	target.Metrics[0] = PerformanceMetricBudget{
		ID: "throughput", Kind: "throughput", Unit: "ops/s", Aggregation: "median",
		Comparator: "lower-bound", Budget: 100,
	}
	samples := []BenchmarkSample{
		{Measurements: []BenchmarkMeasurement{{Kind: "throughput", Unit: "ops/s", Value: 80}}},
		{Measurements: []BenchmarkMeasurement{{Kind: "throughput", Unit: "ops/s", Value: 90}}},
		{Measurements: []BenchmarkMeasurement{{Kind: "throughput", Unit: "ops/s", Value: 95}}},
	}
	_, err := evaluatePerformanceMetrics(target, validPerformanceEnvironment(), samples, nil)
	if err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("expected lower-bound failure, got %v", err)
	}
}

func TestRelativeRegressionFails(t *testing.T) {
	target := benchmarkTargetForTest()
	target.Metrics[0].Budget = 100
	target.Metrics[0].Aggregation = "median"
	target.Metrics[0].MaxRelativeRegressionPercent = 10
	baseline := &PerformanceBaseline{MetricValues: map[string]float64{"latency-p95": 10}}
	_, err := evaluatePerformanceMetrics(target, validPerformanceEnvironment(), latencySamplesMS(12, 12, 12), baseline)
	if err == nil || !strings.Contains(err.Error(), "regressed") {
		t.Fatalf("expected relative regression failure, got %v", err)
	}
}

func TestRelativeImprovementPasses(t *testing.T) {
	target := benchmarkTargetForTest()
	target.Metrics[0].Budget = 100
	target.Metrics[0].Aggregation = "median"
	target.Metrics[0].MaxRelativeRegressionPercent = 10
	baseline := &PerformanceBaseline{MetricValues: map[string]float64{"latency-p95": 10}}
	results, err := evaluatePerformanceMetrics(target, validPerformanceEnvironment(), latencySamplesMS(8, 8, 9), baseline)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || !results[0].RelativePass || results[0].RelativeRegressionPercent != 0 {
		t.Fatalf("unexpected relative result: %#v", results)
	}
}

func TestTargetSelectionUsesStageEnvironmentAndChangedPath(t *testing.T) {
	target := benchmarkTargetForTest()
	selected := selectPerformanceTargets([]PerformanceTarget{target}, "pr", "PERF-ENV-TEST", []string{"runtime/a/file.go"})
	if len(selected) != 1 {
		t.Fatalf("expected target selection, got %#v", selected)
	}
	if got := selectPerformanceTargets([]PerformanceTarget{target}, "pr", "PERF-ENV-TEST", []string{"other/file.go"}); len(got) != 0 {
		t.Fatalf("unrelated change selected target: %#v", got)
	}
	if got := selectPerformanceTargets([]PerformanceTarget{target}, "release", "PERF-ENV-TEST", nil); len(got) != 0 {
		t.Fatalf("wrong stage selected target: %#v", got)
	}
}

func TestBenchmarkResultIdentityIsDigestBound(t *testing.T) {
	target := benchmarkTargetForTest()
	env := validPerformanceEnvironment()
	workload := BenchmarkWorkloadDefinition{
		Key: "cmdr-dev-metadata-audit-v1", HandlerKey: "builtin-cmdr-dev-metadata-audit-v1",
		WarmupIterations: 1, SampleCount: 3, MaxSampleDurationMS: 1000,
	}
	result := PerformanceBenchmarkResult{
		TargetID: target.ID, EnvironmentID: env.ID,
		SourceSHA: strings.Repeat("a", 40), Toolchain: "go" + engineeringGoVersion,
		TargetDigest: digestCanonical(target), EnvironmentDigest: digestCanonical(env),
		WorkloadDigest: digestCanonical(workload),
	}
	if result.TargetDigest == "" || result.EnvironmentDigest == "" || result.WorkloadDigest == "" ||
		result.SourceSHA == "" || result.Toolchain == "" {
		t.Fatalf("incomplete result identity: %#v", result)
	}
}

func TestPilotProjectionProbeExecutesRealRuntime(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	probe, cleanup, err := preparePilotProjectionProbe(root)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	observation, err := probe.run(1000, "latency", 0)
	if err != nil {
		t.Fatal(err)
	}
	if observation.Operations != 1000 || observation.NSPerOperation <= 0 {
		t.Fatalf("unexpected pilot projection observation: %#v", observation)
	}
}

func TestEventSearchBenchmarkHandlerFailsClosedBeforeRuntime(t *testing.T) {
	root := t.TempDir()
	workload := BenchmarkWorkloadDefinition{
		Key:                 "event-search-validation-v1",
		HandlerKey:          "builtin-event-search-validation-v1",
		WarmupIterations:    1,
		SampleCount:         1,
		MaxSampleDurationMS: 100,
	}
	_, cleanup, err := prepareBenchmarkHandler(root, workload)
	cleanup()
	if err == nil {
		t.Fatal("expected Event Search benchmark handler to fail closed before runtime materialization")
	}
}

func TestEventInspectionProbeExecutesRealRuntime(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	probe, cleanup, err := prepareEventInspectionProbe(root)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, operation := range []string{"projection", "pivot"} {
		observation, err := probe.run(1000, operation)
		if err != nil {
			t.Fatal(err)
		}
		if observation.Operation != operation || observation.Operations != 1000 || observation.NSPerOperation <= 0 {
			t.Fatalf("unexpected Event Inspection %s observation: %#v", operation, observation)
		}
	}
}

func TestHuntManagementProbeExecutesRealRuntime(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	probe, cleanup, err := prepareHuntManagementProbe(root)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	observation, err := probe.run(1000)
	if err != nil {
		t.Fatal(err)
	}
	if observation.Operation != "projection" || observation.Operations != 1000 || observation.NSPerOperation <= 0 {
		t.Fatalf("unexpected Hunt Management observation: %#v", observation)
	}
}

func TestSelectPerformanceTargetsByID(t *testing.T) {
	targets := []PerformanceTarget{
		{ID: "A", EnvironmentID: "env", Stages: []string{"pr"}},
		{ID: "B", EnvironmentID: "env", Stages: []string{"pr", "on-demand"}},
		{ID: "C", EnvironmentID: "other", Stages: []string{"pr"}},
	}
	selected, err := selectPerformanceTargetsByID(targets, "pr", "env", []string{"B", "A"})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected) != 2 || selected[0].ID != "A" || selected[1].ID != "B" {
		t.Fatalf("unexpected explicit target selection: %#v", selected)
	}
	for _, tc := range []struct {
		name string
		ids  []string
	}{
		{name: "empty", ids: nil},
		{name: "unknown", ids: []string{"missing"}},
		{name: "duplicate", ids: []string{"A", "A"}},
		{name: "wrong environment", ids: []string{"C"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := selectPerformanceTargetsByID(targets, "pr", "env", tc.ids); err == nil {
				t.Fatal("expected explicit selection rejection")
			}
		})
	}
	if _, err := selectPerformanceTargetsByID(targets, "release", "env", []string{"A"}); err == nil {
		t.Fatal("expected stage mismatch rejection")
	}
}

func TestStudioCatalogProbeExecutesRealRuntime(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	probe, cleanup, err := prepareStudioCatalogProbe(root)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	observation, err := probe.run(10)
	if err != nil {
		t.Fatal(err)
	}
	if observation.Operation != "browse-multipage" || observation.Operations != 10 || observation.NSPerOperation <= 0 || len(observation.IndividualLatenciesNS) != 10 {
		t.Fatalf("unexpected Studio Catalog observation: %#v", observation)
	}
}

func TestENG07_IndividualP95VsBatchMeanP95Honesty(t *testing.T) {
	env := validPerformanceEnvironment()
	// Batch-mean-only samples with BatchOperations > 1 MUST NOT satisfy individual p95.
	batchSamples := []BenchmarkSample{
		{Measurements: []BenchmarkMeasurement{{Kind: "latency", Unit: "ms", Value: 2.0, BatchOperations: 1000}}},
		{Measurements: []BenchmarkMeasurement{{Kind: "latency", Unit: "ms", Value: 2.1, BatchOperations: 1000}}},
		{Measurements: []BenchmarkMeasurement{{Kind: "latency", Unit: "ms", Value: 2.2, BatchOperations: 1000}}},
	}
	targetIndividual := benchmarkTargetForTest()
	targetIndividual.Metrics[0].Aggregation = "p95"
	if _, err := evaluatePerformanceMetrics(targetIndividual, env, batchSamples, nil); err == nil || !strings.Contains(err.Error(), "ENG-07") {
		t.Fatalf("expected multi-op batch means claiming individual p95 to fail closed, got: %v", err)
	}

	// Explicitly declaring batch-mean-p95 is transparent and accepted.
	targetBatch := benchmarkTargetForTest()
	targetBatch.Metrics[0].Aggregation = "batch-mean-p95"
	res, err := evaluatePerformanceMetrics(targetBatch, env, batchSamples, nil)
	if err != nil || len(res) != 1 || res[0].Aggregation != "batch-mean-p95" {
		t.Fatalf("expected explicit batch-mean-p95 to succeed, got res=%#v err=%v", res, err)
	}

	// Individual latencies expose tail spikes hidden by batch means: 18 ops at 1ms + 2 tail ops at 50ms
	// has mean 5.9ms (would pass 20ms budget if averaged!), but true individual p95 (rank 19 of 20) is 50ms -> FAILS 20ms budget!
	indiv := make([]float64, 20)
	for i := 0; i < 18; i++ {
		indiv[i] = 1.0
	}
	indiv[18] = 50.0
	indiv[19] = 50.0
	tailSamples := []BenchmarkSample{
		{Measurements: []BenchmarkMeasurement{{Kind: "latency", Unit: "ms", Value: 5.9, BatchOperations: 20, IndividualValues: indiv}}},
	}
	if _, err := evaluatePerformanceMetrics(targetIndividual, env, tailSamples, nil); err == nil || !strings.Contains(err.Error(), "50 ms") {
		t.Fatalf("expected true individual p95 to catch 50ms tail spike hidden by 5.9ms batch mean, got: %v", err)
	}
}

func TestENG08_TransitiveDependencyChangesTriggerDependentBenchmarks(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	_, registry, architecture, err := loadValidatedPerformanceConfiguration(root)
	if err != nil {
		t.Fatal(err)
	}
	hasTarget := func(targets []PerformanceTarget, id string) bool {
		for _, tgt := range targets {
			if tgt.ID == id {
				return true
			}
		}
		return false
	}

	// 1. Changing event-search MUST trigger case-search-workbench, case-queue, hunt-management, saved-query-assets.
	evSel := selectPerformanceTargetsWithArchitecture(registry.Targets, architecture, "pr", defaultCIEnvironment, []string{"product-runtime/event-search/engine.go"})
	for _, want := range []string{
		"PERF-TGT-EVENT-SEARCH-VALIDATION",
		"PERF-TGT-SAVED-QUERY-ASSETS-PROJECTION",
		"PERF-TGT-HUNT-MANAGEMENT-PROJECTION",
		"PERF-TGT-CASE-QUEUE-PROJECTION",
		"PERF-TGT-CASE-SEARCH-WORKBENCH",
	} {
		if !hasTarget(evSel, want) {
			t.Fatalf("event-search change failed to trigger dependent target %s", want)
		}
	}

	// 2. Changing case-queue or investigation-timeline MUST trigger case-search-workbench (and command-investigate-host on-demand).
	cqSel := selectPerformanceTargetsWithArchitecture(registry.Targets, architecture, "pr", defaultCIEnvironment, []string{"product-runtime/case-queue/services.go"})
	if !hasTarget(cqSel, "PERF-TGT-CASE-SEARCH-WORKBENCH") {
		t.Fatal("case-queue change failed to trigger PERF-TGT-CASE-SEARCH-WORKBENCH")
	}
	tlSelPR := selectPerformanceTargetsWithArchitecture(registry.Targets, architecture, "pr", defaultCIEnvironment, []string{"product-runtime/investigation-timeline/projection.go"})
	if !hasTarget(tlSelPR, "PERF-TGT-CASE-SEARCH-WORKBENCH") {
		t.Fatal("investigation-timeline change failed to trigger PERF-TGT-CASE-SEARCH-WORKBENCH")
	}
	tlSelOD := selectPerformanceTargetsWithArchitecture(registry.Targets, architecture, "on-demand", defaultCIEnvironment, []string{"product-runtime/investigation-timeline/projection.go"})
	if !hasTarget(tlSelOD, "PERF-TGT-COMMAND-INVESTIGATE-HOST") {
		t.Fatal("investigation-timeline change failed to trigger PERF-TGT-COMMAND-INVESTIGATE-HOST")
	}

	// 3. Changing platform-settings MUST trigger studio-catalog.
	psSel := selectPerformanceTargetsWithArchitecture(registry.Targets, architecture, "pr", defaultCIEnvironment, []string{"product-runtime/platform-settings/secret_reference_service.go"})
	if !hasTarget(psSel, "PERF-TGT-STUDIO-CATALOG-BROWSE") {
		t.Fatal("platform-settings change failed to trigger PERF-TGT-STUDIO-CATALOG-BROWSE")
	}

	// 4. Changing context-envelope MUST transitively trigger platform-settings, studio-catalog, and case-search-workbench.
	ceSel := selectPerformanceTargetsWithArchitecture(registry.Targets, architecture, "pr", defaultCIEnvironment, []string{"product-runtime/context-envelope/envelope.go"})
	for _, want := range []string{
		"PERF-TGT-PILOT-CONTEXT-PROJECTION",
		"PERF-TGT-PLATFORM-SETTINGS-SECRET-CHECK",
		"PERF-TGT-STUDIO-CATALOG-BROWSE",
		"PERF-TGT-CASE-SEARCH-WORKBENCH",
	} {
		if !hasTarget(ceSel, want) {
			t.Fatalf("context-envelope change failed to transitively trigger %s", want)
		}
	}

	// 5. Unrelated documentation change triggers zero runtime targets.
	docSel := selectPerformanceTargetsWithArchitecture(registry.Targets, architecture, "pr", defaultCIEnvironment, []string{"README.md"})
	if len(docSel) != 0 {
		t.Fatalf("unrelated README.md change unexpectedly selected targets: %#v", docSel)
	}
}

func TestCaseSearchWorkbenchProbeExecutesRealRuntime(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	probe, cleanup, err := prepareCaseSearchWorkbenchProbe(root)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	observation, err := probe.run(1)
	if err != nil {
		t.Fatal(err)
	}
	if observation.Operation != "search" || observation.Operations != 1 || observation.NSPerOperation <= 0 {
		t.Fatalf("unexpected Case Search Workbench observation: %#v", observation)
	}
}

func TestENG07_MixedBatchMeanAndMismatchedIndividualLatenciesFailClosed(t *testing.T) {
	target := benchmarkTargetForTest()
	target.Metrics[0].Aggregation = "p95"
	env := PerformanceEnvironment{ID: "ci-ubuntu-standard", Kind: "shared-ci"}

	// Mixed sample 1 (individual latencies) + sample 2 (batch-mean-only) MUST fail closed instead of dropping sample 2.
	mixedSamples := []BenchmarkSample{
		{Measurements: []BenchmarkMeasurement{{Kind: "latency", Unit: "ms", Value: 1.0, BatchOperations: 4, IndividualValues: []float64{1.0, 1.0, 1.0, 1.0}}}},
		{Measurements: []BenchmarkMeasurement{{Kind: "latency", Unit: "ms", Value: 2.0, BatchOperations: 4}}},
	}
	if _, err := evaluatePerformanceMetrics(target, env, mixedSamples, nil); err == nil {
		t.Fatal("expected mixed batch-mean and individual-latency samples under p95 to fail closed")
	}

	// Individual latency count mismatching batch_operations MUST fail closed.
	mismatchedCount := []BenchmarkSample{
		{Measurements: []BenchmarkMeasurement{{Kind: "latency", Unit: "ms", Value: 1.0, BatchOperations: 4, IndividualValues: []float64{1.0, 1.0}}}},
	}
	if _, err := evaluatePerformanceMetrics(target, env, mismatchedCount, nil); err == nil {
		t.Fatal("expected individual latency count != batch_operations to fail closed")
	}
}
