package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

type notificationRepo struct{ s *Store }

func (s *Store) Notifications() *notificationRepo { return &notificationRepo{s} }

func (s *Store) NotificationPushAdapters(ctx context.Context) ([]string, error) {
	return unboundQueries(s.source).NotificationPushAdapters(ctx)
}

func (s *Store) NotificationChannels(ctx context.Context, sources []string) (map[string]bool, error) {
	rows, err := unboundQueries(s.source).NotificationStartupPurposes(ctx, sources)
	if err != nil {
		return nil, mapErr(err)
	}
	channels := make(map[string]bool)
	for _, row := range rows {
		fixedEmail := kind.NotificationEmailForSource(row.SourceKind) != nil
		if fixedEmail {
			channels["email"] = true
		}
		if row.Purpose == "" {
			if fixedEmail {
				continue
			}
			return nil, fmt.Errorf("notification source %q has no purpose: %w", row.SourceKind, domain.ErrKindUnbound)
		}
		if _, err := kind.Notification(row.Purpose); err != nil {
			return nil, err
		}
		var purpose notificationPurposePlan
		if err := json.Unmarshal(row.Options, &purpose); err != nil {
			return nil, fmt.Errorf("notification purpose %q: %w", row.Purpose, err)
		}
		for _, channel := range purpose.Channels {
			channels[channel] = true
		}
		if purpose.SupportFallback {
			channels[kind.PlatformSupportDestination] = true
		}
	}
	return channels, nil
}

func (s *Store) MaterializeNotification(ctx context.Context, outboxID int64, origin string) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		row, err := bound.q.BeginNotificationIntake(ctx, outboxID)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil || row.ActivationExpired {
			return row.ActivationExpired, err
		}
		event := kind.OutboxEvent{Kind: row.Kind, AggregateID: row.AggregateID, Payload: row.Payload}
		message, err := kind.NotificationRemovedMessage(event)
		if err != nil {
			return false, err
		}
		if message != nil {
			// A removed message's notifications name its sender among their actor refs.
			var senderRefs []byte
			sender, err := bound.q.ChatMessageSender(ctx, *message)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return false, err
			}
			if sender != nil {
				senderRefs = []byte(`["` + sender.String() + `"]`)
			}
			recipients, err := bound.q.RemoveChatNotificationRows(ctx, sqlc.RemoveChatNotificationRowsParams{
				MessageID: *message, SourceKinds: []string{event.Kind, app.NativeMessageTextChangedKind}, SenderRefs: senderRefs,
			})
			bound.SignalAfterCommit(app.LiveInbox, recipients, nil)
			return false, err
		}
		return false, bound.projectNotifications(ctx, row, origin)
	})
}

type notificationPurposePlan struct {
	render       kind.NotificationRenderer
	replaceKey   *uuid.UUID
	muteRoom     uuid.UUID
	excludePush  *uuid.UUID
	supersededBy string
	noEmail      bool
	app.NotificationPurpose
	Debounce        app.NotificationTimings `json:"debounce"`
	ActorKinds      map[string][]string     `json:"channels_by_actor_kind"`
	SupportFallback bool                    `json:"support_fallback"`
}

type notificationDraft struct {
	ID       uuid.UUID `json:"id"`
	TypeID   uuid.UUID `json:"type_id"`
	Selector string    `json:"selector,omitempty"`
	app.NotificationDelivery
}

