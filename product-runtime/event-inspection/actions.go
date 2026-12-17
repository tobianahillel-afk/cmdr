package eventinspection

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

// Canonical CAP-INV-004 §14 functional states & Investigate proposal permissions.
type FunctionalState string

const (
	FuncStateAvailable         FunctionalState = "available"
	FuncStatePartial           FunctionalState = "partial"
	FuncStateRawRestricted     FunctionalState = "raw-restricted"
	FuncStateParserUnknown     FunctionalState = "parser-unknown"
	FuncStateEnrichmentStale   FunctionalState = "enrichment-stale"
	FuncStateLinked            FunctionalState = "linked"
	FuncStateCandidateProposed FunctionalState = "candidate-proposed"
	FuncStateSourceUnavailable FunctionalState = "source-unavailable"

	PermissionCaseManage     = "perm.investigate.case.manage"
	PermissionArtifactManage = "perm.investigate.artifact.manage"
	PermissionEvidenceManage = "perm.investigate.evidence.manage"

	ErrorCopyDenied             ErrorCode = "field-copy-denied"
	ErrorInvalidProposalRequest ErrorCode = "invalid-proposal-request"
	ErrorOpen013PolicyRequired  ErrorCode = "open-013-policy-required"
)

var (
	inspSecretTokenRe = regexp.MustCompile(`(^|[^A-Za-z0-9])(?:gh[pousr]_[A-Za-z0-9_]{8,}|sk-[A-Za-z0-9_-]{8,}|sk_(?:live|test)_[A-Za-z0-9]{8,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,})`)
	inspSecretKVRe    = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:password|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|authorization))(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	inspPEMRe         = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
)

func containsRawSecret(v string) bool {
	return inspPEMRe.MatchString(v) || inspSecretTokenRe.MatchString(v) || inspSecretKVRe.MatchString(v)
}

// Class2PolicyRequest carries context to an explicit OPEN-013 Class-2 governance port.
type Class2PolicyRequest struct {
	Capability    string
	Action        string
	TenantRef     string
	EnvironmentID string
	ActorRef      string
	TargetRef     string
	CorrelationID string
}

// Class2PolicyPort enforces OPEN-013 fail-closed authorization for Case-link, Artifact-proposal,
// and Evidence-candidate Class-2 actions from Event Inspection.
type Class2PolicyPort interface {
	CheckClass2Authority(ctx context.Context, req Class2PolicyRequest) (bool, string, error)
}

