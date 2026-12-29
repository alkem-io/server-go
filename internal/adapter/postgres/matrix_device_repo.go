package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
)

// DeviceGrants reads and writes core/matrix_device rows under their declared lifecycle guard.
func (s *Store) DeviceGrants() *DeviceGrantRepo { return &DeviceGrantRepo{s: s} }

type DeviceGrantRepo struct{ s *Store }

type matrixDeviceValue struct {
	Requester        uuid.UUID            `json:"requester"`
	ProviderSubject  uuid.UUID            `json:"provider_subject"`
	ConsentRequestID uuid.UUID            `json:"consent_request_id"`
	ClientID         string               `json:"client_id"`
	State            app.DeviceGrantState `json:"state"`
	BoundAt          time.Time            `json:"bound_at"`
}

func (r *DeviceGrantRepo) DeviceGrant(ctx context.Context, effectiveID uuid.UUID, deviceID string) (*app.DeviceGrant, error) {
	raw, err := readValue(ctx, r.s, func(ctx context.Context, bound *BoundStore) ([]byte, error) {
		return bound.q.MatrixDeviceGrant(ctx, sqlc.MatrixDeviceGrantParams{EffectiveID: effectiveID, DeviceID: deviceID})
	})
	if err != nil {
		return nil, fmt.Errorf("device grant %s: %w", deviceID, mapErr(err))
	}
	return decodeDeviceGrant(effectiveID, deviceID, raw)
}

func (r *DeviceGrantRepo) ClaimingDeviceGrants(ctx context.Context, subject uuid.UUID, clientID string) ([]app.DeviceGrant, error) {
	rows, err := unboundQueries(r.s.source).ClaimingMatrixDeviceGrants(ctx, sqlc.ClaimingMatrixDeviceGrantsParams{ProviderSubject: subject, ClientID: clientID})
	if err != nil {
		return nil, fmt.Errorf("claiming device grants: %w", mapErr(err))
	}
	grants := make([]app.DeviceGrant, 0, len(rows))
	for _, row := range rows {
		grant, err := decodeDeviceGrant(row.EntityID, row.StateKey, row.Value)
		if err != nil {
			return nil, err
		}
		grants = append(grants, *grant)
	}
	return grants, nil
}

func decodeDeviceGrant(effectiveID uuid.UUID, deviceID string, raw []byte) (*app.DeviceGrant, error) {
	var v matrixDeviceValue
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("device grant %s: %w", deviceID, err)
	}
	return &app.DeviceGrant{DeviceGrantRef: app.DeviceGrantRef{ClientID: v.ClientID, ConsentRequestID: v.ConsentRequestID},
		RequesterID: v.Requester, EffectiveID: effectiveID, Subject: v.ProviderSubject, DeviceID: deviceID, State: v.State}, nil
}

// ClaimDeviceGrant records the device's family as claiming before the provider accepts it and returns the row's
// state; the same family claimed again returns its current state, another family is domain.ErrConflict.
func (r *DeviceGrantRepo) ClaimDeviceGrant(ctx context.Context, g app.DeviceGrant) (app.DeviceGrantState, error) {
	raw, err := json.Marshal(matrixDeviceValue{Requester: g.RequesterID, ProviderSubject: g.Subject, ConsentRequestID: g.ConsentRequestID,
		ClientID: g.ClientID, State: app.DeviceGrantClaiming, BoundAt: time.Now().UTC()})
	if err != nil {
		return "", err
	}
	var state string
	err = r.s.WithTx(ctx, func(ctx context.Context, rawTx app.Transaction) error {
		var err error
		state, err = rawTx.(*transaction).q.ClaimMatrixDeviceGrant(ctx, sqlc.ClaimMatrixDeviceGrantParams{EffectiveID: g.EffectiveID, DeviceID: g.DeviceID, Value: raw})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("claim device %s: bound to another grant family: %w", g.DeviceID, domain.ErrConflict)
	} else if err != nil {
		return "", fmt.Errorf("claim device %s: %w", g.DeviceID, mapErr(err))
	}
	return app.DeviceGrantState(state), nil
}

// PromoteDeviceGrant marks the exact family live once the provider accepted it.
func (r *DeviceGrantRepo) PromoteDeviceGrant(ctx context.Context, g app.DeviceGrant) error {
	return r.s.WithTx(ctx, func(ctx context.Context, rawTx app.Transaction) error {
		return setDeviceGrantState(ctx, rawTx.(*transaction).q, g, app.DeviceGrantLive)
	})
}

// MarkDeviceGrantRevoked commits the confirmed revocation and removes its public key in one transaction.
func (r *DeviceGrantRepo) MarkDeviceGrantRevoked(ctx context.Context, g app.DeviceGrant) error {
	return mapErr(r.s.source.PlatformWrite(ctx, r.s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		q := r.s.BindView(view).q
		if err := setDeviceGrantState(ctx, q, g, app.DeviceGrantRevoked); err != nil {
			return err
		}
		return q.DeleteNativeMatrixDevicePublicKey(ctx, sqlc.DeleteNativeMatrixDevicePublicKeyParams{Actor: g.EffectiveID, Device: g.DeviceID})
	}))
}

