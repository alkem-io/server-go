package app

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/domain"
)

type directoryScopeKey struct{}

type directoryRepository struct {
	ActorAdminRepository
	questions map[AuthorizationEntityType]AuthorizationPrivilege
	rows      []ActorAdminRow
	total     int
	err       error
	filter    ActorAdminFilter
	after     *ActorAdminCursor
	first     int
	listed    int
	faces     []uuid.UUID
}

func (r *directoryRepository) ListableActorKinds(context.Context) (map[AuthorizationEntityType]AuthorizationPrivilege, error) {
	return r.questions, nil
}
func (r *directoryRepository) ReadSubtreePage(_ context.Context, query SubtreeQuery, _ *uuid.UUID, _ *string, _ int) (*SubtreeListing, error) {
	r.faces = append(r.faces, query.Actors...)
	return &SubtreeListing{Headers: BootDocument{}}, nil
}
func (r *directoryRepository) WithReadScope(ctx context.Context, read func(context.Context) error) error {
	return read(context.WithValue(ctx, directoryScopeKey{}, struct{}{}))
}
func (r *directoryRepository) ListActorsAdmin(ctx context.Context, filter ActorAdminFilter, first int, after *ActorAdminCursor) ([]ActorAdminRow, bool, int, error) {
	if ctx.Value(directoryScopeKey{}) == nil {
		return nil, false, 0, domain.ErrInvalid
	}
	r.listed++
	r.filter = filter
	r.first = first
	r.after = after
	return append([]ActorAdminRow(nil), r.rows[:min(first, len(r.rows))]...), len(r.rows) > first, r.total, r.err
}

func TestActorDirectoryUsesCheckedListingResultInReadScope(t *testing.T) {
	id := uuid.New()
	cursor, err := (ActorAdminCursor{Handle: "before", ID: uuid.New()}).Encode()
	require.NoError(t, err)
	repo := &directoryRepository{questions: map[AuthorizationEntityType]AuthorizationPrivilege{"user": "PLATFORM_LIST_USERS", "organization": "PLATFORM_LIST_ORGANIZATIONS"}, rows: []ActorAdminRow{{ID: id}, {ID: uuid.New()}}, total: 3}
	service := ActorAdminService{Repo: repo}
	page, err := service.ListActors(context.Background(), ActorAdminFilter{}, 1, &cursor, SpaceSelection{})
	require.NoError(t, err)
	require.Equal(t, []AuthorizationEntityType{"organization", "user"}, repo.filter.Types)
	require.Equal(t, 1, repo.first, "the store is asked for the page; it says itself whether a row follows")
	require.Equal(t, "before", repo.after.Handle)
	require.Equal(t, 1, repo.listed)
	require.Len(t, page.Rows, 1)
	require.Equal(t, id, page.Rows[0].ID)
	require.Equal(t, []uuid.UUID{id}, repo.faces, "the page's faces are read without admin")
	require.Nil(t, page.Rows[0].Email)
	require.Equal(t, 3, page.TotalCount)
	require.True(t, page.HasNext)
	require.True(t, page.HasPrevious)

	repo.rows = nil
	page, err = service.ListActors(context.Background(), ActorAdminFilter{Types: []AuthorizationEntityType{"user"}}, 10, nil, SpaceSelection{})
	require.NoError(t, err)
	require.Empty(t, page.Rows)
	repo.err = domain.ErrForbidden
	page, err = service.ListActors(context.Background(), ActorAdminFilter{Types: []AuthorizationEntityType{"user"}}, 10, nil, SpaceSelection{})
	require.ErrorIs(t, err, domain.ErrForbidden)
	require.Nil(t, page)
}

func TestActorDirectoryRefusesUndeclaredKindAndMalformedCursor(t *testing.T) {
	repo := &directoryRepository{questions: map[AuthorizationEntityType]AuthorizationPrivilege{"user": "PLATFORM_LIST_USERS"}}
	service := ActorAdminService{Repo: repo}
	_, err := service.ListActors(context.Background(), ActorAdminFilter{Types: []AuthorizationEntityType{"unknown"}}, 10, nil, SpaceSelection{})
	require.ErrorIs(t, err, domain.ErrInvalid)
	cursor := "invalid"
	_, err = service.ListActors(context.Background(), ActorAdminFilter{}, 10, &cursor, SpaceSelection{})
	require.ErrorIs(t, err, domain.ErrInvalid)
	repo.questions["user"] = ""
	_, err = service.ListActors(context.Background(), ActorAdminFilter{}, 10, nil, SpaceSelection{})
	require.ErrorIs(t, err, domain.ErrInvalid)
	require.Zero(t, repo.listed)
}

func TestActorDirectoryPreservesTypedRequestedKindOrder(t *testing.T) {
	repo := &directoryRepository{questions: map[AuthorizationEntityType]AuthorizationPrivilege{
		"user": "PLATFORM_LIST_USERS", "organization": "PLATFORM_LIST_ORGANIZATIONS",
	}}
	requested := []AuthorizationEntityType{"organization", "user", "organization"}
	service := ActorAdminService{Repo: repo}
	_, err := service.ListActors(context.Background(), ActorAdminFilter{Types: requested}, 10, nil, SpaceSelection{})
	require.NoError(t, err)
	require.Equal(t, requested, repo.filter.Types)
	require.Equal(t, 1, repo.listed)
}
