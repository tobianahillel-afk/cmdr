package main

import (
	"context"
	"testing"
)

func TestDurableIncidentOverviewOwnerStrictlyRequiresIndependentScope(t *testing.T) {
	ws, _, err := buildSeededLocalWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("buildSeededLocalWorkspace: %v", err)
	}
	owner := ws.CommandOwner
	for _, tc := range []struct {
		name, principal, tenant, environment, incident string
		wantVisible                                    bool
		wantSeverity                                   bool
	}{
		{"authorized-analyst", "analyst", demoTenant, demoEnvironment, "incident-a", true, true},
		{"command-only-reader", "commander", demoTenant, demoEnvironment, "incident-a", true, false},
		{"unknown-principal", "intruder", demoTenant, demoEnvironment, "incident-a", false, false},
		{"different-tenant", "analyst", "other-tenant", demoEnvironment, "incident-a", false, false},
		{"different-environment", "analyst", demoTenant, "prod", "incident-a", false, false},
		{"different-incident", "analyst", demoTenant, demoEnvironment, "foreign-incident", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := owner.ReadAuthorizedIncidentOverview(context.Background(),
				tc.principal, tc.tenant, tc.environment, tc.incident)
			if err != nil || (res != nil) != tc.wantVisible {
				t.Fatalf("invalid source projection disclosure, visible=%v, err=%v", res != nil, err)
			}
			if res != nil {
				if res.IncidentID != "incident-a" ||
					res.Tenant != demoTenant || res.Environment != demoEnvironment ||
					res.SourceRef != "synthetic-command-incident-owner" ||
					res.Title == "" || res.Priority == "" ||
					res.BusinessImpact == "" || res.SourceVersion == "" || res.ObservedAt == "" {
					t.Fatalf("authorized canonical source identity incomplete: %+v", res)
				}
				if (res.Severity != "") != tc.wantSeverity {
					t.Fatalf("alert-derived severity disclosure mismatch: got %q wantSeverity=%v", res.Severity, tc.wantSeverity)
				}
			}
		})
	}
}

func TestDurableIncidentOverviewOwnerCanceledContextNeverReturnsFields(t *testing.T) {
	ws, _, err := buildSeededLocalWorkspace(t.TempDir())
	if err != nil {
		t.Fatalf("buildSeededLocalWorkspace: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := ws.CommandOwner.ReadAuthorizedIncidentOverview(ctx,
		"analyst", demoTenant, demoEnvironment, "incident-a")
	if err == nil || got != nil {
		t.Fatalf("canceled source lookup returned business metadata: %+v, %v", got, err)
	}
}
