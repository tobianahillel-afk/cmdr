package eventinspection

import "testing"

func TestProjectHardeningEnvironmentAndTimestamps(t *testing.T) {
	// ProjectStrict succeeds with matching environment allowlist, Event.EnvironmentRef, and RFC3339Nano timestamps (including clock skew where ingested < occurred).
	in := validInput()
	in.AuthorizedEnvironments = []string{"env-dev", "env-prod"}
	in.Event.EnvironmentRef = "env-prod"
	in.Event.OccurredAt = "2026-09-25T12:00:05.123456Z"
	in.Event.IngestedAt = "2026-09-25T14:00:01+02:00"
	in.RawAccessDecision = AccessDeny
	in.Event.RawPayload = []byte("secret-raw")
	in.Event.RawDerivedSensitive = map[string]string{"token": "secret-derived"}
	got := ProjectStrict(in)
	if !got.Allowed || got.Projection == nil || got.ErrorCode != ErrorNone || !got.AuditRequired {
		t.Fatalf("expected valid strict projection, got %#v", got)
	}
	if got.Projection.OccurredAt != "2026-09-25T12:00:05.123456Z" || got.Projection.IngestedAt != "2026-09-25T12:00:01Z" {
		t.Fatalf("timestamps not normalized to UTC RFC3339Nano: occurred=%q ingested=%q", got.Projection.OccurredAt, got.Projection.IngestedAt)
	}
	if got.Projection.RawPayload != nil || got.Projection.RawDerivedSensitive != nil {
		t.Fatalf("ProjectStrict leaked raw data when RawAccessDecision=deny: %#v", got.Projection)
	}

	// Negative Project cases.
	negCases := []struct {
		name string
		edit func(*Input)
		code ErrorCode
	}{
		{"wildcard tenant percent", func(i *Input) { i.TenantRef = "%" }, ErrorWildcardTenant},
		{"wildcard tenant all", func(i *Input) { i.TenantRef = "all" }, ErrorWildcardTenant},
		{"wildcard authorized tenant", func(i *Input) { i.AuthorizedTenants = []string{"tenant-a", "*"} }, ErrorWildcardTenant},
		{"wildcard env star", func(i *Input) { i.EnvironmentRef = "*" }, ErrorWildcardEnvironment},
		{"wildcard env percent", func(i *Input) { i.EnvironmentRef = "%" }, ErrorWildcardEnvironment},
		{"wildcard env all", func(i *Input) { i.EnvironmentRef = "ALL" }, ErrorWildcardEnvironment},
		{"wildcard authorized env", func(i *Input) { i.AuthorizedEnvironments = []string{"env-prod", "%"} }, ErrorWildcardEnvironment},
		{"unauthorized env", func(i *Input) { i.AuthorizedEnvironments = []string{"env-staging"} }, ErrorUnauthorizedEnvironment},
		{"event env whitespace only", func(i *Input) { i.Event.EnvironmentRef = "   " }, ErrorEventEnvironmentMismatch},
		{"event env wildcard", func(i *Input) { i.Event.EnvironmentRef = "*" }, ErrorEventEnvironmentMismatch},
		{"event env mismatch", func(i *Input) { i.Event.EnvironmentRef = "env-staging" }, ErrorEventEnvironmentMismatch},
		{"event env required missing", func(i *Input) { i.RequireEventEnvironment = true; i.Event.EnvironmentRef = "" }, ErrorEventEnvironmentMismatch},
		{"invalid occurred_at", func(i *Input) { i.Event.OccurredAt = "2026-09-25 12:00:00" }, ErrorInvalidTimestamp},
		{"whitespace padded occurred_at", func(i *Input) { i.Event.OccurredAt = " 2026-09-25T12:00:00Z" }, ErrorInvalidTimestamp},
		{"control rune ingested_at", func(i *Input) { i.Event.IngestedAt = "2026-09-25T12:00:00\x00Z" }, ErrorInvalidTimestamp},
		{"invalid utf8 ingested_at", func(i *Input) { i.Event.IngestedAt = "2026\xffZ" }, ErrorInvalidTimestamp},
	}
	for _, tc := range negCases {
		t.Run(tc.name, func(t *testing.T) {
			cur := validInput()
			tc.edit(&cur)
			res := Project(cur)
			if res.Allowed || res.ErrorCode != tc.code || res.Projection != nil || !res.AuditRequired {
				t.Fatalf("case %s: got %#v want %s", tc.name, res, tc.code)
			}
		})
	}

	// ProjectStrict requires non-empty AuthorizedEnvironments and Event.EnvironmentRef.
	missingAllowlist := validInput()
	missingAllowlist.Event.EnvironmentRef = "env-prod"
	if res := ProjectStrict(missingAllowlist); res.Allowed || res.ErrorCode != ErrorUnauthorizedEnvironment {
		t.Fatalf("expected unauthorized-environment without allowlist, got %#v", res)
	}
	missingEventEnv := validInput()
	missingEventEnv.AuthorizedEnvironments = []string{"env-prod"}
	if res := ProjectStrict(missingEventEnv); res.Allowed || res.ErrorCode != ErrorEventEnvironmentMismatch {
		t.Fatalf("expected event-environment-mismatch without Event.EnvironmentRef, got %#v", res)
	}
}

func TestPreparePivotRejectsWildcardAllAndMalformedTimestamps(t *testing.T) {
	sel := PivotSelection{
		Field: "source.ip", Value: "192.0.2.10", ValuePresent: true, ValueAuthorized: true,
		TimeStart: "2026-09-25T10:00:00Z", TimeEnd: "2026-09-25T11:00:00Z",
		ReturnOrigin: "event-search:run-001:row-17",
	}
	for _, mutate := range []func(*Projection){
		func(p *Projection) { p.TenantRef = "all" },
		func(p *Projection) { p.TenantRef = "ALL" },
		func(p *Projection) { p.EnvironmentRef = "all" },
		func(p *Projection) { p.EnvironmentRef = "All" },
		func(p *Projection) { p.OccurredAt = "not-a-timestamp" },
		func(p *Projection) { p.IngestedAt = "not-a-timestamp" },
	} {
		p := mustProject(t)
		mutate(p)
		if got := PreparePivot(p, sel); got.Allowed || got.ErrorCode != ErrorInvalidPivotContext || got.Draft != nil {
			t.Fatalf("expected invalid-pivot-context for mutated projection %#v, got %#v", p, got)
		}
	}
}
