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

type authorizedWindow[T any] struct {
	after *T
	left  int
}

// take stops at the last accepted slot or the visit bound. The extra source row is never consumed.
func (w *authorizedWindow[T]) take(raw []T, width int, accept func(T) bool) {
	visited := min(width, len(raw))
	for i := range visited {
		w.after = &raw[i]
		if accept(raw[i]) {
			w.left--
			if w.left == 0 {
				visited = i + 1
				break
			}
		}
	}
	if visited == len(raw) {
		w.after = nil
	}
}

type MCPFaceRow[T any] struct {
	Candidate T
	Headers   BootDocument
}

type MCPFacePage[T any] struct {
	Rows       []MCPFaceRow[T]
	NextCursor *string
}

// decided rows passed the candidate read's READ in this read scope: their faces are read by key and keep that READ.
func mcpFaceHeaders[T any](ctx context.Context, boot *BootService, selection SpaceSelection, rows []T, id func(T) uuid.UUID, decided bool) (BootDocument, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ids := make([]uuid.UUID, len(rows))
	for i, row := range rows {
		ids[i] = id(row)
	}
	query := SubtreeQuery{IDs: ids, Selection: selection, Keyed: decided}
	if decided {
		query.Admitted = ids
	}
	faces, err := boot.Reader.Page(ctx, query, len(ids), nil)
	if err != nil {
		return nil, err
	}
	return faces.Headers, nil
}

func readMCPFaces[T, K any](ctx context.Context, boot *BootService, selection SpaceSelection, limit int, widths []int32,
	position mcpCursor[K], resumed bool, fetch func(context.Context, *K, int32) ([]T, error),
	id func(T) uuid.UUID, key func(T) K, admitted func(T) bool) (MCPFacePage[T], error) {
	var page MCPFacePage[T]
	var after *K
	if resumed {
		after = &position.After
	}
	window := authorizedWindow[T]{left: limit}
	err := boot.Repository.WithReadScope(ctx, func(ctx context.Context) error {
		for _, width := range widths {
			raw, err := fetch(ctx, after, width+1)
			if err != nil {
				return err
			}
			accept := admitted
			var headers BootDocument
			if accept == nil {
				headers, err = mcpFaceHeaders(ctx, boot, selection, raw[:min(int(width), len(raw))], id, false)
				if err != nil {
					return err
				}
				accept = func(row T) bool { return headers[id(row)].Has("READ") }
			}
			window.take(raw, int(width), func(row T) bool {
				if !accept(row) {
					return false
				}
				page.Rows = append(page.Rows, MCPFaceRow[T]{Candidate: row, Headers: headers})
				return true
			})
			if window.after == nil || window.left == 0 {
				break
			}
			after = new(key(*window.after))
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
	if err == nil && window.after != nil {
		position.After = key(*window.after)
		page.NextCursor = position.encode()
	}
	return page, err
}

func (s MCPResourceService) WhiteboardPage(ctx context.Context, sortBy string, own bool, limit int, cursor *string) (MCPFacePage[MCPBoardCandidate], error) {
	position, err := mcpPosition[uuid.UUID](ctx, s.CursorKey, cursor, []any{"list_whiteboards", sortBy, own})
	if err != nil || cursor != nil && position.After == uuid.Nil {
		return MCPFacePage[MCPBoardCandidate]{}, domain.ErrInvalid
	}
	// Keep small pages small. Refill only when the verdicts leave the page short.
	width := int32(min(limit+2, 101)) // #nosec G115 -- callListWhiteboards clamps limit to 1 through 100.
	boardID := func(row MCPBoardCandidate) uuid.UUID { return row.ID }
	return readMCPFaces(ctx, s.Boot, SpaceSelection{Fields: []string{"id", "displayName", "about", "description", "url"}, Parents: true},
		limit, []int32{width, 2 * width, 4 * width}, position, cursor != nil, func(ctx context.Context, key *uuid.UUID, sample int32) ([]MCPBoardCandidate, error) {
			return s.Boards.ListMCPWhiteboardCandidates(ctx, sortBy, own, key, sample)
		}, boardID, boardID, func(row MCPBoardCandidate) bool { return row.Readable })
}

type mcpContributionPosition struct {
	Time int64     `json:"t"`
	ID   uuid.UUID `json:"i"`
}

func (s MCPResourceService) ContributionPage(ctx context.Context, query MCPContributionQuery, scope string, limit int32, cursor *string) (MCPFacePage[MCPContributionCandidate], error) {
	position, err := mcpPosition[mcpContributionPosition](ctx, s.CursorKey, cursor, []any{"analyze_contributions", scope, query.Kinds})
	if err != nil || cursor != nil && position.After.ID == uuid.Nil {
		return MCPFacePage[MCPContributionCandidate]{}, domain.ErrInvalid
	}
	selection := SpaceSelection{Fields: []string{"id", "displayName", "about", "description", "content", "docType"},
		Parents: true, PostFields: PostReadFields{Content: true, DocumentFields: []string{"docType"}}}
	return readMCPFaces(ctx, s.Boot, selection, int(limit), []int32{3 * limit}, position, cursor != nil,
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

func (s MCPResourceService) CommunityActivityPage(ctx context.Context, guard Guard, query MCPCommunityActivityQuery, days int, cursor *string) ([]MCPActivityGroup, *string, error) {
	position, err := mcpPosition[mcpActivityPosition](ctx, s.CursorKey, cursor, []any{"community_activity_summary", days, query.Types})
	if err != nil || cursor != nil && (position.After.Since == 0 || len(position.After.Roots) == 0) {
		return nil, nil, domain.ErrInvalid
	}
	query.Since = time.Now().AddDate(0, 0, -days).Truncate(time.Microsecond)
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
	remaining, err := s.activityWindows(ctx, guard, query, groups)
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
		Selection: SpaceSelection{Fields: []string{"id", "displayName", "about"}}}, len(ids), nil)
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

func (s MCPResourceService) activityWindows(ctx context.Context, guard Guard, query MCPCommunityActivityQuery, groups []MCPActivityGroup) (map[uuid.UUID]mcpActivityAnchor, error) {
	width := int(query.PerRoot)
	query.PerRoot++
	index := make(map[uuid.UUID]int, len(groups))
	for i := range groups {
		index[groups[i].ID] = i
	}
	remaining := make(map[uuid.UUID]mcpActivityAnchor)
	verdicts := make(map[uuid.UUID]bool)
	for range 2 {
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
		next := query.Roots[:0]
		query.After = query.After[:0]
		for _, root := range query.Roots {
			group := &groups[index[root]]
			window := authorizedWindow[MCPCommunityActivity]{left: width - len(group.Rows)}
			window.take(byRoot[root], width, func(row MCPCommunityActivity) bool {
				if !verdicts[row.SubjectID] {
					return false
				}
				group.Rows = append(group.Rows, row)
				return true
			})
			if window.after == nil {
				delete(remaining, group.ID)
				continue
			}
			remaining[group.ID] = mcpActivityAnchor{window.after.CreatedAt.UnixMicro(), window.after.RowID}
			if len(group.Rows) < width {
				next = append(next, group.ID)
				query.After = append(query.After, *window.after)
			}
		}
		if len(next) == 0 {
			break
		}
		query.Roots = next
	}
	return remaining, nil
}
