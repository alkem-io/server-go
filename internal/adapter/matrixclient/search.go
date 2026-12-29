package matrixclient

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

const (
	matrixSearchToken = "message-search"
	// defaultSearchContext is the Matrix default for a limit omitted inside event_context.
	defaultSearchContext = 5
)

type searchCursor struct {
	Actor uuid.UUID              `json:"actor"`
	Query app.MessageSearchQuery `json:"query"`
	TS    int64                  `json:"timestamp"`
	ID    uuid.UUID              `json:"id"`
	// Seen counts, by room, the results already returned in this chain.
	Seen map[uuid.UUID]int `json:"seen"`
}

// A search names its own page maximum like the other Matrix lists: 500 results, a larger filter limit is a full page and a next_batch.
const searchPageLimit = 500

// The events around a hit are a sub-list of each result, not a page with a continuation token, so each side keeps its own
// maximum at the old 100 (a larger request is served as 100, never refused) until the user decides a number (#237).
const (
	searchContextBeforeLimit = 100
	searchContextAfterLimit  = 100
)

func (s *SyncRoutes) MessageSearch(service *app.MessageSearch) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.serveMessageSearch(w, r, service)
	}
}

func (s *SyncRoutes) serveMessageSearch(w http.ResponseWriter, r *http.Request, service *app.MessageSearch) {
	ctx, session, err := verifiedWriteContext(r.Context())
	if err != nil {
		WriteError(w, err)
		return
	}
	query, err := s.messageSearchQuery(w, r)
	if err != nil {
		WriteError(w, err)
		return
	}
	cursor := searchCursor{Actor: session.ActorID, Query: query, Seen: map[uuid.UUID]int{}}
	if token := r.URL.Query().Get("next_batch"); token != "" {
		var previous searchCursor
		if s.Tokens.open(token, matrixSearchToken, &previous) != nil ||
			previous.Actor != session.ActorID || !sameMatrixSearch(previous.Query, query) {
			WriteError(w, InvalidParam("next_batch does not belong to this search"))
			return
		}
		query.CursorTS, query.CursorID = previous.TS, previous.ID
		maps.Copy(cursor.Seen, previous.Seen) // a token without counts leaves the map writable
	}
	page, err := service.Search(ctx, query)
	if err != nil {
		if !errors.Is(err, domain.ErrUnavailable) {
			s.Logger.Error("matrix search failed", zap.Error(err))
		}
		WriteError(w, &Error{Status: http.StatusServiceUnavailable, Code: "M_UNKNOWN", Message: "message search unavailable"})
		return
	}
	body, err := s.messageSearchResult(session, query, cursor, page)
	if err != nil {
		s.fail(w, "render matrix search", err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"search_categories": map[string]any{"room_events": body}})
}

