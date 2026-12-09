package kind

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestOutcomeRoutesSuppressAPostOrRequestThatDisappears(t *testing.T) {
	subject, actor := uuid.New(), uuid.New()
	const origin = "https://notifications.example.test"
	reads := NotificationReads{
		Faces: func(context.Context, ...uuid.UUID) (map[uuid.UUID]NotificationFace, error) {
			return nil, nil
		},
		Content: func(context.Context, uuid.UUID) (ContentNotificationSource, error) {
			return ContentNotificationSource{Visibility: "published"}, nil
		},
	}
	post, err := Notification("forum_discussion")
	require.NoError(t, err)
	payload, err := json.Marshal(notificationOutcomeFact{Status: "published"})
	require.NoError(t, err)
	_, render, err := post.Resolve(t.Context(), OutboxEvent{AggregateID: subject, Payload: payload}, origin, reads)
	require.ErrorIs(t, err, ErrNotificationSourceRemoved)
	require.Nil(t, render)

	membership, err := Notification("user_membership_space_community_joined")
	require.NoError(t, err)
	request := uuid.New()
	fact := membershipNoticeFact{Request: &request, State: "rejected", RequestKind: "membership_application"}
	fact.Attribution.Member = actor
	payload, err = json.Marshal(fact)
	require.NoError(t, err)
	for _, requestKind := range []string{"", fact.RequestKind} {
		reads.Membership = func(context.Context, uuid.UUID, *uuid.UUID, uuid.UUID) (MembershipNotificationSource, error) {
			return MembershipNotificationSource{RequestKind: requestKind, ResourceType: "space", TargetType: "user"}, nil
		}
		_, render, err := membership.Resolve(t.Context(), OutboxEvent{AggregateID: subject, Payload: payload}, origin, reads)
		require.ErrorIs(t, err, ErrNotificationSourceRemoved)
		require.Nil(t, render)
	}
}

func TestEmailChangeRoutesRejectMissingProfileAndPartialSpaceList(t *testing.T) {
	subject, admin, space := uuid.New(), uuid.New(), uuid.New()
	const origin = "https://notifications.example.test"
	const source = "identity.email_changed.v1"
	payload := json.RawMessage(`{"actor_facts":{"` + subject.String() + `":{"old_email":"old@example.test","new_email":"new@example.test"}}}`)
	event := OutboxEvent{Kind: source, AggregateID: subject, Payload: payload}
	reads := NotificationReads{Faces: func(context.Context, ...uuid.UUID) (map[uuid.UUID]NotificationFace, error) {
		return nil, nil
	}}
	spacePurpose, err := Notification("space_admin_user_email_changed")
	require.NoError(t, err)
	globalPurpose, err := Notification("platform_admin_user_email_changed")
	require.NoError(t, err)
	for _, handler := range []NotificationHandler{spacePurpose, globalPurpose} {
		_, render, err := handler.Resolve(t.Context(), event, origin, reads)
		require.ErrorIs(t, err, ErrNotificationSourceRemoved)
		require.Nil(t, render)
	}
	addresses, err := NotificationEmailForSource(source)(t.Context(), event, 1, reads.OccurredAt, origin, nil, reads.Faces)
	require.ErrorIs(t, err, ErrNotificationSourceRemoved)
	require.Empty(t, addresses)

	reads.SpaceAdmins = func(context.Context, uuid.UUID) ([]NotificationSpaceAdmin, error) {
		return []NotificationSpaceAdmin{{Recipient: admin, Space: space}}, nil
	}
	readUnavailable := errors.New("space details temporarily unavailable")
	for _, failure := range []error{readUnavailable, nil} {
		reads.Faces = func(_ context.Context, ids ...uuid.UUID) (map[uuid.UUID]NotificationFace, error) {
			if ids[0] == subject {
				return map[uuid.UUID]NotificationFace{subject: {DisplayName: "Member"}}, nil
			}
			return nil, failure
		}
		audience, render, err := spacePurpose.Resolve(t.Context(), event, origin, reads)
		require.Empty(t, audience.Recipients)
		if failure != nil {
			require.ErrorIs(t, err, failure)
			require.Nil(t, render)
		} else {
			require.NoError(t, err)
		}
	}
}
