// Command local-browser launches a loopback-only demonstration of the
// independently authorized Command -> Investigate HTTP journey backed by the
// REAL durable CommandInvestigateWorkspace (FileCommandStore, CanonicalCommandOwner,
// WorkspaceInvestigateCaseBridge, GovernBoundaryAdapter, FileTimelineEntryStore,
// and CanonicalTimelineProvider) — zero hardcoded synthetic owners (CMD-12).
// It is NOT a production IAM, Wazuh connector, or release build.
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	host "github.com/tobianahillel-afk/cmdr/product-runtime/command-investigate-host"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

const demoTenant = "synthetic-tenant"
const demoEnvironment = "lab"

type demoPrincipalKey struct{}

type demoSecrets struct {
	analyst   string
	commander string
}

func newDemoSecrets() (demoSecrets, error) {
	return demoSecretsFrom(rand.Reader)
}

// A short/unavailable system entropy source must refuse startup, never
// silently produce fixed or low-entropy demonstration credentials.
func demoSecretsFrom(source io.Reader) (demoSecrets, error) {
	nonce := make([]byte, 64)
	if _, err := io.ReadFull(source, nonce); err != nil {
		return demoSecrets{}, err
	}
	return demoSecrets{analyst: hex.EncodeToString(nonce[:32]),
		commander: hex.EncodeToString(nonce[32:])}, nil
}

func (s demoSecrets) valid() bool {
	return len(s.analyst) == 64 && len(s.commander) == 64 && s.analyst != s.commander
}

// The front-door verifies Basic credentials once for each HTTP request. Both
// product handlers still consult independent durable owner-scoped permissions.
func (s demoSecrets) principal(r *http.Request) string {
	username, password, ok := r.BasicAuth()
	if !ok || !s.valid() {
		return ""
	}
	switch username {
	case "analyst":
		if subtle.ConstantTimeCompare([]byte(password), []byte(s.analyst)) == 1 {
			return "analyst"
		}
	case "commander":
		if subtle.ConstantTimeCompare([]byte(password), []byte(s.commander)) == 1 {
			return "commander"
		}
	}
	return ""
}

func principalFromContext(ctx context.Context) string {
	p, _ := ctx.Value(demoPrincipalKey{}).(string)
	return p
}

type demoCommandSessions struct{}

func (demoCommandSessions) ResolveSession(ctx context.Context, _ *http.Request) (queue.SessionScope, error) {
	principal := principalFromContext(ctx)
	if principal == "" {
		return queue.SessionScope{}, errors.New("unverified demo session")
	}
	return queue.SessionScope{Principal: principal, Tenant: demoTenant, Environment: demoEnvironment}, nil
}

// localDemoSourceBridge bridges durable FileTimelineEntryStore source references
// onto typed object identities while delegating ALL Case and Source authorization
// to the real workspace WorkspaceCommandAuthorizer and WorkspaceInvestigateCaseBridge.
type localDemoSourceBridge struct {
	auth  *host.WorkspaceCommandAuthorizer
	cases *host.WorkspaceInvestigateCaseBridge
}

func (b *localDemoSourceBridge) ResolveSourceIdentity(ctx context.Context, tenantRef, envRef, caseID, sourceRef string) (timeline.SourceOwnerIdentity, error) {
	if tenantRef != demoTenant || envRef != demoEnvironment || caseID != "case-a" {
		return timeline.SourceOwnerIdentity{}, errors.New("unknown source scope")
	}
	if b.cases == nil {
		return timeline.SourceOwnerIdentity{}, errors.New("case bridge unavailable")
	}
	objectID := ""
	switch sourceRef {
	case "source-v1":
		objectID = "object-v1"
	case "source-v2":
		objectID = "object-v2"
	default:
		return timeline.SourceOwnerIdentity{}, errors.New("unknown source reference")
	}
	return timeline.SourceOwnerIdentity{
		Reference: sourceRef, Kind: "telemetry-event", ObjectID: objectID,
		Tenant: tenantRef, Environment: envRef, CaseID: caseID,
	}, nil
}

func (b *localDemoSourceBridge) AuthorizeSourceRead(ctx context.Context, principal timeline.PrincipalIdentity, ident timeline.SourceOwnerIdentity, permission string) (string, error) {
	if ident.Tenant != principal.TenantRef || ident.Environment != principal.EnvironmentRef {
		return "deny", nil
	}
	hasPerm, err := b.auth.HasPermission(ctx, principal.ActorRef, principal.TenantRef, principal.EnvironmentRef, permission)
	if err != nil || !hasPerm {
		return "deny", err
	}
	return "allow", nil
}

