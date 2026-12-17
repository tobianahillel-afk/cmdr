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

const savedQueryAssetsRuntimeModule = "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"

type savedQueryAssetsProbe struct {
	moduleRoot string
	binaryPath string
}

func prepareSavedQueryAssetsProbe(root string) (savedQueryAssetsProbe, func(), error) {
	return prepareSavedQueryAssetsProbeContext(context.Background(), root)
}

func prepareSavedQueryAssetsProbeContext(ctx context.Context, root string) (savedQueryAssetsProbe, func(), error) {
	if _, err := resolveRepoPath(root, "product-runtime/saved-query-assets", false); err != nil {
		return savedQueryAssetsProbe{}, func() {}, fmt.Errorf("saved-query-assets runtime is not implemented: %w", err)
	}
	tempDir, err := os.MkdirTemp(root, ".cmdr-saved-query-assets-perf-")
	if err != nil {
		return savedQueryAssetsProbe{}, func() {}, err
	}
	cleanup := func() {
		_ = os.RemoveAll(tempDir) // #nosec G703 -- tempDir is created beneath the validated repository root.
	}

	goMod := []byte("module cmdr.local/saved-query-assets-perf\n\ngo " + engineeringGoVersion +
		"\n\nrequire (\n\t" + savedQueryAssetsRuntimeModule + " v0.0.0\n\t" +
		"github.com/tobianahillel-afk/cmdr/product-runtime/event-search v0.0.0 // indirect\n)\n\nreplace (\n\t" +
		savedQueryAssetsRuntimeModule + " => ../product-runtime/saved-query-assets\n\t" +
		"github.com/tobianahillel-afk/cmdr/product-runtime/event-search => ../product-runtime/event-search\n)\n")
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "go.mod"), goMod); err != nil {
		cleanup()
		return savedQueryAssetsProbe{}, func() {}, fmt.Errorf("write Saved Query Assets probe go.mod: %w", err)
	}
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "main.go"), []byte(savedQueryAssetsProbeSource)); err != nil {
		cleanup()
		return savedQueryAssetsProbe{}, func() {}, fmt.Errorf("write Saved Query Assets probe source: %w", err)
	}

	binaryName := "saved-query-assets-perf"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(tempDir, binaryName)
	if _, err := runPerformanceProcessContext(ctx, tempDir, "go", "build", "-trimpath", "-o", binaryPath, "."); err != nil {
		cleanup()
		return savedQueryAssetsProbe{}, func() {}, fmt.Errorf("build Saved Query Assets probe: %w", err)
	}
	return savedQueryAssetsProbe{moduleRoot: tempDir, binaryPath: binaryPath}, cleanup, nil
}

func (probe savedQueryAssetsProbe) run(iterations int, operation string) (pilotProjectionProbeObservation, error) {
	return probe.runMode(context.Background(), iterations, operation, "latency", 0)
}

func (probe savedQueryAssetsProbe) runResource(ctx context.Context, iterations int, operation string, memoryLimitMiB int) (DeepPerformanceObservation, error) {
	if memoryLimitMiB < 64 || memoryLimitMiB > 8192 {
		return DeepPerformanceObservation{}, fmt.Errorf("Saved Query Assets resource memory limit must be within 64..8192 MiB")
	}
	observation, err := probe.runMode(ctx, iterations, operation, "resource", memoryLimitMiB)
	if err != nil {
		return DeepPerformanceObservation{}, err
	}
	if observation.PeakHeapBytes == 0 || observation.TotalAllocationBytes == 0 ||
		observation.PeakHeapBytes > uint64(memoryLimitMiB)*1024*1024 {
		return DeepPerformanceObservation{}, fmt.Errorf("invalid Saved Query Assets %s resource observation", operation)
	}
	result := DeepPerformanceObservation{
		DurationMS:           observation.ElapsedNS / int64(time.Millisecond),
		PeakHeapBytes:        observation.PeakHeapBytes,
		TotalAllocationBytes: observation.TotalAllocationBytes,
		Operations:           int64(observation.Operations),
	}
	if observation.ElapsedNS > 0 {
		result.ThroughputOpsPerSec = float64(observation.Operations) / (float64(observation.ElapsedNS) / float64(time.Second))
	}
	return result, nil
}

func (probe savedQueryAssetsProbe) runMode(ctx context.Context, iterations int, operation, mode string, memoryLimitMiB int) (pilotProjectionProbeObservation, error) {
	if iterations < 1 || iterations > 10_000_000 {
		return pilotProjectionProbeObservation{}, fmt.Errorf("Saved Query Assets iterations must be within 1..10000000")
	}
	if operation != "projection" && operation != "handoff" {
		return pilotProjectionProbeObservation{}, fmt.Errorf("unknown Saved Query Assets probe operation %q", operation)
	}
	if mode != "latency" && mode != "resource" {
		return pilotProjectionProbeObservation{}, fmt.Errorf("unknown Saved Query Assets probe mode %q", mode)
	}
	args := []string{
		"-iterations", strconv.Itoa(iterations),
		"-operation", operation,
		"-mode", mode,
	}
	if mode == "resource" {
		args = append(args, "-memory-limit-mib", strconv.Itoa(memoryLimitMiB))
	}
	output, err := runPerformanceProcessContext(
		ctx,
		probe.moduleRoot,
		probe.binaryPath,
		args...,
	)
	if err != nil {
		return pilotProjectionProbeObservation{}, err
	}
	var observation pilotProjectionProbeObservation
	if err := json.Unmarshal([]byte(output), &observation); err != nil {
		return observation, fmt.Errorf("decode Saved Query Assets %s probe: %w", operation, err)
	}
	if observation.Operation != operation || observation.Mode != mode ||
		observation.Operations != iterations || observation.ElapsedNS <= 0 ||
		observation.NSPerOperation <= 0 || math.IsNaN(observation.NSPerOperation) ||
		math.IsInf(observation.NSPerOperation, 0) {
		return observation, fmt.Errorf("invalid Saved Query Assets %s observation", operation)
	}
	return observation, nil
}

