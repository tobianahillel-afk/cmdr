package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const deepSecurityPolicyPath = "engineering/security/deep-security-policy.json"

type DeepSecurityRunOptions struct {
	Stage           string
	ChangesFile     string
	RequestedGate   string
	RequestedTarget string
	Execute         bool
	EvidenceOnly    bool
}

type DeepSecurityGatePolicy struct {
	GateID      string   `json:"gate_id"`
	TargetKinds []string `json:"target_kinds"`
	PRMode      string   `json:"pr_mode"`
}

type DeepSecurityTarget struct {
	ID                 string `json:"id"`
	GateID             string `json:"gate_id"`
	Kind               string `json:"kind"`
	BoundaryID         string `json:"boundary_id"`
	Owner              string `json:"owner"`
	Target             string `json:"target"`
	Seed               string `json:"seed"`
	Configuration      string `json:"configuration"`
	MinimumDurationSec int    `json:"minimum_duration_seconds"`
	SyntheticOnly      bool   `json:"synthetic_only"`
}

type DeepSecurityPolicy struct {
	SchemaVersion     int                      `json:"schema_version"`
	DefaultPolicy     string                   `json:"default_policy"`
	EvidenceDirectory string                   `json:"evidence_directory"`
	ControlPlanePaths []string                 `json:"control_plane_paths"`
	Gates             []DeepSecurityGatePolicy `json:"gates"`
	Targets           []DeepSecurityTarget     `json:"targets"`
}

type DeepSecurityEvidence struct {
	SchemaVersion  int    `json:"schema_version"`
	GateID         string `json:"gate_id"`
	TargetID       string `json:"target_id"`
	Stage          string `json:"stage"`
	SourceCommit   string `json:"source_commit"`
	Target         string `json:"target"`
	Seed           string `json:"seed"`
	Configuration  string `json:"configuration"`
	DurationSec    int    `json:"duration_seconds"`
	EvidenceKind   string `json:"evidence_kind"`
	SyntheticData  bool   `json:"synthetic_data"`
	Result         string `json:"result"`
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
}

type DeepSecurityDecision struct {
	GateID    string   `json:"gate_id"`
	Readiness string   `json:"readiness"`
	Decision  string   `json:"decision"`
	Reason    string   `json:"reason"`
	Targets   []string `json:"targets,omitempty"`
}

type DeepSecurityAuditSummary struct {
	Stage                   string                 `json:"stage"`
	RuntimeBoundaries       int                    `json:"runtime_boundaries"`
	SecuritySensitiveChange bool                   `json:"security_sensitive_change"`
	RegisteredTargets       int                    `json:"registered_targets"`
	SelectedTargets         int                    `json:"selected_targets"`
	ExecutedTargets         int                    `json:"executed_targets,omitempty"`
	DeferredGates           int                    `json:"deferred_gates"`
	ValidatedEvidence       int                    `json:"validated_evidence"`
	EvidencePaths           []string               `json:"evidence_paths,omitempty"`
	Decisions               []DeepSecurityDecision `json:"decisions"`
}

var deepTargetIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
var deepSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var deepFuzzTargetPattern = regexp.MustCompile(`^([A-Za-z0-9_./-]+:)?Fuzz[A-Za-z0-9_]+$`)
var deepDASTTargetPattern = regexp.MustCompile(`^([A-Za-z0-9_./-]+:)?\^?Test[A-Za-z0-9_|]+\$?$`)
var deepRaceTargetPattern = regexp.MustCompile(`^(\./\.\.\.|\./[A-Za-z0-9_./-]+)$`)
var deepSanitizerTargetPattern = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

var deepTargetEvidenceKinds = map[string]string{
	"fuzz":      "fuzz-report",
	"dast":      "dast-report",
	"race":      "test-result",
	"sanitizer": "test-result",
}

func runDeepSecurityAudit(root, stage, changesFile, requestedGate string) (DeepSecurityAuditSummary, error) {
	return runDeepSecurityAuditWithOptions(root, DeepSecurityRunOptions{
		Stage:         stage,
		ChangesFile:   changesFile,
		RequestedGate: requestedGate,
	})
}

