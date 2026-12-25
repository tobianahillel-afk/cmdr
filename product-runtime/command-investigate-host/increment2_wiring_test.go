package commandinvestigatehost

import (
	"context"
	"errors"
	"testing"
	"time"

	queue "github.com/tobianahillel-afk/cmdr/product-runtime/work-queue"
)

// TestIncrement2_CommandInvestigateWorkspaceBulkLabelsAndLimitedStates verifies CAP-CMD-108 bulk
// labels and reversible limited state transitions end-to-end through the real CommandInvestigateWorkspace
// (UnifiedCommandPolicy OPEN-013, CanonicalCommandOwner live ACL, FileCommandStore reload).
func TestIncrement2_CommandInvestigateWorkspaceBulkLabelsAndLimitedStates(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ws, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("NewCommandInvestigateWorkspace: %v", err)
	}
	ws.Auth.Grant("alice", "tenant-a", "prod",
		queue.PermCommandRead, queue.PermCommandCoordinate,
		queue.PermIncidentRead, queue.PermIncidentManage, queue.PermTaskManage,
	)
	ws.Auth.GrantOwnerService("alice", "tenant-a", "prod", queue.OwnerDomainFreshnessPublisher)
	alice := queue.CommandCallerContext{
		ActorRef: "alice", TenantRef: "tenant-a", EnvironmentRef: "prod",
		AuthorizedTenants: []string{"tenant-a"}, AuthorizedEnvironments: []string{"prod"},
		Permissions: []string{
			queue.PermCommandRead, queue.PermCommandCoordinate,
			queue.PermIncidentRead, queue.PermIncidentManage, queue.PermTaskManage,
		},
		CorrelationID: "corr-cmd-inc2",
	}
	fresh := &queue.SourceFreshness{
		Source: "siem", SourceVersion: "v1", ObservedAt: time.Now().UTC().Add(-1 * time.Minute).Format(time.RFC3339Nano),
		Health: "available", PolicyVersion: "v1", AgingAfterSeconds: 3600, StaleAfterSeconds: 7200,
	}
	inc, err := ws.IncidentSvc.CreateOrDeduplicateIncident(ctx, alice, queue.CreateIncidentRequest{
		IncidentID: "inc-ws-b1", Title: "WS Bulk Incident", Priority: "p1", SourceRef: "siem", SourceVersion: "v1",
		SourceFreshness: fresh, Rationale: "seed",
	})
	if err != nil {
		t.Fatalf("CreateOrDeduplicateIncident: %v", err)
	}
	tsk, err := ws.TaskSvc.CreateTask(ctx, alice, queue.CreateTaskRequest{
		TaskID: "tsk-ws-b1", Title: "WS Bulk Task", ExpectedResult: "done", SourceKind: "standalone",
		Priority: "p1", SourceFreshness: fresh, Rationale: "seed",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	targets := []queue.BulkTarget{{Kind: queue.Incident, ID: inc.Incident.IncidentID}, {Kind: queue.Task, ID: tsk.TaskID}}

	// Forbidden closure & Govern boundary rejected fail-closed.
	if _, err := ws.BulkSvc.PreviewBulkAction(ctx, alice, queue.BulkTransitionState, string(queue.IncidentClosed), targets); !errors.Is(err, queue.ErrCommandInvariant) {
		t.Fatalf("BulkTransitionState(closed) expected ErrCommandInvariant, got %v", err)
	}
	if _, err := ws.BulkSvc.PreviewBulkAction(ctx, alice, queue.BulkTransitionState, string(queue.IncidentPendingDecision), targets); !errors.Is(err, queue.ErrCommandGovernBoundary) {
		t.Fatalf("BulkTransitionState(pending-decision) expected ErrCommandGovernBoundary, got %v", err)
	}

	// BulkAddLabel + BulkTransitionState (reversible blocked -> in-progress) through UnifiedCommandPolicy.
	pLbl, err := ws.BulkSvc.PreviewBulkAction(ctx, alice, queue.BulkAddLabel, "soc-triage", targets)
	if err != nil || len(pLbl.Included) != 2 {
		t.Fatalf("PreviewBulkAction add-label: %+v err=%v", pLbl, err)
	}
	ws.Policy.SetDenied(true)
	if _, err := ws.BulkSvc.ExecuteBulkAction(ctx, alice, pLbl.PreviewID, "denied by open-013", ""); !errors.Is(err, queue.ErrCommandUnauthorized) {
		t.Fatalf("OPEN-013 policy denial expected ErrCommandUnauthorized, got %v", err)
	}
	ws.Policy.SetDenied(false)
	jLbl, err := ws.BulkSvc.ExecuteBulkAction(ctx, alice, pLbl.PreviewID, "apply soc-triage", "")
	if err != nil || jLbl.State != "completed" {
		t.Fatalf("ExecuteBulkAction add-label: %+v err=%v", jLbl, err)
	}

	pSt, err := ws.BulkSvc.PreviewBulkAction(ctx, alice, queue.BulkTransitionState, string(queue.IncidentBlocked), targets)
	if err != nil || len(pSt.Included) != 2 {
		t.Fatalf("PreviewBulkAction blocked: %+v err=%v", pSt, err)
	}
	if jSt, err := ws.BulkSvc.ExecuteBulkAction(ctx, alice, pSt.PreviewID, "blocked on telemetry", ""); err != nil || jSt.State != "completed" {
		t.Fatalf("ExecuteBulkAction blocked: %+v err=%v", jSt, err)
	}

	// Reload workspace from disk and verify durable labels & state!
	ws2, err := NewCommandInvestigateWorkspace(dir)
	if err != nil {
		t.Fatalf("reload CommandInvestigateWorkspace: %v", err)
	}
	incRel, ok := ws2.CommandStore.GetIncident("tenant-a", "prod", inc.Incident.IncidentID)
	if !ok || incRel.State != queue.IncidentBlocked || len(incRel.Labels) != 1 || incRel.Labels[0] != "soc-triage" {
		t.Fatalf("reloaded incident mismatch: %+v", incRel)
	}
	tskRel, ok := ws2.CommandStore.GetTask("tenant-a", "prod", tsk.TaskID)
	if !ok || tskRel.State != queue.TaskBlocked || len(tskRel.Labels) != 1 || tskRel.Labels[0] != "soc-triage" {
		t.Fatalf("reloaded task mismatch: %+v", tskRel)
	}
}
