package matrixclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

type hierarchyReader interface {
	Hierarchy(context.Context, app.HierarchyQuery) (*app.HierarchyPage, error)
}

type hierarchySelection struct {
	Actor     uuid.UUID `json:"a"`
	Root      uuid.UUID `json:"r"`
	Depth     int       `json:"d"`
	Suggested bool      `json:"s"`
}

type hierarchyCursor struct {
	hierarchySelection
	After uuid.UUID `json:"p"`
}

const tokenHierarchy = "h"

func (s *SyncRoutes) HierarchyRoutes(reader hierarchyReader) func(chi.Router) {
	return func(r chi.Router) {
		r.Get("/v1/rooms/{roomId}/hierarchy", func(w http.ResponseWriter, r *http.Request) {
			s.hierarchy(w, r, reader)
		})
	}
}

func (s *SyncRoutes) hierarchy(w http.ResponseWriter, r *http.Request, reader hierarchyReader) {
	sess, ok := s.session(w, r)
	if !ok {
		return
	}
	root, err := s.IDs.ParseRoom(PathParam(r, "roomId"))
	if err != nil {
		WriteError(w, InvalidParam("room ID"))
		return
	}
	q, err := s.hierarchyQuery(sess.ActorID, root, r.URL.Query())
	if err != nil {
		WriteError(w, err)
		return
	}
	page, err := reader.Hierarchy(r.Context(), q)
	switch {
	case errors.Is(err, app.ErrHierarchyAnchorGone):
		WriteError(w, InvalidParam("pagination anchor is no longer visible"))
	case errors.Is(err, domain.ErrNotFound), errors.Is(err, domain.ErrForbidden):
		WriteError(w, NotFound("room not found"))
	case err != nil:
		s.fail(w, "read room hierarchy", err)
	default:
		s.writeHierarchy(w, page, q)
	}
}

func (s *SyncRoutes) hierarchyQuery(actor, root uuid.UUID, values url.Values) (app.HierarchyQuery, error) {
	q := app.HierarchyQuery{ActorID: actor, RootID: root, MaxDepth: -1}
	if depth := values.Get("max_depth"); depth != "" {
		n, err := strconv.Atoi(depth)
		if err != nil || n < 0 {
			return q, InvalidParam("max_depth")
		}
		q.MaxDepth = n
	}
	if limit := values.Get("limit"); limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n <= 0 {
			return q, InvalidParam("limit")
		}
		q.Limit = n
	}
	switch values.Get("suggested_only") {
	case "true":
		q.SuggestedOnly = true
	case "", "false":
	default:
		return q, InvalidParam("suggested_only")
	}
	if from := values.Get("from"); from != "" {
		var cursor hierarchyCursor
		if s.Tokens.open(from, tokenHierarchy, &cursor) != nil || cursor.hierarchySelection != selectionOf(q) || cursor.After == uuid.Nil {
			return q, InvalidParam("from")
		}
		q.After = &cursor.After
	}
	return q, nil
}

func selectionOf(q app.HierarchyQuery) hierarchySelection {
	return hierarchySelection{Actor: q.ActorID, Root: q.RootID, Depth: q.MaxDepth, Suggested: q.SuggestedOnly}
}

func (s *SyncRoutes) writeHierarchy(w http.ResponseWriter, page *app.HierarchyPage, q app.HierarchyQuery) {
	rooms := make([]map[string]any, len(page.Rooms))
	for i, room := range page.Rooms {
		rooms[i] = s.hierarchyRoom(room)
	}
	body := map[string]any{"rooms": rooms}
	if page.Next != nil {
		next, err := s.Tokens.seal(tokenHierarchy, hierarchyCursor{hierarchySelection: selectionOf(q), After: *page.Next})
		if err != nil {
			s.fail(w, "seal hierarchy continuation", err)
			return
		}
		body["next_batch"] = next
	}
	WriteJSON(w, http.StatusOK, body)
}

func (s *SyncRoutes) hierarchyRoom(room app.HierarchyRoom) map[string]any {
	node := room.Node
	children := make([]map[string]any, len(room.Children))
	for i, child := range room.Children {
		children[i] = map[string]any{
			"type": "m.space.child", "state_key": s.IDs.Room(child), "sender": s.IDs.User(s.IDs.System),
			"origin_server_ts": node.CreatedAt.UnixMilli(), "content": spaceChildContent(s.IDs.Server),
		}
	}
	out := map[string]any{
		"room_id": s.IDs.Room(node.ID), "room_version": nativeRoomVersion, "children_state": children,
		"num_joined_members": room.JoinedCount, "join_rule": "invite", "guest_can_join": false,
		"world_readable": room.WorldReadable,
	}
	if room.IsSpace {
		out["room_type"] = "m.space"
	}
	if node.Name != "" {
		out["name"] = node.Name
	}
	if node.Topic != "" {
		out["topic"] = node.Topic
	}
	if node.AvatarReadable && node.AvatarLocatorID != nil {
		out["avatar_url"] = s.IDs.Media(*node.AvatarLocatorID)
	}
	return out
}
