package resolver

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"

	"github.com/99designs/gqlgen/graphql"

	"github.com/google/uuid"
	"github.com/vektah/gqlparser/v2/ast"

	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func (r *Resolver) NotificationKindInfo() generated.NotificationKindInfoResolver {
	return notificationKindInfoResolver{}
}

type notificationKindInfoResolver struct{}

func (notificationKindInfoResolver) Debounce(_ context.Context, purpose *model.NotificationKindInfo, channel string) (*model.NotificationDebounce, error) {
	switch channel {
	case "inapp", "email", "push":
	default:
		return nil, domain.ErrInvalid
	}
	timing := purpose.ChannelDebounce[channel]
	return &model.NotificationDebounce{Quiet: int(timing.Quiet), Max: int(timing.Max)}, nil
}

func (r *queryResolver) Notifications(ctx context.Context, categories []model.NotificationCategory, space *uuid.UUID, states []model.NotificationState, first *int, after *string) (*model.NotificationConnection, error) {
	if err := mounted(r.Svc.Notifications); err != nil {
		return nil, err
	}
	operation, nodes := graphql.GetOperationContext(ctx), connectionNodes(ctx)
	page, err := r.Svc.Notifications.Notifications(ctx, firstOr(first), after, app.NotificationInboxQuery{
		Categories:       lowerEnums(categories),
		States:           lowerEnums(states),
		Space:            space,
		MessageText:      selectsField(operation, "messageText", nodes...),
		MessageMediaKind: selectsField(operation, "messageMediaKind", nodes...),
		Payload:          selectsField(operation, "payload", nodes...),
	}, referenceSelection(ctx, "Notification", nodes...))
	if err != nil {
		return nil, err
	}
	result := &model.NotificationConnection{Edges: []model.NotificationEdge{}, PageInfo: &model.PageInfo{HasNextPage: page.HasNext, HasPreviousPage: page.HasPrevious}}
	for _, row := range page.Rows {
		node, err := notificationNode(row, page.Headers)
		if err != nil {
			return nil, err
		}
		result.Edges = append(result.Edges, model.NotificationEdge{Node: node, Cursor: row.Cursor})
	}
	if n := len(result.Edges); n > 0 {
		result.PageInfo.StartCursor, result.PageInfo.EndCursor = &result.Edges[0].Cursor, &result.Edges[n-1].Cursor
	}
	return result, nil
}

func (r *mutationResolver) MarkNotifications(ctx context.Context, ids []uuid.UUID, categories []model.NotificationCategory, state model.NotificationState) (*model.Viewer, error) {
	if err := mounted(r.Svc.Notifications); err != nil {
		return nil, err
	}
	if err := r.Svc.Notifications.Mark(ctx, ids, lowerEnums(categories), strings.ToLower(string(state))); err != nil {
		return nil, err
	}
	return (&queryResolver{r.Resolver}).Viewer(ctx)
}

func (r *viewerResolver) Unread(ctx context.Context, _ *model.Viewer) (*model.UnreadCounts, error) {
	if err := mounted(r.Svc.Notifications); err != nil {
		return nil, err
	}
	counts, err := r.Svc.Notifications.UnreadNotifications(ctx)
	if err != nil {
		return nil, err
	}
	result := &model.UnreadCounts{ByCategory: make([]model.CategoryCount, 0, len(counts.ByCategory)), BySpace: make([]model.SpaceUnreadCount, 0, len(counts.BySpace))}
	for _, count := range counts.ByCategory {
		result.Notifications += count.Count
		result.ByCategory = append(result.ByCategory, model.CategoryCount{Category: model.NotificationCategory(strings.ToUpper(count.Category)), Count: count.Count})
	}
	for _, count := range counts.BySpace {
		result.BySpace = append(result.BySpace, model.SpaceUnreadCount{SpaceID: count.Space, Count: count.Count})
	}
	return result, nil
}

