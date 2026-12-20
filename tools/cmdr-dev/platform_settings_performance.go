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

const platformSettingsRuntimeModule = "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"

type platformSettingsProbe struct {
	moduleRoot string
	binaryPath string
}

func preparePlatformSettingsProbe(root string) (platformSettingsProbe, func(), error) {
	return preparePlatformSettingsProbeContext(context.Background(), root)
}

func preparePlatformSettingsProbeContext(ctx context.Context, root string) (platformSettingsProbe, func(), error) {
	if _, err := resolveRepoPath(root, "product-runtime/platform-settings", false); err != nil {
		return platformSettingsProbe{}, func() {}, fmt.Errorf("platform-settings runtime is not implemented: %w", err)
	}
	tempDir, err := os.MkdirTemp(root, ".cmdr-platform-settings-perf-")
	if err != nil {
		return platformSettingsProbe{}, func() {}, err
	}
	cleanup := func() {
		_ = os.RemoveAll(tempDir) // #nosec G703 -- tempDir is created beneath the validated repository root.
	}

	goMod := []byte("module cmdr.local/platform-settings-perf\n\ngo " + engineeringGoVersion +
		"\n\nrequire (\n\t" + platformSettingsRuntimeModule + " v0.0.0\n\t" +
		"github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope v0.0.0 // indirect\n)\n\nreplace " +
		platformSettingsRuntimeModule + " => ../product-runtime/platform-settings\n\nreplace " +
		"github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope => ../product-runtime/context-envelope\n")
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "go.mod"), goMod); err != nil {
		cleanup()
		return platformSettingsProbe{}, func() {}, fmt.Errorf("write Platform Settings probe go.mod: %w", err)
	}
	if _, err := writeRepoFile(root, filepath.Join(tempDir, "main.go"), []byte(platformSettingsProbeSource)); err != nil {
		cleanup()
		return platformSettingsProbe{}, func() {}, fmt.Errorf("write Platform Settings probe source: %w", err)
	}

	binaryName := "platform-settings-perf"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(tempDir, binaryName)
	if _, err := runPerformanceProcessContext(ctx, tempDir, "go", "build", "-trimpath", "-o", binaryPath, "."); err != nil {
		cleanup()
		return platformSettingsProbe{}, func() {}, fmt.Errorf("build Platform Settings probe: %w", err)
	}
	return platformSettingsProbe{moduleRoot: tempDir, binaryPath: binaryPath}, cleanup, nil
}

func (probe platformSettingsProbe) run(iterations int) (individualLatencyProbeObservation, error) {
	return probe.runMode(context.Background(), iterations, "latency", 0)
}

