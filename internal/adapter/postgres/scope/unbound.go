package scope

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
)

// Unbound exposes named queries that run without a bound actor.
type Unbound struct {
	q *sqlc.Queries
}

func (u Unbound) ReadActorAdmission(ctx context.Context, arg sqlc.ReadActorAdmissionParams) ([]sqlc.ReadActorAdmissionRow, error) {
	return u.q.ReadActorAdmission(ctx, arg)
}
func (u Unbound) ReadLinkedAdmission(ctx context.Context, arg sqlc.ReadLinkedAdmissionParams) (sqlc.ReadLinkedAdmissionRow, error) {
	return u.q.ReadLinkedAdmission(ctx, arg)
}

// ContentDocumentsOf reads the documents whose content the file is; the rows hold no verdict.
func (u Unbound) ContentDocumentsOf(ctx context.Context, file uuid.UUID) ([]uuid.UUID, error) {
	return u.q.ContentDocumentsOf(ctx, file)
}
func (u Unbound) LinkedActor(ctx context.Context, authenticationID uuid.UUID) (uuid.UUID, error) {
	return u.q.LinkedActorByKratosID(ctx, authenticationID)
}

func (u Unbound) IdentityCaptureBindings(ctx context.Context) ([]sqlc.IdentityCaptureBindingsRow, error) {
	return u.q.IdentityCaptureBindings(ctx)
}
func (u Unbound) IdentityCaptureBinding(ctx context.Context, external uuid.UUID) (sqlc.IdentityCaptureBindingRow, error) {
	return u.q.IdentityCaptureBinding(ctx, external)
}
func (u Unbound) IdentityCaptureBootstrap(ctx context.Context) (string, error) {
	return u.q.IdentityCaptureBootstrap(ctx)
}

func (u Unbound) CompleteIdentityCaptureBootstrap(ctx context.Context, arg sqlc.IdentityCaptureCompleteBootstrapParams) (bool, error) {
	return u.q.IdentityCaptureCompleteBootstrap(ctx, arg)
}

func (u Unbound) ClaimBlobReplicas(ctx context.Context, query sqlc.ClaimBlobReplicasParams) ([]sqlc.ClaimBlobReplicasRow, error) {
	return u.q.ClaimBlobReplicas(ctx, query)
}
func (u Unbound) ClaimingMatrixDeviceGrants(ctx context.Context, arg sqlc.ClaimingMatrixDeviceGrantsParams) ([]sqlc.ClaimingMatrixDeviceGrantsRow, error) {
	return u.q.ClaimingMatrixDeviceGrants(ctx, arg)
}
func (u Unbound) CurrentOutboxAttempts(ctx context.Context, ids []int64) ([]sqlc.CurrentOutboxAttemptsRow, error) {
	return u.q.CurrentOutboxAttempts(ctx, ids)
}
func (u Unbound) CurrentActorLifecycleIntent(ctx context.Context, arg sqlc.CurrentActorLifecycleIntentParams) (bool, error) {
	return u.q.CurrentActorLifecycleIntent(ctx, arg)
}

// NativeMatrixPeerPresence reads the actors the caller names; which ones it may see is decided before.
func (u Unbound) NativeMatrixPeerPresence(ctx context.Context, arg sqlc.NativeMatrixPeerPresenceParams) ([]sqlc.NativeMatrixPeerPresenceRow, error) {
	return u.q.NativeMatrixPeerPresence(ctx, arg)
}
func (u Unbound) FileStorageTargets(ctx context.Context) ([]sqlc.StorageTarget, error) {
	return u.q.FileStorageTargets(ctx, false)
}
func (u Unbound) LoadPublicConfig(ctx context.Context) ([]sqlc.LoadPublicConfigRow, error) {
	return u.q.LoadPublicConfig(ctx, []string{"outbox", "notification"})
}

func (u Unbound) ReadPublicAIEngines(ctx context.Context) ([]sqlc.ReadPublicAIEnginesRow, error) {
	return u.q.ReadPublicAIEngines(ctx)
}

func (u Unbound) EnabledVCSubjects(ctx context.Context) ([]sqlc.EnabledVCSubjectsRow, error) {
	return u.q.EnabledVCSubjects(ctx)
}