func (s *BoundStore) notificationDecisions(ctx context.Context, event kind.OutboxEvent, origin string, occurredAt time.Time, fixedEmail bool, purposeFilter string) ([]sqlc.NotificationRecipientDecisionsRow, map[uuid.UUID]notificationPurposePlan, error) {
	purposes, err := s.q.NotificationEventPurposes(ctx, event.Kind)
	if err != nil {
		return nil, nil, err
	}
	if len(purposes) == 0 {
		if fixedEmail {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("notification source %q has no purposes: %w", event.Kind, domain.ErrKindUnbound)
	}
	// A filter must name one of the source's purposes, but every purpose is still resolved:
	// another purpose's immediate notice can supersede the filtered digest.
	if purposeFilter != "" && !slices.ContainsFunc(purposes, func(purpose sqlc.NotificationEventPurposesRow) bool {
		return purpose.Name == purposeFilter
	}) {
		return nil, nil, domain.ErrInvalid
	}
	plans := make(map[uuid.UUID]notificationPurposePlan, len(purposes))
	type selector struct {
		PurposeID uuid.UUID `json:"purpose_id"`
		kind.NotificationAudience
	}
	selectors := make([]selector, 0, len(purposes))
	reads := s.notificationReads()
	reads.OccurredAt = occurredAt
	for _, purpose := range purposes {
		handler, err := kind.Notification(purpose.Name)
		if err != nil {
			return nil, nil, err
		}
		audience, render, err := handler.Resolve(ctx, event, origin, reads)
		if err != nil {
			return nil, nil, err
		}
		plan := notificationPurposePlan{render: render,
			replaceKey: audience.ReplaceKey, excludePush: audience.ExcludePush, muteRoom: audience.MuteRoom,
			supersededBy: audience.SupersededBy, noEmail: audience.NoEmail}
		if err := json.Unmarshal(purpose.Options, &plan); err != nil {
			return nil, nil, err
		}
		plan.Name = purpose.Name
		plan.SupportFallback = plan.SupportFallback && audience.FallbackToSupport
		plans[purpose.ID] = plan
		selectors = append(selectors, selector{purpose.ID, audience})
	}
	selectorsJSON, _ := json.Marshal(selectors)
	rows, err := s.q.NotificationRecipientDecisions(ctx, sqlc.NotificationRecipientDecisionsParams{
		Selectors: selectorsJSON, SourceID: event.AggregateID, Privilege: sqlc.AuthzPrivilege(credential.PrivilegeRead().String()),
	})
	if err != nil {
		return nil, nil, err
	}
	var actors, rooms []uuid.UUID
	for _, row := range rows {
		if room := plans[row.PurposeID].muteRoom; room != uuid.Nil {
			actors, rooms = append(actors, row.RecipientID), append(rooms, room)
		}
	}
	muted, err := s.mutedRoomPairs(ctx, actors, rooms)
	if err != nil {
		return nil, nil, err
	}
	return slices.DeleteFunc(rows, func(row sqlc.NotificationRecipientDecisionsRow) bool {
		return muted[[2]uuid.UUID{row.RecipientID, plans[row.PurposeID].muteRoom}]
	}), plans, nil
}

func (s *BoundStore) mutedRoomPairs(ctx context.Context, actors, rooms []uuid.UUID) (map[[2]uuid.UUID]bool, error) {
	if len(rooms) == 0 {
		return nil, nil
	}
	rows, err := s.q.MatrixRoomTagsForPairs(ctx, sqlc.MatrixRoomTagsForPairsParams{Actors: actors, Rooms: rooms})
	if err != nil {
		return nil, err
	}
	muted := make(map[[2]uuid.UUID]bool, len(rows))
	for _, row := range rows {
		tags, err := decodeMatrixRoomTags(row.Value)
		if err != nil {
			return nil, err
		}
		if _, mutedTag := tags.Tags[app.MatrixMutedTag]; mutedTag {
			muted[[2]uuid.UUID{row.ActorID, row.RoomID}] = true
		}
	}
	return muted, nil
}

func (s *BoundStore) notificationReads() kind.NotificationReads {
	var chatLoaded bool
	var chatSource kind.ChatNotificationSource
	var chatErr error
	var loaded bool
	var contact kind.ContactNotificationSource
	var loadErr error
	var membershipLoaded bool
	var membership kind.MembershipNotificationSource
	var membershipErr error
	contents := make(map[uuid.UUID]kind.ContentNotificationSource)
	var faceIDs []uuid.UUID
	var faces map[uuid.UUID]kind.NotificationFace
	return kind.NotificationReads{SpaceAdmins: func(ctx context.Context, member uuid.UUID) ([]kind.NotificationSpaceAdmin, error) {
		rows, err := s.q.NotificationSpaceAdmins(ctx, member)
		admins := make([]kind.NotificationSpaceAdmin, len(rows))
		for i, row := range rows {
			admins[i] = kind.NotificationSpaceAdmin{Recipient: row.RecipientID, Space: row.SpaceID, ScopeType: row.ScopeType}
		}
		return admins, mapErr(err)
	}, Membership: func(ctx context.Context, resource uuid.UUID, request *uuid.UUID, target uuid.UUID) (kind.MembershipNotificationSource, error) {
		if !membershipLoaded {
			row, err := s.q.NotificationMembershipSource(ctx, sqlc.NotificationMembershipSourceParams{
				ResourceID: resource, RequestID: request, TargetID: target, AdminRole: "admin",
			})
			membership = kind.MembershipNotificationSource{ResourceType: row.ResourceType, TargetType: row.TargetType,
				RequestState: row.RequestState, RequestKind: row.RequestKind, RequestExpired: row.RequestExpired,
				Message: row.Message, TargetParent: row.TargetParent, Administered: row.Administered, ScopeType: row.ScopeType}
			if err == nil && row.InvitedToParent && !row.RequestExpired {
				var ancestors []sqlc.MembershipMissingAncestorsRow
				ancestors, err = s.q.MembershipMissingAncestors(ctx, sqlc.MembershipMissingAncestorsParams{Resource: resource, Actor: target, EntryRole: "member"})
				for _, ancestor := range ancestors {
					membership.Ancestors = append(membership.Ancestors, ancestor.ID)
				}
			}
			membershipLoaded, membershipErr = true, mapErr(err)
		}
		return membership, membershipErr
	}, Content: func(ctx context.Context, id uuid.UUID) (kind.ContentNotificationSource, error) {
		if cached, ok := contents[id]; ok {
			return cached, nil
		}
		source, err := s.notificationContentSource(ctx, id)
		if err == nil {
			contents[id] = source
		}
		return source, err
	}, Faces: func(ctx context.Context, ids ...uuid.UUID) (map[uuid.UUID]kind.NotificationFace, error) {
		if faces != nil && slices.Equal(faceIDs, ids) {
			return faces, nil
		}
		current, err := s.notificationFaces(ctx, ids...)
		if err == nil {
			faceIDs, faces = slices.Clone(ids), current
		}
		return current, err
	}, Chat: func(ctx context.Context, fact kind.ChatNotificationFact) (kind.ChatNotificationSource, error) {
		if !chatLoaded {
			row, err := s.q.NotificationChatSource(ctx, sqlc.NotificationChatSourceParams{
				RoomID: fact.Room, MessageID: fact.Message, ReplyTo: fact.ReplyTo,
			})
			chatSource = kind.ChatNotificationSource{Kind: row.RoomKind, Parent: row.ParentID, ParentType: row.ParentType,
				Author: row.AuthorID, AuthorType: row.AuthorType, Body: row.Body, ReplyAuthor: row.ReplyAuthor, Notice: row.Notice, RoomName: row.RoomName}
			chatErr, chatLoaded = mapErr(err), true
		}
		return chatSource, chatErr
	}, Contact: func(ctx context.Context, fact kind.ContactNotificationFact) (kind.ContactNotificationSource, error) {
		if !loaded {
			row, err := s.q.NotificationContactSource(ctx, sqlc.NotificationContactSourceParams{MessageID: fact.Message, Recipient: fact.Recipient})
			loaded, loadErr = true, mapErr(err)
			if err == nil {
				faces, err := s.notificationFaces(ctx, row.Sender, fact.Recipient)
				contact = kind.ContactNotificationSource{Sender: row.Sender, RecipientType: row.RecipientType, Body: row.Body,
					Author: faces[row.Sender], Subject: faces[fact.Recipient]}
				loadErr = err
			}
		}
		return contact, loadErr
	}}
}

func (s *BoundStore) notificationContentSource(ctx context.Context, id uuid.UUID) (kind.ContentNotificationSource, error) {
	row, err := s.q.NotificationContentSource(ctx, id)
	if err != nil {
		return kind.ContentNotificationSource{}, mapErr(err)
	}
	source := kind.ContentNotificationSource{Parent: row.ParentID, ParentType: row.ParentType,
		Creator: row.Creator, Publisher: row.Publisher, Voters: row.Voters, Kind: row.Kind, Space: row.SpaceID, Visibility: row.Visibility, ScopeType: row.ScopeType, DocumentType: row.DocumentType}
	if row.Kind == "event" {
		source.Calendar, err = notificationCalendar(id, row)
		if err != nil {
			return kind.ContentNotificationSource{}, err
		}
	}
	return source, nil
}

func (s *BoundStore) projectNotifications(ctx context.Context, source sqlc.BeginNotificationIntakeRow, origin string) error {
	payload, err := s.q.RedactActivityPayload(ctx, source.Payload)
	if err != nil {
		return err
	}
	event := kind.OutboxEvent{Kind: source.Kind, AggregateID: source.AggregateID, Payload: payload}
	route := kind.NotificationEmailForSource(event.Kind)
	rows, plans, err := s.notificationDecisions(ctx, event, origin, source.CreatedAt, route != nil, "")
	var fixed []kind.FixedEmailDraft
	if err == nil && route != nil {
		fixed, err = route(ctx, event, source.ID, source.CreatedAt, origin, s, s.notificationFaces)
	}
	if errors.Is(err, kind.ErrNotificationSourceRemoved) {
		app.RequestLogger(ctx).Info("notification intake suppressed", zap.Int64("outboxID", source.ID), zap.String("outcome", "source_removed"))
		return nil
	}
	if errors.Is(err, kind.ErrNotificationSenderErased) {
		app.RequestLogger(ctx).Info("notification intake suppressed", zap.Int64("outboxID", source.ID), zap.String("outcome", "sender_erased"))
		return nil
	}
	if err != nil {
		return err
	}
	targets := notificationTargets(rows, plans)
	ready, err := s.scheduleNotifications(ctx, source.ID, targets, plans)
	if err != nil {
		return err
	}
	var recipients []uuid.UUID
	for i, target := range targets {
		if ready[i] && target.channel == "email" {
			recipients = append(recipients, target.row.RecipientID)
		}
	}
	var headers map[uuid.UUID]*app.NodeHeader
	if len(recipients) > 0 {
		headers, err = s.notificationRouteHeaders(ctx, recipients)
		if err != nil {
			return err
		}
	}
	drafts, err := s.notificationDrafts(ctx, source.ID, event, targets, ready, plans, headers, fixed)
	if err != nil {
		return err
	}
	return s.insertNotificationRows(ctx, source.ID, source.CreatedAt, drafts)
}

func (s *BoundStore) notificationDrafts(ctx context.Context, id int64, event kind.OutboxEvent, targets []notificationTarget, ready []bool,
	plans map[uuid.UUID]notificationPurposePlan, headers map[uuid.UUID]*app.NodeHeader, fixed []kind.FixedEmailDraft) ([]notificationDraft, error) {
	pushUsed := make(map[uuid.UUID]int32)
	var drafts []notificationDraft
	for i, target := range targets {
		channel, row := target.channel, target.row
		if !ready[i] || channel == "push" && pushUsed[row.RecipientID] >= row.Remaining {
			continue
		}
		plan := plans[row.PurposeID]
		if plan.render == nil {
			continue
		}
		draft, err := renderNotification(ctx, plan.render, kind.NotificationRenderInput{
			Event: event, Recipient: &row.RecipientID, Channel: channel, FirstName: row.FirstName,
			ProfilePath: headers[row.RecipientID].URL(headers),
		}, row.Purpose, row.Address)
		if errors.Is(err, domain.ErrNotFound) {
			app.RequestLogger(ctx).Info("notification intake suppressed", zap.Int64("outboxID", id),
				zap.String("purpose", row.Purpose), zap.String("outcome", "source_or_actor_erased"))
			plan.render = nil
			plans[row.PurposeID] = plan
			continue
		}
		if err != nil {
			return nil, err
		}
		if channel == "inapp" {
			draft.TypeID = row.PurposeID
			draft.ID = uuid.NewSHA1(row.RecipientID, fmt.Appendf(nil, "%d:%s", id, row.Purpose))
		}
		if channel == "push" {
			pushUsed[row.RecipientID]++
		}
		drafts = append(drafts, draft)
	}
	return s.notificationEmailDestinations(ctx, event, plans, fixed, drafts)
}

func (s *BoundStore) notificationEmailDestinations(ctx context.Context, event kind.OutboxEvent,
	plans map[uuid.UUID]notificationPurposePlan, fixed []kind.FixedEmailDraft, drafts []notificationDraft) ([]notificationDraft, error) {
	for _, plan := range plans {
		if plan.SupportFallback {
			payload, err := plan.render(ctx, kind.NotificationRenderInput{Event: event, Channel: "email"})
			if err != nil {
				return nil, err
			}
			drafts = append(drafts, notificationDraft{Selector: kind.PlatformSupportDestination,
				NotificationDelivery: app.NotificationDelivery{Purpose: plan.Name, Channel: "email", Payload: payload}})
		}
	}
	for _, row := range fixed {
		var destination json.RawMessage
		if row.Address != "" {
			destination, _ = json.Marshal(app.NotificationAddress{Address: row.Address})
		}
		drafts = append(drafts, notificationDraft{Selector: row.Selector, NotificationDelivery: app.NotificationDelivery{
			Recipient: row.Recipient, Purpose: row.Purpose, Channel: "email", Destination: destination, Payload: row.Payload}})
	}
	return drafts, nil
}

type notificationTarget struct {
	row     sqlc.NotificationRecipientDecisionsRow
	channel string
}

// A digest target gives way only when the same recipient has an immediate
// target on the same channel, after the shared preference and admission checks.
func notificationTargets(rows []sqlc.NotificationRecipientDecisionsRow, plans map[uuid.UUID]notificationPurposePlan) []notificationTarget {
	var targets []notificationTarget
	for _, row := range rows {
		targets = plans[row.PurposeID].appendTargets(targets, row)
	}
	return preferImmediateNotices(targets, plans)
}

func preferImmediateNotices(targets []notificationTarget, plans map[uuid.UUID]notificationPurposePlan) []notificationTarget {
	if !slices.ContainsFunc(targets, func(t notificationTarget) bool { return plans[t.row.PurposeID].supersededBy != "" }) {
		return targets
	}
	type key struct {
		recipient        uuid.UUID
		channel, purpose string
	}
	immediate := make(map[key]bool)
	for _, target := range targets {
		plan := plans[target.row.PurposeID]
		if plan.render != nil && plan.Debounce[target.channel].Mode == "immediate" &&
			(target.channel != "push" || target.row.Remaining > 0) {
			immediate[key{target.row.RecipientID, target.channel, target.row.Purpose}] = true
		}
	}
	return slices.DeleteFunc(targets, func(target notificationTarget) bool {
		return immediate[key{target.row.RecipientID, target.channel, plans[target.row.PurposeID].supersededBy}]
	})
}

func (p notificationPurposePlan) appendTargets(targets []notificationTarget, row sqlc.NotificationRecipientDecisionsRow) []notificationTarget {
	channels, restricted := p.ActorKinds[string(row.EntityType)]
	overrides := map[string]*bool{"inapp": row.InApp, "email": row.Email, "push": row.Push}
	for _, channel := range p.Channels {
		if !p.ChannelEnabled(channel, overrides[channel]) || restricted && !slices.Contains(channels, channel) ||
			channel == "push" && p.excludePush != nil && row.RecipientID == *p.excludePush ||
			channel == "email" && (p.noEmail || row.Address == nil || *row.Address == "") {
			continue
		}
		targets = append(targets, notificationTarget{row, channel})
	}
	return targets
}

func (s *BoundStore) notificationRouteHeaders(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]*app.NodeHeader, error) {
	rows, err := s.q.NotificationRouteParts(ctx, ids)
	headers := make(map[uuid.UUID]*app.NodeHeader, len(rows))
	for _, row := range rows {
		headers[row.ID] = &app.NodeHeader{ID: row.ID, ParentID: &row.ParentID, URLParts: row.Parts, URLRoot: row.Root}
	}
	return headers, err
}