func runDeepSecurityAuditWithOptions(root string, opts DeepSecurityRunOptions) (DeepSecurityAuditSummary, error) {
	if opts.Execute && opts.EvidenceOnly {
		return DeepSecurityAuditSummary{}, fmt.Errorf("deep security audit cannot combine --execute and --evidence-only")
	}
	gates, err := loadSecurityGateRegistry(root)
	if err != nil {
		return DeepSecurityAuditSummary{}, err
	}
	var architecture ArchitectureRegistry
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(architectureRegistryPath)), &architecture); err != nil {
		return DeepSecurityAuditSummary{}, err
	}
	if err := validateArchitectureRegistry(architecture); err != nil {
		return DeepSecurityAuditSummary{}, err
	}
	var runtimePolicy RuntimeSecurityPolicy
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(runtimeSecurityPolicyPath)), &runtimePolicy); err != nil {
		return DeepSecurityAuditSummary{}, err
	}
	if err := validateRuntimeSecurityPolicy(runtimePolicy); err != nil {
		return DeepSecurityAuditSummary{}, err
	}
	var policy DeepSecurityPolicy
	if err := decodeStrict(root, filepath.Join(root, filepath.FromSlash(deepSecurityPolicyPath)), &policy); err != nil {
		return DeepSecurityAuditSummary{}, err
	}
	if err := validateDeepSecurityPolicy(policy, gates, architecture); err != nil {
		return DeepSecurityAuditSummary{}, err
	}
	if !knownSecurityStages[opts.Stage] {
		return DeepSecurityAuditSummary{}, fmt.Errorf("unknown deep security stage %q", opts.Stage)
	}
	if opts.RequestedTarget != "" {
		if opts.Stage == "pr" && !opts.Execute && !opts.EvidenceOnly {
			return DeepSecurityAuditSummary{}, fmt.Errorf("requested deep security target %s requires --execute or non-pr stage", opts.RequestedTarget)
		}
		var found *DeepSecurityTarget
		for i := range policy.Targets {
			if policy.Targets[i].ID == opts.RequestedTarget {
				found = &policy.Targets[i]
				break
			}
		}
		if found == nil {
			return DeepSecurityAuditSummary{}, fmt.Errorf("requested deep security target %s is unknown", opts.RequestedTarget)
		}
		if opts.RequestedGate != "" && found.GateID != opts.RequestedGate {
			return DeepSecurityAuditSummary{}, fmt.Errorf("requested target %s belongs to gate %s, not %s", opts.RequestedTarget, found.GateID, opts.RequestedGate)
		}
	}

	var changed []string
	if opts.Stage == "pr" {
		if strings.TrimSpace(opts.ChangesFile) == "" {
			return DeepSecurityAuditSummary{}, fmt.Errorf("PR deep security scheduling requires changed-path evidence")
		}
		changed, err = readChangedPaths(root, opts.ChangesFile)
		if err != nil {
			return DeepSecurityAuditSummary{}, err
		}
	}
	head, err := currentRepositoryCommit(root)
	if err != nil {
		return DeepSecurityAuditSummary{}, err
	}
	return evaluateDeepSecurityPolicyWithOptions(root, opts, changed, head, architecture, gates, runtimePolicy, policy)
}

func evaluateDeepSecurityPolicy(
	root, stage, requestedGate string,
	changedPaths []string,
	currentCommit string,
	architecture ArchitectureRegistry,
	gates SecurityGateRegistry,
	runtimePolicy RuntimeSecurityPolicy,
	policy DeepSecurityPolicy,
) (DeepSecurityAuditSummary, error) {
	return evaluateDeepSecurityPolicyWithOptions(
		root,
		DeepSecurityRunOptions{Stage: stage, RequestedGate: requestedGate},
		changedPaths,
		currentCommit,
		architecture,
		gates,
		runtimePolicy,
		policy,
	)
}

