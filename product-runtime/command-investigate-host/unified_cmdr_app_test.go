package commandinvestigatehost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	casequeue "github.com/tobianahillel-afk/cmdr/product-runtime/case-queue"
	"github.com/tobianahillel-afk/cmdr/product-runtime/case-search-workbench/workbench"
	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
	hunt "github.com/tobianahillel-afk/cmdr/product-runtime/hunt-management"
	timeline "github.com/tobianahillel-afk/cmdr/product-runtime/investigation-timeline"
	platformsettings "github.com/tobianahillel-afk/cmdr/product-runtime/platform-settings"
	savedquery "github.com/tobianahillel-afk/cmdr/product-runtime/saved-query-assets"
	studiocatalog "github.com/tobianahillel-afk/cmdr/product-runtime/studio-catalog"
	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

func TestF03_UnifiedCMDRAppCompositionCrossProductWorkflowsIsolationAndPersistence(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	stepUp := now.Add(-time.Minute)

	// Invalid relative dir must fail closed.
	if _, err := NewUnifiedCMDRWorkspace("relative-dir"); err == nil {
		t.Fatal("expected error for relative workspace dir")
	}
	u, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("NewUnifiedCMDRWorkspaceWithClock: %v", err)
	}

	// Configure Platform Settings governance + consumer access for Studio.
	for _, act := range []string{
		platformsettings.ActionSecretRegister, platformsettings.ActionSecretActivate,
		platformsettings.ActionSecretStartRotation, platformsettings.ActionSecretCompleteRotation,
		platformsettings.ActionSecretRevoke, platformsettings.ActionSecretExpire,
		platformsettings.ActionSecretExternalRotate, platformsettings.ActionSecretExternalRevoke,
		platformsettings.ActionSecretRecordExternalOutcome,
	} {
		u.SettingsGovGate.AllowScope("tenant-a", "prod", act)
	}
	u.SettingsConsumerPolicy.Allow("tenant-a", "prod", "cmdr-studio", "", "edr:read", "validate-dependency")
	u.SettingsConsumerPolicy.Allow("tenant-a", "prod", "cmdr-studio", "", "edr:read", "validate-binding")
	u.StudioSensitivePolicy.AllowOperator("tenant-a", "alice")

	// Register Command identities + Investigate schema & event.
	for _, p := range []string{"alice", "cmdonly"} {
		if err := u.Command.IdentityDir.RegisterPrincipal(queue.ResolvedCommandPrincipal{
			PrincipalRef: p, TenantRef: "tenant-a", EnvironmentRef: "prod",
			Active: true, EligibleForAssignment: true, EligibleForOwnership: true, Availability: "available",
		}); err != nil {
			t.Fatalf("RegisterPrincipal: %v", err)
		}
	}
	ctx := context.Background()
	if err := u.InvestigateSchema.RegisterSource(ctx, workbench.SourceSchemaEntry{
		TenantRef: "tenant-a", EnvironmentRef: "prod", SourceID: "edr",
		Allowed: true, State: savedquery.SourceAvailable,
		Fields: []workbench.SourceFieldSpec{{Name: "source.ip", Allowed: true, State: savedquery.FieldAvailable}},
	}); err != nil {
		t.Fatalf("RegisterSource: %v", err)
	}
	if err := u.Investigate.TelemetryStore.PutEvent(ctx, search.TelemetryRecord{
		EventRef: "ev-u1", TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		DataSourceRef: "edr-prod", SourceKind: "edr", OccurredAt: now.Add(-time.Minute), IngestedAt: now,
		ParserRef: "p1", ParserVersion: "1.0", ParserStatus: "ok",
		SourceFields: map[string]string{"source.ip": "198.51.100.42"},
	}); err != nil {
		t.Fatalf("PutEvent: %v", err)
	}
	_ = u.Investigate.TelemetryStore.SetSourceFreshness(ctx, search.SourceFreshness{
		TenantRef: "tenant-a", EnvironmentRef: "prod", Source: "edr",
		Available: true, Status: search.FreshnessFresh, CheckedAt: now, ExpiresAt: now.Add(time.Hour),
	})

	cmdPerms := []string{
		queue.PermCommandRead, queue.PermCommandCoordinate,
		queue.PermIncidentRead, queue.PermIncidentManage, queue.PermTaskManage,
		queue.PermAlertRead, queue.PermAlertManage,
	}
	invPerms := []string{
		search.PermissionSearchExecute, search.PermissionSearchJobRead, search.PermissionSearchManage,
		search.PermissionTelemetryRead, search.PermissionQueryRead,
		savedquery.PermissionQueryRead, savedquery.PermissionQueryManage,
		hunt.PermissionHypothesisRead, hunt.PermissionHypothesisManage,
		casequeue.PermCaseRead, casequeue.PermCaseCreate, casequeue.PermCaseManage,
		casequeue.PermIncidentRead,
		casequeue.PermArtifactRead, casequeue.PermArtifactManage,
		casequeue.PermHypothesisRead, casequeue.PermHypothesisManage,
		timeline.PermTimelineManage, casequeue.PermTimelineEntryRead,
	}
	stdPerms := []string{
		studiocatalog.PermStudioLibraryRead, studiocatalog.PermStudioArtifactManage,
		studiocatalog.PermStudioControlRoomRead, studiocatalog.PermStudioBuilderRead,
		studiocatalog.PermStudioSkillRead, studiocatalog.PermStudioSkillManage,
	}
	setPerms := []string{
		platformsettings.PermPlatformSettingsTenantRead, platformsettings.PermPlatformSettingsEnvironmentRead,
		platformsettings.PermPlatformSettingsSecretRefRead, platformsettings.PermPlatformSettingsSecretRefManage,
		platformsettings.PermPlatformSettingsSandboxRead, platformsettings.PermPlatformSettingsSandboxManage,
		platformsettings.PermPlatformSettingsIntegrationRead, platformsettings.PermPlatformSettingsIntegrationManage,
		platformsettings.PermSettingsHealthRead,
	}

	const tokAlice = "tok-unified-alice-00000001"
	const tokCmdOnly = "tok-unified-cmdonly-000001"
	const tokTenantB = "tok-unified-tenantb-000001"

	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token:                 tokAlice,
		PrincipalID:           "alice",
		TenantID:              "tenant-a",
		EnvironmentID:         "prod",
		ExpiresAt:             now.Add(2 * time.Hour),
		CommandPermissions:    cmdPerms,
		CommandOwnerDomains:   []string{queue.OwnerDomainAlertProducer, queue.OwnerDomainFreshnessPublisher},
		InvestigatePerms:      invPerms,
		InvestigateSources:    []string{"edr"},
		InvestigateTeams:      []string{"team-a"},
		InvestigateSearchOps:  []search.Operation{search.OpJobCreate, search.OpJobStart, search.OpJobExecute, search.OpJobRead},
		StudioPermissions:     stdPerms,
		SettingsPermissions:   setPerms,
		SettingsStepUpAt:      &stepUp,
		SettingsStepUpProofID: "su-alice-u1",
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession alice: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token:              tokCmdOnly,
		PrincipalID:        "cmdonly",
		TenantID:           "tenant-a",
		EnvironmentID:      "prod",
		ExpiresAt:          now.Add(2 * time.Hour),
		CommandPermissions: []string{queue.PermCommandRead, queue.PermIncidentRead, queue.PermIncidentManage},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession cmdonly: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token:               tokTenantB,
		PrincipalID:         "bob",
		TenantID:            "tenant-b",
		EnvironmentID:       "prod",
		ExpiresAt:           now.Add(2 * time.Hour),
		CommandPermissions:  cmdPerms,
		InvestigatePerms:    invPerms,
		StudioPermissions:   stdPerms,
		SettingsPermissions: setPerms,
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession bob: %v", err)
	}

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-unified-cmdr-f03")
	if _, err := u.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: []byte("short")}); err == nil {
		t.Fatal("short CSRF secret must fail")
	}
	h, err := u.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("NewUnifiedCMDRHTTPHandler: %v", err)
	}

	doGET := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	doPostForm := func(path, tok, accept string, vals url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(vals.Encode()))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", accept)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Unified Home `/` (401 unauth, 405 POST, 404 unknown, HTML & JSON with strict product gating).
	if rec := doGET("/", "", "text/html"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth / expected 401, got %d", rec.Code)
	}
	if rec := doPostForm("/", tokAlice, "text/html", url.Values{}); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST / expected 405, got %d", rec.Code)
	}
	if rec := doGET("/unregistered/surface", tokAlice, "text/html"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route expected 404, got %d", rec.Code)
	}
	rHomeHTML := doGET("/", tokAlice, "text/html")
	if rHomeHTML.Code != http.StatusOK ||
		!strings.Contains(rHomeHTML.Body.String(), "/command/incidents") ||
		!strings.Contains(rHomeHTML.Body.String(), "/investigate/cases") ||
		!strings.Contains(rHomeHTML.Body.String(), "/studio/skills") ||
		!strings.Contains(rHomeHTML.Body.String(), "/settings/secrets") ||
		rHomeHTML.Header().Get("X-Frame-Options") != "DENY" ||
		rHomeHTML.Header().Get("Content-Security-Policy") != "default-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'" {
		t.Fatalf("unified HTML home missing products/headers/CSP: %d csp=%q %s", rHomeHTML.Code, rHomeHTML.Header().Get("Content-Security-Policy"), rHomeHTML.Body.String())
	}
	rHomeJSON := doGET("/", tokAlice, "application/json")
	if rHomeJSON.Code != http.StatusOK || !strings.Contains(rHomeJSON.Body.String(), `"application":"CMDR"`) {
		t.Fatalf("unified JSON home failed: %d %s", rHomeJSON.Code, rHomeJSON.Body.String())
	}

	// 2. Platform Settings PRG on unified handler: register secret + upsert runtime dependency!
	setJSON := doGET("/settings/secrets", tokAlice, "application/json")
	var setMeta map[string]any
	_ = json.Unmarshal(setJSON.Body.Bytes(), &setMeta)
	csrfSet, _ := setMeta["csrf_token"].(string)
	rSec := doPostForm("/settings/secrets/register", tokAlice, "text/html", url.Values{
		"_csrf": {csrfSet}, "_ui_flow": {"prg"},
		"ref_id": {"sec-edr-u1"}, "purpose": {"EDR lookup credential"}, "secret_type": {"api-token"},
		"opaque_locator": {"opaque:edr-u1"}, "allowed_consumers": {"cmdr-studio"}, "allowed_scopes": {"edr:read"},
		"initial_state": {"active"}, "expires_at": {now.Add(2 * time.Hour).Format(time.RFC3339)},
	})
	if rSec.Code != http.StatusSeeOther || !strings.Contains(rSec.Header().Get("Location"), "/settings/secrets/sec-edr-u1") {
		t.Fatalf("unified settings secret register PRG failed: %d loc=%q body=%s", rSec.Code, rSec.Header().Get("Location"), rSec.Body.String())
	}
	rDep := doPostForm("/settings/dependencies/upsert", tokAlice, "text/html", url.Values{
		"_csrf": {csrfSet}, "_ui_flow": {"prg"},
		"ref_id": {"rt-det-u1"}, "kind": {"runtime"}, "display_name": {"Unified Runtime"},
		"health_state": {"available"}, "compatible_asset_kinds": {"tool"}, "allowed_consumers": {"cmdr-studio"},
		"checked_at": {now.Add(-10 * time.Second).Format(time.RFC3339)}, "expires_at": {now.Add(time.Hour).Format(time.RFC3339)},
		"authoritative_source": {"settings-ctrl"}, "evidence_ref": {"ev-rt-u1"}, "message": {"ok"},
	})
	if rDep.Code != http.StatusSeeOther || !strings.Contains(rDep.Header().Get("Location"), "/settings/dependencies/rt-det-u1") {
		t.Fatalf("unified settings dep upsert PRG failed: %d loc=%q body=%s", rDep.Code, rDep.Header().Get("Location"), rDep.Body.String())
	}

	// 3. CMDR Studio PRG on unified handler: create Tool + Skill, then bind LIVE Platform Settings dependency!
	stdJSON := doGET("/studio/library", tokAlice, "application/json")
	var stdMeta map[string]any
	_ = json.Unmarshal(stdJSON.Body.Bytes(), &stdMeta)
	csrfStd, _ := stdMeta["csrf_token"].(string)
	rTool := doPostForm("/studio/tools/create", tokAlice, "text/html", url.Values{
		"_csrf": {csrfStd}, "_ui_flow": {"prg"}, "_return": {"/settings/dependencies"},
		"id": {"tool-u1"}, "name": {"Unified Lookup Tool"}, "purpose": {"Host lookup"},
		"execution_nature": {"deterministic"}, "reason": {"unified test"},
	})
	if rTool.Code != http.StatusSeeOther || !strings.Contains(rTool.Header().Get("Location"), "/studio/tools/tool-u1") {
		t.Fatalf("unified studio tool create PRG failed: %d loc=%q body=%s", rTool.Code, rTool.Header().Get("Location"), rTool.Body.String())
	}
	rSkill := doPostForm("/studio/skills/create", tokAlice, "text/html", url.Values{
		"_csrf": {csrfStd}, "_ui_flow": {"prg"},
		"id": {"skl-u1"}, "name": {"Unified Triage Skill"}, "purpose": {"Triage"},
		"behavior_summary": {"Deterministic summary"}, "owner_id": {"team-a"}, "owner_name": {"Team A"},
		"intended_consumers": {"studio-library,investigate"}, "permission_limits": {studiocatalog.PermStudioSkillRead},
		"reason": {"unified test"},
	})
	if rSkill.Code != http.StatusSeeOther || !strings.Contains(rSkill.Header().Get("Location"), "/studio/skills/skl-u1") {
		t.Fatalf("unified studio skill create PRG failed: %d loc=%q body=%s", rSkill.Code, rSkill.Header().Get("Location"), rSkill.Body.String())
	}
	// Prove Studio -> Platform Settings live dependency bridge on the SAME workspace!
	stdAuthCtx := studiocatalog.NewAuthContext("alice", "tenant-a", []string{"tenant-a"}, stdPerms...).WithEnvironment("prod", "prod")
	if depRes, errEnv := u.StudioDependencySvc.ValidateDependencyAvailability(ctx, stdAuthCtx, studiocatalog.ValidateDependencyRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", RefID: "rt-det-u1",
		Kind: studiocatalog.StudioDepKindRuntime, TargetAssetKind: studiocatalog.AssetKindTool,
	}); errEnv != nil || depRes == nil || depRes.State != studiocatalog.StudioDepStateAvailable {
		t.Fatalf("live Studio->Settings dependency validation failed: res=%+v err=%+v", depRes, errEnv)
	}

	// 4. Command PRG -> Investigate PRG -> Shared Timeline live cross-product bridge!
	cmdReq := httptest.NewRequest(http.MethodGet, "https://cmdr.local/command/incidents", nil)
	cmdReq.Header.Set("Authorization", "Bearer "+tokAlice)
	csrfCmd := queue.ComputeCommandCSRFTokenForRequest(csrfSecret, queue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}, cmdReq)
	rInc := doPostForm("/command/incidents/create", tokAlice, "text/html", url.Values{
		"_csrf": {csrfCmd}, "_ui_flow": {"prg"}, "_return": {"/investigate/cases"},
		"incident_id": {"inc-u1"}, "title": {"Unified Incident"}, "priority": {"p1"},
		"source_ref": {"siem"}, "source_version": {"v1"}, "rationale": {"opened in unified app"},
	})
	if rInc.Code != http.StatusSeeOther || !strings.Contains(rInc.Header().Get("Location"), "/command/incidents/inc-u1") {
		t.Fatalf("unified command incident create PRG failed: %d loc=%q body=%s", rInc.Code, rInc.Header().Get("Location"), rInc.Body.String())
	}

	invReq := httptest.NewRequest(http.MethodGet, "https://cmdr.local/investigate/cases", nil)
	invReq.Header.Set("Authorization", "Bearer "+tokAlice)
	csrfInv := workbench.ComputeInvestigateCSRFTokenForRequest(csrfSecret, workbench.InvestigateCallerScope{
		PrincipalID: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}, invReq)
	rCase := doPostForm("/investigate/cases/create", tokAlice, "text/html", url.Values{
		"_csrf": {csrfInv}, "_ui_flow": {"prg"}, "_return": {"/command/incidents"},
		"human_id": {"CASE-U1"}, "title": {"Unified Case"}, "objective": {"Investigate inc-u1"},
		"scope": {"prod"}, "rationale": {"created in unified app"},
	})
	if rCase.Code != http.StatusSeeOther || !strings.HasPrefix(rCase.Header().Get("Location"), "/investigate/cases/") {
		t.Fatalf("unified investigate case create PRG failed: %d loc=%q body=%s", rCase.Code, rCase.Header().Get("Location"), rCase.Body.String())
	}
	parsedCaseLoc, _ := url.Parse(rCase.Header().Get("Location"))
	caseID := strings.TrimPrefix(parsedCaseLoc.Path, "/investigate/cases/")

	// Prove LIVE Investigate -> Command Incident link & Command -> Investigate Case summary bridge!
	rLinkInc := doPostForm("/investigate/cases/link-incident", tokAlice, "text/html", url.Values{
		"_csrf": {csrfInv}, "_ui_flow": {"prg"}, "_case_id": {caseID},
		"case_id": {caseID}, "expected_rev": {"1"}, "incident_id": {"inc-u1"}, "rationale": {"correlate"},
	})
	if rLinkInc.Code != http.StatusSeeOther {
		t.Fatalf("live Investigate->Command link-incident failed: %d body=%s", rLinkInc.Code, rLinkInc.Body.String())
	}
	sum, err := u.LiveCaseBridge.ReadAuthorizedCaseSummary(ctx, "alice", "tenant-a", "prod", caseID)
	if err != nil || sum == nil || sum.CaseID != caseID {
		t.Fatalf("live Command->Investigate case summary failed: sum=%+v err=%v", sum, err)
	}
	handoffRes, err := u.LiveCaseBridge.OpenOrLinkCaseFromCommand(ctx, queue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod", CorrelationID: "corr-ho",
	}, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-u1", ExistingCaseID: caseID,
	})
	if err != nil || handoffRes.CaseID != caseID || handoffRes.CreatedNew {
		t.Fatalf("live Command->Investigate link existing case failed: res=%+v err=%v", handoffRes, err)
	}
	createdHandoff, err := u.LiveCaseBridge.OpenOrLinkCaseFromCommand(ctx, queue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod", CorrelationID: "corr-ho-new",
	}, queue.CommandCaseHandoffRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-u1", Title: "Command Opened Case",
	})
	if err != nil || !createdHandoff.CreatedNew || createdHandoff.CaseID == "" {
		t.Fatalf("live Command->Investigate create case failed: res=%+v err=%v", createdHandoff, err)
	}

	// Shared Timeline: register an artifact in Case, write entry via /investigate/timeline/entries -> visible immediately on /case-timeline!
	artRec, artErr := u.Investigate.Artifacts.RegisterArtifact(ctx, casequeue.CallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", AuthorizedTenants: []string{"tenant-a"},
		EnvironmentRef: "prod", AuthorizedEnvironments: []string{"prod"},
		Permissions: invPerms, CorrelationID: "corr-art-u1",
	}, casequeue.RegisterArtifactRequest{
		CaseID: caseID, ArtifactType: "log", Origin: "manual-upload",
		AcquisitionMethod: "edr-collector", SourceRef: "edr", DigestRef: "sha256:0123456789abcdef",
	})
	if artErr != nil {
		t.Fatalf("RegisterArtifact: %v", artErr)
	}
	tlCSRF := timeline.ComputeTimelineCSRFTokenForRequest(csrfSecret, timeline.PrincipalIdentity{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}, invReq)
	rTL := doPostForm("/investigate/timeline/entries", tokAlice, "text/html", url.Values{
		"_csrf": {tlCSRF}, "_ui_flow": {"prg"}, "_case_id": {caseID},
		"entry_id": {"ent-unified-1"}, "case_id": {caseID}, "kind": {"observed"},
		"source_time": {now.Format(time.RFC3339)}, "timezone": {"UTC"},
		"source_ref": {"artifact:" + artRec.ArtifactID},
		"provenance": {"edr"}, "rationale": {"verify shared timeline"},
	})
	if rTL.Code != http.StatusSeeOther {
		t.Fatalf("unified timeline entry PRG failed: %d body=%s", rTL.Code, rTL.Body.String())
	}
	rCaseTL := doGET("/case-timeline?case_id="+url.QueryEscape(caseID), tokAlice, "text/html")
	if rCaseTL.Code != http.StatusOK || !strings.Contains(rCaseTL.Body.String(), "ent-unified-1") {
		t.Fatalf("shared /case-timeline missing newly posted entry: %d body=%s", rCaseTL.Code, rCaseTL.Body.String())
	}

	// 5. Strict cross-product permission isolation (cmdonly CANNOT access Investigate, Studio, Settings) + cross-tenant isolation!
	if rCmdHome := doGET("/", tokCmdOnly, "text/html"); rCmdHome.Code != http.StatusOK ||
		!strings.Contains(rCmdHome.Body.String(), "/command/incidents") ||
		strings.Contains(rCmdHome.Body.String(), "/investigate/cases") ||
		strings.Contains(rCmdHome.Body.String(), "/studio/library") ||
		strings.Contains(rCmdHome.Body.String(), "/settings/secrets") {
		t.Fatalf("cmdonly home leaked unauthorized product links: %d", rCmdHome.Code)
	}
	for _, forbiddenPath := range []string{"/investigate/cases", "/studio/library", "/settings/secrets"} {
		if r := doGET(forbiddenPath, tokCmdOnly, "text/html"); r.Code != http.StatusForbidden {
			t.Fatalf("cmdonly GET %s expected 403, got %d", forbiddenPath, r.Code)
		}
	}
	// Command-only cannot open/read Investigate Cases via LiveCaseBridge either!
	if sumDenied, _ := u.LiveCaseBridge.ReadAuthorizedCaseSummary(ctx, "cmdonly", "tenant-a", "prod", caseID); sumDenied != nil {
		t.Fatalf("cmdonly must not read Investigate case summary: %+v", sumDenied)
	}
	if _, err := u.LiveCaseBridge.OpenOrLinkCaseFromCommand(ctx, queue.CommandCallerContext{
		ActorRef: "cmdonly", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-u1"}); err == nil {
		t.Fatal("cmdonly must not create Investigate case via handoff")
	}
	// Cross-tenant isolation: tenant-b cannot view tenant-a's incident, case, tool, or secret!
	if r := doGET("/command/incidents/inc-u1", tokTenantB, "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("tenant-b reading tenant-a incident expected 404, got %d", r.Code)
	}
	if r := doGET("/investigate/cases/"+caseID, tokTenantB, "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("tenant-b reading tenant-a case expected 404, got %d", r.Code)
	}
	if r := doGET("/studio/tools/tool-u1", tokTenantB, "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("tenant-b reading tenant-a tool expected 404, got %d", r.Code)
	}
	if r := doGET("/settings/secrets/sec-edr-u1", tokTenantB, "text/html"); r.Code != http.StatusNotFound {
		t.Fatalf("tenant-b reading tenant-a secret expected 404, got %d", r.Code)
	}

	// 6. UnifiedCMDRRouteRegistry & UnifiedCMDRReturnAuthorizer cross-product authorization!
	reg := UnifiedCMDRRouteRegistry()
	for _, mounted := range []string{"/command/incidents", "/investigate/cases", "/studio/skills", "/settings/secrets"} {
		if !reg.IsMountedHTTP(mounted) {
			t.Fatalf("UnifiedCMDRRouteRegistry missing mounted route %s", mounted)
		}
	}
	setAuthCtx := platformsettings.NewAuthContext("alice", "tenant-a", setPerms...).WithEnvironment("prod", "prod")
	retAuth := u.NewUnifiedCMDRReturnAuthorizer("alice", "tenant-a", "prod", stdAuthCtx, setAuthCtx)
	if retAuth.RouteRegistry() == nil {
		t.Fatal("RouteRegistry must be non-nil")
	}
	for _, prod := range []string{"command", "investigate", "studio", "settings"} {
		dec, err := retAuth.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
			DestinationProduct: prod, DestinationTenantRef: "tenant-a", EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		})
		if err != nil || !dec.Allowed {
			t.Fatalf("expected allowed destination %s, got %+v err=%v", prod, dec, err)
		}
	}
	if dec, _ := retAuth.AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{
		DestinationProduct: "unknown-product", DestinationTenantRef: "tenant-a", EnvironmentRef: "prod",
	}); dec.Allowed {
		t.Fatal("unknown destination product must be denied")
	}
	for _, validRet := range []string{"/command/work-queue", "/investigate/cases", "/studio/library", "/studio/skills/skl-u1", "/settings/context"} {
		dec, err := retAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
			ReturnOrigin: validRet, TenantRef: "tenant-a", EnvironmentRef: "prod",
		})
		if err != nil || !dec.Allowed {
			t.Fatalf("expected allowed return route %s, got %+v err=%v", validRet, dec, err)
		}
	}
	// L2 P2-5: missing/denied Studio Skill object return route must be denied.
	if dec, _ := retAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin: "/studio/skills/skl-nonexistent", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}); dec.Allowed {
		t.Fatal("nonexistent studio skill return route must be denied")
	}
	// L2 P1-1: POST-only mutation routes across all 4 products MUST be denied as return routes.
	for _, postOnly := range []string{
		"/command/incidents/create", "/command/bulk/execute",
		"/investigate/cases/create", "/studio/tools/create",
		"/studio/skills/create", "/settings/secrets/register",
	} {
		if dec, _ := retAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
			ReturnOrigin: postOnly, TenantRef: "tenant-a", EnvironmentRef: "prod",
		}); dec.Allowed {
			t.Fatalf("POST-only mutation route %s must NEVER be authorized as a return route", postOnly)
		}
	}
	// L2 P1-1: Contradictory ProductRoot / Collection / EmbeddedObjectRefs MUST fail closed.
	for _, mismatch := range []contextenvelope.ReturnRouteAuthRequest{
		{ReturnOrigin: "/command/incidents/inc-u1", TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "investigate"},
		{ReturnOrigin: "/command/incidents/inc-u1", TenantRef: "tenant-a", EnvironmentRef: "prod", Collection: "work-queue"},
		{ReturnOrigin: "/command/incidents/inc-u1", TenantRef: "tenant-a", EnvironmentRef: "prod", EmbeddedObjectRefs: []string{"inc-other"}},
		{ReturnOrigin: "/command/incidents/inc-u1", TenantRef: "tenant-a", EnvironmentRef: "prod", EmbeddedObjectRefs: []string{"inc-u1", "extra"}},
	} {
		if dec, _ := retAuth.AuthorizeReturnRoute(ctx, mismatch); dec.Allowed {
			t.Fatalf("mismatched ReturnRouteAuthRequest must fail closed: %+v", mismatch)
		}
	}
	if dec, _ := retAuth.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin: "/unregistered/evil", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}); dec.Allowed {
		t.Fatal("unregistered return route must be denied")
	}

	// L2 P1-2: Partial session registration failure MUST roll back core session (zero half-registered live tokens).
	const tokPartialFail = "tok-unified-partial-fail-01"
	// Pre-register tokPartialFail in SettingsSessions under a DIFFERENT principal so Settings registration rejects rebind!
	conflictSettings := platformsettings.NewAuthContext("other-user", "tenant-a", setPerms...).WithEnvironment("prod", "prod")
	if err := u.SettingsSessions.RegisterSession(tokPartialFail, conflictSettings, now.Add(time.Hour)); err != nil {
		t.Fatalf("seed conflicting settings session: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokPartialFail, PrincipalID: "alice", TenantID: "tenant-a", EnvironmentID: "prod",
		CommandPermissions: cmdPerms, StudioPermissions: stdPerms, SettingsPermissions: setPerms,
	}); err == nil {
		t.Fatal("expected partial registration failure when SettingsSessions rejects identity rebind")
	}
	// Core & Studio sessions MUST have been rolled back (revoked), never left live!
	if r := doGET("/command/incidents", tokPartialFail, "text/html"); r.Code != http.StatusUnauthorized {
		t.Fatalf("rolled-back core session must return 401 on /command/incidents, got %d", r.Code)
	}
	if r := doGET("/studio/library", tokPartialFail, "text/html"); r.Code != http.StatusUnauthorized {
		t.Fatalf("rolled-back studio session must return 401 on /studio/library, got %d", r.Code)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: "tok-bad-scope-00000001", PrincipalID: "alice", TenantID: "tenant-a", EnvironmentID: "prod",
		AuthorizedTenants: []string{"bad/tenant"},
	}); err == nil {
		t.Fatal("invalid authorized tenant ref must fail")
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: "tok-bad-env-0000000001", PrincipalID: "alice", TenantID: "tenant-a", EnvironmentID: "prod",
		AuthorizedEnvs: []string{"bad/env"},
	}); err == nil {
		t.Fatal("invalid authorized environment ref must fail")
	}

	// 7. Revocation across ALL 4 products + Restart Persistence!
	if err := u.RevokeUnifiedSession(tokCmdOnly); err != nil {
		t.Fatalf("RevokeUnifiedSession: %v", err)
	}
	for _, p := range []string{"/", "/command/incidents", "/studio/library", "/settings/secrets"} {
		if r := doGET(p, tokCmdOnly, "text/html"); r.Code != http.StatusUnauthorized {
			t.Fatalf("revoked token on %s expected 401, got %d", p, r.Code)
		}
	}

	u2, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("reload UnifiedCMDRWorkspace: %v", err)
	}
	if _, ok := u2.Command.CommandStore.GetIncident("tenant-a", "prod", "inc-u1"); !ok {
		t.Fatal("command incident did not persist across restart")
	}
	if _, ok := u2.Investigate.CaseStore.GetCase("tenant-a", caseID); !ok {
		t.Fatal("investigate case did not persist across restart")
	}
	if _, err := u2.StudioStore.ToolStore().Get(ctx, "tenant-a", "tool-u1"); err != nil {
		t.Fatalf("studio tool did not persist across restart: %v", err)
	}
	if _, errEnv := u2.StudioSkillSvc.InspectSkill(ctx, stdAuthCtx, "tenant-a", "skl-u1", ""); errEnv != nil {
		t.Fatalf("studio skill did not persist across restart: %+v", errEnv)
	}
	if _, err := u2.SettingsSecretsSvc.InspectSecretReference(ctx, setAuthCtx, platformsettings.InspectSecretReferenceRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", RefID: "sec-edr-u1",
	}); err != nil {
		t.Fatalf("settings secret did not persist across restart: %v", err)
	}

	// Codex P2: Reopened workspace u2 (ZERO RegisterUnifiedSession calls after restart!) MUST still authorize
	// cross-product ?return= links into Studio & Settings from durable persisted session stores!
	h2, err := u2.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("u2 NewUnifiedCMDRHTTPHandler: %v", err)
	}
	for _, tc := range []struct {
		path     string
		wantHref string
	}{
		{"/settings/secrets?return=/studio/skills/skl-u1", `href="/studio/skills/skl-u1"`},
		{"/studio/skills?return=/settings/secrets/sec-edr-u1", `href="/settings/secrets/sec-edr-u1"`},
	} {
		reqRe := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+tc.path, nil)
		reqRe.Header.Set("Authorization", "Bearer "+tokAlice)
		reqRe.Header.Set("Accept", "text/html")
		recRe := httptest.NewRecorder()
		h2.ServeHTTP(recRe, reqRe)
		if recRe.Code != http.StatusOK || !strings.Contains(recRe.Body.String(), tc.wantHref) {
			t.Fatalf("Codex P2 post-restart cross-product return %s failed: %d body=%s", tc.path, recRe.Code, recRe.Body.String())
		}
	}

	// 8. Exercise Event Search (ResolveInspectionSession) and defensive nil/cancelled fail-closed branches.
	if rES := doGET("/investigate/event-search", tokAlice, "text/html"); rES.Code != http.StatusOK {
		t.Fatalf("GET /investigate/event-search expected 200, got %d body=%s", rES.Code, rES.Body.String())
	}
	if rESUnauth := doGET("/investigate/event-search", "", "text/html"); rESUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth /investigate/event-search expected 401, got %d", rESUnauth.Code)
	}
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := u.LiveCaseBridge.ReadAuthorizedCaseSummary(cancelledCtx, "alice", "tenant-a", "prod", caseID); err == nil {
		t.Fatal("cancelled context must fail closed on ReadAuthorizedCaseSummary")
	}
	if sumBad, _ := u.LiveCaseBridge.ReadAuthorizedCaseSummary(ctx, "alice", "tenant-a", "prod", "missing-case"); sumBad != nil {
		t.Fatal("missing case must return nil")
	}
	if _, err := u.LiveCaseBridge.OpenOrLinkCaseFromCommand(cancelledCtx, queue.CommandCallerContext{}, queue.CommandCaseHandoffRequest{}); err == nil {
		t.Fatal("cancelled context must fail closed on OpenOrLinkCaseFromCommand")
	}
	if _, err := u.LiveCaseBridge.OpenOrLinkCaseFromCommand(ctx, queue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}, queue.CommandCaseHandoffRequest{TenantRef: "tenant-b", EnvironmentRef: "prod", IncidentID: "inc-u1"}); err == nil {
		t.Fatal("cross-tenant handoff must fail closed")
	}
	if _, err := u.LiveCaseBridge.OpenOrLinkCaseFromCommand(ctx, queue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
	}, queue.CommandCaseHandoffRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", IncidentID: "inc-u1", ExistingCaseID: "missing-case"}); err == nil {
		t.Fatal("missing existing case handoff must fail closed")
	}
	if err := (*UnifiedCMDRWorkspace)(nil).RegisterUnifiedSession(UnifiedSessionRegistration{}); err == nil {
		t.Fatal("nil workspace RegisterUnifiedSession must fail")
	}
	if err := (*UnifiedCMDRWorkspace)(nil).RevokeUnifiedSession("tok"); err == nil {
		t.Fatal("nil workspace RevokeUnifiedSession must fail")
	}
	if _, err := (*UnifiedCMDRWorkspace)(nil).NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret}); err == nil {
		t.Fatal("nil workspace NewUnifiedCMDRHTTPHandler must fail")
	}
	if dec, _ := (*UnifiedCMDRReturnAuthorizer)(nil).AuthorizeDestinationContext(ctx, contextenvelope.DestinationContextAuthRequest{}); dec.Allowed {
		t.Fatal("nil return authorizer destination check must fail closed")
	}
	if dec, _ := (*UnifiedCMDRReturnAuthorizer)(nil).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{}); dec.Allowed {
		t.Fatal("nil return authorizer route check must fail closed")
	}
	// Zero-permission principal on unified Home renders honest empty state.
	const tokEmpty = "tok-unified-empty-00000001"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokEmpty, PrincipalID: "emptyuser", TenantID: "tenant-a", EnvironmentID: "prod",
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession empty: %v", err)
	}
	if rEmpty := doGET("/cmdr", tokEmpty, "text/html"); rEmpty.Code != http.StatusOK || !strings.Contains(rEmpty.Body.String(), `data-ui-state="empty"`) {
		t.Fatalf("empty principal /cmdr expected empty banner, got %d %s", rEmpty.Code, rEmpty.Body.String())
	}
	// Exercise nil-URL request and unauthenticated /case-timeline guard branches.
	recNilURL := httptest.NewRecorder()
	h.ServeHTTP(recNilURL, &http.Request{})
	if recNilURL.Code != http.StatusBadRequest {
		t.Fatalf("nil URL request expected 400, got %d", recNilURL.Code)
	}
	if rTLUnauth := doGET("/case-timeline?case_id="+url.QueryEscape(caseID), "", "text/html"); rTLUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauth /case-timeline expected 401, got %d", rTLUnauth.Code)
	}

	// F08: UnifiedCMDRRouteRegistry must NOT register ui_state anywhere, and every surface rejects ?ui_state= with 400!
	for _, entry := range UnifiedCMDRRouteRegistry().Entries() {
		for _, qp := range entry.AllowedQueryParams {
			if qp == "ui_state" {
				t.Fatalf("F08 violation: UnifiedCMDRRouteRegistry(%s) still registers ui_state", entry.Path)
			}
		}
	}
	for _, badUI := range []string{
		"/command/incidents?ui_state=offline",
		"/investigate/cases?ui_state=loading",
		"/investigate/event-search?ui_state=empty",
		"/investigate/timeline?ui_state=error",
		"/studio/skills?ui_state=partial",
		"/settings/secrets?ui_state=stale",
	} {
		if rBad := doGET(badUI, tokAlice, "text/html"); rBad.Code != http.StatusBadRequest {
			t.Fatalf("F08 %s expected 400, got %d", badUI, rBad.Code)
		}
	}

	// F06: Server-authorized cross-product ?return= works for authorized operator across ALL 4 products + /cmdr,
	// while a Studio-only principal gets foreign Command/Investigate/Settings ?return= scrubbed fail-closed!
	for _, tc := range []struct {
		url      string
		wantHref string
	}{
		{"/studio/skills?return=/command/work-queue", `href="/command/work-queue"`},
		{"/studio/skills?return=/cmdr", `href="/cmdr"`},
		{"/command/incidents?return=/investigate/cases", `href="/investigate/cases"`},
		{"/investigate/cases?return=/studio/skills", `href="/studio/skills"`},
		{"/settings/secrets?return=/studio/tools", `href="/studio/tools"`},
	} {
		r := doGET(tc.url, tokAlice, "text/html")
		if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), tc.wantHref) {
			t.Fatalf("F06 authorized unified cross-product return %s failed: %d", tc.url, r.Code)
		}
	}
	const tokStdOnly = "tok-unified-studio-only-f06"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokStdOnly, PrincipalID: "stdonly", TenantID: "tenant-a", EnvironmentID: "prod",
		StudioPermissions: []string{studiocatalog.PermStudioLibraryRead, studiocatalog.PermStudioSkillRead},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession stdonly: %v", err)
	}
	rStdNoCmd := doGET("/studio/skills?return=/command/work-queue", tokStdOnly, "text/html")
	if rStdNoCmd.Code != http.StatusOK || strings.Contains(rStdNoCmd.Body.String(), `data-return-origin="true"`) {
		t.Fatalf("F06 Studio-only principal must NOT get authorized return link to /command/work-queue: %d %s", rStdNoCmd.Code, rStdNoCmd.Body.String())
	}
	// F06: StudioSkillSvc.ProjectSkillForConsumer enforces live owner authority for Command/Investigate returns!
	skF06, errEnv := u.StudioSkillSvc.CreateDraftSkill(ctx, stdAuthCtx, studiocatalog.CreateDraftSkillRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "sk-unified-f06", Name: "unified-f06",
		Purpose: "F06 cross-product projection", BehaviorSummary: "Deterministic summary",
		Owner:             studiocatalog.Owner{OwnerID: "owner-1", OwnerName: "SecOps", OwnerType: "team"},
		IntendedConsumers: []string{"command", "investigate", "studio-library"},
		Constraints:       studiocatalog.SkillConstraints{PermissionLimits: []string{studiocatalog.PermStudioSkillRead}},
		Reason:            "f06 test",
	})
	if errEnv != nil {
		t.Fatalf("create unified skill: %v", errEnv)
	}
	refOpOK, errEnv := u.StudioSkillSvc.ProjectSkillForConsumer(ctx, stdAuthCtx, studiocatalog.SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skF06.ID,
		ConsumerProduct: "command", ReturnOrigin: "/command/work-queue",
	})
	if errEnv != nil || refOpOK.ReturnOrigin != "/command/work-queue" {
		t.Fatalf("F06 authorized operator skill consumer projection failed: %v %+v", errEnv, refOpOK)
	}
	stdOnlyAuth := studiocatalog.NewAuthContext("stdonly", "tenant-a", []string{"tenant-a"},
		studiocatalog.PermStudioLibraryRead, studiocatalog.PermStudioSkillRead).WithEnvironment("prod", "prod")
	refStdDenied, errEnv := u.StudioSkillSvc.ProjectSkillForConsumer(ctx, stdOnlyAuth, studiocatalog.SkillConsumerProjectionRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", SkillID: skF06.ID,
		ConsumerProduct: "command", ReturnOrigin: "/command/work-queue",
	})
	if errEnv != nil || refStdDenied.ReturnOrigin != "" || refStdDenied.ContextEnvelope.ReturnOrigin != "" {
		t.Fatalf("F06 Studio-only principal skill consumer projection must scrub unauthorized /command/work-queue: %v %+v", errEnv, refStdDenied)
	}
	// Exercise authorizeUnifiedReturnPath edge cases directly for >= 90% changed-file coverage.
	if _, ok := u.authorizeUnifiedReturnPath(ctx, "op1", "tenant-a", "prod", "//evil", nil, nil); ok {
		t.Fatal("unsafe return path must fail")
	}
	if _, ok := u.authorizeUnifiedReturnPath(ctx, "", "tenant-a", "prod", "/cmdr", nil, nil); ok {
		t.Fatal("empty principal /cmdr must fail")
	}
	if _, ok := u.authorizeUnifiedReturnPath(ctx, "op1", "tenant-a", "prod", "/command/incidents/create", nil, nil); ok {
		t.Fatal("POST-only command route must fail")
	}
	if _, ok := u.authorizeUnifiedReturnPath(ctx, "stdonly", "tenant-a", "prod", "/command/incidents", nil, nil); ok {
		t.Fatal("unauthorized command route must fail")
	}

	// L2 P3-1: Unified Home GET / and GET /cmdr MUST reject ?ui_state=offline (any non-empty query) with 400!
	for _, badHome := range []string{"/?ui_state=offline", "/cmdr?ui_state=offline"} {
		if rBad := doGET(badHome, tokAlice, "text/html"); rBad.Code != http.StatusBadRequest {
			t.Fatalf("L2 P3-1: %s expected 400, got %d", badHome, rBad.Code)
		}
	}

	// L2 P1-2: Live revocation via SettingsSessions.RevokePermission & StudioSessions.RevokePermission MUST
	// immediately scrub cross-product ?return= links (no stale studioAuths/settingsAuths snapshot bypass)!
	rBeforeRev := doGET("/command/incidents?return=/settings/secrets/sec-edr-u1", tokAlice, "text/html")
	if rBeforeRev.Code != http.StatusOK || !strings.Contains(rBeforeRev.Body.String(), `href="/settings/secrets/sec-edr-u1"`) {
		t.Fatalf("L2 P1-2 pre-revocation Settings return expected allowed, got %d", rBeforeRev.Code)
	}
	rBeforeStdRev := doGET("/command/incidents?return=/studio/skills/skl-u1", tokAlice, "text/html")
	if rBeforeStdRev.Code != http.StatusOK || !strings.Contains(rBeforeStdRev.Body.String(), `href="/studio/skills/skl-u1"`) {
		t.Fatalf("L2 P1-2 pre-revocation Studio return expected allowed, got %d", rBeforeStdRev.Code)
	}
	u.SettingsSessions.RevokePermission("alice", "tenant-a", platformsettings.PermPlatformSettingsSecretRefRead)
	u.SettingsSessions.RevokePermission("alice", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage)
	u.StudioSessions.RevokePermission("alice", "tenant-a", studiocatalog.PermStudioSkillRead)
	u.StudioSessions.RevokePermission("alice", "tenant-a", studiocatalog.PermStudioSkillManage)
	if rDirectSet := doGET("/settings/secrets/sec-edr-u1", tokAlice, "text/html"); rDirectSet.Code != http.StatusForbidden {
		t.Fatalf("L2 P1-2: direct Settings detail expected 403 after live revocation, got %d", rDirectSet.Code)
	}
	if rDirectStd := doGET("/studio/skills/skl-u1", tokAlice, "text/html"); rDirectStd.Code != http.StatusForbidden {
		t.Fatalf("L2 P1-2: direct Studio skill detail expected 403 after live revocation, got %d", rDirectStd.Code)
	}
	rAfterSetRev := doGET("/command/incidents?return=/settings/secrets/sec-edr-u1", tokAlice, "text/html")
	if rAfterSetRev.Code != http.StatusOK || strings.Contains(rAfterSetRev.Body.String(), `data-context="return-link"`) ||
		strings.Contains(rAfterSetRev.Body.String(), "/settings/secrets/sec-edr-u1") {
		t.Fatalf("L2 P1-2: live Settings revocation MUST scrub cross-product ?return=/settings/secrets/sec-edr-u1: %d %s", rAfterSetRev.Code, rAfterSetRev.Body.String())
	}
	rAfterStdRev := doGET("/command/incidents?return=/studio/skills/skl-u1", tokAlice, "text/html")
	if rAfterStdRev.Code != http.StatusOK || strings.Contains(rAfterStdRev.Body.String(), `data-context="return-link"`) ||
		strings.Contains(rAfterStdRev.Body.String(), "/studio/skills/skl-u1") {
		t.Fatalf("L2 P1-2: live Studio revocation MUST scrub cross-product ?return=/studio/skills/skl-u1: %d %s", rAfterStdRev.Code, rAfterStdRev.Body.String())
	}
	u.SettingsSessions.GrantPermission("alice", "tenant-a", platformsettings.PermPlatformSettingsSecretRefRead)
	u.SettingsSessions.GrantPermission("alice", "tenant-a", platformsettings.PermPlatformSettingsSecretRefManage)
	u.StudioSessions.GrantPermission("alice", "tenant-a", studiocatalog.PermStudioSkillRead)
	u.StudioSessions.GrantPermission("alice", "tenant-a", studiocatalog.PermStudioSkillManage)
	// Also cover nil/invalid ApplyLiveOverrides fail-closed paths.
	if _, err := (*studiocatalog.VerifiedStudioSessionResolver)(nil).ApplyLiveOverrides(ctx, stdAuthCtx); err == nil {
		t.Fatal("nil Studio ApplyLiveOverrides must fail")
	}
	if _, err := (*platformsettings.VerifiedSettingsSessionResolver)(nil).ApplyLiveOverrides(ctx, setAuthCtx); err == nil {
		t.Fatal("nil Settings ApplyLiveOverrides must fail")
	}

	// L2 P1-3: Standalone CommandInvestigateWorkspace fallback return authorizers enforce PermIncidentRead on /command/incidents
	// and timeline-entry.read + PermInvestigateCaseRead on /investigate/timeline!
	cmdOnlyAuth := u.Command.Auth
	const tokCmdReadOnly = "tok-cmd-read-only-p13"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokCmdReadOnly, PrincipalID: "cmdreadonly", TenantID: "tenant-a", EnvironmentID: "prod",
		CommandPermissions: []string{queue.PermCommandRead, queue.PermInvestigateCaseRead}, // NO PermIncidentRead, NO timeline-entry.read!
	}); err != nil {
		t.Fatalf("register cmdreadonly: %v", err)
	}
	_ = cmdOnlyAuth
	standaloneH, err := u.Command.NewSameOriginInteractiveHTTPHandlerWithReturnAuthorizers(
		u.Sessions,
		func(r *http.Request) (timeline.PrincipalIdentity, error) {
			sc, sErr := u.Sessions.ResolveSession(r.Context(), r)
			if sErr != nil {
				return timeline.PrincipalIdentity{}, sErr
			}
			return timeline.PrincipalIdentity{
				ActorRef: sc.Principal, TenantRef: sc.Tenant, AuthorizedTenants: []string{sc.Tenant},
				EnvironmentRef: sc.Environment, AuthorizedEnvironments: []string{sc.Environment},
				Permissions: u.Command.Auth.GrantedPermissions(sc.Principal, sc.Tenant, sc.Environment),
			}, nil
		},
		csrfSecret,
		nil, nil,
	)
	if err != nil {
		t.Fatalf("standalone interactive handler: %v", err)
	}
	reqCmdNoTL := httptest.NewRequest(http.MethodGet, "https://cmdr.local/command/work-queue?return=/investigate/timeline", nil)
	reqCmdNoTL.Header.Set("Authorization", "Bearer "+tokCmdReadOnly)
	recCmdNoTL := httptest.NewRecorder()
	standaloneH.ServeHTTP(recCmdNoTL, reqCmdNoTL)
	if strings.Contains(recCmdNoTL.Body.String(), `href="/investigate/timeline"`) {
		t.Fatalf("L2 P1-3: standalone fallback cmdRetAuth must require timeline-entry.read for /investigate/timeline: %d %s", recCmdNoTL.Code, recCmdNoTL.Body.String())
	}
	reqTLNoInc := httptest.NewRequest(http.MethodGet, "https://cmdr.local/investigate/timeline?case_id="+url.QueryEscape(caseID)+"&return=/command/incidents", nil)
	reqTLNoInc.Header.Set("Authorization", "Bearer "+tokCmdReadOnly)
	recTLNoInc := httptest.NewRecorder()
	standaloneH.ServeHTTP(recTLNoInc, reqTLNoInc)
	if strings.Contains(recTLNoInc.Body.String(), `href="/command/incidents"`) {
		t.Fatalf("L2 P1-3: standalone fallback tlRetAuth must require PermIncidentRead for /command/incidents: %d %s", recTLNoInc.Code, recTLNoInc.Body.String())
	}

	// F03 P2-2: /case-source-navigation and /investigate/timeline/source-navigation MUST be mounted on UnifiedCMDRHTTPHandler
	// and /investigate/timeline/source-navigation registered in UnifiedCMDRRouteRegistry!
	navEntry, _, navOK := reg.Lookup("/investigate/timeline/source-navigation")
	if !navOK || navEntry.SurfaceKind != contextenvelope.SurfaceMountedHTTP || navEntry.Product != "investigate" {
		t.Fatalf("F03 P2-2: /investigate/timeline/source-navigation must be registered as mounted HTTP route, got ok=%v entry=%+v", navOK, navEntry)
	}
	entries := u.Investigate.TimelineStore.ListCaseEntries("tenant-a", "prod", caseID)
	if len(entries) == 0 {
		t.Fatalf("expected timeline entry on case %q for /case-source-navigation test", caseID)
	}
	entryID := entries[0].Entry.ID
	for _, navPath := range []string{"/case-source-navigation", "/investigate/timeline/source-navigation"} {
		rNavOK := doGET(navPath+"?case_id="+url.QueryEscape(caseID)+"&entry_id="+url.QueryEscape(entryID), tokAlice, "application/json")
		if rNavOK.Code != http.StatusOK || !strings.Contains(rNavOK.Body.String(), `"status":"ready"`) || !strings.Contains(rNavOK.Body.String(), `"return_case_id":"`+caseID+`"`) || !strings.Contains(rNavOK.Body.String(), `"return_is_authority":false`) {
			t.Fatalf("F03 P2-2: authorized GET %s expected 200 draft, got %d %s", navPath, rNavOK.Code, rNavOK.Body.String())
		}
		if rNavUnauth := doGET(navPath+"?case_id="+url.QueryEscape(caseID)+"&entry_id="+url.QueryEscape(entryID), "", "application/json"); rNavUnauth.Code != http.StatusUnauthorized {
			t.Fatalf("F03 P2-2: unauthenticated %s expected 401, got %d", navPath, rNavUnauth.Code)
		}
		if rNavCmdOnly := doGET(navPath+"?case_id="+url.QueryEscape(caseID)+"&entry_id="+url.QueryEscape(entryID), tokCmdReadOnly, "application/json"); rNavCmdOnly.Code != http.StatusNotFound {
			t.Fatalf("F03 P2-2: command-only caller on %s expected 404 fail-closed, got %d %s", navPath, rNavCmdOnly.Code, rNavCmdOnly.Body.String())
		}
		if rNavBadQ := doGET(navPath+"?case_id="+url.QueryEscape(caseID)+"&entry_id="+url.QueryEscape(entryID)+"&ui_state=error", tokAlice, "application/json"); rNavBadQ.Code != http.StatusBadRequest {
			t.Fatalf("F08: %s?ui_state=error expected 400, got %d", navPath, rNavBadQ.Code)
		}
	}

	// F06 P3-1: Standalone CommandInvestigateReturnAuthorizer requires BOTH PermInvestigateCaseRead AND timeline-entry.read for /investigate/timeline!
	standaloneRetNoTL := NewCommandInvestigateReturnAuthorizer("cmdreadonly", "tenant-a", "prod", u.Command.Auth, u.Command.CommandStore, u.Command.CommandOwner, u.Command.CaseBridge)
	decNoTL, err := standaloneRetNoTL.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin:   "/investigate/timeline",
		ProductRoot:    "investigate",
		Collection:     "timeline",
		TenantRef:      "tenant-a",
		EnvironmentRef: "prod",
	})
	if err != nil || decNoTL.Allowed || decNoTL.SafeFallbackRoute != "/investigate/cases" {
		t.Fatalf("F06 P3-1: standalone AuthorizeReturnRoute(/investigate/timeline) without timeline-entry.read must fail closed to /investigate/cases, got %+v err=%v", decNoTL, err)
	}
	standaloneRetAlice := NewCommandInvestigateReturnAuthorizer("alice", "tenant-a", "prod", u.Command.Auth, u.Command.CommandStore, u.Command.CommandOwner, u.Command.CaseBridge)
	u.Command.Auth.Grant("alice", "tenant-a", "prod", queue.PermInvestigateCaseRead, "perm.shared-capabilities.timeline-entry.read")
	decWithTL, err := standaloneRetAlice.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		ReturnOrigin:   "/investigate/timeline",
		ProductRoot:    "investigate",
		Collection:     "timeline",
		TenantRef:      "tenant-a",
		EnvironmentRef: "prod",
	})
	if err != nil || !decWithTL.Allowed {
		t.Fatalf("F06 P3-1: standalone AuthorizeReturnRoute(/investigate/timeline) with both perms expected Allowed, got %+v err=%v", decWithTL, err)
	}
	// L2 P2-3: UnifiedCMDRReturnAuthorizer MUST enforce identical timeline-entry.read parity on /investigate/timeline!
	const tokCaseOnlyUnified = "tok-case-only-no-tl-p23"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokCaseOnlyUnified, PrincipalID: "caseonlyp23", TenantID: "tenant-a", EnvironmentID: "prod",
		CommandPermissions: []string{queue.PermCommandRead},
		InvestigatePerms:   []string{queue.PermInvestigateCaseRead}, // NO perm.shared-capabilities.timeline-entry.read!
	}); err != nil {
		t.Fatalf("register caseonlyp23: %v", err)
	}
	for _, tlRet := range []string{"/investigate/timeline", "/case-timeline"} {
		rUnifiedNoTL := doGET("/command/tasks?return="+url.QueryEscape(tlRet), tokCaseOnlyUnified, "text/html")
		if rUnifiedNoTL.Code != http.StatusOK || strings.Contains(rUnifiedNoTL.Body.String(), `href="`+tlRet+`"`) {
			t.Fatalf("L2 P2-3/P2-1: UnifiedCMDRHTTPHandler must scrub ?return=%s without timeline-entry.read: %d %s", tlRet, rUnifiedNoTL.Code, rUnifiedNoTL.Body.String())
		}
		rUnifiedWithTL := doGET("/command/tasks?return="+url.QueryEscape(tlRet), tokAlice, "text/html")
		if rUnifiedWithTL.Code != http.StatusOK || !strings.Contains(rUnifiedWithTL.Body.String(), `href="`+tlRet+`"`) {
			t.Fatalf("L2 P2-3/P2-1: UnifiedCMDRHTTPHandler expected ?return=%s with both perms: %d %s", tlRet, rUnifiedWithTL.Code, rUnifiedWithTL.Body.String())
		}
	}
}

