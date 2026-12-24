package graphql_test

import (
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	graphadapter "github.com/alkem-io/server-go/internal/adapter/graphql"
	"github.com/alkem-io/server-go/internal/adapter/graphql/generated"
	"github.com/alkem-io/server-go/internal/adapter/graphql/resolver"
	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/kind"
)

// A comment sent over the Matrix client API mentions an organisation. Every associate who is an admin or an owner
// of it is told in the app, by e-mail and by push, as their own settings say, once each; a plain associate is not (#394).
func TestOrganizationMentionReachesOwnersOverHTTP(t *testing.T) {
	t.Parallel()
	f := newInviteFixture(t)
	f.handler = graphadapter.NewServer(generated.NewExecutableSchema(generated.Config{Resolvers: &resolver.Resolver{Svc: &app.Services{
		Settings:      &app.SettingsService{Tx: f.store},
		Boot:          &app.BootService{Reader: &app.SubtreeService{Repository: f.store}, Repository: f.store, Domain: "platform.test"},
		Viewer:        &app.ViewerService{Reader: f.store, Accounts: f.store},
		Notifications: &app.NotificationService{Repo: f.store.Notifications()},
	}}, Directives: resolver.Directives()}), false, false)
	ctx, pump := issuedNoticePump(t, f, kind.ChatNotificationSourceKind)
	creationCtx, creation, core := coreCreation(t, f.pool)
	author, _ := inviteUser(t, f.pool, "Mention author")
	owner, _ := inviteUser(t, f.pool, "Mentioned owner")
	ownerAdmin, _ := inviteUser(t, f.pool, "Mentioned owner and admin")
	associate, _ := inviteUser(t, f.pool, "Mentioned associate")
	org := inviteOrganization(t, f.pool, uuid.Nil, "Mentioned org")
	for actor, roles := range map[uuid.UUID][]credential.Role{owner: {"associate", "owner"},
		ownerAdmin: {"associate", "owner", "admin"}, associate: {"associate"}} {
		for _, role := range roles {
			require.NoError(t, creation.AssignRole(creationCtx, core, actor, org, role))
		}
	}
	// Everyone reads the space, so only the organisation role decides who is told.
	for _, actor := range []uuid.UUID{author, owner, ownerAdmin, associate} {
		f.grant(t, actor, f.space, "member")
	}
	var post, room, system uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
 VALUES(create_entity_with_profile('post',$1,NULL,'Mention post',p_created_by=>$2),'text') RETURNING id`, f.space, f.admin).Scan(&post))
	require.NoError(t, f.pool.QueryRow(ctx, `INSERT INTO room(id,kind)
 VALUES(create_entity_with_profile('room',$1,NULL,'Comments',p_created_by=>$2),'comments') RETURNING id`, post, f.admin).Scan(&room))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT id FROM entity WHERE entity_type='service_actor' LIMIT 1`).Scan(&system))
	ids := matrixclient.MatrixIDs{Server: "mention.test", System: system}
	sends := &matrixclient.SendHandler{IDs: ids, MaxRequestBytes: 65536, Logger: zap.NewNop(),
		Messages: &app.NativeMessageService{Repository: f.store.NativeMessageWriter(matrixclient.Envelopes{IDs: ids})}}
	router := chi.NewRouter()
	router.Route("/_matrix/client", sends.ConversationMessageRoutes)
	session := matrixclient.Session{ActorID: author, DeviceID: "mention-device", Authority: app.MessageAuthorityPlatformSession}
	sender := matrixclient.WithSession(app.WithMessageIdentity(app.WithActor(ctx, app.ActorContext{Requester: author, Effective: author}),
		app.MessageIdentity{DeviceID: session.DeviceID, Transport: app.MessageTransportMatrix, Authority: session.Authority}), session)
	var last int64
	mention := func(txn string) int64 {
		t.Helper()
		body := fmt.Sprintf(`{"msgtype":"m.text","body":"Hello Mentioned org","m.mentions":{"user_ids":[%q]}}`, ids.User(org))
		request := httptest.NewRequestWithContext(sender, http.MethodPut,
			"/_matrix/client/v3/rooms/"+url.PathEscape(ids.Room(room))+"/send/m.room.message/"+txn, strings.NewReader(body))
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		last = pump(kind.ChatNotificationSourceKind, room, last)
		return last
	}
	told := func(id int64, recipient uuid.UUID) (channels map[string]int, inbox int) {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT channel,count(*)::int FROM notification_delivery
			WHERE outbox_id=$1 AND recipient_id=$2 AND purpose='organization_mention' GROUP BY channel`, id, recipient)
		require.NoError(t, err)
		defer rows.Close()
		channels = map[string]int{}
		for rows.Next() {
			var channel string
			var n int
			require.NoError(t, rows.Scan(&channel, &n))
			channels[channel] = n
		}
		require.NoError(t, rows.Err())
		answer := f.do(t, recipient, `{notifications(first:50){edges{node{type}}}}`, nil)
		require.Empty(t, answer.Errors)
		return channels, strings.Count(string(answer.Data), `"type":"organization_mention"`)
	}

	first := mention("mention-1")
	for _, recipient := range []uuid.UUID{owner, ownerAdmin} {
		channels, inbox := told(first, recipient)
		require.Equal(t, map[string]int{"email": 1, "push": 1}, channels)
		require.Equal(t, 1, inbox)
	}
	var mail json.RawMessage
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT payload FROM notification_delivery WHERE outbox_id=$1 AND recipient_id=$2
		AND purpose='organization_mention' AND channel='email'`, first, owner).Scan(&mail))
	_, body := issuedEmailText(t, mail)
	require.Contains(t, html.UnescapeString(body), `<a class="action-button" style="color:#ffffff;background-color:#1d384a"`, "the button's white text is inline (#365)")
	channels, inbox := told(first, associate)
	require.Empty(t, channels)
	require.Zero(t, inbox)

	switchOff := f.do(t, owner, `mutation($id:UUID!,$prefs:JSON!){setSettings(id:$id,namespace:"core",name:"notification_prefs",value:$prefs){id}}`,
		map[string]any{"id": owner, "prefs": map[string]any{"organization_mention": map[string]bool{"email": false}}})
	require.Empty(t, switchOff.Errors)
	channels, inbox = told(mention("mention-2"), owner)
	require.Equal(t, map[string]int{"push": 1}, channels, "the owner's own settings apply")
	require.Equal(t, 2, inbox)
}
