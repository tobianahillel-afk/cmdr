# CMDR — Persistence & Multi-Instance Concurrency Datasheet (§69)

**Document Status:** Authoritative engineering reference (Lot 3 — `E11-REMED-003A-PERSIST`, post-PR-#260 remediation)
**Baseline Spec:** `cmdr-product-spec/**` (`82e630fce3a7f6236e03709116eca6dd0a1acd40`, read-only)
**Transversal Strategy Applied:** Option A — cross-instance OS kernel exclusive file-locking (`flock(LOCK_EX|LOCK_NB)` per open file description on Unix Linux/macOS and `LockFileEx(LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY)` per file handle on Windows on `<path>.lock`, `0o600`, `os.SameFile` inode identity verification, zero TTL-based live-holder eviction, instant automatic OS kernel release on process crash, bounded timeout 10s, context cancellation) + reload-before-read and reload-before-write under lock (with SHA-256 content-digest verification on `FileCatalogStore`/`FileToolStore` avoiding redundant JSON re-parses when on-disk bytes are cryptographically unchanged) + `0o600` temp-file `fsync` + atomic `os.Rename` + Unix parent-directory `fsync` + strict JSON decoding (`DisallowUnknownFields`, single JSON document) + fail-closed graph/invariant validation on reload/reopen. For the 2-file `UnifiedStudioStore`, a SHA-256 checksummed `.unified.txn.wal` (`json.RawMessage` compacted payloads, pre-rename failure cleanup) coordinates multi-file commit with automatic crash recovery on reopen.

> **Honesty invariant (§69):** A local `sync.Mutex`/`sync.RWMutex` alone is NEVER claimed to provide multi-instance safety. Every store below documents its exact supported deployment topology, lock scope, and remaining limits (notably: OS kernel `flock`/`LockFileEx` locks serialize all instances on the same host / local filesystem without TTL-eviction hazards and release automatically on process crash, but do NOT substitute for a distributed consensus / networked RDBMS across separate hosts).

---

## Summary Index (19 CMDR File Stores)

| # | Store | Module | File(s) | Multi-Instance (Shared Local FS) |
|---|---|---|---|---|
| 1 | Studio Catalog (`FileCatalogStore`) | `product-runtime/studio-catalog` | `unified_store.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 2 | Tool Store (`FileToolStore`) | `product-runtime/studio-catalog` | `unified_store.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 3 | Tool Call Store (`FileToolCallStore`) | `product-runtime/studio-catalog` | `tool_call.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 4 | Tool Output Contract Store (`FileToolOutputContractStore`) | `product-runtime/studio-catalog` | `context_bridge.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 5 | Unified Studio Store (`UnifiedStudioStore`) | `product-runtime/studio-catalog` | `unified_store.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A + 2-file WAL) |
| 6 | Secret Reference Store (`FileSecretReferenceStore`) | `product-runtime/platform-settings` | `secret_reference_store.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 7 | Dependency Projection Store (`FileDependencyProjectionStore`) | `product-runtime/platform-settings` | `dependency_projection.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 8 | Search Job Store (`FileSearchJobStore`) | `product-runtime/event-search` | `coordinator.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 9 | Telemetry Store (`FileTelemetryEventStore`) | `product-runtime/event-search` | `engine.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 10 | Query Execution Store (`FileQueryExecutionStore`) | `product-runtime/event-search` | `engine.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 11 | Case Store (`InvestigateCaseStore`) | `product-runtime/case-queue` | `store.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 12 | Hunt Store (`FileHuntStore`) | `product-runtime/hunt-management` | `service.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 13 | Timeline Store (`FileTimelineEntryStore`) | `product-runtime/investigation-timeline` | `durable_service.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 14 | Saved Query Asset Store (`FileSavedQueryAssetStore`) | `product-runtime/saved-query-assets` | `service.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 15 | Source Schema Catalog (`FileSourceSchemaCatalog`) | `product-runtime/case-search-workbench` | `context_and_adapters.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 16 | Command Store (`FileCommandStore`) | `product-runtime/work-queue` | `command_store.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 17 | Workspace Case Bridge (`WorkspaceInvestigateCaseBridge`) | `product-runtime/command-investigate-host` | `command_journeys_wiring.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 18 | Workspace Session Store (`WorkspaceSessionResolver`) | `product-runtime/command-investigate-host` | `context_preservation.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |
| 19 | Inspection Session Store (`VerifiedSessionResolver`) | `product-runtime/event-inspection-host` | `context_adapters.go`, `file_lock.go`, `file_lock_unix.go`, `file_lock_windows.go` | Yes (Option A) |

---

## 1. Studio Catalog (`FileCatalogStore`)

- **Propriétaire métier :** Studio (`CAP-STD-001`, `CAP-STD-002`).
- **Modèle de cohérence :** Linearizable per-store snapshot on shared local filesystem (reload-before-read and reload-before-write under exclusive OS kernel lock, avec fast-path cryptographique SHA-256 : lecture des octets disque bornés et comparaison `sha256.Sum256(data) == s.lastDigest` évitant le re-parsing JSON redondant uniquement lorsque les octets sur disque sont strictement identiques, tout en détectant immédiatement toute écriture inter-instance ou corruption d'un seul octet).
- **Nombre d'instances supportées :** Multi-instance sur un même hôte / système de fichiers POSIX/NTFS local partagé supportant le verrouillage exclusif noyau (`flock` Unix / `LockFileEx` Windows) et `os.Rename` atomique.
- **Mécanisme de verrouillage :** `sync.Mutex` intra-processus (wrapper `FileCatalogStore`, avec `sync.RWMutex` interne dans `InMemoryStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `os.O_CREATE|os.O_RDWR`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx(LOCKFILE_EXCLUSIVE_LOCK|LOCKFILE_FAIL_IMMEDIATELY)` Windows, vérification d'identité d'inode `os.SameFile`, zéro éviction par TTL d'un détenteur vivant, libération noyau automatique en cas de crash, backoff exponentiel, timeout 10s, annulation de contexte).
- **Révisions :** `Revision` monotone + `CompareAndSwap` (CAS) rejetant les écritures concurrentes sur révision obsolète (`ErrConcurrencyConflict`).
- **Transaction :** Atomique par snapshot complet (écriture temporaire + `fsync` + `rename`) ; mutations multi-objets coordonnées via `RecordSupersessionAtomic` sous un seul verrou.
- **Persistance :** JSON canonique borné (16 MiB — `maxStudioSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncStudioDirectory` sur Unix.
- **Validation à la réouverture :** `DisallowUnknownFields`, pas de données résiduelles, schéma v1, unicité des clés composites `(tenant, id)`, détection d'orphelins de version (version absente du catalogue principal ou incohérente), refus de `AssetKindTool` hors propriété unifiée (`ErrToolOwnershipViolation` quand encapsulé dans `UnifiedStudioStore`).
- **Audit :** Lié aux opérations de `Service`/`LibraryCatalogFacade` avec diffs avant/après et corrélation.
- **Récupération :** Nettoyage automatique de fichier temporaire en cas d'erreur d'écriture ; libération automatique du verrou noyau par l'OS en cas de crash du processus détenteur (aucun lockfile orphelin bloquant) ; snapshot précédent intact en cas de crash avant `os.Rename`.
- **Tests :** `product-runtime/studio-catalog/lot3_persistence_wal_test.go` (`-race`, 2 instances concurrentes, CAS, corruption contrôlée, non-éviction d'un verrou vivant au-delà de tout TTL `TestLot3_CodexP1_LiveLockExceedingTTLNeverReclaimed`, timeout/annulation).
- **Limites :** Pas de distribution multi-hôtes sur réseau sans verrou distribué externe ; taille bornée à 16 MiB par snapshot.

## 2. Tool Store (`FileToolStore`)

- **Propriétaire métier :** Studio (`CAP-STD-003`, `CAP-STD-004`, `CAP-STD-005`).
- **Modèle de cohérence :** Linearizable per-store snapshot sur système de fichiers local partagé (reload-before-read/write sous verrou exclusif noyau, avec fast-path cryptographique SHA-256 `s.lastDigest` sur les octets bruts lus depuis le disque préservant la linéarisabilité complète et la détection immédiate de corruption).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.Mutex` (`FileToolStore`, avec `sync.RWMutex` interne `InMemoryToolStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** Versions immuables par `(tenant, tool_id, version)` + `Revision` monotone sur les mises à jour gouvernées.
- **Transaction :** Atomique par fichier (temp + `fsync` + `rename`) ; atomique multi-fichiers avec `FileCatalogStore` via `UnifiedStudioStore` WAL.
- **Persistance :** JSON strict borné (16 MiB — `maxStudioSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncStudioDirectory`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation des identifiants stricts (`validateToolStoreRecord` appliqué sur `Create`, `Put`, `UpdateDraft` et réouverture), détection des versions orphelines et des incohérences d'état/contrat (`STD-10`).
- **Audit :** Événements d'audit persistés via les services Studio (`CAP-STD-003`/`004`/`005`).
- **Récupération :** Reprise automatique après crash avant `os.Rename` ; libération noyau automatique du verrou sur crash ; récupération WAL si piloté par `UnifiedStudioStore`.
- **Tests :** `product-runtime/studio-catalog/lot3_persistence_wal_test.go` (`-race`, concurrence multi-instances, versions orphelines, redémarrage, non-éviction de verrou vivant).
- **Limites :** Borné à 16 MiB ; mono-hôte / FS local partagé.

## 3. Tool Call Store (`FileToolCallStore`)

- **Propriétaire métier :** Studio (`CAP-STD-008`, `CAP-STD-009`, `CAP-STD-016`).
- **Modèle de cohérence :** Linearizable per-store snapshot avec CAS (`CompareAndSwap`) sous verrou inter-instance.
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.Mutex` (`FileToolCallStore`, avec `sync.RWMutex` interne `InMemoryToolCallStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** `Revision` monotone vérifiée à chaque `CompareAndSwap` après rechargement disque (`ErrConcurrencyConflict`).
- **Transaction :** Atomique par snapshot complet.
- **Persistance :** JSON strict borné (16 MiB — `maxStudioSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncStudioDirectory`.
- **Validation à la réouverture :** Validateur central `validateToolCallSnapshotEntry` appliqué à `Create`, `CompareAndSwap` ET réouverture (`STD-10`) : identifiants stricts, état canonique, origine de retour valide, absence de secrets bruts, révision > 0, timestamps cohérents.
- **Audit :** Historique des transitions et attestations conservé par enregistrement Tool Call.
- **Récupération :** Rollback en mémoire si échec de persistance ; libération noyau automatique du verrou en cas de crash ; snapshot intact en cas de crash.
- **Tests :** `product-runtime/studio-catalog/lot3_persistence_wal_test.go` (`-race`, 2 instances, CAS concurrent, rejet d'entrées corrompues sur `Create`/`CAS`/reopen).
- **Limites :** Borné à 16 MiB ; mono-hôte / FS local partagé ; aucun moteur d'exécution externe (`REQ-PROD-006`).

## 4. Tool Output Contract Store (`FileToolOutputContractStore`)

- **Propriétaire métier :** Studio (`CAP-STD-005`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write sous verrou exclusif).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.Mutex` (`FileToolOutputContractStore`, avec `sync.RWMutex` interne `InMemoryToolOutputContractStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** Contrats de sortie immuables par `(tenant, tool_id, version)` avec pointeur `Latest` cohérent.
- **Transaction :** Atomique par snapshot complet.
- **Persistance :** JSON strict borné (16 MiB — `maxStudioSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncStudioDirectory`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation de chaque contrat de sortie, rejet des pointeurs `Latest` manquants ou incohérents lorsque `Contracts` est non vide (`STD-10`).
- **Audit :** Provenance de contrat vérifiée par `ToolOutputService`.
- **Récupération :** Rollback mémoire sur erreur disque ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/studio-catalog/lot3_persistence_wal_test.go` (`-race`, 2 instances, rejet `Latest` manquant/invalide).
- **Limites :** Borné à 16 MiB ; mono-hôte / FS local partagé.

## 5. Unified Studio Store (`UnifiedStudioStore`)

- **Propriétaire métier :** Studio (`CAP-STD-001`, `CAP-STD-002`, `CAP-STD-003` — projection synchronisée Catalog ↔ Tool).
- **Modèle de cohérence :** Atomic two-file commit via SHA-256 checksummed write-ahead log (`<catalog>.unified.txn.wal`, charges JSON compactées `json.RawMessage`) sous verrou multi-fichiers ordonné lexicographiquement.
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé (chemins `catalogPath` et `toolPath` obligatoirement distincts).
- **Mécanisme de verrouillage :** `sync.Mutex` + verrouillage noyau exclusif multi-fichiers ordonné lexicographiquement (`acquireStudioFileLocks`) sur `<catalog>.lock` et `<tool>.lock` uniquement (prévention stricte de deadlock ; le WAL n'est lu/écrit/supprimé que sous ces deux verrous).
- **Révisions :** Coordination des révisions Catalog et Tool ; blocage des mutations directes sur `AssetKindTool` via le wrapper protégé `CatalogStore()` (`ErrToolOwnershipViolation`, `STD-03`).
- **Transaction :** 2-phase WAL : (1) écriture + `fsync` du WAL contenant les deux snapshots cibles compactés (`json.RawMessage`) et leurs SHA-256 + `syncStudioDirectory`, (2) commit atomique de `tool` (`writeStudioSnapshotAtomicWithPhase` — si échec AVANT `os.Rename`, suppression immédiate du WAL pour éviter tout commit ultérieur d'une transaction avortée) puis commit atomique de `catalog`, (3) suppression du WAL + `syncStudioDirectory`.
- **Persistance :** 2 fichiers JSON `0o600` (16 MiB chacun) + WAL temporaire `0o600` (plafond `catalogLimit + toolLimit + 1 MiB`) + `syncStudioDirectory` Unix.
- **Validation à la réouverture :** Vérification et rejeu automatique de tout WAL présent avant chargement (si WAL valide → finition idempotente `tool` puis `catalog` ; si WAL corrompu/checksum invalide → échec fail-closed) + vérification stricte de cohérence croisée Catalog↔Tool.
- **Audit :** Diffs et provenance Studio préservés des deux côtés de la transaction.
- **Récupération :** Reprise automatique déterministe sur crash entre l'écriture de `toolPath` et `catalogPath` (testée par injection de panne mid-commit) ; annulation propre du WAL en cas d'échec pré-rename sur `toolPath`.
- **Tests :** `product-runtime/studio-catalog/lot3_persistence_wal_test.go` (injection crash mid-commit + reopen recovery, nettoyage WAL sur échec pré-rename, rejet `catalogPath == toolPath`, WAL corrompu rejeté, `ErrToolOwnershipViolation`, concurrence multi-instance).
- **Limites :** Dépend de l'atomicité locale de `os.Rename` et `fsync` sur le même volume de fichiers ; pas de protocole 2PC réseau multi-nœuds.

## 6. Secret Reference Store (`FileSecretReferenceStore`)

- **Propriétaire métier :** Platform Settings (`CAP-SET-009` — références de secrets, handoffs externes `SET-02` et audit administratif).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write sous verrou exclusif).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.Mutex` (`FileSecretReferenceStore`, avec `sync.RWMutex` interne `InMemorySecretReferenceStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** `Version` monotone avec CAS obligatoire sur les transitions (`ErrVersionConflict`) ; génération d'IDs résistante au redémarrage (`generateRestartSafeID` = 96 bits CSPRNG + compteur atomique, `SET-03`) ; idempotence vérifiée sous verrou pour `ExternalOperationHandoff` (`SET-02`).
- **Transaction :** Atomique par snapshot complet incluant les `SecretReference`, les handoffs durables (`ExternalOperationHandoff`) et le journal d'audit (`AdministrativeAuditEvent`) ; aucune valeur secrète brute jamais écrite sur disque.
- **Persistance :** JSON strict borné (16 MiB — `maxSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncDirectory`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, détection de secrets bruts, intégrité des états/scopes/versions, validation stricte de `ExternalOperationHandoff` (unicité `IdempotencyKey` et `OutcomeID`, cohérence statut ↔ `ObservedOutcome`, `RecordObservedExternalOutcome` exigeant un handoff persisté préalable + `TechnicalOwnerAuthorizer`), propagation des erreurs de stockage (jamais masquées en `ErrNotFound`).
- **Audit :** Journal d'audit administratif atomique par opération (`SaveHandoffWithAudit`, `RecordHandoffOutcomeWithAudit`) avec corrélation et acteur technique vérifié.
- **Récupération :** Rollback mémoire sur erreur disque ; reprise complète des références, handoffs et audits après redémarrage ; libération noyau automatique du verrou en cas de crash ; IDs uniques après redémarrage.
- **Tests :** `product-runtime/platform-settings/lot3_persistence_handoffs_test.go` (`-race`, 2 instances, CAS, cycle complet handoff persisté + restart + rejet client-forged + concurrence idempotente, non-masquage des erreurs disque, non-éviction de verrou vivant).
- **Limites :** Stocke uniquement des références métadonnées et handoffs (jamais les secrets bruts, gérés par un vault externe non intégré) ; mono-hôte / FS local partagé.

## 7. Dependency Projection Store (`FileDependencyProjectionStore`)

- **Propriétaire métier :** Platform Settings (`CAP-SET-009` / `CAP-STD-015`, projections de santé et compatibilité des providers/runtimes/intégrations).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write sous verrou exclusif).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.Mutex` (`FileDependencyProjectionStore`, avec `sync.RWMutex` interne `InMemoryDependencyProjectionStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** `Version` monotone sur chaque `DependencyProjection` ; IDs d'audit résistants au redémarrage (`generateRestartSafeID`, `SET-03`).
- **Transaction :** Atomique par snapshot complet des projections de dépendances.
- **Persistance :** JSON strict borné (16 MiB — `maxSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncDirectory`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation des identifiants, types/états de dépendance, scopes tenant/env et horodatages `CheckedAt`/`ExpiresAt`.
- **Audit :** Événements d'audit liés aux mises à jour de projections avec acteur, scope et corrélation.
- **Récupération :** Reprise complète des projections après redémarrage sans perte ni collision d'ID ; libération noyau automatique du verrou sur crash.
- **Tests :** `product-runtime/platform-settings/lot3_persistence_handoffs_test.go` (`-race`, 2 instances, mises à jour concurrentes, restart, corruption contrôlée).
- **Limites :** Projections de santé en lecture côté consommateurs (Studio ne mute jamais Settings) ; mono-hôte / FS local partagé.

## 8. Search Job Store (`FileSearchJobStore`)

- **Propriétaire métier :** Investigate (`CAP-INV-002`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write sous verrou exclusif) + claim atomique `ExecutionOwner`.
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `fileMu sync.Mutex` (`FileSearchJobStore`, avec `sync.RWMutex` + `cancelMu sync.Mutex` internes `InMemorySearchJobStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** `Revision` monotone + transitions CAS (`CompareAndSwap`) et `ClaimExecution` atomique inter-instance.
- **Transaction :** Atomique par snapshot complet.
- **Persistance :** JSON strict borné (16 MiB — `maxSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncEventSearchDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation de la taille avant écriture, intégrité des identifiants/états/révisions/scopes.
- **Audit :** Provenance de requête, état d'exécution et propriété enregistrés par job.
- **Récupération :** Rollback mémoire sur erreur disque ; libération noyau automatique du verrou en cas de crash ; reprise d'état des jobs après redémarrage.
- **Tests :** `product-runtime/event-search/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, CAS concurrent, visibilité d'annulation inter-instance, non-éviction de verrou vivant).
- **Limites :** Borné à 16 MiB ; mono-hôte / FS local partagé.

## 9. Telemetry Store (`FileTelemetryEventStore`)

- **Propriétaire métier :** Investigate (`CAP-INV-002`, `CAP-INV-004` — lecture seule pour l'inspection).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write sous verrou exclusif).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `fileMu sync.Mutex` (`FileTelemetryEventStore`, avec `sync.RWMutex` interne `InMemoryTelemetryEventStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** Événements télémétriques append-only / immuables après ingestion, indexés par `(tenant, environment, source, event_id)`.
- **Transaction :** Atomique par snapshot complet.
- **Persistance :** JSON strict borné (16 MiB — `maxSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncEventSearchDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation des identifiants de scope, horodatages `OccurredAt`/`IngestedAt`, absence de doublons.
- **Audit :** Horodatage d'ingestion et source immuables.
- **Récupération :** Rollback mémoire sur erreur disque ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/event-search/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, ingestion concurrente sans perte).
- **Limites :** Stockage JSON local adapté au développement/tests et petits volumes (pas un moteur SIEM distribué à grande échelle).

## 10. Query Execution Store (`FileQueryExecutionStore`)

- **Propriétaire métier :** Investigate (`CAP-INV-002`, `CAP-INV-006`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write sous verrou exclusif).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `fileMu sync.Mutex` (`FileQueryExecutionStore`, avec `sync.RWMutex` interne `InMemoryQueryExecutionStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** Enregistrements d'exécution immuables identifiés par `(tenant, run_id)` avec provenance de requête et version.
- **Transaction :** Atomique par snapshot complet.
- **Persistance :** JSON strict borné (16 MiB — `maxSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncEventSearchDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation des identifiants, scopes et absence de doublons.
- **Audit :** Lie chaque exécution à son acteur, tenant, environnement, sources et horodatage.
- **Récupération :** Rollback mémoire sur erreur disque ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/event-search/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, enregistrement concurrent sans perte).
- **Limites :** Borné à 16 MiB ; mono-hôte / FS local partagé.

## 11. Case Store (`InvestigateCaseStore`)

- **Propriétaire métier :** Investigate (`CAP-INV-101`, `CAP-INV-102`, `CAP-INV-103`, `CAP-INV-104`, `CAP-INV-105`, `CAP-INV-107`, `CAP-INV-108`, `CAP-INV-109`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read et reload-before-write via `lockAndReload` sur l'ensemble des 28 sites de mutation/lecture).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.RWMutex` + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** `Revision` monotone + CAS (`ExpectedRevision` sur `mutateCase`/`SaveView`, revision check sur `ReviewAndQualify`/`ConfirmFinding`).
- **Transaction :** Atomique sur l'ensemble du graphe Investigate (Cases, SavedViews, Hypotheses, Entities, ObjectLinks, MergeProps, Artifacts, Evidence, Findings, Notifications).
- **Persistance :** JSON strict borné (4 MiB), `0o600`, `tmp.Sync()`, `os.Rename`, `syncCaseStoreDir`.
- **Validation à la réouverture :** Validation intégrale du graphe `INV-C10` : absence d'orphelins (Hypotheses, Entities, ObjectLinks, MergeProps, Artifacts, Evidence, Findings, Notifications), intégrité Artifact↔Evidence, Evidence qualifiée exigeant provenance + évaluation reviewer valide, Finding confirmé exigeant SoD (`ReviewerRef != AuthorRef` et `!= AgentRef`) + preuve qualifiée vivante (sauf `NeedsReReview`), absence de chevauchement support/contradiction, réciprocité et acyclité de supersession (Hypothesis, Evidence, Finding), acyclité des dérivations Artifact et fusions Entity, validité des extrémités d'ObjectLinks.
- **Audit :** `AuditTrail` par objet avec `AuditID` unique, acteur, capacité, cible et corrélation.
- **Récupération :** Rollback mémoire complet sur erreur disque ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/case-queue/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, CAS concurrent, 18 vecteurs de corruption `INV-C10`, non-éviction de verrou vivant/timeout).
- **Limites :** Borné à 4 MiB ; mono-hôte / FS local partagé ; `OPEN-014` et `OPEN-013` préservés ouverts.

## 12. Hunt Store (`FileHuntStore`)

- **Propriétaire métier :** Investigate (`CAP-INV-005`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write sous verrou exclusif).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `fileMu sync.Mutex` (`FileHuntStore`, avec `sync.RWMutex` interne `InMemoryHuntStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** `Revision` monotone vérifiée à chaque mutation CAS (`ErrHuntStoreConflict` / `ErrorHuntConflict`).
- **Transaction :** Atomique par snapshot complet.
- **Persistance :** JSON strict borné (16 MiB — `maxHuntSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncHuntDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation `INV-C10` du graphe de dérivation (appliquée à l'écriture sur `Create`/`CompareAndSwap` ET à la réouverture : `DerivedFromHuntID` existant, même tenant/env, acyclique, pas d'auto-dérivation), unicité des `AuditID`, cohérence `UpdatedAt >= CreatedAt`.
- **Audit :** `AuditTrail` complet sur chaque Hunt et chaque paquet de promotion.
- **Récupération :** Rollback mémoire sur erreur disque ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/hunt-management/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, CAS concurrent, validation à l'écriture et à la réouverture du graphe de dérivation/cycles/cross-env/audit/timestamps, non-éviction de verrou vivant).
- **Limites :** Borné à 16 MiB ; mono-hôte / FS local partagé.

## 13. Timeline Store (`FileTimelineEntryStore`)

- **Propriétaire métier :** Investigate (`CAP-INV-110`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write via `lockAndReload`).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.RWMutex` + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** `Revision` monotone + `Entry.Version` strictement croissant à chaque `CorrectEntry` (détection de concurrence via `ErrTimelineConflict`).
- **Transaction :** Atomique sur les entrées et paires de supersession (`orig` + `successor` écrits ensemble).
- **Persistance :** JSON strict borné (4 MiB — `maxTimelineStoreBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncTimelineDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation `INV-C10` : `AutoPromotedToEvidence == false`, `UpdatedAt >= CreatedAt`, unicité des `AuditID`, intégrité complète du graphe de supersession (existence, scope/Case identiques, réciprocité `Supersedes`↔`SupersededByID`, `Version` strictement croissant, acyclité).
- **Audit :** `AuditTrail` et `Disputes` non destructifs persistés par entrée.
- **Récupération :** Rollback mémoire atomique des paires de supersession ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/investigation-timeline/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, `CorrectEntry` concurrent, 8 vecteurs de corruption `INV-C10`, non-éviction de verrou vivant/timeout `ErrTimelineLockTimeout`).
- **Limites :** Borné à 4 MiB ; mono-hôte / FS local partagé ; n'émet jamais d'entrées `decision`/`response` (propriété Govern/Command).

## 14. Saved Query Asset Store (`FileSavedQueryAssetStore`)

- **Propriétaire métier :** Investigate (`CAP-INV-006`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write sous verrou exclusif sur les 10 méthodes de l'interface).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `fileMu sync.Mutex` (`FileSavedQueryAssetStore`, avec `sync.RWMutex` interne `InMemorySavedQueryAssetStore`) + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** `Revision` monotone + versions immuables d'assets + `CompareAndSwap` inter-instance.
- **Transaction :** Atomique sur l'asset, ses versions et ses liens d'exécution.
- **Persistance :** JSON strict borné (16 MiB — `maxAssetSnapshotBytes`), `0o600`, `tmp.Sync()`, `os.Rename`, `syncSavedQueryDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation `INV-C10` : absence de versions orphelines, cohérence/réciprocité/acyclicité du graphe de supersession, existence des versions référencées par chaque `ExecutionRunLink` vérifiée à l'écriture (`AppendExecutionLink`) ET à la réouverture.
- **Audit :** `AuditTrail` complet sur création, mise à jour, partage, archivage et exécution.
- **Récupération :** Rollback mémoire ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/saved-query-assets/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, CAS concurrent, validation écriture/réouverture versions orphelines/supersession/cycles/execution links, non-éviction de verrou vivant).
- **Limites :** Borné à 16 MiB ; mono-hôte / FS local partagé.

## 15. Source Schema Catalog (`FileSourceSchemaCatalog`)

- **Propriétaire métier :** Investigate / Workbench (`case-search-workbench`, adaptateur `savedquery.SourceSchemaCatalog`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read et reload-before-write sous verrou exclusif).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.RWMutex` + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** Enregistrement idempotent par `(tenant_ref, source_id)` avec révocation persistante immédiate (`RevokeSource`).
- **Transaction :** Atomique par snapshot complet.
- **Persistance :** JSON strict borné (1 MiB), `0o600`, `tmp.Sync()`, `os.Rename`, `syncWorkbenchDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, validation de chaque identifiant source/champ, rejet des doublons et états invalides.
- **Audit :** Révocations et changements de schéma immédiatement visibles à travers les instances.
- **Récupération :** Rollback mémoire sur erreur disque ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/case-search-workbench/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, enregistrement concurrent et visibilité immédiate de révocation, non-éviction de verrou vivant).
- **Limites :** Borné à 1 MiB ; mono-hôte / FS local partagé.

## 16. Command Store (`FileCommandStore`)

- **Propriétaire métier :** Command (`CAP-CMD-101`, `CAP-CMD-103`, `CAP-CMD-104`, `CAP-CMD-105`, `CAP-CMD-106`, `CAP-CMD-107`, `CAP-CMD-108`, `CAP-CMD-109`, `CAP-CMD-110`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read et reload-before-write via `lockAndReload` sur l'ensemble des services Command).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.RWMutex` + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** `Revision` monotone + CAS (`ExpectedRevision`) + horodatages générés sous verrou (garantissant la monotonie des trails d'audit sous forte concurrence).
- **Transaction :** Atomique sur l'ensemble des 8 collections Command (Incidents, Alerts, Tasks, SLAPolicies, CanonicalOwnership, SavedViews, Escalations, BulkJobs) avec validation complète avant écriture ET au rechargement.
- **Persistance :** JSON strict borné (4 MiB), `0o600`, `tmp.Sync()`, `os.Rename`, `syncCommandStoreDir`.
- **Validation à la réouverture :** Validation intégrale du graphe `CMD-11` : identités strictes, existence des cibles de liens (Alerts, SLAPolicies, Incident↔Task, Escalation→Target, CanonicalOwnership→Target, BulkJob→RetryParent), acyclité complète du DAG de dépendances Task, absence de chaînes/cycles de duplication Incident, cohérence des états terminaux (`CloseReason`/`Outcome`), monotonie des `AuditTrail`, intégrité des `OwnershipHistory` et `SLAPauses`, `UpdatedAt >= CreatedAt`.
- **Audit :** `AuditTrail` horodaté sous verrou sur chaque mutation Command.
- **Récupération :** Rollback mémoire complet sur erreur disque ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/work-queue/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, CAS concurrent, >30 vecteurs de corruption `CMD-11`, non-éviction de verrou vivant/timeout `ErrCommandLockTimeout`).
- **Limites :** Borné à 4 MiB ; mono-hôte / FS local partagé ; les previews bulk en vol restent éphémères par processus (TTL court) tant que les jobs exécutés sont persistés.

## 17. Workspace Case Bridge (`WorkspaceInvestigateCaseBridge`)

- **Propriétaire métier :** Hôte Command–Investigate (`product-runtime/command-investigate-host`, pont autorisé `CAP-CMD-106` ↔ `CAP-INV-110`).
- **Modèle de cohérence :** Linearizable per-store snapshot (reload-before-read/write via `lockAndReload`).
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé.
- **Mécanisme de verrouillage :** `sync.RWMutex` + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** Compteur séquentiel `NextSeq` persisté et synchronisé sous verrou inter-instance (garantissant zéro collision d'ID `case-cmd-N` entre instances concurrentes).
- **Transaction :** Atomique par snapshot complet.
- **Persistance :** JSON strict borné (1 MiB), `0o600`, `tmp.Sync()`, `os.Rename`, `syncHostStoreDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, `NextSeq >= 0`, unicité `(tenant, env, case_id)`, recalage de `NextSeq` sur les IDs existants.
- **Audit :** Révocations de Case immédiatement visibles entre instances (`ReadAuthorizedCaseSummary`, `AuthorizeCaseRead`, `ResolveSourceIdentity`).
- **Récupération :** Rollback mémoire + séquence en cas d'erreur disque ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/command-investigate-host/lot3_persistence_concurrency_test.go` (`-race`, allocation concurrente sans doublon sur 2 instances, révocation immédiate, non-éviction de verrou vivant).
- **Limites :** Borné à 1 MiB ; adaptateur hôte local de pontage (le registre canonique complet des Cases est `InvestigateCaseStore`).

## 18. Workspace Session Store (`WorkspaceSessionResolver` durable mode)

- **Propriétaire métier :** Hôte Command–Investigate (`CAP-SET-004`, `CTX-05`).
- **Modèle de cohérence :** Linearizable per-store snapshot en mode durable (`NewDurableWorkspaceSessionResolver`) ; strictement éphémère en mémoire en mode `NewWorkspaceSessionResolver()`.
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé en mode durable (1 seule instance en mode éphémère).
- **Mécanisme de verrouillage :** `sync.RWMutex` + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** Clé immuable par empreinte `SHA-256` du jeton ; réassignation interdite ; rotation atomique `RotateSession` (ancien révoqué + nouveau actif dans un seul commit) ; révocation permanente fail-closed.
- **Transaction :** Atomique par snapshot complet ; en cas d'erreur de verrouillage ou de persistance sur `RevokeSessionErr`, la révocation est immédiatement enregistrée dans le registre monotone `localRevoked` et fusionnée à chaque `loadLocked()` afin qu'aucun rechargement ultérieur ne puisse ressusciter le jeton.
- **Persistance :** JSON strict borné (4 MiB) contenant uniquement les digests `SHA-256` (jamais les jetons bruts), `0o600`, `tmp.Sync()`, `os.Rename`, `syncHostStoreDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, digests hexadécimaux 32 octets valides et uniques, scopes stricts non-wildcard, `ExpiresAt` non nul.
- **Audit :** Provenance de session vérifiée côté serveur ; révocation propagée immédiatement entre instances via reload-on-resolve.
- **Récupération :** Reprise complète des révocations et rotations après redémarrage ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/command-investigate-host/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, enregistrement/rotation/révocation immédiatement visibles, non-éviction de verrou vivant).
- **Limites :** Mono-hôte / FS local partagé ; en déploiement multi-hôtes distribué, doit être remplacé par un store de sessions distribué (IdP / Redis / RDBMS partagé).

## 19. Inspection Session Store (`VerifiedSessionResolver` durable mode)

- **Propriétaire métier :** Hôte Event Inspection (`product-runtime/event-inspection-host`, `CAP-SET-004`, `CTX-05`).
- **Modèle de cohérence :** Linearizable per-store snapshot en mode durable (`NewDurableVerifiedSessionResolver`) ; éphémère en mémoire en mode `NewVerifiedSessionResolver()`.
- **Nombre d'instances supportées :** Multi-instance sur système de fichiers local partagé en mode durable (1 seule instance en mode éphémère).
- **Mécanisme de verrouillage :** `sync.RWMutex` + verrou exclusif noyau OS sur `<path>.lock` (`0o600`, `flock(LOCK_EX|LOCK_NB)` Unix / `LockFileEx` Windows, `os.SameFile`, zéro éviction par TTL, libération automatique sur crash, timeout 10s).
- **Révisions :** Clé immuable par empreinte `SHA-256` ; rotation atomique préservant `(Principal, Tenant)` ; révocation permanente fail-closed.
- **Transaction :** Atomique par snapshot complet avec enregistrement fail-closed monotone `localRevoked` sur `RevokeSessionErr` (fusionné à chaque `loadLocked()`) empêchant toute résurrection après erreur disque/verrou transitoire.
- **Persistance :** JSON strict borné (4 MiB) contenant uniquement les digests `SHA-256`, `0o600`, `tmp.Sync()`, `os.Rename`, `syncInspectionStoreDir`.
- **Validation à la réouverture :** `DisallowUnknownFields`, schéma v1, digests valides/uniques, validation stricte de `AuthorizedEnvironments` sans synthèse silencieuse.
- **Audit :** Révocation et rotation propagées immédiatement sur toutes les instances partageant le fichier via reload-on-resolve.
- **Récupération :** Reprise complète des révocations après redémarrage ; libération noyau automatique du verrou en cas de crash.
- **Tests :** `product-runtime/event-inspection-host/lot3_persistence_concurrency_test.go` (`-race`, 2 instances, enregistrement/rotation/révocation immédiatement visibles, non-éviction de verrou vivant).
- **Limites :** Mono-hôte / FS local partagé ; pas de réplication réseau distribuée intégrée.