func analystTimelinePerms() []string {
	return []string{
		queue.PermInvestigateCaseRead,
		"perm.shared-capabilities.timeline-entry.read",
		"perm.shared-capabilities.telemetry-event.read",
	}
}

// buildSeededLocalWorkspace initializes a REAL durable CommandInvestigateWorkspace
// in workspaceDir with representative synthetic data for local browser exploration (CMD-12).
func buildSeededLocalWorkspace(workspaceDir string) (*host.CommandInvestigateWorkspace, *localDemoSourceBridge, error) {
	ws, err := host.NewCommandInvestigateWorkspace(workspaceDir)
	if err != nil {
		return nil, nil, err
	}
	ctx := context.Background()
	seederPerms := []string{
		queue.PermCommandRead, queue.PermCommandCoordinate,
		queue.PermIncidentRead, queue.PermIncidentManage,
		queue.PermAlertRead, queue.PermAlertManage,
		queue.PermTaskManage,
		queue.PermInvestigateCaseRead, queue.PermInvestigateCaseCreate,
		queue.PermGovernResultRead,
		"perm.shared-capabilities.timeline-entry.read",
		"perm.shared-capabilities.telemetry-event.read",
		timeline.PermTimelineManage,
	}
	ws.Auth.Grant("seeder", demoTenant, demoEnvironment, seederPerms...)
	ws.Auth.GrantOwnerService("seeder", demoTenant, demoEnvironment,
		queue.OwnerDomainAlertProducer, queue.OwnerDomainFreshnessPublisher)
	var seedErr error
	step := func(err error) {
		if seedErr == nil && err != nil {
			seedErr = err
		}
	}
	for _, p := range []string{"seeder", "analyst", "commander"} {
		step(ws.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
			PrincipalRef: p, TenantRef: demoTenant, EnvironmentRef: demoEnvironment,
			Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
		}))
	}
	seeder := queue.CommandCallerContext{
		ActorRef: "seeder", TenantRef: demoTenant, AuthorizedTenants: []string{demoTenant},
		EnvironmentRef: demoEnvironment, AuthorizedEnvironments: []string{demoEnvironment},
		Permissions: seederPerms, DeploymentMode: queue.DeploymentInternal, CorrelationID: "corr-local-seed",
	}
	seedTime := time.Now().UTC()
	freshSeed := &queue.SourceFreshness{
		Source: "synthetic-command-incident-owner", SourceVersion: "v1",
		ObservedAt: seedTime.Format(time.RFC3339Nano), Health: "available",
		PolicyVersion: "v1", AgingAfterSeconds: 300, StaleAfterSeconds: 900,
	}
	_, err = ws.IncidentSvc.IngestAlertOrSignal(ctx, seeder, queue.IngestAlertRequest{
		AlertID: "alert-a", Kind: "alert", DedupKey: "ddk-local-a",
		Severity: "medium", Confidence: "high", Status: "triaged", Disposition: "linked",
		SourceRef: "synthetic-command-alert-owner", SourceVersion: "v1", ObservedAt: seedTime,
	})
	step(err)
	_, err = ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, seeder, queue.CreateIncidentRequest{
		IncidentID: "incident-a", DedupKey: "ddk-local-a",
		Title:           "Suspicious authentication sequence (synthetic)",
		Priority:        "high",
		Urgency:         "high",
		Impact:          "medium",
		BusinessImpact:  "Identity triage required, business effect unconfirmed",
		NextAction:      "Validate the identity alert against authorized source events (synthetic)",
		NextActionDueAt: "2026-10-21T04:00:00Z",
		AlertIDs:        []string{"alert-a"},
		SourceRef:       "synthetic-command-incident-owner", SourceVersion: "v1",
		SourceFreshness: freshSeed,
		Rationale:       "local browser seed",
	})
	step(err)
	tsk, err := ws.TaskSvc.CreateTask(ctx, seeder, queue.CreateTaskRequest{
		TaskID: "task-a", Title: "Review authentication telemetry (synthetic)",
		ExpectedResult: "Confirm source authentication sequence",
		SourceKind:     "incident", SourceID: "incident-a", IncidentID: "incident-a",
		OwnerRef: "analyst", Priority: "high", SourceFreshness: freshSeed,
	})
	step(err)
	if seedErr == nil {
		_, err = ws.TaskSvc.TransitionTask(ctx, seeder, "task-a", tsk.Revision, queue.TaskInProgress, "", "local seed in-progress")
		step(err)
	}
	step(ws.CaseBridge.SeedCase(demoTenant, demoEnvironment, "case-a", "investigating"))
	if seedErr == nil {
		_, err = ws.IncidentSvc.OpenOrLinkInvestigateCase(ctx, seeder, "incident-a", "case-a", "", "", "local seed case link")
		step(err)
	}
	ws.Govern.RegisterResult(queue.AuthorizedGovernResult{
		ID: "result-a", Tenant: demoTenant, Environment: demoEnvironment,
		RunID: "run-a", Lifecycle: "finalized",
		Outcome: "verification-failed", Verification: "failed",
		ResidualRisk:  "Identity control status unverified (synthetic)",
		SourceRef:     "synthetic-govern-result-owner",
		SourceVersion: "v1", CreatedAt: "2026-10-21T02:10:00Z",
	})
	if incCur, ok := ws.CommandStore.GetIncident(demoTenant, demoEnvironment, "incident-a"); ok {
		step(ws.IncidentSvc.LinkGovernResultRef(ctx, seeder, "incident-a", incCur.Revision, "result-a", "local seed govern link"))
	}

	// Seed real durable FileTimelineEntryStore entries (event-v1 superseded by event-v2)
	// through TimelineMutationService using the real localDemoSourceBridge!
	srcBridge := &localDemoSourceBridge{auth: ws.Auth, cases: ws.CaseBridge}
	tlMutations, err := timeline.NewTimelineMutationService(
		ws.TimelineStore, localTimelinePolicy{}, ws.CaseBridge, srcBridge,
	)
	step(err)
	seederTL := timeline.PrincipalIdentity{
		ActorRef: "seeder", TenantRef: demoTenant, AuthorizedTenants: []string{demoTenant},
		EnvironmentRef: demoEnvironment, AuthorizedEnvironments: []string{demoEnvironment},
		Permissions: seederPerms, CorrelationID: "corr-local-seed",
	}
	if seedErr == nil {
		_, err = tlMutations.CreateEntry(ctx, seederTL, timeline.CreateTimelineEntryRequest{
			EntryID: "event-v1", CaseID: "case-a", Kind: "observed",
			SourceTime: "2026-10-21T02:05:00Z", Timezone: "+00:00",
			SourceRef: "source-v1", Provenance: "synthetic-telemetry",
			Rationale: "seed original observed event",
		})
		step(err)
	}
	if seedErr == nil {
		_, err = tlMutations.CorrectEntry(ctx, seederTL, timeline.CorrectTimelineEntryRequest{
			EntryID: "event-v2", PredecessorID: "event-v1", Kind: "observed",
			SourceTime: "2026-10-21T02:06:00Z", Timezone: "+00:00",
			SourceRef: "source-v2", Provenance: "synthetic-telemetry",
			Reason: "seed corrected observed event",
		})
		step(err)
	}
	if seedErr != nil {
		return nil, nil, seedErr
	}

	// Runtime read-only grants:
	// - analyst: Incident, Task, Alert, Case, Govern Result, and Timeline/Telemetry read.
	// - commander: Incident read ONLY (independently denied Task, Alert, Case, Govern Result, Timeline).
	ws.Auth.Grant("analyst", demoTenant, demoEnvironment,
		queue.PermCommandRead,
		queue.PermIncidentRead,
		queue.PermAlertRead,
		queue.PermInvestigateCaseRead,
		queue.PermGovernResultRead,
		"perm.shared-capabilities.timeline-entry.read",
		"perm.shared-capabilities.telemetry-event.read",
	)
	ws.Auth.Grant("commander", demoTenant, demoEnvironment, queue.PermIncidentRead)
	return ws, srcBridge, nil
}

