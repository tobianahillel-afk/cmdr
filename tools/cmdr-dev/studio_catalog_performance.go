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

const studioCatalogRuntimeModule = "github.com/tobianahillel-afk/cmdr/product-runtime/studio-catalog"

type studioCatalogProbe struct {
	moduleRoot string
	binaryPath string
}

func prepareStudioCatalogProbe(root string) (studioCatalogProbe, func(), error) {
	return prepareStudioCatalogProbeContext(context.Background(), root)
}

func prepareStudioCatalogProbeContext(ctx context.Context, root string) (studioCatalogProbe, func(), error) {
	if _, err := resolveRepoPath(root, "product-runtime/studio-catalog", false); err != nil {
		return studioCatalogProbe{}, func() {}, fmt.Errorf("studio-catalog runtime is not implemented: %w", err)
	}
	tempDir, err := os.MkdirTemp(root, ".cmdr-studio-catalog-perf-")
	if err != nil {
		return studioCatalogProbe{}, func() {}, err
	}
	cleanup := func() {
		_ = os.RemoveAll(tempDir) // #nosec G703 -- tempDir is created beneath the validated repository root.
	}

	goMod := []byte("module cmdr.local/studio-catalog-perf\n\ngo " + engineeringGoVersion +
		"\n\nrequire (\n\t" + studioCatalogRuntimeModule + " v0.0.0\n\t" +
		"github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings v0.0.0 // indirect\n\t" +
		"github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope v0.0.0 // indirect\n)\n\nreplace " +
		studioCatalogRuntimeModule + " => ../product-runtime/studio-catalog\n\nreplace " +
		"github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings => ../product-runtime/platform-settings\n\nreplace " +
		"github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope => ../product-runtime/context-envelope\n")
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "go.mod"), goMod); err != nil {
		cleanup()
		return studioCatalogProbe{}, func() {}, fmt.Errorf("write Studio Catalog probe go.mod: %w", err)
	}
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "main.go"), []byte(studioCatalogProbeSource)); err != nil {
		cleanup()
		return studioCatalogProbe{}, func() {}, fmt.Errorf("write Studio Catalog probe source: %w", err)
	}

	binaryName := "studio-catalog-perf"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(tempDir, binaryName)
	if _, err := runPerformanceProcessContext(ctx, tempDir, "go", "build", "-trimpath", "-o", binaryPath, "."); err != nil {
		cleanup()
		return studioCatalogProbe{}, func() {}, fmt.Errorf("build Studio Catalog probe: %w", err)
	}
	return studioCatalogProbe{moduleRoot: tempDir, binaryPath: binaryPath}, cleanup, nil
}

func (probe studioCatalogProbe) run(iterations int) (pilotProjectionProbeObservation, error) {
	return probe.runMode(context.Background(), iterations, "latency", 0)
}