func (probe platformSettingsProbe) runResource(ctx context.Context, iterations, memoryLimitMiB int) (DeepPerformanceObservation, error) {
	if memoryLimitMiB < 64 || memoryLimitMiB > 8192 {
		return DeepPerformanceObservation{}, fmt.Errorf("Platform Settings resource memory limit must be within 64..8192 MiB")
	}
	observation, err := probe.runMode(ctx, iterations, "resource", memoryLimitMiB)
	if err != nil {
		return DeepPerformanceObservation{}, err
	}
	if observation.PeakHeapBytes == 0 || observation.TotalAllocationBytes == 0 ||
		observation.PeakHeapBytes > uint64(memoryLimitMiB)*1024*1024 {
		return DeepPerformanceObservation{}, fmt.Errorf("invalid Platform Settings resource observation")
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

func (probe platformSettingsProbe) runMode(ctx context.Context, iterations int, mode string, memoryLimitMiB int) (individualLatencyProbeObservation, error) {
	if iterations < 1 || iterations > 10_000_000 {
		return individualLatencyProbeObservation{}, fmt.Errorf("Platform Settings iterations must be within 1..10000000")
	}
	if mode != "latency" && mode != "resource" {
		return individualLatencyProbeObservation{}, fmt.Errorf("unknown Platform Settings probe mode %q", mode)
	}
	args := []string{"-iterations", strconv.Itoa(iterations), "-mode", mode}
	if mode == "resource" {
		args = append(args, "-memory-limit-mib", strconv.Itoa(memoryLimitMiB))
	}
	output, err := runPerformanceProcessContext(ctx, probe.moduleRoot, probe.binaryPath, args...)
	if err != nil {
		return individualLatencyProbeObservation{}, err
	}
	var observation individualLatencyProbeObservation
	if err := json.Unmarshal([]byte(output), &observation); err != nil {
		return observation, fmt.Errorf("decode Platform Settings secret-check probe: %w", err)
	}
	if observation.Operation != "secret-check" || observation.Mode != mode ||
		observation.Operations != iterations || observation.ElapsedNS <= 0 ||
		observation.NSPerOperation <= 0 || math.IsNaN(observation.NSPerOperation) ||
		math.IsInf(observation.NSPerOperation, 0) {
		return observation, fmt.Errorf("invalid Platform Settings secret-check observation")
	}
	if mode == "latency" && len(observation.IndividualLatenciesNS) != iterations {
		return observation, fmt.Errorf("Platform Settings latency probe must report %d individual operation latencies, got %d", iterations, len(observation.IndividualLatenciesNS))
	}
	return observation, nil
}

const platformSettingsProbeSource = `package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"time"

	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
)

var secretCheckSink platformsettings.ConsumerSecretCheckResult

func main() {
	iterations := flag.Int("iterations", 10000, "operations")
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
	now := time.Date(2026, time.December, 14, 18, 0, 0, 0, time.UTC)
	govGate := platformsettings.NewDefaultClass2GovernanceGate()
	govGate.AllowScope("tenant-perf", "env-prod", platformsettings.ActionSecretRegister)
	consumerPolicy := platformsettings.NewDefaultConsumerAccessPolicy()
	consumerPolicy.Allow("tenant-perf", "env-prod", "cmdr-studio", "", "edr:read", "validate-binding")
	svc := platformsettings.NewSecretReferenceService(platformsettings.NewInMemorySecretReferenceStore()).
		WithClock(func() time.Time { return now }).
		WithSoDPolicy(platformsettings.CreatorDistinctSoDPolicy{}).
		WithStepUpPolicy(platformsettings.DefaultStepUpPolicy{MaxAge: 10 * time.Minute}).
		WithClass2GovernanceGate(govGate).
		WithConsumerAccessPolicy(consumerPolicy)
	admin := platformsettings.NewAuthContext("admin-perf", "tenant-perf", platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now.Add(-time.Minute), "stepup-perf")
	if _, err := svc.RegisterSecretReference(ctx, admin, platformsettings.RegisterSecretReferenceRequest{
		TenantID: "tenant-perf", EnvironmentID: "env-prod", RefID: "sec-perf-001",
		Purpose: "Synthetic benchmark secret reference", SecretType: "api-token",
		OpaqueLocator: "opaque:perf-001", AllowedConsumers: []string{"cmdr-studio"},
		AllowedScopes: []string{"edr:read"}, InitialState: platformsettings.SecretRefStateActive,
		ExpiresAt: now.Add(24 * time.Hour),
	}); err != nil {
		fatal(err.Error())
	}

	consumerCtx := platformsettings.WithAuthenticatedConsumerContext(ctx, platformsettings.AuthenticatedConsumerContext{
		PrincipalID:            "studio-perf",
		TenantID:               "tenant-perf",
		EnvironmentID:          "env-prod",
		AuthorizedTenants:      []string{"tenant-perf"},
		AuthorizedEnvironments: []string{"env-prod"},
		ConsumerProduct:        "cmdr-studio",
		Action:                 "validate-binding",
	})
	req := platformsettings.ConsumerSecretCheckRequest{
		RefID: "sec-perf-001", TenantID: "tenant-perf", EnvironmentID: "env-prod",
		CallerPrincipalID: "studio-perf", CallerTenantID: "tenant-perf", CallerEnvironmentID: "env-prod",
		ConsumerProduct: "cmdr-studio", Action: "validate-binding",
		ExpectedSecretType: "api-token", RequiredScope: "edr:read",
	}
	preflight, err := svc.ResolveSecretReferenceForConsumer(consumerCtx, req)
	if err != nil || !preflight.Authorized {
		fatal("secret-check preflight failed")
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	peak := before.HeapAlloc

	var individualLatencies []int64
	if *mode == "latency" {
		individualLatencies = make([]int64, *iterations)
	}
	started := time.Now()
	for i := 0; i < *iterations; i++ {
		var opStart time.Time
		if *mode == "latency" {
			opStart = time.Now()
		}
		res, err := svc.ResolveSecretReferenceForConsumer(consumerCtx, req)
		if err != nil || !res.Authorized {
			fatal("secret-check iteration failed")
		}
		if *mode == "latency" {
			d := time.Since(opStart).Nanoseconds()
			if d <= 0 {
				d = 1
			}
			individualLatencies[i] = d
		}
		secretCheckSink = res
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
	if !secretCheckSink.Authorized || elapsed <= 0 {
		fatal("secret-check sink invalid")
	}

	result := map[string]any{
		"operation":              "secret-check",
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
