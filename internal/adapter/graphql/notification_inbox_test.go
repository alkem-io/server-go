package graphql_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/adapter/graphql/model"
)

func TestNotificationInboxOverHTTP(t *testing.T) {
	t.Parallel()
	f := newNotificationHTTPFixture(t)
	owner, other := f.user(t), f.user(t)
	ctx := t.Context()
	var private uuid.UUID
	var creator, account uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Notification','Creator','Notification Creator') g) x`, uuid.NewString()+"@example.test").Scan(&creator, &account))
	const facts = `{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}`
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Private',$1::jsonb,$2,$3)`, facts, account, creator).Scan(&private))

	now := time.Now().UTC()
	ids := make([]uuid.UUID, 102)
	for i := range ids {
		ids[i] = uuid.NewSHA1(owner, []byte(fmt.Sprintf("%d:mention", i+1)))
		payload, purpose, state := `{}`, "mention", "unread"
		switch i {
		case 0:
			payload = fmt.Sprintf(`{"refs":{"spaces":[%q]}}`, private.String())
		case 2:
			purpose, state = "forum_discussion", "archived"
		}
		_, err := f.pool.Exec(ctx, `INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,state,created_at)
SELECT $1,$2,$3,id,$4,$5,$6 FROM attribute_type WHERE namespace='core' AND name=$7`,
			ids[i], owner, i+1, payload, state, now.Add(-time.Duration(i)*time.Second), purpose)
		require.NoError(t, err)
	}
	foreignID := uuid.NewSHA1(other, []byte("1:mention"))
	_, err := f.pool.Exec(ctx, `INSERT INTO notification(id,recipient_id,outbox_id,type_id,created_at)
SELECT $1,$2,1,id,$3 FROM attribute_type WHERE namespace='core' AND name='mention'`, foreignID, other, now)
	require.NoError(t, err)
	_, err = f.pool.Exec(ctx, `INSERT INTO notification(id,recipient_id,outbox_id,type_id,created_at)
SELECT $1,$2,500,id,$3 FROM attribute_type WHERE namespace='core' AND name='mention'`, uuid.New(), owner, now.AddDate(0, 0, -91))
	require.NoError(t, err)

	const pageQuery = `query($after:String){notifications(first:1,after:$after){edges{node{id state}} pageInfo{hasNextPage endCursor}}}`
	var page struct {
		Edges    []struct{ Node struct{ ID uuid.UUID } }
		PageInfo struct {
			HasNextPage bool
			EndCursor   string
		}
	}
	f.request(t, uuid.Nil, pageQuery, nil).read(t, "notifications", &page)
	require.Empty(t, page.Edges)
	malformed := f.request(t, owner, pageQuery, map[string]any{"after": "invalid cursor"})
	require.Len(t, malformed.Errors, 1)
	require.Equal(t, "VALIDATION", malformed.Errors[0].Extensions.Code)
	invalidFirst := f.request(t, owner, "{notifications(first:0){edges{node{id}}}}", nil)
	require.Len(t, invalidFirst.Errors, 1)
	require.Equal(t, "VALIDATION", invalidFirst.Errors[0].Extensions.Code)
	f.request(t, owner, pageQuery, nil).read(t, "notifications", &page)
	require.Len(t, page.Edges, 1)
	require.Equal(t, ids[1], page.Edges[0].Node.ID)
	require.True(t, page.PageInfo.HasNextPage)
	var filtered struct {
		Edges []struct{ Node struct{ ID uuid.UUID } }
	}
	f.request(t, owner, "{notifications(categories:[PLATFORM]){edges{node{id}}}}", nil).read(t, "notifications", &filtered)
	require.Empty(t, filtered.Edges)
	anonymousMark := f.request(t, uuid.Nil, "mutation{markNotifications(state:READ){unread{notifications}}}", nil)
	require.Len(t, anonymousMark.Errors, 1)
	require.Equal(t, "FORBIDDEN", anonymousMark.Errors[0].Extensions.Code)
	invalidMark := f.request(t, owner, "mutation{markNotifications(state:ARCHIVED){unread{notifications}}}", nil)
	require.Len(t, invalidMark.Errors, 1)
	require.Equal(t, "VALIDATION", invalidMark.Errors[0].Extensions.Code)
	f.request(t, owner, pageQuery, map[string]any{"after": page.PageInfo.EndCursor}).read(t, "notifications", &page)
	require.Equal(t, ids[3], page.Edges[0].Node.ID)
	var badge struct{ Unread model.UnreadCounts }
	f.request(t, owner, `{viewer{unread{notifications byCategory{category count}}}}`, nil).read(t, "viewer", &badge)
	require.Equal(t, 98, badge.Unread.Notifications)
	require.Equal(t, []model.CategoryCount{{Category: model.NotificationCategoryMessages, Count: 98}}, badge.Unread.ByCategory)

	var marked struct {
		Unread struct{ Notifications int }
	}
	f.request(t, owner, `mutation{markNotifications(categories:[MESSAGES],state:READ){unread{notifications}}}`, nil).read(t, "markNotifications", &marked)
	require.Zero(t, marked.Unread.Notifications)
	f.request(t, owner, `mutation{markNotifications(categories:[PLATFORM],state:READ){unread{notifications}}}`, nil).read(t, "markNotifications", &marked)
	require.Zero(t, marked.Unread.Notifications)
	f.request(t, owner, `mutation($ids:[UUID!]){markNotifications(ids:$ids,state:UNREAD){unread{notifications}}}`, map[string]any{"ids": []uuid.UUID{ids[1]}}).read(t, "markNotifications", &marked)
	require.Equal(t, 1, marked.Unread.Notifications)
	f.request(t, owner, `mutation($ids:[UUID!]){markNotifications(ids:$ids,state:ARCHIVED){unread{notifications}}}`, map[string]any{"ids": []uuid.UUID{ids[1], foreignID}}).read(t, "markNotifications", &marked)
	require.Zero(t, marked.Unread.Notifications)
	require.Equal(t, 1, f.unread(t, other))
	var state string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state FROM notification WHERE id=$1`, ids[0]).Scan(&state))
	require.Equal(t, "unread", state)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state FROM notification WHERE id=$1`, ids[100]).Scan(&state))
	require.Equal(t, "unread", state)
}

