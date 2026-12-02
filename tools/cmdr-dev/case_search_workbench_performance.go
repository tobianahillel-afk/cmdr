package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

type caseSearchWorkbenchProbe struct {
	moduleRoot   string
	binaryPath   string
	snapshotPath string
}

type caseSearchWorkbenchReceiptCheck struct {
	Format    string `json:"format"`
	Synthetic bool   `json:"synthetic"`
	CaseID    string `json:"case_id"`
	Job       struct {
		State      string `json:"State"`
		ResultRefs []struct {
			Ref string `json:"Ref"`
		} `json:"ResultRefs"`
	} `json:"job"`
}

func prepareCaseSearchWorkbenchProbe(root string) (caseSearchWorkbenchProbe, func(), error) {
	return prepareCaseSearchWorkbenchProbeContext(context.Background(), root)
}

func prepareCaseSearchWorkbenchProbeContext(ctx context.Context, root string) (caseSearchWorkbenchProbe, func(), error) {
	moduleRoot, err := resolveRepoPath(root, "product-runtime/case-search-workbench", false)
	if err != nil {
		return caseSearchWorkbenchProbe{}, func() {}, fmt.Errorf("case-search-workbench runtime is not implemented: %w", err)
	}
	tempDir, err := os.MkdirTemp(root, ".cmdr-case-search-workbench-perf-")
	if err != nil {
		return caseSearchWorkbenchProbe{}, func() {}, err
	}
	cleanup := func() {
		_ = os.RemoveAll(tempDir) // #nosec G703 -- tempDir is created beneath the validated repository root.
	}

	snapshotPath := filepath.Join(tempDir, "snapshot.json")
	if _, err := writeRepoFile(root, snapshotPath, []byte(caseSearchWorkbenchSyntheticSnapshot)); err != nil {
		cleanup()
		return caseSearchWorkbenchProbe{}, func() {}, fmt.Errorf("write Case Search Workbench snapshot: %w", err)
	}

	binaryName := "case-search-workbench-perf"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(tempDir, binaryName)
	if _, err := runPerformanceProcessContext(ctx, moduleRoot, "go", "build", "-trimpath", "-o", binaryPath, "."); err != nil {
		cleanup()
		return caseSearchWorkbenchProbe{}, func() {}, fmt.Errorf("build Case Search Workbench probe: %w", err)
	}
	return caseSearchWorkbenchProbe{
		moduleRoot:   moduleRoot,
		binaryPath:   binaryPath,
		snapshotPath: snapshotPath,
	}, cleanup, nil
}

func (probe caseSearchWorkbenchProbe) run(iterations int) (pilotProjectionProbeObservation, error) {
	return probe.runMode(context.Background(), iterations, "latency", 0)
}

func (probe caseSearchWorkbenchProbe) runResource(ctx context.Context, iterations, memoryLimitMiB int) (DeepPerformanceObservation, error) {
	if memoryLimitMiB < 64 || memoryLimitMiB > 8192 {
		return DeepPerformanceObservation{}, fmt.Errorf("Case Search Workbench resource memory limit must be within 64..8192 MiB")
	}
	observation, err := probe.runMode(ctx, iterations, "resource", memoryLimitMiB)
	if err != nil {
		return DeepPerformanceObservation{}, err
	}
	result := DeepPerformanceObservation{
		DurationMS:    observation.ElapsedNS / int64(time.Millisecond),
		Operations:    int64(observation.Operations),
		PeakHeapBytes: 0,
	}
	if observation.ElapsedNS > 0 {
		result.ThroughputOpsPerSec = float64(observation.Operations) / (float64(observation.ElapsedNS) / float64(time.Second))
	}
	return result, nil
}

