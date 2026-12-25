package casequeue

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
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
	PermSearchExecute           = "perm.investigate.search.execute"
	PermTimelineEntryRead       = "perm.shared-capabilities.timeline-entry.read"
	PermSharedReportExport      = "perm.shared.report.export"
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
	Teams                  []string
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
	ContentDigest  string            `json:"content_digest,omitempty"`
	Revoked        bool              `json:"revoked,omitempty"`
	Fields         []SavedViewField  `json:"fields"`
	Filters        []SavedViewFilter `json:"filters,omitempty"`
	Sort           []SavedViewSort   `json:"sort,omitempty"`
	Revision       uint64            `json:"revision"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	AuditTrail     []AuditEntry      `json:"audit_trail,omitempty"`
}

// ComputeSavedViewDigest computes the deterministic SHA-256 digest of a Saved View version's
// immutable functional definition (R-12).
func ComputeSavedViewDigest(v SavedViewRecord) string {
	payload := struct {
		ViewID         string            `json:"view_id"`
		TenantRef      string            `json:"tenant_ref"`
		EnvironmentRef string            `json:"environment_ref"`
		Version        string            `json:"version"`
		Fields         []SavedViewField  `json:"fields"`
		Filters        []SavedViewFilter `json:"filters,omitempty"`
		Sort           []SavedViewSort   `json:"sort,omitempty"`
	}{
		ViewID:         v.ViewID,
		TenantRef:      v.TenantRef,
		EnvironmentRef: v.EnvironmentRef,
		Version:        v.Version,
		Fields:         v.Fields,
		Filters:        v.Filters,
		Sort:           v.Sort,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ConsumedHandoffRecord durably records an accepted cross-capability handoff for replay and
// idempotency enforcement across process restarts (INV-C03).
type ConsumedHandoffRecord struct {
	HandoffKind    string    `json:"handoff_kind"` // "hunt-promotion", "search-link", "inspection-link", "artifact-proposal", "evidence-candidate"
	HandoffID      string    `json:"handoff_id"`
	TenantRef      string    `json:"tenant_ref"`
	EnvironmentRef string    `json:"environment_ref"`
	TargetCaseID   string    `json:"target_case_id"`
	ResultObjectID string    `json:"result_object_id"`
	PayloadDigest  string    `json:"payload_digest,omitempty"`
	ConsumedBy     string    `json:"consumed_by"`
	ConsumedAt     time.Time `json:"consumed_at"`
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
	EntityID       string             `json:"entity_id"`
	CaseID         string             `json:"case_id"`
	TenantRef      string             `json:"tenant_ref"`
	EnvironmentRef string             `json:"environment_ref"`
	EntityType     string             `json:"entity_type"`
	Value          string             `json:"value"`
	State          EntityState        `json:"state"`
	ConflictNote   string             `json:"conflict_note,omitempty"`
	MergedIntoID   string             `json:"merged_into_id,omitempty"`
	Aliases        []string           `json:"aliases,omitempty"`
	Annotations    []EntityAnnotation `json:"annotations,omitempty"`
	Revision       uint64             `json:"revision"`
	CreatedAt      time.Time          `json:"created_at"`
	UpdatedAt      time.Time          `json:"updated_at"`
	AuditTrail     []AuditEntry       `json:"audit_trail,omitempty"`
}

type EntityAnnotation struct {
	AnnotationID  string    `json:"annotation_id"`
	Version       int       `json:"version"`
	Body          string    `json:"body"`
	Aliases       []string  `json:"aliases,omitempty"`
	AuthorRef     string    `json:"author_ref"`
	CreatedAt     time.Time `json:"created_at"`
	CorrelationID string    `json:"correlation_id,omitempty"`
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
	Disposition string    `json:"disposition,omitempty"`
	ResolvedBy  string    `json:"resolved_by,omitempty"`
	Resolution  string    `json:"resolution,omitempty"`
	ResolvedAt  time.Time `json:"resolved_at,omitempty"`
}

type CustodyEvent struct {
	EventID         string    `json:"event_id"`
	Timestamp       time.Time `json:"timestamp"`
	ActorRef        string    `json:"actor_ref"`
	Action          string    `json:"action"`
	SourceKind      string    `json:"source_kind,omitempty"`
	SourceID        string    `json:"source_id,omitempty"`
	ContentDigest   string    `json:"content_digest,omitempty"`
	PriorEvidenceID string    `json:"prior_evidence_id,omitempty"`
	Rationale       string    `json:"rationale,omitempty"`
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
	ContentDigest      string                  `json:"content_digest,omitempty"`
	Transformations    []string                `json:"transformations,omitempty"`
	CustodyChain       []CustodyEvent          `json:"custody_chain,omitempty"`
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
	WithdrawReason        string       `json:"withdraw_reason,omitempty"`
	WithdrawnBy           string       `json:"withdrawn_by,omitempty"`
	WithdrawnAt           *time.Time   `json:"withdrawn_at,omitempty"`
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
	SchemaVersion     int                     `json:"schema_version"`
	Cases             []CaseRecord            `json:"cases"`
	SavedViews        []SavedViewRecord       `json:"saved_views"`
	SavedViewVersions []SavedViewRecord       `json:"saved_view_versions,omitempty"`
	Hypotheses        []HypothesisRecord      `json:"hypotheses"`
	Entities          []EntityRefRecord       `json:"entities"`
	ObjectLinks       []ObjectLinkRecord      `json:"object_links"`
	MergeProps        []EntityMergeProposal   `json:"merge_proposals"`
	Artifacts         []ArtifactRecord        `json:"artifacts"`
	Evidence          []EvidenceRecord        `json:"evidence"`
	Findings          []FindingRecord         `json:"findings"`
	Notifications     []FindingNotification   `json:"notifications"`
	ConsumedHandoffs  []ConsumedHandoffRecord `json:"consumed_handoffs,omitempty"`
}

type scopedKey struct {
	tenant string
	id     string
}

type savedViewVerKey struct {
	tenant  string
	viewID  string
	version string
}

type consumedHandoffKey struct {
	tenant    string
	kind      string
	handoffID string
}

type InvestigateCaseStore struct {
	mu                sync.RWMutex
	path              string
	cases             map[scopedKey]CaseRecord
	savedViews        map[scopedKey]SavedViewRecord
	savedViewVersions map[savedViewVerKey]SavedViewRecord
	hypotheses        map[scopedKey]HypothesisRecord
	entities          map[scopedKey]EntityRefRecord
	objectLinks       map[scopedKey]ObjectLinkRecord
	mergeProps        map[scopedKey]EntityMergeProposal
	artifacts         map[scopedKey]ArtifactRecord
	evidence          map[scopedKey]EvidenceRecord
	findings          map[scopedKey]FindingRecord
	notifications     []FindingNotification
	consumedHandoffs  map[consumedHandoffKey]ConsumedHandoffRecord
}

func NewInMemoryInvestigateCaseStore() *InvestigateCaseStore {
	return newEmptyInvestigateStore("")
}

func newEmptyInvestigateStore(path string) *InvestigateCaseStore {
	return &InvestigateCaseStore{
		path:              path,
		cases:             make(map[scopedKey]CaseRecord),
		savedViews:        make(map[scopedKey]SavedViewRecord),
		savedViewVersions: make(map[savedViewVerKey]SavedViewRecord),
		hypotheses:        make(map[scopedKey]HypothesisRecord),
		entities:          make(map[scopedKey]EntityRefRecord),
		objectLinks:       make(map[scopedKey]ObjectLinkRecord),
		mergeProps:        make(map[scopedKey]EntityMergeProposal),
		artifacts:         make(map[scopedKey]ArtifactRecord),
		evidence:          make(map[scopedKey]EvidenceRecord),
		findings:          make(map[scopedKey]FindingRecord),
		consumedHandoffs:  make(map[consumedHandoffKey]ConsumedHandoffRecord),
	}
}

func NewFileInvestigateCaseStore(path string) (*InvestigateCaseStore, error) {
	cleaned := filepath.Clean(strings.TrimSpace(path))
	if cleaned == "" || !filepath.IsAbs(cleaned) {
		return nil, fmt.Errorf("%w: absolute path required", ErrStoreInvalid)
	}
	s := newEmptyInvestigateStore(cleaned)
	if _, statErr := os.Lstat(filepath.Dir(cleaned)); statErr == nil {
		unlock, err := acquireCaseStoreFileLock(context.Background(), cleaned)
		if err != nil {
			return nil, fmt.Errorf("%w: acquire lock: %v", ErrStoreInvalid, err)
		}
		defer unlock()
		if err := s.reloadLocked(); err != nil {
			return nil, err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: stat dir: %v", ErrStoreInvalid, statErr)
	}
	return s, nil
}

func (s *InvestigateCaseStore) reloadLocked() error {
	if s.path == "" {
		return nil
	}
	raw, exists, err := readBoundedRegularSnapshot(s.path, maxCaseStoreBytes)
	if err != nil {
		return err
	}
	if !exists {
		s.cases = make(map[scopedKey]CaseRecord)
		s.savedViews = make(map[scopedKey]SavedViewRecord)
		s.savedViewVersions = make(map[savedViewVerKey]SavedViewRecord)
		s.hypotheses = make(map[scopedKey]HypothesisRecord)
		s.entities = make(map[scopedKey]EntityRefRecord)
		s.objectLinks = make(map[scopedKey]ObjectLinkRecord)
		s.mergeProps = make(map[scopedKey]EntityMergeProposal)
		s.artifacts = make(map[scopedKey]ArtifactRecord)
		s.evidence = make(map[scopedKey]EvidenceRecord)
		s.findings = make(map[scopedKey]FindingRecord)
		s.notifications = nil
		s.consumedHandoffs = make(map[consumedHandoffKey]ConsumedHandoffRecord)
		return nil
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return fmt.Errorf("%w: empty or truncated snapshot file", ErrStoreInvalid)
	}
	var snap investigateStoreSnapshot
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&snap); err != nil {
		return fmt.Errorf("%w: decode snapshot: %v", ErrStoreInvalid, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing snapshot data", ErrStoreInvalid)
	}
	if snap.SchemaVersion != 1 {
		return fmt.Errorf("%w: unsupported schema version %d", ErrStoreInvalid, snap.SchemaVersion)
	}
	loadedCases := make(map[scopedKey]CaseRecord, len(snap.Cases))
	loadedViews := make(map[scopedKey]SavedViewRecord, len(snap.SavedViews))
	loadedViewVersions := make(map[savedViewVerKey]SavedViewRecord, len(snap.SavedViewVersions)+len(snap.SavedViews))
	loadedHyps := make(map[scopedKey]HypothesisRecord, len(snap.Hypotheses))
	loadedEnts := make(map[scopedKey]EntityRefRecord, len(snap.Entities))
	loadedLinks := make(map[scopedKey]ObjectLinkRecord, len(snap.ObjectLinks))
	loadedMerges := make(map[scopedKey]EntityMergeProposal, len(snap.MergeProps))
	loadedArts := make(map[scopedKey]ArtifactRecord, len(snap.Artifacts))
	loadedEvs := make(map[scopedKey]EvidenceRecord, len(snap.Evidence))
	loadedFinds := make(map[scopedKey]FindingRecord, len(snap.Findings))
	loadedNotifs := make([]FindingNotification, 0, len(snap.Notifications))
	loadedHandoffs := make(map[consumedHandoffKey]ConsumedHandoffRecord, len(snap.ConsumedHandoffs))

	for _, c := range snap.Cases {
		k := scopedKey{c.TenantRef, c.CaseID}
		if !validStrictID(c.TenantRef) || !validStrictID(c.EnvironmentRef) || !validStrictID(c.CaseID) || !c.State.IsValid() || c.Revision == 0 {
			return fmt.Errorf("%w: invalid case record", ErrStoreInvalid)
		}
		if !c.CreatedAt.IsZero() && !c.UpdatedAt.IsZero() && c.UpdatedAt.Before(c.CreatedAt) {
			return fmt.Errorf("%w: case updated_at precedes created_at", ErrStoreInvalid)
		}
		for _, hl := range c.HuntLinks {
			for _, ref := range hl.SelectedReferences {
				if !validStrictID(ref.Kind) || !validStrictID(ref.ID) {
					return fmt.Errorf("%w: invalid promoted hunt reference", ErrStoreInvalid)
				}
			}
		}
		if _, dup := loadedCases[k]; dup {
			return fmt.Errorf("%w: duplicate case record", ErrStoreInvalid)
		}
		loadedCases[k] = cloneCaseRecord(c)
	}
	for _, v := range snap.SavedViews {
		k := scopedKey{v.TenantRef, v.ViewID}
		if !validStrictID(v.TenantRef) || !validStrictID(v.EnvironmentRef) || !validStrictID(v.ViewID) || !validStrictID(v.Version) || v.Revision == 0 {
			return fmt.Errorf("%w: invalid saved view record", ErrStoreInvalid)
		}
		if v.ContentDigest != "" && v.ContentDigest != ComputeSavedViewDigest(v) {
			return fmt.Errorf("%w: saved view %s content_digest mismatch", ErrStoreInvalid, v.ViewID)
		}
		if _, dup := loadedViews[k]; dup {
			return fmt.Errorf("%w: duplicate saved view record", ErrStoreInvalid)
		}
		cp := cloneSavedViewRecord(v)
		loadedViews[k] = cp
		loadedViewVersions[savedViewVerKey{tenant: v.TenantRef, viewID: v.ViewID, version: v.Version}] = cp
	}
	seenViewVers := make(map[savedViewVerKey]bool, len(snap.SavedViewVersions))
	for _, vv := range snap.SavedViewVersions {
		if !validStrictID(vv.TenantRef) || !validStrictID(vv.EnvironmentRef) || !validStrictID(vv.ViewID) || !validStrictID(vv.Version) || vv.Revision == 0 {
			return fmt.Errorf("%w: invalid saved view version record", ErrStoreInvalid)
		}
		parent, hasParent := loadedViews[scopedKey{vv.TenantRef, vv.ViewID}]
		if !hasParent || parent.EnvironmentRef != vv.EnvironmentRef {
			return fmt.Errorf("%w: orphan saved view version %s@%s", ErrStoreInvalid, vv.ViewID, vv.Version)
		}
		if vv.ContentDigest != "" && vv.ContentDigest != ComputeSavedViewDigest(vv) {
			return fmt.Errorf("%w: saved view version %s@%s content_digest mismatch", ErrStoreInvalid, vv.ViewID, vv.Version)
		}
		if vv.Version == parent.Version && parent.ContentDigest != "" && vv.ContentDigest != parent.ContentDigest {
			return fmt.Errorf("%w: saved view latest version %s@%s digest disagrees with parent", ErrStoreInvalid, vv.ViewID, vv.Version)
		}
		vk := savedViewVerKey{tenant: vv.TenantRef, viewID: vv.ViewID, version: vv.Version}
		if seenViewVers[vk] {
			return fmt.Errorf("%w: duplicate saved view version %s@%s", ErrStoreInvalid, vv.ViewID, vv.Version)
		}
		seenViewVers[vk] = true
		loadedViewVersions[vk] = cloneSavedViewRecord(vv)
	}
	for _, h := range snap.Hypotheses {
		k := scopedKey{h.TenantRef, h.HypothesisID}
		if !validStrictID(h.TenantRef) || !validStrictID(h.EnvironmentRef) || !validStrictID(h.CaseID) || !validStrictID(h.HypothesisID) || !h.State.IsValid() || h.Revision == 0 || h.AutoConfirmedFinding || h.CreatedDecision {
			return fmt.Errorf("%w: invalid hypothesis record", ErrStoreInvalid)
		}
		parentCase, hasCase := loadedCases[scopedKey{h.TenantRef, h.CaseID}]
		if !hasCase || parentCase.EnvironmentRef != h.EnvironmentRef {
			return fmt.Errorf("%w: orphan hypothesis %s references missing or cross-env case %s", ErrStoreInvalid, h.HypothesisID, h.CaseID)
		}
		if _, dup := loadedHyps[k]; dup {
			return fmt.Errorf("%w: duplicate hypothesis record", ErrStoreInvalid)
		}
		loadedHyps[k] = cloneHypothesisRecord(h)
	}
	for _, e := range snap.Entities {
		k := scopedKey{e.TenantRef, e.EntityID}
		if !validStrictID(e.TenantRef) || !validStrictID(e.EnvironmentRef) || !validStrictID(e.CaseID) || !validStrictID(e.EntityID) || !e.State.IsValid() || e.Revision == 0 {
			return fmt.Errorf("%w: invalid entity record", ErrStoreInvalid)
		}
		parentCase, hasCase := loadedCases[scopedKey{e.TenantRef, e.CaseID}]
		if !hasCase || parentCase.EnvironmentRef != e.EnvironmentRef {
			return fmt.Errorf("%w: orphan entity %s references missing or cross-env case %s", ErrStoreInvalid, e.EntityID, e.CaseID)
		}
		if _, dup := loadedEnts[k]; dup {
			return fmt.Errorf("%w: duplicate entity record", ErrStoreInvalid)
		}
		if len(e.Aliases) > 32 {
			return fmt.Errorf("%w: entity %s exceeds max aliases", ErrStoreInvalid, e.EntityID)
		}
		seenAliases := make(map[string]bool, len(e.Aliases))
		for _, alias := range e.Aliases {
			if !validFreeText(alias, 128) || strings.ContainsAny(alias, "*%?\r\n\t") || !hasSubstantiveEntityIdentifier(alias) || seenAliases[alias] {
				return fmt.Errorf("%w: entity %s contains invalid or duplicate alias", ErrStoreInvalid, e.EntityID)
			}
			seenAliases[alias] = true
		}
		for idx, ann := range e.Annotations {
			if !validStrictID(ann.AnnotationID) || ann.Version != idx+1 || !validFreeText(ann.Body, 2000) ||
				!validStrictID(ann.AuthorRef) || ann.CreatedAt.IsZero() {
				return fmt.Errorf("%w: entity %s contains invalid annotation", ErrStoreInvalid, e.EntityID)
			}
			for _, alias := range ann.Aliases {
				if !validFreeText(alias, 128) || strings.ContainsAny(alias, "*%?\r\n\t") || !hasSubstantiveEntityIdentifier(alias) {
					return fmt.Errorf("%w: entity %s annotation contains invalid alias", ErrStoreInvalid, e.EntityID)
				}
			}
		}
		loadedEnts[k] = cloneEntityRecord(e)
	}
	for _, l := range snap.ObjectLinks {
		k := scopedKey{l.TenantRef, l.LinkID}
		if !validStrictID(l.TenantRef) || !validStrictID(l.EnvironmentRef) || !validStrictID(l.CaseID) || !validStrictID(l.LinkID) {
			return fmt.Errorf("%w: invalid object link record", ErrStoreInvalid)
		}
		parentCase, hasCase := loadedCases[scopedKey{l.TenantRef, l.CaseID}]
		if !hasCase || parentCase.EnvironmentRef != l.EnvironmentRef {
			return fmt.Errorf("%w: orphan object link %s references missing or cross-env case %s", ErrStoreInvalid, l.LinkID, l.CaseID)
		}
		if _, dup := loadedLinks[k]; dup {
			return fmt.Errorf("%w: duplicate object link record", ErrStoreInvalid)
		}
		loadedLinks[k] = l
	}
	for _, m := range snap.MergeProps {
		k := scopedKey{m.TenantRef, m.ProposalID}
		if !validStrictID(m.TenantRef) || !validStrictID(m.EnvironmentRef) || !validStrictID(m.CaseID) || !validStrictID(m.ProposalID) || !m.SilentMergeDenied {
			return fmt.Errorf("%w: invalid merge proposal", ErrStoreInvalid)
		}
		parentCase, hasCase := loadedCases[scopedKey{m.TenantRef, m.CaseID}]
		if !hasCase || parentCase.EnvironmentRef != m.EnvironmentRef {
			return fmt.Errorf("%w: orphan merge proposal %s references missing case %s", ErrStoreInvalid, m.ProposalID, m.CaseID)
		}
		srcEnt, hasSrc := loadedEnts[scopedKey{m.TenantRef, m.SourceEntityID}]
		dstEnt, hasDst := loadedEnts[scopedKey{m.TenantRef, m.TargetEntityID}]
		if !hasSrc || !hasDst || m.SourceEntityID == m.TargetEntityID ||
			srcEnt.CaseID != m.CaseID || srcEnt.EnvironmentRef != m.EnvironmentRef ||
			dstEnt.CaseID != m.CaseID || dstEnt.EnvironmentRef != m.EnvironmentRef {
			return fmt.Errorf("%w: merge proposal %s references invalid or missing entities", ErrStoreInvalid, m.ProposalID)
		}
		if _, dup := loadedMerges[k]; dup {
			return fmt.Errorf("%w: duplicate merge proposal", ErrStoreInvalid)
		}
		loadedMerges[k] = cloneMergeProposal(m)
	}
	for _, a := range snap.Artifacts {
		k := scopedKey{a.TenantRef, a.ArtifactID}
		if !validStrictID(a.TenantRef) || !validStrictID(a.EnvironmentRef) || !validStrictID(a.CaseID) || !validStrictID(a.ArtifactID) || !a.State.IsValid() || a.Revision == 0 || a.IsEvidence || a.IsAttachment {
			return fmt.Errorf("%w: invalid artifact record", ErrStoreInvalid)
		}
		parentCase, hasCase := loadedCases[scopedKey{a.TenantRef, a.CaseID}]
		if !hasCase || parentCase.EnvironmentRef != a.EnvironmentRef {
			return fmt.Errorf("%w: orphan artifact %s references missing case %s", ErrStoreInvalid, a.ArtifactID, a.CaseID)
		}
		if _, dup := loadedArts[k]; dup {
			return fmt.Errorf("%w: duplicate artifact record", ErrStoreInvalid)
		}
		loadedArts[k] = cloneArtifactRecord(a)
	}
	for _, ev := range snap.Evidence {
		k := scopedKey{ev.TenantRef, ev.EvidenceID}
		if !validStrictID(ev.TenantRef) || !validStrictID(ev.EnvironmentRef) || !validStrictID(ev.CaseID) || !validStrictID(ev.EvidenceID) || !ev.State.IsValid() || !ev.QualificationState.IsValid() || ev.Revision == 0 {
			return fmt.Errorf("%w: invalid evidence record", ErrStoreInvalid)
		}
		parentCase, hasCase := loadedCases[scopedKey{ev.TenantRef, ev.CaseID}]
		if !hasCase || parentCase.EnvironmentRef != ev.EnvironmentRef {
			return fmt.Errorf("%w: orphan evidence %s references missing case %s", ErrStoreInvalid, ev.EvidenceID, ev.CaseID)
		}
		if ev.SourceKind == "artifact" {
			art, hasArt := loadedArts[scopedKey{ev.TenantRef, ev.SourceID}]
			if !hasArt || art.CaseID != ev.CaseID || art.EnvironmentRef != ev.EnvironmentRef {
				return fmt.Errorf("%w: evidence %s references missing or mismatched backing artifact %s", ErrStoreInvalid, ev.EvidenceID, ev.SourceID)
			}
		}
		// INV-C10: Qualified Evidence MUST have provenance basis and at least one reviewer assessment!
		if ev.State == EvidenceQualified || ev.QualificationState == QualQualified || ev.QualificationState == QualReviewComplete {
			if strings.TrimSpace(ev.Origin) == "" || strings.TrimSpace(ev.AcquisitionMethod) == "" || len(ev.Assessments) == 0 {
				return fmt.Errorf("%w: qualified evidence %s lacks mandatory provenance or qualification assessment", ErrStoreInvalid, ev.EvidenceID)
			}
			hasValidAssessment := false
			for _, asmt := range ev.Assessments {
				if validStrictID(asmt.ReviewerRef) && strings.TrimSpace(asmt.Integrity.Rating) != "" && strings.TrimSpace(asmt.Relevance.Rating) != "" {
					hasValidAssessment = true
					break
				}
			}
			if !hasValidAssessment {
				return fmt.Errorf("%w: qualified evidence %s lacks valid reviewer assessment", ErrStoreInvalid, ev.EvidenceID)
			}
		}
		if _, dup := loadedEvs[k]; dup {
			return fmt.Errorf("%w: duplicate evidence record", ErrStoreInvalid)
		}
		if !validOptionalText(ev.ContentDigest, 200) {
			return fmt.Errorf("%w: evidence %s has invalid content_digest", ErrStoreInvalid, ev.EvidenceID)
		}
		for _, tr := range ev.Transformations {
			if !validFreeText(tr, 256) {
				return fmt.Errorf("%w: evidence %s has invalid transformation", ErrStoreInvalid, ev.EvidenceID)
			}
		}
		for _, ce := range ev.CustodyChain {
			if !validStrictID(ce.EventID) || ce.Timestamp.IsZero() || !validStrictID(ce.ActorRef) ||
				!validStrictID(ce.Action) || !validOptionalText(ce.ContentDigest, 200) || !validOptionalText(ce.Rationale, 1024) {
				return fmt.Errorf("%w: evidence %s has invalid custody_chain entry", ErrStoreInvalid, ev.EvidenceID)
			}
		}
		hasOpenContest := false
		for _, cnt := range ev.Contests {
			if cnt.Resolved {
				if !validStrictID(cnt.ResolvedBy) || cnt.ResolvedBy == cnt.ContestedBy ||
					!validFreeText(cnt.Resolution, 500) || cnt.ResolvedAt.IsZero() ||
					!ContestDisposition(cnt.Disposition).IsValid() ||
					(cnt.Disposition == string(ContestDismissed) && cnt.ResolvedBy == ev.AuthorRef) {
					return fmt.Errorf("%w: evidence %s resolved contest violates integrity/SoD", ErrStoreInvalid, ev.EvidenceID)
				}
			} else {
				hasOpenContest = true
				if cnt.ResolvedBy != "" || cnt.Disposition != "" || cnt.Resolution != "" || !cnt.ResolvedAt.IsZero() {
					return fmt.Errorf("%w: evidence %s unresolved contest contains resolution metadata", ErrStoreInvalid, ev.EvidenceID)
				}
			}
		}
		if hasOpenContest && (ev.State == EvidenceQualified || ev.QualificationState == QualQualified || ev.QualificationState == QualReviewComplete) {
			return fmt.Errorf("%w: evidence %s cannot be qualified while unresolved contests exist", ErrStoreInvalid, ev.EvidenceID)
		}
		loadedEvs[k] = cloneEvidenceRecord(ev)
	}
	// INV-C10: Verify relational links across Artifacts, Entities, Hypotheses, Evidence, Findings, and ObjectLinks (no orphans/cycles/broken supersession).
	for _, a := range loadedArts {
		seen := map[string]bool{a.ArtifactID: true}
		cur := a
		for cur.ParentArtifactID != "" {
			if seen[cur.ParentArtifactID] {
				return fmt.Errorf("%w: artifact parent cycle involving %s", ErrStoreInvalid, a.ArtifactID)
			}
			pa, ok := loadedArts[scopedKey{cur.TenantRef, cur.ParentArtifactID}]
			if !ok || pa.CaseID != a.CaseID || pa.EnvironmentRef != a.EnvironmentRef {
				return fmt.Errorf("%w: artifact %s references missing parent artifact %s", ErrStoreInvalid, cur.ArtifactID, cur.ParentArtifactID)
			}
			seen[pa.ArtifactID] = true
			cur = pa
		}
	}
	for _, e := range loadedEnts {
		seen := map[string]bool{e.EntityID: true}
		cur := e
		for cur.MergedIntoID != "" {
			if seen[cur.MergedIntoID] {
				return fmt.Errorf("%w: entity merge cycle involving %s", ErrStoreInvalid, e.EntityID)
			}
			te, ok := loadedEnts[scopedKey{cur.TenantRef, cur.MergedIntoID}]
			if !ok || te.CaseID != e.CaseID || te.EnvironmentRef != e.EnvironmentRef {
				return fmt.Errorf("%w: entity %s merged into missing target %s", ErrStoreInvalid, cur.EntityID, cur.MergedIntoID)
			}
			seen[te.EntityID] = true
			cur = te
		}
	}
	for _, h := range loadedHyps {
		for _, el := range h.EvidenceLinks {
			ev, ok := loadedEvs[scopedKey{h.TenantRef, el.EvidenceID}]
			if !ok || ev.CaseID != h.CaseID || ev.EnvironmentRef != h.EnvironmentRef {
				return fmt.Errorf("%w: hypothesis %s references missing evidence %s", ErrStoreInvalid, h.HypothesisID, el.EvidenceID)
			}
		}
		if h.SupersedesID != "" {
			pred, ok := loadedHyps[scopedKey{h.TenantRef, h.SupersedesID}]
			if !ok || h.SupersedesID == h.HypothesisID || pred.CaseID != h.CaseID || pred.EnvironmentRef != h.EnvironmentRef || pred.SupersededByID != h.HypothesisID {
				return fmt.Errorf("%w: inconsistent hypothesis supersession %s -> %s", ErrStoreInvalid, h.HypothesisID, h.SupersedesID)
			}
		}
		if h.SupersededByID != "" {
			succ, ok := loadedHyps[scopedKey{h.TenantRef, h.SupersededByID}]
			if !ok || h.SupersededByID == h.HypothesisID || succ.CaseID != h.CaseID || succ.EnvironmentRef != h.EnvironmentRef || succ.SupersedesID != h.HypothesisID {
				return fmt.Errorf("%w: inconsistent hypothesis superseded_by %s -> %s", ErrStoreInvalid, h.HypothesisID, h.SupersededByID)
			}
		}
		seen := map[string]bool{h.HypothesisID: true}
		cur := h
		for cur.SupersedesID != "" {
			if seen[cur.SupersedesID] {
				return fmt.Errorf("%w: hypothesis supersession cycle involving %s", ErrStoreInvalid, h.HypothesisID)
			}
			pred := loadedHyps[scopedKey{cur.TenantRef, cur.SupersedesID}]
			seen[pred.HypothesisID] = true
			cur = pred
		}
	}
	for _, ev := range loadedEvs {
		if ev.SupersedesID != "" {
			pred, ok := loadedEvs[scopedKey{ev.TenantRef, ev.SupersedesID}]
			if !ok || ev.SupersedesID == ev.EvidenceID || pred.CaseID != ev.CaseID || pred.EnvironmentRef != ev.EnvironmentRef || pred.SupersededByID != ev.EvidenceID {
				return fmt.Errorf("%w: inconsistent evidence supersession %s -> %s", ErrStoreInvalid, ev.EvidenceID, ev.SupersedesID)
			}
		}
		if ev.SupersededByID != "" {
			succ, ok := loadedEvs[scopedKey{ev.TenantRef, ev.SupersededByID}]
			if !ok || ev.SupersededByID == ev.EvidenceID || succ.CaseID != ev.CaseID || succ.EnvironmentRef != ev.EnvironmentRef || succ.SupersedesID != ev.EvidenceID {
				return fmt.Errorf("%w: inconsistent evidence superseded_by %s -> %s", ErrStoreInvalid, ev.EvidenceID, ev.SupersededByID)
			}
		}
		seen := map[string]bool{ev.EvidenceID: true}
		cur := ev
		for cur.SupersedesID != "" {
			if seen[cur.SupersedesID] {
				return fmt.Errorf("%w: evidence supersession cycle involving %s", ErrStoreInvalid, ev.EvidenceID)
			}
			pred := loadedEvs[scopedKey{cur.TenantRef, cur.SupersedesID}]
			seen[pred.EvidenceID] = true
			cur = pred
		}
	}
	for _, f := range snap.Findings {
		k := scopedKey{f.TenantRef, f.FindingID}
		if !validStrictID(f.TenantRef) || !validStrictID(f.EnvironmentRef) || !validStrictID(f.CaseID) || !validStrictID(f.FindingID) || !f.State.IsValid() || f.Revision == 0 || f.CreatedDecision || f.CreatedResult {
			return fmt.Errorf("%w: invalid finding record", ErrStoreInvalid)
		}
		parentCase, hasCase := loadedCases[scopedKey{f.TenantRef, f.CaseID}]
		if !hasCase || parentCase.EnvironmentRef != f.EnvironmentRef {
			return fmt.Errorf("%w: orphan finding %s references missing case %s", ErrStoreInvalid, f.FindingID, f.CaseID)
		}
		supportSet := make(map[string]bool, len(f.SupportingEvidenceIDs))
		qualifiedSupport := 0
		for _, evID := range f.SupportingEvidenceIDs {
			ev, ok := loadedEvs[scopedKey{f.TenantRef, evID}]
			if !ok || ev.CaseID != f.CaseID || ev.EnvironmentRef != f.EnvironmentRef {
				return fmt.Errorf("%w: finding %s references missing supporting evidence %s", ErrStoreInvalid, f.FindingID, evID)
			}
			supportSet[evID] = true
			if ev.State == EvidenceQualified && (ev.QualificationState == QualQualified || ev.QualificationState == QualReviewComplete) {
				qualifiedSupport++
			}
		}
		for _, evID := range f.ContradictingIDs {
			ev, ok := loadedEvs[scopedKey{f.TenantRef, evID}]
			if !ok || ev.CaseID != f.CaseID || ev.EnvironmentRef != f.EnvironmentRef {
				return fmt.Errorf("%w: finding %s references missing contradicting evidence %s", ErrStoreInvalid, f.FindingID, evID)
			}
			if supportSet[evID] {
				return fmt.Errorf("%w: finding %s lists evidence %s as both supporting and contradicting", ErrStoreInvalid, f.FindingID, evID)
			}
		}
		for _, hypID := range f.HypothesisIDs {
			hyp, ok := loadedHyps[scopedKey{f.TenantRef, hypID}]
			if !ok || hyp.CaseID != f.CaseID || hyp.EnvironmentRef != f.EnvironmentRef {
				return fmt.Errorf("%w: finding %s references missing hypothesis %s", ErrStoreInvalid, f.FindingID, hypID)
			}
		}
		// INV-C10: Confirmed Finding MUST have SoD reviewer, supporting evidence, and live qualified backing unless flagged NeedsReReview!
		if f.State == FindingConfirmed {
			if len(f.SupportingEvidenceIDs) == 0 || !validStrictID(f.ReviewerRef) ||
				f.ReviewerRef == f.AuthorRef || (f.AIProposed && f.ReviewerRef == f.AgentRef) {
				return fmt.Errorf("%w: confirmed finding %s violates reviewer SoD or backing invariant", ErrStoreInvalid, f.FindingID)
			}
			if !f.NeedsReReview && qualifiedSupport == 0 {
				return fmt.Errorf("%w: confirmed finding %s lacks qualified supporting evidence", ErrStoreInvalid, f.FindingID)
			}
		}
		if f.State == FindingWithdrawn || f.WithdrawnBy != "" || f.WithdrawReason != "" || f.WithdrawnAt != nil {
			if f.State != FindingWithdrawn || !validStrictID(f.WithdrawnBy) || !validFreeText(f.WithdrawReason, 500) ||
				f.WithdrawnAt == nil || f.WithdrawnAt.IsZero() || (f.AIProposed && f.WithdrawnBy == f.AgentRef) ||
				(f.ReviewerRef != "" && f.WithdrawnBy == f.AuthorRef) {
				return fmt.Errorf("%w: finding %s has inconsistent withdrawal metadata", ErrStoreInvalid, f.FindingID)
			}
		}
		if _, dup := loadedFinds[k]; dup {
			return fmt.Errorf("%w: duplicate finding record", ErrStoreInvalid)
		}
		loadedFinds[k] = cloneFindingRecord(f)
	}
	for _, f := range loadedFinds {
		if f.SupersedesID != "" {
			pred, ok := loadedFinds[scopedKey{f.TenantRef, f.SupersedesID}]
			if !ok || f.SupersedesID == f.FindingID || pred.CaseID != f.CaseID || pred.EnvironmentRef != f.EnvironmentRef || pred.SupersededByID != f.FindingID {
				return fmt.Errorf("%w: inconsistent finding supersession %s -> %s", ErrStoreInvalid, f.FindingID, f.SupersedesID)
			}
		}
		if f.SupersededByID != "" {
			succ, ok := loadedFinds[scopedKey{f.TenantRef, f.SupersededByID}]
			if !ok || f.SupersededByID == f.FindingID || succ.CaseID != f.CaseID || succ.EnvironmentRef != f.EnvironmentRef || succ.SupersedesID != f.FindingID {
				return fmt.Errorf("%w: inconsistent finding superseded_by %s -> %s", ErrStoreInvalid, f.FindingID, f.SupersededByID)
			}
		}
		seen := map[string]bool{f.FindingID: true}
		cur := f
		for cur.SupersedesID != "" {
			if seen[cur.SupersedesID] {
				return fmt.Errorf("%w: finding supersession cycle involving %s", ErrStoreInvalid, f.FindingID)
			}
			pred := loadedFinds[scopedKey{cur.TenantRef, cur.SupersedesID}]
			seen[pred.FindingID] = true
			cur = pred
		}
	}
	verifyLoadedEndpoint := func(tenantRef, envRef, caseID, kind, id string) bool {
		switch kind {
		case "case":
			return id == caseID
		case "entity":
			e, ok := loadedEnts[scopedKey{tenantRef, id}]
			return ok && e.EnvironmentRef == envRef && e.CaseID == caseID
		case "artifact":
			a, ok := loadedArts[scopedKey{tenantRef, id}]
			return ok && a.EnvironmentRef == envRef && a.CaseID == caseID
		case "evidence":
			ev, ok := loadedEvs[scopedKey{tenantRef, id}]
			return ok && ev.EnvironmentRef == envRef && ev.CaseID == caseID
		case "hypothesis":
			h, ok := loadedHyps[scopedKey{tenantRef, id}]
			return ok && h.EnvironmentRef == envRef && h.CaseID == caseID
		case "finding":
			f, ok := loadedFinds[scopedKey{tenantRef, id}]
			return ok && f.EnvironmentRef == envRef && f.CaseID == caseID
		default:
			return validStrictID(id)
		}
	}
	for _, l := range loadedLinks {
		if !validCanonicalObjectKind(l.FromKind) || !validCanonicalObjectKind(l.ToKind) ||
			!verifyLoadedEndpoint(l.TenantRef, l.EnvironmentRef, l.CaseID, l.FromKind, l.FromID) ||
			!verifyLoadedEndpoint(l.TenantRef, l.EnvironmentRef, l.CaseID, l.ToKind, l.ToID) {
			return fmt.Errorf("%w: object link %s references invalid or missing endpoint", ErrStoreInvalid, l.LinkID)
		}
	}
	for _, n := range snap.Notifications {
		if !validStrictID(n.TenantRef) || !validStrictID(n.EnvironmentRef) || !validStrictID(n.FindingID) || !validStrictID(n.NotificationID) {
			return fmt.Errorf("%w: invalid finding notification", ErrStoreInvalid)
		}
		f, hasFind := loadedFinds[scopedKey{n.TenantRef, n.FindingID}]
		if !hasFind || f.EnvironmentRef != n.EnvironmentRef {
			return fmt.Errorf("%w: orphan finding notification %s references missing finding %s", ErrStoreInvalid, n.NotificationID, n.FindingID)
		}
		loadedNotifs = append(loadedNotifs, n)
	}
	for _, ch := range snap.ConsumedHandoffs {
		if !validStrictID(ch.HandoffKind) || !validStrictID(ch.HandoffID) || !validStrictID(ch.TenantRef) ||
			!validStrictID(ch.EnvironmentRef) || !validStrictID(ch.TargetCaseID) || !validStrictID(ch.ConsumedBy) || ch.ConsumedAt.IsZero() {
			return fmt.Errorf("%w: invalid consumed handoff record", ErrStoreInvalid)
		}
		c, hasCase := loadedCases[scopedKey{ch.TenantRef, ch.TargetCaseID}]
		if !hasCase || c.EnvironmentRef != ch.EnvironmentRef {
			return fmt.Errorf("%w: orphan consumed handoff %s references missing case %s", ErrStoreInvalid, ch.HandoffID, ch.TargetCaseID)
		}
		hk := consumedHandoffKey{tenant: ch.TenantRef, kind: ch.HandoffKind, handoffID: ch.HandoffID}
		if _, dup := loadedHandoffs[hk]; dup {
			return fmt.Errorf("%w: duplicate consumed handoff %s:%s", ErrStoreInvalid, ch.HandoffKind, ch.HandoffID)
		}
		loadedHandoffs[hk] = ch
	}
	s.cases = loadedCases
	s.savedViews = loadedViews
	s.savedViewVersions = loadedViewVersions
	s.hypotheses = loadedHyps
	s.entities = loadedEnts
	s.objectLinks = loadedLinks
	s.mergeProps = loadedMerges
	s.artifacts = loadedArts
	s.evidence = loadedEvs
	s.findings = loadedFinds
	s.notifications = loadedNotifs
	s.consumedHandoffs = loadedHandoffs
	return nil
}

func (s *InvestigateCaseStore) lockAndReload(ctx context.Context) (func(), error) {
	s.mu.Lock()
	if s.path == "" {
		return func() { s.mu.Unlock() }, nil
	}
	unlockFile, err := acquireCaseStoreFileLock(ctx, s.path)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := s.reloadLocked(); err != nil {
		unlockFile()
		s.mu.Unlock()
		return nil, err
	}
	return func() {
		unlockFile()
		s.mu.Unlock()
	}, nil
}

func (s *InvestigateCaseStore) persistLocked() error {
	if s.path == "" {
		return nil
	}
	snap := investigateStoreSnapshot{
		SchemaVersion:     1,
		Cases:             make([]CaseRecord, 0, len(s.cases)),
		SavedViews:        make([]SavedViewRecord, 0, len(s.savedViews)),
		SavedViewVersions: make([]SavedViewRecord, 0, len(s.savedViewVersions)),
		Hypotheses:        make([]HypothesisRecord, 0, len(s.hypotheses)),
		Entities:          make([]EntityRefRecord, 0, len(s.entities)),
		ObjectLinks:       make([]ObjectLinkRecord, 0, len(s.objectLinks)),
		MergeProps:        make([]EntityMergeProposal, 0, len(s.mergeProps)),
		Artifacts:         make([]ArtifactRecord, 0, len(s.artifacts)),
		Evidence:          make([]EvidenceRecord, 0, len(s.evidence)),
		Findings:          make([]FindingRecord, 0, len(s.findings)),
		Notifications:     append([]FindingNotification(nil), s.notifications...),
		ConsumedHandoffs:  make([]ConsumedHandoffRecord, 0, len(s.consumedHandoffs)),
	}
	for _, v := range s.cases {
		snap.Cases = append(snap.Cases, cloneCaseRecord(v))
	}
	sort.Slice(snap.Cases, func(i, j int) bool { return snap.Cases[i].CaseID < snap.Cases[j].CaseID })
	for _, v := range s.savedViews {
		snap.SavedViews = append(snap.SavedViews, cloneSavedViewRecord(v))
	}
	sort.Slice(snap.SavedViews, func(i, j int) bool { return snap.SavedViews[i].ViewID < snap.SavedViews[j].ViewID })
	for _, vv := range s.savedViewVersions {
		snap.SavedViewVersions = append(snap.SavedViewVersions, cloneSavedViewRecord(vv))
	}
	sort.Slice(snap.SavedViewVersions, func(i, j int) bool {
		if snap.SavedViewVersions[i].ViewID != snap.SavedViewVersions[j].ViewID {
			return snap.SavedViewVersions[i].ViewID < snap.SavedViewVersions[j].ViewID
		}
		return snap.SavedViewVersions[i].Version < snap.SavedViewVersions[j].Version
	})
	for _, ch := range s.consumedHandoffs {
		snap.ConsumedHandoffs = append(snap.ConsumedHandoffs, ch)
	}
	sort.Slice(snap.ConsumedHandoffs, func(i, j int) bool {
		if snap.ConsumedHandoffs[i].HandoffKind != snap.ConsumedHandoffs[j].HandoffKind {
			return snap.ConsumedHandoffs[i].HandoffKind < snap.ConsumedHandoffs[j].HandoffKind
		}
		return snap.ConsumedHandoffs[i].HandoffID < snap.ConsumedHandoffs[j].HandoffID
	})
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
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return CaseRecord{}, false
	}
	defer unlock()
	c, ok := s.cases[scopedKey{tenantRef, caseID}]
	if !ok {
		return CaseRecord{}, false
	}
	return cloneCaseRecord(c), true
}

func (s *InvestigateCaseStore) ListCases(tenantRef, envRef string) []CaseRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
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
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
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
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return ArtifactRecord{}, false
	}
	defer unlock()
	a, ok := s.artifacts[scopedKey{tenantRef, artifactID}]
	if !ok {
		return ArtifactRecord{}, false
	}
	return cloneArtifactRecord(a), true
}

func (s *InvestigateCaseStore) GetEvidence(tenantRef, evidenceID string) (EvidenceRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return EvidenceRecord{}, false
	}
	defer unlock()
	e, ok := s.evidence[scopedKey{tenantRef, evidenceID}]
	if !ok {
		return EvidenceRecord{}, false
	}
	return cloneEvidenceRecord(e), true
}

func (s *InvestigateCaseStore) GetHypothesis(tenantRef, hypothesisID string) (HypothesisRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return HypothesisRecord{}, false
	}
	defer unlock()
	h, ok := s.hypotheses[scopedKey{tenantRef, hypothesisID}]
	if !ok {
		return HypothesisRecord{}, false
	}
	return cloneHypothesisRecord(h), true
}

func (s *InvestigateCaseStore) GetFinding(tenantRef, findingID string) (FindingRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return FindingRecord{}, false
	}
	defer unlock()
	f, ok := s.findings[scopedKey{tenantRef, findingID}]
	if !ok {
		return FindingRecord{}, false
	}
	return cloneFindingRecord(f), true
}

func (s *InvestigateCaseStore) GetEntity(tenantRef, entityID string) (EntityRefRecord, bool) {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return EntityRefRecord{}, false
	}
	defer unlock()
	e, ok := s.entities[scopedKey{tenantRef, entityID}]
	if !ok {
		return EntityRefRecord{}, false
	}
	return cloneEntityRecord(e), true
}

func (s *InvestigateCaseStore) ListHypothesesForCase(tenantRef, caseID string) []HypothesisRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]HypothesisRecord, 0)
	for _, h := range s.hypotheses {
		if h.TenantRef == tenantRef && h.CaseID == caseID {
			out = append(out, cloneHypothesisRecord(h))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HypothesisID < out[j].HypothesisID })
	return out
}

func (s *InvestigateCaseStore) ListEntitiesForCase(tenantRef, caseID string) []EntityRefRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]EntityRefRecord, 0)
	for _, e := range s.entities {
		if e.TenantRef == tenantRef && e.CaseID == caseID {
			out = append(out, cloneEntityRecord(e))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EntityID < out[j].EntityID })
	return out
}

func (s *InvestigateCaseStore) ListObjectLinksForCase(tenantRef, caseID string) []ObjectLinkRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]ObjectLinkRecord, 0)
	for _, l := range s.objectLinks {
		if l.TenantRef == tenantRef && l.CaseID == caseID {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LinkID < out[j].LinkID })
	return out
}

func (s *InvestigateCaseStore) ListArtifactsForCase(tenantRef, caseID string) []ArtifactRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]ArtifactRecord, 0)
	for _, a := range s.artifacts {
		if a.TenantRef == tenantRef && a.CaseID == caseID {
			out = append(out, cloneArtifactRecord(a))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ArtifactID < out[j].ArtifactID })
	return out
}

func (s *InvestigateCaseStore) ListEvidenceForCase(tenantRef, caseID string) []EvidenceRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]EvidenceRecord, 0)
	for _, ev := range s.evidence {
		if ev.TenantRef == tenantRef && ev.CaseID == caseID {
			out = append(out, cloneEvidenceRecord(ev))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EvidenceID < out[j].EvidenceID })
	return out
}

func (s *InvestigateCaseStore) ListSavedViews(tenantRef, envRef string) []SavedViewRecord {
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
	out := make([]SavedViewRecord, 0)
	for _, v := range s.savedViews {
		if v.TenantRef == tenantRef && (envRef == "" || v.EnvironmentRef == envRef) {
			out = append(out, cloneSavedViewRecord(v))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ViewID < out[j].ViewID })
	return out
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
	unlock, err := s.lockAndReload(context.Background())
	if err != nil {
		return nil
	}
	defer unlock()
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
	cp.Aliases = append([]string(nil), e.Aliases...)
	if len(e.Annotations) > 0 {
		cp.Annotations = make([]EntityAnnotation, len(e.Annotations))
		for i, ann := range e.Annotations {
			ann.Aliases = append([]string(nil), ann.Aliases...)
			cp.Annotations[i] = ann
		}
	}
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
	cp.Transformations = append([]string(nil), e.Transformations...)
	cp.CustodyChain = append([]CustodyEvent(nil), e.CustodyChain...)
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
	if f.WithdrawnAt != nil {
		t := *f.WithdrawnAt
		cp.WithdrawnAt = &t
	}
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
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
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
	return syncCaseStoreDir(dir)
}
