package app

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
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
		DirectoryActorKeys(ctx context.Context, ids []uuid.UUID, query DirectoryQuery) ([]uuid.UUID, error)
		PlatformFieldReader
	}
	Reader       SubtreeRepository
	MentionRooms interface {
		RoomMentionCandidates(context.Context, uuid.UUID, string, *DirectoryCursor, int32) (bool, []RoomMentionCandidate, error)
	}
}

func (d *ActorDirectory) Actors(ctx context.Context, ids []uuid.UUID, types []string, terms *string, first int, after *string, selection SpaceSelection) (*DirectoryPage, error) {
	maxFirst := actorsPageLimit
	if ids != nil {
		maxFirst = actorFacesByIDLimit
	}
	limit, err := clampPage(&first, maxFirst)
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

// actorFacesByID faces a batch that fits its page at once. A larger batch is ordered by its creation keys first and faced
// in spans of the page size doubling until the page is full or the ids end, each face deciding its own row.
func (d *ActorDirectory) actorFacesByID(ctx context.Context, ids []uuid.UUID, query DirectoryQuery, selection SpaceSelection) (*DirectoryPage, error) {
	page := &DirectoryPage{HasPrevious: query.After != nil, Headers: BootDocument{}}
	if len(ids) == 0 {
		return page, nil
	}
	compare := func(a, b DirectoryCursor) int {
		return cmp.Or(a.At.Compare(b.At), slices.Compare(a.ID[:], b.ID[:]))
	}
	err := d.Reader.WithReadScope(ctx, func(ctx context.Context) (err error) {
		if len(ids) >= int(query.Limit) {
			if ids, err = d.Repo.DirectoryActorKeys(ctx, ids, query); err != nil {
				return err
			}
		}
		hi := 0 // the scan position over the ids stays inside the round
		page.Rows, page.HasNext, err = CollectPage(ctx, int(query.Limit)-1, func(ctx context.Context, span int) (RoundRead[DirectoryCursor], error) {
			part := ids[hi:min(hi+span, len(ids))]
			hi += len(part)
			read := RoundRead[DirectoryCursor]{Read: len(part), Done: hi == len(ids)}
			faces, err := faceBatch(ctx, d.Repo, d.Reader, nil, part, selection)
			if err != nil {
				return read, err
			}
			maps.Copy(page.Headers, faces)
			for _, id := range part {
				h := faces.Actor(id)
				if h == nil || !h.OwnIdentity && !h.FaceVisible() || query.Types != nil && !slices.Contains(query.Types, h.Type) {
					continue
				}
				if row := (DirectoryCursor{At: h.CreatedAt, ID: id}); query.After == nil || compare(row, *query.After) > 0 {
					read.Rows = append(read.Rows, row)
				}
			}
			return read, nil
		})
		// a batch below the page size is one round in the order given: the page is its sorted distinct rows
		slices.SortFunc(page.Rows, compare)
		page.Rows = slices.Compact(page.Rows)
		return err
	})
	return page, err
}