func evaluateDeepSecurityPolicyWithOptions(
	root string,
	opts DeepSecurityRunOptions,
	changedPaths []string,
	currentCommit string,
	architecture ArchitectureRegistry,
	gates SecurityGateRegistry,
	runtimePolicy RuntimeSecurityPolicy,
	policy DeepSecurityPolicy,
) (DeepSecurityAuditSummary, error) {
	stage := opts.Stage
	requestedGate := opts.RequestedGate
	gateByID := map[string]SecurityGate{}
	for _, gate := range gates.Gates {
		gateByID[gate.ID] = gate
	}
	var runtimeCount int
	for _, boundary := range architecture.Boundaries {
		if isProductRuntimeBoundary(boundary.Kind) {
			runtimeCount++
		}
	}
	sensitive := false
	if stage == "pr" {
		sensitive = deepSecuritySensitiveChange(changedPaths, policy, runtimePolicy)
	}
	summary := DeepSecurityAuditSummary{
		Stage:                   stage,
		RuntimeBoundaries:       runtimeCount,
		SecuritySensitiveChange: sensitive,
		RegisteredTargets:       len(policy.Targets),
	}

	if requestedGate != "" && (stage == "on-demand" || opts.Execute || opts.EvidenceOnly) {
		if _, ok := gateByID[requestedGate]; !ok {
			return summary, fmt.Errorf("requested deep security gate %s is unknown", requestedGate)
		}
		found := false
		for _, item := range policy.Gates {
			if item.GateID == requestedGate {
				found = true
				break
			}
		}
		if !found {
			return summary, fmt.Errorf("requested gate %s is not a registered deep security gate", requestedGate)
		}
	}

	targetsByGate := map[string][]DeepSecurityTarget{}
	for _, target := range policy.Targets {
		targetsByGate[target.GateID] = append(targetsByGate[target.GateID], target)
	}
	for gateID := range targetsByGate {
		sort.Slice(targetsByGate[gateID], func(i, j int) bool {
			return targetsByGate[gateID][i].ID < targetsByGate[gateID][j].ID
		})
	}

	shouldExecute := opts.Execute || (!opts.EvidenceOnly && stage != "pr")

	for _, gatePolicy := range policy.Gates {
		gate := gateByID[gatePolicy.GateID]
		decision := DeepSecurityDecision{GateID: gate.ID, Readiness: gate.Readiness}
		if stage == "pr" && !sensitive && !opts.Execute && !opts.EvidenceOnly {
			decision.Decision = "not-triggered"
			decision.Reason = "PR does not touch registered security-sensitive paths"
			summary.Decisions = append(summary.Decisions, decision)
			continue
		}
		if requestedGate != "" && requestedGate != gate.ID && (stage == "on-demand" || opts.Execute || opts.EvidenceOnly) {
			decision.Decision = "not-requested"
			decision.Reason = "another deep security gate was requested"
			summary.Decisions = append(summary.Decisions, decision)
			continue
		}
		if !containsString(gate.Stages, stage) {
			decision.Decision = "not-scheduled"
			decision.Reason = "gate does not declare this execution stage"
			summary.Decisions = append(summary.Decisions, decision)
			continue
		}

		targets := targetsByGate[gate.ID]
		if len(targets) == 0 {
			decision.Decision = "deferred"
			decision.Reason = "no concrete runtime target is registered"
			summary.DeferredGates++
			summary.Decisions = append(summary.Decisions, decision)
			continue
		}
		if gate.Readiness != "active" {
			return summary, fmt.Errorf("deep security gate %s has registered targets but readiness is %s", gate.ID, gate.Readiness)
		}

		if opts.RequestedTarget != "" {
			var filtered []DeepSecurityTarget
			for _, target := range targets {
				if target.ID == opts.RequestedTarget {
					filtered = append(filtered, target)
				}
			}
			if len(filtered) == 0 {
				decision.Decision = "not-requested"
				decision.Reason = "another deep security target was requested"
				summary.Decisions = append(summary.Decisions, decision)
				continue
			}
			targets = filtered
		}

		if stage == "pr" && !opts.Execute && !opts.EvidenceOnly {
			for _, target := range targets {
				decision.Targets = append(decision.Targets, target.ID)
				summary.SelectedTargets++
			}
			decision.Decision = "pr-risk-triggered"
			decision.Reason = "active gate triggered on security-sensitive PR; dynamic execution runs in security-deep workflow or with --execute"
			summary.Decisions = append(summary.Decisions, decision)
			continue
		}

		for _, target := range targets {
			decision.Targets = append(decision.Targets, target.ID)
			if shouldExecute {
				evidence, err := executeDeepSecurityTarget(root, target, stage, currentCommit)
				if err != nil {
					return summary, fmt.Errorf("target %s: %w", target.ID, err)
				}
				relPath := filepath.ToSlash(filepath.Join(policy.EvidenceDirectory, target.ID+".json"))
				encoded, err := json.MarshalIndent(evidence, "", "  ")
				if err != nil {
					return summary, fmt.Errorf("target %s: marshal evidence: %w", target.ID, err)
				}
				encoded = append(encoded, '\n')
				if _, err := writeRepoFile(root, relPath, encoded); err != nil {
					return summary, fmt.Errorf("target %s: write evidence: %w", target.ID, err)
				}
				summary.ExecutedTargets++
				summary.EvidencePaths = append(summary.EvidencePaths, relPath)
			}
			evidence, err := loadDeepSecurityEvidence(root, policy.EvidenceDirectory, target.ID)
			if err != nil {
				return summary, fmt.Errorf("target %s: %w", target.ID, err)
			}
			if err := validateDeepSecurityEvidence(evidence, target, gate, stage, currentCommit); err != nil {
				return summary, fmt.Errorf("target %s: %w", target.ID, err)
			}
			summary.SelectedTargets++
			summary.ValidatedEvidence++
		}
		decision.Decision = "evidence-validated"
		decision.Reason = "active gate has registered target(s) and commit-bound passing evidence"
		summary.Decisions = append(summary.Decisions, decision)
	}
	sort.Strings(summary.EvidencePaths)
	sort.Slice(summary.Decisions, func(i, j int) bool {
		return summary.Decisions[i].GateID < summary.Decisions[j].GateID
	})
	return summary, nil
}

