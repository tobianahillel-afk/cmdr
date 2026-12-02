package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

const timelineNavigationRuntimeModule = "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"

type timelineNavigationProbe struct {
	moduleRoot string
	binaryPath string
}

func prepareTimelineNavigationProbe(root string) (timelineNavigationProbe, func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), timelineBuildTimeout)
	defer cancel()
	return prepareTimelineNavigationProbeContext(ctx, root)
}

func prepareTimelineNavigationProbeContext(ctx context.Context, root string) (timelineNavigationProbe, func(), error) {
	if _, err := resolveRepoPath(root, "product-runtime/investigation-timeline", false); err != nil {
		return timelineNavigationProbe{}, func() {}, fmt.Errorf("Timeline runtime unavailable: %w", err)
	}
	tempDir, err := os.MkdirTemp(root, ".cmdr-timeline-nav-perf-")
	if err != nil {
		return timelineNavigationProbe{}, func() {}, err
	}
	cleanup := func() {
		_ = os.RemoveAll(tempDir) // #nosec G703 -- directory created within verified repository root.
	}

	goMod := []byte("module cmdr.local/timeline-navigation-perf\n\ngo " + engineeringGoVersion +
		"\n\nrequire " + timelineNavigationRuntimeModule + " v0.0.0\n\nreplace " +
		timelineNavigationRuntimeModule + " => ../product-runtime/investigation-timeline\n")
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "go.mod"), goMod); err != nil {
		cleanup()
		return timelineNavigationProbe{}, func() {}, fmt.Errorf("write Timeline navigation probe go.mod: %w", err)
	}
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "main.go"), []byte(timelineNavigationProbeSource)); err != nil {
		cleanup()
		return timelineNavigationProbe{}, func() {}, fmt.Errorf("write Timeline navigation probe source: %w", err)
	}

	binaryName := "timeline-nav-perf"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(tempDir, binaryName)
	if _, err := runTimelinePerformanceProcess(ctx, tempDir, "go", "build", "-trimpath", "-o", binaryPath, "."); err != nil {
		cleanup()
		return timelineNavigationProbe{}, func() {}, fmt.Errorf("build Timeline navigation probe: %w", err)
	}
	return timelineNavigationProbe{moduleRoot: tempDir, binaryPath: binaryPath}, cleanup, nil
}

func (probe timelineNavigationProbe) run(iterations int, mode string, memoryMiB int) (pilotProjectionProbeObservation, error) {
	return probe.runContext(context.Background(), iterations, mode, memoryMiB)
}

func (probe timelineNavigationProbe) runContext(ctx context.Context, iterations int, mode string, memoryMiB int) (pilotProjectionProbeObservation, error) {
	if iterations < 1 || iterations > 100000 {
		return pilotProjectionProbeObservation{}, fmt.Errorf("Timeline navigation iterations outside 1..100000")
	}
	if mode != "latency" && mode != "resource" {
		return pilotProjectionProbeObservation{}, fmt.Errorf("unsupported Timeline navigation probe mode")
	}
	args := []string{"-iterations", strconv.Itoa(iterations), "-mode", mode}
	if mode == "resource" {
		args = append(args, "-memory-limit-mib", strconv.Itoa(memoryMiB))
	}
	runCtx, cancel := context.WithTimeout(ctx, timelineProbeTimeout)
	defer cancel()
	output, err := runTimelinePerformanceProcess(runCtx, probe.moduleRoot, probe.binaryPath, args...)
	if err != nil {
		return pilotProjectionProbeObservation{}, err
	}
	return decodeTimelineProbeObservationForOperation([]byte(output), "navigation", iterations, mode)
}