func TestNotificationReadFailureIsVisibleOverHTTP(t *testing.T) {
	t.Parallel()
	f := newNotificationHTTPFixture(t)
	owner := f.user(t)
	var anonymous struct {
		Unread            model.UnreadCounts
		PushSubscriptions []model.PushSubscription
	}
	f.request(t, uuid.Nil, "{viewer{unread{notifications} pushSubscriptions{id}}}", nil).read(t, "viewer", &anonymous)
	require.Zero(t, anonymous.Unread.Notifications)
	require.Empty(t, anonymous.PushSubscriptions)

	// An isolated database missing a relation must fail the operation instead of returning an empty bell.
	_, err := f.pool.Exec(t.Context(), "ALTER TABLE notification RENAME TO unavailable_inbox")
	require.NoError(t, err)
	for _, query := range []string{
		"{notifications{edges{node{id}}}}",
		"{viewer{unread{notifications}}}",
		"mutation{markNotifications(state:READ){unread{notifications}}}",
	} {
		require.NotEmpty(t, f.request(t, owner, query, nil).Errors)
	}
	_, err = f.pool.Exec(t.Context(), "ALTER TABLE push_subscription RENAME TO unavailable_devices")
	require.NoError(t, err)
	require.NotEmpty(t, f.request(t, owner, "{viewer{pushSubscriptions{id}}}", nil).Errors)
}

func (f notificationHTTPFixture) unread(t *testing.T, actor uuid.UUID) int {
	t.Helper()
	var result struct{ Unread struct{ Notifications int } }
	f.request(t, actor, `{viewer{unread{notifications}}}`, nil).read(t, "viewer", &result)
	return result.Unread.Notifications
}