func (r *mutationResolver) SubscribePush(ctx context.Context, transport, endpoint string, keys any, userAgent, pushApp *string) (*model.PushSubscription, error) {
	if err := mounted(r.Svc.Notifications); err != nil {
		return nil, err
	}
	input := app.PushRegistration{Transport: transport, Endpoint: endpoint, UserAgent: userAgent, App: pushApp}
	if keys != nil {
		input.Keys, _ = json.Marshal(keys)
	}
	subscription, err := r.Svc.Notifications.SubscribePush(ctx, input)
	if err != nil {
		return nil, err
	}
	model := pushModel(subscription)
	return &model, nil
}

func (r *mutationResolver) UnsubscribePush(ctx context.Context, id uuid.UUID) (bool, error) {
	return r.setPushEnabled(ctx, id, false)
}

func (r *mutationResolver) EnablePush(ctx context.Context, id uuid.UUID) (bool, error) {
	return r.setPushEnabled(ctx, id, true)
}

func (r *mutationResolver) ResetPushBadgeCount(ctx context.Context) (bool, error) {
	if err := mounted(r.Svc.Notifications); err != nil {
		return false, err
	}
	err := r.Svc.Notifications.ResetPushBadgeCount(ctx)
	return err == nil, err
}

func (r *mutationResolver) setPushEnabled(ctx context.Context, id uuid.UUID, enabled bool) (bool, error) {
	if err := mounted(r.Svc.Notifications); err != nil {
		return false, err
	}
	err := r.Svc.Notifications.SetPushEnabled(ctx, id, enabled)
	return err == nil, err
}

func (r *mutationResolver) SetSettings(ctx context.Context, id uuid.UUID, namespace string, name string, value any) (model.Actor, error) {
	if err := mounted(r.Svc.Settings); err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if value != nil {
		b, err := json.Marshal(value)
		if err != nil {
			return nil, domain.ErrInvalid
		}
		raw = b
	}
	actorID, err := r.Svc.Settings.SetSetting(ctx, id, namespace, name, raw)
	if err != nil {
		return nil, err
	}
	node, err := (&queryResolver{r.Resolver}).Node(ctx, actorID)
	if err != nil {
		return nil, err
	}
	actor, ok := node.(model.Actor)
	if !ok {
		return nil, domain.ErrInvalid
	}
	return actor, nil
}

func (r *mutationResolver) SetSecondFactorRequirement(ctx context.Context, id uuid.UUID, required bool) (uuid.UUID, error) {
	if err := mounted(r.Svc.Settings); err != nil {
		return uuid.Nil, err
	}
	return r.Svc.Settings.SetSecondFactorRequirement(ctx, id, required)
}

func (r *viewerResolver) PushSubscriptions(ctx context.Context, _ *model.Viewer) ([]model.PushSubscription, error) {
	if err := mounted(r.Svc.Notifications); err != nil {
		return nil, err
	}
	devices, err := r.Svc.Notifications.PushSubscriptions(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]model.PushSubscription, len(devices))
	for i, device := range devices {
		result[i] = pushModel(device)
	}
	return result, nil
}

// ---- model builders ----

func firstOr(first *int) int {
	if first != nil {
		return *first
	}
	return 20
}

func pushModel(s app.PushSub) model.PushSubscription {
	return model.PushSubscription{ID: s.ID, Transport: s.Transport, Status: s.Status, UserAgent: s.UserAgent, App: s.App}
}

func lowerEnums[T ~string](values []T) []string {
	if len(values) == 0 {
		return nil // nil = no filter; an empty non-nil slice would match nothing
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, strings.ToLower(string(value)))
	}
	return out
}

