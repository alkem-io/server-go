package kind

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/alkem-io/server-go/internal/domain/entity"
)

type notificationOutcomeFact struct {
	Actor    uuid.UUID   `json:"actor_id"`
	Affected []uuid.UUID `json:"affected_actor_ids"`
	Reaction string      `json:"reaction"`
	Added    []string    `json:"added"`
	Removed  []string    `json:"removed"`
	Status   string      `json:"post_status"`
}

func init() {
	RegisterNotification("platform_admin_user_email_changed", NotificationHandler{Resolve: globalEmailChangeNotice})
	RegisterNotification("space_admin_user_email_changed", NotificationHandler{Resolve: spaceAdminEmailChangeNotice})
	RegisterNotification("platform_admin_user_profile_removed", NotificationHandler{Resolve: profileRemovedNotice})
	RegisterNotification("platform_admin_user_global_role_changed", NotificationHandler{Resolve: globalRoleNotice})
	registerPostOutcome("forum_discussion", "forum_created", forumDiscussionRecipients)
	registerPostOutcome("space_collaboration_callout_reaction", "reaction", reactionRecipients)
	registerPostOutcome("space_collaboration_poll_vote_cast_on_own_poll", "poll_owner_vote", func(f notificationOutcomeFact, p ContentNotificationSource, _ uuid.UUID) NotificationAudience {
		return recipientsNamed(p.Creator).except(f.Actor)
	})
	registerPostOutcome("space_collaboration_poll_vote_cast_on_poll_i_voted_on", "poll_other_vote", func(f notificationOutcomeFact, p ContentNotificationSource, _ uuid.UUID) NotificationAudience {
		return recipientsNamed(p.Voters...).except(f.Actor, p.Creator)
	})
	registerPostOutcome("space_collaboration_poll_modified_on_poll_i_voted_on", "poll_edited", func(f notificationOutcomeFact, p ContentNotificationSource, _ uuid.UUID) NotificationAudience {
		return NotificationAudience{Recipients: p.Voters, ExcludeOthers: f.Affected}
	})
	registerPostOutcome("space_collaboration_poll_vote_affected_by_option_change", "poll_affected", func(f notificationOutcomeFact, _ ContentNotificationSource, _ uuid.UUID) NotificationAudience {
		return recipientsNamed(f.Affected...)
	})
}

func globalRoleNotice(ctx context.Context, event OutboxEvent, origin string, reads NotificationReads) (NotificationAudience, NotificationRenderer, error) {
	var fact notificationOutcomeFact
	if err := json.Unmarshal(event.Payload, &fact); err != nil {
		return NotificationAudience{}, nil, err
	}
	isFeatureRole := func(role string) bool { return strings.HasPrefix(role, "feature-") }
	fact.Added = slices.DeleteFunc(fact.Added, isFeatureRole)
	fact.Removed = slices.DeleteFunc(fact.Removed, isFeatureRole)
	if len(fact.Added)+len(fact.Removed) == 0 {
		return NotificationAudience{}, nil, nil
	}
	faces, err := reads.Faces(ctx, event.AggregateID, fact.Actor)
	if err != nil {
		return NotificationAudience{}, nil, err
	}
	subject, found := faces[event.AggregateID]
	if !found {
		return NotificationAudience{}, nil, ErrNotificationSourceRemoved
	}
	changes := make([]string, 0, len(fact.Added)+len(fact.Removed))
	actions := make([]string, 0, cap(changes))
	for _, role := range fact.Added {
		label := legacyPlatformRoleLabel(role)
		changes = append(changes, "added - "+label)
		actions = append(actions, "assigned the "+label+" role")
	}
	for _, role := range fact.Removed {
		label := legacyPlatformRoleLabel(role)
		changes = append(changes, "removed - "+label)
		actions = append(actions, "removed the "+label+" role")
	}
	author := faces[fact.Actor]
	// Every roles-admin is told, the admin who made the change included, but not by push about their own action (#417).
	audience := recipientsAt(entity.PlatformID, "roles-admin").users().exceptPush(fact.Actor)
	content := liveNoticeMail{noticeCopy: noticeCopy{Subject: subject, Author: author, Action: strings.Join(changes, ", ")},
		RoleChanges: &notificationRoleChanges{Added: fact.Added, Removed: fact.Removed}}
	notice := liveNotice{title: "Platform role changed", body: author.DisplayName + " " + strings.Join(actions, ", ") + " for " + subject.DisplayName,
		path: "/", email: "global_role"}
	return audience, renderLiveNotice(origin, notice, content, map[string][]uuid.UUID{"actors": {fact.Actor, event.AggregateID}}), nil
}