func (s *SyncRoutes) messageSearchQuery(w http.ResponseWriter, r *http.Request) (app.MessageSearchQuery, error) {
	var query app.MessageSearchQuery
	var body struct {
		Categories struct {
			RoomEvents struct {
				Term   string   `json:"search_term"`
				Order  string   `json:"order_by"`
				Keys   []string `json:"keys"`
				Filter struct {
					Rooms    []string `json:"rooms"`
					NotRooms []string `json:"not_rooms"`
					Limit    *int     `json:"limit"`
				} `json:"filter"`
				Context *struct {
					Before         *int `json:"before_limit"`
					After          *int `json:"after_limit"`
					IncludeProfile bool `json:"include_profile"`
				} `json:"event_context"`
			} `json:"room_events"`
		} `json:"search_categories"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.MaxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF {
		return query, BadJSON("malformed message search")
	}
	in := body.Categories.RoomEvents
	query.Term = strings.Join(strings.Fields(in.Term), " ")
	if c := in.Context; c != nil {
		query.WithContext, query.WithProfiles = true, c.IncludeProfile
		query.Before = min(searchContextBeforeLimit, *cmp.Or(c.Before, new(defaultSearchContext)))
		query.After = min(searchContextAfterLimit, *cmp.Or(c.After, new(defaultSearchContext)))
	}
	if query.Term == "" || in.Order != "" && in.Order != "recent" || query.Before < 0 || query.After < 0 ||
		slices.ContainsFunc(in.Keys, func(key string) bool { return key != "content.body" }) {
		return query, InvalidParam("message search requires a term, message text keys and recent order")
	}
	query.Limit = defaultMessagesLimit
	if in.Filter.Limit != nil {
		if *in.Filter.Limit <= 0 {
			return query, InvalidParam("search limit must be positive")
		}
		query.Limit = min(searchPageLimit, *in.Filter.Limit)
	}
	var err error
	query.Rooms, err = s.searchRoomIDs(in.Filter.Rooms)
	if err != nil {
		return query, err
	}
	query.Excludes, err = s.searchRoomIDs(in.Filter.NotRooms)
	return query, err
}

func (s *SyncRoutes) searchRoomIDs(values []string) ([]uuid.UUID, error) {
	if values == nil {
		return nil, nil
	}
	keys := make([]uuid.UUID, 0, len(values))
	for _, value := range values {
		id, err := s.IDs.ParseRoom(value)
		if err != nil {
			return nil, InvalidParam("invalid search room id")
		}
		keys = append(keys, id)
	}
	slices.SortFunc(keys, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return slices.Compact(keys), nil
}

func sameMatrixSearch(a, b app.MessageSearchQuery) bool {
	return a.Term == b.Term && a.Limit == b.Limit && a.Before == b.Before && a.After == b.After &&
		(a.Rooms == nil) == (b.Rooms == nil) && slices.Equal(a.Rooms, b.Rooms) && slices.Equal(a.Excludes, b.Excludes)
}

func (s *SyncRoutes) messageSearchResult(session Session, query app.MessageSearchQuery, cursor searchCursor, page app.MessageSearchPage) (map[string]any, error) {
	results := make([]map[string]any, 0, len(page.Hits))
	highlights := []string{}
	render := eventRender{Envelopes: s.Envelopes, now: time.Now()}
	for _, hit := range page.Hits {
		contextPage := page.Contexts[hit.ID]
		event, err := render.timeline(hit.RoomID, contextPage.Event)
		if err != nil {
			return nil, err
		}
		item := map[string]any{"result": event}
		if query.WithContext {
			context, err := s.renderContext(render, session, app.RoomContextRequest{Room: hit.RoomID}, contextPage, event)
			if err != nil {
				return nil, err
			}
			delete(context, "state")
			delete(context, "event")
			if query.WithProfiles {
				context["profile_info"] = s.senderProfiles(contextPage, page.Profiles)
			}
			item["context"] = context
		}
		results = append(results, item)
		highlights = append(highlights, hit.Highlights...)
		cursor.TS, cursor.ID = hit.OriginServerTS, hit.ID
	}
	// count approximates the whole result set: this page's matches from the cursor on, plus what the chain
	// already returned from rooms still searched.
	count := page.Count
	for _, room := range page.Rooms {
		count += cursor.Seen[room]
	}
	for _, hit := range page.Hits {
		cursor.Seen[hit.RoomID]++
	}
	slices.Sort(highlights)
	out := map[string]any{"results": results, "count": count, "highlights": slices.Compact(highlights)}
	if page.More {
		token, err := s.Tokens.seal(matrixSearchToken, cursor)
		if err != nil {
			return nil, err
		}
		out["next_batch"] = token
	}
	return out, nil
}

// senderProfiles names the senders of the returned events whose face the searcher may see.
// No past profile is stored, so these are the current ones.
func (s *SyncRoutes) senderProfiles(page app.RoomContextPage, faces map[uuid.UUID]app.SyncProfile) map[string]any {
	profiles := map[string]any{}
	for _, event := range append(append([]app.MessageView{page.Event}, page.Before...), page.After...) {
		if sender := event.Original.SenderID; sender != nil {
			if face, visible := faces[*sender]; visible {
				content := map[string]any{}
				faceContent(s.IDs, face, content)
				profiles[s.IDs.User(*sender)] = content
			}
		}
	}
	return profiles
}
