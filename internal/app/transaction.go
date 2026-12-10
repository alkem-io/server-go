package app

import (
	"context"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/domain/profile"
	"github.com/alkem-io/server-go/internal/kind"
)

type Transaction interface {
	PostFactoryTx
	kind.Tx
	InspectAccess(context.Context, uuid.UUID, uuid.UUID, AccessInspectionSelection) (*AccessInspection, error)
	ReplayOutbox(context.Context, []int64, string) error
	PruneNotificationInbox(context.Context) (InboxPruneResult, error)
	GeocodeCandidates(context.Context, uuid.UUID, int32) ([]uuid.UUID, error)
	Audit() audit.Repository
	Posts() PostWriteRepository
	MembershipRoles() MembershipRoleRepository
	SpaceWrites() SpaceWriteRepository
	Attributes() AttributeRepository
	References() ReferenceRepository
	TemplateUse() TemplateUseRepository
	TemplateWrites() TemplateWriteRepository
	Credentials() credential.Repository
	Entities() entity.Repository
	Profiles() profile.Repository
	DocumentCreation() DocumentCreationRepository
	Documents() DocumentWriteRepository
}

// SnapshotTransactor runs one READ ONLY REPEATABLE READ transaction, taking no lock: a capture observes its source in one
// snapshot.
type SnapshotTransactor interface {
	WithSnapshot(ctx context.Context, fn func(context.Context, Transaction) error) error
}

// Transactor may retry the callback once after a deadlock; external effects belong in the outbox.
type Transactor interface {
	WithTx(context.Context, func(context.Context, Transaction) error) error
}
