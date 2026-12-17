package casequeue

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// Canonical Investigate & Shared permissions (permission-catalog.md).
	PermCaseRead                = "perm.investigate.case.read"
	PermCaseCreate              = "perm.investigate.case.create"
	PermCaseManage              = "perm.investigate.case.manage"
	PermHypothesisRead          = "perm.investigate.hypothesis.read"
	PermHypothesisManage        = "perm.investigate.hypothesis.manage"
	PermEntityRead              = "perm.shared-capabilities.entity.read"
	PermSharedEntityManage      = "perm.shared-capabilities.entity.manage"
	PermInvestigateEntityManage = "perm.investigate.entity.manage"
	PermArtifactRead            = "perm.investigate.artifact.read"
	PermArtifactManage          = "perm.investigate.artifact.manage"
	PermEvidenceRead            = "perm.investigate.evidence.read"
	PermEvidenceManage          = "perm.investigate.evidence.manage"
	PermEvidenceVerify          = "perm.investigate.evidence.verify"
	PermEvidenceExport          = "perm.investigate.evidence.export"
	PermCollectionRequestManage = "perm.investigate.collection-request.manage"
	PermFindingRead             = "perm.investigate.finding.read"
	PermFindingAuthor           = "perm.investigate.finding.author"
	PermFindingApprove          = "perm.investigate.finding.approve"
	PermFindingManage           = "perm.investigate.finding.manage"
	PermSavedViewRead           = "perm.shared-capabilities.saved-view.read"
	PermSavedViewManage         = "perm.shared-capabilities.saved-view.manage"
	PermIncidentRead            = "perm.command.incident.read"
	PermActionRequestCreate     = "perm.govern.action-request.create"

	maxCaseStoreBytes = 4 << 20
)

var (
	ErrUnauthorized       = errors.New("investigate: unauthorized")
	ErrPolicyRequired     = errors.New("investigate: OPEN-013 Class-2 policy port required")
	ErrInvalidInput       = errors.New("investigate: invalid input")
	ErrNotFound           = errors.New("investigate: not found")
	ErrConflict           = errors.New("investigate: conflict")
	ErrForbiddenInvariant = errors.New("investigate: canonical invariant violation")
	ErrStoreInvalid       = errors.New("investigate: invalid durable store")
)

var (
	caseIDSeq         uint64
	caseSecretTokenRe = regexp.MustCompile(`(^|[^A-Za-z0-9])(?:gh[pousr]_[A-Za-z0-9_]{8,}|sk-[A-Za-z0-9_-]{8,}|sk_(?:live|test)_[A-Za-z0-9]{8,}|AKIA[0-9A-Z]{16}|eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,})`)
	caseSecretKVRe    = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]*(?:password|passphrase|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|authorization))(["']?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;}\]]+)`)
	casePEMRe         = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
)

func containsRawSecret(v string) bool {
	return casePEMRe.MatchString(v) || caseSecretTokenRe.MatchString(v) || caseSecretKVRe.MatchString(v)
}

func newOpaqueID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	seq := atomic.AddUint64(&caseIDSeq, 1)
	return fmt.Sprintf("%s-%s-%d", prefix, hex.EncodeToString(b[:]), seq)
}

// -------------------------------------------------------------------------
// Canonical §14 State Enums (CAP-INV-102/103/104/105/107/108/109)
// -------------------------------------------------------------------------

type CaseState string

const (
	CaseRequested      CaseState = "requested"
	CaseOpen           CaseState = "open"
	CaseActive         CaseState = "active"
	CaseBlocked        CaseState = "blocked"
	CasePendingData    CaseState = "pending-data"
	CasePendingReview  CaseState = "pending-review"
	CaseReadyForAction CaseState = "ready-for-action"
	CaseClosed         CaseState = "closed"
	CaseReopened       CaseState = "reopened"
)

func (s CaseState) IsValid() bool {
	switch s {
	case CaseRequested, CaseOpen, CaseActive, CaseBlocked, CasePendingData,
		CasePendingReview, CaseReadyForAction, CaseClosed, CaseReopened:
		return true
	default:
		return false
	}
}

type HypothesisState string

const (
	HypothesisProposed     HypothesisState = "proposed"
	HypothesisTesting      HypothesisState = "testing"
	HypothesisSupported    HypothesisState = "supported"
	HypothesisContradicted HypothesisState = "contradicted"
	HypothesisInconclusive HypothesisState = "inconclusive"
	HypothesisRejected     HypothesisState = "rejected"
	HypothesisSuperseded   HypothesisState = "superseded"
)

func (s HypothesisState) IsValid() bool {
	switch s {
	case HypothesisProposed, HypothesisTesting, HypothesisSupported, HypothesisContradicted,
		HypothesisInconclusive, HypothesisRejected, HypothesisSuperseded:
		return true
	default:
		return false
	}
}

type EntityState string

const (
	EntityResolved      EntityState = "resolved"
	EntityCandidate     EntityState = "candidate"
	EntityConflicted    EntityState = "conflicted"
	EntityMergeProposed EntityState = "merge-proposed"
	EntityMerged        EntityState = "merged"
	EntitySuperseded    EntityState = "superseded"
	EntityStale         EntityState = "stale"
)

func (s EntityState) IsValid() bool {
	switch s {
	case EntityResolved, EntityCandidate, EntityConflicted, EntityMergeProposed,
		EntityMerged, EntitySuperseded, EntityStale:
		return true
	default:
		return false
	}
}

type ArtifactState string

const (
	ArtifactReceived          ArtifactState = "received"
	ArtifactMetadataPending   ArtifactState = "metadata-pending"
	ArtifactAvailable         ArtifactState = "available"
	ArtifactRestricted        ArtifactState = "restricted"
	ArtifactDerivative        ArtifactState = "derivative"
	ArtifactSuperseded        ArtifactState = "superseded"
	ArtifactUnavailable       ArtifactState = "unavailable"
	ArtifactCandidateEvidence ArtifactState = "candidate-evidence"
	ArtifactRetired           ArtifactState = "retired"
)

