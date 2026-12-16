package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	httpadapter "github.com/alkem-io/server-go/internal/adapter/http"
	"github.com/alkem-io/server-go/internal/adapter/http/middleware"
	"github.com/alkem-io/server-go/internal/adapter/postgres"
	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	redisadapter "github.com/alkem-io/server-go/internal/adapter/redis"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/devtoken"
	"github.com/alkem-io/server-go/internal/session"
)

type offerReply struct {
	Actor  uuid.UUID `json:"actorId"`
	Target uuid.UUID `json:"targetId"`
}

func postOffer(t *testing.T, handler http.Handler, body string, cookie *http.Cookie) (*httptest.ResponseRecorder, offerReply) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, httpadapter.OfferExchangeRoute, strings.NewReader(body)).WithContext(t.Context())
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	var got offerReply
	if res.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &got))
	}
	return res, got
}

func grantTestOfferIssuer(t *testing.T, f *documentFixture) {
	t.Helper()
	grant, err := f.pool.Exec(t.Context(), `INSERT INTO grant_rule(id,target_id,criterion,privilege,cascade)
	  SELECT (SELECT max(id)+1 FROM grant_rule),$1,c.id,'PUBLIC_SHARE',false FROM criterion c
	  WHERE c.subject_match='identity' AND c.edge='creator' ORDER BY c.id LIMIT 1`, f.whiteboard)
	require.NoError(t, err)
	require.EqualValues(t, 1, grant.RowsAffected())
}