func notificationCalendar(id uuid.UUID, row sqlc.NotificationContentSourceRow) (kind.NotificationCalendar, error) {
	doc := app.EventDocument{StartsAt: row.StartsAt, EndsAt: row.EndsAt, StartsOn: faceDate(row.StartsOn), EndsOn: faceDate(row.EndsOn), Title: row.Title,
		Description: row.Description, Location: app.EventLocation(row.Location)}
	event, err := doc.Calendar()
	if err != nil {
		return kind.NotificationCalendar{}, err
	}
	start, end := event.Start, event.End
	layout := "2 January 2006 (CET)"
	if !event.AllDay {
		zone, err := time.LoadLocation("Europe/Amsterdam")
		if err != nil {
			return kind.NotificationCalendar{}, err
		}
		start, end, layout = start.In(zone), end.In(zone), "2 January 2006 at 15:04 (CET)"
	}
	links := app.CalendarLinks(event)
	calendar := kind.NotificationCalendar{Type: row.EventType, When: start.Format(layout), Location: event.Location,
		Google: links[0].URL, Outlook: links[1].URL, ICS: app.CalendarICSPath(id)}
	if !start.Equal(end) {
		calendar.End = end.Format(layout)
	}
	return calendar, nil
}

func (s *BoundStore) notificationFaces(ctx context.Context, ids ...uuid.UUID) (map[uuid.UUID]kind.NotificationFace, error) {
	values, err := s.q.NotificationFaceValues(ctx, ids)
	if err != nil {
		return nil, err
	}
	headers, err := s.notificationRouteHeaders(ctx, ids)
	if err != nil {
		return nil, err
	}
	faces := make(map[uuid.UUID]kind.NotificationFace, len(values))
	for _, value := range values {
		face := kind.NotificationFace{Type: value.Type, DisplayName: value.DisplayName, FirstName: value.FirstName, Email: value.Email}
		if path := headers[value.ID].URL(headers); path != nil {
			face.Path = *path
		}
		faces[value.ID] = face
	}
	return faces, nil
}

