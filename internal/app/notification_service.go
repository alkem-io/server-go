package app

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/secretbox"
)

// pageMax caps every 09a list page (budgets.tsv; the SDL default is 20).
const pageMax = 100

// NotificationRepository is the outbound port for the notifications
// read surface and the push-device + setting writes.
type NotificationRepository interface {
	ResetPushBadgeCount(context.Context) error
	NotificationInbox(ctx context.Context, recipient uuid.UUID) ([]NotificationRow, error)
	NotificationPreview(ctx context.Context, event kind.OutboxEvent, origin, purpose string, after uuid.UUID, limit int) ([]NotificationPreviewRecipient, error)
	MarkNotifications(ctx context.Context, recipient uuid.UUID, ids []uuid.UUID, categories []string, state string) error
	ListPush(ctx context.Context, userID uuid.UUID) ([]PushSub, error)
	WithNotificationWrite(ctx context.Context, write func(context.Context, NotificationWriteTx) error) error
}

type NotificationCategoryCount struct {
	Category string
	Count    int
}

type NotificationRow struct {
	ID        uuid.UUID
	Type      string
	Category  string
	Payload   json.RawMessage
	State     string
	CreatedAt time.Time
	ReadAt    *time.Time
}

type NotificationItem struct {
	NotificationRow
	Cursor string
}
type NotificationPageResult struct {
	Rows        []NotificationItem
	HasNext     bool
	HasPrevious bool
}

// NotificationService serves the client read/config/device surface:
// the notification inbox and marks, the push-device registry
// and setting-kind writes. It ships no producer, consumer or outbox side effect.
type NotificationService struct {
	Repo             NotificationRepository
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

// Each list names its own limit until release.
const (
	membersPageLimit    = 500
	requestsPageLimit   = 500
	actorFacesByIDLimit = 500
)

func clampFirst(first int) (int32, error) {
	return clampPage(first, pageMax)
}

func clampPage(first, maxFirst int) (int32, error) {
	if first < 1 || first > maxFirst || first >= math.MaxInt32 {
		return 0, domain.ErrInvalid
	}
	return int32(first + 1), nil // +1 over-fetch to detect hasNextPage
}

// Notifications returns the viewer's own inbox page. Anonymous viewers
// have no inbox and get an empty page. Archived rows are hidden.
func (s *NotificationService) Notifications(ctx context.Context, categories []string, first int, after *string) (*NotificationPageResult, error) {
	a := ActorFrom(ctx)
	if a.Anonymous {
		return &NotificationPageResult{}, nil
	}
	if _, err := clampFirst(first); err != nil {
		return nil, err
	}
	var cursor notifCursor
	if after != nil {
		decoded, err := base64.RawURLEncoding.DecodeString(*after)
		if err != nil || json.Unmarshal(decoded, &cursor) != nil || cursor.ID == uuid.Nil {
			return nil, domain.ErrInvalid
		}
	}
	rows, err := s.Repo.NotificationInbox(ctx, a.Effective)
	if err != nil {
		return nil, err
	}
	out := &NotificationPageResult{HasPrevious: after != nil}
	for _, row := range rows {
		if row.State == "archived" || len(categories) != 0 && !slices.Contains(categories, row.Category) {
			continue
		}
		if after != nil && cmp.Or(row.CreatedAt.Compare(cursor.At), slices.Compare(row.ID[:], cursor.ID[:])) >= 0 {
			continue
		}
		if len(out.Rows) == first {
			out.HasNext = true
			break
		}
		out.Rows = append(out.Rows, NotificationItem{NotificationRow: row, Cursor: encodeJSONCursor(notifCursor{At: row.CreatedAt, ID: row.ID})})
	}
	return out, nil
}

func (s *NotificationService) UnreadNotifications(ctx context.Context) ([]NotificationCategoryCount, error) {
	actor := ActorFrom(ctx)
	if actor.Anonymous {
		return nil, nil
	}
	rows, err := s.Repo.NotificationInbox(ctx, actor.Effective)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, row := range rows {
		if row.State == "unread" {
			counts[row.Category]++
		}
	}
	result := make([]NotificationCategoryCount, 0, len(counts))
	for category, count := range counts {
		result = append(result, NotificationCategoryCount{Category: category, Count: count})
	}
	slices.SortFunc(result, func(a, b NotificationCategoryCount) int { return strings.Compare(a.Category, b.Category) })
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