type localTimelinePolicy struct{}

func (localTimelinePolicy) CheckClass2Authority(_ context.Context, _ timeline.TimelineClass2Request) (bool, string, error) {
	return true, "local-seed-authorized", nil
}

func isLoopbackHost(value string) bool {
	name, _, err := net.SplitHostPort(value)
	if err != nil {
		name = value
	}
	return name == "127.0.0.1"
}

func newLocalDemoHandler(secrets demoSecrets) (http.Handler, error) {
	dir, err := os.MkdirTemp("", "cmdr-local-browser-*")
	if err != nil {
		return nil, err
	}
	handler, _, err := newLocalDemoHandlerInDir(secrets, dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return handler, nil
}

func newLocalDemoHandlerInDir(secrets demoSecrets, workspaceDir string) (http.Handler, *host.CommandInvestigateWorkspace, error) {
	if !secrets.valid() {
		return nil, nil, errors.New("two separate generated demo credentials are required")
	}
	ws, srcBridge, err := buildSeededLocalWorkspace(workspaceDir)
	if err != nil {
		return nil, nil, err
	}
	command := queue.NewHTTPHandler(demoCommandSessions{}, ws.CommandOwner)
	details := queue.NewIncidentDetailHTTPHandlerWithResults(demoCommandSessions{}, ws.CommandOwner, ws.CommandOwner, ws.Govern)
	tlAuth := func(r *http.Request) (timeline.PrincipalIdentity, error) {
		principal := principalFromContext(r.Context())
		if principal == "" {
			return timeline.PrincipalIdentity{}, errors.New("no verified Investigate principal")
		}
		var perms []string
		for _, candidate := range analystTimelinePerms() {
			if ok, err := ws.Auth.HasPermission(r.Context(), principal, demoTenant, demoEnvironment, candidate); err == nil && ok {
				perms = append(perms, candidate)
			}
		}
		return timeline.PrincipalIdentity{
			ActorRef: principal, TenantRef: demoTenant, AuthorizedTenants: []string{demoTenant},
			EnvironmentRef: demoEnvironment, AuthorizedEnvironments: []string{demoEnvironment},
			Permissions: perms, CorrelationID: "corr-local-browser",
		}, nil
	}
	tlProvider, err := timeline.NewCanonicalTimelineProvider(tlAuth, ws.TimelineStore, ws.CaseBridge, srcBridge)
	if err != nil {
		return nil, nil, err
	}
	tlHandlers, err := timeline.NewCaseInvestigationHTTPHandlers(tlProvider, tlProvider, tlProvider, tlProvider, tlProvider, tlProvider)
	if err != nil {
		return nil, nil, err
	}
	demoSourcePreview := timeline.NewCanonicalSourcePreviewHTTPHandler(tlProvider, map[string]string{
		timeline.CanonicalSourcePreviewKey(demoTenant, demoEnvironment, "case-a", "telemetry-event", "object-v1"): "Synthetic source: original observed event, version 1 (not production evidence)",
		timeline.CanonicalSourcePreviewKey(demoTenant, demoEnvironment, "case-a", "telemetry-event", "object-v2"): "Synthetic source: corrected observed event, version 2 (not production evidence)",
	})
	routes, err := host.NewHandler(command, timeline.WithLocalSourceLinks(tlHandlers.Timeline), details)
	if err != nil {
		return nil, nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r == nil || r.URL == nil || !isLoopbackHost(r.Host) {
			http.Error(w, "local demonstration only", http.StatusForbidden)
			return
		}
		principal := secrets.principal(r)
		if principal == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="CMDR local synthetic demo", charset="UTF-8"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		verified := r.WithContext(context.WithValue(r.Context(), demoPrincipalKey{}, principal))
		if r.URL.Path == "/demo-source-open" {
			// Explicitly demo-only loopback preview routed through the real
			// durable CanonicalTimelineProvider (Case, Entry, Source re-authorized).
			demoSourcePreview.ServeHTTP(w, verified)
			return
		}
		routes.ServeHTTP(w, verified)
	}), ws, nil
}