func (s *Store) ReadNotificationInvitation(ctx context.Context, outboxID int64) (kind.NotificationInvitation, map[uuid.UUID]kind.NotificationFace, error) {
	var invite kind.NotificationInvitation
	var faces map[uuid.UUID]kind.NotificationFace
	err := s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		row, err := bound.q.PendingNotificationInvitation(ctx, outboxID)
		if err != nil {
			return mapErr(err)
		}
		invite = kind.NotificationInvitation{Resource: row.Resource, Author: row.Author, Type: row.ResourceType,
			Roles: row.Roles, Address: row.Address, Message: row.Message}
		faces, err = bound.notificationFaces(ctx, invite.Author, invite.Resource)
		if err == nil && (faces[invite.Author].DisplayName == "" || faces[invite.Resource].DisplayName == "") {
			return domain.ErrNotFound
		}
		return err
	})
	return invite, faces, err
}

func (s *BoundStore) PendingNotificationInvitation(ctx context.Context, outboxID int64) (string, error) {
	row, err := s.q.PendingNotificationInvitation(ctx, outboxID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return row.ResourceType, err
}

func renderNotification(ctx context.Context, render kind.NotificationRenderer, input kind.NotificationRenderInput, purpose string, address *string) (notificationDraft, error) {
	payload, err := render(ctx, input)
	draft := notificationDraft{NotificationDelivery: app.NotificationDelivery{Purpose: purpose, Recipient: input.Recipient, Channel: input.Channel, Payload: payload}}
	if input.Channel == "email" {
		draft.Destination, _ = json.Marshal(app.NotificationAddress{Address: *address})
	}
	return draft, err
}

func (s *Store) SweepNotifications(ctx context.Context) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		const batchSize int32 = 1000
		if err := bound.q.PruneNotificationAge(ctx, sqlc.PruneNotificationAgeParams{InboxDays: bound.deployment.Inbox.Days, BatchSize: batchSize}); err != nil {
			return err
		}
		return bound.q.SweepNotificationRows(ctx, sqlc.SweepNotificationRowsParams{BatchSize: batchSize, PushBadgeDays: app.IOSPushBadgeWindowDays,
			DeliveryAgeSeconds: bound.registry.deliveryAge.Seconds()})
	})
}

