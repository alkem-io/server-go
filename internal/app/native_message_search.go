package app

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
)

type SearchMessage struct {
	ID, RoomID, RevisionID uuid.UUID
	OriginServerTS         int64
	Body                   string
}

type MessageSearchHit struct {
	SearchMessage
	Highlights []string
}

type MessageSearchIndex interface {
	ServesCurrent(context.Context) (bool, error)
	RankMessages(context.Context, MessageSearchQuery, []uuid.UUID) ([]MessageSearchHit, error)
}

type MessageSearchRepo interface {
	WithReadScope(context.Context, func(context.Context) error) error
	ProjectedNodes(context.Context, ProjectionQuery) ([]ProjectedNode, error)
	SearchMessages(context.Context, []uuid.UUID) ([]SearchMessage, error)
	SearchMessageContexts(context.Context, []SearchMessage, int, int) (map[uuid.UUID]RoomContextPage, error)
}

type MessageSearch struct {
	Index    MessageSearchIndex
	Repo     MessageSearchRepo
	Profiles NativeSyncProfiles
}

type MessageSearchQuery struct {
	Term            string
	Rooms, Excludes []uuid.UUID
	Limit           int
	Before, After   int
	// WithContext asks for each hit's context; WithProfiles for the faces of that context's senders.
	WithContext, WithProfiles bool
	CursorTS                  int64
	CursorID                  uuid.UUID
}

type MessageSearchPage struct {
	Hits     []MessageSearchHit
	Contexts map[uuid.UUID]RoomContextPage
	Profiles map[uuid.UUID]SyncProfile
	Rooms    []uuid.UUID // the exposed rooms this page searched
	Count    int
	More     bool
}

func (s MessageSearch) Search(ctx context.Context, req MessageSearchQuery) (MessageSearchPage, error) {
	var result MessageSearchPage
	if s.Index == nil {
		return result, domain.ErrUnavailable
	}
	current, err := s.Index.ServesCurrent(ctx)
	if err != nil {
		return result, fmt.Errorf("matrix search alias: %w", err)
	}
	if !current {
		return result, domain.ErrUnavailable
	}
	actor := VerdictActor(ctx)
	// A room filter names the rooms; without one, search covers what a sync naming no room carries: the reader's chats.
	scope := ProjectionQuery{ActorID: actor, IDs: req.Rooms}
	if req.Rooms == nil {
		scope.ConversationRooms = []uuid.UUID{}
	}
	nodes, err := s.Repo.ProjectedNodes(ctx, scope)
	if err != nil {
		return result, err
	}
	rooms := exposedMessageRooms(nodes, req.Excludes)
	if len(rooms) == 0 {
		return result, nil
	}
	result.Rooms, result.Contexts, result.Profiles = rooms, map[uuid.UUID]RoomContextPage{}, map[uuid.UUID]SyncProfile{}
	// The index answers a window of at most SearchRankLimit candidates after the cursor and no total (track_total_hits
	// is off): a shorter window proves the candidates have ended, a full one only that more may follow, and whether a
	// candidate is live (stored at the indexed revision, in a room the reader sees) only the database knows. So the page
	// fills from window after window, each read after the last candidate of the one before, until a live hit beyond the
	// page proves More or a short window ends the list. That scan position never leaves the request: the next page
	// starts after the last served hit, so neither an empty page nor a refused event anchors a cursor.
	for {
		ranks, err := s.Index.RankMessages(ctx, req, rooms)
		if err != nil || len(ranks) == 0 {
			return result, err
		}
		err = s.Repo.WithReadScope(ctx, func(ctx context.Context) error {
			return s.admit(ctx, req, ranks, &result)
		})
		if err != nil || result.More || len(ranks) < SearchRankLimit {
			return result, err
		}
		last := ranks[len(ranks)-1]
		req.CursorTS, req.CursorID = last.OriginServerTS, last.ID
	}
}

func exposedMessageRooms(nodes []ProjectedNode, excludes []uuid.UUID) []uuid.UUID {
	rooms := make([]uuid.UUID, 0, len(nodes))
	for _, node := range nodes {
		if !node.IsSpace && node.Readable && node.Joined && !slices.Contains(excludes, node.ID) {
			rooms = append(rooms, node.ID)
		}
	}
	return rooms
}

func (s MessageSearch) admit(ctx context.Context, req MessageSearchQuery, ranked []MessageSearchHit, page *MessageSearchPage) error {
	byID, err := s.visibleMessageRows(ctx, ranked)
	if err != nil {
		return err
	}
	var selected []SearchMessage
	for _, hit := range ranked {
		row, live := byID[hit.ID]
		if !live || row.RoomID != hit.RoomID || row.RevisionID != hit.RevisionID {
			continue
		}
		page.Count++
		if len(page.Hits) == req.Limit {
			page.More = true
			continue
		}
		page.Hits = append(page.Hits, hit)
		selected = append(selected, row)
	}
	if len(selected) == 0 {
		return nil
	}
	// Each window's hits take their context and faces from the snapshot that admitted them.
	contexts, err := s.Repo.SearchMessageContexts(ctx, selected, min(req.Before, contextLimit), min(req.After, contextLimit))
	if err != nil {
		return err
	}
	maps.Copy(page.Contexts, contexts)
	if !req.WithProfiles {
		return nil
	}
	var events []MessageView
	for _, around := range contexts {
		events = append(append(append(events, around.Event), around.Before...), around.After...)
	}
	profiles, err := s.Profiles.Profiles(ctx, VerdictActor(ctx), timelineSenders(events))
	maps.Copy(page.Profiles, profiles)
	return err
}

func (s MessageSearch) visibleMessageRows(ctx context.Context, ranked []MessageSearchHit) (map[uuid.UUID]SearchMessage, error) {
	var rooms []uuid.UUID
	roomSet := map[uuid.UUID]bool{}
	for _, hit := range ranked {
		if !roomSet[hit.RoomID] {
			roomSet[hit.RoomID] = true
			rooms = append(rooms, hit.RoomID)
		}
	}
	nodes, err := s.Repo.ProjectedNodes(ctx, ProjectionQuery{ActorID: VerdictActor(ctx), IDs: rooms})
	if err != nil {
		return nil, err
	}
	allowed := map[uuid.UUID]bool{}
	for _, room := range exposedMessageRooms(nodes, nil) {
		allowed[room] = true
	}
	var ids []uuid.UUID
	for _, hit := range ranked {
		if allowed[hit.RoomID] {
			ids = append(ids, hit.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	current, err := s.Repo.SearchMessages(ctx, ids)
	if err != nil {
		return nil, err
	}
	byID := make(map[uuid.UUID]SearchMessage, len(current))
	for _, row := range current {
		byID[row.ID] = row
	}
	return byID, nil
}