func validateDeepSecurityPolicy(policy DeepSecurityPolicy, gates SecurityGateRegistry, architecture ArchitectureRegistry) error {
	if policy.SchemaVersion != 1 {
		return fmt.Errorf("unsupported deep security policy schema_version %d", policy.SchemaVersion)
	}
	if policy.DefaultPolicy != "deny-unregistered-deep-security-target" {
		return fmt.Errorf("deep security policy default must be deny-unregistered-deep-security-target")
	}
	if policy.EvidenceDirectory != "engineering/testing/deep-security-evidence" {
		return fmt.Errorf("deep security evidence directory must be engineering/testing/deep-security-evidence")
	}
	if len(policy.ControlPlanePaths) == 0 {
		return fmt.Errorf("deep security policy requires control-plane paths")
	}
	for _, pattern := range policy.ControlPlanePaths {
		if _, err := normalizeArchitecturePattern(pattern); err != nil {
			return fmt.Errorf("deep security control-plane path: %w", err)
		}
	}

	gateByID := map[string]SecurityGate{}
	for _, gate := range gates.Gates {
		gateByID[gate.ID] = gate
	}
	expected := map[string][]string{
		"SEC-FUZZ-001": {"fuzz"},
		"SEC-DAST-001": {"dast"},
		"SEC-RACE-001": {"race", "sanitizer"},
	}
	if len(policy.Gates) != len(expected) {
		return fmt.Errorf("deep security policy must register exactly %d canonical dynamic gates", len(expected))
	}
	seen := map[string]DeepSecurityGatePolicy{}
	for _, item := range policy.Gates {
		wantKinds, ok := expected[item.GateID]
		if !ok {
			return fmt.Errorf("deep security policy uses non-canonical gate %s", item.GateID)
		}
		if _, duplicate := seen[item.GateID]; duplicate {
			return fmt.Errorf("duplicate deep security gate policy %s", item.GateID)
		}
		seen[item.GateID] = item
		if item.PRMode != "security-sensitive-only" {
			return fmt.Errorf("deep security gate %s must use security-sensitive-only PR mode", item.GateID)
		}
		if !sameStringSet(item.TargetKinds, wantKinds) {
			return fmt.Errorf("deep security gate %s target kinds mismatch", item.GateID)
		}
		gate, ok := gateByID[item.GateID]
		if !ok {
			return fmt.Errorf("deep security gate %s is missing from security registry", item.GateID)
		}
		if !containsString(gate.Stages, "pr") || !containsString(gate.Stages, "on-demand") {
			return fmt.Errorf("deep security gate %s must declare PR and on-demand stages", item.GateID)
		}
	}

	runtimeByID := map[string]ArchitectureBoundary{}
	for _, boundary := range architecture.Boundaries {
		if isProductRuntimeBoundary(boundary.Kind) {
			runtimeByID[boundary.ID] = boundary
		}
	}
	seenTargets := map[string]bool{}
	for _, target := range policy.Targets {
		if !deepTargetIDPattern.MatchString(target.ID) {
			return fmt.Errorf("invalid deep security target id %q", target.ID)
		}
		if seenTargets[target.ID] {
			return fmt.Errorf("duplicate deep security target %s", target.ID)
		}
		seenTargets[target.ID] = true
		gatePolicy, ok := seen[target.GateID]
		if !ok {
			return fmt.Errorf("target %s references unregistered deep security gate %s", target.ID, target.GateID)
		}
		if !containsString(gatePolicy.TargetKinds, target.Kind) {
			return fmt.Errorf("target %s kind %s is not allowed for gate %s", target.ID, target.Kind, target.GateID)
		}
		if _, ok := deepTargetEvidenceKinds[target.Kind]; !ok {
			return fmt.Errorf("target %s uses unknown kind %s", target.ID, target.Kind)
		}
		if _, ok := runtimeByID[target.BoundaryID]; !ok {
			return fmt.Errorf("target %s references non-runtime or unknown boundary %s", target.ID, target.BoundaryID)
		}
		if strings.TrimSpace(target.Owner) == "" || strings.TrimSpace(target.Target) == "" ||
			strings.TrimSpace(target.Seed) == "" || strings.TrimSpace(target.Configuration) == "" {
			return fmt.Errorf("target %s requires owner, target, seed and configuration", target.ID)
		}
		if err := validateDeepSecurityTargetSpec(target); err != nil {
			return err
		}
		if target.MinimumDurationSec <= 0 {
			return fmt.Errorf("target %s requires a positive minimum duration", target.ID)
		}
		if !target.SyntheticOnly {
			return fmt.Errorf("target %s must be synthetic-data-only", target.ID)
		}
	}
	return nil
}