func (t *transaction) PruneNotificationInbox(ctx context.Context) (app.InboxPruneResult, error) {
	row, err := t.q.PruneNotificationInbox(ctx, sqlc.PruneNotificationInboxParams{
		InboxDays: t.deployment.Inbox.Days, InboxCap: t.deployment.Inbox.Cap,
	})
	return app.InboxPruneResult{RemovedCountOutsideRetentionPeriod: row.BeyondAge, RemovedCountExceedingUserLimit: row.BeyondCap}, err
}

func (s *Store) EnsureNotificationPartitions(ctx context.Context) error {
	return mapErr(unboundQueries(s.source).SweepNotificationPartitions(ctx))
}

func (s *Store) RecoverNotificationDeliveries(ctx context.Context, maxAgeSeconds int32) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.RecoverNotificationDeliveries(ctx, sqlc.RecoverNotificationDeliveriesParams{
			MaxAgeSeconds: maxAgeSeconds, ReclaimSeconds: int32(app.NotificationReclaimAge / time.Second), BatchSize: 100,
		})
	})
}

func (s *Store) ClaimNotificationDelivery(ctx context.Context, policy app.NotificationDeliveryPolicy) (app.NotificationDelivery, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.NotificationDelivery, error) {
		row, err := bound.q.ClaimNotificationDelivery(ctx, sqlc.ClaimNotificationDeliveryParams{
			MaxAttempts: policy.Attempts, MaxAgeSeconds: policy.MaxAgeSeconds,
		})
		return app.NotificationDelivery{OutboxID: row.OutboxID, Purpose: row.Purpose, Channel: row.Channel,
			Recipient: row.RecipientID, DestinationKey: row.DestinationKey, Attempts: row.Attempts,
			State: row.State, Destination: row.Destination, Payload: row.Payload}, err
	})
}

func (s *Store) FinishNotificationDelivery(ctx context.Context, row app.NotificationDelivery, state string, outcome *string) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.FinishNotificationDelivery(ctx, sqlc.FinishNotificationDeliveryParams{
			OutboxID: row.OutboxID, Purpose: row.Purpose, Channel: row.Channel, DestinationKey: row.DestinationKey,
			Attempts: row.Attempts, NewState: state, Outcome: outcome,
		})
	})
}

func (s *Store) NotificationPushBadge(ctx context.Context, recipient uuid.UUID) (int64, error) {
	badge, err := unboundQueries(s.source).NotificationPushBadge(ctx, recipient, app.IOSPushBadgeWindowDays)
	return badge, mapErr(err)
}

func (s *Store) NotificationPushTargets(ctx context.Context, recipient uuid.UUID) ([]app.NotificationPushTarget, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) ([]app.NotificationPushTarget, error) {
		rows, err := bound.q.NotificationPushTargets(ctx, recipient)
		targets := make([]app.NotificationPushTarget, 0, len(rows))
		for _, row := range rows {
			targets = append(targets, app.NotificationPushTarget{ID: row.ID, TransportID: row.TransportID, Adapter: row.Adapter, Class: row.Class,
				Endpoint: row.Endpoint, Keys: row.Keys})
		}
		return targets, mapErr(err)
	})
}

func (s *Store) RecordNotificationPush(ctx context.Context, recipient uuid.UUID, feedback []app.NotificationPushFeedback) error {
	raw, _ := json.Marshal(feedback)
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return bound.q.RecordNotificationPush(ctx, sqlc.RecordNotificationPushParams{Actor: recipient, Feedback: raw})
	})
}

func (s *BoundStore) scheduleNotifications(ctx context.Context, outboxID int64, targets []notificationTarget, plans map[uuid.UUID]notificationPurposePlan) ([]bool, error) {
	ready := make([]bool, len(targets))
	pending := make(map[notificationWindow]debounceSchedule)
	for i, target := range targets {
		plan := plans[target.row.PurposeID]
		timing := plan.Debounce[target.channel]
		key := target.row.Purpose + "/" + target.channel
		switch timing.Mode {
		case "immediate":
			ready[i] = true
			continue
		case "leading":
			if plan.replaceKey != nil {
				key += "/" + plan.replaceKey.String()
			}
		case "digest":
			key += "/digest"
		default:
			return nil, domain.ErrInvalid
		}
		window := notificationWindow{target.row.RecipientID, key}
		if _, twice := pending[window]; twice { // one statement could not schedule a window twice either
			return nil, domain.ErrInvalid
		}
		pending[window] = debounceSchedule{timing.Mode, i, timing.Quiet, timing.Max}
	}
	if len(pending) == 0 {
		return ready, nil
	}
	var now time.Time
	var kind uuid.UUID
	absent := make(map[notificationWindow]bool, len(pending))
	written, err := rewriteStoredJSON(ctx, func(ctx context.Context, missed []notificationWindow) ([]notificationWindow, [][]byte, error) {
		if missed == nil {
			missed = slices.Collect(maps.Keys(pending))
		}
		var params sqlc.NotificationWindowsParams
		for _, window := range missed {
			params.Recipients, params.StateKeys = append(params.Recipients, window.recipient), append(params.StateKeys, window.key)
		}
		rows, err := s.q.NotificationWindows(ctx, params)
		windows, values := make([]notificationWindow, len(rows)), make([][]byte, len(rows))
		for i, row := range rows {
			windows[i], values[i], now, kind = notificationWindow{row.Recipient, row.StateKey}, row.Value, row.Now, row.Kind
			absent[windows[i]] = row.Value == nil
		}
		return windows, values, err
	}, func(window notificationWindow, value map[string]json.RawMessage) (bool, error) {
		return pending[window].apply(value, absent[window], now, outboxID)
	}, func(ctx context.Context, windows []notificationWindow, observed, next [][]byte) ([]notificationWindow, error) {
		params := sqlc.WriteNotificationWindowsParams{Kind: kind, Observed: observed, Next: next}
		for _, window := range windows {
			params.Recipients, params.StateKeys = append(params.Recipients, window.recipient), append(params.StateKeys, window.key)
			params.Windows = append(params.Windows, window.recipient.String()+" "+window.key)
		}
		rows, err := s.q.WriteNotificationWindows(ctx, params)
		done := make([]notificationWindow, len(rows))
		for i, row := range rows {
			done[i] = notificationWindow{row.ActorID, row.StateKey}
		}
		return done, err
	})
	for _, window := range written {
		if schedule := pending[window]; schedule.mode == "leading" {
			ready[schedule.position] = true
		}
	}
	return ready, mapErr(err)
}

