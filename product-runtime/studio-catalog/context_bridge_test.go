package studiocatalog

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	contextenvelope "github.com/tobianahillel-afk/cmdr/product-runtime/context-envelope"
)

func TestDefaultOpen013PolicyPortFailClosedAndRevocation(t *testing.T) {
	ctx := context.Background()
	port := NewDefaultOpen013PolicyPort()
	req := Open013PolicyRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", ActorPrincipalID: "studio-op",
		ToolID: "tool-1", ToolVersion: "1.0.0", ActionClass: ActionClass2Preparation,
	}
	if ok, _, err := port.CheckClass2Authority(ctx, req); ok || err != nil {
		t.Fatalf("expected fail-closed deny by default, got ok=%v err=%v", ok, err)
	}

	// L2 #11 Regression: wildcard "all"/"%" and non-Class-2 ActionClass (Class 3/4) MUST fail closed!
	port.AllowToolScope("all", "prod", "tool-1", ActionClass2Preparation)
	port.AllowToolScope("tenant-a", "all", "tool-1", ActionClass2Preparation)
	port.AllowToolScope("tenant-a", "prod", "tool-1", ActionClass3Effect)
	if ok, _, _ := port.CheckClass2Authority(ctx, Open013PolicyRequest{
		TenantID: "all", EnvironmentID: "prod", ActorPrincipalID: "studio-op",
		ToolID: "tool-1", ToolVersion: "1.0.0", ActionClass: ActionClass2Preparation,
	}); ok {
		t.Fatal("L2 #11: wildcard tenant 'all' must fail closed")
	}
	if ok, _, _ := port.CheckClass2Authority(ctx, Open013PolicyRequest{
		TenantID: "tenant-a", EnvironmentID: "prod", ActorPrincipalID: "studio-op",
		ToolID: "tool-1", ToolVersion: "1.0.0", ActionClass: ActionClass3Effect,
	}); ok {
		t.Fatal("L2 #11: Class 3 action must fail closed under OPEN-013")
	}

	port.AllowToolScope("tenant-a", "prod", "tool-1", ActionClass2Preparation)
	if ok, _, err := port.CheckClass2Authority(ctx, req); !ok || err != nil {
		t.Fatalf("expected allow after explicit grant, got ok=%v err=%v", ok, err)
	}
	if ok, _, _ := port.CheckClass2Authority(ctx, Open013PolicyRequest{
		TenantID: "tenant-a", EnvironmentID: "staging", ActorPrincipalID: "studio-op",
		ToolID: "tool-1", ToolVersion: "1.0.0", ActionClass: ActionClass2Preparation,
	}); ok {
		t.Fatal("wrong env must remain denied")
	}
	port.RevokeToolScope("tenant-a", "prod", "tool-1", ActionClass2Preparation)
	if ok, _, _ := port.CheckClass2Authority(ctx, req); ok {
		t.Fatal("revoked scope must deny")
	}
	port.AllowToolScope("bad/tenant", "prod", "tool-1", ActionClass2Preparation)
	port.AllowToolScope("tenant-a", "bad/env", "tool-1", ActionClass2Preparation)
	if ok, _, _ := port.CheckClass2Authority(ctx, Open013PolicyRequest{TenantID: "tenant-a", ActorPrincipalID: "op", ToolID: "t", ToolVersion: "latest", ActionClass: ActionClass2Preparation}); ok {
		t.Fatal("unpinned version must deny")
	}
	if ok, _, _ := port.CheckClass2Authority(ctx, Open013PolicyRequest{TenantID: "tenant-a", EnvironmentID: "bad/env", ActorPrincipalID: "op", ToolID: "t", ToolVersion: "1.0.0", ActionClass: ActionClass2Preparation}); ok {
		t.Fatal("invalid env must deny")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if ok, _, err := port.CheckClass2Authority(cctx, req); ok || err == nil {
		t.Fatal("cancelled context must fail closed with error")
	}
	var nilPort *DefaultOpen013PolicyPort
	nilPort.AllowToolScope("t", "e", "x", ActionClass2Preparation)
	nilPort.RevokeToolScope("t", "e", "x", ActionClass2Preparation)
	if ok, _, err := nilPort.CheckClass2Authority(ctx, req); ok || err == nil {
		t.Fatal("nil port must fail closed")
	}
}

