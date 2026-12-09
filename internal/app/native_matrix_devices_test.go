package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
)

func TestMatrixDeviceBrowserSessionUsesCurrentProviderProof(t *testing.T) {
	actor, subject := uuid.New(), uuid.New()
	authenticatedAt := time.Now().Add(-time.Minute)
	browser := identity.Session{IdentityID: subject, AuthenticatedAt: authenticatedAt, Assurance: "aal2", Methods: []string{"password", "totp"}}
	unavailable := errors.New("provider unavailable")
	for _, tc := range []struct {
		name                      string
		noIdentity                bool
		sessionErr, bindingErr    error
		factorReadErr, resolveErr error
		want                      error
	}{
		{name: "active two-factor session"},
		{name: "expired provider cookie", sessionErr: domain.ErrNotFound, want: domain.ErrNotFound},
		{name: "session missing its identity", noIdentity: true, want: app.ErrUnauthenticated},
		{name: "identity no longer bound", bindingErr: domain.ErrNotFound, want: app.ErrUnauthenticated},
		{name: "identity store unavailable", bindingErr: unavailable, want: unavailable},
		{name: "factor count unavailable", factorReadErr: unavailable, want: unavailable},
		{name: "actor admission refused", resolveErr: domain.ErrForbidden, want: domain.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &existingOIDCProbe{session: browser, sessionErr: tc.sessionErr}
			if tc.noIdentity {
				probe.session.IdentityID = uuid.Nil
			}
			lookup := &existingIdentityLookup{actor: actor, err: tc.bindingErr}
			provider := &app.OIDCProvider{Sessions: probe, Identity: app.NewLinkedIdentityService(lookup)}
			resolved, retained, err := provider.MatrixDeviceBrowserSession(t.Context(), "provider=session",
				func(ctx context.Context, linked, authenticatedSubject uuid.UUID) (app.ActorContext, error) {
					require.Equal(t, actor, linked)
					require.Equal(t, subject, authenticatedSubject)
					admission := app.ActorFrom(ctx)
					require.Equal(t, actor, admission.Requester)
					require.True(t, admission.Authentication.AAL2)
					require.Equal(t, &authenticatedAt, admission.Authentication.FirstPartyAuthAt)
					require.Equal(t, browser.Methods, admission.Authentication.AuthMethods)
					require.Equal(t, 2, *admission.Authentication.SecondFactorWays)
					return app.ActorContext{Requester: actor, Effective: actor, KratosID: subject}, tc.resolveErr
				}, func(_ context.Context, authenticatedSubject uuid.UUID) (int, error) {
					require.Equal(t, subject, authenticatedSubject)
					return 2, tc.factorReadErr
				})
			require.ErrorIs(t, err, tc.want)
			if tc.want != nil {
				require.Nil(t, resolved)
				require.Nil(t, retained)
				return
			}
			require.Equal(t, browser, *retained)
			admitted := app.ActorFrom(resolved)
			require.Equal(t, subject, admitted.KratosID)
			require.True(t, admitted.Authentication.Authenticated)
			require.Equal(t, &authenticatedAt, admitted.Authentication.AuthenticatedAt)
		})
	}
}

type matrixGrantProbe struct {
	deviceRevocationProbe
	readErr error
}

func (p *matrixGrantProbe) DeviceGrant(context.Context, uuid.UUID, string) (*app.DeviceGrant, error) {
	return &p.grant, p.readErr
}

func TestMatrixDeviceAccountRevokesOnlyTheAdmittedFamily(t *testing.T) {
	actor, subject := uuid.New(), uuid.New()
	grant := app.DeviceGrant{RequesterID: actor, EffectiveID: actor, Subject: subject,
		DeviceID: "selected-device", State: app.DeviceGrantLive,
		DeviceGrantRef: app.DeviceGrantRef{ClientID: "element-web", ConsentRequestID: uuid.New()}}
	ctx := app.WithActor(t.Context(), app.ActorContext{Requester: actor, Effective: actor, KratosID: subject})
	unavailable := errors.New("provider write unavailable")
	for _, tc := range []struct {
		name             string
		change           func(*app.DeviceGrant)
		listed           bool
		readErr, markErr error
		want             error
		calls            []string
	}{
		{name: "confirmed", calls: []string{"delete", "confirm", "commit"}},
		{name: "already terminal", change: func(g *app.DeviceGrant) { g.State = app.DeviceGrantRevoked }},
		{name: "still claiming", change: func(g *app.DeviceGrant) { g.State = app.DeviceGrantClaiming }, want: domain.ErrNotFound},
		{name: "different provider subject", change: func(g *app.DeviceGrant) { g.Subject = uuid.New() }, want: domain.ErrNotFound},
		{name: "different requester", change: func(g *app.DeviceGrant) { g.RequesterID = uuid.New() }, want: domain.ErrNotFound},
		{name: "different device", change: func(g *app.DeviceGrant) { g.DeviceID = "other" }, want: domain.ErrNotFound},
		{name: "missing grant", readErr: domain.ErrNotFound, want: domain.ErrNotFound},
		{name: "provider did not revoke", listed: true, want: domain.ErrUnavailable, calls: []string{"delete", "confirm"}},
		{name: "durable confirmation failed", markErr: unavailable, want: unavailable, calls: []string{"delete", "confirm", "commit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := grant
			if tc.change != nil {
				tc.change(&selected)
			}
			probe := &matrixGrantProbe{deviceRevocationProbe: deviceRevocationProbe{
				grant: selected, listed: tc.listed, markErr: tc.markErr,
			}, readErr: tc.readErr}
			provider := &app.OIDCProvider{Hydra: probe, Devices: probe}
			require.ErrorIs(t, provider.RevokeOwnedMatrixDevice(ctx, grant.DeviceID), tc.want)
			require.Equal(t, tc.calls, probe.calls)
		})
	}
}