func TestOfferExchangeUsesDeclaredRoleAndGuestSession(t *testing.T) {
	f := newDocumentFixture(t)
	grantTestOfferIssuer(t, f)
	ctx := t.Context()
	rdb := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	require.NoError(t, rdb.Ping(ctx).Err())
	sc := &middleware.SessionConfig{Store: redisadapter.NewStore(rdb, time.Minute, time.Minute),
		Key: []byte(strings.Repeat("g", 32)), CookieName: "alkemio_session", IdleTTL: time.Minute, GuestIdleTTL: time.Minute, GuestAbsoluteTTL: time.Hour}
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	svc := &app.OfferService{Repository: store, Sessions: sc.Store, Policy: session.Policy{GuestAbsoluteTTL: sc.GuestAbsoluteTTL}}
	handler := httpadapter.OfferExchangeHandler(svc, buildAuthConfig(ctx, &config.Config{}, store, sc), zap.NewNop())

	deadline := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
	vars := map[string]any{"id": f.whiteboard, "expiry": deadline}
	const create = `mutation ($id: UUID!, $expiry: DateTime!) {
	  createOffer(target:$id, role:"guest-contributor", expiresAt:$expiry, useLimit:1) { id offerToken expiresAt state }
	}`
	var response struct {
		CreateOffer struct {
			ID         uuid.UUID
			OfferToken string
			ExpiresAt  time.Time
			State      string
		}
	}
	require.NotEmpty(t, f.call(t, f.admin, create, vars, nil))
	_, err := f.pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	  VALUES($1,'space','allow_guests',ROW('boolean',true,NULL,NULL)::authz_scalar)
	  ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, f.space)
	require.NoError(t, err)
	require.NotEmpty(t, f.call(t, f.outsider, create, vars, nil))
	errs := f.call(t, f.admin, create, vars, &response)
	var created int
	require.NoError(t, f.pool.QueryRow(ctx, "SELECT count(*) FROM membership_request WHERE kind='membership_offer'").Scan(&created))
	require.Equal(t, 1, created, "create response: %v", errs)
	require.Empty(t, errs)
	offer := response.CreateOffer
	require.Equal(t, "OPEN", offer.State)
	require.WithinDuration(t, deadline, offer.ExpiresAt, time.Microsecond)
	secret, err := base64.RawURLEncoding.DecodeString(offer.OfferToken)
	require.NoError(t, err)
	hash := sha256.Sum256(secret)
	var savedHash []byte
	var configured int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT token_hash,use_limit FROM membership_request WHERE id=$1`, offer.ID).Scan(&savedHash, &configured))
	require.Equal(t, hash[:], savedHash)
	require.Equal(t, 1, configured)

	body := `{"token":"` + offer.OfferToken + `"}`
	for _, enabled := range []bool{false, true} {
		_, err := f.pool.Exec(ctx, `UPDATE entity_fact SET value=ROW('boolean',$2::boolean,NULL,NULL)::authz_scalar
		  WHERE entity_id=$1 AND fact_id='allow_guests'`, f.space, enabled)
		require.NoError(t, err)
		if !enabled {
			disabled, _ := postOffer(t, handler, body, nil)
			require.Equal(t, http.StatusNotFound, disabled.Code, "turning off guest contributions also closes issued links")
		}
	}
	first, guest := postOffer(t, handler, body, nil)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	require.Equal(t, f.whiteboard, guest.Target)
	cookies := first.Result().Cookies()
	require.Len(t, cookies, 1)
	cookie := cookies[0]
	handle, ok := middleware.VerifySessionCookie(cookie.Value, sc.Key)
	require.True(t, ok)
	issued, err := sc.Store.Get(ctx, handle)
	require.NoError(t, err)
	require.Equal(t, guest.Actor, issued.ActorID)
	require.Equal(t, uuid.Nil, issued.Sub)
	require.Empty(t, issued.AccessToken)
	require.Empty(t, issued.RefreshToken)
	require.Equal(t, int64(sc.GuestAbsoluteTTL/time.Second), issued.AbsoluteExpiresAt-issued.CreatedAt)
	t.Cleanup(func() { _ = sc.Store.Destroy(t.Context(), handle, "test_end") })

	repeat, reopened := postOffer(t, handler, body, cookie)
	require.Equal(t, http.StatusOK, repeat.Code, repeat.Body.String())
	require.Equal(t, guest, reopened)
	refused, _ := postOffer(t, handler, body, nil)
	require.Equal(t, http.StatusNotFound, refused.Code)
	var granted, actual int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*),count(*) FILTER (WHERE actor_id=$2 AND resource_id=$3
	  AND role::text='guest-contributor' AND expires_at=$4) FROM credential WHERE granted_via=$1`, offer.ID, guest.Actor, f.whiteboard, deadline).Scan(&granted, &actual))
	require.Equal(t, 1, granted)
	require.Equal(t, granted, actual)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT use_limit FROM membership_request WHERE id=$1`, offer.ID).Scan(&configured))
	require.Equal(t, 1, configured)

	require.NoError(t, sc.Store.Destroy(ctx, handle, "test_end"))
	ended, _ := postOffer(t, handler, body, cookie)
	require.Equal(t, http.StatusUnauthorized, ended.Code)
	const revoke = `mutation($id: UUID!) { revokeOffer(id:$id) { request { state } node { id } } }`
	revokeVars := map[string]any{"id": offer.ID}
	var revoked struct {
		RevokeOffer struct {
			Request struct{ State string }
			Node    struct{ ID uuid.UUID }
		}
	}
	revokeErrors := f.call(t, f.admin, revoke, revokeVars, &revoked)
	var savedState string
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT state FROM membership_request WHERE id=$1`, offer.ID).Scan(&savedState))
	require.Equal(t, "cancelled", savedState, "revoke response: %v", revokeErrors)
	require.Empty(t, revokeErrors)
	require.Equal(t, "CANCELLED", revoked.RevokeOffer.Request.State)
	require.Equal(t, f.whiteboard, revoked.RevokeOffer.Node.ID)
	const revokedFacts = `SELECT count(*) FROM outbox WHERE kind='membership.offer_revoked.v1' AND aggregate_id=$1`
	var facts, retired int
	require.NoError(t, f.pool.QueryRow(ctx, revokedFacts, f.whiteboard).Scan(&facts))
	require.Equal(t, 1, facts)
	var factOffer uuid.UUID
	var subjects []uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (payload->>'offer_id')::uuid,
	  ARRAY(SELECT jsonb_array_elements_text(payload->'refs'->'subjects')::uuid)
	  FROM outbox WHERE kind='membership.offer_revoked.v1' AND aggregate_id=$1`, f.whiteboard).Scan(&factOffer, &subjects))
	require.Equal(t, offer.ID, factOffer)
	require.Equal(t, []uuid.UUID{f.whiteboard}, subjects)
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE granted_via=$1`, offer.ID).Scan(&retired))
	require.Zero(t, retired)
	require.Equal(t, []string{"VALIDATION"}, f.call(t, f.admin, revoke, revokeVars, nil))
	require.NoError(t, f.pool.QueryRow(ctx, revokedFacts, f.whiteboard).Scan(&facts))
	require.Equal(t, 1, facts, "a refused revoke records no fact")
	refused, _ = postOffer(t, handler, body, nil)
	require.Equal(t, http.StatusNotFound, refused.Code)
	malformed, _ := postOffer(t, handler, `{"token":"invalid"}`, nil)
	require.Equal(t, http.StatusBadRequest, malformed.Code)
	unknown, _ := postOffer(t, handler, `{"token":"`+base64.RawURLEncoding.EncodeToString(make([]byte, 32))+`"}`, nil)
	require.Equal(t, http.StatusNotFound, unknown.Code)
	var remaining int
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE granted_via=$1`, offer.ID).Scan(&remaining))
	require.Zero(t, remaining, "revocation removes grants before the sweeper")
	require.NoError(t, store.SweepOffers(ctx))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM entity WHERE id=$1`, offer.ID).Scan(&remaining))
	require.Zero(t, remaining)

	require.Empty(t, f.call(t, f.admin, create, vars, &response))
	expired := response.CreateOffer
	expiredBody := `{"token":"` + expired.OfferToken + `"}`
	expiring, _ := postOffer(t, handler, expiredBody, nil)
	require.Equal(t, http.StatusOK, expiring.Code, expiring.Body.String())
	_, err = f.pool.Exec(ctx, `UPDATE membership_request SET expires_at=now()-interval '1 second' WHERE id=$1`, expired.ID)
	require.NoError(t, err)
	refused, _ = postOffer(t, handler, expiredBody, nil)
	require.Equal(t, http.StatusNotFound, refused.Code)
	sweeping, stopSweep := context.WithCancel(ctx)
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		(&app.RetentionService{Families: store.RetentionFamilies, Handlers: map[string]func(context.Context) error{"offer": store.SweepOffers}, Actor: f.coreActor, Interval: 10 * time.Millisecond, Logger: zap.NewNop()}).Run(sweeping)
	}()
	t.Cleanup(func() {
		stopSweep()
		<-swept
	})
	require.Eventually(t, func() bool {
		var count int
		err := f.pool.QueryRow(ctx, `SELECT count(*) FROM entity WHERE id=$1`, expired.ID).Scan(&count)
		return err == nil && count == 0
	}, 3*time.Second, 10*time.Millisecond)
	stopSweep()
	<-swept
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE granted_via=$1`, expired.ID).Scan(&remaining))
	require.Zero(t, remaining)
	t.Run("generic request cancellation shares the offer transition", func(t *testing.T) {
		require.Empty(t, f.call(t, f.admin, create, vars, &response))
		link := response.CreateOffer
		answer, _ := postOffer(t, handler, `{"token":"`+link.OfferToken+`"}`, nil)
		require.Equal(t, http.StatusOK, answer.Code, answer.Body.String())
		const cancelOffer = `mutation($id: UUID!) { respondToRequest(id:$id,event:"CANCEL") { request { id } } }`
		require.Empty(t, f.call(t, f.admin, cancelOffer, map[string]any{"id": link.ID}, &map[string]any{}))
		var state string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT state FROM membership_request WHERE id=$1`, link.ID).Scan(&state))
		require.Equal(t, "cancelled", state)
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE granted_via=$1`, link.ID).Scan(&granted))
		require.Zero(t, granted)
	})
	t.Run("signed-in member offer keeps the registered session", func(t *testing.T) {
		var subspace uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'offer-subspace','Offer subspace',
		  '{"visibility":"active","parent_rights_policy":"inherit","subspace_invites":true}',NULL,$2)`,
			f.space, f.admin).Scan(&subspace))
		const memberOffer = `mutation ($id: UUID!) { createOffer(target:$id, role:"member") { id offerToken } }`
		require.Empty(t, f.call(t, f.admin, memberOffer, map[string]any{"id": subspace}, &response))
		known := response.CreateOffer
		sub := uuid.New()
		_, err := f.pool.Exec(ctx, `INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at)
		  VALUES($1,'kratos',$2,'bound',now())`, f.member, sub.String())
		require.NoError(t, err)
		now := time.Now().Unix()
		signedIn, err := sc.Store.Create(ctx, &session.Session{ActorID: f.member, Sub: sub, CreatedAt: now, ExpiresAt: now + 3600, AbsoluteExpiresAt: now + 3600})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sc.Store.Destroy(ctx, signedIn, "test_end") })
		cookie := sc.SessionCookie(middleware.SignSession(signedIn, sc.Key), 60)
		result, data := postOffer(t, handler, `{"token":"`+known.OfferToken+`"}`, cookie)
		require.Equal(t, http.StatusOK, result.Code, result.Body.String())
		require.Equal(t, offerReply{Actor: f.member, Target: subspace}, data)
		require.Empty(t, result.Result().Cookies())
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential
		  WHERE granted_via=$1 AND actor_id=$2 AND resource_id=$3 AND role::text='member'`,
			known.ID, f.member, subspace).Scan(&granted))
		require.Equal(t, 1, granted)
		require.Empty(t, f.call(t, f.admin, create, vars, &response))
		whiteboardOffer := response.CreateOffer
		result, data = postOffer(t, handler, `{"token":"`+whiteboardOffer.OfferToken+`"}`, cookie)
		require.Equal(t, http.StatusOK, result.Code, result.Body.String())
		require.Equal(t, offerReply{Actor: f.member, Target: f.whiteboard}, data)
		require.Empty(t, result.Result().Cookies())
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential
		  WHERE granted_via=$1 AND actor_id=$2 AND resource_id=$3 AND role::text='guest-contributor'`,
			whiteboardOffer.ID, f.member, f.whiteboard).Scan(&granted))
		require.Equal(t, 1, granted)
	})
	t.Run("Redis outage rolls back the guest and grant", func(t *testing.T) {
		require.Empty(t, f.call(t, f.admin, create, vars, &response))
		failedOffer := response.CreateOffer
		var before, after int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM guest`).Scan(&before))
		unavailable := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
		require.NoError(t, unavailable.Close())
		isolated := *svc
		isolated.Sessions = redisadapter.NewStore(unavailable, time.Minute, time.Minute)
		failed, _ := postOffer(t, httpadapter.OfferExchangeHandler(&isolated, buildAuthConfig(ctx, &config.Config{}, store, sc), zap.NewNop()),
			`{"token":"`+failedOffer.OfferToken+`"}`, nil)
		require.Equal(t, http.StatusServiceUnavailable, failed.Code)
		require.Empty(t, failed.Result().Cookies())
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM guest`).Scan(&after))
		require.Equal(t, before, after)
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FROM credential WHERE granted_via=$1`, failedOffer.ID).Scan(&granted))
		require.Zero(t, granted)
	})
	_, err = sc.Store.Get(ctx, handle)
	require.ErrorAs(t, err, new(*session.TerminatedError))
}

type offerSignupGuest struct {
	actor, board, offer, post, label uuid.UUID
	cookie                           *http.Cookie
}

func startOfferSignupGuest(t *testing.T, pool *pgxpool.Pool, client *http.Client, address string, space uuid.UUID) offerSignupGuest {
	t.Helper()
	ctx := t.Context()
	issuer, err := coreServiceActor(ctx, postgres.NewStore(pgscope.New(pool), config.DefaultCorePolicy()))
	require.NoError(t, err)
	guest := offerSignupGuest{offer: uuid.New()}
	_, err = pool.Exec(ctx, `INSERT INTO entity_fact(entity_id,entity_type,fact_id,value)
	  VALUES($1,'space','allow_guests',ROW('boolean',true,NULL,NULL)::authz_scalar)
	  ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, space)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO document(id,doc_type,role)
	  SELECT create_entity_with_profile('document',$1,NULL,'Courtesy board',NULL,NULL,platform_id(),'excalidraw'),
	    'excalidraw','standalone' RETURNING id`, space).Scan(&guest.board))
	_, err = pool.Exec(ctx, `WITH spine AS (
	  INSERT INTO entity(id,entity_type,parent_id,created_by)
	  VALUES($1,'membership_request',$2,$3) RETURNING id
	), request AS (
	  INSERT INTO membership_request(id,kind,state,machine,roles,token_hash,expires_at)
	  SELECT id,'membership_offer','open','membership_request:offer',ARRAY['guest-contributor']::authz_credential_role[],
	    sha256(gen_random_bytes(32)),now()+interval '1 day' FROM spine RETURNING id
	)
	INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
	SELECT id,'membership_request','lifecycle_state','membership_request:offer',ROW('string',NULL,NULL,'open')::authz_scalar FROM request`,
		guest.offer, guest.board, issuer)
	require.NoError(t, err)

	target := address + httpadapter.OfferExchangeRoute
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(`{"whiteboard":"`+guest.board.String()+`"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var data offerReply
	require.NoError(t, json.NewDecoder(response.Body).Decode(&data))
	require.Equal(t, guest.board, data.Target)
	guest.actor = data.Actor
	cookies := response.Cookies()
	require.Len(t, cookies, 1)
	guest.cookie = cookies[0]
	_, err = pool.Exec(ctx, `UPDATE entity SET created_by=$2 WHERE id=$1`, guest.board, guest.actor)
	require.NoError(t, err)
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO post(id,content_kind)
	  SELECT create_entity_with_profile('post',$1,'guest-post','Guest post',NULL,NULL,$2),'gallery'
	  RETURNING id`, space, guest.actor).Scan(&guest.post))
	require.NoError(t, pool.QueryRow(ctx, `WITH reactions AS (
	  INSERT INTO choice_set(attribute_type_id,owner_entity_id)
	  SELECT id,$1 FROM attribute_type WHERE namespace='core' AND name='reaction' AND kind='choice_set' RETURNING id
	), reaction AS (
	  INSERT INTO choice(choice_set_id,value,created_by) SELECT id,'like',$2 FROM reactions RETURNING id
	)
	INSERT INTO label(entity_id,value_id,actor_id) SELECT $1,id,$2 FROM reaction RETURNING value_id`, guest.post, guest.actor).Scan(&guest.label))
	return guest
}

func (guest offerSignupGuest) assertUpgrade(t *testing.T, pool *pgxpool.Pool, actor uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	var carriedGrant, authored, labelled, retired bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT
	  EXISTS(SELECT FROM credential c JOIN membership_request r ON r.id=c.granted_via
	    WHERE c.actor_id=$1 AND c.resource_id=$2 AND c.granted_via=$3 AND c.expires_at=r.expires_at),
	  EXISTS(SELECT FROM entity WHERE id=$2 AND created_by=$1),
	  EXISTS(SELECT FROM label l JOIN choice c ON c.id=l.value_id
	    WHERE l.entity_id=$6 AND l.value_id=$4 AND l.actor_id=$1 AND c.created_by=$1),
	  EXISTS(SELECT FROM guest WHERE id=$5 AND expires_at<=statement_timestamp())`,
		actor, guest.board, guest.offer, guest.label, guest.actor, guest.post).Scan(&carriedGrant, &authored, &labelled, &retired))
	require.True(t, carriedGrant, "the grant retains its scope, offer and deadline")
	require.True(t, authored, "entity authorship follows the registered actor")
	require.True(t, labelled, "labels and choice authorship follow the registered actor")
	require.True(t, retired, "the old guest is no longer live")
	cfg, err := config.LoadCore()
	require.NoError(t, err)
	handle, ok := middleware.VerifySessionCookie(guest.cookie.Value, devtoken.DecodeKey(cfg.Identity.Session.SigningKey))
	require.True(t, ok)
	rdb := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	_, err = redisadapter.NewStore(rdb, time.Minute, time.Minute).Get(ctx, handle)
	var terminated *session.TerminatedError
	require.ErrorAs(t, err, &terminated)
	require.Equal(t, "guest_upgrade", terminated.Reason)
}