func TestFileToolOutputContractStoreDurabilityAndImmutability(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "output-contracts.json")

	if _, err := NewFileToolOutputContractStore("   "); err == nil {
		t.Fatal("blank path must fail")
	}
	store, err := NewFileToolOutputContractStore(path)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	c1 := ToolOutputContract{
		TenantID: "tenant-a", ToolID: "tool-net", ToolVersion: "1.0.0", EnvironmentID: "prod",
		Fields: []OutputFieldDefinition{{Name: "host", FunctionalType: "string", Required: true}},
	}
	c2 := ToolOutputContract{
		TenantID: "tenant-a", ToolID: "tool-net", ToolVersion: "1.1.0", EnvironmentID: "prod",
		Fields: []OutputFieldDefinition{{Name: "host", FunctionalType: "string", Required: true}},
	}
	if err := store.Put(ctx, c1); err != nil {
		t.Fatalf("put v1: %v", err)
	}
	if err := store.Put(ctx, c2); err != nil {
		t.Fatalf("put v1.1: %v", err)
	}
	if err := store.Put(ctx, c1); err == nil {
		t.Fatal("duplicate version put must fail")
	}
	// L2 #12 Regression: traversal, wildcard env, unpinned version rejected at Put!
	for _, bad := range []ToolOutputContract{
		{TenantID: "../escape", ToolID: "t", ToolVersion: "1.0.0"},
		{TenantID: "tenant-a", ToolID: "bad/tool", ToolVersion: "1.0.0"},
		{TenantID: "tenant-a", ToolID: "t", ToolVersion: "latest"},
		{TenantID: "tenant-a", ToolID: "t", ToolVersion: "1.0.0", EnvironmentID: "all"},
	} {
		if err := store.Put(ctx, bad); err == nil {
			t.Fatalf("L2 #12: invalid contract %+v must be rejected", bad)
		}
	}
	if err := store.Put(ctx, ToolOutputContract{
		TenantID: "tenant-a", ToolID: "tool-net", ToolVersion: "2.0.0", EnvironmentID: "staging",
		Fields: []OutputFieldDefinition{{Name: "host", FunctionalType: "string", Required: true}},
	}); err == nil {
		t.Fatal("env rebinding must fail")
	}

	// Codex P2 Regression (PRRT_kwDOR7G4ec7GjD4t): opaque non-SemVer pinned versions registered in reverse
	// lexical order (opaque-z then opaque-a) MUST preserve opaque-a as latest across reopen!
	if err := store.Put(ctx, ToolOutputContract{
		TenantID: "tenant-a", ToolID: "tool-opaque", ToolVersion: "opaque-z", EnvironmentID: "prod",
		Fields: []OutputFieldDefinition{{Name: "k", FunctionalType: "string", Required: true}},
	}); err != nil {
		t.Fatalf("put opaque-z: %v", err)
	}
	if err := store.Put(ctx, ToolOutputContract{
		TenantID: "tenant-a", ToolID: "tool-opaque", ToolVersion: "opaque-a", EnvironmentID: "prod",
		Fields: []OutputFieldDefinition{{Name: "k", FunctionalType: "string", Required: true}},
	}); err != nil {
		t.Fatalf("put opaque-a: %v", err)
	}
	if err := store.Put(ctx, ToolOutputContract{
		TenantID: "tenant-b", ToolID: "tool-b", ToolVersion: "1.0.0", EnvironmentID: "prod",
		Fields: []OutputFieldDefinition{{Name: "k", FunctionalType: "string", Required: true}},
	}); err != nil {
		t.Fatalf("put tenant-b tool-b: %v", err)
	}

	reopened, err := NewFileToolOutputContractStore(path)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	latest, err := reopened.Get(ctx, "tenant-a", "tool-net")
	if err != nil || latest.ToolVersion != "1.1.0" {
		t.Fatalf("expected latest 1.1.0 after reopen, got %+v err=%v", latest, err)
	}
	opaqueLatest, err := reopened.Get(ctx, "tenant-a", "tool-opaque")
	if err != nil || opaqueLatest.ToolVersion != "opaque-a" {
		t.Fatalf("Codex P2: expected opaque-a as latest after reopen (not sorted opaque-z), got %+v err=%v", opaqueLatest, err)
	}
	v1, err := reopened.GetByVersion(ctx, "tenant-a", "tool-net", "1.0.0")
	if err != nil || v1.ToolVersion != "1.0.0" {
		t.Fatalf("expected historical 1.0.0 after reopen, got %+v err=%v", v1, err)
	}
	versions, err := reopened.ListVersions(ctx, "tenant-a", "tool-net")
	if err != nil || len(versions) != 2 {
		t.Fatalf("expected 2 versions after reopen, got %d err=%v", len(versions), err)
	}

	// Corrupt, empty, unknown fields, trailing JSON, bad schema, bad identifiers, duplicates, and corrupt latest pointers!
	for name, content := range map[string]string{
		"empty.json":        "",
		"bad.json":          "{bad",
		"unknown.json":      `{"schema_version":1,"unknown_field":true,"contracts":[]}`,
		"trailing.json":     `{"schema_version":1,"contracts":[]} {"extra":1}`,
		"schema.json":       `{"schema_version":99}`,
		"badid.json":        `{"schema_version":1,"contracts":[{"tenant_id":"../bad","tool_id":"x","tool_version":"1.0.0"}]}`,
		"dup.json":          `{"schema_version":1,"contracts":[{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"},{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"}]}`,
		"badlatest-t.json":  `{"schema_version":1,"contracts":[{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"}],"latest":[{"tenant_id":"all","tool_id":"x","tool_version":"1.0.0"}]}`,
		"badlatest-id.json": `{"schema_version":1,"contracts":[{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"}],"latest":[{"tenant_id":"t","tool_id":"*","tool_version":"1.0.0"}]}`,
		"badlatest-v.json":  `{"schema_version":1,"contracts":[{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"}],"latest":[{"tenant_id":"t","tool_id":"x","tool_version":"latest"}]}`,
		"duplatest.json":    `{"schema_version":1,"contracts":[{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"}],"latest":[{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"},{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"}]}`,
		"misslatest.json":   `{"schema_version":1,"contracts":[{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"}],"latest":[{"tenant_id":"t","tool_id":"x","tool_version":"2.0.0"}]}`,
		"partlatest.json":   `{"schema_version":1,"contracts":[{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"},{"tenant_id":"t","tool_id":"y","tool_version":"1.0.0"}],"latest":[{"tenant_id":"t","tool_id":"x","tool_version":"1.0.0"}]}`,
	} {
		p := filepath.Join(dir, name)
		_ = os.WriteFile(p, []byte(content), 0o600)
		if _, err := NewFileToolOutputContractStore(p); err == nil {
			t.Fatalf("snapshot %s must fail closed", name)
		}
	}
	reopened.maxSnapshotBytes = 32
	if err := reopened.Put(ctx, ToolOutputContract{TenantID: "tenant-b", ToolID: "tool-b", ToolVersion: "1.0.0"}); err == nil {
		t.Fatal("oversized snapshot must fail")
	}
	reopened.maxSnapshotBytes = 0
	if reopened.snapshotLimit() != maxStudioSnapshotBytes {
		t.Fatal("default snapshot limit mismatch")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := reopened.Put(cctx, c1); err == nil {
		t.Fatal("cancelled Put must fail")
	}
	if _, err := reopened.Get(cctx, "tenant-a", "tool-net"); err == nil {
		t.Fatal("cancelled Get must fail")
	}
	if _, err := reopened.GetByVersion(cctx, "tenant-a", "tool-net", "1.0.0"); err == nil {
		t.Fatal("cancelled GetByVersion must fail")
	}
	if _, err := reopened.ListVersions(cctx, "tenant-a", "tool-net"); err == nil {
		t.Fatal("cancelled ListVersions must fail")
	}
	var nilStore *FileToolOutputContractStore
	if err := nilStore.Put(ctx, c1); err == nil {
		t.Fatal("nil Put must fail")
	}
	if _, err := nilStore.Get(ctx, "t", "x"); err == nil {
		t.Fatal("nil Get must fail")
	}
	if _, err := nilStore.GetByVersion(ctx, "t", "x", "1.0.0"); err == nil {
		t.Fatal("nil GetByVersion must fail")
	}
	if _, err := nilStore.ListVersions(ctx, "t", "x"); err == nil {
		t.Fatal("nil ListVersions must fail")
	}
}

