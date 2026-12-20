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

func (probe studioCatalogProbe) run(iterations int) (individualLatencyProbeObservation, error) {
	return probe.runMode(context.Background(), iterations, "latency", 0, 1)
}

func (probe studioCatalogProbe) runResource(ctx context.Context, iterations, memoryLimitMiB int) (DeepPerformanceObservation, error) {
	return probe.runResourceConcurrent(ctx, iterations, memoryLimitMiB, 4)
}

func (probe studioCatalogProbe) runResourceConcurrent(ctx context.Context, iterations, memoryLimitMiB, concurrency int) (DeepPerformanceObservation, error) {
	if memoryLimitMiB < 64 || memoryLimitMiB > 8192 {
		return DeepPerformanceObservation{}, fmt.Errorf("Studio Catalog resource memory limit must be within 64..8192 MiB")
	}
	if concurrency < 1 || concurrency > 64 {
		concurrency = 1
	}
	observation, err := probe.runMode(ctx, iterations, "resource", memoryLimitMiB, concurrency)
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

func (probe studioCatalogProbe) runMode(ctx context.Context, iterations int, mode string, memoryLimitMiB, concurrency int) (individualLatencyProbeObservation, error) {
	if iterations < 1 || iterations > 10_000_000 {
		return individualLatencyProbeObservation{}, fmt.Errorf("Studio Catalog iterations must be within 1..10000000")
	}
	if mode != "latency" && mode != "resource" {
		return individualLatencyProbeObservation{}, fmt.Errorf("unknown Studio Catalog probe mode %q", mode)
	}
	if concurrency < 1 || concurrency > 64 {
		return individualLatencyProbeObservation{}, fmt.Errorf("Studio Catalog concurrency must be within 1..64")
	}
	args := []string{
		"-iterations", strconv.Itoa(iterations),
		"-mode", mode,
		"-concurrency", strconv.Itoa(concurrency),
	}
	if mode == "resource" {
		args = append(args, "-memory-limit-mib", strconv.Itoa(memoryLimitMiB))
	}
	output, err := runPerformanceProcessContext(ctx, probe.moduleRoot, probe.binaryPath, args...)
	if err != nil {
		return individualLatencyProbeObservation{}, err
	}
	var observation individualLatencyProbeObservation
	if err := json.Unmarshal([]byte(output), &observation); err != nil {
		return observation, fmt.Errorf("decode Studio Catalog browse probe: %w", err)
	}
	if observation.Operation != "browse-multipage" || observation.Mode != mode ||
		observation.Operations != iterations || observation.ElapsedNS <= 0 ||
		observation.NSPerOperation <= 0 || math.IsNaN(observation.NSPerOperation) ||
		math.IsInf(observation.NSPerOperation, 0) {
		return observation, fmt.Errorf("invalid Studio Catalog browse observation")
	}
	if mode == "latency" && len(observation.IndividualLatenciesNS) != iterations {
		return observation, fmt.Errorf("Studio Catalog latency probe must report %d individual operation latencies, got %d", iterations, len(observation.IndividualLatenciesNS))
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
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	studiocatalog "github.com/tobianahillel-afk/cmdr/product-runtime/studio-catalog"
)

var browseSink *studiocatalog.BrowseResponse

func makeAsset(id, tenant, env string, kind studiocatalog.AssetKind, ts time.Time) *studiocatalog.Asset {
	return &studiocatalog.Asset{
		ID:                 id,
		TenantID:           tenant,
		EnvironmentID:      env,
		Type:               kind,
		Name:               "asset-" + id,
		DisplayName:        "Perf Asset " + id,
		Description:        "Bounded synthetic multi-tenant/env/kind Studio Catalog asset",
		Tags:               []string{"triage", "perf", string(kind)},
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
}

func seedRealisticCatalog(ctx context.Context, store studiocatalog.Store) {
	baseTime := time.Date(2026, time.October, 1, 10, 0, 0, 0, time.UTC)
	seq := 0
	put := func(tenant, env string, kind studiocatalog.AssetKind) {
		seq++
		ts := baseTime.Add(time.Duration(seq) * time.Second)
		id := fmt.Sprintf("asset-%03d-%s", seq, string(kind))
		if err := store.Put(ctx, makeAsset(id, tenant, env, kind, ts)); err != nil {
			fatal(err.Error())
		}
	}
	// 240 total assets across 4 tenants, 3 environments, 4 asset kinds:
	// - 60 visible to caller (tenant-perf-a, env-prod, skill/tool) -> 3 real cursor pages at Limit=20
	for i := 0; i < 30; i++ {
		put("tenant-perf-a", "env-prod", studiocatalog.AssetKindSkill)
		put("tenant-perf-a", "env-prod", studiocatalog.AssetKindTool)
	}
	// - 60 hidden/unpermitted in same tenant+env (workflow/automation_agent)
	for i := 0; i < 30; i++ {
		put("tenant-perf-a", "env-prod", studiocatalog.AssetKindWorkflow)
		put("tenant-perf-a", "env-prod", studiocatalog.AssetKindAutomationAgent)
	}
	// - 60 same-tenant other environments (env-staging, env-dev)
	for i := 0; i < 30; i++ {
		put("tenant-perf-a", "env-staging", studiocatalog.AssetKindSkill)
		put("tenant-perf-a", "env-dev", studiocatalog.AssetKindTool)
	}
	// - 60 foreign tenants (tenant-perf-b, tenant-perf-c, tenant-perf-d)
	for _, foreign := range []string{"tenant-perf-b", "tenant-perf-c", "tenant-perf-d"} {
		for i := 0; i < 10; i++ {
			put(foreign, "env-prod", studiocatalog.AssetKindSkill)
			put(foreign, "env-prod", studiocatalog.AssetKindTool)
		}
	}
}

func traverseThreePages(ctx context.Context, svc studiocatalog.CatalogService, auth studiocatalog.AuthContext) *studiocatalog.BrowseResponse {
	cursor := ""
	seen := make(map[string]bool, 60)
	var lastResp *studiocatalog.BrowseResponse
	for page := 1; page <= 3; page++ {
		req := studiocatalog.BrowseRequest{
			TenantRef:     "tenant-perf-a",
			Limit:         20,
			Cursor:        cursor,
			SortField:     "updated_at",
			SortDirection: "desc",
		}
		resp, err := svc.Browse(ctx, auth, req)
		if err != nil {
			fatal(err.Error())
		}
		if resp == nil || len(resp.Items) != 20 || resp.Pagination.TotalCount != 60 {
			fatal(fmt.Sprintf("page %d unexpected count: items=%d total=%d", page, len(resp.Items), resp.Pagination.TotalCount))
		}
		for _, item := range resp.Items {
			if item.TenantID != "tenant-perf-a" || item.EnvironmentID != "env-prod" ||
				(item.Type != studiocatalog.AssetKindSkill && item.Type != studiocatalog.AssetKindTool) {
				fatal(fmt.Sprintf("scope or permission filter leak on page %d: %s/%s/%s", page, item.TenantID, item.EnvironmentID, item.Type))
			}
			if seen[item.ID] {
				fatal("duplicate item across cursor pages: " + item.ID)
			}
			seen[item.ID] = true
		}
		if page < 3 {
			if !resp.Pagination.HasMore || resp.Pagination.CursorNext == "" {
				fatal(fmt.Sprintf("page %d missing next cursor", page))
			}
			cursor = resp.Pagination.CursorNext
		} else if resp.Pagination.HasMore {
			fatal("final page unexpectedly reported has_more=true")
		}
		lastResp = resp
	}
	if len(seen) != 60 {
		fatal(fmt.Sprintf("expected 60 unique visible assets across 3 pages, got %d", len(seen)))
	}
	return lastResp
}

func main() {
	iterations := flag.Int("iterations", 40, "3-page browse traversal operations")
	mode := flag.String("mode", "latency", "latency or resource")
	memoryLimitMiB := flag.Int("memory-limit-mib", 0, "optional Go memory limit for resource mode")
	concurrency := flag.Int("concurrency", 1, "concurrent worker count for resource mode")
	flag.Parse()
	if *iterations < 1 || *iterations > 10000000 {
		fatal("invalid iterations")
	}
	if *mode != "latency" && *mode != "resource" {
		fatal("invalid mode")
	}
	if *concurrency < 1 || *concurrency > 64 {
		fatal("invalid concurrency")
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
	auth := studiocatalog.NewAuthContext(
		"analyst-perf",
		"tenant-perf-a",
		[]string{"tenant-perf-a"},
		studiocatalog.PermStudioLibraryRead,
		studiocatalog.PermStudioSkillRead,
	).WithEnvironment("env-prod", "env-prod")

	// Exercise real durable FileCatalogStore reload path on preflight so durable
	// serialization/filtering is verified alongside the main multi-page benchmark.
	durableDir, err := os.MkdirTemp("", "cmdr-studio-perf-durable-*")
	if err != nil {
		fatal(err.Error())
	}
	defer func() { _ = os.RemoveAll(durableDir) }()
	durablePath := filepath.Join(durableDir, "catalog.json")
	durableStore, err := studiocatalog.NewFileCatalogStore(durablePath)
	if err != nil {
		fatal(err.Error())
	}
	seedRealisticCatalog(ctx, durableStore)
	reloadedStore, err := studiocatalog.NewFileCatalogStore(durablePath)
	if err != nil {
		fatal(err.Error())
	}
	svc := studiocatalog.NewCatalogService(reloadedStore)
	preflight := traverseThreePages(ctx, svc, auth)
	if preflight == nil || len(preflight.Items) != 20 {
		fatal("durable multi-page browse preflight failed")
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	peak := before.HeapAlloc

	var individualLatencies []int64
	started := time.Now()
	if *mode == "latency" {
		individualLatencies = make([]int64, *iterations)
		for i := 0; i < *iterations; i++ {
			opStart := time.Now()
			resp := traverseThreePages(ctx, svc, auth)
			opElapsed := time.Since(opStart).Nanoseconds()
			if opElapsed <= 0 {
				opElapsed = 1
			}
			individualLatencies[i] = opElapsed
			browseSink = resp
		}
	} else {
		var completed atomic.Int64
		var wg sync.WaitGroup
		var peakMu sync.Mutex
		workers := *concurrency
		if workers > *iterations {
			workers = *iterations
		}
		perWorker := *iterations / workers
		rem := *iterations % workers
		for w := 0; w < workers; w++ {
			count := perWorker
			if w < rem {
				count++
			}
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				for i := 0; i < n; i++ {
					resp := traverseThreePages(ctx, svc, auth)
					if resp == nil {
						fatal("nil response")
					}
					done := completed.Add(1)
					if done%16 == 0 {
						var sample runtime.MemStats
						runtime.ReadMemStats(&sample)
						peakMu.Lock()
						if sample.HeapAlloc > peak {
							peak = sample.HeapAlloc
						}
						peakMu.Unlock()
					}
				}
			}(count)
		}
		wg.Wait()
		browseSink = preflight
	}
	elapsed := time.Since(started)
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > peak {
		peak = after.HeapAlloc
	}
	if browseSink == nil || len(browseSink.Items) != 20 || elapsed <= 0 {
		fatal("browse sink invalid")
	}

	result := map[string]any{
		"operation":              "browse-multipage",
		"mode":                   *mode,
		"operations":             *iterations,
		"elapsed_ns":             elapsed.Nanoseconds(),
		"ns_per_operation":       float64(elapsed.Nanoseconds()) / float64(*iterations),
		"peak_heap_bytes":        peak,
		"total_allocation_bytes": after.TotalAlloc - before.TotalAlloc,
	}
	if len(individualLatencies) > 0 {
		result["individual_latencies_ns"] = individualLatencies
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