func validateDeepSecurityTargetSpec(target DeepSecurityTarget) error {
	spec := strings.TrimSpace(target.Target)
	if spec == "" {
		return fmt.Errorf("target %s has empty target specification", target.ID)
	}
	switch target.Kind {
	case "fuzz":
		if !deepFuzzTargetPattern.MatchString(spec) {
			return fmt.Errorf("fuzz target %s has invalid Go fuzz specification %q", target.ID, target.Target)
		}
	case "dast":
		if !deepDASTTargetPattern.MatchString(spec) {
			return fmt.Errorf("dast target %s has invalid Go DAST specification %q", target.ID, target.Target)
		}
	case "race":
		if !deepRaceTargetPattern.MatchString(spec) {
			return fmt.Errorf("race target %s has invalid Go package specification %q", target.ID, target.Target)
		}
	case "sanitizer":
		if !deepSanitizerTargetPattern.MatchString(spec) {
			return fmt.Errorf("sanitizer target %s has invalid specification %q", target.ID, target.Target)
		}
	default:
		return fmt.Errorf("target %s uses unsupported kind %s", target.ID, target.Kind)
	}
	if strings.Contains(spec, "..") && spec != "./..." {
		return fmt.Errorf("target %s specification %q contains disallowed parent traversal", target.ID, target.Target)
	}
	return nil
}

