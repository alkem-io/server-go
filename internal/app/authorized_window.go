package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/secretbox"
)

const MCPCursorKeyVersion = 1

type mcpCursor[T any] struct {
	scope uuid.UUID
	key   secretbox.Key
	After T
}

func mcpPosition[T any](ctx context.Context, key secretbox.Key, cursor *string, filters any) (mcpCursor[T], error) {
	actor := ActorFrom(ctx)
	query, _ := json.Marshal([]any{actor.Requester, actor.Effective, filters})
	digest := sha256.Sum256(query)
	position := mcpCursor[T]{scope: uuid.UUID(digest[:16]), key: key}
	if cursor == nil {
		return position, nil
	}
	sealed, err := base64.RawURLEncoding.DecodeString(*cursor)
	if err != nil {
		return position, domain.ErrInvalid
	}
	raw, err := secretbox.Open(map[byte]secretbox.Key{MCPCursorKeyVersion: key}, position.scope, sealed)
	if err != nil || json.Unmarshal(raw, &position.After) != nil {
		return position, domain.ErrInvalid
	}
	return position, nil
}

func (p mcpCursor[T]) encode() *string {
	raw, _ := json.Marshal(p.After)
	return new(base64.RawURLEncoding.EncodeToString(secretbox.Seal(p.key, p.scope, raw)))
}

type MCPFaceRow[T any] struct {
	Candidate T
	Headers   BootDocument
}

type MCPFacePage[T any] struct {
	Rows       []MCPFaceRow[T]
	NextCursor *string
}

func mcpFaceHeaders[T any](ctx context.Context, boot *BootService, selection SpaceSelection, rows []T, id func(T) uuid.UUID, keyed bool) (BootDocument, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = id(row)
	}
	faces, err := boot.Reader.Page(ctx, SubtreeQuery{IDs: ids, Selection: selection, Keyed: keyed}, len(ids), len(ids), nil)
	if err != nil {
		return nil, err
	}
	return faces.Headers, nil
}

// mcpFacePage hydrates a page the store has cut by app.CollectPage, readable rows only, and seals the continuation from
// the page's last row when a readable row follows it.
func mcpFacePage[T, K any](ctx context.Context, boot *BootService, selection SpaceSelection, keyed bool, position mcpCursor[K],
	read func(context.Context) ([]T, bool, error), id func(T) uuid.UUID, key func(T) K) (MCPFacePage[T], error) {
	var page MCPFacePage[T]
	more := false
	err := boot.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		rows, hasNext, err := read(ctx)
		if err != nil {
			return err
		}
		more = hasNext
		headers, err := mcpFaceHeaders(ctx, boot, selection, rows, id, keyed)
		for _, row := range rows {
			page.Rows = append(page.Rows, MCPFaceRow[T]{Candidate: row, Headers: headers})
		}
		return err
	})
	if err == nil && more {
		position.After = key(page.Rows[len(page.Rows)-1].Candidate)
		page.NextCursor = position.encode()
	}
	return page, err
}

func (s MCPResourceService) WhiteboardPage(ctx context.Context, sortBy string, own bool, limit int, cursor *string) (MCPFacePage[MCPBoardCandidate], error) {
	position, err := mcpPosition[uuid.UUID](ctx, s.CursorKey, cursor, []any{"list_whiteboards", sortBy, own})
	if err != nil || cursor != nil && position.After == uuid.Nil {
		return MCPFacePage[MCPBoardCandidate]{}, domain.ErrInvalid
	}
	var after *uuid.UUID
	if cursor != nil {
		after = &position.After
	}
	boardID := func(row MCPBoardCandidate) uuid.UUID { return row.ID }
	return mcpFacePage(ctx, s.Boot, SpaceSelection{Fields: []string{"id", "displayName", "about", "description", "url"}, Parents: true}, true, position,
		func(ctx context.Context) ([]MCPBoardCandidate, bool, error) {
			return s.Boards.ListMCPWhiteboards(ctx, sortBy, own, after, limit)
		}, boardID, boardID)
}

type mcpContributionPosition struct {
	Time int64     `json:"t"`
	ID   uuid.UUID `json:"i"`
}

func (s MCPResourceService) ContributionPage(ctx context.Context, query MCPContributionQuery, scope string, limit int, cursor *string) (MCPFacePage[MCPContributionCandidate], error) {
	position, err := mcpPosition[mcpContributionPosition](ctx, s.CursorKey, cursor, []any{"analyze_contributions", scope, query.Kinds})
	if err != nil || cursor != nil && position.After.ID == uuid.Nil {
		return MCPFacePage[MCPContributionCandidate]{}, domain.ErrInvalid
	}
	if cursor != nil {
		query.After = &MCPContributionCandidate{ID: position.After.ID, UpdatedAt: time.UnixMicro(position.After.Time)}
	}
	selection := SpaceSelection{Fields: []string{"id", "displayName", "about", "description", "content", "docType"},
		Parents: true, PostFields: PostReadFields{Content: true, DocumentFields: []string{"docType"}}}
	return mcpFacePage(ctx, s.Boot, selection, false, position, func(ctx context.Context) ([]MCPContributionCandidate, bool, error) {
		return s.Contributions.ListMCPContributions(ctx, query, limit)
	}, func(row MCPContributionCandidate) uuid.UUID { return row.ID }, func(row MCPContributionCandidate) mcpContributionPosition {
		return mcpContributionPosition{row.UpdatedAt.UnixMicro(), row.ID}
	})
}