func (s ArtifactState) IsValid() bool {
	switch s {
	case ArtifactReceived, ArtifactMetadataPending, ArtifactAvailable, ArtifactRestricted,
		ArtifactDerivative, ArtifactSuperseded, ArtifactUnavailable, ArtifactCandidateEvidence, ArtifactRetired:
		return true
	default:
		return false
	}
}

type EvidenceState string

const (
	EvidenceCandidate   EvidenceState = "candidate"
	EvidenceDraft       EvidenceState = "draft"
	EvidenceQualified   EvidenceState = "qualified"
	EvidenceRestricted  EvidenceState = "restricted"
	EvidenceContested   EvidenceState = "contested"
	EvidenceSuperseded  EvidenceState = "superseded"
	EvidenceWithdrawn   EvidenceState = "withdrawn"
	EvidenceUnavailable EvidenceState = "unavailable"
)

func (s EvidenceState) IsValid() bool {
	switch s {
	case EvidenceCandidate, EvidenceDraft, EvidenceQualified, EvidenceRestricted,
		EvidenceContested, EvidenceSuperseded, EvidenceWithdrawn, EvidenceUnavailable:
		return true
	default:
		return false
	}
}

type QualificationState string

const (
	QualUnreviewed           QualificationState = "unreviewed"
	QualReviewing            QualificationState = "reviewing"
	QualQualified            QualificationState = "qualified"
	QualInsufficient         QualificationState = "insufficient"
	QualContested            QualificationState = "contested"
	QualNeedsCollection      QualificationState = "needs-collection"
	QualReviewComplete       QualificationState = "review-complete"
	QualSupersededAssessment QualificationState = "superseded-assessment"
)

func (s QualificationState) IsValid() bool {
	switch s {
	case QualUnreviewed, QualReviewing, QualQualified, QualInsufficient,
		QualContested, QualNeedsCollection, QualReviewComplete, QualSupersededAssessment:
		return true
	default:
		return false
	}
}

type FindingState string

const (
	FindingDraft       FindingState = "draft"
	FindingProposed    FindingState = "proposed"
	FindingUnderReview FindingState = "under-review"
	FindingConfirmed   FindingState = "confirmed"
	FindingDisputed    FindingState = "disputed"
	FindingSuperseded  FindingState = "superseded"
	FindingWithdrawn   FindingState = "withdrawn"
)

func (s FindingState) IsValid() bool {
	switch s {
	case FindingDraft, FindingProposed, FindingUnderReview, FindingConfirmed,
		FindingDisputed, FindingSuperseded, FindingWithdrawn:
		return true
	default:
		return false
	}
}

// -------------------------------------------------------------------------
// Caller, OPEN-013 Governance Port, Read-Only Command Incident Port, Audit
// -------------------------------------------------------------------------

type CallerContext struct {
	ActorRef               string
	TenantRef              string
	AuthorizedTenants      []string
	EnvironmentRef         string
	AuthorizedEnvironments []string
	Permissions            []string
	CorrelationID          string
}

type Class2PolicyRequest struct {
	Capability    string
	Action        string
	TenantRef     string
	EnvironmentID string
	ActorRef      string
	TargetRef     string
	CorrelationID string
}

// Class2PolicyPort enforces OPEN-013 fail-closed authorization for reversible Class-2 mutations.
type Class2PolicyPort interface {
	CheckClass2Authority(ctx context.Context, req Class2PolicyRequest) (bool, string, error)
}

// IncidentReadPort resolves Command Incidents read-only without mutating Command ownership.
type IncidentReadPort interface {
	ResolveIncidentReadOnly(ctx context.Context, tenantRef, environmentRef, incidentID string) (ResolvedIncident, error)
}

type AuditEntry struct {
	AuditID       string    `json:"audit_id"`
	Timestamp     time.Time `json:"timestamp"`
	ActorRef      string    `json:"actor_ref"`
	Action        string    `json:"action"`
	Capability    string    `json:"capability"`
	TargetKind    string    `json:"target_kind"`
	TargetID      string    `json:"target_id"`
	Rationale     string    `json:"rationale,omitempty"`
	CorrelationID string    `json:"correlation_id,omitempty"`
}

func validStrictID(v string) bool {
	return validScopeRef(v) && !isWildcardScope(v)
}

func validateCaller(ctx context.Context, caller CallerContext, requiredPerm string) error {
	if ctx == nil {
		return context.Canceled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !validStrictID(caller.ActorRef) || !validStrictID(caller.TenantRef) || !validStrictID(caller.EnvironmentRef) {
		return ErrUnauthorized
	}
	if caller.CorrelationID != "" && (!validStrictID(caller.CorrelationID) || containsRawSecret(caller.CorrelationID)) {
		return ErrInvalidInput
	}
	if !containsValidScope(caller.AuthorizedTenants, caller.TenantRef) ||
		!containsValidScope(caller.AuthorizedEnvironments, caller.EnvironmentRef) {
		return ErrUnauthorized
	}
	if requiredPerm != "" && !hasPermission(caller.Permissions, requiredPerm) {
		return ErrUnauthorized
	}
	return nil
}

func checkClass2(ctx context.Context, policy Class2PolicyPort, caller CallerContext, capability, action, targetRef string) error {
	if isNilInterface(policy) {
		return ErrPolicyRequired
	}
	allowed, _, err := policy.CheckClass2Authority(ctx, Class2PolicyRequest{
		Capability:    capability,
		Action:        action,
		TenantRef:     caller.TenantRef,
		EnvironmentID: caller.EnvironmentRef,
		ActorRef:      caller.ActorRef,
		TargetRef:     targetRef,
		CorrelationID: caller.CorrelationID,
	})
	if err != nil || !allowed {
		return ErrUnauthorized
	}
	return nil
}

func authorizeMutation(ctx context.Context, policy Class2PolicyPort, caller CallerContext, requiredPerm, capability, action, targetRef string) error {
	if err := validateCaller(ctx, caller, requiredPerm); err != nil {
		return err
	}
	return checkClass2(ctx, policy, caller, capability, action, targetRef)
}

func hasPermission(perms []string, want string) bool {
	for _, p := range perms {
		if p == want {
			return true
		}
	}
	return false
}

func hasUnsafeRunes(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t') {
			return true
		}
	}
	return false
}

