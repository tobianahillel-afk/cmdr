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

const huntManagementRuntimeModule = "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"

type huntManagementProbe struct {
	moduleRoot string
	binaryPath string
}

func prepareHuntManagementProbe(root string) (huntManagementProbe, func(), error) {
	return prepareHuntManagementProbeContext(context.Background(), root)
}

func prepareHuntManagementProbeContext(ctx context.Context, root string) (huntManagementProbe, func(), error) {
	if _, err := resolveRepoPath(root, "product-runtime/hunt-management", false); err != nil {
		return huntManagementProbe{}, func() {}, fmt.Errorf("hunt-management runtime is not implemented: %w", err)
	}
	tempDir, err := os.MkdirTemp(root, ".cmdr-hunt-management-perf-")
	if err != nil {
		return huntManagementProbe{}, func() {}, err
	}
	cleanup := func() {
		_ = os.RemoveAll(tempDir) // #nosec G703 -- tempDir is created beneath the validated repository root.
	}

	goMod := []byte("module cmdr.local/hunt-management-perf\n\ngo " + engineeringGoVersion +
		"\n\nrequire (\n\t" + huntManagementRuntimeModule + " v0.0.0\n\t" +
		"github.com/tobianahillel-afk/cmdr/product-runtime/event-search v0.0.0 // indirect\n\t" +
		"github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets v0.0.0 // indirect\n)\n\nreplace (\n\t" +
		huntManagementRuntimeModule + " => ../product-runtime/hunt-management\n\t" +
		"github.com/tobianahillel-afk/cmdr/product-runtime/event-search => ../product-runtime/event-search\n\t" +
		"github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets => ../product-runtime/saved-query-assets\n)\n")
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "go.mod"), goMod); err != nil {
		cleanup()
		return huntManagementProbe{}, func() {}, fmt.Errorf("write Hunt Management probe go.mod: %w", err)
	}
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "main.go"), []byte(huntManagementProbeSource)); err != nil {
		cleanup()
		return huntManagementProbe{}, func() {}, fmt.Errorf("write Hunt Management probe source: %w", err)
	}

	binaryName := "hunt-management-perf"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(tempDir, binaryName)
	if _, err := runPerformanceProcessContext(ctx, tempDir, "go", "build", "-trimpath", "-o", binaryPath, "."); err != nil {
		cleanup()
		return huntManagementProbe{}, func() {}, fmt.Errorf("build Hunt Management probe: %w", err)
	}
	return huntManagementProbe{moduleRoot: tempDir, binaryPath: binaryPath}, cleanup, nil
}

func (probe huntManagementProbe) run(iterations int) (pilotProjectionProbeObservation, error) {
	return probe.runMode(context.Background(), iterations, "latency", 0)
}

func (probe huntManagementProbe) runResource(ctx context.Context, iterations int, memoryLimitMiB int) (DeepPerformanceObservation, error) {
	if memoryLimitMiB < 64 || memoryLimitMiB > 8192 {
		return DeepPerformanceObservation{}, fmt.Errorf("Hunt Management resource memory limit must be within 64..8192 MiB")
	}
	observation, err := probe.runMode(ctx, iterations, "resource", memoryLimitMiB)
	if err != nil {
		return DeepPerformanceObservation{}, err
	}
	if observation.PeakHeapBytes == 0 || observation.TotalAllocationBytes == 0 ||
		observation.PeakHeapBytes > uint64(memoryLimitMiB)*1024*1024 {
		return DeepPerformanceObservation{}, fmt.Errorf("invalid Hunt Management resource observation")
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

func (probe huntManagementProbe) runMode(ctx context.Context, iterations int, mode string, memoryLimitMiB int) (pilotProjectionProbeObservation, error) {
	if iterations < 1 || iterations > 10_000_000 {
		return pilotProjectionProbeObservation{}, fmt.Errorf("Hunt Management iterations must be within 1..10000000")
	}
	if mode != "latency" && mode != "resource" {
		return pilotProjectionProbeObservation{}, fmt.Errorf("unknown Hunt Management probe mode %q", mode)
	}
	args := []string{"-iterations", strconv.Itoa(iterations), "-mode", mode}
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
		return observation, fmt.Errorf("decode Hunt Management projection probe: %w", err)
	}
	if observation.Operation != "projection" || observation.Mode != mode ||
		observation.Operations != iterations || observation.ElapsedNS <= 0 ||
		observation.NSPerOperation <= 0 || math.IsNaN(observation.NSPerOperation) ||
		math.IsInf(observation.NSPerOperation, 0) {
		return observation, fmt.Errorf("invalid Hunt Management projection observation")
	}
	return observation, nil
}

const huntManagementProbeSource = `package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"time"

	huntmanagement "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
)

var projectionSink huntmanagement.Result

func main() {
	iterations := flag.Int("iterations", 20000, "operations")
	mode := flag.String("mode", "latency", "latency or resource")
	memoryLimitMiB := flag.Int("memory-limit-mib", 0, "optional Go memory limit for resource mode")
	flag.Parse()
	if *iterations < 1 || *iterations > 10000000 {
		fatal("invalid iterations")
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

	input := huntmanagement.Input{
		TenantRef: "tenant-a",
		AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "env-prod",
		Question: "What explains the suspicious authentication sequence?",
		Scope: "identity and endpoint telemetry",
		TimeStart: "2026-09-28T08:00:00Z",
		TimeEnd: "2026-09-28T09:00:00Z",
		OwnerRef: "owner-1",
		ContributorRefs: []string{"analyst-a", "analyst-b"},
		References: []huntmanagement.Reference{
			{
				Kind: huntmanagement.ReferenceQuery,
				ID: "qry-perf-001",
				TenantRef: "tenant-a",
				AccessDecision: huntmanagement.AccessAllow,
				State: huntmanagement.ReferenceAvailable,
			},
			{
				Kind: huntmanagement.ReferenceSearchJob,
				ID: "job-perf-001",
				TenantRef: "tenant-a",
				AccessDecision: huntmanagement.AccessAllow,
				QueryRef: "qry-perf-001",
				State: huntmanagement.ReferenceAvailable,
			},
			{
				Kind: huntmanagement.ReferenceCase,
				ID: "case-perf-001",
				TenantRef: "tenant-a",
				AccessDecision: huntmanagement.AccessAllow,
				State: huntmanagement.ReferencePartial,
			},
		},
		CorrelationID: "corr-hunt-perf-001",
	}
	preflight := huntmanagement.Project(input)
	if !preflight.Allowed || preflight.Projection == nil {
		fatal("projection preflight failed")
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	peak := before.HeapAlloc

	started := time.Now()
	for i := 0; i < *iterations; i++ {
		projectionSink = huntmanagement.Project(input)
		if *mode == "resource" && i%64 == 0 {
			var sample runtime.MemStats
			runtime.ReadMemStats(&sample)
			if sample.HeapAlloc > peak {
				peak = sample.HeapAlloc
			}
		}
	}
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > peak {
		peak = after.HeapAlloc
	}
	if !projectionSink.Allowed || projectionSink.Projection == nil || elapsed <= 0 {
		fatal("projection sink invalid")
	}
	result := map[string]any{
		"operation": "projection",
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

func fatal(message string) {
	fmt.Fprintln(os.Stderr, message)
	os.Exit(2)
}
`