func TestStudioReturnRouteAuthorizerAndContextEnvelopeBridge(t *testing.T) {
	ctx := context.Background()
	catStore := NewInMemoryStore()
	toolStore := NewInMemoryToolStore()
	callStore := NewInMemoryToolCallStore()

	_ = catStore.Put(ctx, &Asset{
		ID: "sk-1", TenantID: "tenant-a", EnvironmentID: "prod", Type: AssetKindSkill,
		Name: "skill-one", DisplayName: "Skill One", LifecycleState: LifecycleStatePublished,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0"},
	})
	_ = catStore.Put(ctx, &Asset{
		ID: "sk-1", TenantID: "tenant-b", EnvironmentID: "prod", Type: AssetKindSkill,
		Name: "skill-b", DisplayName: "Skill B", LifecycleState: LifecycleStatePublished,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0"},
	})
	_ = catStore.Put(ctx, &Asset{
		ID: "sk-arch", TenantID: "tenant-a", EnvironmentID: "prod", Type: AssetKindSkill,
		Name: "skill-arch", LifecycleState: LifecycleStateArchived,
		Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0"},
	})
	_ = toolStore.Put(ctx, &ToolDefinition{
		ID: "tool-1", TenantID: "tenant-a", EnvironmentID: "prod", Name: "Tool One",
		FunctionalState: ToolStateAvailableReference, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0"},
	})
	_ = toolStore.Put(ctx, &ToolDefinition{
		ID: "tool-dis", TenantID: "tenant-a", EnvironmentID: "prod", Name: "Tool Disabled",
		FunctionalState: ToolStateDisabled, Version: VersionInfo{VersionID: "v1", SemVer: "1.0.0"},
	})
	_ = callStore.Create(ctx, &ToolCallRecord{
		CallID: "call-1", TenantID: "tenant-a", EnvironmentID: "prod", ToolID: "tool-1", ToolVersion: "1.0.0",
		State: CallStateCompleted, Version: 1,
	})

	auth := NewAuthContext("studio-user", "tenant-a", []string{"tenant-a"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioToolCallRead, PermStudioBuilderRead, PermStudioControlRoomRead,
	).WithEnvironment("prod", "prod", "staging")

	// L2 #1 Regression: cross-tenant projection with empty ReturnOrigin MUST fail closed!
	crossProj := ProjectStudioContext(ctx, auth, catStore, toolStore, callStore, contextenvelope.Input{
		SourceProduct: "Studio", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-b", DestinationTenantRef: "tenant-b",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-b",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
	})
	if crossProj.State != contextenvelope.StatePermissionDenied || crossProj.ProtectedRefsVisible {
		t.Fatalf("L2 #1: cross-tenant studio projection must fail closed, got %+v", crossProj)
	}

	// 1. Authorized Studio -> Investigate projection preserves /studio/library/skill/sk-1!
	proj := ProjectStudioContext(ctx, auth, catStore, toolStore, callStore, contextenvelope.Input{
		SourceProduct: "Studio", DestinationProduct: "Investigate",
		SourceTenantRef: "tenant-a", DestinationTenantRef: "tenant-a",
		EnvironmentRef: "prod", EnvironmentTenantRef: "tenant-a",
		DestinationRequiresEnvironment: true, EnvironmentCompatible: true,
		DestinationAuthorization: contextenvelope.AuthorizationAllow, ContextFresh: true,
		ReturnOrigin: "/studio/library/skill/sk-1",
	})
	if proj.State != contextenvelope.StateContextValid || proj.ReturnOrigin != "/studio/library/skill/sk-1" {
		t.Fatalf("expected valid studio projection, got %+v", proj)
	}
	evalOK := EvaluateStudioReturn(ctx, auth, catStore, toolStore, callStore, proj)
	if !evalOK.Allowed || evalOK.Scrubbed || evalOK.ReturnOrigin != "/studio/library/skill/sk-1" {
		t.Fatalf("expected allowed studio return, got %+v", evalOK)
	}

	// L2 #2 Regression 1: Revoking tenant-a from non-empty AuthorizedTenantSet MUST fail closed (never resurrect)!
	revokedATSAuth := NewAuthContext("studio-user", "tenant-a", []string{"tenant-b"},
		PermStudioLibraryRead, PermStudioSkillRead,
	).WithEnvironment("prod", "prod")
	evalRevokedATS := EvaluateStudioReturn(ctx, revokedATSAuth, catStore, toolStore, callStore, proj)
	if evalRevokedATS.Allowed || !evalRevokedATS.Scrubbed || evalRevokedATS.Reason != "tenant-changed" {
		t.Fatalf("L2 #2: revoked ATS tenant must fail closed, got %+v", evalRevokedATS)
	}

	// L2 #2 Regression 2: Empty AuthorizedEnvironments on env-scoped envelope MUST fail closed!
	noEnvAuth := NewAuthContext("studio-user", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead)
	noEnvAuth.EnvironmentID = "prod"
	evalNoEnv := EvaluateStudioReturn(ctx, noEnvAuth, catStore, toolStore, callStore, proj)
	if evalNoEnv.Allowed || !evalNoEnv.Scrubbed || evalNoEnv.Reason != "environment-changed" {
		t.Fatalf("L2 #2: empty AuthorizedEnvironments must fail closed, got %+v", evalNoEnv)
	}

	// L2 #2 Regression 3: Active EnvironmentID ("staging") cannot authorize "prod" routes!
	stagingActive := NewAuthContext("studio-user", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead).
		WithEnvironment("staging", "prod", "staging")
	if d, _ := NewStudioReturnRouteAuthorizer(stagingActive, catStore, toolStore, callStore).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{
		TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "library", EmbeddedObjectRefs: []string{"sk-1"},
	}); d.Allowed {
		t.Fatalf("L2 #2: active env 'staging' must not authorize 'prod' route, got %+v", d)
	}

	// Revoking skill read scrubs return origin to /studio/library!
	noSkillAuth := NewAuthContext("studio-user", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead).WithEnvironment("prod", "prod")
	evalRevoked := EvaluateStudioReturn(ctx, noSkillAuth, catStore, toolStore, callStore, proj)
	if evalRevoked.Allowed || !evalRevoked.Scrubbed || evalRevoked.ReturnOrigin != "/studio/library" {
		t.Fatalf("revoked skill read must scrub to /studio/library, got %+v", evalRevoked)
	}

	// Switching tenant scrubs completely!
	tenantBAuth := NewAuthContext("studio-user", "tenant-b", nil, PermStudioLibraryRead).WithEnvironment("prod", "prod")
	evalTenant := EvaluateStudioReturn(ctx, tenantBAuth, catStore, toolStore, callStore, proj)
	if evalTenant.Allowed || !evalTenant.Scrubbed || evalTenant.ReturnOrigin != "" || evalTenant.Reason != "tenant-changed" {
		t.Fatalf("tenant change must scrub completely, got %+v", evalTenant)
	}

	// 2. OpenOwningSurfaceWithContext: authorized, MSSP cross-tenant scrub, missing builder perm, and rejected ~ route!
	svc := NewCatalogService(catStore)
	facade := NewLibraryCatalogFacade(svc, nil)
	link, errEnv := facade.OpenOwningSurfaceWithContext(ctx, auth, catStore, toolStore, callStore, "tenant-a", "sk-1", "/studio/library/skill/sk-1", map[string]string{"kind": "skill"}, "corr-1")
	if errEnv != nil || link == nil || link.ContextEnvelope == nil || link.ContextEnvelope.State != contextenvelope.StateContextValid || link.ReturnOrigin != "/studio/library/skill/sk-1" {
		t.Fatalf("OpenOwningSurfaceWithContext failed: link=%+v err=%+v", link, errEnv)
	}
	// L2 #2 Regression 4: MSSP cross-tenant open triggers tenant-changed and scrubs returnOrigin!
	msspAuth := NewAuthContext("studio-user", "tenant-a", []string{"tenant-a", "tenant-b"},
		PermStudioLibraryRead, PermStudioSkillRead, PermStudioBuilderRead,
	).WithEnvironment("prod", "prod")
	msspLink, errEnv := facade.OpenOwningSurfaceWithContext(ctx, msspAuth, catStore, toolStore, callStore, "tenant-b", "sk-1", "/studio/library/skill/sk-1", nil, "corr-mssp")
	if errEnv != nil || msspLink == nil || msspLink.ContextEnvelope.State != contextenvelope.StateContextIncompatible || msspLink.ReturnOrigin != "" {
		t.Fatalf("L2 #2: MSSP cross-tenant open must scrub ReturnOrigin with tenant-changed, got link=%+v err=%+v", msspLink, errEnv)
	}
	// L2 #2 Regression 5: Missing PermStudioBuilderRead fails closed when OwningSurface is /studio/builder/...!
	noBuilderAuth := NewAuthContext("studio-user", "tenant-a", []string{"tenant-a"}, PermStudioLibraryRead, PermStudioSkillRead).WithEnvironment("prod", "prod")
	if _, errEnv := facade.OpenOwningSurfaceWithContext(ctx, noBuilderAuth, catStore, toolStore, callStore, "tenant-a", "sk-1", "/studio/library/skill/sk-1", nil, "corr-nb"); errEnv == nil {
		t.Fatal("L2 #2: missing PermStudioBuilderRead for builder surface must fail closed")
	}
	// L2 #2 Regression 6: '~' route accepted by unified_store but rejected by context-envelope fails closed!
	if _, errEnv := facade.OpenOwningSurfaceWithContext(ctx, auth, catStore, toolStore, callStore, "tenant-a", "sk-1", "/studio/library/skill~1", nil, "corr-tilde"); errEnv == nil {
		t.Fatal("L2 #2: tilde route rejected by context-envelope must return error")
	}
	if _, errEnv := facade.OpenOwningSurfaceWithContext(ctx, auth, catStore, toolStore, callStore, "tenant-a", "sk-1", "http://evil", nil, "corr-2"); errEnv == nil {
		t.Fatal("unsafe return origin must fail")
	}

	// 3. Exhaustive authorizer branch coverage!
	authz := NewStudioReturnRouteAuthorizer(auth, catStore, toolStore, callStore)
	cases := []struct {
		name     string
		req      contextenvelope.ReturnRouteAuthRequest
		wantOK   bool
		wantFall string
	}{
		{"library root", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "library"}, true, ""},
		{"library 1-seg asset", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "library", EmbeddedObjectRefs: []string{"sk-1"}}, true, ""},
		{"library invalid kind", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "library", EmbeddedObjectRefs: []string{"bogus", "sk-1"}}, false, "/studio/library"},
		{"library kind mismatch", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "library", EmbeddedObjectRefs: []string{"workflow", "sk-1"}}, false, "/studio/library"},
		{"library 3-seg deep", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "library", EmbeddedObjectRefs: []string{"skill", "sk-1", "extra"}}, false, "/studio/library"},
		{"library archived", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "library", EmbeddedObjectRefs: []string{"sk-arch"}}, false, "/studio/library"},
		{"library env mismatch", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "", ProductRoot: "studio", Collection: "library", EmbeddedObjectRefs: []string{"sk-1"}}, false, "/studio/library"},
		{"tools root", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tools"}, true, ""},
		{"tools active", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tools", EmbeddedObjectRefs: []string{"tool-1"}}, true, ""},
		{"tools disabled", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tools", EmbeddedObjectRefs: []string{"tool-dis"}}, false, "/studio/tools"},
		{"tools env mismatch", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "", ProductRoot: "studio", Collection: "tools", EmbeddedObjectRefs: []string{"tool-1"}}, false, "/studio/tools"},
		{"tools extra seg", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tools", EmbeddedObjectRefs: []string{"tool-1", "x"}}, false, "/studio/tools"},
		{"tool-calls root", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tool-calls"}, true, ""},
		{"tool-calls active", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tool-calls", EmbeddedObjectRefs: []string{"call-1"}}, true, ""},
		{"tool-calls missing", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tool-calls", EmbeddedObjectRefs: []string{"missing"}}, false, "/studio/tool-calls"},
		{"tool-calls env mismatch", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "", ProductRoot: "studio", Collection: "tool-calls", EmbeddedObjectRefs: []string{"call-1"}}, false, "/studio/tool-calls"},
		{"builder ok", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "builder"}, true, ""},
		{"builder with ref denied", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "builder", EmbeddedObjectRefs: []string{"x"}}, false, "/studio/library"},
		{"control-room ok", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "control-room"}, true, ""},
		{"control-room with ref denied", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "control-room", EmbeddedObjectRefs: []string{"x"}}, false, "/studio/library"},
		{"unknown collection", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "unknown"}, false, "/studio/library"},
		{"foreign product root", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "command"}, false, ""},
		{"wildcard tenant", contextenvelope.ReturnRouteAuthRequest{TenantRef: "all", EnvironmentRef: "prod", ProductRoot: "studio"}, false, ""},
		{"bad env", contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "bad-env", ProductRoot: "studio"}, false, ""},
	}
	for _, tc := range cases {
		d, err := authz.AuthorizeReturnRoute(ctx, tc.req)
		if err != nil || d.Allowed != tc.wantOK || d.SafeFallbackRoute != tc.wantFall {
			t.Fatalf("%s: got %+v err=%v, want allowed=%v fallback=%q", tc.name, d, err, tc.wantOK, tc.wantFall)
		}
	}

	nilStoreAuthz := NewStudioReturnRouteAuthorizer(auth, nil, nil, nil)
	if d, _ := nilStoreAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "library", EmbeddedObjectRefs: []string{"sk-1"}}); d.Allowed {
		t.Fatal("nil catalog store must deny")
	}
	if d, _ := nilStoreAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tools", EmbeddedObjectRefs: []string{"tool-1"}}); d.Allowed {
		t.Fatal("nil tool store must deny")
	}
	if d, _ := nilStoreAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tool-calls", EmbeddedObjectRefs: []string{"call-1"}}); d.Allowed {
		t.Fatal("nil call store must deny")
	}
	bareAuth := NewAuthContext("u", "tenant-a", []string{"tenant-a", "tenant-ats"}).WithEnvironment("prod", "prod")
	bareAuthz := NewStudioReturnRouteAuthorizer(bareAuth, catStore, toolStore, callStore)
	if d, _ := bareAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-ats", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "library"}); d.Allowed {
		t.Fatal("missing library perm must deny")
	}
	if d, _ := bareAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tools"}); d.Allowed {
		t.Fatal("missing library perm on tools must deny")
	}
	if d, _ := bareAuthz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "prod", ProductRoot: "studio", Collection: "tool-calls"}); d.Allowed {
		t.Fatal("missing tool-call perm must deny")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if d, _ := authz.AuthorizeReturnRoute(cctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", ProductRoot: "studio"}); d.Allowed {
		t.Fatal("cancelled ctx must deny")
	}
	if d, _ := NewStudioReturnRouteAuthorizer(AuthContext{}, nil, nil, nil).AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a"}); d.Allowed {
		t.Fatal("empty principal must deny")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-z", ProductRoot: "studio"}); d.Allowed {
		t.Fatal("unauthorized tenant must deny")
	}
	if d, _ := authz.AuthorizeReturnRoute(ctx, contextenvelope.ReturnRouteAuthRequest{TenantRef: "tenant-a", EnvironmentRef: "bad/env", ProductRoot: "studio"}); d.Allowed {
		t.Fatal("invalid env identifier must deny")
	}
}