func (u Unbound) NotificationStartupPurposes(ctx context.Context, sources []string) ([]sqlc.NotificationStartupPurposesRow, error) {
	return u.q.NotificationStartupPurposes(ctx, sources)
}
func (u Unbound) NotificationPushBadge(ctx context.Context, recipient uuid.UUID, windowDays int32) (int64, error) {
	return u.q.NotificationPushBadge(ctx, sqlc.NotificationPushBadgeParams{Recipient: recipient, WindowDays: windowDays})
}
func (u Unbound) NotificationPushAdapters(ctx context.Context) ([]string, error) {
	return u.q.NotificationPushAdapters(ctx)
}
func (u Unbound) LoadFileProcessingPolicy(ctx context.Context) ([]byte, error) {
	return u.q.LoadFileProcessingPolicy(ctx)
}
func (u Unbound) LoadMetaDefinitions(ctx context.Context, profileSlots []string) ([]sqlc.LoadMetaDefinitionsRow, error) {
	return u.q.LoadMetaDefinitions(ctx, profileSlots)
}

func (u Unbound) LoadRegistryAttributeTypes(ctx context.Context) ([]sqlc.LoadRegistryAttributeTypesRow, error) {
	return u.q.LoadRegistryAttributeTypes(ctx)
}
func (u Unbound) LoadRegistryDirectReadRule(ctx context.Context, scope sqlc.LoadRegistryDirectReadRuleParams) (sqlc.AuthzPrivilege, error) {
	return u.q.LoadRegistryDirectReadRule(ctx, scope)
}
func (u Unbound) LoadRegistryTypeOptions(ctx context.Context, fieldPolicyTypes []string) ([]sqlc.LoadRegistryTypeOptionsRow, error) {
	return u.q.LoadRegistryTypeOptions(ctx, fieldPolicyTypes)
}
func (u Unbound) LoadRegistryFileStagingGrace(ctx context.Context) (*int32, error) {
	return u.q.LoadRegistryFileStagingGrace(ctx)
}
func (u Unbound) LoadRegistryOutboxKinds(ctx context.Context) ([]sqlc.LoadRegistryOutboxKindsRow, error) {
	return u.q.LoadRegistryOutboxKinds(ctx)
}
func (u Unbound) PendingOutbox(ctx context.Context, limit int32) ([]sqlc.PendingOutboxRow, error) {
	return u.q.PendingOutbox(ctx, limit)
}
func (u Unbound) MarkOutboxPublished(ctx context.Context, arg sqlc.MarkOutboxPublishedParams) (int64, error) {
	return u.q.MarkOutboxPublished(ctx, arg)
}

func (u Unbound) OIDCClientDeclarations(ctx context.Context) ([]sqlc.OIDCClientDeclarationsRow, error) {
	return u.q.OIDCClientDeclarations(ctx)
}
func (u Unbound) CachedFileBlobs(ctx context.Context, names []string) ([]sqlc.CachedFileBlobsRow, error) {
	return u.q.CachedFileBlobs(ctx, names)
}
func (u Unbound) ServiceActor(ctx context.Context, handle string) ([]uuid.UUID, error) {
	return u.q.ServiceActor(ctx, handle)
}
func (u Unbound) SweepNotificationPartitions(ctx context.Context) error {
	return u.q.SweepNotificationPartitions(ctx)
}

func (u Unbound) DownloadFile(ctx context.Context, input sqlc.DownloadFileParams) ([]sqlc.DownloadFileRow, error) {
	return u.q.DownloadFile(ctx, input)
}

func (u Unbound) BlobReadTargets(ctx context.Context, hash []byte) ([]string, error) {
	return u.q.BlobReadTargets(ctx, hash)
}

func (u Unbound) LegacyFileByID(ctx context.Context, id uuid.UUID) (sqlc.File, error) {
	return u.q.LegacyFileByID(ctx, id)
}

func (u Unbound) LegacyBlobByHash(ctx context.Context, hash []byte) (sqlc.LegacyBlobByHashRow, error) {
	return u.q.LegacyBlobByHash(ctx, hash)
}

func (u Unbound) SnapshotWOPIAccessTokens(ctx context.Context, now time.Time) ([]sqlc.SnapshotWOPIAccessTokensRow, error) {
	return u.q.SnapshotWOPIAccessTokens(ctx, now)
}

func (u Unbound) DeleteWOPIAccessTokens(ctx context.Context, ids []uuid.UUID) error {
	return u.q.DeleteWOPIAccessTokens(ctx, ids)
}
