// Command cmdr-app launches a loopback-only local CMDR unified application server
// composing ALL four CMDR products (Command, Investigate, CMDR Studio, Platform Settings)
// and Shared capabilities over ONE durable UnifiedCMDRWorkspace and ONE same-origin HTTP server (F03).
//
// It is a local development / browser exploration server backed by first-party durable JSON stores
// and synthetic representative records — NOT a production IAM, SIEM connector, or release build.
package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	"github.com/tobianahillel-afk/cmdr/product-runtime/case-search-workbench/workbench"
	host "github.com/tobianahillel-afk/cmdr/product-runtime/command-investigate-host"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
	studiocatalog "github.com/tobianahillel-afk/cmdr/product-runtime/studio-catalog"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

const (
	appTenant      = "synthetic-tenant"
	appEnvironment = "lab"
)

type appCredentials struct {
	operatorPassword    string
	commandOnlyPassword string
	operatorToken       string
	commandOnlyToken    string
	csrfSecret          []byte
}

func newAppCredentials() (appCredentials, error) {
	return appCredentialsFrom(rand.Reader)
}

// A short or unavailable entropy source MUST refuse startup, never emit low-entropy defaults.
func appCredentialsFrom(src io.Reader) (appCredentials, error) {
	if src == nil {
		return appCredentials{}, errors.New("entropy reader is required")
	}
	raw := make([]byte, 160)
	if _, err := io.ReadFull(src, raw); err != nil {
		return appCredentials{}, err
	}
	return appCredentials{
		operatorPassword:    hex.EncodeToString(raw[0:32]),
		commandOnlyPassword: hex.EncodeToString(raw[32:64]),
		operatorToken:       hex.EncodeToString(raw[64:96]),
		commandOnlyToken:    hex.EncodeToString(raw[96:128]),
		csrfSecret:          append([]byte(nil), raw[128:160]...),
	}, nil
}

func (c appCredentials) valid() bool {
	return len(c.operatorPassword) == 64 &&
		len(c.commandOnlyPassword) == 64 &&
		len(c.operatorToken) == 64 &&
		len(c.commandOnlyToken) == 64 &&
		len(c.csrfSecret) >= 32 &&
		c.operatorPassword != c.commandOnlyPassword &&
		c.operatorToken != c.commandOnlyToken
}

func (c appCredentials) tokenForBasicAuth(r *http.Request) (string, bool) {
	if r == nil || !c.valid() {
		return "", false
	}
	user, pass, ok := r.BasicAuth()
	if !ok {
		return "", false
	}
	switch user {
	case "operator":
		if subtle.ConstantTimeCompare([]byte(pass), []byte(c.operatorPassword)) == 1 {
			return c.operatorToken, true
		}
	case "command-only":
		if subtle.ConstantTimeCompare([]byte(pass), []byte(c.commandOnlyPassword)) == 1 {
			return c.commandOnlyToken, true
		}
	}
	return "", false
}

func validateLoopbackAddr(addr string) error {
	h, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("invalid listen address %q: %w", addr, err)
	}
	if strings.EqualFold(h, "localhost") {
		return nil
	}
	ip := net.ParseIP(h)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing non-loopback listen host %q (loopback only)", h)
	}
	return nil
}