// TestCAPSTD006_UnifiedCMDRWorkspaceVersioningEndToEnd verifies CAP-STD-006 Tool Versioning,
// Compatibility and Deprecation wired live inside UnifiedCMDRWorkspace across HTTP/HTML,
// RouteRegistry, Platform Settings live projections, isolated product RBAC, and restart reload.
func TestCAPSTD006_UnifiedCMDRWorkspaceVersioningEndToEnd(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	csrfSecret := []byte("0123456789abcdef0123456789abcdef-unified-std006")

	// Verify all 7 CAP-STD-006 routes and compare_with query param are registered in UnifiedCMDRRouteRegistry!
	reg := UnifiedCMDRRouteRegistry()
	for _, route := range []string{
		"/studio/tools/versions/create",
		"/studio/tools/versions/compare",
		"/studio/tools/versions/compatibility",
		"/studio/tools/versions/deprecate",
		"/studio/tools/versions/supersede",
		"/studio/tools/versions/disable",
		"/studio/tools/versions/retire",
	} {
		entry, _, ok := reg.Lookup(route)
		if !ok || entry.SurfaceKind != contextenvelope.SurfaceMountedHTTP {
			t.Fatalf("UnifiedCMDRRouteRegistry missing mounted CAP-STD-006 route %s", route)
		}
	}

	u, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("NewUnifiedCMDRWorkspaceWithClock: %v", err)
	}
	const tokStd = "tok-unified-std006-studio-01"
	const tokInvOnly = "tok-unified-std006-invonly-02"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokStd, PrincipalID: "alice", TenantID: "tenant-a", EnvironmentID: "prod",
		StudioPermissions: []string{
			studiocatalog.PermStudioLibraryRead,
			studiocatalog.PermStudioArtifactManage,
			studiocatalog.PermCmdrStudioVersionRead,
			studiocatalog.PermCmdrStudioVersionManage,
		},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession studio: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokInvOnly, PrincipalID: "bob", TenantID: "tenant-a", EnvironmentID: "prod",
		InvestigatePerms: []string{casequeue.PermCaseRead},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession inv-only: %v", err)
	}

	ctx := context.Background()
	stdAuth := studiocatalog.NewAuthContext("alice", "tenant-a", []string{"tenant-a"},
		studiocatalog.PermStudioLibraryRead, studiocatalog.PermStudioArtifactManage,
		studiocatalog.PermCmdrStudioVersionRead, studiocatalog.PermCmdrStudioVersionManage,
	).WithEnvironment("prod", "prod")
	if _, err := u.StudioToolSvc.CreateDraftTool(ctx, &stdAuth, &studiocatalog.CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "tool-u006",
		Name: "unified-tool", DisplayName: "Unified Tool", Purpose: "Test unified CAP-STD-006",
		Owner:               studiocatalog.Owner{OwnerID: "team-1", OwnerName: "Team 1", OwnerType: "team"},
		ExecutionNature:     studiocatalog.ExecutionNatureDeterministic,
		SupportedOperations: []string{"scan"},
		ActionClass:         studiocatalog.ActionClass1Assessment, RiskClassification: studiocatalog.RiskClassificationLow,
	}); err != nil {
		t.Fatalf("CreateDraftTool: %v", err)
	}
	if _, err := u.StudioToolSvc.UpdateDraftTool(ctx, &stdAuth, &studiocatalog.UpdateDraftToolRequest{
		TenantRef: "tenant-a", ToolID: "tool-u006", FunctionalState: studiocatalog.ToolStateAvailableReference, Reason: "promote",
	}); err != nil {
		t.Fatalf("UpdateDraftTool: %v", err)
	}
	if _, errEnv := u.StudioToolVersionSvc.CreateToolVersion(ctx, stdAuth, studiocatalog.CreateToolVersionRequest{
		TenantRef: "tenant-a", ToolID: "tool-u006", BaseVersion: "0.1.0", NewVersion: "1.0.0", Reason: "initial pinned v1.0.0",
	}); errEnv != nil {
		t.Fatalf("CreateToolVersion 1.0.0: %v", errEnv)
	}

	h, err := u.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("NewUnifiedCMDRHTTPHandler: %v", err)
	}
	getReq := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	g := getReq("/studio/tools/tool-u006?version=1.0.0", tokStd, "application/json")
	if g.Code != http.StatusOK {
		t.Fatalf("GET /studio/tools/tool-u006 expected 200, got %d %s", g.Code, g.Body.String())
	}
	var gm map[string]any
	if err := json.Unmarshal(g.Body.Bytes(), &gm); err != nil {
		t.Fatalf("unmarshal GET: %v", err)
	}
	csrfTok, _ := gm["csrf_token"].(string)

	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Create 2.0.0 & deprecate 1.0.0 through UnifiedCMDRHTTPHandler!
	if r := postJSON("/studio/tools/versions/create", tokStd, csrfTok, map[string]any{
		"tool_id": "tool-u006", "base_version": "1.0.0", "new_version": "2.0.0", "reason": "unified v2",
	}); r.Code != http.StatusCreated {
		t.Fatalf("unified create version expected 201, got %d %s", r.Code, r.Body.String())
	}
	if r := postJSON("/studio/tools/versions/deprecate", tokStd, csrfTok, map[string]any{
		"tool_id": "tool-u006", "tool_version": "1.0.0", "replacement_version": "2.0.0", "reason": "unified deprecate",
	}); r.Code != http.StatusOK {
		t.Fatalf("unified deprecate expected 200, got %d %s", r.Code, r.Body.String())
	}
	// Product isolation: Investigate-only principal MUST receive 403 on Studio version endpoints!
	if r := getReq("/studio/tools/tool-u006?version=1.0.0&compare_with=2.0.0", tokInvOnly, "application/json"); r.Code != http.StatusForbidden {
		t.Fatalf("investigate-only GET /studio/tools expected 403, got %d", r.Code)
	}

	// Cold reload UnifiedCMDRWorkspace from disk and confirm deprecated 1.0.0 & 2.0.0 survived durably without silent upgrade!
	u2, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("reload UnifiedCMDRWorkspace: %v", err)
	}
	h2, err := u2.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("reloaded NewUnifiedCMDRHTTPHandler: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/tools/tool-u006?version=1.0.0&compare_with=2.0.0", nil)
	req2.Header.Set("Authorization", "Bearer "+tokStd)
	req2.Header.Set("Accept", "text/html")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `data-pinned-version="1.0.0"`) || !strings.Contains(rec2.Body.String(), `data-canonical-state="deprecated"`) || !strings.Contains(rec2.Body.String(), `data-deterministic-matrix="true"`) {
		t.Fatalf("reloaded HTML missing persisted deprecated 1.0.0 & comparison matrix: %d %s", rec2.Code, rec2.Body.String())
	}
}