func deepSecuritySensitiveChange(changed []string, policy DeepSecurityPolicy, runtimePolicy RuntimeSecurityPolicy) bool {
	for _, path := range changed {
		for _, pattern := range policy.ControlPlanePaths {
			if triggerPatternMatches(pattern, path) {
				return true
			}
		}
		for _, scope := range runtimePolicy.Scopes {
			for _, pattern := range scope.SecurityCriticalPaths {
				if triggerPatternMatches(pattern, path) {
					return true
				}
			}
		}
	}
	return false
}

func loadDeepSecurityEvidence(root, directory, targetID string) (DeepSecurityEvidence, error) {
	var evidence DeepSecurityEvidence
	if !deepTargetIDPattern.MatchString(targetID) {
		return evidence, fmt.Errorf("invalid target id")
	}
	path := filepath.Join(root, filepath.FromSlash(directory), targetID+".json")
	if err := decodeStrict(root, path, &evidence); err != nil {
		return evidence, fmt.Errorf("load deep security evidence: %w", err)
	}
	return evidence, nil
}

func validateDeepSecurityEvidence(evidence DeepSecurityEvidence, target DeepSecurityTarget, gate SecurityGate, stage, currentCommit string) error {
	if evidence.SchemaVersion != 1 {
		return fmt.Errorf("unsupported evidence schema_version %d", evidence.SchemaVersion)
	}
	if evidence.GateID != target.GateID || evidence.TargetID != target.ID || evidence.Stage != stage {
		return fmt.Errorf("evidence gate/target/stage identity mismatch")
	}
	if evidence.SourceCommit != currentCommit || !fullCommitIDPattern.MatchString(evidence.SourceCommit) {
		return fmt.Errorf("evidence source_commit does not match checked-out commit")
	}
	if evidence.Target != target.Target || evidence.Seed != target.Seed || evidence.Configuration != target.Configuration {
		return fmt.Errorf("evidence target/seed/configuration mismatch")
	}
	if evidence.DurationSec < target.MinimumDurationSec {
		return fmt.Errorf("evidence duration %d is below target minimum %d", evidence.DurationSec, target.MinimumDurationSec)
	}
	wantKind := deepTargetEvidenceKinds[target.Kind]
	if evidence.EvidenceKind != wantKind || !containsString(gate.EvidenceKinds, wantKind) {
		return fmt.Errorf("evidence kind %q is invalid for target %s", evidence.EvidenceKind, target.ID)
	}
	if !evidence.SyntheticData {
		return fmt.Errorf("deep security evidence must use synthetic data")
	}
	if evidence.Result != "pass" {
		return fmt.Errorf("deep security evidence result must be pass")
	}
	if stage == "release" {
		if !deepSHA256Pattern.MatchString(evidence.ArtifactSHA256) {
			return fmt.Errorf("release deep security evidence requires exact artifact SHA-256")
		}
	} else if evidence.ArtifactSHA256 != "" && !deepSHA256Pattern.MatchString(evidence.ArtifactSHA256) {
		return fmt.Errorf("invalid artifact SHA-256")
	}
	return nil
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]bool{}
	for _, value := range a {
		if seen[value] {
			return false
		}
		seen[value] = true
	}
	for _, value := range b {
		if !seen[value] {
			return false
		}
	}
	return true
}

func splitDeepTargetPackageAndSpec(spec string) (string, string, error) {
	pkg := "."
	pattern := strings.TrimSpace(spec)
	if idx := strings.IndexByte(pattern, ':'); idx >= 0 {
		pkg = strings.TrimSpace(pattern[:idx])
		pattern = strings.TrimSpace(pattern[idx+1:])
	}
	if pkg == "" || pattern == "" {
		return "", "", fmt.Errorf("invalid target package/selector %q", spec)
	}
	if pkg != "." && pkg != "./..." {
		if !strings.HasPrefix(pkg, "./") || strings.Contains(pkg, "..") {
			return "", "", fmt.Errorf("invalid repository-local Go package %q", pkg)
		}
	}
	return pkg, pattern, nil
}

