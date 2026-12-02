package main

import (
	"strings"
	"testing"

	search "github.com/tobianahillel-afk/cmdr/product-runtime/event-search"
)

func FuzzEventSearchValidateEnvelope(f *testing.F) {
	seeds := []struct {
		tenant        string
		env           string
		start         string
		end           string
		source        string
		correlationID string
		queryVersion  string
		caseLink      bool
	}{
		{"tenant-a", "prod", "2026-10-01T10:00:00Z", "2026-10-01T11:00:00Z", "edr", "corr-1", "v1", false},
		{"*", "prod", "2026-10-01T10:00:00Z", "2026-10-01T11:00:00Z", "edr", "corr-1", "v1", false},
		{"", "prod", "2026-10-01T10:00:00Z", "2026-10-01T11:00:00Z", "edr", "corr-1", "v1", false},
		{"tenant-foreign", "prod", "2026-10-01T10:00:00Z", "2026-10-01T11:00:00Z", "edr", "corr-1", "v1", false},
		{"tenant-a", "prod", "2026-10-01T12:00:00Z", "2026-10-01T11:00:00Z", "edr", "corr-1", "v1", false},
		{"tenant-a", "prod", "2026-10-01T10:00:00Z", "2026-10-01T11:00:00Z", "evil-source", "corr-1", "v1", false},
		{"tenant-a", "prod", "2026-10-01T10:00:00Z", "2026-10-01T11:00:00Z", "edr", "corr\x001", "v1", false},
		{"tenant-a", "prod", "2026-10-01T10:00:00Z", "2026-10-01T11:00:00Z", "edr", "corr-1", "v1\n", false},
		{"tenant-a", "prod", "2026-10-01T10:00:00Z", "2026-10-01T11:00:00Z", "edr", "corr-1", "v1", true},
	}
	for _, s := range seeds {
		f.Add(s.tenant, s.env, s.start, s.end, s.source, s.correlationID, s.queryVersion, s.caseLink)
	}

	f.Fuzz(func(t *testing.T, tenant, env, start, end, source, correlationID, queryVersion string, caseLink bool) {
		if len(tenant) > 512 || len(env) > 512 || len(start) > 128 || len(end) > 128 ||
			len(source) > 512 || len(correlationID) > 512 || len(queryVersion) > 512 {
			return
		}
		in := search.Input{
			TenantRef:         tenant,
			AuthorizedTenants: []string{"tenant-a"},
			EnvironmentRef:    env,
			TimeStart:         start,
			TimeEnd:           end,
			Sources:           []string{source},
			AuthorizedSources: []string{"edr"},
			Permissions: []string{
				search.PermissionSearchExecute,
				search.PermissionQueryRead,
				search.PermissionSearchManage,
				search.PermissionTelemetryRead,
			},
			QueryPresent:      true,
			QueryValid:        true,
			CaseLinkRequested: caseLink,
			CorrelationID:     correlationID,
			QueryVersion:      queryVersion,
		}
		res := search.Validate(in)
		if !res.AuditRequired {
			t.Fatal("Validate must always require audit")
		}
		if res.Allowed != res.ProtectedDataVisible {
			t.Fatalf("Allowed (%v) and ProtectedDataVisible (%v) diverged", res.Allowed, res.ProtectedDataVisible)
		}
		if caseLink || strings.TrimSpace(tenant) != "tenant-a" || tenant != "tenant-a" ||
			strings.TrimSpace(env) == "" || source != "edr" ||
			correlationID == "" || queryVersion == "" || strings.ContainsAny(correlationID+queryVersion, " \t\r\n\x00") {
			if res.Allowed || res.ProtectedDataVisible || res.ErrorCode == "" {
				t.Fatalf("policy violation unexpectedly allowed: %+v", res)
			}
		}
	})
}