// notificationWindow is a recipient's debounce window: its core.notification_debounce state key.
type notificationWindow struct {
	recipient uuid.UUID
	key       string
}

type debounceSchedule struct {
	mode       string
	position   int
	quiet, max int32
}

// apply schedules one notification on its window at now: a leading window opens when absent or past its quiet time, and
// the notification goes out at once; a digest window starts pending, or moves its quiet time to now plus the quiet
// interval, but no later than its first pending time plus the maximum.
func (d debounceSchedule) apply(window map[string]json.RawMessage, absent bool, now time.Time, outboxID int64) (bool, error) {
	quiet := now.Add(time.Duration(d.quiet) * time.Second)
	if d.mode == "leading" {
		if !absent {
			until, err := windowTime(window["quiet_until"])
			if err != nil || until == nil || until.After(now) {
				return false, err
			}
		}
		clear(window)
		window["last_sent_at"], window["quiet_until"] = jsonTimestamp(now), jsonTimestamp(quiet)
		return true, nil
	}
	if absent {
		window["pending_outbox_id"] = strconv.AppendInt(nil, outboxID, 10)
		window["first_pending_at"] = jsonTimestamp(now)
	} else if first, err := windowTime(window["first_pending_at"]); err != nil {
		return false, err
	} else if first != nil && first.Add(time.Duration(d.max)*time.Second).Before(quiet) {
		quiet = first.Add(time.Duration(d.max) * time.Second)
	}
	window["quiet_until"] = jsonTimestamp(quiet)
	return true, nil
}

// windowTime reads a stored window time; absent or null is nil.
func windowTime(raw json.RawMessage) (*time.Time, error) {
	var text *string
	if raw == nil {
		return nil, nil
	}
	if err := json.Unmarshal(raw, &text); err != nil || text == nil {
		return nil, err
	}
	at, err := time.Parse(time.RFC3339Nano, *text)
	return &at, err
}

// jsonTimestamp is a time as PostgreSQL writes a timestamptz into JSON in a UTC session.
func jsonTimestamp(at time.Time) json.RawMessage {
	return json.RawMessage(`"` + at.UTC().Format("2006-01-02T15:04:05.999999-07:00") + `"`)
}

func (s *Store) MaterializeDueNotification(ctx context.Context, origin string) (bool, error) {
	return writeValue(ctx, s, func(ctx context.Context, bound *BoundStore) (bool, error) {
		row, err := bound.q.TakeDueNotificationDigest(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		parts := strings.Split(row.StateKey, "/")
		if parts[1] == "email" && (row.Email == nil || *row.Email == "") {
			return true, nil
		}
		handler, err := kind.Notification(parts[0])
		if err != nil {
			return false, err
		}
		payload, err := bound.q.RedactActivityPayload(ctx, row.Payload)
		if err != nil {
			return false, err
		}
		if handler.Due == nil {
			return false, fmt.Errorf("notification purpose %q has no digest: %w", parts[0], domain.ErrKindUnbound)
		}
		render := func(ctx context.Context, input kind.NotificationRenderInput) (json.RawMessage, error) {
			return handler.Due(ctx, input, origin, kind.NotificationReads{Unread: bound.notificationUnreadRooms})
		}
		draft, err := renderNotification(ctx, render, kind.NotificationRenderInput{
			Event:     kind.OutboxEvent{Kind: row.Kind, AggregateID: row.AggregateID, Payload: payload},
			Recipient: &row.ActorID, Channel: parts[1],
		}, parts[0], row.Email)
		if err != nil || draft.Payload == nil {
			return err == nil, err
		}
		return true, bound.insertNotificationRows(ctx, row.OutboxID, row.CreatedAt, []notificationDraft{draft})
	})
}

func (s *BoundStore) notificationUnreadRooms(ctx context.Context, recipient uuid.UUID, roomKind, purpose, channel string) ([]kind.NotificationUnreadRoom, string, error) {
	rooms, err := s.q.NotificationDigestRooms(ctx, sqlc.NotificationDigestRoomsParams{Recipient: recipient, RoomKind: roomKind, Purpose: purpose,
		Privilege: sqlc.AuthzPrivilege(credential.PrivilegeRead().String())})
	if err != nil || len(rooms) == 0 {
		return nil, "", err
	}
	var settings app.NotificationPurpose
	if err := json.Unmarshal(rooms[0].Options, &settings); err != nil {
		return nil, "", err
	}
	override := rooms[0].Push
	if channel == "email" {
		override = rooms[0].Email
	}
	if !settings.ChannelEnabled(channel, override) {
		return nil, "", nil
	}
	actors, ids := make([]uuid.UUID, len(rooms)), make([]uuid.UUID, len(rooms))
	for i, room := range rooms {
		actors[i], ids[i] = recipient, room.ID
	}
	muted, err := s.mutedRoomPairs(ctx, actors, ids)
	if err != nil {
		return nil, "", err
	}
	names := make(map[uuid.UUID]string, len(rooms))
	for _, room := range rooms {
		names[room.ID] = room.Name
	}
	ids = slices.DeleteFunc(ids, func(room uuid.UUID) bool { return muted[[2]uuid.UUID{recipient, room}] })
	if len(ids) == 0 {
		return nil, "", nil
	}
	var mentionChannel *string
	if roomKind == "group" {
		mentionChannel = &channel
	}
	unread, err := s.q.NativeSyncUnread(ctx, sqlc.NativeSyncUnreadParams{
		Recipient: recipient, Rooms: ids, MentionChannel: mentionChannel,
	})
	result := make([]kind.NotificationUnreadRoom, 0, len(unread))
	for _, row := range unread {
		result = append(result, kind.NotificationUnreadRoom{ID: row.RoomID, Name: names[row.RoomID], Count: row.Notifications})
	}
	return result, rooms[0].FirstName, err
}

func (s *BoundStore) insertNotificationRows(ctx context.Context, outboxID int64, createdAt time.Time, drafts []notificationDraft) error {
	if len(drafts) == 0 {
		return nil
	}
	raw, err := json.Marshal(drafts)
	if err != nil {
		return err
	}
	recipients, err := s.q.InsertNotificationRows(ctx, sqlc.InsertNotificationRowsParams{OutboxID: outboxID, CreatedAt: createdAt, Rows: raw})
	if err == nil && len(recipients) != 0 {
		err = s.q.CapNotificationInbox(ctx, sqlc.CapNotificationInboxParams{Recipients: recipients, InboxCap: s.deployment.Inbox.Cap})
	}
	s.SignalAfterCommit(app.LiveInbox, recipients, nil)
	return err
}

func (s *BoundStore) notificationInbox(ctx context.Context, recipient uuid.UUID, query app.NotificationInboxQuery) ([]sqlc.NotificationInboxRow, error) {
	rows, err := s.q.NotificationInbox(ctx, sqlc.NotificationInboxParams{
		Recipient: recipient, InboxDays: s.deployment.Inbox.Days, InboxCap: s.deployment.Inbox.Cap, Privilege: sqlc.AuthzPrivilege(credential.PrivilegeRead().String()), ContactSource: kind.ContactNotificationSourceKind,
		PageLimit: query.Limit, Categories: query.Categories, States: query.States, Space: query.Space, AfterCreated: query.AfterCreated, AfterID: query.AfterID, WithMessageText: query.MessageText,
		WithMessageMediaKind: query.MessageMediaKind, WithPayload: query.Payload,
	})
	return rows, mapErr(err)
}

func (r *notificationRepo) NotificationInbox(ctx context.Context, recipient uuid.UUID, query app.NotificationInboxQuery) ([]app.NotificationRow, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]app.NotificationRow, error) {
		rows, err := bound.notificationInbox(ctx, recipient, query)
		if err != nil {
			return nil, err
		}
		result := make([]app.NotificationRow, len(rows))
		for i, row := range rows {
			if row.HasContact {
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(row.Payload, &payload); err != nil {
					return nil, err
				}
				payload["message"], _ = json.Marshal(row.ContactBody)
				row.Payload, _ = json.Marshal(payload)
			}
			messageText := cardText(row.HasMessageText, row.MessageText, row.MessageMediaType, row.MessageFilename)
			result[i] = app.NotificationRow{ID: row.ID, Type: row.Type, Category: row.Category,
				Payload: row.Payload, MessageText: messageText, MessageMediaType: row.MessageMediaType,
				State: row.State, CreatedAt: row.CreatedAt, ReadAt: row.ReadAt}
		}
		return result, nil
	})
}