func validFreeText(s string, maxLen int) bool {
	trimmed := strings.TrimSpace(s)
	return trimmed != "" && len(s) <= maxLen && utf8.ValidString(s) && !hasUnsafeRunes(s) && !containsRawSecret(s)
}

func validOptionalText(s string, maxLen int) bool {
	return len(s) <= maxLen && utf8.ValidString(s) && !hasUnsafeRunes(s) && !containsRawSecret(s)
}

// -------------------------------------------------------------------------
// Canonical Persisted Domain Records
// -------------------------------------------------------------------------

type CaseEventLink struct {
	LinkID        string    `json:"link_id"`
	EventRef      string    `json:"event_ref"`
	SourceRef     string    `json:"source_ref"`
	DataSourceRef string    `json:"data_source_ref,omitempty"`
	JobID         string    `json:"job_id,omitempty"`
	RunID         string    `json:"run_id,omitempty"`
	QueryVersion  string    `json:"query_version,omitempty"`
	LinkedBy      string    `json:"linked_by"`
	Rationale     string    `json:"rationale"`
	LinkedAt      time.Time `json:"linked_at"`
}

type PromotedHuntReference struct {
	Kind          string `json:"kind"`
	ID            string `json:"id"`
	QueryRef      string `json:"query_ref,omitempty"`
	State         string `json:"state,omitempty"`
	Version       string `json:"version,omitempty"`
	ProvenanceRef string `json:"provenance_ref,omitempty"`
}

type HuntProvenanceLink struct {
	PromotionID        string                  `json:"promotion_id"`
	HuntID             string                  `json:"hunt_id"`
	HuntState          string                  `json:"hunt_state"`
	Summary            string                  `json:"summary"`
	SelectedReferences []PromotedHuntReference `json:"selected_references,omitempty"`
	Limitations        []string                `json:"limitations,omitempty"`
	LinkedAt           time.Time               `json:"linked_at"`
}

type CaseRecord struct {
	CaseID            string               `json:"case_id"`
	HumanID           string               `json:"human_id"`
	TenantRef         string               `json:"tenant_ref"`
	EnvironmentRef    string               `json:"environment_ref"`
	Title             string               `json:"title"`
	Objective         string               `json:"objective"`
	Scope             string               `json:"scope"`
	NextAction        string               `json:"next_action,omitempty"`
	State             CaseState            `json:"state"`
	PriorState        CaseState            `json:"prior_state,omitempty"`
	OwnerRef          string               `json:"owner_ref"`
	ContributorRefs   []string             `json:"contributor_refs,omitempty"`
	LinkedIncidentIDs []string             `json:"linked_incident_ids,omitempty"`
	EventLinks        []CaseEventLink      `json:"event_links,omitempty"`
	HuntLinks         []HuntProvenanceLink `json:"hunt_links,omitempty"`
	Freshness         string               `json:"freshness"`
	ActivityState     string               `json:"activity_state"`
	CloseReason       string               `json:"close_reason,omitempty"`
	ReopenReason      string               `json:"reopen_reason,omitempty"`
	MetadataVersion   int                  `json:"metadata_version"`
	Revision          uint64               `json:"revision"`
	CreatedAt         time.Time            `json:"created_at"`
	UpdatedAt         time.Time            `json:"updated_at"`
	AuditTrail        []AuditEntry         `json:"audit_trail,omitempty"`
}

type SavedViewRecord struct {
	ViewID         string            `json:"view_id"`
	TenantRef      string            `json:"tenant_ref"`
	EnvironmentRef string            `json:"environment_ref"`
	Name           string            `json:"name"`
	OwnerRef       string            `json:"owner_ref"`
	SharedWith     []string          `json:"shared_with,omitempty"`
	Version        string            `json:"version"`
	Revoked        bool              `json:"revoked,omitempty"`
	Fields         []SavedViewField  `json:"fields"`
	Filters        []SavedViewFilter `json:"filters,omitempty"`
	Sort           []SavedViewSort   `json:"sort,omitempty"`
	Revision       uint64            `json:"revision"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	AuditTrail     []AuditEntry      `json:"audit_trail,omitempty"`
}

type HypothesisEvidenceLink struct {
	EvidenceID string    `json:"evidence_id"`
	Relation   string    `json:"relation"` // "support", "contradiction", "insufficient"
	Rationale  string    `json:"rationale"`
	LinkedBy   string    `json:"linked_by"`
	LinkedAt   time.Time `json:"linked_at"`
}

type HypothesisRecord struct {
	HypothesisID         string                   `json:"hypothesis_id"`
	CaseID               string                   `json:"case_id"`
	TenantRef            string                   `json:"tenant_ref"`
	EnvironmentRef       string                   `json:"environment_ref"`
	Statement            string                   `json:"statement"`
	ConfirmationCriteria string                   `json:"confirmation_criteria"`
	RefutationCriteria   string                   `json:"refutation_criteria"`
	State                HypothesisState          `json:"state"`
	Version              int                      `json:"version"`
	SupersedesID         string                   `json:"supersedes_id,omitempty"`
	SupersededByID       string                   `json:"superseded_by_id,omitempty"`
	AuthorRef            string                   `json:"author_ref"`
	AIProposed           bool                     `json:"ai_proposed,omitempty"`
	AgentRef             string                   `json:"agent_ref,omitempty"`
	AgentVersion         string                   `json:"agent_version,omitempty"`
	ToolCallRefs         []string                 `json:"tool_call_refs,omitempty"`
	EvidenceLinks        []HypothesisEvidenceLink `json:"evidence_links,omitempty"`
	AutoConfirmedFinding bool                     `json:"auto_confirmed_finding"`
	CreatedDecision      bool                     `json:"created_decision"`
	Revision             uint64                   `json:"revision"`
	CreatedAt            time.Time                `json:"created_at"`
	UpdatedAt            time.Time                `json:"updated_at"`
	AuditTrail           []AuditEntry             `json:"audit_trail,omitempty"`
}

type EntityRefRecord struct {
	EntityID       string       `json:"entity_id"`
	CaseID         string       `json:"case_id"`
	TenantRef      string       `json:"tenant_ref"`
	EnvironmentRef string       `json:"environment_ref"`
	EntityType     string       `json:"entity_type"`
	Value          string       `json:"value"`
	State          EntityState  `json:"state"`
	ConflictNote   string       `json:"conflict_note,omitempty"`
	MergedIntoID   string       `json:"merged_into_id,omitempty"`
	Revision       uint64       `json:"revision"`
	CreatedAt      time.Time    `json:"created_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
	AuditTrail     []AuditEntry `json:"audit_trail,omitempty"`
}