func legacyPlatformRoleLabel(role string) string {
	switch role {
	case "operations-admin", "roles-admin", "content-full-access", "resource-admin", "settings-admin", "users-admin",
		"support", "license-manager", "spaces-reader", "audit-reader":
		role = "platform-" + role
	case "feature-vc-campaign":
		return "Feature VC Campaign"
	}
	words := strings.FieldsFunc(role, func(r rune) bool { return r == '-' })
	for i, word := range words {
		words[i] = titleCase(word)
	}
	return strings.Join(words, " ")
}

func registerPostOutcome(purpose, route string, recipients func(notificationOutcomeFact, ContentNotificationSource, uuid.UUID) NotificationAudience) {
	RegisterNotification(purpose, NotificationHandler{Resolve: resolveNotificationFact(func(ctx context.Context, event OutboxEvent, origin string, reads NotificationReads, fact notificationOutcomeFact) (NotificationAudience, NotificationRenderer, error) {
		post, err := readLiveNotificationSource(reads.Content(ctx, event.AggregateID))
		if err != nil {
			return NotificationAudience{}, nil, err
		}
		audience := recipients(fact, post, event.AggregateID).users()
		if !audience.hasRecipients() {
			return audience, nil, nil
		}
		if route == "forum_created" {
			fact.Actor = post.Creator
		}
		faces, err := reads.Faces(ctx, event.AggregateID, fact.Actor, post.Space)
		if err != nil {
			return NotificationAudience{}, nil, err
		}
		if _, found := faces[event.AggregateID]; !found {
			return NotificationAudience{}, nil, ErrNotificationSourceRemoved
		}
		return audience, renderPostOutcome(origin, route, event.AggregateID, fact, post, faces), nil
	})})
}

func forumDiscussionRecipients(fact notificationOutcomeFact, post ContentNotificationSource, _ uuid.UUID) NotificationAudience {
	return NotificationAudience{Audiences: []string{"registered"}}.exceptPush(post.Creator).when(fact.Status == "published" && post.Visibility == "published")
}

func reactionRecipients(fact notificationOutcomeFact, post ContentNotificationSource, id uuid.UUID) NotificationAudience {
	audience := recipientsNamed(post.Publisher).except(fact.Actor).when(post.ParentType == "space" && post.Kind != "event")
	audience.ReplaceKey = &id
	return audience
}

var notificationReactionGlyphs = map[string]string{
	"heart": "❤️", "hugging-face": "🤗", "clapping-hands": "👏", "light-bulb": "💡",
	"bullseye": "🎯", "check-mark": "✅", "rocket": "🚀",
}

func renderPostOutcome(origin, route string, id uuid.UUID, fact notificationOutcomeFact, post ContentNotificationSource, faces map[uuid.UUID]NotificationFace) NotificationRenderer {
	author, subject, scope := faces[fact.Actor], faces[id], faces[post.Space]
	notice := liveNotice{path: subject.Path, email: route}
	glyph := cmp.Or(notificationReactionGlyphs[fact.Reaction], strings.ReplaceAll(fact.Reaction, "-", " "))
	var tag string
	switch route {
	case "forum_created":
		notice.title, notice.body = "New discussion: "+subject.DisplayName, author.DisplayName+" started a new forum discussion"
	case "reaction":
		notice.title, notice.body = subject.DisplayName, author.DisplayName+" reacted to your post with "+glyph
		tag = "SPACE_COLLABORATION_CALLOUT_REACTION:" + id.String()
	case "poll_owner_vote":
		notice.title, notice.body = "New vote on your poll", `Someone voted on "`+subject.DisplayName+`" in `+scope.DisplayName
	case "poll_other_vote":
		notice.title, notice.body = "New vote on a poll you voted on", `Someone else voted on "`+subject.DisplayName+`" in `+scope.DisplayName
	case "poll_edited":
		notice.title, notice.body = "Poll updated", `"`+subject.DisplayName+`" in `+scope.DisplayName+" has been modified"
	case "poll_affected":
		notice.title, notice.body = "Your vote was affected", `An option change in "`+subject.DisplayName+`" in `+scope.DisplayName+" affected your vote"
	}
	refs := map[string][]uuid.UUID{"actors": {fact.Actor}, "posts": {id}}
	if post.Space != uuid.Nil {
		refs["spaces"] = []uuid.UUID{post.Space}
	}
	content := liveNoticeMail{noticeCopy: noticeCopy{Subject: subject, Author: author, SubjectURL: origin + subject.Path,
		Action: glyph}, Scope: scope, Emoji: fact.Reaction, PushTag: tag}
	return renderLiveNotice(origin, notice, content, refs)
}

