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
	t.Parallel()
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
	// The guest exchange needs an existing link.
	guestLink := func(target, issuer uuid.UUID, role credential.Role) string {
		t.Helper()
		secret := make([]byte, 32)
		_, _ = rand.Read(secret)
		id := uuid.Must(uuid.NewV7())
		require.NoError(t, store.WithOffer(coreCtx, func(ctx context.Context, tx app.OfferTransaction) error {
			return tx.InsertOffer(ctx, app.Offer{ID: id, Target: target, Issuer: issuer, Role: role,
				CreatedAt: time.Now().UTC().Truncate(time.Microsecond), TokenHash: sha256.Sum256(secret)})
		}))
		return base64.RawURLEncoding.EncodeToString(secret)
	}
	createLink := func(target, issuer uuid.UUID, role string, uses *int) string {
		t.Helper()
		var created struct{ CreateOffer struct{ OfferToken string } }
		require.Empty(t, f.call(t, issuer, `mutation($id:UUID!,$role:String!,$uses:Int){
 createOffer(target:$id,role:$role,useLimit:$uses){id offerToken}
}`, map[string]any{"id": target, "role": role, "uses": uses}, &created))
		require.NotEmpty(t, created.CreateOffer.OfferToken)
		return created.CreateOffer.OfferToken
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

	// An organization admin's owner link gives associate and owner while the admin holds INVITE.
	orgAdmin := newUser("link-org-admin")
	var org uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT (create_organization($1,'Link org',p_created_by=>$2,p_creator_roles=>false)->>'organization_id')::uuid`,
		"link-org-"+uuid.NewString()[:8], orgAdmin).Scan(&org))
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'associate'),($1,$2,'admin')`, orgAdmin, org)
	token := createLink(org, orgAdmin, "owner", new(int(3)))
	require.Equal(t, []string{"associate", "owner"}, open(newUser("link-org-bearer"), token, org))
	require.Equal(t, []string{"associate", "owner"}, open(newUser("link-org-bearer"), token, org), "the two roles are one use of the link")

	// The same link gives the entry role alone once the issuer loses INVITE.
	exec(`DELETE FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='admin'`, orgAdmin, org)
	require.Equal(t, []string{"associate"}, open(newUser("link-org-bearer"), token, org))

	// Support can create an admin link but gets only the entry role when redeeming it.
	support := newUser("link-org-support")
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,platform_id(),'support')`, support)
	token = createLink(org, support, "admin", nil)
	require.Equal(t, []string{"associate"}, open(support, token, org))

	// A space lead link, which the mutation accepts today, gives member and lead to a bearer who was not a member.
	var subspace uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'link-subspace','Link subspace',
 '{"visibility":"active","parent_rights_policy":"inherit","subspace_invites":true}',NULL,$2)`, f.space, f.admin).Scan(&subspace))
	token = createLink(subspace, f.admin, "lead", nil)
	spaceBearer := newUser("link-space-bearer")
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member')`, spaceBearer, f.space) // a subspace takes the parent's members
	require.Equal(t, []string{"lead", "member"}, open(spaceBearer, token, subspace))

	// A link that offers a guest role on a space is no invitation to membership: its anonymous guest and its signed-in bearer
	// hold the guest role alone, with no entry role and no standing of the issuer to check.
	exec(`INSERT INTO entity_fact(entity_id,entity_type,fact_id,value) VALUES($1,'space','allow_guests',ROW('boolean',true,NULL,NULL)::authz_scalar)
 ON CONFLICT (entity_id,fact_id) DO UPDATE SET value=EXCLUDED.value`, f.space)
	for _, role := range []credential.Role{"guest-viewer", "guest-contributor"} {
		token := guestLink(f.space, f.admin, role)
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

	// The end of a link takes what its bearer went on to hold below the space, as removing the member does. A member who
	// came in another way keeps both memberships.
	var root, below uuid.UUID
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph(platform_id(),$1,'Link root',
 '{"allow_subspaces":true,"inherit_membership":true,"visibility":"active","parent_rights_policy":"inherit"}',
 (SELECT id FROM entity WHERE parent_id=$2 AND entity_type='account'),$2)`, "link-root-"+uuid.NewString(), f.admin).Scan(&root))
	require.NoError(t, f.pool.QueryRow(ctx, `SELECT create_space_graph($1,'link-below','Link below',
 '{"visibility":"active","parent_rights_policy":"inherit","membership_policy":"open"}',NULL,$2)`, root, f.admin).Scan(&below))
	resident := newUser("link-resident")
	exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'member'),($1,$3,'member')`, resident, root, below)
	for _, end := range []string{"expiry", "revocation"} {
		bearer := newUser("link-joiner")
		require.Equal(t, []string{"lead", "member"}, open(bearer, createLink(root, f.admin, "lead", nil), root))
		require.Empty(t, f.call(t, bearer, `mutation($actor:UUID!,$space:UUID!){joinSpace(actor:$actor,space:$space){node{id}}}`,
			map[string]any{"actor": bearer, "space": below}, &map[string]any{}))
		exec(`INSERT INTO credential(actor_id,resource_id,role) VALUES($1,$2,'admin'),($1,$3,'inviter')`, bearer, below, root)
		var offer uuid.UUID
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT granted_via FROM credential WHERE actor_id=$1 AND resource_id=$2 AND role::text='member'`,
			bearer, root).Scan(&offer))
		if end == "expiry" {
			exec(`UPDATE membership_request SET expires_at=now()-interval '1 second' WHERE id=$1`, offer)
			require.NoError(t, f.store.SweepOffers(coreCtx))
		} else {
			require.Empty(t, f.call(t, f.admin, `mutation($id:UUID!){revokeOffer(id:$id){request{state}}}`, map[string]any{"id": offer}, &map[string]any{}))
		}
		var left, kept int
		require.NoError(t, f.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE actor_id=$1),count(*) FILTER (WHERE actor_id=$2) FROM credential
 WHERE resource_id IN ($3,$4)`, bearer, resident, root, below).Scan(&left, &kept))
		require.Zero(t, left, end)
		require.Equal(t, 2, kept, end)
	}
}