func decodeJSONValue(raw json.RawMessage, dst *any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

// notificationNode is an inbox row with the faces of the refs its page read.
func notificationNode(row app.NotificationItem, headers map[uuid.UUID]*app.NodeHeader) (*model.Notification, error) {
	node, err := notificationModel(row.NotificationRow)
	if err != nil {
		return nil, err
	}
	node.Actor, node.Space = activityActorRef(row.Refs.Actor, headers), activitySpaceRef(row.Refs.Space, headers)
	node.Subject, err = activitySubjectRef(row.Refs.Subject, headers)
	return node, err
}

// inboxNode is the viewer's own inbox row by id, as their inbox shows it (the same read, its authorization and retention),
// for node(id): a messenger app fetches the notice an activity push names (035 contracts/push.md §3). Nil for anyone else.
func (r *queryResolver) inboxNode(ctx context.Context, id uuid.UUID, selections ast.SelectionSet) (model.Node, error) {
	if r.Svc.Notifications == nil {
		return nil, nil
	}
	operation := graphql.GetOperationContext(ctx)
	page, err := r.Svc.Notifications.Notifications(ctx, 1, nil, app.NotificationInboxQuery{ID: &id,
		MessageText:      selectsField(operation, "messageText", selections),
		MessageMediaKind: selectsField(operation, "messageMediaKind", selections),
		Payload:          selectsField(operation, "payload", selections),
	}, referenceSelection(ctx, "Notification", selections))
	if err != nil || len(page.Rows) == 0 {
		return nil, err
	}
	return notificationNode(page.Rows[0], page.Headers)
}

func notificationModel(row app.NotificationRow) (*model.Notification, error) {
	node := &model.Notification{
		ID: row.ID, EntityType: "notification", Type: row.Type,
		Category:  model.NotificationCategory(strings.ToUpper(row.Category)),
		State:     model.NotificationState(strings.ToUpper(row.State)),
		CreatedAt: row.CreatedAt, ReadAt: row.ReadAt, MessageText: row.MessageText,
	}
	switch row.MessageMediaType {
	case "image":
		node.MessageMediaKind = new(model.NotificationMessageMediaKindImage)
	case "file", "audio", "video":
		node.MessageMediaKind = new(model.NotificationMessageMediaKindFile)
	}
	return node, decodeJSONValue(row.Payload, &node.Payload)
}

func visibleHeader(h *app.NodeHeader) bool {
	return h.OwnIdentity || h.Has("READ_META") || h.Has("READ")
}

func (r *queryResolver) NotificationRecipients(ctx context.Context, in model.NotificationRecipientsInput, first *int, after *string) (*model.NotificationRecipientResult, error) {
	if err := mounted(r.Svc.Notifications); err != nil {
		return nil, err
	}
	fields, ok := in.Context.(map[string]any)
	if in.Context != nil && !ok {
		return nil, domain.ErrInvalid
	}
	page, err := r.Svc.Notifications.Preview(ctx, in.SourceKind, *cmp.Or(in.Purpose, new("")), in.EntityID, fields, in.TriggeredBy, firstOr(first), after)
	if err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, 0, len(page.Recipients)+1)
	for _, recipient := range page.Recipients {
		ids = append(ids, recipient.ID)
	}
	if in.TriggeredBy != nil {
		ids = append(ids, *in.TriggeredBy)
	}
	if len(ids) == 0 {
		return notificationPreviewFaces(page, nil, nil), nil
	}
	meta, err := r.Svc.Subtree.ReadMeta(ctx, ids, []string{"displayName"})
	if err != nil {
		return nil, err
	}
	return notificationPreviewFaces(page, meta, in.TriggeredBy), nil
}

func notificationPreviewFaces(page app.NotificationPreviewPage, meta map[uuid.UUID]*app.Meta, trigger *uuid.UUID) *model.NotificationRecipientResult {
	out := &model.NotificationRecipientResult{EmailRecipients: []model.NotificationRecipientFace{},
		InAppRecipients: []model.NotificationRecipientFace{}, PushRecipients: []model.NotificationRecipientFace{},
		EndCursor: page.NextCursor, HasNextPage: page.NextCursor != nil}
	for _, recipient := range page.Recipients {
		name := meta[recipient.ID]
		if name == nil {
			continue
		}
		face := model.NotificationRecipientFace{ID: recipient.ID, DisplayName: name.DisplayName}
		if recipient.Email {
			out.EmailRecipients = append(out.EmailRecipients, face)
		}
		if recipient.InApp {
			out.InAppRecipients = append(out.InAppRecipients, face)
		}
		if recipient.Push {
			out.PushRecipients = append(out.PushRecipients, face)
		}
	}
	if trigger != nil && meta[*trigger] != nil {
		out.TriggeredBy = &model.NotificationRecipientFace{ID: *trigger, DisplayName: meta[*trigger].DisplayName}
	}
	return out
}