func isLoopbackHostHeader(rawHost string) bool {
	h := strings.TrimSpace(rawHost)
	if h == "" {
		return false
	}
	if strings.Contains(h, ":") {
		if splitH, _, err := net.SplitHostPort(h); err == nil {
			h = splitH
		}
	}
	h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func fullCommandPermissions() []string {
	return []string{
		queue.PermCommandRead, queue.PermCommandCoordinate,
		queue.PermIncidentRead, queue.PermIncidentManage,
		queue.PermTaskManage,
		queue.PermAlertRead, queue.PermAlertManage,
		queue.PermSignalRead, queue.PermSignalManage,
		queue.PermSharedEntityManage, queue.PermSharedSavedViewRead,
		queue.PermSharedSavedViewManage, queue.PermSharedReportExport,
	}
}

func fullInvestigatePermissions() []string {
	return []string{
		search.PermissionSearchExecute, search.PermissionSearchJobRead, search.PermissionSearchManage,
		search.PermissionTelemetryRead, search.PermissionQueryRead,
		savedquery.PermissionQueryRead, savedquery.PermissionQueryManage,
		hunt.PermissionHypothesisRead, hunt.PermissionHypothesisManage,
		casequeue.PermCaseRead, casequeue.PermCaseCreate, casequeue.PermCaseManage,
		casequeue.PermSavedViewRead, casequeue.PermSavedViewManage,
		casequeue.PermHypothesisRead, casequeue.PermHypothesisManage,
		casequeue.PermEntityRead, casequeue.PermSharedEntityManage, casequeue.PermInvestigateEntityManage,
		casequeue.PermArtifactRead, casequeue.PermArtifactManage,
		casequeue.PermEvidenceRead, casequeue.PermEvidenceManage, casequeue.PermEvidenceVerify, casequeue.PermEvidenceExport,
		casequeue.PermCollectionRequestManage,
		casequeue.PermFindingRead, casequeue.PermFindingAuthor, casequeue.PermFindingManage, casequeue.PermFindingApprove,
		timeline.PermTimelineManage, casequeue.PermTimelineEntryRead,
		casequeue.PermSharedReportExport, casequeue.PermActionRequestCreate,
	}
}

func fullStudioPermissions() []string {
	return []string{
		studiocatalog.PermStudioLibraryRead,
		studiocatalog.PermStudioArtifactManage,
		studiocatalog.PermStudioControlRoomRead,
		studiocatalog.PermStudioBuilderRead,
		studiocatalog.PermStudioSkillRead,
		studiocatalog.PermStudioSkillManage,
	}
}

func fullSettingsPermissions() []string {
	return []string{
		platformsettings.PermPlatformSettingsTenantRead,
		platformsettings.PermPlatformSettingsEnvironmentRead,
		platformsettings.PermPlatformSettingsSecretRefRead,
		platformsettings.PermPlatformSettingsSecretRefManage,
		platformsettings.PermPlatformSettingsSandboxRead,
		platformsettings.PermPlatformSettingsSandboxManage,
		platformsettings.PermPlatformSettingsModelProviderRead,
		platformsettings.PermPlatformSettingsModelProviderManage,
		platformsettings.PermPlatformSettingsIntegrationRead,
		platformsettings.PermPlatformSettingsIntegrationManage,
		platformsettings.PermSettingsHealthRead,
	}
}

// buildSeededUnifiedCMDRWorkspace initializes or reloads the unified CMDR workspace and
// idempotently seeds representative synthetic objects across Command, Investigate,
// CMDR Studio, and Platform Settings.
func buildSeededUnifiedCMDRWorkspace(workspaceDir string, creds appCredentials) (*host.UnifiedCMDRWorkspace, error) {
	if !creds.valid() {
		return nil, errors.New("valid high-entropy app credentials are required")
	}
	absDir, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, err
	}
	ws, err := host.NewUnifiedCMDRWorkspace(absDir)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	now := ws.Now()
	stepUpAt := now.Add(-time.Minute)

	// Configure Platform Settings governance gates & consumer policies for synthetic lab scope.
	for _, act := range []string{
		platformsettings.ActionSecretRegister, platformsettings.ActionSecretActivate,
		platformsettings.ActionSecretStartRotation, platformsettings.ActionSecretCompleteRotation,
		platformsettings.ActionSecretRevoke, platformsettings.ActionSecretExpire,
		platformsettings.ActionSecretExternalRotate, platformsettings.ActionSecretExternalRevoke,
		platformsettings.ActionSecretRecordExternalOutcome,
	} {
		ws.SettingsGovGate.AllowScope(appTenant, appEnvironment, act)
	}
	ws.SettingsConsumerPolicy.Allow(appTenant, appEnvironment, "cmdr-studio", "", "edr:read", "validate-dependency")
	ws.SettingsConsumerPolicy.Allow(appTenant, appEnvironment, "cmdr-studio", "", "edr:read", "validate-binding")
	ws.StudioSensitivePolicy.AllowOperator(appTenant, "operator")
	ws.StudioObserverAuth.AuthorizeObserver("runtime-owner-lab", appTenant, appEnvironment, "rt-det-worker")

	var seedErr error
	step := func(err error) {
		if seedErr == nil && err != nil {
			seedErr = err
		}
	}

	// Register command identities for assignment/ownership workflows.
	for _, p := range []string{"operator", "command-only"} {
		step(ws.Command.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
			PrincipalRef: p, TenantRef: appTenant, EnvironmentRef: appEnvironment,
			Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
		}))
	}

	// Register the two separated personas:
	// 1) operator: full demo access across all 4 products
	// 2) command-only: strictly Command permissions (0 Investigate/Studio/Settings grants)
	step(ws.RegisterUnifiedSession(host.UnifiedSessionRegistration{
		Token:                 creds.operatorToken,
		PrincipalID:           "operator",
		TenantID:              appTenant,
		AuthorizedTenants:     []string{appTenant},
		EnvironmentID:         appEnvironment,
		AuthorizedEnvs:        []string{appEnvironment},
		ExpiresAt:             now.Add(12 * time.Hour),
		CommandPermissions:    fullCommandPermissions(),
		CommandOwnerDomains:   []string{queue.OwnerDomainAlertProducer, queue.OwnerDomainFreshnessPublisher, queue.OwnerDomainOwnershipRegister, queue.OwnerDomainSLAPolicyOwner},
		InvestigatePerms:      fullInvestigatePermissions(),
		InvestigateSources:    []string{"edr"},
		InvestigateTeams:      []string{"secops-lab"},
		InvestigateSearchOps:  []search.Operation{search.OpJobCreate, search.OpJobStart, search.OpJobExecute, search.OpJobRead, search.OpJobCancel, search.OpJobRetry},
		StudioPermissions:     fullStudioPermissions(),
		SettingsPermissions:   fullSettingsPermissions(),
		SettingsStepUpAt:      &stepUpAt,
		SettingsStepUpProofID: "su-lab-operator",
	}))
	step(ws.RegisterUnifiedSession(host.UnifiedSessionRegistration{
		Token:               creds.commandOnlyToken,
		PrincipalID:         "command-only",
		TenantID:            appTenant,
		AuthorizedTenants:   []string{appTenant},
		EnvironmentID:       appEnvironment,
		AuthorizedEnvs:      []string{appEnvironment},
		ExpiresAt:           now.Add(12 * time.Hour),
		CommandPermissions:  []string{queue.PermCommandRead, queue.PermIncidentRead},
		InvestigatePerms:    nil,
		StudioPermissions:   nil,
		SettingsPermissions: nil,
	}))

	// Idempotent synthetic seeding across all 4 products (skip objects that already exist after restart).
	setAdmin := platformsettings.NewAuthContext("operator", appTenant, fullSettingsPermissions()...).
		WithEnvironment(appEnvironment, appEnvironment).WithStepUp(stepUpAt, "su-lab-seed")
	if _, err := ws.SettingsSecretsSvc.InspectSecretReference(ctx, setAdmin, platformsettings.InspectSecretReferenceRequest{
		TenantID: appTenant, EnvironmentID: appEnvironment, RefID: "sec-edr-api",
	}); err != nil {
		_, err = ws.SettingsSecretsSvc.RegisterSecretReference(ctx, setAdmin, platformsettings.RegisterSecretReferenceRequest{
			TenantID: appTenant, EnvironmentID: appEnvironment, RefID: "sec-edr-api",
			Purpose: "Synthetic EDR API credential reference", SecretType: "api-token",
			OpaqueLocator: "opaque:lab-edr-01", AllowedConsumers: []string{"cmdr-studio"},
			AllowedScopes: []string{"edr:read"}, InitialState: platformsettings.SecretRefStateActive,
			ExpiresAt: now.Add(24 * time.Hour),
		})
		step(err)
	}
	_, err = ws.SettingsDepsSvc.UpsertProjection(ctx, setAdmin, platformsettings.UpsertDependencyProjectionRequest{
		TenantID: appTenant, EnvironmentID: appEnvironment, RefID: "rt-det-worker",
		Kind: platformsettings.DependencyKindRuntime, DisplayName: "Deterministic Runtime Worker (synthetic)",
		HealthState: platformsettings.DependencyStateAvailable, CompatibleAssetKinds: []string{"tool"},
		AllowedConsumers: []string{"cmdr-studio"}, CheckedAt: now.Add(-15 * time.Second),
		ExpiresAt: now.Add(24 * time.Hour), AuthoritativeSource: "lab-health-ctrl",
		EvidenceRef: "ev-rt-lab-01", Message: "healthy",
	})
	step(err)

	// Seed CMDR Studio Tool + Skill if not yet persisted.
	stdAuth := studiocatalog.NewAuthContext("operator", appTenant, []string{appTenant}, fullStudioPermissions()...).
		WithEnvironment(appEnvironment, appEnvironment)
	if _, err := ws.StudioStore.ToolStore().Get(ctx, appTenant, "tool-host-lookup"); err != nil {
		_, err = ws.StudioToolSvc.CreateDraftTool(ctx, &stdAuth, &studiocatalog.CreateDraftToolRequest{
			TenantRef: studiocatalog.TenantRef(appTenant), EnvironmentID: appEnvironment,
			ID: "tool-host-lookup", Name: "Host Telemetry Lookup (synthetic)",
			Purpose: "Query normalized host telemetry records", ExecutionNature: studiocatalog.ExecutionNatureDeterministic,
			Owner:               studiocatalog.Owner{OwnerID: "secops-lab", OwnerName: "SecOps Lab", DisplayName: "SecOps Lab"},
			SupportedOperations: []string{"lookup-host"},
			Reason:              "synthetic lab seed",
		})
		step(err)
	}
	if _, errEnv := ws.StudioSkillSvc.InspectSkill(ctx, stdAuth, appTenant, "skl-host-triage", ""); errEnv != nil {
		if _, errEnv := ws.StudioSkillSvc.CreateDraftSkill(ctx, stdAuth, studiocatalog.CreateDraftSkillRequest{
			TenantRef: appTenant, EnvironmentID: appEnvironment,
			ID: "skl-host-triage", Name: "Host Triage Skill (synthetic)",
			Purpose:           "Summarize host posture using authorized lookup contracts",
			BehaviorSummary:   "Deterministic host triage contract bound to tool-host-lookup",
			Owner:             studiocatalog.Owner{OwnerID: "secops-lab", OwnerName: "SecOps Lab", DisplayName: "SecOps Lab"},
			IntendedConsumers: []string{"studio-library", "investigate"},
			Constraints:       studiocatalog.SkillConstraints{PermissionLimits: []string{studiocatalog.PermStudioSkillRead}},
			Reason:            "synthetic lab seed",
		}); errEnv != nil {
			step(errors.New(errEnv.Message))
		}
	}

	// Seed Investigate schema + telemetry event + Case if not yet persisted.
	step(ws.InvestigateSchema.RegisterSource(ctx, workbench.SourceSchemaEntry{
		TenantRef: appTenant, EnvironmentRef: appEnvironment, SourceID: "edr",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []workbench.SourceFieldSpec{{Name: "source.ip", Allowed: true, State: savedquery.FieldAvailable}},
	}))
	if _, err := ws.Investigate.TelemetryStore.GetEvent(ctx, appTenant, appEnvironment, "edr", "ev-lab-1"); err != nil {
		step(ws.Investigate.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
			EventRef: "ev-lab-1", TenantRef: appTenant, EnvironmentRef: appEnvironment, Source: "edr",
			DataSourceRef: "edr-lab", SourceKind: "edr", OccurredAt: now.Add(-2 * time.Minute), IngestedAt: now,
			ParserRef: "p-edr", ParserVersion: "1.0", ParserStatus: "ok",
			SourceFields: map[string]string{"source.ip": "198.51.100.10"},
		}))
	}
	step(ws.Investigate.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: appTenant, EnvironmentRef: appEnvironment, Source: "edr",
		Available: true, Status: search.FreshnessFresh, CheckedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}))

	// Seed Command Incident + Task if not yet persisted.
	cmdCaller := queue.CommandCallerContext{
		ActorRef: "operator", TenantRef: appTenant, AuthorizedTenants: []string{appTenant},
		EnvironmentRef: appEnvironment, AuthorizedEnvironments: []string{appEnvironment},
		Permissions: fullCommandPermissions(), DeploymentMode: queue.DeploymentInternal, CorrelationID: "corr-cmdr-seed",
	}
	if _, exists := ws.Command.CommandStore.GetIncident(appTenant, appEnvironment, "inc-lab-1"); !exists {
		freshSeed := &queue.SourceFreshness{
			Source: "lab-siem", SourceVersion: "v1", ObservedAt: now.Format(time.RFC3339Nano),
			Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 300, StaleAfterSeconds: 900,
		}
		_, err = ws.Command.IncidentSvc.CreateOrDeduplicateIncident(ctx, cmdCaller, queue.CreateIncidentRequest{
			IncidentID: "inc-lab-1", DedupKey: "ddk-lab-1",
			Title: "Suspicious lateral authentication (synthetic)", Priority: "high",
			Urgency: "high", Impact: "medium", SourceRef: "lab-siem", SourceVersion: "v1",
			SourceFreshness: freshSeed, Rationale: "synthetic lab seed",
		})
		step(err)
	}
	if len(ws.Investigate.CaseStore.ListCases(appTenant, appEnvironment)) == 0 {
		caseCaller := casequeue.CallerContext{
			ActorRef: "operator", TenantRef: appTenant, AuthorizedTenants: []string{appTenant},
			EnvironmentRef: appEnvironment, AuthorizedEnvironments: []string{appEnvironment},
			Permissions: fullInvestigatePermissions(), CorrelationID: "corr-case-seed",
		}
		_, err = ws.Investigate.Cases.CreateCase(ctx, caseCaller, casequeue.CreateCaseRequest{
			HumanID: "CASE-LAB-1", Title: "Lateral authentication investigation (synthetic)",
			Objective: "Verify host telemetry and scope", Scope: appEnvironment, Rationale: "synthetic lab seed",
		})
		step(err)
	}
	if seedErr != nil {
		return nil, seedErr
	}
	return ws, nil
}