func runLocalBrowser(ctx context.Context, out io.Writer) error {
	return runLocalBrowserFromEntropy(ctx, out, rand.Reader)
}

// Production always supplies the OS cryptographic source; a test can supply
// a failing reader to prove that no listener starts without safe credentials.
func runLocalBrowserFromEntropy(ctx context.Context, out io.Writer, entropy io.Reader) error {
	secrets, err := demoSecretsFrom(entropy)
	if err != nil {
		return fmt.Errorf("generate local credentials: %w", err)
	}
	return serveDemo(ctx, out, secrets, net.Listen)
}

// Keep startup failures observable and prevent serving when the operator
// cannot receive the freshly generated, ephemeral authentication secrets.
func serveDemo(ctx context.Context, out io.Writer, secrets demoSecrets,
	listen func(string, string) (net.Listener, error)) error {
	dir, err := os.MkdirTemp("", "cmdr-local-browser-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	app, _, err := newLocalDemoHandlerInDir(secrets, dir)
	if err != nil {
		return err
	}
	listener, err := listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	if _, err := fmt.Fprintf(out, "CMDR SYNTHETIC LOCAL DEMO — NOT PRODUCTION\nURL: http://%s/command/work-queue?view=incidents&selected=Incident:incident-a\nAnalyst: analyst / %s\nCommander (no Case permission): commander / %s\nStop: Ctrl+C\n", listener.Addr(), secrets.analyst, secrets.commander); err != nil {
		return fmt.Errorf("cannot announce temporary local credentials: %w", err)
	}
	server := &http.Server{Handler: app, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 20 * time.Second, WriteTimeout: 20 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	stopped := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = server.Close()
		case <-stopped:
		}
	}()
	err = server.Serve(listener)
	close(stopped)
	if errors.Is(err, http.ErrServerClosed) && ctx.Err() != nil {
		return nil
	}
	return err
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runLocalBrowser(ctx, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "CMDR local browser unavailable:", err)
		os.Exit(1)
	}
}
