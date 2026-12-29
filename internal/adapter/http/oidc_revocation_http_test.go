package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/alkem-io/server-go/internal/adapter/matrixclient"
	"github.com/alkem-io/server-go/internal/app"
)

type failedIssuerGrantMark struct{ app.DeviceGrantWriter }

func (failedIssuerGrantMark) MarkDeviceGrantRevoked(context.Context, app.DeviceGrant) error {
	return errors.New("native commit failed after issuer success")
}

// deadlineHydra records, per lookup and key removal, whether the call's context carries a deadline.
type deadlineHydra struct {
	app.HydraAdmin
	deadlines []bool
}

func (d *deadlineHydra) Introspect(ctx context.Context, token string) (*app.HydraIntrospection, error) {
	_, set := ctx.Deadline()
	d.deadlines = append(d.deadlines, set)
	return d.HydraAdmin.Introspect(ctx, token)
}

func (d *deadlineHydra) DeleteConsentSession(ctx context.Context, consentRequestID uuid.UUID) error {
	_, set := ctx.Deadline()
	d.deadlines = append(d.deadlines, set)
	return d.HydraAdmin.DeleteConsentSession(ctx, consentRequestID)
}

func TestIssuerDeviceRevocationRetriesTheExactFamilyOverHTTP(t *testing.T) {
	h := newOIDCHarness(t)
	ctx := h.deviceContext(t.Context())
	subject, _ := h.user("matrix-revoke@example.test")
	actor, err := h.identity.Linked(ctx, subject)
	require.NoError(t, err)
	devices := h.svc.Devices
	mint := func(device, access, refresh string) app.DeviceGrant {
		t.Helper()
		family := uuid.New()
		grant := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: "element-web", ConsentRequestID: family},
			RequesterID: actor, EffectiveID: actor, Subject: subject, DeviceID: device, State: app.DeviceGrantLive}
		_, err := devices.ClaimDeviceGrant(ctx, grant)
		require.NoError(t, err)
		require.NoError(t, devices.PromoteDeviceGrant(ctx, grant))
		for token, use := range map[string]string{access: "access_token", refresh: "refresh_token"} {
			h.hydra.tokens[token] = map[string]any{"active": true, "sub": subject.String(), "client_id": "element-web",
				"token_use": use, "scope": apiScope + " " + devPrefix + device + " offline_access",
				"ext": map[string]string{app.ClaimConsentRequestID: family.String()}}
		}
		h.hydra.family(subject, family, access, refresh)
		return grant
	}
	doomed := mint("TARGET", "target-access", "target-refresh")
	survivor := mint("SURVIVOR", "survivor-access", "survivor-refresh")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("X-Example-Issuer", "forwarded")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	r := chi.NewRouter()
	require.NoError(t, MountIssuerRevocation(r, upstream.URL, "https://issuer.example/hydra/", matrixclient.BearerBoundary(), h.svc, h.store, zap.NewNop()))
	call := func(client, token string) *httptest.ResponseRecorder {
		t.Helper()
		form := url.Values{"client_id": {client}, "token": {token}}
		req := httptest.NewRequest(http.MethodPost, issuerRevocationPath, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://element.example")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	require.Equal(t, "forwarded", call("other-client", "target-refresh").Header().Get("X-Example-Issuer"))
	require.Empty(t, h.hydra.deleted)

	h.svc.Devices = failedIssuerGrantMark{devices}
	require.Equal(t, http.StatusServiceUnavailable, call("element-web", "target-refresh").Code)
	require.Contains(t, h.hydra.deleted, strings.ReplaceAll(doomed.ConsentRequestID.String(), "-", ""))
	require.NotContains(t, h.hydra.deleted, strings.ReplaceAll(survivor.ConsentRequestID.String(), "-", ""))
	require.Equal(t, "forwarded", call("element-web", "target-access").Header().Get("X-Example-Issuer"))
	bound, err := devices.DeviceGrant(ctx, actor, doomed.DeviceID)
	require.NoError(t, err)
	require.Equal(t, app.DeviceGrantLive, bound.State)

	var command app.OutboxMessage
	command.Kind = app.MatrixRevocationKind
	require.NoError(t, h.pool.QueryRow(ctx, `SELECT aggregate_id,payload FROM outbox WHERE kind=$1`, command.Kind).Scan(&command.AggregateID, &command.Payload))
	require.NotContains(t, string(command.Payload), "target-refresh")
	require.NotContains(t, string(command.Payload), "target-access")
	h.svc.Devices = devices
	require.NoError(t, h.svc.Handle(ctx, command))
	require.NoError(t, h.svc.Handle(ctx, command))
	bound, err = devices.DeviceGrant(ctx, actor, doomed.DeviceID)
	require.NoError(t, err)
	require.Equal(t, app.DeviceGrantRevoked, bound.State)
	active, err := h.svc.Authenticate(ctx, "survivor-access")
	require.NoError(t, err)
	require.Equal(t, survivor.ConsentRequestID, active.ConsentRequestID)
	// A revocation completed here answers the browser itself, with the supplied cross-origin boundary. The route sets
	// no deadline of its own: every Hydra call runs on the caller's context, however long Hydra takes.
	probe := &deadlineHydra{HydraAdmin: h.svc.Hydra}
	h.svc.Hydra = probe
	completed := call("element-web", "survivor-refresh")
	require.NotEmpty(t, probe.deadlines)
	require.NotContains(t, probe.deadlines, true, "no Hydra call of the revocation carries a deadline")
	require.Equal(t, http.StatusOK, completed.Code)
	require.Equal(t, "*", completed.Header().Get("Access-Control-Allow-Origin"))
	require.Empty(t, completed.Header().Get("X-Example-Issuer"), "answered here, not forwarded")
}