type ObjectLinkRecord struct {
	LinkID         string    `json:"link_id"`
	CaseID         string    `json:"case_id"`
	TenantRef      string    `json:"tenant_ref"`
	EnvironmentRef string    `json:"environment_ref"`
	FromKind       string    `json:"from_kind"`
	FromID         string    `json:"from_id"`
	ToKind         string    `json:"to_kind"`
	ToID           string    `json:"to_id"`
	RelationType   string    `json:"relation_type"`
	SourceRef      string    `json:"source_ref"`
	ObservedAt     time.Time `json:"observed_at"`
	CreatedBy      string    `json:"created_by"`
	CreatedAt      time.Time `json:"created_at"`
}

type EntityMergeProposal struct {
	ProposalID        string       `json:"proposal_id"`
	CaseID            string       `json:"case_id"`
	TenantRef         string       `json:"tenant_ref"`
	EnvironmentRef    string       `json:"environment_ref"`
	SourceEntityID    string       `json:"source_entity_id"`
	TargetEntityID    string       `json:"target_entity_id"`
	Rationale         string       `json:"rationale"`
	Status            string       `json:"status"` // "proposed", "approved", "rejected"
	ProposedBy        string       `json:"proposed_by"`
	ReviewedBy        string       `json:"reviewed_by,omitempty"`
	SilentMergeDenied bool         `json:"silent_merge_denied"`
	CreatedAt         time.Time    `json:"created_at"`
	UpdatedAt         time.Time    `json:"updated_at"`
	AuditTrail        []AuditEntry `json:"audit_trail,omitempty"`
}

type ArtifactRecord struct {
	ArtifactID         string        `json:"artifact_id"`
	CaseID             string        `json:"case_id"`
	TenantRef          string        `json:"tenant_ref"`
	EnvironmentRef     string        `json:"environment_ref"`
	ArtifactType       string        `json:"artifact_type"`
	Origin             string        `json:"origin"`
	AcquisitionMethod  string        `json:"acquisition_method"`
	SourceRef          string        `json:"source_ref,omitempty"`
	DigestRef          string        `json:"digest_ref,omitempty"`
	ParentArtifactID   string        `json:"parent_artifact_id,omitempty"`
	Transformation     string        `json:"transformation,omitempty"`
	Producer           string        `json:"producer,omitempty"`
	PromotedAttachment string        `json:"promoted_attachment,omitempty"`
	OriginNoteRef      string        `json:"origin_note_ref,omitempty"`
	Version            int           `json:"version"`
	State              ArtifactState `json:"state"`
	IsEvidence         bool          `json:"is_evidence"`
	IsAttachment       bool          `json:"is_attachment"`
	OwnerRef           string        `json:"owner_ref"`
	Revision           uint64        `json:"revision"`
	CreatedAt          time.Time     `json:"created_at"`
	UpdatedAt          time.Time     `json:"updated_at"`
	AuditTrail         []AuditEntry  `json:"audit_trail,omitempty"`
}

type DimensionAssessment struct {
	Rating    string `json:"rating"` // e.g., "high", "medium", "low", "intact", "degraded", "unknown"
	Rationale string `json:"rationale"`
}

type EvidenceQualification struct {
	AssessmentID      string              `json:"assessment_id"`
	State             QualificationState  `json:"state"`
	Integrity         DimensionAssessment `json:"integrity"`
	Relevance         DimensionAssessment `json:"relevance"`
	Reliability       DimensionAssessment `json:"reliability"`
	Confidence        DimensionAssessment `json:"confidence"`
	ReviewerRef       string              `json:"reviewer_ref"`
	AssessedAt        time.Time           `json:"assessed_at"`
	CollectionDraftID string              `json:"collection_draft_id,omitempty"`
}

type EvidenceContest struct {
	ContestID   string    `json:"contest_id"`
	ContestedBy string    `json:"contested_by"`
	Reason      string    `json:"reason"`
	ContestedAt time.Time `json:"contested_at"`
	Resolved    bool      `json:"resolved,omitempty"`
	ResolvedBy  string    `json:"resolved_by,omitempty"`
	Resolution  string    `json:"resolution,omitempty"`
	ResolvedAt  time.Time `json:"resolved_at,omitempty"`
}

type FindingNotification struct {
	NotificationID string    `json:"notification_id"`
	TenantRef      string    `json:"tenant_ref"`
	EnvironmentRef string    `json:"environment_ref"`
	FindingID      string    `json:"finding_id"`
	EvidenceID     string    `json:"evidence_id"`
	Reason         string    `json:"reason"`
	CreatedAt      time.Time `json:"created_at"`
}

