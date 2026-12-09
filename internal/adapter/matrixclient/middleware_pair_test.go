package matrixclient

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

func TestVerifiedPrincipalFixturePairPropagationDoesNotProveDelegation(t *testing.T) {
	const witness = "verified fixture propagation only; no delegation verdict is asserted"
	a, provider := newAuthFixture()
	requester, effective := uuid.New(), provider.principal.EffectiveID
	provider.principal.RequesterID = requester
	provider.grant.RequesterID = requester
	a.Resolve = func(ctx context.Context, actor, subject uuid.UUID) (app.ActorContext, error) {
		assert.Equal(t, requester, app.ActorFrom(ctx).Requester, witness)
		assert.Equal(t, effective, app.ActorFrom(ctx).Effective, witness)
		assert.Equal(t, provider.principal.Subject, app.ActorFrom(ctx).KratosID)
		assert.Equal(t, effective, actor, "resolve admits the effective actor")
		assert.Equal(t, provider.principal.Subject, subject, "subject belongs to the authenticated requester")
		return app.ActorContext{Requester: actor, Effective: actor, KratosID: subject}, nil
	}
	provider.onGrant = func(ctx context.Context, actor uuid.UUID, device string) {
		assert.Equal(t, requester, app.ActorFrom(ctx).Requester, witness)
		assert.Equal(t, effective, app.ActorFrom(ctx).Effective, witness)
		assert.Equal(t, effective, actor, "device family lookup is scoped to effective")
		assert.Equal(t, provider.principal.DeviceID, device)
	}
	ids := MatrixIDs{Server: "example.test"}
	response := authRequest(a, false, bearerRequest("verified-fixture-token"), func(w http.ResponseWriter, r *http.Request) {
		actor := app.ActorFrom(r.Context())
		assert.Equal(t, requester, actor.Requester, witness)
		assert.Equal(t, effective, actor.Effective, witness)
		assert.Equal(t, provider.principal.Subject, actor.KratosID)
		assert.True(t, actor.Authentication.Authenticated)
		session, ok := SessionFrom(r.Context())
		require.True(t, ok)
		assert.Equal(t, effective, session.ActorID, witness)
		whoami(r.Context(), w, ids)
	})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var body map[string]string
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	assert.Equal(t, map[string]string{"user_id": ids.User(effective), "device_id": provider.principal.DeviceID}, body, witness)
	assert.NotContains(t, response.Body.String(), requester.String())
}

func TestIncompletePrincipalPairRefusesBeforeActorOrDeviceLookup(t *testing.T) {
	for _, field := range []string{"requester", "effective"} {
		t.Run(field, func(t *testing.T) {
			a, provider := newAuthFixture()
			if field == "requester" {
				provider.principal.RequesterID = uuid.Nil
			} else {
				provider.principal.EffectiveID = uuid.Nil
			}
			a.Resolve = func(context.Context, uuid.UUID, uuid.UUID) (app.ActorContext, error) {
				t.Fatal("incomplete provider pair must refuse before actor resolution")
				return app.ActorContext{}, nil
			}
			response := authRequest(a, false, bearerRequest("verified-fixture-token"), func(http.ResponseWriter, *http.Request) {
				t.Fatal("incomplete provider pair reached a route")
			})
			assert.Equal(t, http.StatusServiceUnavailable, response.Code)
			assert.Zero(t, provider.grantReads)
		})
	}
}