// newUnifiedCMDRFrontDoor wraps UnifiedCMDRHTTPHandler so interactive browser users can
// authenticate via Basic Auth (bridged to the server-side opaque session token) OR directly
// via Authorization: Bearer <token> / cmdr_session cookie.
func newUnifiedCMDRFrontDoor(ws *host.UnifiedCMDRWorkspace, creds appCredentials) (http.Handler, error) {
	if ws == nil || !creds.valid() {
		return nil, errors.New("workspace and valid credentials are required")
	}
	inner, err := ws.NewUnifiedCMDRHTTPHandler(host.UnifiedCMDRHTTPConfig{
		CSRFSecret: creds.csrfSecret,
		Now:        ws.Now,
	})
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r == nil || r.URL == nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if !isLoopbackHostHeader(r.Host) {
			http.Error(w, "loopback host required", http.StatusForbidden)
			return
		}
		authVals := r.Header.Values("Authorization")
		if len(authVals) > 1 {
			http.Error(w, "duplicate authorization headers rejected", http.StatusUnauthorized)
			return
		}
		var hasSessionCookie bool
		for _, c := range r.Cookies() {
			if c != nil && c.Name == "cmdr_session" {
				hasSessionCookie = true
				break
			}
		}
		authHdr := ""
		if len(authVals) == 1 {
			authHdr = strings.TrimSpace(authVals[0])
		}
		if authHdr != "" && hasSessionCookie {
			http.Error(w, "simultaneous authorization header and session cookie rejected", http.StatusUnauthorized)
			return
		}
		if strings.HasPrefix(strings.ToLower(authHdr), "basic ") {
			tok, ok := creds.tokenForBasicAuth(r)
			if !ok {
				w.Header().Set("WWW-Authenticate", `Basic realm="CMDR Local Application"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			clone := r.Clone(r.Context())
			clone.Header = r.Header.Clone()
			clone.Header.Set("Authorization", "Bearer "+tok)
			inner.ServeHTTP(w, clone)
			return
		}
		// Prompt interactive browsers with Basic Auth when neither Bearer nor cookie is sent.
		if authHdr == "" && !hasSessionCookie && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html") {
			w.Header().Set("WWW-Authenticate", `Basic realm="CMDR Local Application"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		inner.ServeHTTP(w, r)
	}), nil
}

func run(args []string, stdout io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runWithContext(ctx, args, stdout)
}

func runWithContext(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("cmdr-app", flag.ContinueOnError)
	fs.SetOutput(stdout)
	addr := fs.String("addr", "127.0.0.1:8080", "loopback-only listen address (e.g. 127.0.0.1:8080)")
	wsDir := fs.String("workspace-dir", "", "durable workspace directory (defaults to temporary directory)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := validateLoopbackAddr(*addr); err != nil {
		return err
	}
	dir := strings.TrimSpace(*wsDir)
	if dir == "" {
		tmp, err := os.MkdirTemp("", "cmdr-unified-app-*")
		if err != nil {
			return err
		}
		dir = tmp
		defer os.RemoveAll(tmp)
	}
	creds, err := newAppCredentials()
	if err != nil {
		return err
	}
	ws, err := buildSeededUnifiedCMDRWorkspace(dir, creds)
	if err != nil {
		return err
	}
	handler, err := newUnifiedCMDRFrontDoor(ws, creds)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	if _, err := fmt.Fprintf(stdout, "CMDR Unified Local Application listening on http://%s/\nWorkspace directory: %s\nPersonas (ephemeral per-run credentials):\n  operator     password=%s\n  command-only password=%s\nSurfaces: /  /command/incidents  /investigate/cases  /studio/library  /settings/context\n",
		ln.Addr().String(), ws.Dir, creds.operatorPassword, creds.commandOnlyPassword); err != nil {
		_ = ln.Close()
		return err
	}

	errCh := make(chan error, 1)
	go func() {
		if sErr := srv.Serve(ln); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
			errCh <- sErr
		}
		close(errCh)
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case sErr := <-errCh:
		return sErr
	}
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "cmdr-app error: %v\n", err)
		os.Exit(1)
	}
}