// deviceGrantTransition sets a stored grant's state when it is the given family and not already in that state.
func deviceGrantTransition(grant map[string]json.RawMessage, family app.DeviceGrantRef, state app.DeviceGrantState) (bool, error) {
	var consent *uuid.UUID
	var client, current *string
	for key, into := range map[string]any{"consent_request_id": &consent, "client_id": &client, "state": &current} {
		if raw, ok := grant[key]; ok {
			if err := json.Unmarshal(raw, into); err != nil {
				return false, err
			}
		}
	}
	if consent == nil || *consent != family.ConsentRequestID || client == nil || *client != family.ClientID ||
		(current != nil && *current == string(state)) {
		return false, nil
	}
	var err error
	grant["state"], err = json.Marshal(string(state))
	return true, err
}

func setDeviceGrantState(ctx context.Context, q *sqlc.Queries, g app.DeviceGrant, state app.DeviceGrantState) error {
	// Only a transition of this grant family is written, over the value it was decided on, so concurrent retries cannot
	// both append an audit.
	changed, err := rewriteStoredJSONRow(ctx, func(ctx context.Context) ([]byte, error) {
		return q.MatrixDeviceGrant(ctx, sqlc.MatrixDeviceGrantParams{EffectiveID: g.EffectiveID, DeviceID: g.DeviceID})
	}, func(grant map[string]json.RawMessage) (bool, error) {
		return deviceGrantTransition(grant, g.DeviceGrantRef, state)
	},
		func(ctx context.Context, observed, next []byte) (int64, error) {
			return q.SetMatrixDeviceGrantState(ctx, sqlc.SetMatrixDeviceGrantStateParams{Value: next, EffectiveID: g.EffectiveID,
				DeviceID: g.DeviceID, Observed: observed})
		})
	if err != nil {
		return fmt.Errorf("device %s %s: %w", g.DeviceID, state, mapErr(err))
	}
	if !changed {
		raw, err := q.MatrixDeviceGrant(ctx, sqlc.MatrixDeviceGrantParams{EffectiveID: g.EffectiveID, DeviceID: g.DeviceID})
		if err == nil {
			grant, err := decodeDeviceGrant(g.EffectiveID, g.DeviceID, raw)
			if err != nil {
				return err
			}
			if grant.DeviceGrantRef == g.DeviceGrantRef && grant.State == state {
				return nil
			}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("device %s %s: %w", g.DeviceID, state, mapErr(err))
		}
		return fmt.Errorf("device %s %s: no row of this grant family: %w", g.DeviceID, state, domain.ErrConflict)
	}
	// Legacy matrix.session.service.ts:74-90 at 51eb908.
	outcome := audit.Outcome("key_minted")
	if state == app.DeviceGrantRevoked {
		outcome = "key_revoked"
	}
	payload, err := json.Marshal(map[string]string{"device_id": g.DeviceID})
	if err != nil {
		return err
	}
	requester := app.ActorFrom(ctx).Requester
	if requester == uuid.Nil {
		requester = g.RequesterID // Reconciliation can revoke a stale claim before binding an actor.
	}
	return appendAudit(ctx, q, &audit.Write{Category: "matrix_session", Action: "device_grant", SubjectID: &g.EffectiveID,
		InitiatorRole: audit.InitiatorSelf, Outcome: outcome, Payload: payload},
		app.ActingIdentity{Requester: requester, Effective: g.EffectiveID})
}