// TestCAPSTD011_UnifiedCMDRWorkspaceSkillCompositionEndToEnd verifies net-new CAP-STD-011
// (Skill Composition, Dependencies and Preconditions) wired live into UnifiedCMDRWorkspace &
// UnifiedCMDRHTTPHandler with durable disk persistence, cold reload, and cross-product isolation.
func TestCAPSTD011_UnifiedCMDRWorkspaceSkillCompositionEndToEnd(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	csrfSecret := []byte("0123456789abcdef0123456789abcdef-unified-std011")

	u, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("NewUnifiedCMDRWorkspaceWithClock: %v", err)
	}
	if u.StudioSkillCompositionSvc == nil {
		t.Fatal("expected UnifiedCMDRWorkspace.StudioSkillCompositionSvc wired")
	}
	const tokStd = "tok-u011-studio-0001"
	const tokInvOnly = "tok-u011-inv-0002"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokStd, PrincipalID: "claire", TenantID: "tenant-a", EnvironmentID: "prod",
		StudioPermissions: []string{
			studiocatalog.PermStudioLibraryRead,
			studiocatalog.PermStudioArtifactManage,
			studiocatalog.PermStudioSkillRead,
			studiocatalog.PermStudioSkillManage,
			studiocatalog.PermCmdrStudioVersionRead,
		},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession studio: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokInvOnly, PrincipalID: "bob", TenantID: "tenant-a", EnvironmentID: "prod",
		InvestigatePerms: []string{casequeue.PermCaseRead},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession inv-only: %v", err)
	}

	ctx := context.Background()
	stdAuth := studiocatalog.NewAuthContext("claire", "tenant-a", []string{"tenant-a"},
		studiocatalog.PermStudioLibraryRead, studiocatalog.PermStudioArtifactManage,
		studiocatalog.PermStudioSkillRead, studiocatalog.PermStudioSkillManage,
		studiocatalog.PermCmdrStudioVersionRead,
	).WithEnvironment("prod", "prod")

	// Seed a pinned Tool 0.1.0 (available-reference) and a draft Skill!
	if _, err := u.StudioToolSvc.CreateDraftTool(ctx, &stdAuth, &studiocatalog.CreateDraftToolRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "tool-u011",
		Name: "unified-comp-tool", DisplayName: "Unified Comp Tool", Purpose: "Test unified CAP-STD-011",
		Owner:               studiocatalog.Owner{OwnerID: "team-1", OwnerName: "Team 1", OwnerType: "team"},
		ExecutionNature:     studiocatalog.ExecutionNatureDeterministic,
		SupportedOperations: []string{"enrich"},
		ActionClass:         studiocatalog.ActionClass1Assessment, RiskClassification: studiocatalog.RiskClassificationLow,
	}); err != nil {
		t.Fatalf("CreateDraftTool: %v", err)
	}
	if _, err := u.StudioToolSvc.UpdateDraftTool(ctx, &stdAuth, &studiocatalog.UpdateDraftToolRequest{
		TenantRef: "tenant-a", ToolID: "tool-u011", FunctionalState: studiocatalog.ToolStateAvailableReference, Reason: "promote",
	}); err != nil {
		t.Fatalf("UpdateDraftTool: %v", err)
	}
	sk, skErr := u.StudioSkillSvc.CreateDraftSkill(ctx, stdAuth, studiocatalog.CreateDraftSkillRequest{
		TenantRef: "tenant-a", EnvironmentID: "prod", ID: "sk-u011", Name: "unified-comp-skill",
		Purpose: "Unified CAP-STD-011 test", BehaviorSummary: "Bounded analysis",
		Owner:             studiocatalog.Owner{OwnerID: "team-1", OwnerName: "Team 1", OwnerType: "team"},
		IntendedConsumers: []string{"investigate"},
		Constraints:       studiocatalog.SkillConstraints{PermissionLimits: []string{"perm.studio.skill.read"}, HasNonAIFallback: true},
		SemVer:            "1.0.0", Reason: "seed unified skill",
	})
	if skErr != nil {
		t.Fatalf("CreateDraftSkill: %v", skErr)
	}

	h, err := u.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("NewUnifiedCMDRHTTPHandler: %v", err)
	}
	getReq := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	g := getReq("/studio/skills/sk-u011?version=1.0.0", tokStd, "application/json")
	if g.Code != http.StatusOK {
		t.Fatalf("GET /studio/skills/sk-u011 expected 200, got %d %s", g.Code, g.Body.String())
	}
	var gm map[string]any
	_ = json.Unmarshal(g.Body.Bytes(), &gm)
	csrfTok, _ := gm["csrf_token"].(string)

	// Attach tool-u011@0.1.0 via UnifiedCMDRHTTPHandler /studio/skills/composition/update!
	rUpd := postJSON("/studio/skills/composition/update", tokStd, csrfTok, map[string]any{
		"skill_id":          "sk-u011",
		"expected_revision": sk.Revision,
		"tool_dependencies": []map[string]any{{"tool_id": "tool-u011", "pinned_version": "0.1.0", "required": true}},
		"preconditions":     []string{"tenant verified"},
		"reason":            "unified attach dep",
	})
	if rUpd.Code != http.StatusOK {
		t.Fatalf("unified /composition/update expected 200, got %d %s", rUpd.Code, rUpd.Body.String())
	}
	// Cross-product isolation: Investigate-only principal MUST receive 403!
	if r := getReq("/studio/skills/sk-u011?version=1.0.0", tokInvOnly, "application/json"); r.Code != http.StatusForbidden {
		t.Fatalf("investigate-only GET /studio/skills expected 403, got %d", r.Code)
	}

	// Cold reload UnifiedCMDRWorkspace from disk and confirm persisted composition graph + HTML markers survive!
	u2, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("reload UnifiedCMDRWorkspace: %v", err)
	}
	h2, err := u2.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("reloaded NewUnifiedCMDRHTTPHandler: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/sk-u011?version=1.0.0", nil)
	req2.Header.Set("Authorization", "Bearer "+tokStd)
	req2.Header.Set("Accept", "text/html")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `data-capability="CAP-STD-011"`) || !strings.Contains(rec2.Body.String(), `data-composition-state="complete"`) || !strings.Contains(rec2.Body.String(), `tool-u011`) {
		t.Fatalf("reloaded HTML missing persisted CAP-STD-011 composition state: %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestCAPSTD012_UnifiedCMDRWorkspaceSkillIOEndToEnd(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	u, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("NewUnifiedCMDRWorkspaceWithClock: %v", err)
	}

	tokStd := "tok-unified-std012-studio-001"
	tokInvOnly := "tok-unified-std012-inv-001"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokStd, PrincipalID: "designer-u012", TenantID: "tenant-u012", EnvironmentID: "env-prod",
		ExpiresAt: now.Add(time.Hour),
		StudioPermissions: []string{
			studiocatalog.PermStudioLibraryRead,
			studiocatalog.PermStudioSkillRead,
			studiocatalog.PermStudioSkillManage,
			studiocatalog.PermStudioArtifactManage,
		},
		SettingsPermissions: []string{
			platformsettings.PermPlatformSettingsTenantRead,
			platformsettings.PermPlatformSettingsEnvironmentRead,
			platformsettings.PermPlatformSettingsSecretRefRead,
			platformsettings.PermPlatformSettingsSecretRefManage,
		},
		SettingsStepUpAt:      &now,
		SettingsStepUpProofID: "stepup-u012",
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession studio: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokInvOnly, PrincipalID: "inv-u012", TenantID: "tenant-u012", EnvironmentID: "env-prod",
		ExpiresAt:        now.Add(time.Hour),
		InvestigatePerms: []string{"perm.investigate.case.read"},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession inv-only: %v", err)
	}

	// Register live Platform Settings Secret Reference + allow Studio consumer access!
	u.SettingsGovGate.AllowScope("tenant-u012", "env-prod", platformsettings.ActionSecretRegister)
	u.SettingsConsumerPolicy.Allow("tenant-u012", "env-prod", "cmdr-studio", "", "studio", "validate-binding")
	u.SettingsConsumerPolicy.Allow("tenant-u012", "env-prod", "cmdr-studio", "", "", "validate-binding")
	setAuth := platformsettings.NewAuthContext("designer-u012", "tenant-u012",
		platformsettings.PermPlatformSettingsTenantRead,
		platformsettings.PermPlatformSettingsEnvironmentRead,
		platformsettings.PermPlatformSettingsSecretRefRead,
		platformsettings.PermPlatformSettingsSecretRefManage).
		WithEnvironment("env-prod", "env-prod").
		WithStepUp(now, "stepup-u012")
	if _, errEnv := u.SettingsSecretsSvc.RegisterSecretReference(
		context.Background(),
		setAuth,
		platformsettings.RegisterSecretReferenceRequest{
			RefID:            "sec-u012-api",
			TenantID:         "tenant-u012",
			EnvironmentID:    "env-prod",
			Purpose:          "Unified Enrich API Secret Ref",
			SecretType:       "api-key",
			OpaqueLocator:    "opaque:sec-u012-api",
			AllowedConsumers: []string{"cmdr-studio"},
			AllowedScopes:    []string{"studio"},
			InitialState:     platformsettings.SecretRefStateActive,
			ExpiresAt:        now.Add(24 * time.Hour),
			Reason:           "unified CAP-STD-012 seed",
		},
	); errEnv != nil {
		t.Fatalf("RegisterSecretReference: %v", errEnv)
	}

	// Seed pinned Tool & Output Contract
	if err := u.StudioStore.ToolStore().Create(context.Background(), &studiocatalog.ToolDefinition{
		ID: "tool-u012", TenantID: "tenant-u012", EnvironmentID: "env-prod",
		Name: "Unified Enrich Tool", DisplayName: "Unified Enrich Tool", Purpose: "Host enrich",
		ExecutionNature: studiocatalog.ExecutionNatureDeterministic,
		FunctionalState: studiocatalog.ToolStateAvailableReference,
		Version:         studiocatalog.VersionInfo{VersionID: "tool-u012@1.0.0", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		Owner:           studiocatalog.Owner{OwnerID: "owner-u012", OwnerName: "SecEng", OwnerType: "team", DisplayName: "SecEng"},
		InputContract: &studiocatalog.ToolInputContract{
			ToolID: "tool-u012", ToolVersion: "1.0.0", TenantID: "tenant-u012", EnvironmentID: "env-prod",
			Parameters: []studiocatalog.InputParameterDefinition{
				{Name: "host_id", FunctionalType: studiocatalog.FunctionalTypeString, Required: true},
				{Name: "api_secret", FunctionalType: studiocatalog.FunctionalTypeSecretRef, Required: true, IsSensitive: true, SecretRefPolicy: &studiocatalog.SecretRefPolicy{AllowedSecretTypes: []string{"api-key"}, RequiredScope: "studio"}},
			},
		},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create tool-u012: %v", err)
	}
	if err := u.StudioToolOutputStore.Put(context.Background(), studiocatalog.ToolOutputContract{
		ToolID: "tool-u012", ToolVersion: "1.0.0", TenantID: "tenant-u012", EnvironmentID: "env-prod",
		Fields: []studiocatalog.OutputFieldDefinition{{Name: "host_verdict", FunctionalType: "string", Required: true}},
	}); err != nil {
		t.Fatalf("put output contract tool-u012: %v", err)
	}

	stdAuth := studiocatalog.NewAuthContext("designer-u012", "tenant-u012", []string{"tenant-u012"},
		studiocatalog.PermStudioLibraryRead, studiocatalog.PermStudioSkillRead, studiocatalog.PermStudioSkillManage).
		WithEnvironment("env-prod", "env-prod")
	sk, errEnv := u.StudioSkillSvc.CreateDraftSkill(context.Background(), stdAuth, studiocatalog.CreateDraftSkillRequest{
		TenantRef: "tenant-u012", EnvironmentID: "env-prod",
		ID: "skill-u012", Name: "Unified Skill IO", DisplayName: "Unified Skill IO",
		Purpose: "Verify CAP-STD-012 across unified CMDR app", BehaviorSummary: "Deterministic host I/O mapping",
		Owner:             studiocatalog.Owner{OwnerID: "designer-u012", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		IntendedConsumers: []string{"investigate"},
		InputSchema: []studiocatalog.Parameter{
			{Name: "host_id", Type: "string", Required: true},
			{Name: "api_secret", Type: "secret-ref", Required: true},
		},
		OutputSchema: []studiocatalog.Parameter{
			{Name: "host_verdict", Type: "string", Required: true},
		},
		ToolDependencies: []studiocatalog.SkillToolDependencyRef{
			{ToolID: "tool-u012", PinnedVersion: "1.0.0", Required: true},
		},
		Constraints: studiocatalog.SkillConstraints{PermissionLimits: []string{studiocatalog.PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Deterministic"},
		SemVer:      "1.0.0", Reason: "unified CAP-STD-012 seed",
	})
	if errEnv != nil {
		t.Fatalf("CreateDraftSkill: %v", errEnv)
	}

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-u012")
	h, err := u.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("NewUnifiedCMDRHTTPHandler: %v", err)
	}
	getReq := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	g := getReq("/studio/skills/skill-u012?version=1.0.0", tokStd, "application/json")
	if g.Code != http.StatusOK {
		t.Fatalf("GET /studio/skills/skill-u012: %d %s", g.Code, g.Body.String())
	}
	var gm map[string]any
	_ = json.Unmarshal(g.Body.Bytes(), &gm)
	csrfTok, _ := gm["csrf_token"].(string)

	// 1. Save ToolInputMappings & ConsumerOutputMappings via unified HTTP
	rUpd := postJSON("/studio/skills/io/update", tokStd, csrfTok, map[string]any{
		"skill_id":          "skill-u012",
		"expected_revision": sk.Revision,
		"tool_input_mappings": []map[string]any{
			{"tool_id": "tool-u012", "tool_version": "1.0.0", "target_parameter": "host_id", "source_kind": "skill-input", "skill_input_name": "host_id", "required": true},
			{"tool_id": "tool-u012", "tool_version": "1.0.0", "target_parameter": "api_secret", "source_kind": "skill-input", "skill_input_name": "api_secret", "required": true},
		},
		"consumer_output_mappings": []map[string]any{
			{"skill_output_name": "host_verdict", "consumer_product": "investigate", "consumer_field": "case_verdict", "functional_type": "string", "source_tool_id": "tool-u012", "source_tool_version": "1.0.0", "source_tool_output_field": "host_verdict", "required": true},
		},
		"reason": "unified CAP-STD-012 mappings",
	})
	if rUpd.Code != http.StatusOK {
		t.Fatalf("unified /io/update expected 200, got %d %s", rUpd.Code, rUpd.Body.String())
	}

	// 2. Validate bindings LIVE against Platform Settings SecretReferenceService!
	rVal := postJSON("/studio/skills/io/validate", tokStd, csrfTok, map[string]any{
		"skill_id":         "skill-u012",
		"version":          "1.0.0",
		"consumer_product": "investigate",
		"bindings": []map[string]any{
			{"parameter_name": "host_id", "source_type": "literal", "value": "host-u012"},
			{"parameter_name": "api_secret", "source_type": "secret-ref", "secret_ref": map[string]any{"ref_id": "sec-u012-api", "owner": "Settings", "secret_type": "api-key"}},
		},
	})
	if rVal.Code != http.StatusOK || !strings.Contains(rVal.Body.String(), `"valid":true`) || !strings.Contains(rVal.Body.String(), `"secret_authority_verified":true`) {
		t.Fatalf("unified /io/validate expected live valid+verified, got %d %s", rVal.Code, rVal.Body.String())
	}

	// 3. Cross-product isolation: Investigate-only principal MUST receive 403 on /studio/skills/io/validate!
	if r := postJSON("/studio/skills/io/validate", tokInvOnly, csrfTok, map[string]any{"skill_id": "skill-u012"}); r.Code != http.StatusForbidden {
		t.Fatalf("investigate-only /io/validate expected 403, got %d", r.Code)
	}

	// 4. Execution verb guard on unified handler
	if r := postJSON("/studio/skills/io/execute", tokStd, csrfTok, map[string]any{}); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "execution-blocked") {
		t.Fatalf("unified /io/execute expected 400 execution-blocked, got %d %s", r.Code, r.Body.String())
	}

	// 5. Cold reload UnifiedCMDRWorkspace from disk and confirm persisted CAP-STD-012 HTML markers survive!
	u2, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("reload UnifiedCMDRWorkspace: %v", err)
	}
	h2, err := u2.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("reloaded NewUnifiedCMDRHTTPHandler: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-u012?version=1.0.0", nil)
	req2.Header.Set("Authorization", "Bearer "+tokStd)
	req2.Header.Set("Accept", "text/html")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `data-capability="CAP-STD-012"`) || !strings.Contains(rec2.Body.String(), `case_verdict`) || !strings.Contains(rec2.Body.String(), `data-raw-secrets-allowed="false"`) {
		t.Fatalf("reloaded HTML missing persisted CAP-STD-012 state: %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestCAPSTD013_UnifiedCMDRWorkspaceSkillVersioningEndToEnd(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 30, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	u, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("NewUnifiedCMDRWorkspaceWithClock: %v", err)
	}

	tokStd := "tok-unified-std013-studio-001"
	tokInvOnly := "tok-unified-std013-inv-001"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokStd, PrincipalID: "designer-u013", TenantID: "tenant-u013", EnvironmentID: "env-prod",
		ExpiresAt: now.Add(time.Hour),
		StudioPermissions: []string{
			studiocatalog.PermStudioLibraryRead,
			studiocatalog.PermStudioSkillRead,
			studiocatalog.PermStudioSkillManage,
			studiocatalog.PermCmdrStudioVersionRead,
			studiocatalog.PermCmdrStudioVersionManage,
			studiocatalog.PermStudioArtifactManage,
		},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession studio: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokInvOnly, PrincipalID: "inv-u013", TenantID: "tenant-u013", EnvironmentID: "env-prod",
		ExpiresAt:        now.Add(time.Hour),
		InvestigatePerms: []string{"perm.investigate.case.read"},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession inv-only: %v", err)
	}

	// Seed available v1.0.0 Skill
	stdAuth := studiocatalog.NewAuthContext("designer-u013", "tenant-u013", []string{"tenant-u013"},
		studiocatalog.PermStudioLibraryRead, studiocatalog.PermStudioSkillRead, studiocatalog.PermStudioSkillManage,
		studiocatalog.PermCmdrStudioVersionRead, studiocatalog.PermCmdrStudioVersionManage).
		WithEnvironment("env-prod", "env-prod")
	sk, errEnv := u.StudioSkillSvc.CreateDraftSkill(context.Background(), stdAuth, studiocatalog.CreateDraftSkillRequest{
		TenantRef: "tenant-u013", EnvironmentID: "env-prod",
		ID: "skill-u013", Name: "Unified Skill Version", DisplayName: "Unified Skill Version",
		Purpose: "Verify CAP-STD-013 across unified CMDR app", BehaviorSummary: "Deterministic host triage",
		Owner:             studiocatalog.Owner{OwnerID: "designer-u013", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		IntendedConsumers: []string{"investigate"},
		InputSchema:       []studiocatalog.Parameter{{Name: "host_id", Type: "string", Required: true}},
		OutputSchema:      []studiocatalog.Parameter{{Name: "verdict", Type: "string", Required: true}},
		Constraints:       studiocatalog.SkillConstraints{PermissionLimits: []string{studiocatalog.PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Deterministic"},
		SemVer:            "1.0.0", Reason: "unified CAP-STD-013 seed",
	})
	if errEnv != nil {
		t.Fatalf("CreateDraftSkill: %v", errEnv)
	}
	sk, _, errEnv = u.StudioSkillSvc.TransitionSkillState(context.Background(), stdAuth, studiocatalog.TransitionSkillStateRequest{
		TenantRef: "tenant-u013", SkillID: sk.ID, ExpectedRevision: sk.Revision, TargetState: studiocatalog.SkillStateReviewReady, Reason: "review-ready",
	})
	if errEnv != nil {
		t.Fatalf("Transition review-ready: %v", errEnv)
	}
	if _, _, errEnv = u.StudioSkillSvc.TransitionSkillState(context.Background(), stdAuth, studiocatalog.TransitionSkillStateRequest{
		TenantRef: "tenant-u013", SkillID: sk.ID, ExpectedRevision: sk.Revision, TargetState: studiocatalog.SkillStateAvailable, Reason: "available",
	}); errEnv != nil {
		t.Fatalf("Transition available: %v", errEnv)
	}

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-u013")
	h, err := u.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("NewUnifiedCMDRHTTPHandler: %v", err)
	}
	getReq := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	g := getReq("/studio/skills/skill-u013?version=1.0.0", tokStd, "application/json")
	if g.Code != http.StatusOK {
		t.Fatalf("GET /studio/skills/skill-u013: %d %s", g.Code, g.Body.String())
	}
	var gm map[string]any
	_ = json.Unmarshal(g.Body.Bytes(), &gm)
	csrfTok, _ := gm["csrf_token"].(string)

	// 1. Create v2.0.0 via unified HTTP
	rCreate := postJSON("/studio/skills/versions/create", tokStd, csrfTok, map[string]any{
		"skill_id": "skill-u013", "base_version": "1.0.0", "new_version": "2.0.0", "target_state": "available",
		"output_schema": []map[string]any{
			{"name": "verdict", "type": "string", "required": true},
			{"name": "risk_score", "type": "number", "required": false},
		},
		"reason": "unified v2.0.0",
	})
	if rCreate.Code != http.StatusCreated {
		t.Fatalf("unified /versions/create expected 201, got %d %s", rCreate.Code, rCreate.Body.String())
	}

	// 2. Compare 1.0.0 vs 2.0.0 & Deprecate 1.0.0 pointing to 2.0.0 (zero silent upgrade)
	rCmp := postJSON("/studio/skills/versions/compare", tokStd, csrfTok, map[string]any{
		"skill_id": "skill-u013", "from_version": "1.0.0", "to_version": "2.0.0",
	})
	if rCmp.Code != http.StatusOK || !strings.Contains(rCmp.Body.String(), `"deterministic_matrix":true`) {
		t.Fatalf("unified /versions/compare expected 200, got %d %s", rCmp.Code, rCmp.Body.String())
	}
	rDep := postJSON("/studio/skills/versions/deprecate", tokStd, csrfTok, map[string]any{
		"skill_id": "skill-u013", "skill_version": "1.0.0", "replacement_skill_id": "skill-u013", "replacement_version": "2.0.0",
		"migration_notice": "Evaluate v2.0.0 risk_score explicitly", "reason": "unified deprecate v1",
	})
	if rDep.Code != http.StatusOK {
		t.Fatalf("unified /versions/deprecate expected 200, got %d %s", rDep.Code, rDep.Body.String())
	}

	// 3. Cross-product isolation: Investigate-only principal MUST receive 403!
	if r := postJSON("/studio/skills/versions/compare", tokInvOnly, csrfTok, map[string]any{"skill_id": "skill-u013", "from_version": "1.0.0", "to_version": "2.0.0"}); r.Code != http.StatusForbidden {
		t.Fatalf("investigate-only /versions/compare expected 403, got %d", r.Code)
	}

	// 4. Execution verb guard on unified handler
	if r := postJSON("/studio/skills/versions/execute", tokStd, csrfTok, map[string]any{}); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "execution-blocked") {
		t.Fatalf("unified /versions/execute expected 400 execution-blocked, got %d %s", r.Code, r.Body.String())
	}

	// 5. Cold reload UnifiedCMDRWorkspace from disk and confirm persisted CAP-STD-013 deprecation + comparison matrix HTML!
	u2, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("reload UnifiedCMDRWorkspace: %v", err)
	}
	h2, err := u2.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("reloaded NewUnifiedCMDRHTTPHandler: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-u013?version=1.0.0&compare_with=2.0.0", nil)
	req2.Header.Set("Authorization", "Bearer "+tokStd)
	req2.Header.Set("Accept", "text/html")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `data-capability="CAP-STD-013"`) || !strings.Contains(rec2.Body.String(), `data-deprecation-notice="true"`) || !strings.Contains(rec2.Body.String(), `data-skill-comparison="true"`) {
		t.Fatalf("reloaded HTML missing persisted CAP-STD-013 state: %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestCAPSTD014_UnifiedCMDRWorkspaceSkillDiscoveryEndToEnd(t *testing.T) {
	now := time.Date(2026, 12, 31, 1, 30, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	dir := t.TempDir()

	u, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("NewUnifiedCMDRWorkspaceWithClock: %v", err)
	}

	tokStd := "unified-tok-std014-designer"
	tokInvOnly := "unified-tok-std014-invonly"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokStd, PrincipalID: "designer-u014", TenantID: "tenant-u014", EnvironmentID: "env-prod",
		ExpiresAt: now.Add(time.Hour),
		StudioPermissions: []string{
			studiocatalog.PermStudioLibraryRead,
			studiocatalog.PermStudioSkillRead,
			studiocatalog.PermStudioSkillManage,
			studiocatalog.PermCmdrStudioVersionRead,
			studiocatalog.PermCmdrStudioVersionManage,
			studiocatalog.PermStudioArtifactManage,
		},
		InvestigatePerms: []string{casequeue.PermCaseRead, casequeue.PermCaseCreate},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession designer: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokInvOnly, PrincipalID: "inv-u014", TenantID: "tenant-u014", EnvironmentID: "env-prod",
		ExpiresAt:        now.Add(time.Hour),
		InvestigatePerms: []string{casequeue.PermCaseRead},
	}); err != nil {
		t.Fatalf("RegisterUnifiedSession inv-only: %v", err)
	}

	// Seed a real Investigate Case (to prove live CAP-SET-004 return_origin + zero external mutation by Studio).
	invCaller := casequeue.CallerContext{
		ActorRef:               "designer-u014",
		TenantRef:              "tenant-u014",
		AuthorizedTenants:      []string{"tenant-u014"},
		EnvironmentRef:         "env-prod",
		AuthorizedEnvironments: []string{"env-prod"},
		Permissions:            []string{casequeue.PermCaseRead, casequeue.PermCaseCreate},
		CorrelationID:          "corr-u014-case",
	}
	createdCase, cErr := u.Investigate.Cases.CreateCase(context.Background(), invCaller, casequeue.CreateCaseRequest{
		Title:     "Suspicious lateral movement",
		Objective: "Investigate host pivots",
		Scope:     "env-prod",
		Rationale: "CAP-STD-014 cross-product consumer link verification",
	})
	if cErr != nil {
		t.Fatalf("CreateCase: %v", cErr)
	}
	caseBefore, okBefore := u.Investigate.CaseStore.GetCase("tenant-u014", createdCase.CaseID)
	if !okBefore {
		t.Fatalf("expected seeded case in CaseStore")
	}
	caseReturnPath := "/investigate/cases/" + createdCase.CaseID

	// Seed Tool (requiring PermStudioDeploymentManage for invocation, which designer-u014 intentionally lacks -> Given 1!)
	stdAuth := studiocatalog.NewAuthContext("designer-u014", "tenant-u014", []string{"tenant-u014"},
		studiocatalog.PermStudioLibraryRead, studiocatalog.PermStudioSkillRead, studiocatalog.PermStudioSkillManage,
		studiocatalog.PermCmdrStudioVersionRead, studiocatalog.PermCmdrStudioVersionManage, studiocatalog.PermStudioArtifactManage).
		WithEnvironment("env-prod", "env-prod")
	if err := u.StudioStore.ToolStore().Create(context.Background(), &studiocatalog.ToolDefinition{
		ID: "tool-u014-edr", TenantID: "tenant-u014", EnvironmentID: "env-prod",
		Name: "EDR Query", DisplayName: "EDR Query", Description: "Host lookup",
		FunctionalState: studiocatalog.ToolStateAvailableReference, ActionClass: studiocatalog.ActionClass0Observation,
		RiskClassification:  studiocatalog.RiskClassificationMedium,
		Owner:               studiocatalog.Owner{OwnerID: "designer-u014", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		Version:             studiocatalog.VersionInfo{VersionID: "tool-u014-v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		RuntimeAvailability: studiocatalog.RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", AuthoritativeSource: "settings-health-producer", EvidenceRef: "ev-u014-edr", ToolVersion: "1.0.0", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
		Boundary:            studiocatalog.ToolContractBoundary{},
		CreatedAt:           now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed tool: %v", err)
	}

	// Seed available v1.0.0 Skill referencing tool-u014-edr.
	sk, errEnv := u.StudioSkillSvc.CreateDraftSkill(context.Background(), stdAuth, studiocatalog.CreateDraftSkillRequest{
		TenantRef: "tenant-u014", EnvironmentID: "env-prod",
		ID: "skill-u014", Name: "Unified Host Enrichment", DisplayName: "Unified Host Enrichment",
		Purpose: "Verify CAP-STD-014 across unified CMDR workspace", BehaviorSummary: "Deterministic host lookup",
		Owner:             studiocatalog.Owner{OwnerID: "designer-u014", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		IntendedConsumers: []string{"investigate"},
		ToolDependencies:  []studiocatalog.SkillToolDependencyRef{{ToolID: "tool-u014-edr", PinnedVersion: "1.0.0", Required: true, Purpose: "EDR host lookup"}},
		InputSchema:       []studiocatalog.Parameter{{Name: "host_id", Type: "string", Required: true}},
		OutputSchema:      []studiocatalog.Parameter{{Name: "verdict", Type: "string", Required: true}},
		Constraints:       studiocatalog.SkillConstraints{PermissionLimits: []string{studiocatalog.PermStudioSkillRead}, HasNonAIFallback: true, NonAIFallbackDescription: "Deterministic"},
		SemVer:            "1.0.0", Reason: "unified CAP-STD-014 seed",
	})
	if errEnv != nil {
		t.Fatalf("CreateDraftSkill: %v", errEnv)
	}
	sk, _, errEnv = u.StudioSkillSvc.TransitionSkillState(context.Background(), stdAuth, studiocatalog.TransitionSkillStateRequest{
		TenantRef: "tenant-u014", SkillID: sk.ID, ExpectedRevision: sk.Revision, TargetState: studiocatalog.SkillStateReviewReady, Reason: "review-ready",
	})
	if errEnv != nil {
		t.Fatalf("Transition review-ready: %v", errEnv)
	}
	if _, _, errEnv = u.StudioSkillSvc.TransitionSkillState(context.Background(), stdAuth, studiocatalog.TransitionSkillStateRequest{
		TenantRef: "tenant-u014", SkillID: sk.ID, ExpectedRevision: sk.Revision, TargetState: studiocatalog.SkillStateAvailable, Reason: "available",
	}); errEnv != nil {
		t.Fatalf("Transition available: %v", errEnv)
	}

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-u014")
	h, err := u.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("NewUnifiedCMDRHTTPHandler: %v", err)
	}
	getReq := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Discover & Inspect Skill with Given 1: visible to designer-u014 while Tool invoke perm absent!
	g := getReq("/studio/skills/skill-u014?consumer=investigate&return="+caseReturnPath, tokStd, "application/json")
	if g.Code != http.StatusOK {
		t.Fatalf("GET /studio/skills/skill-u014: %d %s", g.Code, g.Body.String())
	}
	var gm map[string]any
	_ = json.Unmarshal(g.Body.Bytes(), &gm)
	csrfTok, _ := gm["csrf_token"].(string)
	if !strings.Contains(g.Body.String(), `"tool_invoke_permissions_inherited":false`) || !strings.Contains(g.Body.String(), `"all_tool_dependencies_authorized":false`) {
		t.Fatalf("expected Given 1 independent Tool auth status in unified inspection: %s", g.Body.String())
	}

	// 2. Create explicit pinned link to real Investigate Case with server-verified CAP-SET-004 return_origin!
	rLink := postJSON("/studio/skills/links/create", tokStd, csrfTok, map[string]any{
		"skill_id": "skill-u014", "pinned_version": "1.0.0",
		"consumer_product": "investigate", "consumer_object_ref": "case:" + createdCase.CaseID,
		"explicit_confirmation": true, "return_origin": caseReturnPath, "reason": "Explicit unified case reuse link",
	})
	if rLink.Code != http.StatusCreated || !strings.Contains(rLink.Body.String(), `"return_origin":"`+caseReturnPath+`"`) || !strings.Contains(rLink.Body.String(), `"auto_bound":false`) {
		t.Fatalf("unified /links/create expected 201 with verified return_origin, got %d %s", rLink.Code, rLink.Body.String())
	}

	// Verify Investigate Case store was NEVER mutated by Studio (§19 consumer ownership).
	caseAfter, okAfter := u.Investigate.CaseStore.GetCase("tenant-u014", createdCase.CaseID)
	if !okAfter || caseAfter.Title != caseBefore.Title || caseAfter.UpdatedAt != caseBefore.UpdatedAt {
		t.Fatalf("Studio MUST NOT mutate Investigate Case store; before=%+v after=%+v", caseBefore, caseAfter)
	}

	// 3. Cross-product isolation: Investigate-only principal MUST receive 403 on Studio discovery!
	if r := postJSON("/studio/skills/discovery/search", tokInvOnly, csrfTok, map[string]any{"query": "Unified"}); r.Code != http.StatusForbidden {
		t.Fatalf("investigate-only /discovery/search expected 403, got %d", r.Code)
	}

	// 4. Execution verb guard on unified handler.
	if r := postJSON("/studio/skills/links/invoke", tokStd, csrfTok, map[string]any{}); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "execution-blocked") {
		t.Fatalf("unified /links/invoke expected 400 execution-blocked, got %d %s", r.Code, r.Body.String())
	}

	// 5. Cold reload UnifiedCMDRWorkspace from disk and confirm persisted link survives in studio/skill-links.json & HTML!
	u2, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("reload UnifiedCMDRWorkspace: %v", err)
	}
	h2, err := u2.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("reloaded NewUnifiedCMDRHTTPHandler: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-u014?consumer=investigate", nil)
	req2.Header.Set("Authorization", "Bearer "+tokStd)
	req2.Header.Set("Accept", "text/html")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `data-capability="CAP-STD-014"`) || !strings.Contains(rec2.Body.String(), "case:"+createdCase.CaseID) {
		t.Fatalf("reloaded HTML missing persisted CAP-STD-014 link: %d %s", rec2.Code, rec2.Body.String())
	}

	// 6. P1-2 regression: creating a SECOND distinct link after cold workspace reload succeeds without LinkID collision!
	g2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/skills/skill-u014?consumer=investigate", nil)
	g2.Header.Set("Authorization", "Bearer "+tokStd)
	g2.Header.Set("Accept", "application/json")
	recG2 := httptest.NewRecorder()
	h2.ServeHTTP(recG2, g2)
	var gm2 map[string]any
	_ = json.Unmarshal(recG2.Body.Bytes(), &gm2)
	csrfTok2, _ := gm2["csrf_token"].(string)
	raw2, _ := json.Marshal(map[string]any{
		"skill_id": "skill-u014", "pinned_version": "1.0.0",
		"consumer_product": "investigate", "consumer_object_ref": "case:post-restart-02",
		"explicit_confirmation": true, "reason": "Second link after cold restart",
	})
	reqLink2 := httptest.NewRequest(http.MethodPost, "https://cmdr.local/studio/skills/links/create", strings.NewReader(string(raw2)))
	reqLink2.Header.Set("Authorization", "Bearer "+tokStd)
	reqLink2.Header.Set("Origin", "https://cmdr.local")
	reqLink2.Header.Set("Content-Type", "application/json")
	reqLink2.Header.Set("Accept", "application/json")
	reqLink2.Header.Set("X-CSRF-Token", csrfTok2)
	recLink2 := httptest.NewRecorder()
	h2.ServeHTTP(recLink2, reqLink2)
	if recLink2.Code != http.StatusCreated {
		t.Fatalf("P1-2 expected 201 creating second link after cold restart, got %d %s", recLink2.Code, recLink2.Body.String())
	}
}