type EvidenceRecord struct {
	EvidenceID         string                  `json:"evidence_id"`
	CaseID             string                  `json:"case_id"`
	TenantRef          string                  `json:"tenant_ref"`
	EnvironmentRef     string                  `json:"environment_ref"`
	SourceKind         string                  `json:"source_kind"` // "artifact", "telemetry-event", "result", "document"
	SourceID           string                  `json:"source_id"`
	Origin             string                  `json:"origin"`
	AcquisitionMethod  string                  `json:"acquisition_method"`
	QualificationNote  string                  `json:"qualification_note"`
	State              EvidenceState           `json:"state"`
	QualificationState QualificationState      `json:"qualification_state"`
	Assessments        []EvidenceQualification `json:"assessments,omitempty"`
	Contests           []EvidenceContest       `json:"contests,omitempty"`
	Version            int                     `json:"version"`
	SupersedesID       string                  `json:"supersedes_id,omitempty"`
	SupersededByID     string                  `json:"superseded_by_id,omitempty"`
	WithdrawReason     string                  `json:"withdraw_reason,omitempty"`
	AuthorRef          string                  `json:"author_ref"`
	Revision           uint64                  `json:"revision"`
	CreatedAt          time.Time               `json:"created_at"`
	UpdatedAt          time.Time               `json:"updated_at"`
	AuditTrail         []AuditEntry            `json:"audit_trail,omitempty"`
}

type FindingRecord struct {
	FindingID             string       `json:"finding_id"`
	CaseID                string       `json:"case_id"`
	TenantRef             string       `json:"tenant_ref"`
	EnvironmentRef        string       `json:"environment_ref"`
	Title                 string       `json:"title"`
	Summary               string       `json:"summary"`
	State                 FindingState `json:"state"`
	SupportingEvidenceIDs []string     `json:"supporting_evidence_ids"`
	ContradictingIDs      []string     `json:"contradicting_evidence_ids,omitempty"`
	HypothesisIDs         []string     `json:"hypothesis_ids,omitempty"`
	AuthorRef             string       `json:"author_ref"`
	ReviewerRef           string       `json:"reviewer_ref,omitempty"`
	ReviewMethod          string       `json:"review_method,omitempty"`
	ReviewRationale       string       `json:"review_rationale,omitempty"`
	DisputeReason         string       `json:"dispute_reason,omitempty"`
	AIProposed            bool         `json:"ai_proposed,omitempty"`
	AgentRef              string       `json:"agent_ref,omitempty"`
	AgentVersion          string       `json:"agent_version,omitempty"`
	Version               int          `json:"version"`
	SupersedesID          string       `json:"supersedes_id,omitempty"`
	SupersededByID        string       `json:"superseded_by_id,omitempty"`
	NeedsReReview         bool         `json:"needs_re_review,omitempty"`
	CreatedDecision       bool         `json:"created_decision"`
	CreatedResult         bool         `json:"created_result"`
	Revision              uint64       `json:"revision"`
	CreatedAt             time.Time    `json:"created_at"`
	UpdatedAt             time.Time    `json:"updated_at"`
	AuditTrail            []AuditEntry `json:"audit_trail,omitempty"`
}

// -------------------------------------------------------------------------
// Durable Atomic InvestigateCaseStore (InMemory + File)
// -------------------------------------------------------------------------

type investigateStoreSnapshot struct {
	SchemaVersion int                   `json:"schema_version"`
	Cases         []CaseRecord          `json:"cases"`
	SavedViews    []SavedViewRecord     `json:"saved_views"`
	Hypotheses    []HypothesisRecord    `json:"hypotheses"`
	Entities      []EntityRefRecord     `json:"entities"`
	ObjectLinks   []ObjectLinkRecord    `json:"object_links"`
	MergeProps    []EntityMergeProposal `json:"merge_proposals"`
	Artifacts     []ArtifactRecord      `json:"artifacts"`
	Evidence      []EvidenceRecord      `json:"evidence"`
	Findings      []FindingRecord       `json:"findings"`
	Notifications []FindingNotification `json:"notifications"`
}

type scopedKey struct {
	tenant string
	id     string
}

type InvestigateCaseStore struct {
	mu            sync.RWMutex
	path          string
	cases         map[scopedKey]CaseRecord
	savedViews    map[scopedKey]SavedViewRecord
	hypotheses    map[scopedKey]HypothesisRecord
	entities      map[scopedKey]EntityRefRecord
	objectLinks   map[scopedKey]ObjectLinkRecord
	mergeProps    map[scopedKey]EntityMergeProposal
	artifacts     map[scopedKey]ArtifactRecord
	evidence      map[scopedKey]EvidenceRecord
	findings      map[scopedKey]FindingRecord
	notifications []FindingNotification
}

func NewInMemoryInvestigateCaseStore() *InvestigateCaseStore {
	return newEmptyInvestigateStore("")
}

func newEmptyInvestigateStore(path string) *InvestigateCaseStore {
	return &InvestigateCaseStore{
		path:        path,
		cases:       make(map[scopedKey]CaseRecord),
		savedViews:  make(map[scopedKey]SavedViewRecord),
		hypotheses:  make(map[scopedKey]HypothesisRecord),
		entities:    make(map[scopedKey]EntityRefRecord),
		objectLinks: make(map[scopedKey]ObjectLinkRecord),
		mergeProps:  make(map[scopedKey]EntityMergeProposal),
		artifacts:   make(map[scopedKey]ArtifactRecord),
		evidence:    make(map[scopedKey]EvidenceRecord),
		findings:    make(map[scopedKey]FindingRecord),
	}
}

