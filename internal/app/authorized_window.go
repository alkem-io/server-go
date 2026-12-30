package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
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

// authorizedWindow is a page cut from a source read in rounds (#237): it keeps the first limit accepted rows and looks for
// one more accepted row after them, so a continuation exists only when a row the caller may read follows the page, never
// for a tail that is all hidden. The continuation resumes after last, the row visited before that one.
type authorizedWindow[T any] struct {
	rows  []T
	limit int
	last  *T
	more  bool
}

// take visits the width decided rows of a round in source order; raw holds one row more when the source goes on. It
// reports whether the window needs another round after last.
func (w *authorizedWindow[T]) take(raw []T, width int, accept func(T) bool) bool {
	for i := range min(width, len(raw)) {
		if accept(raw[i]) {
			if len(w.rows) == w.limit {
				w.more = true
				return false
			}
			w.rows = append(w.rows, raw[i])
		}
		w.last = &raw[i]
	}
	return len(raw) > width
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

// readMCPFaces reads a list after its cursor in rounds: the page and one row more, then twice as many rows each round,
// until the window holds the page and the readable row after it, or the source ends. A round's rows are admitted by their
// own verdicts (admitted) or by READ on their faces.
func readMCPFaces[T, K any](ctx context.Context, boot *BootService, selection SpaceSelection, limit int,
	position mcpCursor[K], resumed bool, fetch func(context.Context, *K, int32) ([]T, error),
	id func(T) uuid.UUID, key func(T) K, admitted func(T) bool) (MCPFacePage[T], error) {
	var page MCPFacePage[T]
	var after *K
	if resumed {
		after = &position.After
	}
	window := authorizedWindow[T]{limit: limit}
	err := boot.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		for width := limit + 1; ; width = min(2*width, math.MaxInt32-1) {
			raw, err := fetch(ctx, after, int32(width+1)) // #nosec G115 -- width stays below math.MaxInt32.
			if err != nil {
				return err
			}
			accept := admitted
			var headers BootDocument
			if accept == nil {
				headers, err = mcpFaceHeaders(ctx, boot, selection, raw[:min(width, len(raw))], id, false)
				if err != nil {
					return err
				}
				accept = func(row T) bool { return headers[id(row)].Has("READ") }
			}
			taken := len(window.rows)
			again := window.take(raw, width, accept)
			for _, row := range window.rows[taken:] {
				page.Rows = append(page.Rows, MCPFaceRow[T]{Candidate: row, Headers: headers})
			}
			if !again {
				break
			}
			after = new(key(*window.last))
		}
		if admitted != nil {
			headers, err := mcpFaceHeaders(ctx, boot, selection, page.Rows, func(row MCPFaceRow[T]) uuid.UUID { return id(row.Candidate) }, true)
			if err != nil {
				return err
			}
			for i := range page.Rows {
				page.Rows[i].Headers = headers
			}
		}
		return nil
	})
	if err == nil && window.more {
		position.After = key(*window.last)
		page.NextCursor = position.encode()
	}
	return page, err
}

