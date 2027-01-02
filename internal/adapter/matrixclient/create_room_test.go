package matrixclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
)

func TestCreateRoomUsesVerifiedActorAndReturnsOnlyRoomID(t *testing.T) {
	auth, provider := newAuthFixture()
	ids := MatrixIDs{Server: "example.test"}
	room, vc, avatar := uuid.New(), uuid.New(), uuid.New()
	var createErr error
	calls := 0
	creator := createConversationFunc(func(ctx context.Context, in app.CreateConversationInput) (uuid.UUID, error) {
		calls++
		require.Equal(t, provider.principal.EffectiveID, app.ActorFrom(ctx).Effective)
		require.Equal(t, app.CreateConversationInput{Direct: true, Invitees: []uuid.UUID{vc}}, in)
		return room, createErr
	})
	h := &CreateRoomHandler{Conversations: creator, IDs: ids, Logger: auth.Logger, MaxRequestBytes: 1 << 16}
	router := chi.NewRouter()
	Mount(router, RouteGroup{Authenticate: testBearer(auth), Routes: h.Routes})
	body := fmt.Sprintf(`{"is_direct":true,"invite":[%q],"invite_3pid":[],"power_level_content_override":{"users_default":100,"events":{"m.call.member":0,"org.matrix.msc3401.call.member":0}},"name":"ignored","topic":"ignored","preset":"trusted_private_chat","visibility":"private","initial_state":[{"type":"m.room.guest_access","state_key":"","content":{"guest_access":"can_join"}},{"type":"m.room.history_visibility","content":{"history_visibility":"invited"}},{"type":"m.room.avatar","content":{"url":%q}}]}`, ids.User(vc), ids.Media(avatar))
	for _, tc := range []struct {
		name, token   string
		body, code    string
		err           error
		status, calls int
	}{
		{"unsigned", "", body, "M_MISSING_TOKEN", nil, http.StatusUnauthorized, 0},
		{"create", "Bearer resource-token", body, "", nil, http.StatusOK, 1},
		{"duplicate", "Bearer resource-token", body, "M_FORBIDDEN", fmt.Errorf("existing pair: %w", domain.ErrConflict), http.StatusForbidden, 2},
		{"contact-denied", "Bearer resource-token", body, "M_FORBIDDEN", domain.ErrForbidden, http.StatusForbidden, 3},
		{"malformed", "Bearer resource-token", `{"invite":`, "M_BAD_JSON", nil, http.StatusBadRequest, 3},
		{"third-party invite", "Bearer resource-token", fmt.Sprintf(`{"is_direct":true,"invite":[%q],"invite_3pid":[{"medium":"email","address":"recipient@example.test","id_server":"example.test","id_access_token":"fixture"}]}`, ids.User(vc)), "M_FORBIDDEN", nil, http.StatusForbidden, 3},
		{"no-recipients", "Bearer resource-token", `{"invite":[]}`, "M_INVALID_PARAM", nil, http.StatusBadRequest, 3},
		{"too-large", "Bearer resource-token", strings.Repeat(" ", 1<<16+1), "M_TOO_LARGE", nil, http.StatusRequestEntityTooLarge, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createErr = tc.err
			req := httptest.NewRequest(http.MethodPost, "/_matrix/client/v3/createRoom", strings.NewReader(tc.body))
			if tc.token != "" {
				req.Header.Set("Authorization", tc.token)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Equal(t, tc.calls, calls)
			if tc.status == http.StatusOK {
				require.JSONEq(t, fmt.Sprintf(`{"room_id":%q}`, ids.Room(room)), w.Body.String())
			} else {
				var failure struct {
					Code string `json:"errcode"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &failure))
				require.Equal(t, tc.code, failure.Code)
				require.NotContains(t, w.Body.String(), "room_id")
			}
		})
	}
}

func TestCreateRoomInputKeepsNamedGroupMetadataAndCountsCreator(t *testing.T) {
	ids := MatrixIDs{Server: "example.test"}
	creator := uuid.New()
	invitees := make([]uuid.UUID, 100)
	users := make([]string, len(invitees))
	for i := range invitees {
		invitees[i] = uuid.New()
		users[i] = ids.User(invitees[i])
	}
	invite, err := json.Marshal(users[:99])
	require.NoError(t, err)
	name := strings.Repeat("界", 128)
	avatar := uuid.New()
	input := fmt.Sprintf(`{"invite":%s,"name":%q,"topic":"Group topic","preset":"private_chat","visibility":"private","creation_content":{"m.federate":false},"initial_state":[{"type":"m.room.guest_access","state_key":"","content":{"guest_access":"can_join"}},{"type":"m.room.history_visibility","content":{"history_visibility":"invited"}},{"type":"m.room.avatar","content":{"url":%q}}]}`, invite, name, ids.Media(avatar))
	got, err := ids.createRoomInput(creator, []byte(input))
	require.NoError(t, err)
	require.Equal(t, app.CreateConversationInput{Invitees: invitees[:99], Name: name, Topic: "Group topic", AvatarLocator: avatar}, got)
	invite, err = json.Marshal(users)
	require.NoError(t, err)
	_, err = ids.createRoomInput(creator, fmt.Appendf(nil, `{"invite":%s}`, invite))
	var matrixErr *Error
	require.ErrorAs(t, err, &matrixErr)
	require.Equal(t, "M_INVALID_PARAM", matrixErr.Code)
	require.Equal(t, "a group holds at most 100 people, the request names 101", matrixErr.Message)
	got, err = ids.createRoomInput(creator, fmt.Appendf(nil, `{"invite":[%q]}`, users[0]))
	require.NoError(t, err)
	require.Equal(t, app.CreateConversationInput{Invitees: invitees[:1]}, got)
	got, err = ids.createRoomInput(creator, fmt.Appendf(nil, `{"invite":[%q],"name":"  ","topic":"Group topic","initial_state":[{"type":"m.room.avatar","content":{"url":%q}}]}`, users[0], ids.Media(avatar)))
	require.NoError(t, err, "a group's topic and photo need no name")
	require.Equal(t, app.CreateConversationInput{Invitees: invitees[:1], Name: "  ", Topic: "Group topic", AvatarLocator: avatar}, got)
	got, err = ids.createRoomInput(creator, fmt.Appendf(nil, `{"is_direct":true,"invite":[%q]}`, users[0]))
	require.NoError(t, err)
	require.Equal(t, app.CreateConversationInput{Direct: true, Invitees: invitees[:1]}, got)
}

func TestCreateRoomRejectsUnsupportedPolicyAndMalformedInvites(t *testing.T) {
	ids := MatrixIDs{Server: "example.test"}
	creator := uuid.New()
	peer := ids.User(uuid.New())
	invite := fmt.Sprintf(`"invite":[%q]`, peer)
	t.Run("encrypted direct chat", func(t *testing.T) {
		body := `{` + invite + `,"is_direct":true,"initial_state":[{"type":"m.room.encryption","content":{"algorithm":"m.megolm.v1.aes-sha2"}}]}`
		_, err := ids.createRoomInput(creator, []byte(body))
		var matrixErr *Error
		require.ErrorAs(t, err, &matrixErr)
		require.Equal(t, http.StatusForbidden, matrixErr.Status)
		require.Equal(t, "M_FORBIDDEN", matrixErr.Code)
		require.Equal(t, "Encrypted rooms are not supported. Start new direct chats on the web.", matrixErr.Message)
	})
	for _, tc := range []struct{ fields, code string }{
		{`"invite":[]`, "M_INVALID_PARAM"},
		{`"name":"No invitees"`, "M_INVALID_PARAM"},
		{fmt.Sprintf(`"invite":[%q]`, ids.User(creator)), "M_INVALID_PARAM"},
		{fmt.Sprintf(`"invite":[%q,%q]`, peer, peer), "M_INVALID_PARAM"},
		{fmt.Sprintf(`"is_direct":true,"invite":[%q,%q]`, peer, ids.User(uuid.New())), "M_INVALID_PARAM"},
		{fmt.Sprintf(`"invite":[%q]`, "@"+uuid.NewString()+":foreign.test"), "M_INVALID_PARAM"},
		{`"invite":["@invalid:example.test"]`, "M_INVALID_PARAM"},
		{invite + `,"name":"ab"`, "M_INVALID_PARAM"},
		{fmt.Sprintf(`%s,"name":%q`, invite, strings.Repeat("界", 129)), "M_INVALID_PARAM"},
		{invite + `,"visibility":"public"`, "M_FORBIDDEN"},
		{invite + `,"visibility":""`, "M_FORBIDDEN"},
		{invite + `,"preset":""`, "M_FORBIDDEN"},
		{invite + `,"is_direct":true,"preset":"private_chat"`, "M_FORBIDDEN"},
		{invite + `,"preset":"trusted_private_chat"`, "M_FORBIDDEN"},
		{invite + `,"creation_content":{"m.federate":true}`, "M_FORBIDDEN"},
		{invite + `,"creation_content":{"type":"m.space"}`, "M_FORBIDDEN"},
		{invite + `,"invite_3pid":null`, "M_BAD_JSON"},
		{invite + `,"invite_3pid":{}`, "M_BAD_JSON"},
		{invite + `,"invite_3pid":[{}],"invite_3pid":[]`, "M_BAD_JSON"},
		{invite + `,"power_level_content_override":null`, "M_BAD_JSON"},
		{invite + `,"power_level_content_override":[{}]`, "M_BAD_JSON"},
		{invite + `,"initial_state":[{"type":"m.room.history_visibility","content":{"history_visibility":"world_readable"}}]`, "M_FORBIDDEN"},
		{invite + `,"initial_state":[{"type":"m.room.history_visibility","state_key":"other","content":{"history_visibility":"invited"}}]`, "M_FORBIDDEN"},
		{invite + `,"initial_state":[{"type":"m.room.guest_access","content":{"guest_access":"forbidden"}}]`, "M_FORBIDDEN"},
		{invite + `,"name":"A group","initial_state":[{"type":"m.room.avatar","content":{"url":"mxc://foreign.test/file"}}]`, "M_INVALID_PARAM"},
		{invite + `,"onBehalfOf":null`, "M_BAD_JSON"},
		{invite + `,"onBehalfOf":"invalid"`, "M_BAD_JSON"},
		{invite + `,"onBehalfOf":"00000000-0000-0000-0000-000000000000"`, "M_INVALID_PARAM"},
		{invite + `,"is_direct":null`, "M_BAD_JSON"},
		{invite + `,"is_direct":"true"`, "M_BAD_JSON"},
		{invite + `,"name":"example","name":"duplicate"`, "M_BAD_JSON"},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			_, err := ids.createRoomInput(creator, []byte("{"+tc.fields+"}"))
			var matrixErr *Error
			require.ErrorAs(t, err, &matrixErr)
			require.Equal(t, tc.code, matrixErr.Code)
		})
	}
}

type createConversationFunc func(context.Context, app.CreateConversationInput) (uuid.UUID, error)

func (f createConversationFunc) CreateConversation(ctx context.Context, in app.CreateConversationInput) (uuid.UUID, error) {
	return f(ctx, in)
}