type emailChangeFact struct {
	Refs struct {
		Actors []uuid.UUID `json:"actors"`
	} `json:"refs"`
	ActorFacts map[uuid.UUID]struct {
		OldEmail string `json:"old_email"`
		NewEmail string `json:"new_email"`
	} `json:"actor_facts"`
	Approver *emailNoticeApprover `json:"approver"`
	Reason   string               `json:"reason"`
}

type emailNoticeApprover struct {
	Name         string  `json:"name"`
	Role         string  `json:"role"`
	Organization *string `json:"organization"`
}

func emailChangeCopy(ctx context.Context, event OutboxEvent, occurredAt time.Time, origin string, read NotificationFaces) (liveNoticeMail, uuid.UUID, error) {
	var fact emailChangeFact
	if err := json.Unmarshal(event.Payload, &fact); err != nil {
		return liveNoticeMail{}, uuid.Nil, err
	}
	subject := event.AggregateID
	addresses, found := fact.ActorFacts[subject]
	if !found {
		return liveNoticeMail{}, uuid.Nil, ErrNotificationSourceRemoved
	}
	initiator := subject
	for _, actor := range fact.Refs.Actors {
		if actor != subject {
			initiator = actor
			break
		}
	}
	faces, err := read(ctx, subject, initiator)
	if err != nil {
		return liveNoticeMail{}, uuid.Nil, err
	}
	face, found := faces[subject]
	if !found {
		return liveNoticeMail{}, uuid.Nil, ErrNotificationSourceRemoved
	}
	content := liveNoticeMail{noticeCopy: noticeCopy{Subject: face, Author: faces[initiator], FirstName: face.FirstName,
		Date: occurredAt.UTC().Format("2 January 2006, 15:04 UTC"), Preferences: origin + face.Path + "/settings/notifications", SubjectURL: origin},
		OldEmail: addresses.OldEmail, NewEmail: addresses.NewEmail, Approver: fact.Approver, Reason: fact.Reason, SelfInitiated: subject == initiator}
	return content, initiator, nil
}

func fixedEmailChangeReceipts(ctx context.Context, event OutboxEvent, _ int64, occurredAt time.Time, origin string,
	_ NotificationIntakeReader, read NotificationFaces) ([]FixedEmailDraft, error) {
	content, _, err := emailChangeCopy(ctx, event, occurredAt, origin, read)
	if err != nil {
		return nil, err
	}
	content.MaskedEmail = maskChangedEmail(content.NewEmail)
	var drafts []FixedEmailDraft
	for _, receipt := range []struct{ template, purpose, address string }{
		{"email_changed_old", "identity_email_changed_old_address", content.OldEmail},
		{"email_changed_new", "identity_email_changed_new_address", content.NewEmail},
	} {
		render := renderLiveNotice(origin, liveNotice{email: receipt.template}, content, nil)
		body, err := render(ctx, NotificationRenderInput{Event: event, Channel: "email", Recipient: &event.AggregateID, FirstName: content.FirstName})
		if err != nil {
			return nil, err
		}
		drafts = append(drafts, FixedEmailDraft{Purpose: receipt.purpose, Recipient: &event.AggregateID, Address: receipt.address, Payload: body})
	}
	return drafts, nil
}