func (s MCPResourceService) WhiteboardPage(ctx context.Context, sortBy string, own bool, limit int, cursor *string) (MCPFacePage[MCPBoardCandidate], error) {
	position, err := mcpPosition[uuid.UUID](ctx, s.CursorKey, cursor, []any{"list_whiteboards", sortBy, own})
	if err != nil || cursor != nil && position.After == uuid.Nil {
		return MCPFacePage[MCPBoardCandidate]{}, domain.ErrInvalid
	}
	boardID := func(row MCPBoardCandidate) uuid.UUID { return row.ID }
	return readMCPFaces(ctx, s.Boot, SpaceSelection{Fields: []string{"id", "displayName", "about", "description", "url"}, Parents: true},
		limit, position, cursor != nil, func(ctx context.Context, key *uuid.UUID, sample int32) ([]MCPBoardCandidate, error) {
			return s.Boards.ListMCPWhiteboardCandidates(ctx, sortBy, own, key, sample)
		}, boardID, boardID, func(row MCPBoardCandidate) bool { return row.Readable })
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
	selection := SpaceSelection{Fields: []string{"id", "displayName", "about", "description", "content", "docType"},
		Parents: true, PostFields: PostReadFields{Content: true, DocumentFields: []string{"docType"}}}
	return readMCPFaces(ctx, s.Boot, selection, limit, position, cursor != nil,
		func(ctx context.Context, after *mcpContributionPosition, sample int32) ([]MCPContributionCandidate, error) {
			if after != nil {
				query.After = &MCPContributionCandidate{ID: after.ID, UpdatedAt: time.UnixMicro(after.Time)}
			}
			query.Sample = sample
			return s.Contributions.ListMCPContributionCandidates(ctx, query)
		}, func(row MCPContributionCandidate) uuid.UUID { return row.ID }, func(row MCPContributionCandidate) mcpContributionPosition {
			return mcpContributionPosition{row.UpdatedAt.UnixMicro(), row.ID}
		}, nil)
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

func (s MCPResourceService) CommunityActivityPage(ctx context.Context, guard Guard, query MCPCommunityActivityQuery, days int, cursor *string) ([]MCPActivityGroup, *string, error) {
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
	groups, err := s.activityRoots(ctx, position.After.Roots)
	if err != nil || len(groups) == 0 {
		return groups, nil, err
	}
	for _, group := range groups {
		query.Roots = append(query.Roots, group.ID)
		if cursor != nil {
			anchor := position.After.Roots[group.ID]
			query.After = append(query.After, MCPCommunityActivity{CreatedAt: time.UnixMicro(anchor.Time), RowID: anchor.Row})
		}
	}
	query.Scopes, err = s.Communities.ListMCPReadableActivityScopes(ctx, query.Roots)
	if err != nil {
		return nil, nil, err
	}
	remaining, err := s.activityWindows(ctx, guard, query, groups)
	if len(remaining) == 0 {
		return groups, nil, err
	}
	position.After = mcpActivityPosition{Since: query.Since.UnixMicro(), Roots: remaining}
	return groups, position.encode(), nil
}

func (s MCPResourceService) activityRoots(ctx context.Context, after map[uuid.UUID]mcpActivityAnchor) ([]MCPActivityGroup, error) {
	joined, err := s.Communities.ListMCPCommunities(ctx)
	if err != nil || len(joined) == 0 {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(joined))
	roots := joined[:0]
	for _, root := range joined {
		if _, active := after[root.ID]; after == nil || active {
			ids = append(ids, root.ID)
			roots = append(roots, root)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	page, err := s.Boot.Reader.Page(ctx, SubtreeQuery{IDs: ids,
		Selection: SpaceSelection{Fields: []string{"id", "displayName", "about"}}}, len(ids), len(ids), nil)
	if err != nil {
		return nil, err
	}
	var groups []MCPActivityGroup
	for _, root := range roots {
		if h := page.Headers[root.ID]; h.Has("READ") {
			groups = append(groups, MCPActivityGroup{MCPCommunity: root, Name: *cmp.Or(h.DisplayName, new(string))})
		}
	}
	return groups, nil
}

// activityWindows fills each community's window in rounds over the communities still short of their page and the readable
// row after it: the page and one row more, then twice as many each round, each subject's READ decided once. It returns the
// anchors of the communities a readable row follows.
func (s MCPResourceService) activityWindows(ctx context.Context, guard Guard, query MCPCommunityActivityQuery, groups []MCPActivityGroup) (map[uuid.UUID]mcpActivityAnchor, error) {
	limit := int(query.PerRoot)
	index := make(map[uuid.UUID]int, len(groups))
	windows := make([]authorizedWindow[MCPCommunityActivity], len(groups))
	for i := range groups {
		index[groups[i].ID] = i
		windows[i].limit = limit
	}
	verdicts := make(map[uuid.UUID]bool)
	for width := limit + 1; len(query.Roots) > 0; width = min(2*width, math.MaxInt32-1) {
		query.PerRoot = int32(width + 1) // #nosec G115 -- width stays below math.MaxInt32.
		raw, err := s.Communities.ListMCPCommunityActivity(ctx, query)
		if err != nil {
			return nil, err
		}
		byRoot := make(map[uuid.UUID][]MCPCommunityActivity)
		var subjects []uuid.UUID
		for _, row := range raw {
			byRoot[row.RootID] = append(byRoot[row.RootID], row)
			if _, decided := verdicts[row.SubjectID]; !decided && len(byRoot[row.RootID]) <= width {
				subjects = append(subjects, row.SubjectID)
				verdicts[row.SubjectID] = false
			}
		}
		if len(subjects) > 0 {
			allowed, err := guard.CheckPrivileges(ctx, VerdictActor(ctx), subjects, []credential.Privilege{credential.PrivilegeRead()})
			if err != nil {
				return nil, err
			}
			for i, subject := range subjects {
				verdicts[subject] = allowed[i]
			}
		}
		next, after := query.Roots[:0], query.After[:0]
		for _, root := range query.Roots {
			window := &windows[index[root]]
			if window.take(byRoot[root], width, func(row MCPCommunityActivity) bool { return verdicts[row.SubjectID] }) {
				next, after = append(next, root), append(after, *window.last)
			}
		}
		query.Roots, query.After = next, after
	}
	remaining := make(map[uuid.UUID]mcpActivityAnchor)
	for i, window := range windows {
		groups[i].Rows = window.rows
		if window.more {
			remaining[groups[i].ID] = mcpActivityAnchor{window.last.CreatedAt.UnixMicro(), window.last.RowID}
		}
	}
	return remaining, nil
}
