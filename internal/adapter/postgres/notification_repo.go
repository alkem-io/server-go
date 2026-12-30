package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
			recipients, err := bound.q.RemoveChatNotificationRows(ctx, sqlc.RemoveChatNotificationRowsParams{
				MessageID: *message, SourceKinds: []string{event.Kind, app.NativeMessageTextChangedKind},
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
	mentioned    []uuid.UUID
	push         *kind.PushEvent
	outcomes     map[uuid.UUID]kind.PushOutcome // each recipient's push-rule outcome for push
	pushersOnly  bool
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
			replaceKey: audience.ReplaceKey, excludePush: audience.ExcludePush, muteRoom: audience.MuteRoom, mentioned: audience.Mentioned,
			push: audience.Push, pushersOnly: audience.PushersOnly, supersededBy: audience.SupersededBy, noEmail: audience.NoEmail}
		if err := json.Unmarshal(purpose.Options, &plan); err != nil {
			return nil, nil, err
		}
		plan.Name = purpose.Name
		if plan.push != nil {
			plan.outcomes = map[uuid.UUID]kind.PushOutcome{}
		}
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
	rules, err := s.recipientPushRules(ctx, rows, plans)
	if err != nil {
		return nil, nil, err
	}
	return slices.DeleteFunc(rows, func(row sqlc.NotificationRecipientDecisionsRow) bool {
		return rules.silences(plans[row.PurposeID], row.RecipientID)
	}), plans, nil
}

// recipientPushRules is what decides whether a chat event notifies each recipient: their notification level of its
// room, their push rules, their display name (for a message's body) and whether they have a Matrix pusher, each read once
// for every recipient (#375).
type recipientPushRules struct {
	levels   map[[2]uuid.UUID]roomLevel
	rules    map[uuid.UUID]kind.PushRules
	settings map[uuid.UUID]kind.PushSettings
	names    map[uuid.UUID]string
	pushers  map[uuid.UUID]bool
}

