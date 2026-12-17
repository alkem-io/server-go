package resolver

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/99designs/gqlgen/graphql"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
)

// socketSubscriptions bounds one socket: each subscription holds a goroutine and a NATS subscription.
const socketSubscriptions = 64

// SocketBudgetKey holds a WebSocket connection's *atomic.Int32 count of live subscriptions; they are served nowhere else.
type SocketBudgetKey struct{}

func (r *Resolver) Subscription() generated.SubscriptionResolver { return &subscriptionResolver{r} }

type subscriptionResolver struct{ *Resolver }

func (r *subscriptionResolver) ActivityCreated(ctx context.Context, scope uuid.UUID, types []string) (<-chan *model.Activity, error) {
	fields := graphql.GetFieldContext(ctx).Field.Selections
	selection := activitySelection(ctx, fields)
	messageText := selectsField(graphql.GetOperationContext(ctx), fields, "messageText")
	var last uuid.UUID
	return live(ctx, r, scope, r.created(scope), func(ctx context.Context, payload json.RawMessage) (*model.Activity, bool, error) {
		var created app.LiveCreation
		if err := json.Unmarshal(payload, &created); err != nil || created.Kind != "activity" {
			return nil, false, err
		}
		page, err := r.Svc.ActivityRead.Page(ctx, app.ActivityQuery{Space: &scope, RequireSpaceRead: true, Types: types, MessageText: messageText}, selection, 1, nil)
		if err != nil || len(page.Rows) == 0 || page.Rows[0].ID == last {
			return nil, false, err
		}
		last = page.Rows[0].ID
		activity, err := activityModel(page.Rows[0].ActivityRow, page.Headers)
		return activity, err == nil, err
	})
}

func (r *subscriptionResolver) ResponseCreated(ctx context.Context, post uuid.UUID) (<-chan *model.Post, error) {
	return r.posts(ctx, post, r.created(post), createdPost(1))
}

// ForumDiscussionCreated pushes the posts created under the forum's categories, two levels below it.
func (r *subscriptionResolver) ForumDiscussionCreated(ctx context.Context, forum uuid.UUID) (<-chan *model.Post, error) {
	return r.posts(ctx, forum, r.created(forum), createdPost(2))
}

func (r *subscriptionResolver) PostChanged(ctx context.Context, post uuid.UUID) (<-chan *model.Post, error) {
	return r.posts(ctx, post, func(ctx context.Context) (<-chan json.RawMessage, error) {
		return r.Svc.Live.FollowFact(ctx, "post.changed.v1", post)
	}, func(json.RawMessage) (uuid.UUID, error) { return post, nil })
}

func (r *subscriptionResolver) created(target uuid.UUID) func(context.Context) (<-chan json.RawMessage, error) {
	return func(ctx context.Context) (<-chan json.RawMessage, error) {
		return r.Svc.Live.FollowSignal(ctx, app.LiveCreated, target)
	}
}

// createdPost names a post created depth levels below the followed entity; anything else names none.
func createdPost(depth int) func(json.RawMessage) (uuid.UUID, error) {
	return func(payload json.RawMessage) (uuid.UUID, error) {
		var created app.LiveCreation
		if err := json.Unmarshal(payload, &created); err != nil || created.Kind != "post" || created.Depth != depth {
			return uuid.Nil, err
		}
		return created.ID, nil
	}
}

// posts pushes the post each event names (uuid.Nil: none), read under the subscriber; subscription roots bypass
// RootResolverMiddleware, so the post read's lookahead is attached here.
func (r *subscriptionResolver) posts(ctx context.Context, target uuid.UUID, follow func(context.Context) (<-chan json.RawMessage, error),
	named func(json.RawMessage) (uuid.UUID, error)) (<-chan *model.Post, error) {
	fields, err := collectBootFields(ctx, graphql.GetFieldContext(ctx).Field.Selections)
	if err != nil {
		return nil, err
	}
	return live(app.WithBootFields(ctx, fields), r, target, follow, func(ctx context.Context, payload json.RawMessage) (*model.Post, bool, error) {
		id, err := named(payload)
		if err != nil || id == uuid.Nil {
			return nil, false, err
		}
		filter := app.PostFilter{ID: &id, Order: "MANUAL"}
		if id != target {
			filter.Parent = &target
		}
		pushed, err := (&queryResolver{r.Resolver}).readPost(ctx, filter, fields.PostSelections, selectedPostReadFields(ctx, false))
		if errors.Is(err, domain.ErrForbidden) {
			return nil, false, nil
		}
		return pushed, pushed != nil, err
	})
}

func (r *subscriptionResolver) NotificationsUnreadCount(ctx context.Context) (<-chan int, error) {
	return live(ctx, r, uuid.Nil, func(ctx context.Context) (<-chan json.RawMessage, error) {
		return r.Svc.Live.FollowSignal(ctx, app.LiveInbox, app.ActorFrom(ctx).Effective)
	}, func(ctx context.Context, _ json.RawMessage) (int, bool, error) {
		counts, err := r.Svc.Notifications.UnreadNotifications(ctx)
		total := 0
		for _, count := range counts {
			total += count.Count
		}
		return total, err == nil, err
	})
}

// live refuses a subscriber without READ on target (uuid.Nil: the viewer's own data), then pushes each event's read
// under the subscriber; a denied or empty read pushes nothing, a failed read ends the subscription.
func live[T any](ctx context.Context, r *subscriptionResolver, target uuid.UUID, follow func(context.Context) (<-chan json.RawMessage, error),
	read func(context.Context, json.RawMessage) (T, bool, error)) (<-chan T, error) {
	budget, ok := ctx.Value(SocketBudgetKey{}).(*atomic.Int32)
	if !ok {
		return nil, fmt.Errorf("subscriptions are served over the WebSocket transport only: %w", domain.ErrInvalid)
	}
	if target != uuid.Nil {
		if allowed, err := r.Svc.Guard.CheckPrivilege(ctx, app.VerdictActor(ctx), target, credential.PrivilegeRead()); err != nil || !allowed {
			return nil, cmp.Or(err, domain.ErrForbidden)
		}
	}
	if budget.Add(1) > socketSubscriptions {
		budget.Add(-1)
		return nil, fmt.Errorf("more than %d subscriptions on one socket: %w", socketSubscriptions, domain.ErrInvalid)
	}
	events, err := follow(ctx)
	if err != nil {
		budget.Add(-1)
		return nil, err
	}
	pushes := make(chan T)
	go func(ctx context.Context) {
		defer budget.Add(-1)
		defer close(pushes)
		for {
			select {
			case <-ctx.Done():
				return
			case event := <-events:
				value, push, err := read(ctx, event)
				if err != nil {
					app.RequestLogger(ctx).Warn("subscription read failed", zap.Error(err))
					return
				}
				if !push {
					continue
				}
				select {
				case pushes <- value:
				case <-ctx.Done():
					return
				}
			}
		}
	}(ctx)
	return pushes, nil
}