// ClassifyFunctionalStates derives the deterministic set of CAP-INV-004 §14 functional states
// from an authorized Projection without mutating the underlying EventState contract.
func ClassifyFunctionalStates(p *Projection, rawDecision AccessDecision, linked, candidateProposed bool) []FunctionalState {
	if p == nil {
		return nil
	}
	seen := make(map[FunctionalState]bool)
	add := func(st FunctionalState) { seen[st] = true }

	switch p.State {
	case StateSourceUnavailable, StateTombstone:
		add(FuncStateSourceUnavailable)
	case StatePartial:
		add(FuncStatePartial)
	case StateRestricted:
		add(FuncStateRawRestricted)
	default:
		add(FuncStateAvailable)
	}
	if rawDecision != AccessAllow {
		add(FuncStateRawRestricted)
	}
	if strings.TrimSpace(p.Parser.ParserRef) == "" || strings.EqualFold(strings.TrimSpace(p.Parser.Status), "unknown") {
		add(FuncStateParserUnknown)
	}
	for _, en := range p.Enrichments {
		if en.Stale {
			add(FuncStateEnrichmentStale)
			break
		}
	}
	if linked {
		add(FuncStateLinked)
	}
	if candidateProposed {
		add(FuncStateCandidateProposed)
	}
	out := make([]FunctionalState, 0, len(seen))
	for st := range seen {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// -------------------------------------------------------------------------
// Authorized Field Copy (Class 0, classification-preserving)
// -------------------------------------------------------------------------

type FieldCopyRequest struct {
	Field             string
	ActorRef          string
	RawAccessDecision AccessDecision
}

type FieldCopyRecord struct {
	TenantRef      string
	EnvironmentRef string
	EventRef       string
	CorrelationID  string
	ActorRef       string
	Field          string
	Value          string
	FieldOrigin    string
	Classification string
	EventMutated   bool
}

type FieldCopyResult struct {
	Allowed       bool
	ErrorCode     ErrorCode
	AuditRequired bool
	Record        *FieldCopyRecord
}

// PrepareFieldCopy performs an audited Class-0 field value copy from an authorized Projection,
// enforcing classification boundaries (raw-derived-sensitive requires AccessAllow).
func PrepareFieldCopy(p *Projection, req FieldCopyRequest) FieldCopyResult {
	res := FieldCopyResult{AuditRequired: true}
	reject := func(code ErrorCode) FieldCopyResult {
		res.ErrorCode = code
		return res
	}
	if p == nil || !validPivotProjectionIdentity(p) || !validOpaqueReference(req.Field) || !validOpaqueReference(req.ActorRef) || isWildcardScope(req.ActorRef) {
		return reject(ErrorInvalidProposalRequest)
	}
	if !validEventState(p.State) || p.State == StateSourceUnavailable || p.State == StateTombstone {
		return reject(ErrorInvalidEventState)
	}
	if !validAccessDecision(req.RawAccessDecision) {
		return reject(ErrorInvalidAccessDecision)
	}
	val, origin, classification, found := lookupProjectedField(p, req.Field)
	if !found {
		return reject(ErrorCopyDenied)
	}
	if classification == "raw-sensitive" && req.RawAccessDecision != AccessAllow {
		return reject(ErrorCopyDenied)
	}
	res.Allowed = true
	res.Record = &FieldCopyRecord{
		TenantRef:      p.TenantRef,
		EnvironmentRef: p.EnvironmentRef,
		EventRef:       p.EventRef,
		CorrelationID:  p.CorrelationID,
		ActorRef:       req.ActorRef,
		Field:          req.Field,
		Value:          val,
		FieldOrigin:    origin,
		Classification: classification,
		EventMutated:   false,
	}
	return res
}

func lookupProjectedField(p *Projection, field string) (value, origin, classification string, ok bool) {
	if v, exists := p.SourceFields[field]; exists {
		return v, "source", "source-field", true
	}
	if v, exists := p.NormalizedFields[field]; exists {
		return v, "normalized", "normalized-field", true
	}
	if v, exists := p.RawDerivedSensitive[field]; exists {
		return v, "raw-derived-sensitive", "raw-sensitive", true
	}
	for _, en := range p.Enrichments {
		if v, exists := en.Values[field]; exists {
			return v, "enrichment:" + en.Producer + "@" + en.Version, "enrichment-derived", true
		}
	}
	return "", "", "", false
}

// -------------------------------------------------------------------------
// OPEN-013 & OPEN-014 Gated Class-2 Proposals (Case Link / Artifact / Evidence Candidate)
// -------------------------------------------------------------------------

type ProposalContext struct {
	ActorRef      string
	CaseRef       string
	Permissions   []string
	JobID         string
	RunID         string
	QueryVersion  string
	Rationale     string
	CorrelationID string
}

type CaseEventLinkDraft struct {
	DraftID        string
	TenantRef      string
	EnvironmentRef string
	CaseRef        string
	EventRef       string
	SourceRef      string
	DataSourceRef  string
	JobID          string
	RunID          string
	QueryVersion   string
	ActorRef       string
	Rationale      string
	CorrelationID  string
	EventOwner     string
	EventMutated   bool
	AutoPromoted   bool
	Open014RefOnly bool
}

type CaseLinkProposalResult struct {
	Allowed       bool
	ErrorCode     ErrorCode
	AuditRequired bool
	Draft         *CaseEventLinkDraft
}

type ArtifactProposalDraft struct {
	DraftID              string
	TenantRef            string
	EnvironmentRef       string
	CaseRef              string
	EventRef             string
	SourceRef            string
	DataSourceRef        string
	ActorRef             string
	Rationale            string
	CorrelationID        string
	ArtifactAutoCreated  bool
	EventMutated         bool
	Open014ReferenceOnly bool
}

type ArtifactProposalResult struct {
	Allowed       bool
	ErrorCode     ErrorCode
	AuditRequired bool
	Draft         *ArtifactProposalDraft
}

type EvidenceCandidateDraft struct {
	DraftID                string
	TenantRef              string
	EnvironmentRef         string
	CaseRef                string
	EventRef               string
	SourceRef              string
	DataSourceRef          string
	ActorRef               string
	Rationale              string
	CorrelationID          string
	ProvenanceChecklist    []string
	Qualified              bool
	AutoPromotedToEvidence bool
	RequiresCAPINV107      bool
	EventMutated           bool
}

type EvidenceCandidateResult struct {
	Allowed       bool
	ErrorCode     ErrorCode
	AuditRequired bool
	Draft         *EvidenceCandidateDraft
}

// PrepareCaseLink builds an OPEN-013-gated immutable Event->Case reference draft (OPEN-014: Event remains Shared).
func PrepareCaseLink(ctx context.Context, p *Projection, req ProposalContext, policy Class2PolicyPort) CaseLinkProposalResult {
	if code := validateProposalPreconditions(ctx, p, req, PermissionCaseManage, "event-inspection.case-link", policy); code != ErrorNone {
		return CaseLinkProposalResult{AuditRequired: true, ErrorCode: code}
	}
	return CaseLinkProposalResult{
		Allowed:       true,
		AuditRequired: true,
		Draft: &CaseEventLinkDraft{
			DraftID:        newInspectionDraftID("evlink"),
			TenantRef:      p.TenantRef,
			EnvironmentRef: p.EnvironmentRef,
			CaseRef:        req.CaseRef,
			EventRef:       p.EventRef,
			SourceRef:      p.Source.SourceRef,
			DataSourceRef:  p.Source.DataSourceRef,
			JobID:          req.JobID,
			RunID:          req.RunID,
			QueryVersion:   req.QueryVersion,
			ActorRef:       req.ActorRef,
			Rationale:      req.Rationale,
			CorrelationID:  resolveProposalCorr(p, req),
			EventOwner:     "Shared",
			EventMutated:   false,
			AutoPromoted:   false,
			Open014RefOnly: true,
		},
	}
}

// PrepareArtifactProposal builds an OPEN-013-gated Artifact proposal draft without creating an Artifact (OPEN-014).
func PrepareArtifactProposal(ctx context.Context, p *Projection, req ProposalContext, policy Class2PolicyPort) ArtifactProposalResult {
	if code := validateProposalPreconditions(ctx, p, req, PermissionArtifactManage, "event-inspection.artifact-proposal", policy); code != ErrorNone {
		return ArtifactProposalResult{AuditRequired: true, ErrorCode: code}
	}
	return ArtifactProposalResult{
		Allowed:       true,
		AuditRequired: true,
		Draft: &ArtifactProposalDraft{
			DraftID:              newInspectionDraftID("artprop"),
			TenantRef:            p.TenantRef,
			EnvironmentRef:       p.EnvironmentRef,
			CaseRef:              req.CaseRef,
			EventRef:             p.EventRef,
			SourceRef:            p.Source.SourceRef,
			DataSourceRef:        p.Source.DataSourceRef,
			ActorRef:             req.ActorRef,
			Rationale:            req.Rationale,
			CorrelationID:        resolveProposalCorr(p, req),
			ArtifactAutoCreated:  false,
			EventMutated:         false,
			Open014ReferenceOnly: true,
		},
	}
}

// PrepareEvidenceCandidate builds an OPEN-013-gated un-qualified Evidence candidate draft (never auto-promotes to Evidence; requires CAP-INV-107).
func PrepareEvidenceCandidate(ctx context.Context, p *Projection, req ProposalContext, policy Class2PolicyPort) EvidenceCandidateResult {
	if code := validateProposalPreconditions(ctx, p, req, PermissionEvidenceManage, "event-inspection.evidence-candidate", policy); code != ErrorNone {
		return EvidenceCandidateResult{AuditRequired: true, ErrorCode: code}
	}
	checklist := []string{
		"source:" + p.Source.SourceRef,
		"event:" + p.EventRef,
		"tenant:" + p.TenantRef,
		"environment:" + p.EnvironmentRef,
	}
	if p.Parser.ParserRef != "" {
		checklist = append(checklist, "parser:"+p.Parser.ParserRef+"@"+p.Parser.Version)
	}
	return EvidenceCandidateResult{
		Allowed:       true,
		AuditRequired: true,
		Draft: &EvidenceCandidateDraft{
			DraftID:                newInspectionDraftID("evcand"),
			TenantRef:              p.TenantRef,
			EnvironmentRef:         p.EnvironmentRef,
			CaseRef:                req.CaseRef,
			EventRef:               p.EventRef,
			SourceRef:              p.Source.SourceRef,
			DataSourceRef:          p.Source.DataSourceRef,
			ActorRef:               req.ActorRef,
			Rationale:              req.Rationale,
			CorrelationID:          resolveProposalCorr(p, req),
			ProvenanceChecklist:    checklist,
			Qualified:              false,
			AutoPromotedToEvidence: false,
			RequiresCAPINV107:      true,
			EventMutated:           false,
		},
	}
}

func validateProposalPreconditions(
	ctx context.Context,
	p *Projection,
	req ProposalContext,
	requiredPerm, action string,
	policy Class2PolicyPort,
) ErrorCode {
	if ctx == nil || ctx.Err() != nil || isNilPolicy(policy) {
		return ErrorOpen013PolicyRequired
	}
	if p == nil || !validPivotProjectionIdentity(p) {
		return ErrorInvalidProposalRequest
	}
	if !validEventState(p.State) || p.State == StateSourceUnavailable || p.State == StateTombstone {
		return ErrorInvalidEventState
	}
	if !validOpaqueReference(req.ActorRef) || isWildcardScope(req.ActorRef) || !validOpaqueReference(req.CaseRef) || isWildcardScope(req.CaseRef) {
		return ErrorInvalidProposalRequest
	}
	if req.JobID != "" && !validOpaqueReference(req.JobID) {
		return ErrorInvalidProposalRequest
	}
	if req.RunID != "" && !validOpaqueReference(req.RunID) {
		return ErrorInvalidProposalRequest
	}
	if req.QueryVersion != "" && !validOpaqueReference(req.QueryVersion) {
		return ErrorInvalidProposalRequest
	}
	if req.CorrelationID != "" && !validOpaqueReference(req.CorrelationID) {
		return ErrorInvalidCorrelationID
	}
	if !validProposalRationale(req.Rationale) {
		return ErrorInvalidProposalRequest
	}
	if !contains(req.Permissions, PermissionTelemetryRead) || !contains(req.Permissions, requiredPerm) {
		return ErrorPermissionDenied
	}
	allowed, _, err := policy.CheckClass2Authority(ctx, Class2PolicyRequest{
		Capability:    "CAP-INV-004",
		Action:        action,
		TenantRef:     p.TenantRef,
		EnvironmentID: p.EnvironmentRef,
		ActorRef:      req.ActorRef,
		TargetRef:     req.CaseRef,
		CorrelationID: resolveProposalCorr(p, req),
	})
	if err != nil || !allowed {
		return ErrorOpen013PolicyRequired
	}
	return ErrorNone
}

func resolveProposalCorr(p *Projection, req ProposalContext) string {
	if req.CorrelationID != "" {
		return req.CorrelationID
	}
	return p.CorrelationID
}

func validProposalRationale(s string) bool {
	if s == "" || len(s) > 1024 || !utf8.ValidString(s) || strings.TrimSpace(s) != s || containsRawSecret(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func isNilPolicy(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

var inspectionDraftSeq uint64

func newInspectionDraftID(prefix string) string {
	n := atomic.AddUint64(&inspectionDraftSeq, 1)
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%x-%d", prefix, time.Now().UTC().UnixNano(), n)
	}
	return fmt.Sprintf("%s-%s-%d", prefix, hex.EncodeToString(b[:]), n)
}
