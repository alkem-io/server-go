package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/secretbox"
)

// NotificationRepository is the outbound port for the notifications
// read surface and the push-device + setting writes.
type NotificationRepository interface {
	ResetPushBadgeCount(context.Context) error
	NotificationInbox(ctx context.Context, recipient uuid.UUID, query NotificationInboxQuery) ([]NotificationRow, error)
	NotificationPage(ctx context.Context, recipient uuid.UUID, first int, query NotificationInboxQuery) ([]NotificationRow, bool, error)
	NotificationPreview(ctx context.Context, event kind.OutboxEvent, origin, purpose string, after uuid.UUID, first int) ([]NotificationPreviewRecipient, bool, error)
	MarkNotifications(ctx context.Context, recipient uuid.UUID, ids []uuid.UUID, categories []string, state string) error
	ListPush(ctx context.Context, userID uuid.UUID) ([]PushSub, error)
	WithNotificationWrite(ctx context.Context, write func(context.Context, NotificationWriteTx) error) error
}

type NotificationInboxQuery struct {
	AfterCreated     *time.Time
	AfterID          *uuid.UUID
	Categories       []string
	States           []string
	Space            *uuid.UUID
	MessageText      bool
	MessageMediaKind bool
	Payload          bool
}

type NotificationCategoryCount struct {
	Category string
	Count    int
}

type NotificationSpaceCount struct {
	Space uuid.UUID
	Count int
}

// NotificationUnreadCounts counts the viewer's unread inbox rows by category and by the space their source is in.
type NotificationUnreadCounts struct {
	ByCategory []NotificationCategoryCount
	BySpace    []NotificationSpaceCount
}

type NotificationRow struct {
	ID               uuid.UUID
	Type             string
	Category         string
	Payload          json.RawMessage
	MessageText      *string
	MessageMediaType string
	State            string
	CreatedAt        time.Time
	ReadAt           *time.Time
}

// NotificationRefs are the first actor, space and post a notification's payload names, which its card faces, and every space
// it names, which the unread counts count as the space filter matches any of them. A zero value marks one it does not name.
type NotificationRefs struct {
	Actor, Space, Subject uuid.UUID
	Spaces                []uuid.UUID
}