func (probe timelineNavigationProbe) runResource(ctx context.Context, iterations, memoryMiB int) (DeepPerformanceObservation, error) {
	if memoryMiB < 64 || memoryMiB > 2048 {
		return DeepPerformanceObservation{}, fmt.Errorf("Timeline navigation memory limit outside 64..2048 MiB")
	}
	observation, err := probe.runContext(ctx, iterations, "resource", memoryMiB)
	if err != nil {
		return DeepPerformanceObservation{}, err
	}
	if observation.PeakHeapBytes > uint64(memoryMiB)*1024*1024 {
		return DeepPerformanceObservation{}, fmt.Errorf("Timeline navigation peak heap exceeded memory limit")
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

const timelineNavigationProbeSource = `package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"time"

	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
)

func main() {
	iterations := flag.Int("iterations", 200, "bounded navigation iterations")
	mode := flag.String("mode", "latency", "latency or resource")
	memoryMiB := flag.Int("memory-limit-mib", 0, "resource mode Go heap limit")
	flag.Parse()
	if flag.NArg() != 0 || *iterations < 1 || *iterations > 100000 {
		fatal("invalid navigation probe arguments")
	}
	if *mode != "latency" && *mode != "resource" {
		fatal("unsupported mode")
	}
	if (*mode == "latency" && *memoryMiB != 0) || (*mode == "resource" && (*memoryMiB < 64 || *memoryMiB > 2048)) {
		fatal("invalid memory limit for mode")
	}
	if *mode == "resource" {
		previous := debug.SetMemoryLimit(int64(*memoryMiB) * 1024 * 1024)
		defer debug.SetMemoryLimit(previous)
	}

	data := timeline.MemoryTimelineData{
		Principals: []timeline.MemoryTimelinePrincipal{
			{ID: "analyst-a", Tenant: "tenant-a", Environment: "lab"},
		},
		Cases: []timeline.MemoryTimelineCase{
			{ID: "case-a", Tenant: "tenant-a", Environment: "lab", Readers: []string{"analyst-a"}, EntryIDs: []string{"entry-a"}},
		},
		Entries: []timeline.MemoryTimelineEntry{
			{CaseID: "case-a", Value: timeline.Entry{ID: "entry-a", Tenant: "tenant-a", Kind: "observed", SourceRef: "src-a", Provenance: "synthetic-a", SourceTime: "2026-10-01T10:00:00Z", Timezone: "+00:00", Version: 1}, Readers: []string{"analyst-a"}},
		},
		Sources: []timeline.MemoryTimelineSource{
			{Identity: timeline.SourceOwnerIdentity{Reference: "src-a", Kind: "telemetry-event", ObjectID: "object-a", Tenant: "tenant-a", Environment: "lab", CaseID: "case-a"}, Readers: []string{"analyst-a"}, Preview: "Authorized synthetic DNS record"},
		},
	}
	handlers, err := timeline.NewMemoryCaseTimelineHTTPHandlers(
		func(*http.Request) (string, error) { return "analyst-a", nil },
		data,
	)
	if err != nil {
		fatal("failed to initialize Timeline HTTP handlers")
	}
	const endpoint = "/case-source-navigation?case_id=case-a&entry_id=entry-a&kind=observed&limit=20&offset=0"
	req := httptest.NewRequest(http.MethodGet, endpoint, nil)
	preflight := httptest.NewRecorder()
	handlers.Navigate.ServeHTTP(preflight, req)
	if preflight.Code != http.StatusOK || !strings.Contains(preflight.Body.String(), "\"object_id\":\"object-a\"") ||
		!strings.Contains(preflight.Body.String(), "\"return_is_authority\":false") {
		fatal("navigation preflight failed")
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	peak := before.HeapAlloc

	started := time.Now()
	for i := 0; i < *iterations; i++ {
		out := httptest.NewRecorder()
		handlers.Navigate.ServeHTTP(out, req)
		if out.Code != http.StatusOK {
			fatal("navigation handler failed during iteration")
		}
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
	if elapsed <= 0 {
		fatal("non-positive elapsed duration")
	}

	postflight := httptest.NewRecorder()
	handlers.Navigate.ServeHTTP(postflight, req)
	if postflight.Code != http.StatusOK || !strings.Contains(postflight.Body.String(), "\"object_id\":\"object-a\"") {
		fatal("navigation postflight failed")
	}

	payload := map[string]any{
		"operation":              "navigation",
		"mode":                   *mode,
		"operations":             *iterations,
		"elapsed_ns":             elapsed.Nanoseconds(),
		"ns_per_operation":       float64(elapsed.Nanoseconds()) / float64(*iterations),
		"peak_heap_bytes":        peak,
		"total_allocation_bytes": after.TotalAlloc - before.TotalAlloc,
	}
	if err := json.NewEncoder(os.Stdout).Encode(payload); err != nil {
		fatal(err.Error())
	}
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(2)
}
`