func NewFileInvestigateCaseStore(path string) (*InvestigateCaseStore, error) {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" || !filepath.IsAbs(cleaned) {
		return nil, fmt.Errorf("%w: absolute path required", ErrStoreInvalid)
	}
	s := newEmptyInvestigateStore(cleaned)
	raw, exists, err := readBoundedRegularSnapshot(cleaned, maxCaseStoreBytes)
	if err != nil {
		return nil, err
	}
	if !exists {
		return s, nil
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, fmt.Errorf("%w: empty or truncated snapshot file", ErrStoreInvalid)
	}
	var snap investigateStoreSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return nil, fmt.Errorf("%w: decode snapshot: %v", ErrStoreInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: trailing snapshot data", ErrStoreInvalid)
	}
	if snap.SchemaVersion != 1 {
		return nil, fmt.Errorf("%w: unsupported schema version %d", ErrStoreInvalid, snap.SchemaVersion)
	}
	for _, c := range snap.Cases {
		k := scopedKey{c.TenantRef, c.CaseID}
		if !validStrictID(c.TenantRef) || !validStrictID(c.EnvironmentRef) || !validStrictID(c.CaseID) || !c.State.IsValid() || c.Revision == 0 {
			return nil, fmt.Errorf("%w: invalid case record", ErrStoreInvalid)
		}
		for _, hl := range c.HuntLinks {
			for _, ref := range hl.SelectedReferences {
				if !validStrictID(ref.Kind) || !validStrictID(ref.ID) {
					return nil, fmt.Errorf("%w: invalid promoted hunt reference", ErrStoreInvalid)
				}
			}
		}
		if _, dup := s.cases[k]; dup {
			return nil, fmt.Errorf("%w: duplicate case record", ErrStoreInvalid)
		}
		s.cases[k] = cloneCaseRecord(c)
	}
	for _, v := range snap.SavedViews {
		k := scopedKey{v.TenantRef, v.ViewID}
		if !validStrictID(v.TenantRef) || !validStrictID(v.EnvironmentRef) || !validStrictID(v.ViewID) || !validStrictID(v.Version) || v.Revision == 0 {
			return nil, fmt.Errorf("%w: invalid saved view record", ErrStoreInvalid)
		}
		if _, dup := s.savedViews[k]; dup {
			return nil, fmt.Errorf("%w: duplicate saved view record", ErrStoreInvalid)
		}
		s.savedViews[k] = cloneSavedViewRecord(v)
	}
	for _, h := range snap.Hypotheses {
		k := scopedKey{h.TenantRef, h.HypothesisID}
		if !validStrictID(h.TenantRef) || !validStrictID(h.EnvironmentRef) || !validStrictID(h.CaseID) || !validStrictID(h.HypothesisID) || !h.State.IsValid() || h.Revision == 0 || h.AutoConfirmedFinding || h.CreatedDecision {
			return nil, fmt.Errorf("%w: invalid hypothesis record", ErrStoreInvalid)
		}
		if _, dup := s.hypotheses[k]; dup {
			return nil, fmt.Errorf("%w: duplicate hypothesis record", ErrStoreInvalid)
		}
		s.hypotheses[k] = cloneHypothesisRecord(h)
	}
	for _, e := range snap.Entities {
		k := scopedKey{e.TenantRef, e.EntityID}
		if !validStrictID(e.TenantRef) || !validStrictID(e.EnvironmentRef) || !validStrictID(e.CaseID) || !validStrictID(e.EntityID) || !e.State.IsValid() || e.Revision == 0 {
			return nil, fmt.Errorf("%w: invalid entity record", ErrStoreInvalid)
		}
		if _, dup := s.entities[k]; dup {
			return nil, fmt.Errorf("%w: duplicate entity record", ErrStoreInvalid)
		}
		s.entities[k] = cloneEntityRecord(e)
	}
	for _, l := range snap.ObjectLinks {
		k := scopedKey{l.TenantRef, l.LinkID}
		if !validStrictID(l.TenantRef) || !validStrictID(l.EnvironmentRef) || !validStrictID(l.CaseID) || !validStrictID(l.LinkID) {
			return nil, fmt.Errorf("%w: invalid object link record", ErrStoreInvalid)
		}
		if _, dup := s.objectLinks[k]; dup {
			return nil, fmt.Errorf("%w: duplicate object link record", ErrStoreInvalid)
		}
		s.objectLinks[k] = l
	}
	for _, m := range snap.MergeProps {
		k := scopedKey{m.TenantRef, m.ProposalID}
		if !validStrictID(m.TenantRef) || !validStrictID(m.EnvironmentRef) || !validStrictID(m.CaseID) || !validStrictID(m.ProposalID) || !m.SilentMergeDenied {
			return nil, fmt.Errorf("%w: invalid merge proposal", ErrStoreInvalid)
		}
		if _, dup := s.mergeProps[k]; dup {
			return nil, fmt.Errorf("%w: duplicate merge proposal", ErrStoreInvalid)
		}
		s.mergeProps[k] = cloneMergeProposal(m)
	}
	for _, a := range snap.Artifacts {
		k := scopedKey{a.TenantRef, a.ArtifactID}
		if !validStrictID(a.TenantRef) || !validStrictID(a.EnvironmentRef) || !validStrictID(a.CaseID) || !validStrictID(a.ArtifactID) || !a.State.IsValid() || a.Revision == 0 || a.IsEvidence || a.IsAttachment {
			return nil, fmt.Errorf("%w: invalid artifact record", ErrStoreInvalid)
		}
		if _, dup := s.artifacts[k]; dup {
			return nil, fmt.Errorf("%w: duplicate artifact record", ErrStoreInvalid)
		}
		s.artifacts[k] = cloneArtifactRecord(a)
	}
	for _, ev := range snap.Evidence {
		k := scopedKey{ev.TenantRef, ev.EvidenceID}
		if !validStrictID(ev.TenantRef) || !validStrictID(ev.EnvironmentRef) || !validStrictID(ev.CaseID) || !validStrictID(ev.EvidenceID) || !ev.State.IsValid() || !ev.QualificationState.IsValid() || ev.Revision == 0 {
			return nil, fmt.Errorf("%w: invalid evidence record", ErrStoreInvalid)
		}
		if _, dup := s.evidence[k]; dup {
			return nil, fmt.Errorf("%w: duplicate evidence record", ErrStoreInvalid)
		}
		s.evidence[k] = cloneEvidenceRecord(ev)
	}
	for _, f := range snap.Findings {
		k := scopedKey{f.TenantRef, f.FindingID}
		if !validStrictID(f.TenantRef) || !validStrictID(f.EnvironmentRef) || !validStrictID(f.CaseID) || !validStrictID(f.FindingID) || !f.State.IsValid() || f.Revision == 0 || f.CreatedDecision || f.CreatedResult {
			return nil, fmt.Errorf("%w: invalid finding record", ErrStoreInvalid)
		}
		if _, dup := s.findings[k]; dup {
			return nil, fmt.Errorf("%w: duplicate finding record", ErrStoreInvalid)
		}
		s.findings[k] = cloneFindingRecord(f)
	}
	for _, n := range snap.Notifications {
		if !validStrictID(n.TenantRef) || !validStrictID(n.EnvironmentRef) || !validStrictID(n.FindingID) || !validStrictID(n.NotificationID) {
			return nil, fmt.Errorf("%w: invalid finding notification", ErrStoreInvalid)
		}
		s.notifications = append(s.notifications, n)
	}
	return s, nil
}

