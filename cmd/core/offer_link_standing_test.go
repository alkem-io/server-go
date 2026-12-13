package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/session"
)

// TestOfferLinkGrantsTheEntryRoleWithTheOfferedRoleOverHTTP follows a signed-in user through a link that offers a role beyond
// the entry role of its space or organization: the entry role comes with it, and the offered role only while the link's
// issuer still holds INVITE on the target, as for an accepted invitation.
func TestOfferLinkGrantsTheEntryRoleWithTheOfferedRoleOverHTTP(t *testing.T) {
	f := newDocumentFixture(t)
	ctx := t.Context()
	rdb := goredis.NewClient(&goredis.Options{Addr: config.IntegrationRedisAddr()})
	t.Cleanup(func() { require.NoError(t, rdb.Close()) })
	require.NoError(t, rdb.Ping(ctx).Err())
	sc := &middleware.SessionConfig{Store: redisadapter.NewStore(rdb, time.Minute, time.Minute),
		Key: []byte(strings.Repeat("g", 32)), CookieName: "alkemio_session", IdleTTL: time.Minute, GuestIdleTTL: time.Minute, GuestAbsoluteTTL: time.Hour}
	store := postgres.NewStore(pgscope.New(f.pool), config.DefaultCorePolicy())
	svc := &app.OfferService{Repository: store, Sessions: sc.Store, Policy: session.Policy{GuestAbsoluteTTL: sc.GuestAbsoluteTTL}}
	handler := httpadapter.OfferExchangeHandler(svc, buildAuthConfig(ctx, &config.Config{}, store, sc), zap.NewNop())
	coreCtx := app.WithActor(ctx, app.ActorContext{Requester: f.coreActor, Effective: f.coreActor})

	newUser := func(name string) (id uuid.UUID) {
		t.Helper()
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_user_graph($1,$1||'@test.invalid','Link','Bearer',$1)->>'user_id')::uuid`,
			name+"-"+uuid.NewString()[:8]).Scan(&id))
		return id
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(ctx, statement, args...)
		require.NoError(t, err, statement)
	}
	// link writes a link the issuer holds, whatever the role rows allow to create through the mutation.
	link := func(target, issuer uuid.UUID, role credential.Role, uses *int32) string {
		t.Helper()
		secret := make([]byte, 32)
		_, _ = rand.Read(secret)
		id := uuid.Must(uuid.NewV7())
		require.NoError(t, store.WithOffer(coreCtx, func(ctx context.Context, tx app.OfferTransaction) error {
			return tx.InsertOffer(ctx, app.Offer{ID: id, Target: target, Issuer: issuer, Role: role,
				CreatedAt: time.Now().UTC().Truncate(time.Microsecond), Uses: uses, TokenHash: sha256.Sum256(secret)})
		}))
		return base64.RawURLEncoding.EncodeToString(secret)
	}
	// open uses the link as the signed-in bearer and answers what the bearer holds on the target afterwards.
	open := func(bearer uuid.UUID, token string, target uuid.UUID) (held []string) {
		t.Helper()
		sub := uuid.New()
		exec(`INSERT INTO identity_binding(actor_id,provider,external_id,state,bound_at) VALUES($1,'kratos',$2,'bound',now())`, bearer, sub.String())
		now := time.Now().Unix()
		handle, err := sc.Store.Create(ctx, &session.Session{ActorID: bearer, Sub: sub, CreatedAt: now, ExpiresAt: now + 3600, AbsoluteExpiresAt: now + 3600})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sc.Store.Destroy(ctx, handle, "test_end") })
		answer, reply := postOffer(t, handler, `{"token":"`+token+`"}`, sc.SessionCookie(middleware.SignSession(handle, sc.Key), 60))
		require.Equal(t, http.StatusOK, answer.Code, answer.Body.String())
		require.Equal(t, offerReply{Actor: bearer, Target: target}, reply)
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT COALESCE(array_agg(role::text ORDER BY role::text),'{}') FROM credential
 WHERE actor_id=$1 AND resource_id=$2`, bearer, target).Scan(&held))
		return held
	}

	// An organization admin's link to Admin gives associate and admin. The role rows do not yet admit an invitation or a link to
	// offer Admin on an organization; the entry mode is set here the way that change sets it.
	exec(`UPDATE credential_allowed_role SET entry_modes=ARRAY['invite']::authz_entry_mode[] WHERE resource_type='organization' AND role::text='admin' AND resource_id IS NULL`)
	owner := newUser("link-org-admin")
	var org uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,'Link org',p_created_by=>$2,p_creator_roles=>false)->>'organization_id')::uuid`,
		"link-org-"+uuid.NewString()[:8], owner).Scan(&org))
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate'),($1,$2,'admin')`, owner, org)
	token := link(org, owner, "admin", new(int32(2)))
	require.Equal(t, []string{"admin", "associate"}, open(newUser("link-org-bearer"), token, org))
	require.Equal(t, []string{"admin", "associate"}, open(newUser("link-org-bearer"), token, org), "the two roles are one use of the link")

	// The same link of an issuer who was demoted before the bearer opened it gives the entry role alone.
	demoted := newUser("link-org-demoted")
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate'),($1,$2,'admin')`, demoted, org)
	token = link(org, demoted, "admin", nil)
	exec(`DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'`, demoted, org)
	require.Equal(t, []string{"associate"}, open(newUser("link-org-bearer"), token, org))

	// An issuer who holds INVITE without the offered role and redeems their own link gets the entry role alone: the link is no way
	// to give oneself a role, as an invitation to oneself is not.
	selfIssuer := newUser("link-org-self")
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate'),($1,$2,'owner')`, selfIssuer, org)
	token = link(org, selfIssuer, "admin", nil)
	require.Equal(t, []string{"associate", "owner"}, open(selfIssuer, token, org))

	// A space lead link, which the mutation accepts today, gives member and lead to a bearer who was not a member.
	var subspace uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'link-subspace','Link subspace',
 '{"visibility":"active","parent_rights_policy":"inherit","subspace_invites":true}',NULL,$2)`, f.space, f.admin).Scan(&subspace))
	var created struct{ CreateOffer struct{ OfferToken string } }
	require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){createOffer(target:$id,role:"lead"){id offerToken}}`, map[string]any{"id": subspace}, &created))
	spaceBearer := newUser("link-space-bearer")
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, spaceBearer, f.space) // a subspace takes the parent's members
	require.Equal(t, []string{"lead", "member"}, open(spaceBearer, created.CreateOffer.OfferToken, subspace))

	// A link that offers a guest role on a space is no invitation to membership: its anonymous guest and its signed-in bearer
	// hold the guest role alone, with no entry role and no standing of the issuer to check.
	exec(`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) VALUES($1,'space','allow_guests',ROW('boolean',true,NULL,NULL)::authz_scalar)
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, f.space)
	for _, role := range []credential.Role{"guest-viewer", "guest-contributor"} {
		token := link(f.space, f.admin, role, nil)
		answer, guest := postOffer(t, handler, `{"token":"`+token+`"}`, nil)
		require.Equal(t, http.StatusOK, answer.Code, answer.Body.String())
		for _, cookie := range answer.Result().Cookies() {
			if handle, ok := middleware.VerifySessionCookie(cookie.Value, sc.Key); ok {
				t.Cleanup(func() { _ = sc.Store.Destroy(ctx, handle, "test_end") })
			}
		}
		var held []string
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT COALESCE(array_agg(role::text ORDER BY role::text),'{}') FROM credential
 WHERE actor_id=$1 AND resource_id=$2`, guest.Actor, f.space).Scan(&held))
		require.Equal(t, []string{string(role)}, held, "the anonymous guest of a %s link", role)
		require.Equal(t, []string{string(role)}, open(newUser("link-guest-bearer"), token, f.space), "the signed-in bearer of a %s link", role)
	}
}