func (s *BoundStore) recipientPushRules(ctx context.Context, rows []sqlc.NotificationRecipientDecisionsRow, plans map[uuid.UUID]notificationPurposePlan) (recipientPushRules, error) {
	var actors, rooms, pushed, named, pusherCandidates []uuid.UUID
	for _, row := range rows {
		plan := plans[row.PurposeID]
		if plan.muteRoom != uuid.Nil {
			actors, rooms = append(actors, row.RecipientID), append(rooms, plan.muteRoom)
		}
		if plan.push != nil {
			pushed = append(pushed, row.RecipientID)
		}
		if plan.push != nil && plan.push.Body != "" {
			named = append(named, row.RecipientID)
		}
		if plan.pushersOnly {
			pusherCandidates = append(pusherCandidates, row.RecipientID)
		}
	}
	result := recipientPushRules{rules: map[uuid.UUID]kind.PushRules{}, pushers: map[uuid.UUID]bool{}}
	var err error
	if result.levels, err = s.roomLevelPairs(ctx, actors, rooms); err != nil {
		return result, err
	}
	if len(pushed) > 0 {
		if result.settings, err = s.readPushSettings(ctx, pushed); err != nil {
			return result, err
		}
	}
	if result.names, err = s.displayNames(ctx, named); err != nil {
		return result, err
	}
	if len(pusherCandidates) > 0 {
		slices.SortFunc(pusherCandidates, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
		withPushers, err := s.q.ActorsWithPushers(ctx, slices.Compact(pusherCandidates))
		if err != nil {
			return result, err
		}
		for _, actor := range withPushers {
			result.pushers[actor] = true
		}
	}
	return result, nil
}

// displayNames is each actor's display name, which a message's body may contain.
func (s *BoundStore) displayNames(ctx context.Context, actors []uuid.UUID) (map[uuid.UUID]string, error) {
	if len(actors) == 0 {
		return nil, nil
	}
	slices.SortFunc(actors, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	faces, err := s.q.NotificationFaceValues(ctx, slices.Compact(actors))
	names := make(map[uuid.UUID]string, len(faces))
	for _, face := range faces {
		names[face.ID] = face.DisplayName
	}
	return names, err
}

// silences drops the reader: one without a pusher from a pushers-only purpose; else, for a chat event, unless their push
// rules notify them of it, and for any other purpose in a room, when they muted the room.
func (r recipientPushRules) silences(plan notificationPurposePlan, reader uuid.UUID) bool {
	level := r.levels[[2]uuid.UUID{reader, plan.muteRoom}]
	switch {
	case plan.pushersOnly && !r.pushers[reader]:
		return true
	case plan.push == nil:
		return level.muted
	}
	rules, compiled := r.rules[reader]
	if !compiled {
		rules = kind.NewPushRules(r.settings[reader], reader, r.names[reader])
		r.rules[reader] = rules
	}
	event := *plan.push
	event.MentionsMe, event.Muted = slices.Contains(plan.mentioned, reader), level.muted
	event.MentionsOnly, event.AllMessages, event.Quiet = level.mentionsOnly, level.allMessages, level.quiet
	outcome := rules.Evaluate(event)
	plan.outcomes[reader] = outcome
	return !outcome.Notify
}

// roomLevel is a reader's notification level of a room, translated from Matrix push rules into private tags.
type roomLevel struct{ muted, mentionsOnly, allMessages, quiet bool }

func (s *BoundStore) roomLevelPairs(ctx context.Context, actors, rooms []uuid.UUID) (map[[2]uuid.UUID]roomLevel, error) {
	if len(rooms) == 0 {
		return nil, nil
	}
	rows, err := s.q.MatrixActorStateForPairs(ctx, sqlc.MatrixActorStateForPairsParams{Actors: actors, Rooms: rooms, Name: "room_tags"})
	if err != nil {
		return nil, err
	}
	levels := make(map[[2]uuid.UUID]roomLevel, len(rows))
	for _, row := range rows {
		tags, err := decodeMatrixRoomTags(row.Value)
		if err != nil {
			return nil, err
		}
		_, muted := tags.Tags[app.MatrixMutedTag]
		_, mentionsOnly := tags.Tags[app.MatrixMentionsOnlyTag]
		rule, allMessages := tags.Tags[app.MatrixAllMessagesTag]
		levels[[2]uuid.UUID{row.ActorID, row.RoomID}] = roomLevel{muted, mentionsOnly, allMessages, rule.Quiet}
	}
	return levels, nil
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
				RoomID: fact.Room, MessageID: fact.Message, ReplyTo: fact.ReplyTo, EditID: fact.Edit,
			})
			chatSource = kind.ChatNotificationSource{Kind: row.RoomKind, Parent: row.ParentID, ParentType: row.ParentType,
				Author: row.AuthorID, AuthorType: row.AuthorType, Body: row.Body, EventBody: row.EventBody, ReplyAuthor: row.ReplyAuthor, Notice: row.Notice, RoomName: row.RoomName, Joined: row.Joined}
			chatSource.Mentioned, chatSource.RoomMention, chatSource.HasMentions = storedMentions(row.Mentions)
			chatErr, chatLoaded = mapErr(err), true
		}
		return chatSource, chatErr
	}, NotifiesRoom: func(ctx context.Context, room, actor uuid.UUID, conversation bool) (bool, error) {
		notifies, err := s.roomNotifiers(ctx, map[uuid.UUID]bool{room: true}, func(uuid.UUID) bool { return conversation })
		return notifies[[2]uuid.UUID{room, actor}], err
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
	var drafts []notificationDraft
	for i, target := range targets {
		channel, row := target.channel, target.row
		if !ready[i] {
			continue
		}
		plan := plans[row.PurposeID]
		if plan.render == nil {
			continue
		}
		draft, err := renderNotification(ctx, plan.render, kind.NotificationRenderInput{
			Event: event, Recipient: &row.RecipientID, Channel: channel, FirstName: row.FirstName,
			ProfilePath: headers[row.RecipientID].URL(headers), Push: plan.outcomes[row.RecipientID],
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
		drafts = append(drafts, draft)
	}
	nameInboxRows(drafts)
	return s.notificationEmailDestinations(ctx, event, plans, fixed, drafts)
}

// nameInboxRows gives each activity push the id of the inbox row its notice created for the same recipient in this
// intake, so a messenger app fetches that notice by node(id) (messaging-app, 2026-12-30). A push with no such row, a
// recipient without in-app for the purpose, names none.
func nameInboxRows(drafts []notificationDraft) {
	type key struct {
		recipient uuid.UUID
		purpose   string
	}
	inbox := make(map[key]uuid.UUID)
	for _, draft := range drafts {
		if draft.Channel == "inapp" {
			inbox[key{*draft.Recipient, draft.Purpose}] = draft.ID
		}
	}
	for i, draft := range drafts {
		id, ok := uuid.Nil, false
		if draft.Channel == "push" {
			id, ok = inbox[key{*draft.Recipient, draft.Purpose}]
		}
		var message app.PushMessage
		if !ok || json.Unmarshal(draft.Payload, &message) != nil || message.Type() != app.PushTypeActivity {
			continue
		}
		var payload map[string]json.RawMessage
		if json.Unmarshal(draft.Payload, &payload) == nil {
			payload["notification"], _ = json.Marshal(id)
			drafts[i].Payload, _ = json.Marshal(payload)
		}
	}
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
		if plan.render != nil && plan.Debounce[target.channel].Mode == "immediate" {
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
				Endpoint: row.Endpoint, Keys: row.Keys, App: row.App, Device: row.DeviceID, Live: row.Live})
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
	type timed struct {
		Recipient uuid.UUID `json:"recipient"`
		Key       string    `json:"state_key"`
		Mode      string    `json:"mode"`
		OutboxID  int64     `json:"outbox_id"`
		Position  int       `json:"position"`
		Quiet     int32     `json:"quiet"`
		Max       int32     `json:"max"`
	}
	ready := make([]bool, len(targets))
	var pending []timed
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
		pending = append(pending, timed{target.row.RecipientID, key, timing.Mode, outboxID, i, timing.Quiet, timing.Max})
	}
	if len(pending) == 0 {
		return ready, nil
	}
	raw, _ := json.Marshal(pending)
	positions, err := s.q.ScheduleNotificationWindows(ctx, raw)
	for _, position := range positions {
		ready[position] = true
	}
	return ready, mapErr(err)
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
	rooms, err := s.q.NotificationDigestRooms(ctx, sqlc.NotificationDigestRoomsParams{Recipient: recipient, RoomKinds: []string{roomKind}, Purpose: purpose,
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
	var mentionChannel *string
	if roomKind == "group" {
		mentionChannel = &channel
	}
	counts, err := s.unreadConversations(ctx, recipient, rooms, sqlc.NativeSyncUnreadParams{MentionChannel: mentionChannel})
	result := make([]kind.NotificationUnreadRoom, 0, len(counts))
	for _, room := range rooms { // counted under the reader's push rules (#375)
		if count := counts[[2]uuid.UUID{room.ID, uuid.Nil}].Notifications; count > 0 {
			result = append(result, kind.NotificationUnreadRoom{ID: room.ID, Name: room.Name, Count: count})
		}
	}
	return result, rooms[0].FirstName, err
}

// unreadConversations counts the reader's unread events in their direct and group rooms under their push rules, leaving
// out the rooms they muted (#375).
func (s *BoundStore) unreadConversations(ctx context.Context, reader uuid.UUID, rooms []sqlc.NotificationDigestRoomsRow, params sqlc.NativeSyncUnreadParams) (map[[2]uuid.UUID]unreadCount, error) {
	actors, ids := make([]uuid.UUID, len(rooms)), make([]uuid.UUID, len(rooms))
	for i, room := range rooms {
		actors[i], ids[i] = reader, room.ID
	}
	levels, err := s.roomLevelPairs(ctx, actors, ids)
	if err != nil {
		return nil, err
	}
	settings, err := s.readPushSettings(ctx, actors[:1])
	if err != nil {
		return nil, err
	}
	counted := make(map[uuid.UUID]unreadRoom, len(rooms))
	for _, room := range rooms {
		if level := levels[[2]uuid.UUID{reader, room.ID}]; !level.muted {
			counted[room.ID] = unreadRoom{oneToOne: room.Joined == 2, conversation: true, mentionsOnly: level.mentionsOnly, allMessages: level.allMessages}
		}
	}
	params.Recipient = reader
	return s.countUnread(ctx, kind.NewPushRules(settings[reader], reader, rooms[0].ViewerName), counted, params)
}

// MatrixPushCounts is a pusher owner's counts for their push gateway, as a homeserver sends them: the number of their
// direct and group rooms with unread notifications and their unread rings and call invites there, each under their push
// rules (#375).
func (s *Store) MatrixPushCounts(ctx context.Context, owner uuid.UUID) (app.MatrixPushCounts, error) {
	return readValue(ctx, s, func(ctx context.Context, bound *BoundStore) (app.MatrixPushCounts, error) {
		var counts app.MatrixPushCounts
		rooms, err := bound.q.NotificationDigestRooms(ctx, sqlc.NotificationDigestRoomsParams{Recipient: owner, RoomKinds: []string{"direct", "group"},
			Purpose: kind.ChatMatrixEventPurpose, Privilege: sqlc.AuthzPrivilege(credential.PrivilegeRead().String())})
		if err != nil || len(rooms) == 0 {
			return counts, err
		}
		unread, err := bound.unreadConversations(ctx, owner, rooms, sqlc.NativeSyncUnreadParams{CallTypes: matrixCallTypes})
		for _, count := range unread {
			if count.Notifications > 0 {
				counts.Unread++
			}
			counts.MissedCalls += count.calls
		}
		return counts, err
	})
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
		PageLimit: query.Limit, ID: query.ID, Categories: query.Categories, States: query.States, Space: query.Space, AfterCreated: query.AfterCreated, AfterID: query.AfterID, WithMessageText: query.MessageText,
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
			out[i] = app.PushSub{ID: row.ID, Transport: row.Transport, Status: row.Status, UserAgent: row.UserAgent, App: row.App}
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
		App: input.App, Device: input.Device, Class: transport.Class,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return app.PushSub{}, domain.ErrConflict
	}
	return app.PushSub{ID: row.ID, Transport: input.Transport, Status: row.Status, UserAgent: row.UserAgent, App: row.App}, mapErr(err)
}

func (s *BoundStore) SetPushStatus(ctx context.Context, actor, id uuid.UUID, status string) error {
	_, err := s.q.SetPushSubscriptionStatus(ctx, sqlc.SetPushSubscriptionStatusParams{ID: id, Actor: actor, Status: status})
	return mapErr(err)
}

func (s *BoundStore) DeletePush(ctx context.Context, actor, id uuid.UUID, device *string) error {
	_, err := s.q.DeletePushSubscription(ctx, sqlc.DeletePushSubscriptionParams{ID: id, Actor: actor, Device: device})
	return mapErr(err)
}

func (s *BoundStore) DeviceGrant(ctx context.Context, effectiveID uuid.UUID, deviceID string) (*app.DeviceGrant, error) {
	raw, err := s.q.MatrixDeviceGrant(ctx, sqlc.MatrixDeviceGrantParams{EffectiveID: effectiveID, DeviceID: deviceID})
	if err != nil {
		return nil, mapErr(err)
	}
	return decodeDeviceGrant(effectiveID, deviceID, raw)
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

func (r *notificationRepo) ListMatrixPushers(ctx context.Context, actor uuid.UUID) ([]app.MatrixPusher, error) {
	return readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]app.MatrixPusher, error) {
		rows, err := bound.q.ListMatrixPushers(ctx, actor)
		if err != nil {
			return nil, mapErr(err)
		}
		pushers := make([]app.MatrixPusher, len(rows))
		for i, keys := range rows {
			if err := json.Unmarshal(keys, &pushers[i]); err != nil {
				return nil, fmt.Errorf("matrix pusher: %w", err)
			}
		}
		return pushers, nil
	})
}

func (s *BoundStore) DeleteMatrixPusher(ctx context.Context, actor uuid.UUID, endpoint string) error {
	return mapErr(s.q.DeleteMatrixPusher(ctx, sqlc.DeleteMatrixPusherParams{Endpoint: endpoint, Actor: actor}))
}

func (s *BoundStore) DeleteOtherMatrixPushers(ctx context.Context, actor uuid.UUID, pusherApp, pushKey string) error {
	return mapErr(s.q.DeleteOtherMatrixPushers(ctx, sqlc.DeleteOtherMatrixPushersParams{App: pusherApp, Pushkey: pushKey, Actor: actor}))
}
