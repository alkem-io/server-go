package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// ActorAdminRepository is the outbound port for platform-level actor and space listings.
// Implemented by *postgres.Store; consumed by ActorAdminService.
type ActorAdminRepository interface {
	SubtreeRepository
	PlatformFieldReader
	// ListActorsAdmin authorizes the requested kinds and redacts PII in the listing statement.
	ListActorsAdmin(ctx context.Context, filter ActorAdminFilter, first int, after *ActorAdminCursor) (rows []ActorAdminRow, total int, err error)
	// ListableActorKinds maps each kind the admin directory lists to the platform privilege listing it needs: a kind is
	// listable exactly when the registry declares that privilege for it.
	ListableActorKinds(ctx context.Context) (map[AuthorizationEntityType]AuthorizationPrivilege, error)
}

// ActorAdminFilter holds caller-supplied filter predicates for the admin listing.
type ActorAdminFilter struct {
	Types                                 []AuthorizationEntityType
	Terms, Email, Verification, Status    *string
	NameOrEmail                           *string
	OldestFirst                           bool
	PlatformRole, DiscoveryScope          *string
	HasAccount, Listed, CanAcceptTransfer *bool
	Total                                 bool // totalCount is selected: the listing statement counts the cursor-free matches
}

// ActorAdminCursor keys ordinary admin results by handle and explicit admin pages by creation time.
type ActorAdminCursor struct {
	Handle    string
	ID        uuid.UUID
	CreatedAt *time.Time `json:",omitempty"`
}

// ActorAdminRow is one row from the admin listing query.
type ActorAdminRow struct {
	ID                uuid.UUID
	EntityType        string
	Handle            string
	CreatedAt         time.Time
	DisplayName       string
	Tagline           *string
	Description       *string
	Email             *string
	VerificationState *string
	AgentKind         *string
}

// ActorAdminPage is the paginated result of ListActorsAdmin.
type ActorAdminPage struct {
	Rows        []ActorAdminRow
	Headers     BootDocument
	TotalCount  int
	HasNext     bool
	HasPrevious bool
}

func (c ActorAdminCursor) Encode() (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("actor cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ActorAdminService lists actors for platform admin use cases.
// The registry declares a distinct platform list question for each actor kind.
type ActorAdminService struct {
	Repo ActorAdminRepository
}

// ListActors requires every listed kind's declared platform question.
// Email is populated per user only where the caller holds READ_USER_PII on that user.
func (s *ActorAdminService) ListActors(ctx context.Context, filter ActorAdminFilter, first int, after *string, selection SpaceSelection) (*ActorAdminPage, error) {
	if first < 1 {
		return nil, domain.ErrInvalid
	}
	first = min(first, actorAdminPageLimit)
	listable, err := s.Repo.ListableActorKinds(ctx)
	if err != nil {
		return nil, fmt.Errorf("listableActorKinds: %w", err)
	}
	if filter.Types, err = listedKinds(filter.Types, listable); err != nil {
		return nil, err
	}
	return readDocument(ctx, s.Repo, func(ctx context.Context) (*ActorAdminPage, error) {
		var cur *ActorAdminCursor
		if after != nil {
			b, err := base64.RawURLEncoding.DecodeString(*after)
			if err != nil {
				return nil, domain.ErrInvalid
			}
			var c ActorAdminCursor
			if err := json.Unmarshal(b, &c); err != nil || c.ID == uuid.Nil || (c.CreatedAt != nil) != filter.OldestFirst {
				return nil, domain.ErrInvalid
			}
			cur = &c
		}
		rows, total, err := s.Repo.ListActorsAdmin(ctx, filter, first+1, cur)
		if err != nil {
			return nil, fmt.Errorf("listActorsAdmin: %w", err)
		}
		page := &ActorAdminPage{HasPrevious: after != nil, TotalCount: total}
		page.HasNext = len(rows) > first
		if page.HasNext {
			rows = rows[:first]
		}
		page.Rows = rows
		ids := make([]uuid.UUID, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		page.Headers, err = faceBatch(ctx, s.Repo, s.Repo, nil, ids, selection)
		return page, err
	})
}

// listedKinds resolves the kinds a listing covers: the requested ones, or every listable kind when none is requested.
// A kind the registry does not declare listable is refused, never silently empty.
func listedKinds(requested []AuthorizationEntityType, listable map[AuthorizationEntityType]AuthorizationPrivilege) ([]AuthorizationEntityType, error) {
	if len(requested) == 0 {
		kinds := make([]AuthorizationEntityType, 0, len(listable))
		for kind, privilege := range listable {
			if privilege == "" {
				return nil, fmt.Errorf("actor type %q has no list question: %w", kind, domain.ErrInvalid)
			}
			kinds = append(kinds, kind)
		}
		slices.Sort(kinds)
		return kinds, nil
	}
	for _, kind := range requested {
		if privilege, ok := listable[kind]; !ok || privilege == "" {
			return nil, fmt.Errorf("actor type %q is not listable: %w", kind, domain.ErrInvalid)
		}
	}
	return requested, nil
}
