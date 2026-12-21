# CMDR — Cross-Product Handoff Contract (§70)

**Document Status:** Authoritative cross-product handoff specification (Lot 3 — `E11-REMED-003A-PERSIST`, post-PR-#260 remediation)
**Baseline Spec:** `cmdr-product-spec/**` (`82e630fce3a7f6236e03709116eca6dd0a1acd40`, read-only)
**Product Boundaries Enforced:** `Command`, `Investigate`, `Govern`, `Studio`, plus `Platform Settings` and `Shared Capabilities`.

> **Global Invariants (§70):**
> 1. The receiving product MUST independently re-verify every received handoff (actor, tenant, environment, permission, referenced object existence/version, and scope) and MUST NEVER accept a mutable client-supplied struct as canonical proof.
> 2. Permissions NEVER transfer across product boundaries (e.g., `perm.command.incident.read` NEVER grants `perm.investigate.case.read`).
> 3. External product outcomes (Govern Decisions/Executions, Vault secret rotations, Tool Runtime executions under `REQ-PROD-006`) MUST NEVER be fabricated or simulated in production runtime code.

---

## 1. Studio ↔ Platform Settings — Secret Reference & Dependency Handoffs (`CAP-STD-015` ↔ `CAP-SET-009`)

| Attribut §70 | Spécification |
|---|---|
| **Source** | Studio (`DependencyBoundaryService`, `ToolInputService`) / Platform Settings (`SecretReferenceService`, `DependencyProjectionService`) |
| **Propriétaire canonique** | Platform Settings (`SecretReferenceService`, `DependencyProjectionService`) pour l'état des références de secrets et les projections de dépendances ; Studio (`DependencyBoundaryService`) pour les liaisons de dépendance d'un Tool |
| **Destination** | Platform Settings (préparation de rotation/révocation externe via `SecretReferenceService.PrepareExternalOperationHandoff` / observation via `RecordObservedExternalOutcome`) ou Studio (projection d'état via `PlatformSettingsSecretAuthorizer` / `PlatformSettingsRuntimeHealthAuthority`) |
| **Objet** | `ExternalOperationHandoff` (`HandoffID`, `RefID`, `Operation`, `ReferenceVersion`, `TargetTechnicalOwner`, `ObservedOutcome`) et `StudioDependencyBinding` (`BindingID`, `AssetID`, `AssetVersion`, `Kind`, `RefID`) |
| **Version** | `ToolVersion` exact (SemVer épinglé) + `SecretReference.Version` (`ReferenceVersion`) / `DependencyProjection.Version` |
| **Scope** | `(TenantID, EnvironmentID)` exact, non-wildcard ; vérification croisée stricte de l'environnement actif |
| **État** | `handoff-prepared` / `blocked-no-canonical-owner` → `completed-success` / `completed-error` / `expired` (jamais auto-exécuté côté CMDR ; `ExecutedBySettings=false`) |
| **Demandeur** | `AuthContext.PrincipalID` vérifié serveur (jamais synthétisé depuis le client) |
| **Autorisation** | `perm.platform-settings.secret-reference.manage` + `perm.platform-settings.secret-reference.read` + `TechnicalOwnerAuthorizer` / `StepUpPolicy` / `SoDPolicy` côté Settings (`SET-02`) ; `perm.studio.artifact.manage` / `perm.studio.library.read` côté Studio ; vérification indépendante de la portée tenant/env |
| **Corrélation** | `CorrelationID` obligatoire propagé dans `ExternalOperationHandoff` et dans chaque `AdministrativeAuditEvent` |
| **Idempotence** | Clé `IdempotencyKey` vérifiée sous verrou persistant dans `FileSecretReferenceStore` ; rejeu concordant retourne l'enregistrement existant, rejeu discordant retourne `ErrAlreadyExists` |
| **Persistance** | Persisté atomiquement dans `FileSecretReferenceStore` (`0o600`, lockfile inter-instance à jeton CSPRNG + `.reclaim`, `syncDirectory` Unix) avant retour au demandeur (`SET-02`) ; projections dans `FileDependencyProjectionStore` |
| **Expiration** | `ExpiresAt` borné et vérifié avant toute observation d'issue externe ; un handoff expiré est rejeté fail-closed |
| **Acceptation** | Uniquement via `SecretReferenceService.RecordObservedExternalOutcome` sur un `HandoffID` préalablement persisté dans `FileSecretReferenceStore`, non expiré, dans le même scope, avec autorisation du propriétaire technique (`TechnicalOwnerAuthorizer`) |
| **Refus** | Refus explicite ou erreur externe enregistrés (`blocked-no-canonical-owner`, `completed-error`) avec raison et acteur ; aucune mutation silencieuse de la référence de secret |
| **Réconciliation** | Lecture en temps réel du store Settings par Studio avant éligibilité (`CAP-STD-007`) et validation d'entrée (`CAP-STD-004`) ; révocation Settings immédiatement bloquante |
| **Audit** | Événements durables côté Settings (préparation + observation) et Studio (liaison/mise à jour) avec ID unique résistant au redémarrage (`SET-03`) |

---

## 2. Studio → External Runtime / Govern — Tool Call Submission & Result Attestation (`CAP-STD-008/009/016` → `CAP-STD-005`)

| Attribut §70 | Spécification |
|---|---|
| **Source** | Studio (`ToolCallService`, `ToolOutputService`) |
| **Propriétaire canonique** | Studio pour la préparation/suivi `ToolCallRecord` et la projection `ToolOutput` ; Govern / Runtime externe pour l'exécution réelle (`REQ-PROD-006`) |
| **Destination** | Runtime d'exécution gouverné (hors périmètre local `REQ-PROD-006`) et consommateurs aval (Investigate / Command) via `PrepareConsumerOutputLink` |
| **Objet** | `ToolCallRecord` (`ToolCallID`, `ToolID`, `ToolVersion`, `ValidatedBindingsDigest`) et `SealedToolOutputOutcome` (`EvaluatedOutcomeStamp` scellé SHA-256) |
| **Version** | `ToolVersion` exact + `OutputContractVersion` + `ToolCall.Revision` |
| **Scope** | `(TenantRef, EnvironmentRef)` exact + `ReturnOrigin` validé côté serveur |
| **État** | `draft` → `validated` → `pending-governance` → `submitted` → `running` → `completed` / `partial` / `failed` / `cancelled` / `timed-out` |
| **Demandeur** | `CallerContext.ActorRef` vérifié ; distinction stricte auteur / approbateur / observateur runtime |
| **Autorisation** | `perm.studio.library.read`, `perm.studio.deployment.manage`, `perm.studio.control-room.read`, `perm.studio.artifact.manage` + port fail-closed `ToolCallGovernancePort` et `ToolCallProvenanceVerifier` |
| **Corrélation** | `CorrelationID` + `GovernanceDecisionRef` / `RuntimeExecutionRef` |
| **Idempotence** | `ToolCallID` unique résistant au redémarrage + `CompareAndSwap` sur `Revision` |
| **Persistance** | `FileToolCallStore` (`0o600`, lockfile inter-instance, validation `validateToolCallSnapshotEntry` à chaque écriture/CAS/réouverture) |
| **Expiration** | Disponibilité runtime bornée par `ExpiresAt` (`CAP-STD-015` / `RuntimeHealthAuthority`) ; toute preuve périmée bloque l'éligibilité |
| **Acceptation** | L'attestation de résultat exige la vérification indépendante de la provenance (`CanonicalToolCallProvenanceVerifier`) avant projection de sortie |
| **Refus** | Refus de gouvernance ou résultat incompatible enregistré explicitement sans forcer d'état `completed` |
| **Réconciliation** | Vérification du sceau `computeSealedOutcomeDigest` avant tout lien consommateur (`PrepareConsumerOutputLink`) |
| **Audit** | Trail d'audit Studio par transition + redaction systématique des valeurs secrètes |

---

## 3. Investigate — Event Search / Event Inspection / Hunt → Case (`CAP-INV-002/004/005` → `CAP-INV-102/105/107`)

| Attribut §70 | Spécification |
|---|---|
| **Source** | Investigate Event Search (`CaseResultLinkDraft`), Event Inspection (`CaseEventLinkDraft`, `ArtifactProposalDraft`, `EvidenceCandidateDraft`), Hunt Management (`CasePromotionPackage`) |
| **Propriétaire canonique** | Investigate Event Search / Inspection / Hunt pour les sources ; Investigate Case (`CaseService`, `ArtifactService`, `EvidenceService`) pour le Case et ses objets dérivés |
| **Destination** | `CaseService.AcceptEventSearchLink`, `CaseService.AcceptEventInspectionLink`, `CaseService.AcceptHuntPromotion`, `ArtifactService.AcceptArtifactProposal`, `EvidenceService.AcceptEvidenceCandidate` |
| **Objet** | Drafts immuables de référence (`OPEN-014` : `EventMutated=false`, `AutoCreatedArtifact=false`, `AutoCreatedEvidence=false`, `HuntMutatedIntoCase=false`, `AutoConfirmedFinding=false`) |
| **Version** | `QueryVersion` / `Hunt.Revision` / `Case.Revision` (`ExpectedRevision` CAS) |
| **Scope** | `(TenantRef, EnvironmentRef)` strictement comparés entre le draft, l'appelant et le Case cible |
| **État** | Draft de transfert (non exécuté) → lien persisté dans `CaseRecord.EventLinks` / `HuntLinks`, ou `ArtifactRecord` (`available`), ou `EvidenceRecord` (`draft`/`unreviewed`) |
| **Demandeur** | `CallerContext.ActorRef` |
| **Autorisation** | `perm.investigate.case.manage` / `perm.investigate.case.create` / `perm.investigate.artifact.manage` / `perm.investigate.evidence.manage` + `Class2PolicyPort` (`OPEN-013`) + `EvidenceSourceResolverPort` |
| **Corrélation** | `CorrelationID` + `PromotionID` / `JobID` / `RunID` |
| **Idempotence** | `ExpectedRevision` CAS sur le Case cible ; identifiants de lien uniques générés côté serveur |
| **Persistance** | Atomique dans `InvestigateCaseStore` (`0o600`, lockfile inter-instance, validation `INV-C10`) ; les objets source (Events, Hunts) ne sont JAMAIS mutés |
| **Expiration** | Ré-autorisation en direct des sources non-artifact lors de l'acceptation et de la qualification (`verifyNonArtifactSource`) |
| **Acceptation** | Création explicite dans le store cible sous verrou + rechargement + validation des invariants `OPEN-014` |
| **Refus** | Rejet fail-closed (`ErrInvalidInput` / `ErrUnauthorized` / `ErrForbiddenInvariant`) si flag `OPEN-014` violé, scope discordant, Case fermé, ou source non autorisée |
| **Réconciliation** | Provenance source (`SourceRef`, `JobID`, `RunID`, `PromotionID`) conservée intacte dans le Case ; jamais remplacée par `SourceHuntID` |
| **Audit** | Entrées `AuditTrail` dans `InvestigateCaseStore` (et dans `FileHuntStore` côté source pour la préparation de promotion) |

---

## 4. Investigate → Govern — Action Request Input Preparation (`CAP-INV-109` → `Govern`)

| Attribut §70 | Spécification |
|---|---|
| **Source** | Investigate (`FindingService.PrepareActionRequestInput`) |
| **Propriétaire canonique** | Investigate pour le `FindingRecord` confirmé ; Govern pour l'`ActionRequest`, la `Decision` et le `Result` |
| **Destination** | Module Govern (frontière externe ; aucune `Decision` ni `Result` créée localement : `CreatedDecision=false`, `CreatedResult=false`) |
| **Objet** | `ActionRequestInputDraft` (`DraftID`, `CaseID`, `FindingID`, `FindingVersion`, `ProposedAction`, `Rationale`) |
| **Version** | `Finding.Version` exact |
| **Scope** | `(TenantRef, EnvironmentRef)` vérifiés entre appelant, Finding et Case parent |
| **État** | Préparation uniquement ; requiert `Finding.State == confirmed`, `Finding.NeedsReReview == false`, et Case non fermé |
| **Demandeur** | `CallerContext.ActorRef` |
| **Autorisation** | `perm.investigate.finding.read` + `perm.govern.action-request.create` + `Class2PolicyPort` (`OPEN-013`) |
| **Corrélation** | `CorrelationID` |
| **Idempotence** | Draft d'entrée identifié par `DraftID` opaque (soumission finale gouvernée par Govern) |
| **Persistance** | Le Finding confirmé et sa provenance sont persistés dans `InvestigateCaseStore` ; l'`ActionRequest` canonique appartient au store Govern (hors périmètre runtime actuel) |
| **Expiration** | Invalidé immédiatement si une preuve sous-jacente est contestée/retirée (`Finding.NeedsReReview = true`) |
| **Acceptation** | Déléguée au propriétaire Govern (non simulée dans Investigate) |
| **Refus** | Rejet immédiat (`ErrForbiddenInvariant`) si Finding non confirmé, `NeedsReReview == true`, ou Case fermé |
| **Réconciliation** | Retour en lecture seule uniquement via les références Govern (`CAP-INV-109`) |
| **Audit** | Provenance de préparation tracée (`PreparedBy`, `PreparedAt`, `FindingVersion`) |

---

## 5. Command ↔ Investigate — Incident ↔ Case Handoff & Context Return (`CAP-CMD-106/110` ↔ `CAP-INV-101/102/110`, `CAP-SET-004`)

| Attribut §70 | Spécification |
|---|---|
| **Source** | Command (`IncidentService.OpenOrLinkInvestigateCase`, `EscalationService.HandoffToInvestigate`) et hôte `command-investigate-host` |
| **Propriétaire canonique** | Command (`FileCommandStore`) pour l'Incident/Escalation ; Investigate (`InvestigateCaseStore` / `WorkspaceInvestigateCaseBridge`) pour le Case ; Shared (`context-envelope`) pour le contexte de retour |
| **Destination** | Investigate (`OpenOrLinkCaseFromCommand`, `AuthorizeCaseRead`) et retour vers Command via `CommandInvestigateReturnAuthorizer` |
| **Objet** | `CommandCaseHandoffRequest` / `CommandCaseHandoffResult` (`CaseID`, `CaseOwner="Investigate"`, `IncidentMutated=false`) + `ContextEnvelope` |
| **Version** | `Incident.Revision` / `Escalation.Revision` + `ContextEnvelope` v1 |
| **Scope** | `(TenantRef, EnvironmentRef)` strictement identiques ; `MSSPAggregatedView` strictement en lecture seule (`ADR-0008`) |
| **État** | Liaison d'un Case existant ou création d'un nouveau Case sans muter l'appartenance de l'Incident ; escalade mise à jour avec `LinkedCaseID` |
| **Demandeur** | `CommandCallerContext.ActorRef` vérifié via session serveur SHA-256 (`WorkspaceSessionResolver`) |
| **Autorisation** | Vérification double et indépendante : côté Command (`perm.command.incident.manage` / `perm.command.coordinate` + `Class2PolicyPort`) ET côté Investigate (`perm.investigate.case.create` ou `perm.investigate.case.read`) — zéro transfert de permission |
| **Corrélation** | `CorrelationID` transmis dans la requête de handoff et le `CommandAuditEntry` |
| **Idempotence** | Liaison d'un `ExistingCaseID` idempotente dans `Incident.LinkedCaseIDs` ; création protégée par compteur séquentiel verrouillé inter-instance (`WorkspaceInvestigateCaseBridge`) |
| **Persistance** | `FileCommandStore` (`LinkedCaseIDs`, `Escalations`) et `WorkspaceInvestigateCaseBridge` / `InvestigateCaseStore` tous verrouillés inter-instance (`0o600`, `fsync` répertoire) |
| **Expiration** | Sessions vérifiées en direct à chaque requête (`ExpiresAt` + `Revoked` rechargés sur disque) ; révocation immédiate sur toutes les instances |
| **Acceptation** | Confirmation retournée par le propriétaire Investigate (`CaseID`, `CaseOwner="Investigate"`) puis persistée côté Command |
| **Refus** | Rejet fail-closed si Case révoqué/inexistant, permission Investigate absente, Incident fermé, ou `MSSPAggregatedView == true` |
| **Réconciliation** | `ReadAuthorizedCaseSummary` relit l'état Investigate à la demande (jamais copié en autorité Command) ; retour vérifié par `AuthorizeReturnRoute` avec repli sûr (`/command/work-queue`) en cas de révocation |
| **Audit** | `AuditTrail` horodaté sous verrou dans `FileCommandStore` et audit indépendant côté Investigate |

---

## 6. Command → Govern — Action Request Submission & Escalation (`CAP-CMD-106/110` → `Govern`)

| Attribut §70 | Spécification |
|---|---|
| **Source** | Command (`IncidentService.SubmitActionRequest`, `EscalationService.SubmitGovernActionRequest`) |
| **Propriétaire canonique** | Command pour l'Incident/Escalation ; Govern (`CommandGovernPort`) pour l'`ActionRequest`, la `Decision` et l'exécution de réponse |
| **Destination** | Propriétaire Govern via le port `CommandGovernPort` |
| **Objet** | `CommandActionRequestInput` → `GovernActionRequestReceipt` (`ActionRequestID`, `State`, `DecisionCreated=false`, `ExecutionTriggered=false`) |
| **Version** | `Incident.Revision` / `Escalation.Revision` |
| **Scope** | `(TenantRef, EnvironmentRef, DeploymentMode)` exact ; bloqué en vue agrégée MSSP (`ADR-0008`) |
| **État** | Escalade `sent`/`accepted` → enregistrement du `GovernActionReqID` sans jamais créer de `Decision` ni exécuter de réponse localement |
| **Demandeur** | `CommandCallerContext.ActorRef` |
| **Autorisation** | `perm.govern.action-request.create` + `perm.command.coordinate` + `Class2PolicyPort` (`OPEN-013`) ; blocage dur dans `authorizeCommandMutation` contre toute permission d'approbation/exécution Govern (`ErrCommandGovernBoundary`) |
| **Corrélation** | `CorrelationID` obligatoire propagé vers Govern et enregistré dans l'audit Command |
| **Idempotence** | Reçu Govern vérifié (`cmdValidStrictID(receipt.ActionRequestID)`) ; enregistrement CAS sous verrou dans `FileCommandStore` |
| **Persistance** | Référence `GovernActionReqID` persistée dans `FileCommandStore` (`Escalations`) ; l'objet canonique Govern réside dans le propriétaire Govern |
| **Expiration** | Vérification d'état non terminal de l'Incident/Escalation avant soumission et avant enregistrement du reçu |
| **Acceptation** | Reçu valide (`DecisionCreated == false && ExecutionTriggered == false`) enregistré dans l'escalade Command |
| **Refus** | Rejet immédiat (`ErrCommandGovernBoundary`) si le reçu prétend avoir créé une décision ou déclenché une exécution ; rejet si `CommandGovernPort` absent (fail-closed) |
| **Réconciliation** | Lecture seule ultérieure des résultats Govern via `perm.govern.result.read` (jamais mutés par Command) |
| **Audit** | Entrée `CommandAuditEntry` horodatée sous verrou liant l'`EscalationID` et le `GovernActionReqID` |