func (r *notificationRepo) MarkNotifications(ctx context.Context, recipient uuid.UUID, ids []uuid.UUID, categories []string, state string) error {
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		rows, err := bound.notificationInbox(ctx, recipient, app.NotificationInboxQuery{})
		if err != nil {
			return err
		}
		var selected []uuid.UUID
		for _, row := range rows {
			if slices.Contains(ids, row.ID) || len(ids) == 0 && row.State == "unread" &&
				(len(categories) == 0 || slices.Contains(categories, row.Category)) {
				selected = append(selected, row.ID)
			}
		}
		if len(selected) == 0 {
			return nil
		}
		changed, err := bound.q.MarkNotificationInbox(ctx, sqlc.MarkNotificationInboxParams{
			Recipient: recipient, Ids: selected, State: state, OnlyUnread: len(ids) == 0,
		})
		if changed > 0 {
			bound.SignalAfterCommit(app.LiveInbox, []uuid.UUID{recipient}, nil)
		}
		return mapErr(err)
	})
}

func (r *notificationRepo) ResetPushBadgeCount(ctx context.Context) error {
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error {
		changed, err := bound.q.ResetPushBadgeCount(ctx)
		if err == nil && changed == 0 {
			return domain.ErrForbidden
		}
		return mapErr(err)
	})
}

func (r *notificationRepo) WithNotificationWrite(ctx context.Context, write func(context.Context, app.NotificationWriteTx) error) error {
	return writeOnly(ctx, r.s, func(ctx context.Context, bound *BoundStore) error { return write(ctx, bound) })
}

func (r *notificationRepo) ListPush(ctx context.Context, userID uuid.UUID) ([]app.PushSub, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]app.PushSub, error) {
		rows, err := bound.q.ListPushSubscriptions(ctx, userID)
		if err != nil {
			return nil, mapErr(err)
		}
		out := make([]app.PushSub, len(rows))
		for i, row := range rows {
			out[i] = app.PushSub{ID: row.ID, Transport: row.Transport, Status: row.Status, UserAgent: row.UserAgent}
		}
		return out, nil
	})
}

func (s *BoundStore) FindPushTransport(ctx context.Context, transport string) (app.PushTransport, error) {
	row, err := s.q.FindPushTransport(ctx, transport)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.PushTransport{}, domain.ErrInvalid
	}
	return app.PushTransport{ID: row.ID, Class: row.Class, DeviceCap: row.DeviceCap}, mapErr(err)
}

func (s *BoundStore) OwnedPush(ctx context.Context, actor, id uuid.UUID) (app.PushTransport, error) {
	row, err := s.q.OwnedPushSubscription(ctx, sqlc.OwnedPushSubscriptionParams{ID: id, Actor: actor})
	return app.PushTransport{Class: row.Class, Status: row.Status, DeviceCap: row.DeviceCap}, mapErr(err)
}