const savedQueryAssetsProbeSource = `package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"time"

	savedqueryassets "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
)

var projectionSink savedqueryassets.Result
var handoffSink savedqueryassets.HandoffResult

func main() {
	iterations := flag.Int("iterations", 20000, "operations")
	operation := flag.String("operation", "projection", "projection or handoff")
	mode := flag.String("mode", "latency", "latency or resource")
	memoryLimitMiB := flag.Int("memory-limit-mib", 0, "optional Go memory limit for resource mode")
	flag.Parse()
	if *iterations < 1 || *iterations > 10000000 {
		fatal("invalid iterations")
	}
	if *operation != "projection" && *operation != "handoff" {
		fatal("invalid operation")
	}
	if *mode != "latency" && *mode != "resource" {
		fatal("invalid mode")
	}
	if *mode == "latency" && *memoryLimitMiB != 0 {
		fatal("latency mode does not accept memory-limit-mib")
	}
	if *mode == "resource" {
		if *memoryLimitMiB < 64 || *memoryLimitMiB > 8192 {
			fatal("resource memory-limit-mib must be within 64..8192")
		}
		previous := debug.SetMemoryLimit(int64(*memoryLimitMiB) * 1024 * 1024)
		defer debug.SetMemoryLimit(previous)
	}

	input := validInput()
	projected := savedqueryassets.Project(input)
	if !projected.Allowed || projected.Projection == nil || !projected.HandoffEligible {
		fatal("projection preflight failed")
	}
	handoffInput := savedqueryassets.HandoffInput{
		TenantRef: "tenant-a",
		EnvironmentRef: "env-prod",
		ParameterValues: []savedqueryassets.ParameterValue{
			{Name: "hostname", OpaqueValue: []byte("host-17")},
			{Name: "window", OpaqueValue: []byte("15m")},
		},
	}
	preflightHandoff := savedqueryassets.BuildExecutionHandoff(projected, handoffInput)
	if !preflightHandoff.Allowed || preflightHandoff.Draft == nil {
		fatal("handoff preflight failed")
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	peak := before.HeapAlloc

	started := time.Now()
	switch *operation {
	case "projection":
		for i := 0; i < *iterations; i++ {
			projectionSink = savedqueryassets.Project(input)
			if *mode == "resource" && i%64 == 0 {
				var sample runtime.MemStats
				runtime.ReadMemStats(&sample)
				if sample.HeapAlloc > peak {
					peak = sample.HeapAlloc
				}
			}
		}
		if !projectionSink.Allowed || projectionSink.Projection == nil {
			fatal("projection sink invalid")
		}
	case "handoff":
		for i := 0; i < *iterations; i++ {
			handoffSink = savedqueryassets.BuildExecutionHandoff(projected, handoffInput)
			if *mode == "resource" && i%64 == 0 {
				var sample runtime.MemStats
				runtime.ReadMemStats(&sample)
				if sample.HeapAlloc > peak {
					peak = sample.HeapAlloc
				}
			}
		}
		if !handoffSink.Allowed || handoffSink.Draft == nil ||
			handoffSink.SearchJobCreated || handoffSink.SearchJobExecuted {
			fatal("handoff sink invalid")
		}
	}
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > peak {
		peak = after.HeapAlloc
	}
	if elapsed <= 0 {
		fatal("invalid elapsed time")
	}
	result := map[string]any{
		"operation": *operation,
		"mode": *mode,
		"operations": *iterations,
		"elapsed_ns": elapsed.Nanoseconds(),
		"ns_per_operation": float64(elapsed.Nanoseconds()) / float64(*iterations),
		"peak_heap_bytes": peak,
		"total_allocation_bytes": after.TotalAlloc - before.TotalAlloc,
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		fatal(err.Error())
	}
}

func validInput() savedqueryassets.Input {
	return savedqueryassets.Input{
		TenantRef: "tenant-a",
		AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod",
		AssetID: "asset-perf-001",
		AssetKind: savedqueryassets.AssetSavedSearch,
		AssetAccessDecision: savedqueryassets.AccessAllow,
		QueryRef: "qry-perf-001",
		QueryTenantRef: "tenant-a",
		QueryVersion: "version-7",
		QueryAccessDecision: savedqueryassets.AccessAllow,
		AuthorRef: "analyst-perf-1",
		ValidationState: savedqueryassets.ValidationValidated,
		ParameterNames: []string{"hostname", "window"},
		Sources: []savedqueryassets.Source{{
			ID: "source-edr",
			TenantRef: "tenant-a",
			State: savedqueryassets.SourceAvailable,
			Fields: []savedqueryassets.Field{
				{Name: "host.name", State: savedqueryassets.FieldAvailable},
				{Name: "event.action", State: savedqueryassets.FieldAvailable},
			},
		}},
	}
}

func fatal(message string) {
	fmt.Fprintln(os.Stderr, message)
	os.Exit(2)
}
`