func notificationRefs(payload json.RawMessage) (NotificationRefs, error) {
	var body struct {
		Refs struct {
			Actors []uuid.UUID `json:"actors"`
			Spaces []uuid.UUID `json:"spaces"`
			Posts  []uuid.UUID `json:"posts"`
		} `json:"refs"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return NotificationRefs{}, fmt.Errorf("notification refs: %w", err)
	}
	first := func(ids []uuid.UUID) uuid.UUID {
		if len(ids) > 0 {
			return ids[0]
		}
		return uuid.Nil
	}
	return NotificationRefs{Actor: first(body.Refs.Actors), Space: first(body.Refs.Spaces), Subject: first(body.Refs.Posts),
		Spaces: body.Refs.Spaces}, nil
}

type NotificationItem struct {
	NotificationRow
	Cursor string
	Refs   NotificationRefs
}
type NotificationPageResult struct {
	Rows        []NotificationItem
	Headers     BootDocument // the faces of the refs the selection names, read once for the page
	HasNext     bool
	HasPrevious bool
}

// NotificationService serves the client read/config/device surface:
// the notification inbox and marks, the push-device registry
// and setting-kind writes. It ships no producer, consumer or outbox side effect.
type NotificationService struct {
	Repo             NotificationRepository
	Reader           *SubtreeService // faces the actor, space and post refs of a page, when the read selects them
	Origin           string
	PreviewCursorKey secretbox.Key
}

type notifCursor struct {
	At time.Time `json:"t"`
	ID uuid.UUID `json:"i"`
}

func encodeJSONCursor(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Each list names its own page maximum of 500 per request (#237). A request above it is never refused: it gets a full page
// of the maximum with a next page and a cursor, and the client keeps paging.
const (
	notificationsPageLimit       = 500
	auditEntriesPageLimit        = 500
	identitiesPageLimit          = 500
	myTasksPageLimit             = 500
	filesPageLimit               = 500
	mentionCandidatesPageLimit   = 500
	notificationPreviewPageLimit = 500
	actorsPageLimit              = 500
	membersPageLimit             = 500
	membershipRolesPageLimit     = 500
	membershipInvitesPageLimit   = 500
	requestsPageLimit            = 500
	libraryPageLimit             = 500
	actorFacesByIDLimit          = 500
	actorAdminPageLimit          = 500
	templatesPageLimit           = 500
)

// clampPage is a client's page size held to its list's maximum, and the rows to read: one more than the page, to see
// whether a next page exists. A request above the maximum is a full page of the maximum, so the caller's size is set to what
// it serves.
func clampPage(first *int, maxFirst int) (int32, error) {
	if *first < 1 {
		return 0, domain.ErrInvalid
	}
	*first = min(*first, maxFirst)
	return int32(*first + 1), nil // #nosec G115 -- *first is at most maxFirst above.
}

// Notifications returns the viewer's own inbox page. Anonymous viewers
// have no inbox and get an empty page. Archived rows are hidden unless query.States names them. A selection that
// names the actor, space or post reads their faces for the whole page in one batch, in the same read as the rows.
func (s *NotificationService) Notifications(ctx context.Context, first int, after *string, query NotificationInboxQuery, selection SpaceSelection) (*NotificationPageResult, error) {
	a := ActorFrom(ctx)
	if a.Anonymous {
		return &NotificationPageResult{}, nil
	}
	_, err := clampPage(&first, notificationsPageLimit)
	if err != nil {
		return nil, err
	}
	if after != nil {
		var cursor notifCursor
		decoded, err := base64.RawURLEncoding.DecodeString(*after)
		if err != nil || json.Unmarshal(decoded, &cursor) != nil || cursor.ID == uuid.Nil {
			return nil, domain.ErrInvalid
		}
		query.AfterCreated, query.AfterID = &cursor.At, &cursor.ID
	}
	out := &NotificationPageResult{HasPrevious: after != nil}
	read := func(ctx context.Context) error { return s.readPage(ctx, a.Effective, first, query, selection, out) }
	switch {
	case selection.Fields == nil:
		err = read(ctx)
	case s.Reader == nil:
		err = fmt.Errorf("notification faces: %w", domain.ErrUnavailable)
	default:
		err = s.Reader.Repository.WithReadScope(ctx, read)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// readPage reads the inbox rows and, when the selection names a ref, faces the distinct refs of the page's rows in one batch.
// The page and the faces stay two statements: the notification tables are vacuumed and analysed often, and each time every
// cached plan reading them is planned again, so the faces are kept out of that plan (#467).
func (s *NotificationService) readPage(ctx context.Context, recipient uuid.UUID, first int, query NotificationInboxQuery, selection SpaceSelection, out *NotificationPageResult) error {
	rows, hasNext, err := s.Repo.NotificationPage(ctx, recipient, first, query)
	if err != nil {
		return err
	}
	out.HasNext = hasNext
	ids := map[uuid.UUID]struct{}{}
	for _, row := range rows {
		item := NotificationItem{NotificationRow: row, Cursor: encodeJSONCursor(notifCursor{At: row.CreatedAt, ID: row.ID})}
		if selection.Fields != nil {
			if item.Refs, err = notificationRefs(row.Payload); err != nil {
				return err
			}
			for _, id := range []uuid.UUID{item.Refs.Actor, item.Refs.Space, item.Refs.Subject} {
				if id != uuid.Nil {
					ids[id] = struct{}{}
				}
			}
		}
		out.Rows = append(out.Rows, item)
	}
	if len(ids) == 0 {
		return nil
	}
	// the refs are explicit keys with no subtree or list to page: the keyed statement faces them without the walk and list arms
	listing, err := s.Reader.Repository.ReadSubtreePage(ctx, SubtreeQuery{IDs: slices.Collect(maps.Keys(ids)), Keyed: true, Selection: selection}, nil, nil, len(ids))
	if err != nil {
		return err
	}
	out.Headers = listing.Headers
	return s.Reader.loadPageFaces(ctx, listing, selection, nil)
}

func (s *NotificationService) UnreadNotifications(ctx context.Context) (NotificationUnreadCounts, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous {
		return NotificationUnreadCounts{}, nil
	}
	rows, err := s.Repo.NotificationInbox(ctx, actor.Effective, NotificationInboxQuery{States: []string{"unread"}})
	if err != nil {
		return NotificationUnreadCounts{}, err
	}
	categories, spaces := map[string]int{}, map[uuid.UUID]int{}
	for _, row := range rows {
		refs, err := notificationRefs(row.Payload)
		if err != nil {
			return NotificationUnreadCounts{}, err
		}
		categories[row.Category]++
		for _, space := range refs.Spaces {
			spaces[space]++
		}
	}
	result := NotificationUnreadCounts{ByCategory: make([]NotificationCategoryCount, 0, len(categories)), BySpace: make([]NotificationSpaceCount, 0, len(spaces))}
	for category, count := range categories {
		result.ByCategory = append(result.ByCategory, NotificationCategoryCount{Category: category, Count: count})
	}
	for space, count := range spaces {
		result.BySpace = append(result.BySpace, NotificationSpaceCount{Space: space, Count: count})
	}
	slices.SortFunc(result.ByCategory, func(a, b NotificationCategoryCount) int { return strings.Compare(a.Category, b.Category) })
	slices.SortFunc(result.BySpace, func(a, b NotificationSpaceCount) int { return bytes.Compare(a.Space[:], b.Space[:]) })
	return result, nil
}

func (s *NotificationService) Mark(ctx context.Context, ids []uuid.UUID, categories []string, state string) error {
	actor := ActorFrom(ctx)
	if actor.Anonymous || actor.Effective == uuid.Nil {
		return domain.ErrForbidden
	}
	if len(ids) == 0 && state != "read" {
		return domain.ErrInvalid
	}
	return s.Repo.MarkNotifications(ctx, actor.Effective, ids, categories, state)
}
