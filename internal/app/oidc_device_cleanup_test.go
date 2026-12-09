package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/alkem-io/server-go/internal/app"
)

type deviceRevocationProbe struct {
	app.HydraAdmin
	app.DeviceGrantWriter
	grant   app.DeviceGrant
	marked  app.DeviceGrant
	listed  bool
	markErr error
	calls   []string
}

func (p *deviceRevocationProbe) DeleteConsentSession(context.Context, uuid.UUID) error {
	p.calls = append(p.calls, "delete")
	return nil
}

func (p *deviceRevocationProbe) ConsentSessions(context.Context, uuid.UUID) ([]uuid.UUID, error) {
	p.calls = append(p.calls, "confirm")
	if p.listed {
		return []uuid.UUID{p.grant.ConsentRequestID}, nil
	}
	return nil, nil
}

func (p *deviceRevocationProbe) MarkDeviceGrantRevoked(_ context.Context, grant app.DeviceGrant) error {
	p.calls = append(p.calls, "commit")
	p.marked = grant
	return p.markErr
}

func TestDeviceRevocationRequiresProviderConfirmationAndDurableCommit(t *testing.T) {
	fault := errors.New("grant store unavailable")
	for _, tc := range []struct {
		name      string
		listed    bool
		markErr   error
		confirmed bool
		calls     []string
	}{
		{"confirmed", false, nil, true, []string{"delete", "confirm", "commit"}},
		{"unconfirmed", true, nil, false, []string{"delete", "confirm"}},
		{"failed commit", false, fault, false, []string{"delete", "confirm", "commit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: "element", ConsentRequestID: uuid.New()},
				RequesterID: uuid.New(), EffectiveID: uuid.New(), Subject: uuid.New(), DeviceID: "device"}
			probe := &deviceRevocationProbe{grant: grant, listed: tc.listed, markErr: tc.markErr}
			provider := &app.OIDCProvider{Hydra: probe, Devices: probe}
			confirmed, err := provider.RevokeDeviceGrant(t.Context(), grant, "")
			require.ErrorIs(t, err, tc.markErr)
			require.Equal(t, tc.confirmed, confirmed)
			require.Equal(t, tc.calls, probe.calls)
			if tc.listed {
				require.Zero(t, probe.marked)
			} else {
				require.Equal(t, grant, probe.marked)
			}
		})
	}
}