func globalEmailChangeNotice(ctx context.Context, event OutboxEvent, origin string, reads NotificationReads) (NotificationAudience, NotificationRenderer, error) {
	content, initiator, err := emailChangeCopy(ctx, event, reads.OccurredAt, origin, reads.Faces)
	if err != nil {
		return NotificationAudience{}, nil, err
	}
	content.Preferences = ""
	audience := recipientsAt(entity.PlatformID, "users-admin").users().except(initiator, event.AggregateID)
	return audience, renderLiveNotice(origin, liveNotice{email: "email_changed_admin"}, content, nil), nil
}

type NotificationSpaceAdmin struct {
	Recipient, Space uuid.UUID
	ScopeType        string
}

func spaceAdminEmailChangeNotice(ctx context.Context, event OutboxEvent, origin string, reads NotificationReads) (NotificationAudience, NotificationRenderer, error) {
	content, _, err := emailChangeCopy(ctx, event, reads.OccurredAt, origin, reads.Faces)
	if err != nil {
		return NotificationAudience{}, nil, err
	}
	rows, err := reads.SpaceAdmins(ctx, event.AggregateID)
	if err != nil || len(rows) == 0 {
		return NotificationAudience{}, nil, err
	}
	spaceIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		spaceIDs = append(spaceIDs, row.Space)
	}
	faces, err := reads.Faces(ctx, spaceIDs...)
	if err != nil {
		return NotificationAudience{}, nil, err
	}
	byRecipient := make(map[uuid.UUID][]NotificationFace)
	audience := NotificationAudience{ActorType: "user", Exclude: &event.AggregateID}
	for _, row := range rows {
		face, found := faces[row.Space]
		if !found {
			continue
		}
		face.Type = row.ScopeType
		if len(byRecipient[row.Recipient]) == 0 {
			audience.Recipients = append(audience.Recipients, row.Recipient)
		}
		byRecipient[row.Recipient] = append(byRecipient[row.Recipient], face)
	}
	for _, spaces := range byRecipient {
		slices.SortFunc(spaces, func(a, b NotificationFace) int {
			return cmp.Or(cmp.Compare(a.DisplayName, b.DisplayName), cmp.Compare(a.Path, b.Path))
		})
	}
	return audience, func(ctx context.Context, input NotificationRenderInput) (json.RawMessage, error) {
		data := content
		data.Spaces = byRecipient[*input.Recipient]
		return renderLiveNotice(origin, liveNotice{email: "email_changed_space_admin"}, data, nil)(ctx, input)
	}, nil
}

func profileRemovedNotice(_ context.Context, event OutboxEvent, origin string, _ NotificationReads) (NotificationAudience, NotificationRenderer, error) {
	var fact struct {
		RemovedUserID uuid.UUID `json:"removed_user_id"`
		OperatorID    uuid.UUID `json:"operator_id"`
	}
	if err := json.Unmarshal(event.Payload, &fact); err != nil {
		return NotificationAudience{}, nil, err
	}
	detail := "user profile has been removed from the platform. User ID: " + fact.RemovedUserID.String() + "."
	notice := liveNotice{title: "User profile removed", body: "A user profile has been removed from the platform", path: "/", email: "profile_removed"}
	content := liveNoticeMail{noticeCopy: noticeCopy{Message: "a " + detail}}
	render := renderLiveNotice(origin, notice, content, nil)
	audience := recipientsAt(entity.PlatformID, "users-admin").users().except(fact.OperatorID)
	return audience, func(ctx context.Context, input NotificationRenderInput) (json.RawMessage, error) {
		if input.Channel == "inapp" {
			return json.Marshal(struct {
				RemovedUserID uuid.UUID `json:"removed_user_id"`
				Body          string    `json:"body"`
			}{fact.RemovedUserID, strings.TrimSpace("Hi "+input.FirstName) + ", a " + detail})
		}
		return render(ctx, input)
	}, nil
}

func maskChangedEmail(address string) string {
	local, domain, _ := strings.Cut(address, "@")
	if domain == "" {
		return prefixMask(local)
	}
	mask := prefixMask(local) + "@" + prefixMask(domain)
	if dot := strings.LastIndexByte(domain, '.'); dot > 0 {
		mask += domain[dot:]
	}
	return mask
}

func prefixMask(part string) string {
	for _, first := range part {
		return string(first) + "***"
	}
	return "***"
}
