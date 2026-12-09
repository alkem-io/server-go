package app

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

// DirectoryQuery is one page of the ordinary directory: the asked kinds, a display-name substring, a keyset cursor.
type DirectoryQuery struct {
	Types []string
	Terms *string
	After *DirectoryCursor
	Limit int32
}

// DirectoryCursor is a directory row's place in creation order, and its opaque cursor.
type DirectoryCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

func (c DirectoryCursor) String() string { return encodeJSONCursor(c) }

func parseDirectoryCursor(after string) (*DirectoryCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(after)
	var cursor DirectoryCursor
	if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == uuid.Nil {
		return nil, domain.ErrInvalid
	}
	return &cursor, nil
}

// DirectoryPage is a directory page's rows in creation order and their faces.
type DirectoryPage struct {
	Rows                 []DirectoryCursor
	Headers              BootDocument
	HasNext, HasPrevious bool
	GuestNames           map[uuid.UUID]string
}

// ActorDirectory is Query.actors' ordinary directory: READ_USERS on the platform is its one gate
// (legacy usersPaginated), its rows the repository's, each face by its own verdict on the shared statement.
type ActorDirectory struct {
	Repo interface {
		DirectoryActors(ctx context.Context, query DirectoryQuery) (bool, []DirectoryCursor, error)
		PlatformFieldReader
	}
	Reader       SubtreeRepository
	MentionRooms interface {
		RoomMentionCandidates(context.Context, uuid.UUID, string, *DirectoryCursor, int32) (bool, []RoomMentionCandidate, error)
	}
}

func (d *ActorDirectory) Actors(ctx context.Context, ids []uuid.UUID, types []string, terms *string, first int, after *string, selection SpaceSelection) (*DirectoryPage, error) {
	maxFirst := pageMax
	if ids != nil {
		maxFirst = actorFacesByIDLimit
	}
	limit, err := clampPage(first, maxFirst)
	if err != nil {
		return nil, err
	}
	query := DirectoryQuery{Types: types, Terms: terms, Limit: limit}
	if after != nil {
		query.After, err = parseDirectoryCursor(*after)
		if err != nil {
			return nil, err
		}
	}
	if ids != nil {
		return d.actorFacesByID(ctx, ids, query, selection)
	}
	page := &DirectoryPage{HasPrevious: after != nil, Headers: BootDocument{}}
	err = d.Reader.WithReadScope(ctx, func(ctx context.Context) error {
		allowed, rows, err := d.Repo.DirectoryActors(ctx, query)
		switch {
		case err != nil:
			return err
		case !allowed:
			return domain.ErrForbidden
		}
		if page.HasNext = len(rows) == int(limit); page.HasNext {
			rows = rows[:limit-1]
		}
		if page.Rows = rows; len(rows) == 0 {
			return nil
		}
		ids := make([]uuid.UUID, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		page.Headers, err = faceBatch(ctx, d.Repo, d.Reader, nil, ids, selection)
		return err
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func (d *ActorDirectory) actorFacesByID(ctx context.Context, ids []uuid.UUID, query DirectoryQuery, selection SpaceSelection) (*DirectoryPage, error) {
	if len(ids) > actorFacesByIDLimit {
		return nil, domain.ErrInvalid
	}
	page := &DirectoryPage{HasPrevious: query.After != nil}
	if len(ids) == 0 {
		return page, nil
	}
	err := d.Reader.WithReadScope(ctx, func(ctx context.Context) (err error) {
		page.Headers, err = faceBatch(ctx, d.Repo, d.Reader, nil, ids, selection)
		return err
	})
	if err != nil {
		return nil, err
	}
	compare := func(a, b DirectoryCursor) int {
		return cmp.Or(a.At.Compare(b.At), slices.Compare(a.ID[:], b.ID[:]))
	}
	for _, id := range ids {
		h := page.Headers.Actor(id)
		if h == nil || !h.OwnIdentity && !h.FaceVisible() || query.Types != nil && !slices.Contains(query.Types, h.Type) {
			continue
		}
		row := DirectoryCursor{At: h.CreatedAt, ID: id}
		if query.After == nil || compare(row, *query.After) > 0 {
			page.Rows = append(page.Rows, row)
		}
	}
	slices.SortFunc(page.Rows, compare)
	page.Rows = slices.Compact(page.Rows)
	page.HasNext = len(page.Rows) >= int(query.Limit)
	page.Rows = page.Rows[:min(len(page.Rows), int(query.Limit)-1)]
	return page, nil
}