func (probe caseSearchWorkbenchProbe) runMode(ctx context.Context, iterations int, mode string, memoryLimitMiB int) (pilotProjectionProbeObservation, error) {
	if iterations < 1 || iterations > 1000 {
		return pilotProjectionProbeObservation{}, fmt.Errorf("Case Search Workbench iterations must be within 1..1000")
	}
	if mode != "latency" && mode != "resource" {
		return pilotProjectionProbeObservation{}, fmt.Errorf("unknown Case Search Workbench probe mode %q", mode)
	}
	var extraEnv []string
	if mode == "resource" {
		extraEnv = []string{"GOMEMLIMIT=" + strconv.Itoa(memoryLimitMiB) + "MiB"}
	}
	args := []string{
		"-snapshot", probe.snapshotPath,
		"-principal", "analyst-a",
		"-case", "case-a",
		"-query", "sensor",
		"-from", "2026-10-01T09:00:00Z",
		"-to", "2026-10-01T11:00:00Z",
	}
	started := time.Now()
	for i := 0; i < iterations; i++ {
		output, err := runPerformanceProcessContextWithEnv(ctx, probe.moduleRoot, extraEnv, probe.binaryPath, args...)
		if err != nil {
			return pilotProjectionProbeObservation{}, err
		}
		var receipt caseSearchWorkbenchReceiptCheck
		if err := json.Unmarshal([]byte(output), &receipt); err != nil {
			return pilotProjectionProbeObservation{}, fmt.Errorf("decode Case Search Workbench receipt: %w", err)
		}
		if receipt.Format != "cmdr-local-authorized-case-search-job-v1" || !receipt.Synthetic ||
			receipt.CaseID != "case-a" || receipt.Job.State != "completed" || len(receipt.Job.ResultRefs) != 2 {
			return pilotProjectionProbeObservation{}, fmt.Errorf("invalid Case Search Workbench receipt")
		}
	}
	elapsed := time.Since(started)
	if elapsed <= 0 {
		return pilotProjectionProbeObservation{}, fmt.Errorf("non-positive Case Search Workbench elapsed time")
	}
	nsPerOp := float64(elapsed.Nanoseconds()) / float64(iterations)
	if math.IsNaN(nsPerOp) || math.IsInf(nsPerOp, 0) {
		return pilotProjectionProbeObservation{}, fmt.Errorf("invalid Case Search Workbench latency calculation")
	}
	return pilotProjectionProbeObservation{
		Operation:      "search",
		Mode:           mode,
		Operations:     iterations,
		ElapsedNS:      elapsed.Nanoseconds(),
		NSPerOperation: nsPerOp,
	}, nil
}

const caseSearchWorkbenchSyntheticSnapshot = `{
  "Principals": [
    {"ID": "analyst-a", "Tenant": "tenant-a", "Environment": "lab"}
  ],
  "Cases": [
    {"ID": "case-a", "Tenant": "tenant-a", "Environment": "lab", "Readers": ["analyst-a"], "EntryIDs": ["allowed-early", "allowed-late"]}
  ],
  "Entries": [
    {"CaseID": "case-a", "Readers": ["analyst-a"], "Value": {"id": "allowed-early", "tenant": "tenant-a", "kind": "observed", "source_time": "2026-10-01T10:00:00Z", "timezone": "+00:00", "source_ref": "telemetry-early", "provenance": "sensor-dns", "version": 1}},
    {"CaseID": "case-a", "Readers": ["analyst-a"], "Value": {"id": "allowed-late", "tenant": "tenant-a", "kind": "observed", "source_time": "2026-10-01T10:10:00Z", "timezone": "+00:00", "source_ref": "telemetry-late", "provenance": "sensor-auth", "version": 1}}
  ],
  "Sources": [
    {"Identity": {"Reference": "telemetry-early", "Kind": "telemetry-event", "ObjectID": "event-early", "Tenant": "tenant-a", "Environment": "lab", "CaseID": "case-a"}, "Readers": ["analyst-a"], "Preview": "private permitted telemetry payload"},
    {"Identity": {"Reference": "telemetry-late", "Kind": "telemetry-event", "ObjectID": "event-late", "Tenant": "tenant-a", "Environment": "lab", "CaseID": "case-a"}, "Readers": ["analyst-a"], "Preview": "private permitted late payload"}
  ]
}`