func executeDeepSecurityTarget(root string, target DeepSecurityTarget, stage, currentCommit string) (DeepSecurityEvidence, error) {
	if err := validateDeepSecurityTargetSpec(target); err != nil {
		return DeepSecurityEvidence{}, err
	}
	if strings.TrimSpace(root) == "" {
		return DeepSecurityEvidence{}, fmt.Errorf("repository root is required to execute deep security target %s", target.ID)
	}
	adapter, ok := runtimeSecurityAdapters()[target.BoundaryID]
	if !ok {
		return DeepSecurityEvidence{}, fmt.Errorf("boundary %s has no runtime adapter", target.BoundaryID)
	}
	if adapter.RuntimeKind != "go" {
		return DeepSecurityEvidence{}, fmt.Errorf("deep security executor only supports Go boundaries, got %q for %s", adapter.RuntimeKind, target.BoundaryID)
	}
	moduleRoot, err := resolveRepoPath(root, adapter.RuntimeRoot, false)
	if err != nil {
		return DeepSecurityEvidence{}, err
	}
	if _, err := statRepoPath(root, filepath.ToSlash(filepath.Join(adapter.RuntimeRoot, "go.mod"))); err != nil {
		return DeepSecurityEvidence{}, fmt.Errorf("runtime boundary %s missing go.mod: %w", target.BoundaryID, err)
	}

	started := time.Now()
	timeout := time.Duration(target.MinimumDurationSec)*time.Second + 180*time.Second
	if timeout < 240*time.Second {
		timeout = 240 * time.Second
	}
	if timeout > 10*time.Minute {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	env := withGoWorkOff(append(os.Environ(), "GOTOOLCHAIN=local"))
	var transcript bytes.Buffer

	switch target.Kind {
	case "fuzz":
		pkg, fuzzFunc, err := splitDeepTargetPackageAndSpec(target.Target)
		if err != nil {
			return DeepSecurityEvidence{}, err
		}
		for pass := 0; ; pass++ {
			remaining := target.MinimumDurationSec
			if pass > 0 {
				elapsed := int(time.Since(started) / time.Second)
				remaining = target.MinimumDurationSec - elapsed
				if remaining < 1 {
					remaining = 1
				}
			}
			fuzzArg := "-fuzz=^" + fuzzFunc + "$"
			fuzzTimeArg := "-fuzztime=" + strconv.Itoa(remaining) + "s"
			// #nosec G204,G702 -- executable is fixed 'go'; fuzzFunc and pkg are strictly validated and moduleRoot is repository-confined.
			cmd := exec.CommandContext(ctx, "go", "test", "-run=^$", fuzzArg, fuzzTimeArg, "-count=1", pkg)
			cmd.Dir = moduleRoot
			cmd.Env = env
			out, runErr := cmd.CombinedOutput()
			transcript.Write(out)
			if runErr != nil {
				return DeepSecurityEvidence{}, fmt.Errorf("fuzz execution failed: %w (%s)", runErr, tailOutput(out))
			}
			if !bytes.Contains(out, []byte("PASS")) || bytes.Contains(out, []byte("FAIL")) {
				return DeepSecurityEvidence{}, fmt.Errorf("fuzz execution did not report clean PASS (%s)", tailOutput(out))
			}
			if int(time.Since(started)/time.Second) >= target.MinimumDurationSec {
				break
			}
			if ctx.Err() != nil {
				return DeepSecurityEvidence{}, fmt.Errorf("fuzz execution timed out before minimum duration")
			}
		}
	case "dast":
		pkg, testRegex, err := splitDeepTargetPackageAndSpec(target.Target)
		if err != nil {
			return DeepSecurityEvidence{}, err
		}
		for {
			// #nosec G204,G702 -- executable is fixed 'go'; testRegex and pkg are strictly validated and moduleRoot is repository-confined.
			cmd := exec.CommandContext(ctx, "go", "test", "-json", "-count=1", "-run", testRegex, pkg)
			cmd.Dir = moduleRoot
			cmd.Env = env
			out, runErr := cmd.CombinedOutput()
			transcript.Write(out)
			if runErr != nil {
				return DeepSecurityEvidence{}, fmt.Errorf("dast execution failed: %w (%s)", runErr, tailOutput(out))
			}
			if err := verifyGoDeepTestJSON(out, false); err != nil {
				return DeepSecurityEvidence{}, fmt.Errorf("dast verification failed: %w", err)
			}
			if int(time.Since(started)/time.Second) >= target.MinimumDurationSec {
				break
			}
			if ctx.Err() != nil {
				return DeepSecurityEvidence{}, fmt.Errorf("dast execution timed out before minimum duration")
			}
		}
	case "race":
		pkg := strings.TrimSpace(target.Target)
		for {
			// #nosec G204,G702 -- executable is fixed 'go'; pkg is strictly validated as a repo-local Go package pattern and moduleRoot is repository-confined.
			cmd := exec.CommandContext(ctx, "go", "test", "-json", "-race", "-count=1", pkg)
			cmd.Dir = moduleRoot
			cmd.Env = env
			out, runErr := cmd.CombinedOutput()
			transcript.Write(out)
			if runErr != nil {
				return DeepSecurityEvidence{}, fmt.Errorf("race execution failed: %w (%s)", runErr, tailOutput(out))
			}
			if err := verifyGoDeepTestJSON(out, true); err != nil {
				return DeepSecurityEvidence{}, fmt.Errorf("race verification failed: %w", err)
			}
			if int(time.Since(started)/time.Second) >= target.MinimumDurationSec {
				break
			}
			if ctx.Err() != nil {
				return DeepSecurityEvidence{}, fmt.Errorf("race execution timed out before minimum duration")
			}
		}
	default:
		return DeepSecurityEvidence{}, fmt.Errorf("unsupported executable deep security target kind %q", target.Kind)
	}

	durationSec := int(time.Since(started) / time.Second)
	sum := sha256.Sum256(transcript.Bytes())
	return DeepSecurityEvidence{
		SchemaVersion:  1,
		GateID:         target.GateID,
		TargetID:       target.ID,
		Stage:          stage,
		SourceCommit:   currentCommit,
		Target:         target.Target,
		Seed:           target.Seed,
		Configuration:  target.Configuration,
		DurationSec:    durationSec,
		EvidenceKind:   deepTargetEvidenceKinds[target.Kind],
		SyntheticData:  true,
		Result:         "pass",
		ArtifactSHA256: fmt.Sprintf("%x", sum[:]),
	}, nil
}

func verifyGoDeepTestJSON(raw []byte, checkRace bool) error {
	if checkRace && bytes.Contains(raw, []byte("WARNING: DATA RACE")) {
		return fmt.Errorf("data race warning detected")
	}
	const (
		stateRun  = uint8(1)
		statePass = uint8(2)
	)
	tests := map[string]uint8{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		var ev struct {
			Action  string `json:"Action"`
			Package string `json:"Package"`
			Test    string `json:"Test"`
			Output  string `json:"Output"`
		}
		if err := dec.Decode(&ev); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("decode go test JSON output: %w", err)
		}
		if checkRace && strings.Contains(ev.Output, "WARNING: DATA RACE") {
			return fmt.Errorf("data race warning detected in package %s", ev.Package)
		}
		if ev.Action == "fail" {
			return fmt.Errorf("test failure reported in package %s (%s)", ev.Package, ev.Test)
		}
		if ev.Test == "" {
			continue
		}
		key := ev.Package + "\x00" + ev.Test
		switch ev.Action {
		case "run":
			tests[key] |= stateRun
		case "pass":
			tests[key] |= statePass
		}
	}
	passed := 0
	for name, state := range tests {
		if state != stateRun|statePass {
			return fmt.Errorf("test %q did not both run and pass (state=%d)", strings.ReplaceAll(name, "\x00", ":"), state)
		}
		passed++
	}
	if passed == 0 {
		return fmt.Errorf("zero Go tests executed")
	}
	return nil
}

func tailOutput(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if len(text) <= 400 {
		return text
	}
	return text[len(text)-400:]
}
