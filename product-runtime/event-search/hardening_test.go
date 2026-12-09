package eventsearch

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type stubAuthorizer struct {
	err    error
	reqs   []OperationAuthRequest
	mutate func(*OperationAuthRequest)
}

func (s *stubAuthorizer) AuthorizeOperation(_ context.Context, req OperationAuthRequest) error {
	if s.mutate != nil {
		s.mutate(&req)
	}
	s.reqs = append(s.reqs, req)
	return s.err
}

func TestValidateHardeningEnvironmentAndQueryStructure(t *testing.T) {
	// Valid QueryText & AuthorizedEnvironments under both Validate and ValidateStrict.
	in := validInput()
	in.AuthorizedEnvironments = []string{"env-dev", "env-prod"}
	in.QueryText = `  host="web-01" AND (msg:"hello \"world\"" OR path:"c:\\win") AND [status:{401}]  `
	got := ValidateStrict(in)
	if !got.Allowed || got.ErrorCode != ErrorNone || !got.ProtectedDataVisible || !got.AuditRequired {
		t.Fatalf("expected valid strict envelope, got %#v", got)
	}
	wantQuery := strings.TrimSpace(in.QueryText)
	if got.Envelope.QueryText != wantQuery {
		t.Fatalf("query text mismatch: got %q want %q", got.Envelope.QueryText, wantQuery)
	}

	// Valid single-quoted escape and tabs/newlines.
	for _, q := range []string{
		"event.code:4625",
		"msg:'it\\'s ok'\tand\nlevel=warn\r",
		`quoted:"\*"`,
		"escaped:'\\a'",
		"a",
	} {
		if !ValidateQueryStructure(q) {
			t.Fatalf("expected structurally valid query %q", q)
		}
	}
	// Escaped wildcard only is not substantive.
	if ValidateQueryStructure(`"\*"`) {
		t.Fatal("expected escaped wildcard-only literal to be rejected")
	}

	// Negative Validate cases.
	negCases := []struct {
		name string
		edit func(*Input)
		code ErrorCode
	}{
		{"wildcard tenant percent", func(i *Input) { i.TenantRef = "%" }, ErrorWildcardTenant},
		{"wildcard tenant all", func(i *Input) { i.TenantRef = "ALL" }, ErrorWildcardTenant},
		{"wildcard authorized tenant", func(i *Input) { i.AuthorizedTenants = []string{"tenant-a", "*"} }, ErrorWildcardTenant},
		{"wildcard env star", func(i *Input) { i.EnvironmentRef = "*" }, ErrorWildcardEnvironment},
		{"wildcard env percent", func(i *Input) { i.EnvironmentRef = "%" }, ErrorWildcardEnvironment},
		{"wildcard env all", func(i *Input) { i.EnvironmentRef = "All" }, ErrorWildcardEnvironment},
		{"wildcard authorized env", func(i *Input) { i.AuthorizedEnvironments = []string{"env-prod", "all"} }, ErrorWildcardEnvironment},
		{"unauthorized env", func(i *Input) { i.AuthorizedEnvironments = []string{"env-staging"} }, ErrorUnauthorizedEnvironment},
		{"wildcard source", func(i *Input) { i.Sources = []string{"*"}; i.AuthorizedSources = []string{"*"} }, ErrorUnauthorizedSource},
		{"wildcard authorized source", func(i *Input) { i.AuthorizedSources = []string{"source-a", "all"} }, ErrorUnauthorizedSource},
		{"required empty query text", func(i *Input) { i.RequireQueryText = true; i.QueryText = "" }, ErrorInvalidQuery},
		{"whitespace-only query text", func(i *Input) { i.QueryText = "   \t\n  " }, ErrorInvalidQuery},
		{"oversized query text", func(i *Input) { i.QueryText = strings.Repeat("a", maxQueryTextBytes+1) }, ErrorInvalidQuery},
		{"invalid utf8 query text", func(i *Input) { i.QueryText = "host=\xff" }, ErrorInvalidQuery},
		{"control rune nul in query", func(i *Input) { i.QueryText = "host=web\x001" }, ErrorInvalidQuery},
		{"leading vertical tab in query", func(i *Input) { i.QueryText = "\vhost=web-01" }, ErrorInvalidQuery},
		{"trailing form feed in query", func(i *Input) { i.QueryText = "host=web-01\f" }, ErrorInvalidQuery},
		{"leading c1 next line in query", func(i *Input) { i.QueryText = "\u0085host=web-01" }, ErrorInvalidQuery},
		{"trailing c1 next line in query", func(i *Input) { i.QueryText = "host=web-01\u0085" }, ErrorInvalidQuery},
		{"unclosed double quote", func(i *Input) { i.QueryText = `host="web-01` }, ErrorInvalidQuery},
		{"unclosed single quote", func(i *Input) { i.QueryText = `host='web-01` }, ErrorInvalidQuery},
		{"trailing backslash inside quote", func(i *Input) { i.QueryText = `host="web-01\` }, ErrorInvalidQuery},
		{"unclosed paren", func(i *Input) { i.QueryText = "(host=web-01" }, ErrorInvalidQuery},
		{"unmatched closing bracket", func(i *Input) { i.QueryText = "host=web-01]" }, ErrorInvalidQuery},
		{"cross-nested delimiters", func(i *Input) { i.QueryText = "([host=web-01)]" }, ErrorInvalidQuery},
		{"excessive nesting", func(i *Input) {
			i.QueryText = strings.Repeat("(", maxQueryNesting+1) + "a" + strings.Repeat(")", maxQueryNesting+1)
		}, ErrorInvalidQuery},
		{"wildcard only star", func(i *Input) { i.QueryText = "*" }, ErrorInvalidQuery},
		{"wildcard only mixed", func(i *Input) { i.QueryText = " ( * % ? ) " }, ErrorInvalidQuery},
		{"empty quotes only", func(i *Input) { i.QueryText = `"" ''` }, ErrorInvalidQuery},
		{"query flags false even with valid text", func(i *Input) { i.QueryValid = false; i.QueryText = "host=web-01" }, ErrorInvalidQuery},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			cur := validInput()
			tc.edit(&cur)
			res := Validate(cur)
			if res.Allowed || res.ErrorCode != tc.code || res.ProtectedDataVisible || !isZeroEnvelope(res.Envelope) || res.Envelope.QueryText != "" {
				t.Fatalf("case %s: got %#v want %s", tc.name, res, tc.code)
			}
		})
	}

	// ValidateStrict requires non-empty AuthorizedEnvironments and QueryText.
	noEnv := validInput()
	noEnv.QueryText = "host=web-01"
	if res := ValidateStrict(noEnv); res.Allowed || res.ErrorCode != ErrorUnauthorizedEnvironment {
		t.Fatalf("expected unauthorized-environment from ValidateStrict without allowlist, got %#v", res)
	}
	noQuery := validInput()
	noQuery.AuthorizedEnvironments = []string{"env-prod"}
	if res := ValidateStrict(noQuery); res.Allowed || res.ErrorCode != ErrorInvalidQuery {
		t.Fatalf("expected invalid-query from ValidateStrict without QueryText, got %#v", res)
	}
}

func TestOrchestratorOperationAuthorizerAndProvenance(t *testing.T) {
	backend := &fixtureBackend{result: BackendResult{
		TenantRef:        "tenant-a",
		EnvironmentRef:   "env-prod",
		CompletedSources: []string{"source-a"},
		ResultRefs:       []ResultReference{{Source: "source-a", Ref: "res-1"}},
	}}
	// Reject untyped nil and typed-nil backend/authorizer.
	var typedNilAuth *stubAuthorizer
	var typedNilBackend *fixtureBackend
	if _, err := NewAuthorizedOrchestrator(backend, nil); err == nil {
		t.Fatal("expected rejection of nil authorizer")
	}
	if _, err := NewAuthorizedOrchestrator(backend, typedNilAuth); err == nil {
		t.Fatal("expected rejection of typed-nil authorizer")
	}
	if _, err := NewAuthorizedOrchestrator(typedNilBackend, &stubAuthorizer{}); err == nil {
		t.Fatal("expected rejection of typed-nil backend")
	}
	if _, err := NewOrchestrator(typedNilBackend); err == nil {
		t.Fatal("expected NewOrchestrator rejection of typed-nil backend")
	}
	if isNilInterface("non-nillable-string") {
		t.Fatal("non-nillable scalar reported as nil interface")
	}

	// Legacy orchestrator fails closed on *Authorized entrypoints.
	legacy := testOrchestrator(t, backend)
	in := validInput()
	in.QueryText = "  host=web-01  "
	job, err := legacy.Create(in, testAudit())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if job.Provenance.QueryText != "host=web-01" {
		t.Fatalf("query text not saved on job provenance: %q", job.Provenance.QueryText)
	}
	ctx := context.Background()
	if _, err := legacy.StartAuthorized(ctx, job, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected unauthorized StartAuthorized without authorizer, got %v", err)
	}
	if _, err := legacy.CancelAuthorized(ctx, job, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected unauthorized CancelAuthorized without authorizer, got %v", err)
	}
	if _, err := legacy.ExecuteAuthorized(ctx, job, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected unauthorized ExecuteAuthorized without authorizer, got %v", err)
	}
	if _, err := legacy.ExecuteAuthorized(nil, job, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected unauthorized ExecuteAuthorized with nil ctx, got %v", err)
	}
	termJob := job
	termJob.State = JobCompleted
	if _, err := legacy.RetryAuthorized(ctx, termJob, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected unauthorized RetryAuthorized without authorizer, got %v", err)
	}

	// Authorized orchestrator: denies suppress internal PDP message, block transition & backend.
	denyAuth := &stubAuthorizer{err: errors.New("INTERNAL_POLICY_SECRET_LEAK")}
	deniedOrch, err := NewAuthorizedOrchestrator(backend, denyAuth)
	if err != nil {
		t.Fatalf("NewAuthorizedOrchestrator: %v", err)
	}
	for name, fn := range map[string]func() error{
		"Start":   func() error { _, e := deniedOrch.Start(job, testAudit()); return e },
		"Cancel":  func() error { _, e := deniedOrch.Cancel(job, testAudit()); return e },
		"Execute": func() error { _, e := deniedOrch.Execute(ctx, job, testAudit()); return e },
		"Retry":   func() error { _, e := deniedOrch.Retry(termJob, testAudit()); return e },
		// Authz runs before state-transition error to avoid state probing.
		"StartOnCompleted": func() error { _, e := deniedOrch.Start(termJob, testAudit()); return e },
	} {
		err := fn()
		if !errors.Is(err, ErrOperationUnauthorized) || strings.Contains(err.Error(), "INTERNAL_POLICY_SECRET_LEAK") {
			t.Fatalf("%s: expected sanitized ErrOperationUnauthorized, got %v", name, err)
		}
	}
	if backend.calls != 0 {
		t.Fatalf("backend called on denied execute: %d", backend.calls)
	}

	// Authorized orchestrator: nil ctx rejected on *Authorized, Sources cloned, Execute authorizes once on JobQueued, QueryText propagates.
	allowAuth := &stubAuthorizer{
		mutate: func(r *OperationAuthRequest) {
			if len(r.Sources) > 0 {
				r.Sources[0] = "tampered-by-authorizer"
			}
		},
	}
	authOrch, err := NewAuthorizedOrchestrator(backend, allowAuth)
	if err != nil {
		t.Fatalf("NewAuthorizedOrchestrator: %v", err)
	}
	if _, err := authOrch.StartAuthorized(nil, job, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
		t.Fatalf("expected nil ctx rejection in StartAuthorized, got %v", err)
	}
	done, err := authOrch.ExecuteAuthorized(ctx, job, testAudit())
	if err != nil || done.State != JobCompleted {
		t.Fatalf("ExecuteAuthorized failed: state=%s err=%v", done.State, err)
	}
	if len(allowAuth.reqs) != 1 || allowAuth.reqs[0].Operation != OpJobExecute || allowAuth.reqs[0].QueryText != "host=web-01" {
		t.Fatalf("expected single OpJobExecute auth call with QueryText, got %#v", allowAuth.reqs)
	}
	if backend.got.QueryText != "host=web-01" || backend.got.Sources[0] != "source-a" {
		t.Fatalf("backend request lost QueryText or aliased authorizer Sources: %#v", backend.got)
	}
	started, err := authOrch.StartAuthorized(ctx, job, testAudit())
	if err != nil || started.State != JobRunning {
		t.Fatalf("StartAuthorized failed: %#v err=%v", started, err)
	}
	cancelled, err := authOrch.CancelAuthorized(ctx, started, testAudit())
	if err != nil || cancelled.State != JobCancelled {
		t.Fatalf("CancelAuthorized failed: %#v err=%v", cancelled, err)
	}
	retried, err := authOrch.RetryAuthorized(ctx, done, testAudit())
	if err != nil || retried.Provenance.QueryText != "host=web-01" {
		t.Fatalf("RetryAuthorized failed or dropped QueryText: %#v err=%v", retried, err)
	}

	// BackendResult environment mismatch rejected fail-closed.
	wrongEnvBackend := &fixtureBackend{result: BackendResult{
		TenantRef: "tenant-a", EnvironmentRef: "env-other", CompletedSources: []string{"source-a"},
	}}
	wrongEnvOrch := testOrchestrator(t, wrongEnvBackend)
	if failed, err := wrongEnvOrch.Execute(ctx, job, testAudit()); !errors.Is(err, ErrBackendResultInvalid) || failed.State != JobFailed {
		t.Fatalf("expected backend environment mismatch rejection, state=%s err=%v", failed.State, err)
	}

	// validateJobIdentity rejects wildcard scope, blank/wildcard source, and malformed QueryText.
	for _, mutate := range []func(*SearchJob){
		func(j *SearchJob) { j.Provenance.TenantRef = "all" },
		func(j *SearchJob) { j.Provenance.EnvironmentRef = "%" },
		func(j *SearchJob) { j.Provenance.Sources = []string{"*"} },
		func(j *SearchJob) { j.Provenance.QueryText = "(unclosed" },
		func(j *SearchJob) { j.Provenance.QueryText = " host=web-01" },
		func(j *SearchJob) { j.Provenance.QueryText = "\vhost=web-01" },
		func(j *SearchJob) { j.Provenance.QueryText = "host=web-01\f" },
	} {
		bad := cloneJob(job)
		mutate(&bad)
		if err := validateJobIdentity(bad); !errors.Is(err, ErrInvalidIdentity) {
			t.Fatalf("expected ErrInvalidIdentity for %#v, got %v", bad.Provenance, err)
		}
	}

	// P2-2: nil and zero-value Orchestrator receivers fail closed without panicking.
	for name, orch := range map[string]*Orchestrator{"nil": nil, "zero": {}} {
		if _, err := orch.Create(in, testAudit()); err == nil {
			t.Fatalf("%s orchestrator Create unexpectedly succeeded", name)
		}
		if _, err := orch.Start(job, testAudit()); err == nil {
			t.Fatalf("%s orchestrator Start unexpectedly succeeded", name)
		}
		if _, err := orch.Cancel(job, testAudit()); err == nil {
			t.Fatalf("%s orchestrator Cancel unexpectedly succeeded", name)
		}
		if _, err := orch.Execute(ctx, job, testAudit()); err == nil {
			t.Fatalf("%s orchestrator Execute unexpectedly succeeded", name)
		}
		if _, err := orch.Retry(termJob, testAudit()); err == nil {
			t.Fatalf("%s orchestrator Retry unexpectedly succeeded", name)
		}
		if _, err := orch.StartAuthorized(ctx, job, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
			t.Fatalf("%s orchestrator StartAuthorized: got %v", name, err)
		}
		if _, err := orch.CancelAuthorized(ctx, job, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
			t.Fatalf("%s orchestrator CancelAuthorized: got %v", name, err)
		}
		if _, err := orch.ExecuteAuthorized(ctx, job, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
			t.Fatalf("%s orchestrator ExecuteAuthorized: got %v", name, err)
		}
		if _, err := orch.RetryAuthorized(ctx, termJob, testAudit()); !errors.Is(err, ErrOperationUnauthorized) {
			t.Fatalf("%s orchestrator RetryAuthorized: got %v", name, err)
		}
	}
	// P3-1: ExecuteAuthorized evaluates validAuditContext before nil ctx, matching sibling *Authorized methods.
	if _, err := authOrch.ExecuteAuthorized(nil, job, AuditContext{}); !errors.Is(err, ErrInvalidAuditContext) {
		t.Fatalf("expected ErrInvalidAuditContext precedence in ExecuteAuthorized, got %v", err)
	}
}