type MCPActivityGroup struct {
	MCPCommunity
	Name string
	Rows []MCPCommunityActivity
}

type mcpActivityAnchor struct {
	Time int64 `json:"t"`
	Row  int64 `json:"r"`
}

type mcpActivityPosition struct {
	Since int64                           `json:"t"`
	Roots map[uuid.UUID]mcpActivityAnchor `json:"r"`
}

// DaysBefore is the start of a window of days ending at now, held at year 1: nothing predates it, and an earlier time
// overflows the microseconds of a cursor and of the database's timestamps (an MCP window has no upper bound, #237).
func DaysBefore(now time.Time, days int) time.Time {
	if since := now.AddDate(0, 0, -days); since.After(time.Time{}) {
		return since
	}
	return time.Time{}
}

func (s MCPResourceService) CommunityActivityPage(ctx context.Context, query MCPCommunityActivityQuery, days int, cursor *string) ([]MCPActivityGroup, *string, error) {
	position, err := mcpPosition[mcpActivityPosition](ctx, s.CursorKey, cursor, []any{"community_activity_summary", days, query.Types})
	if err != nil || cursor != nil && (position.After.Since == 0 || len(position.After.Roots) == 0) {
		return nil, nil, domain.ErrInvalid
	}
	query.Since = DaysBefore(time.Now(), days).Truncate(time.Microsecond)
	if cursor != nil {
		query.Since = time.UnixMicro(position.After.Since)
	}
	for id, anchor := range position.After.Roots {
		if id == uuid.Nil || anchor.Row <= 0 {
			return nil, nil, domain.ErrInvalid
		}
	}
	groups, scopes, err := s.activityRoots(ctx, position.After.Roots)
	if err != nil || len(groups) == 0 {
		return groups, nil, err
	}
	query.Scopes = scopes
	for _, group := range groups {
		query.Roots = append(query.Roots, group.ID)
		if cursor != nil {
			anchor := position.After.Roots[group.ID]
			query.After = append(query.After, MCPCommunityActivity{CreatedAt: time.UnixMicro(anchor.Time), RowID: anchor.Row})
		}
	}
	remaining, err := s.activityWindows(ctx, query, groups)
	if len(remaining) == 0 {
		return groups, nil, err
	}
	position.After = mcpActivityPosition{Since: query.Since.UnixMicro(), Roots: remaining}
	return groups, position.encode(), nil
}

func (s MCPResourceService) activityRoots(ctx context.Context, after map[uuid.UUID]mcpActivityAnchor) ([]MCPActivityGroup, []MCPActivityScope, error) {
	named := slices.Collect(maps.Keys(after)) // nil on a first page: every community
	roots, scopes, err := s.Communities.ListMCPCommunityScopes(ctx, named)
	if err != nil || len(roots) == 0 {
		return nil, nil, err
	}
	ids := make([]uuid.UUID, len(roots))
	for i, root := range roots {
		ids[i] = root.ID
	}
	page, err := s.Boot.Reader.Page(ctx, SubtreeQuery{IDs: ids,
		Selection: SpaceSelection{Fields: []string{"id", "displayName", "about"}}}, len(ids), len(ids), nil)
	if err != nil {
		return nil, nil, err
	}
	var groups []MCPActivityGroup
	admitted := make(map[uuid.UUID]bool, len(roots))
	for _, root := range roots {
		if h := page.Headers[root.ID]; h.Has("READ") {
			groups = append(groups, MCPActivityGroup{MCPCommunity: root, Name: *cmp.Or(h.DisplayName, new(string))})
			admitted[root.ID] = true
		}
	}
	// a community the page statement withholds keeps none of its scopes
	return groups, slices.DeleteFunc(scopes, func(scope MCPActivityScope) bool { return !admitted[scope.RootID] }), nil
}

// activityWindows places each community's page, which the store cut by app.CollectPage, and returns the anchors of the
// communities a readable event follows: each continues after its last served event.
func (s MCPResourceService) activityWindows(ctx context.Context, query MCPCommunityActivityQuery, groups []MCPActivityGroup) (map[uuid.UUID]mcpActivityAnchor, error) {
	windows, err := s.Communities.ListMCPCommunityActivity(ctx, query)
	if err != nil {
		return nil, err
	}
	remaining := make(map[uuid.UUID]mcpActivityAnchor)
	for i := range groups {
		window := windows[groups[i].ID]
		groups[i].Rows = window.Rows
		if window.HasNext {
			served := window.Rows[len(window.Rows)-1]
			remaining[groups[i].ID] = mcpActivityAnchor{served.CreatedAt.UnixMicro(), served.RowID}
		}
	}
	return remaining, nil
}