func (s *InvestigateCaseStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	snap := investigateStoreSnapshot{
		SchemaVersion: 1,
		Cases:         make([]CaseRecord, 0, len(s.cases)),
		SavedViews:    make([]SavedViewRecord, 0, len(s.savedViews)),
		Hypotheses:    make([]HypothesisRecord, 0, len(s.hypotheses)),
		Entities:      make([]EntityRefRecord, 0, len(s.entities)),
		ObjectLinks:   make([]ObjectLinkRecord, 0, len(s.objectLinks)),
		MergeProps:    make([]EntityMergeProposal, 0, len(s.mergeProps)),
		Artifacts:     make([]ArtifactRecord, 0, len(s.artifacts)),
		Evidence:      make([]EvidenceRecord, 0, len(s.evidence)),
		Findings:      make([]FindingRecord, 0, len(s.findings)),
		Notifications: append([]FindingNotification(nil), s.notifications...),
	}
	for _, v := range s.cases {
		snap.Cases = append(snap.Cases, cloneCaseRecord(v))
	}
	sort.Slice(snap.Cases, func(i, j int) bool { return snap.Cases[i].CaseID < snap.Cases[j].CaseID })
	for _, v := range s.savedViews {
		snap.SavedViews = append(snap.SavedViews, cloneSavedViewRecord(v))
	}
	sort.Slice(snap.SavedViews, func(i, j int) bool { return snap.SavedViews[i].ViewID < snap.SavedViews[j].ViewID })
	for _, v := range s.hypotheses {
		snap.Hypotheses = append(snap.Hypotheses, cloneHypothesisRecord(v))
	}
	sort.Slice(snap.Hypotheses, func(i, j int) bool { return snap.Hypotheses[i].HypothesisID < snap.Hypotheses[j].HypothesisID })
	for _, v := range s.entities {
		snap.Entities = append(snap.Entities, cloneEntityRecord(v))
	}
	sort.Slice(snap.Entities, func(i, j int) bool { return snap.Entities[i].EntityID < snap.Entities[j].EntityID })
	for _, v := range s.objectLinks {
		snap.ObjectLinks = append(snap.ObjectLinks, v)
	}
	sort.Slice(snap.ObjectLinks, func(i, j int) bool { return snap.ObjectLinks[i].LinkID < snap.ObjectLinks[j].LinkID })
	for _, v := range s.mergeProps {
		snap.MergeProps = append(snap.MergeProps, cloneMergeProposal(v))
	}
	sort.Slice(snap.MergeProps, func(i, j int) bool { return snap.MergeProps[i].ProposalID < snap.MergeProps[j].ProposalID })
	for _, v := range s.artifacts {
		snap.Artifacts = append(snap.Artifacts, cloneArtifactRecord(v))
	}
	sort.Slice(snap.Artifacts, func(i, j int) bool { return snap.Artifacts[i].ArtifactID < snap.Artifacts[j].ArtifactID })
	for _, v := range s.evidence {
		snap.Evidence = append(snap.Evidence, cloneEvidenceRecord(v))
	}
	sort.Slice(snap.Evidence, func(i, j int) bool { return snap.Evidence[i].EvidenceID < snap.Evidence[j].EvidenceID })
	for _, v := range s.findings {
		snap.Findings = append(snap.Findings, cloneFindingRecord(v))
	}
	sort.Slice(snap.Findings, func(i, j int) bool { return snap.Findings[i].FindingID < snap.Findings[j].FindingID })

	return writeBoundedRegularSnapshot(s.path, ".cmdr-investigate-*.tmp", snap, maxCaseStoreBytes)
}

func (s *InvestigateCaseStore) GetCase(tenantRef, caseID string) (CaseRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.cases[scopedKey{tenantRef, caseID}]
	if !ok {
		return CaseRecord{}, false
	}
	return cloneCaseRecord(c), true
}

func (s *InvestigateCaseStore) ListCases(tenantRef, envRef string) []CaseRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]CaseRecord, 0)
	for _, c := range s.cases {
		if c.TenantRef == tenantRef && (envRef == "" || c.EnvironmentRef == envRef) {
			out = append(out, cloneCaseRecord(c))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CaseID < out[j].CaseID })
	return out
}

func (s *InvestigateCaseStore) ListFindingsForCase(tenantRef, caseID string) []FindingRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]FindingRecord, 0)
	for _, f := range s.findings {
		if f.TenantRef == tenantRef && f.CaseID == caseID {
			out = append(out, cloneFindingRecord(f))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FindingID < out[j].FindingID })
	return out
}

func (s *InvestigateCaseStore) GetArtifact(tenantRef, artifactID string) (ArtifactRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a, ok := s.artifacts[scopedKey{tenantRef, artifactID}]
	if !ok {
		return ArtifactRecord{}, false
	}
	return cloneArtifactRecord(a), true
}

func (s *InvestigateCaseStore) GetEvidence(tenantRef, evidenceID string) (EvidenceRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.evidence[scopedKey{tenantRef, evidenceID}]
	if !ok {
		return EvidenceRecord{}, false
	}
	return cloneEvidenceRecord(e), true
}