func (probe studioCatalogProbe) runResource(ctx context.Context, iterations, memoryLimitMiB int) (DeepPerformanceObservation, error) {
	if memoryLimitMiB < 64 || memoryLimitMiB > 8192 {
		return DeepPerformanceObservation{}, fmt.Errorf("Studio Catalog resource memory limit must be within 64..8192 MiB")
	}
	observation, err := probe.runMode(ctx, iterations, "resource", memoryLimitMiB)
	if err != nil {
		return DeepPerformanceObservation{}, err
	}
	if observation.PeakHeapBytes == 0 || observation.TotalAllocationBytes == 0 ||
		observation.PeakHeapBytes > uint64(memoryLimitMiB)*1024*1024 {
		return DeepPerformanceObservation{}, fmt.Errorf("invalid Studio Catalog resource observation")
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

func (probe studioCatalogProbe) runMode(ctx context.Context, iterations int, mode string, memoryLimitMiB int) (pilotProjectionProbeObservation, error) {
	if iterations < 1 || iterations > 10_000_000 {
		return pilotProjectionProbeObservation{}, fmt.Errorf("Studio Catalog iterations must be within 1..10000000")
	}
	if mode != "latency" && mode != "resource" {
		return pilotProjectionProbeObservation{}, fmt.Errorf("unknown Studio Catalog probe mode %q", mode)
	}
	args := []string{"-iterations", strconv.Itoa(iterations), "-mode", mode}
	if mode == "resource" {
		args = append(args, "-memory-limit-mib", strconv.Itoa(memoryLimitMiB))
	}
	output, err := runPerformanceProcessContext(ctx, probe.moduleRoot, probe.binaryPath, args...)
	if err != nil {
		return pilotProjectionProbeObservation{}, err
	}
	var observation pilotProjectionProbeObservation
	if err := json.Unmarshal([]byte(output), &observation); err != nil {
		return observation, fmt.Errorf("decode Studio Catalog browse probe: %w", err)
	}
	if observation.Operation != "browse" || observation.Mode != mode ||
		observation.Operations != iterations || observation.ElapsedNS <= 0 ||
		observation.NSPerOperation <= 0 || math.IsNaN(observation.NSPerOperation) ||
		math.IsInf(observation.NSPerOperation, 0) {
		return observation, fmt.Errorf("invalid Studio Catalog browse observation")
	}
	return observation, nil
}

const studioCatalogProbeSource = `package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"time"

	studiocatalog "github.com/tobianahillel-afk/cmdr/product-runtime/studio-catalog"
)

var browseSink *studiocatalog.BrowseResponse

func main() {
	iterations := flag.Int("iterations", 2000, "operations")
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

	ctx := context.Background()
	store := studiocatalog.NewInMemoryStore()
	baseTime := time.Date(2026, time.October, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 25; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		asset := &studiocatalog.Asset{
			ID:                 fmt.Sprintf("skill-perf-%03d", i),
			TenantID:           "tenant-perf",
			EnvironmentID:      "env-prod",
			Type:               studiocatalog.AssetKindSkill,
			Name:               fmt.Sprintf("perf-skill-%03d", i),
			DisplayName:        fmt.Sprintf("Performance Skill %03d", i),
			Description:        "Bounded synthetic Studio Catalog asset",
			Tags:               []string{"triage", "perf"},
			Owner:              studiocatalog.Owner{OwnerID: "owner-1", OwnerName: "SecOps", OwnerType: "team", DisplayName: "SecOps"},
			Contributors:       []string{"analyst-1"},
			Version:            studiocatalog.VersionInfo{VersionID: "v1", SemVer: "1.0.0", CreatedAt: ts, IsImmutable: true},
			LifecycleState:     studiocatalog.LifecycleStatePublished,
			FunctionalState:    studiocatalog.FunctionalStateReady,
			DeliveryMode:       studiocatalog.DeliveryModeDelivered,
			ExecutionClass:     "deterministic",
			RiskClassification: studiocatalog.RiskClassificationLow,
			CreatedAt:          ts,
			UpdatedAt:          ts,
		}
		if err := store.Put(ctx, asset); err != nil {
			fatal(err.Error())
		}
	}
	svc := studiocatalog.NewCatalogService(store)
	auth := studiocatalog.NewAuthContext(
		"analyst-perf",
		"tenant-perf",
		[]string{"tenant-perf"},
		studiocatalog.PermStudioLibraryRead,
		studiocatalog.PermStudioSkillRead,
	).WithEnvironment("env-prod", "env-prod")
	req := studiocatalog.BrowseRequest{
		TenantRef:     "tenant-perf",
		Limit:         25,
		SortField:     "updated_at",
		SortDirection: "desc",
	}
	preflight, err := svc.Browse(ctx, auth, req)
	if err != nil || preflight == nil || len(preflight.Items) != 25 || preflight.Pagination.TotalCount != 25 {
		fatal("browse preflight failed")
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	peak := before.HeapAlloc

	started := time.Now()
	for i := 0; i < *iterations; i++ {
		resp, err := svc.Browse(ctx, auth, req)
		if err != nil {
			fatal(err.Error())
		}
		browseSink = resp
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
	if browseSink == nil || len(browseSink.Items) != 25 || elapsed <= 0 {
		fatal("browse sink invalid")
	}

	result := map[string]any{
		"operation":              "browse",
		"mode":                   *mode,
		"operations":             *iterations,
		"elapsed_ns":             elapsed.Nanoseconds(),
		"ns_per_operation":       float64(elapsed.Nanoseconds()) / float64(*iterations),
		"peak_heap_bytes":        peak,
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