// TestCAPSTD020_UnifiedCMDRWorkspaceWorkflowGraphEndToEnd verifies CAP-STD-020 (Workflow Steps,
// Nodes and Dependency Graph) composed end-to-end inside UnifiedCMDRWorkspace (studio/workflow-graphs.json),
// including Given 1 (cycle detection blocks readiness), Given 2 (step nodes remain step definitions &
// OpenNodeReferenceOwner returns verified Tool/Skill owner routes without mutating assets), Given 3 (AI-off),
// cross-product 403 isolation, permanent 5-verb REQ-PROD-006 block, and cold-restart disk durability.
func TestCAPSTD020_UnifiedCMDRWorkspaceWorkflowGraphEndToEnd(t *testing.T) {
	now := time.Date(2026, 12, 31, 12, 30, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	dir := t.TempDir()

	u, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("NewUnifiedCMDRWorkspaceWithClock: %v", err)
	}
	tokStd := "tok-u020-studio"
	tokInvOnly := "tok-u020-inv"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokStd, PrincipalID: "designer-u020", TenantID: "tenant-u020",
		AuthorizedTenants: []string{"tenant-u020"}, EnvironmentID: "env-prod",
		StudioPermissions: []string{
			studiocatalog.PermStudioLibraryRead, studiocatalog.PermStudioWorkflowRead, studiocatalog.PermStudioWorkflowManage,
			studiocatalog.PermStudioSkillRead, studiocatalog.PermStudioSkillManage, studiocatalog.PermStudioArtifactManage,
		},
		ExpiresAt: now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatalf("register studio session: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokInvOnly, PrincipalID: "inv-only-u020", TenantID: "tenant-u020",
		AuthorizedTenants: []string{"tenant-u020"}, EnvironmentID: "env-prod",
		InvestigatePerms: []string{casequeue.PermCaseRead},
		ExpiresAt:        now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatalf("register investigate-only session: %v", err)
	}

	// Seed canonical Studio Tool & Skill to verify step nodes reference them without becoming or mutating them!
	if err := u.StudioStore.ToolStore().Create(context.Background(), &studiocatalog.ToolDefinition{
		ID: "tool-u020", TenantID: "tenant-u020", EnvironmentID: "env-prod",
		Name: "EDR Lookup", DisplayName: "EDR Lookup", Description: "Host telemetry query",
		FunctionalState: studiocatalog.ToolStateAvailableReference, ActionClass: studiocatalog.ActionClass0Observation,
		RiskClassification:  studiocatalog.RiskClassificationLow,
		Owner:               studiocatalog.Owner{OwnerID: "designer-u020", OwnerName: "Designer", OwnerType: "user", DisplayName: "Designer"},
		Version:             studiocatalog.VersionInfo{VersionID: "tool-u020-v1", SemVer: "1.0.0", CreatedAt: now, IsImmutable: true},
		RuntimeAvailability: studiocatalog.RuntimeAvailabilityStatus{IsAvailable: true, HealthStatus: "available", AuthoritativeSource: "settings-health", EvidenceRef: "ev-u020", ToolVersion: "1.0.0", CheckedAt: now, ExpiresAt: now.Add(time.Hour)},
		CreatedAt:           now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed tool-u020: %v", err)
	}

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-u020")
	h, err := u.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("NewUnifiedCMDRHTTPHandler: %v", err)
	}
	getReq := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	g0 := getReq("/studio/workflows", tokStd, "application/json")
	if g0.Code != http.StatusOK {
		t.Fatalf("GET /studio/workflows: %d %s", g0.Code, g0.Body.String())
	}
	var m0 map[string]any
	_ = json.Unmarshal(g0.Body.Bytes(), &m0)
	csrfTok, _ := m0["csrf_token"].(string)

	// 1. Create structurally-valid Workflow graph referencing tool-u020@1.0.0 -> verify Given 2 & Given 3.
	rCr := postJSON("/studio/workflows/graphs/create", tokStd, csrfTok, map[string]any{
		"workflow_id": "wf-u020", "name": "Unified Triage Graph", "base_version": "1.0.0",
		"nodes": []map[string]any{
			{"node_id": "step-1", "kind": "tool", "label": "EDR Lookup Step", "is_start_candidate": true, "order_hint": 1, "reference": map[string]any{"kind": "tool", "ref_id": "tool-u020", "pinned_version": "1.0.0"}},
			{"node_id": "step-2", "kind": "condition", "label": "Triage Branch", "is_terminal_candidate": true, "order_hint": 2},
		},
		"edges":  []map[string]any{{"edge_id": "edge-12", "from_node_id": "step-1", "to_node_id": "step-2", "kind": "required"}},
		"reason": "Seed unified CAP-STD-020 graph",
	})
	if rCr.Code != http.StatusCreated || !strings.Contains(rCr.Body.String(), `"graph_state":"structurally-valid"`) || !strings.Contains(rCr.Body.String(), `"node_is_step_definition":true`) {
		t.Fatalf("create unified workflow graph failed: %d %s", rCr.Code, rCr.Body.String())
	}
	// Verify OpenNodeReferenceOwner returns verified Tool owner surface & CAP-SET-004 return envelope!
	rOpen := postJSON("/studio/workflows/graphs/open-ref", tokStd, csrfTok, map[string]any{
		"workflow_id": "wf-u020", "node_id": "step-1",
	})
	if rOpen.Code != http.StatusOK || !strings.Contains(rOpen.Body.String(), `/studio/tools/tool-u020?version=1.0.0`) || !strings.Contains(rOpen.Body.String(), `"return_origin":"/studio/workflows/wf-u020"`) {
		t.Fatalf("open-ref failed: %d %s", rOpen.Code, rOpen.Body.String())
	}

	// 2. Given 1: Add back-edge creating cycle -> static validation blocks readiness with exact nodes/edges!
	rBack := postJSON("/studio/workflows/graphs/edges/add", tokStd, csrfTok, map[string]any{
		"workflow_id": "wf-u020", "expected_revision": 1,
		"edge":   map[string]any{"edge_id": "edge-21", "from_node_id": "step-2", "to_node_id": "step-1", "kind": "required"},
		"reason": "Introduce cycle",
	})
	if rBack.Code != http.StatusCreated {
		t.Fatalf("add back-edge failed: %d %s", rBack.Code, rBack.Body.String())
	}
	rVal := postJSON("/studio/workflows/graphs/validate", tokStd, csrfTok, map[string]any{
		"workflow_id": "wf-u020", "ai_enabled": false,
	})
	if rVal.Code != http.StatusOK || !strings.Contains(rVal.Body.String(), `"graph_state":"cycle-invalid"`) || !strings.Contains(rVal.Body.String(), `"readiness_blocked":true`) || !strings.Contains(rVal.Body.String(), `"edge-21"`) {
		t.Fatalf("Given 1 cycle validation mismatch: %d %s", rVal.Code, rVal.Body.String())
	}

	// 3. Cross-product isolation & permanent REQ-PROD-006 execution block!
	if r := getReq("/studio/workflows", tokInvOnly, "application/json"); r.Code != http.StatusForbidden {
		t.Fatalf("investigate-only GET /studio/workflows expected 403, got %d", r.Code)
	}
	if r := postJSON("/studio/workflows/graphs/execute", tokStd, csrfTok, map[string]any{}); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "execution-blocked") {
		t.Fatalf("expected 400 execution-blocked, got %d %s", r.Code, r.Body.String())
	}

	// 4. Cold reload UnifiedCMDRWorkspace from disk and confirm studio/workflow-graphs.json persisted cleanly!
	u2, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("cold reload UnifiedCMDRWorkspace: %v", err)
	}
	h2, err := u2.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("reloaded NewUnifiedCMDRHTTPHandler: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-u020", nil)
	req2.Header.Set("Authorization", "Bearer "+tokStd)
	req2.Header.Set("Accept", "text/html")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `data-capability="CAP-STD-020"`) || !strings.Contains(rec2.Body.String(), `data-cycle-findings="true"`) {
		t.Fatalf("cold-reloaded HTML missing persisted CAP-STD-020 cycle findings: %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestCAPSTD024_UnifiedCMDRWorkspaceSubworkflowEndToEnd(t *testing.T) {
	now := time.Date(2026, 12, 31, 18, 30, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	dir := t.TempDir()

	u, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("NewUnifiedCMDRWorkspaceWithClock: %v", err)
	}

	tokStd := "unified-tok-std024-designer"
	tokInvOnly := "unified-tok-std024-invonly"
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokStd, PrincipalID: "designer-u024", TenantID: "tenant-u024",
		AuthorizedTenants: []string{"tenant-u024"}, EnvironmentID: "env-prod",
		StudioPermissions: []string{
			studiocatalog.PermStudioLibraryRead,
			studiocatalog.PermStudioWorkflowRead,
			studiocatalog.PermStudioWorkflowManage,
			studiocatalog.PermCmdrStudioVersionRead,
			studiocatalog.PermCmdrStudioVersionManage,
		},
		ExpiresAt: now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatalf("register studio session: %v", err)
	}
	if err := u.RegisterUnifiedSession(UnifiedSessionRegistration{
		Token: tokInvOnly, PrincipalID: "inv-only-u024", TenantID: "tenant-u024",
		AuthorizedTenants: []string{"tenant-u024"}, EnvironmentID: "env-prod",
		InvestigatePerms: []string{casequeue.PermCaseRead},
		ExpiresAt:        now.Add(2 * time.Hour),
	}); err != nil {
		t.Fatalf("register investigate-only session: %v", err)
	}

	csrfSecret := []byte("0123456789abcdef0123456789abcdef-u024")
	h, err := u.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("NewUnifiedCMDRHTTPHandler: %v", err)
	}
	getReq := func(path, tok, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://cmdr.local"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", accept)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	postJSON := func(path, tok, csrf string, payload any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "https://cmdr.local"+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://cmdr.local")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	g0 := getReq("/studio/workflows", tokStd, "application/json")
	if g0.Code != http.StatusOK {
		t.Fatalf("GET /studio/workflows: %d %s", g0.Code, g0.Body.String())
	}
	var m0 map[string]any
	_ = json.Unmarshal(g0.Body.Bytes(), &m0)
	csrfTok, _ := m0["csrf_token"].(string)

	// 1. Seed parent & child workflows + child I/O contract
	for _, wf := range []string{"wf-u024-parent", "wf-u024-child"} {
		r := postJSON("/studio/workflows/graphs/create", tokStd, csrfTok, map[string]any{
			"workflow_id": wf, "name": wf, "base_version": "1.0.0",
			"nodes":  []map[string]any{{"node_id": "start", "kind": "condition", "label": "Start", "is_start_candidate": true, "is_terminal_candidate": true, "order_hint": 1}},
			"reason": "Seed unified CAP-STD-024 workflow",
		})
		if r.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", wf, r.Code, r.Body.String())
		}
	}
	rRegParent := postJSON("/studio/workflows/subworkflows/contracts/register", tokStd, csrfTok, map[string]any{
		"workflow_id": "wf-u024-parent", "base_version": "1.0.0",
		"inputs":  []map[string]any{{"name": "target_host", "functional_type": "string", "required": true}},
		"outputs": []map[string]any{{"name": "res_verdict", "functional_type": "string", "required": true}},
		"reason":  "Declare parent contract",
	})
	if rRegParent.Code != http.StatusOK {
		t.Fatalf("register parent contract: %d %s", rRegParent.Code, rRegParent.Body.String())
	}
	rReg := postJSON("/studio/workflows/subworkflows/contracts/register", tokStd, csrfTok, map[string]any{
		"workflow_id": "wf-u024-child", "base_version": "1.0.0",
		"inputs":  []map[string]any{{"name": "host_id", "functional_type": "string", "required": true}},
		"outputs": []map[string]any{{"name": "verdict", "functional_type": "string", "required": true}},
		"reason":  "Declare child contract",
	})
	if rReg.Code != http.StatusOK {
		t.Fatalf("register child contract: %d %s", rReg.Code, rReg.Body.String())
	}

	// 2. Add exact pinned subworkflow reference (valid-for-review), then deprecate child -> Given 2 drift visibility!
	rAdd := postJSON("/studio/workflows/subworkflows/add", tokStd, csrfTok, map[string]any{
		"parent_workflow_id": "wf-u024-parent", "parent_base_version": "1.0.0",
		"referenced_workflow_id": "wf-u024-child", "constraint_mode": "exact", "pinned_version": "1.0.0",
		"input_mappings":    []map[string]any{{"parent_source_kind": "workflow-input", "parent_source_ref": "target_host", "parent_functional_type": "string", "target_subworkflow_input": "host_id", "required": true}},
		"return_mappings":   []map[string]any{{"subworkflow_output_name": "verdict", "subworkflow_functional_type": "string", "parent_target_ref": "res_verdict", "parent_target_functional_type": "string"}},
		"marked_for_review": true,
		"reason":            "Bind child subworkflow v1.0.0",
	})
	if rAdd.Code != http.StatusCreated || !strings.Contains(rAdd.Body.String(), `"state":"valid-for-review"`) || !strings.Contains(rAdd.Body.String(), `"copy_performed":false`) {
		t.Fatalf("unified subworkflow add failed: %d %s", rAdd.Code, rAdd.Body.String())
	}
	rDep := postJSON("/studio/workflows/subworkflows/contracts/deprecate", tokStd, csrfTok, map[string]any{
		"workflow_id": "wf-u024-child", "base_version": "1.0.0", "expected_revision": 1,
		"superseded_by_version": "2.0.0", "deprecation_reason": "Superseded by v2.0.0",
	})
	if rDep.Code != http.StatusOK || !strings.Contains(rDep.Body.String(), `"silent_upgrades_performed":0`) {
		t.Fatalf("unified contract deprecate failed: %d %s", rDep.Code, rDep.Body.String())
	}

	// 3. Cross-product isolation & permanent REQ-PROD-006 execution block!
	if r := postJSON("/studio/workflows/subworkflows/candidates", tokInvOnly, csrfTok, map[string]any{"parent_workflow_id": "wf-u024-parent"}); r.Code != http.StatusForbidden {
		t.Fatalf("investigate-only /subworkflows/candidates expected 403, got %d", r.Code)
	}
	if r := postJSON("/studio/workflows/subworkflows/execute", tokStd, csrfTok, map[string]any{}); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "execution-blocked") {
		t.Fatalf("expected 400 execution-blocked, got %d %s", r.Code, r.Body.String())
	}

	// 4. Cold reload UnifiedCMDRWorkspace from disk and confirm studio/subworkflow-refs.json persisted cleanly!
	u2, err := NewUnifiedCMDRWorkspaceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("cold reload UnifiedCMDRWorkspace: %v", err)
	}
	h2, err := u2.NewUnifiedCMDRHTTPHandler(UnifiedCMDRHTTPConfig{CSRFSecret: csrfSecret, Now: clock})
	if err != nil {
		t.Fatalf("reloaded NewUnifiedCMDRHTTPHandler: %v", err)
	}
	req2 := httptest.NewRequest(http.MethodGet, "https://cmdr.local/studio/workflows/wf-u024-parent", nil)
	req2.Header.Set("Authorization", "Bearer "+tokStd)
	req2.Header.Set("Accept", "text/html")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `data-capability="CAP-STD-024"`) || !strings.Contains(rec2.Body.String(), `data-subworkflow-state="deprecated-reference"`) {
		t.Fatalf("cold-reloaded HTML missing persisted CAP-STD-024 deprecated-reference state: %d %s", rec2.Code, rec2.Body.String())
	}
}
