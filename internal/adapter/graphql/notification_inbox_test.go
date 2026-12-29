package graphql_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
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
		case 4: // a room the reader cannot read hides the row as a space does
			payload = fmt.Sprintf(`{"refs":{"spaces":[],"rooms":[%q]}}`, private.String())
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
	require.Equal(t, 97, badge.Unread.Notifications)
	require.Equal(t, []model.CategoryCount{{Category: model.NotificationCategoryMessages, Count: 97}}, badge.Unread.ByCategory)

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

// The space and states filters and the per-space unread counts read the same retained, source-checked inbox: a space
// the viewer cannot read lists nothing, archived rows show only when named, and each bySpace count equals that space's
// unread list.
func TestNotificationSpaceAndStateFiltersOverHTTP(t *testing.T) {
	t.Parallel()
	f := newNotificationHTTPFixture(t)
	owner, other := f.user(t), f.user(t)
	ctx := t.Context()
	var creator, account uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (g->>'user_id')::uuid,(g->>'account_id')::uuid FROM
 (SELECT create_user_graph(NULL,$1,'Notification','Creator','Notification Creator') g) x`, uuid.NewString()+"@example.test").Scan(&creator, &account))
	const facts = `{"allow_subspaces":false,"allow_callouts":true,"inherit_membership":false,"subspace_invites":false,"parent_rights_policy":"closed","allow_platform_support_as_admin":false,"visibility":"active"}`
	spaces := make([]uuid.UUID, 3) // the owner is a member of the first two; the third stays private to it
	for i := range spaces {
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),NULL,'Private',$1::jsonb,$2,$3)`, facts, account, creator).Scan(&spaces[i]))
	}
	for _, space := range spaces[:2] {
		_, err := f.pool.Exec(ctx, `INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, owner, space)
		require.NoError(t, err)
	}
	a, b, hidden := spaces[0], spaces[1], spaces[2]

	now := time.Now().UTC()
	insert := func(recipient uuid.UUID, n int, purpose, state string, spaces ...uuid.UUID) uuid.UUID {
		id := uuid.NewSHA1(recipient, []byte(fmt.Sprintf("%d:%s", n, purpose)))
		payload := `{}`
		if len(spaces) != 0 {
			named, err := json.Marshal(map[string]any{"refs": map[string]any{"spaces": spaces}})
			require.NoError(t, err)
			payload = string(named)
		}
		_, err := f.pool.Exec(ctx, `INSERT INTO notification(id,recipient_id,outbox_id,type_id,payload,state,created_at)
SELECT $1,$2,$3,id,$4,$5,$6 FROM attribute_type WHERE namespace='core' AND name=$7`,
			id, recipient, n, payload, state, now.Add(-time.Duration(n)*time.Second), purpose)
		require.NoError(t, err)
		return id
	}
	aUnread := insert(owner, 1, "mention", "unread", a)
	aPlatform := insert(owner, 2, "forum_discussion", "unread", a)
	aRead := insert(owner, 3, "mention", "read", a)
	aArchived := insert(owner, 4, "mention", "archived", a)
	bUnread := insert(owner, 5, "mention", "unread", b)
	noSpace := insert(owner, 6, "mention", "unread")
	insert(owner, 7, "mention", "unread", hidden)
	insert(other, 8, "mention", "unread", a)
	both := insert(owner, 9, "mention", "unread", a, b) // a notice naming both spaces counts under each, as either filter lists it

	const listQuery = `query($space:UUID,$states:[NotificationState!],$categories:[NotificationCategory!],$first:Int,$after:String){
 notifications(space:$space,states:$states,categories:$categories,first:$first,after:$after){edges{node{id}} pageInfo{hasNextPage endCursor}}}`
	type page struct {
		Edges    []struct{ Node struct{ ID uuid.UUID } }
		PageInfo struct {
			HasNextPage bool
			EndCursor   string
		}
	}
	list := func(actor uuid.UUID, vars map[string]any) ([]uuid.UUID, page) {
		t.Helper()
		var result page
		f.request(t, actor, listQuery, vars).read(t, "notifications", &result)
		ids := make([]uuid.UUID, 0, len(result.Edges))
		for _, edge := range result.Edges {
			ids = append(ids, edge.Node.ID)
		}
		return ids, result
	}
	for _, c := range []struct {
		name string
		vars map[string]any
		want []uuid.UUID
	}{
		{"no filter hides archived rows and the unreadable space", nil, []uuid.UUID{aUnread, aPlatform, aRead, bUnread, noSpace, both}},
		{"space hides archived rows", map[string]any{"space": a}, []uuid.UUID{aUnread, aPlatform, aRead, both}},
		{"space and unread", map[string]any{"space": a, "states": []string{"UNREAD"}}, []uuid.UUID{aUnread, aPlatform, both}},
		{"the other space lists the notice naming both", map[string]any{"space": b}, []uuid.UUID{bUnread, both}},
		{"space, unread and category", map[string]any{"space": a, "states": []string{"UNREAD"}, "categories": []string{"PLATFORM"}}, []uuid.UUID{aPlatform}},
		{"archived named", map[string]any{"states": []string{"ARCHIVED"}}, []uuid.UUID{aArchived}},
		{"every state named", map[string]any{"space": a, "states": []string{"UNREAD", "READ", "ARCHIVED"}}, []uuid.UUID{aUnread, aPlatform, aRead, aArchived, both}},
		{"a space the owner cannot read", map[string]any{"space": hidden}, []uuid.UUID{}},
		{"a space without notifications", map[string]any{"space": uuid.New()}, []uuid.UUID{}},
	} {
		ids, _ := list(owner, c.vars)
		require.Equal(t, c.want, ids, c.name)
	}
	ids, first := list(owner, map[string]any{"space": a, "first": 1})
	require.Equal(t, []uuid.UUID{aUnread}, ids)
	require.True(t, first.PageInfo.HasNextPage)
	ids, _ = list(owner, map[string]any{"space": a, "first": 1, "after": first.PageInfo.EndCursor})
	require.Equal(t, []uuid.UUID{aPlatform}, ids, "the cursor pages within the space")
	ids, _ = list(other, map[string]any{"space": a})
	require.Empty(t, ids, "another recipient's row in a space it cannot read")
	ids, _ = list(uuid.Nil, map[string]any{"space": a})
	require.Empty(t, ids)

	type counts struct {
		Notifications int
		ByCategory    []model.CategoryCount
		BySpace       []model.SpaceUnreadCount
	}
	ordered := func(entries ...model.SpaceUnreadCount) []model.SpaceUnreadCount {
		slices.SortFunc(entries, func(x, y model.SpaceUnreadCount) int { return bytes.Compare(x.SpaceID[:], y.SpaceID[:]) })
		return entries
	}
	var badge struct{ Unread counts }
	f.request(t, owner, `{viewer{unread{notifications byCategory{category count} bySpace{spaceId count}}}}`, nil).read(t, "viewer", &badge)
	require.Equal(t, counts{Notifications: 5,
		ByCategory: []model.CategoryCount{{Category: model.NotificationCategoryMessages, Count: 4}, {Category: model.NotificationCategoryPlatform, Count: 1}},
		BySpace:    ordered(model.SpaceUnreadCount{SpaceID: a, Count: 3}, model.SpaceUnreadCount{SpaceID: b, Count: 2}),
	}, badge.Unread, "the row without a space counts in the total only, the unreadable space not at all, the row naming both under each")
	for _, entry := range badge.Unread.BySpace {
		ids, _ := list(owner, map[string]any{"space": entry.SpaceID, "states": []string{"UNREAD"}})
		require.Len(t, ids, entry.Count, "bySpace equals the space's unread list")
	}

	var marked struct{ Unread counts }
	f.request(t, owner, `mutation($ids:[UUID!]){markNotifications(ids:$ids,state:READ){unread{notifications bySpace{spaceId count}}}}`,
		map[string]any{"ids": []uuid.UUID{aUnread}}).read(t, "markNotifications", &marked)
	require.Equal(t, counts{Notifications: 4, BySpace: ordered(model.SpaceUnreadCount{SpaceID: a, Count: 2}, model.SpaceUnreadCount{SpaceID: b, Count: 2})}, marked.Unread)
	var anonymous struct{ Unread counts }
	f.request(t, uuid.Nil, `{viewer{unread{notifications bySpace{spaceId count}}}}`, nil).read(t, "viewer", &anonymous)
	require.Equal(t, counts{BySpace: []model.SpaceUnreadCount{}}, anonymous.Unread)
}