func (s *BoundStore) BindPush(ctx context.Context, actor uuid.UUID, input app.PushRegistration, transport app.PushTransport) (app.PushSub, error) {
	row, err := s.q.UpsertPushSubscription(ctx, sqlc.UpsertPushSubscriptionParams{
		Actor: actor, TransportID: transport.ID, Endpoint: input.Endpoint, Keys: input.Keys, UserAgent: input.UserAgent,
		Class: transport.Class,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return app.PushSub{}, domain.ErrConflict
	}
	return app.PushSub{ID: row.ID, Transport: input.Transport, Status: row.Status, UserAgent: row.UserAgent}, mapErr(err)
}

func (s *BoundStore) SetPushStatus(ctx context.Context, actor, id uuid.UUID, status string) error {
	_, err := s.q.SetPushSubscriptionStatus(ctx, sqlc.SetPushSubscriptionStatusParams{ID: id, Actor: actor, Status: status})
	return mapErr(err)
}

func (s *BoundStore) DeletePush(ctx context.Context, actor, id uuid.UUID) error {
	_, err := s.q.DeletePushSubscription(ctx, sqlc.DeletePushSubscriptionParams{ID: id, Actor: actor})
	return mapErr(err)
}

func (s *BoundStore) TrimPush(ctx context.Context, actor, keep uuid.UUID, transport app.PushTransport) error {
	return mapErr(s.q.TrimPushSubscriptions(ctx, sqlc.TrimPushSubscriptionsParams{
		Actor: actor, Keep: keep, Class: transport.Class, OtherDevices: transport.DeviceCap - 1,
	}))
}

type settingsTx struct {
	*BoundStore
	*notificationRepo
}

func (s *Store) WithSettings(ctx context.Context, apply func(context.Context, app.SettingsTx) error) error {
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return apply(ctx, settingsTx{bound, bound.Notifications()})
	})
}

func (t settingsTx) UpdateActor(ctx context.Context, in app.UpdateActorInput) error {
	return t.Actors().UpdateActor(ctx, in)
}

func (r *notificationRepo) GetSettingType(ctx context.Context, namespace, name string) (app.SettingType, bool, error) {
	var result0 app.SettingType
	var result1 bool
	var result2 error
	result2 = r.s.WithReadTransaction(ctx, func(ctx context.Context, bound *BoundStore) error {
		result0, result1, result2 = func(ctx context.Context) (app.SettingType, bool, error) {
			row, err := bound.q.GetSettingType(ctx, sqlc.GetSettingTypeParams{Namespace: namespace, Name: name})
			if errors.Is(err, pgx.ErrNoRows) {
				return app.SettingType{}, false, nil
			}
			if err != nil {
				return app.SettingType{}, false, mapErr(err)
			}
			var entityTypes []app.AuthorizationEntityType
			if row.Etype != nil {
				entityTypes = make([]app.AuthorizationEntityType, len(row.Etype))
				for i, entityType := range row.Etype {
					entityTypes[i] = app.AuthorizationEntityType(entityType)
				}
			}
			return app.SettingType{ID: row.ID, WritePrivilege: row.WritePrivilege, Etype: entityTypes, HasSchema: row.HasSchema}, true, nil
		}(ctx)
		return result2
	})
	return result0, result1, result2
}

func (s *BoundStore) StoredSetting(ctx context.Context, entity, attrTypeID uuid.UUID) (json.RawMessage, error) {
	value, err := s.q.ReadStoredSetting(ctx, sqlc.ReadStoredSettingParams{Entity: entity, AttributeTypeID: attrTypeID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return value, mapErr(err)
}

// SetEntitySetting writes a setting and returns the attribute value it replaced.
func (r *notificationRepo) SetEntitySetting(ctx context.Context, entity, attrTypeID uuid.UUID, value json.RawMessage, updatedBy *uuid.UUID) (json.RawMessage, error) {
	return writeValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (json.RawMessage, error) {
		owned, err := ownTexts(ctx, bound, entity, value)
		if err != nil {
			return nil, err
		}
		result, err := bound.q.SetEntitySetting(ctx, sqlc.SetEntitySettingParams{
			Entity: entity, AttributeTypeID: attrTypeID, Value: owned[0], UpdatedBy: updatedBy,
		})
		if err != nil {
			return nil, mapErr(err)
		}
		if !result.Written {
			return nil, domain.ErrInvalid
		}
		if !result.Attribute {
			bound.recordAccessChange(accessSubtree, entity)
		}
		return result.Previous, nil
	})
}

func (r *notificationRepo) SettingTargetType(ctx context.Context, id uuid.UUID) (app.AuthorizationEntityType, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) (app.AuthorizationEntityType, error) {
		t, err := bound.q.GetSettingActorType(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", domain.ErrInvalid
		}
		return app.AuthorizationEntityType(t), mapErr(err)
	})
}

// FactSettings are the namespace's fact-backed settings declared for the entity's type, each as its current JSON value.
func (s *BoundStore) FactSettings(ctx context.Context, id uuid.UUID, namespace string) (map[string]json.RawMessage, error) {
	rows, err := s.q.ReadFactSettings(ctx, sqlc.ReadFactSettingsParams{ID: id, Namespace: namespace})
	if err != nil {
		return nil, mapErr(err)
	}
	values := make(map[string]json.RawMessage, len(rows))
	for _, row := range rows {
		scalar, ok := factScalar(row.ValueKind, factCells{row.StoredKind, row.StoredBoolean, row.StoredNumber, row.StoredText},
			factCells{row.DefaultKind, row.DefaultBoolean, row.DefaultNumber, row.DefaultText})
		if !ok {
			continue
		}
		if values[row.Name], err = json.Marshal(scalar); err != nil {
			return nil, err
		}
	}
	return values, nil
}

func (s *BoundStore) PatchNotificationPreferences(ctx context.Context, user uuid.UUID, selectPatch func([]app.NotificationPurpose) (map[uuid.UUID]app.NotificationPreferencePatch, error)) error {
	etype, err := s.q.GetTargetEntityType(ctx, user)
	if err != nil {
		return err
	}
	if etype != sqlc.AuthzEntityTypeUser {
		return domain.ErrInvalid
	}
	rows, err := s.q.NotificationPreferencePurposes(ctx)
	if err != nil {
		return err
	}
	purposes := make([]app.NotificationPurpose, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row.Options, &purposes[i]); err != nil {
			return err
		}
		purposes[i].ID, purposes[i].Name = row.ID, row.Name
	}
	patch, err := selectPatch(purposes)
	if err != nil || len(patch) == 0 {
		return err
	}
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	if err := s.q.UpsertNotificationPreferences(ctx, sqlc.UpsertNotificationPreferencesParams{UserID: user, Patch: raw}); err != nil {
		return err
	}
	return s.q.DeleteDefaultNotificationPreferences(ctx, sqlc.DeleteDefaultNotificationPreferencesParams{
		UserID: user, Patch: raw,
	})
}