func (s *InvestigateCaseStore) GetHypothesis(tenantRef, hypothesisID string) (HypothesisRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h, ok := s.hypotheses[scopedKey{tenantRef, hypothesisID}]
	if !ok {
		return HypothesisRecord{}, false
	}
	return cloneHypothesisRecord(h), true
}

func (s *InvestigateCaseStore) GetFinding(tenantRef, findingID string) (FindingRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f, ok := s.findings[scopedKey{tenantRef, findingID}]
	if !ok {
		return FindingRecord{}, false
	}
	return cloneFindingRecord(f), true
}

func (s *InvestigateCaseStore) requireOpenCaseLocked(tenantRef, envRef, caseID string) (CaseRecord, error) {
	c, ok := s.cases[scopedKey{tenantRef, caseID}]
	if !ok || c.EnvironmentRef != envRef {
		return CaseRecord{}, ErrNotFound
	}
	if c.State == CaseClosed {
		return CaseRecord{}, fmt.Errorf("%w: closed Case cannot be mutated without reopening", ErrForbiddenInvariant)
	}
	return c, nil
}

func (s *InvestigateCaseStore) NotificationsForFinding(tenantRef, envRef, findingID string) []FindingNotification {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]FindingNotification, 0)
	for _, n := range s.notifications {
		if n.TenantRef == tenantRef && n.EnvironmentRef == envRef && n.FindingID == findingID {
			out = append(out, n)
		}
	}
	return out
}

func cloneCaseRecord(c CaseRecord) CaseRecord {
	cp := c
	cp.ContributorRefs = append([]string(nil), c.ContributorRefs...)
	cp.LinkedIncidentIDs = append([]string(nil), c.LinkedIncidentIDs...)
	cp.EventLinks = append([]CaseEventLink(nil), c.EventLinks...)
	cp.HuntLinks = make([]HuntProvenanceLink, len(c.HuntLinks))
	for i, hl := range c.HuntLinks {
		hl.SelectedReferences = append([]PromotedHuntReference(nil), hl.SelectedReferences...)
		hl.Limitations = append([]string(nil), hl.Limitations...)
		cp.HuntLinks[i] = hl
	}
	cp.AuditTrail = append([]AuditEntry(nil), c.AuditTrail...)
	return cp
}

func cloneSavedViewRecord(v SavedViewRecord) SavedViewRecord {
	cp := v
	cp.SharedWith = append([]string(nil), v.SharedWith...)
	cp.Fields = append([]SavedViewField(nil), v.Fields...)
	cp.Filters = cloneSavedViewFilters(v.Filters)
	cp.Sort = append([]SavedViewSort(nil), v.Sort...)
	cp.AuditTrail = append([]AuditEntry(nil), v.AuditTrail...)
	return cp
}

func cloneHypothesisRecord(h HypothesisRecord) HypothesisRecord {
	cp := h
	cp.ToolCallRefs = append([]string(nil), h.ToolCallRefs...)
	cp.EvidenceLinks = append([]HypothesisEvidenceLink(nil), h.EvidenceLinks...)
	cp.AuditTrail = append([]AuditEntry(nil), h.AuditTrail...)
	return cp
}

func cloneEntityRecord(e EntityRefRecord) EntityRefRecord {
	cp := e
	cp.AuditTrail = append([]AuditEntry(nil), e.AuditTrail...)
	return cp
}

func cloneMergeProposal(m EntityMergeProposal) EntityMergeProposal {
	cp := m
	cp.AuditTrail = append([]AuditEntry(nil), m.AuditTrail...)
	return cp
}

func cloneArtifactRecord(a ArtifactRecord) ArtifactRecord {
	cp := a
	cp.AuditTrail = append([]AuditEntry(nil), a.AuditTrail...)
	return cp
}

func cloneEvidenceRecord(e EvidenceRecord) EvidenceRecord {
	cp := e
	cp.Assessments = append([]EvidenceQualification(nil), e.Assessments...)
	cp.Contests = append([]EvidenceContest(nil), e.Contests...)
	cp.AuditTrail = append([]AuditEntry(nil), e.AuditTrail...)
	return cp
}

func cloneFindingRecord(f FindingRecord) FindingRecord {
	cp := f
	cp.SupportingEvidenceIDs = append([]string(nil), f.SupportingEvidenceIDs...)
	cp.ContradictingIDs = append([]string(nil), f.ContradictingIDs...)
	cp.HypothesisIDs = append([]string(nil), f.HypothesisIDs...)
	cp.AuditTrail = append([]AuditEntry(nil), f.AuditTrail...)
	return cp
}

func readBoundedRegularSnapshot(path string, maxBytes int) ([]byte, bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: stat: %v", ErrStoreInvalid, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: snapshot must be a regular file", ErrStoreInvalid)
	}
	f, err := os.Open(path) // #nosec G304 -- validated absolute regular-file snapshot path checked via Lstat + SameFile.
	if err != nil {
		return nil, false, fmt.Errorf("%w: open: %v", ErrStoreInvalid, err)
	}
	defer f.Close()
	fInfo, err := f.Stat()
	if err != nil || !fInfo.Mode().IsRegular() || !os.SameFile(info, fInfo) {
		return nil, false, fmt.Errorf("%w: snapshot file identity mismatch", ErrStoreInvalid)
	}
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, false, fmt.Errorf("%w: read: %v", ErrStoreInvalid, err)
	}
	if len(raw) > maxBytes {
		return nil, false, fmt.Errorf("%w: snapshot exceeds limit", ErrStoreInvalid)
	}
	return raw, true, nil
}

func writeBoundedRegularSnapshot(path, tmpPattern string, v any, maxBytes int) error {
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("%w: target is not a regular file", ErrStoreInvalid)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	payload := append(raw, '\n')
	if len(payload) > maxBytes {
		return fmt.Errorf("%w: snapshot exceeds size limit", ErrStoreInvalid)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, tmpPattern)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return err
	}
	return nil
}
