package kratoscapture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/identity"
	"github.com/alkem-io/server-go/internal/logging"
)

type Source struct {
	pool     *pgxpool.Pool
	listener *pgx.Conn
	shape    identity.CaptureShape
	outbox   string
	state    string
}

func Open(ctx context.Context, dsn string) (*Source, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("capture database URL is required")
	}
	var shape identity.CaptureShape
	if err := json.Unmarshal([]byte(identity.KratosCaptureShapeJSON()), &shape); err != nil {
		return nil, fmt.Errorf("capture declaration: %w", err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("capture pool: %w", err)
	}
	s := &Source{pool: pool, shape: shape, outbox: pgx.Identifier{shape.Schema, shape.Outbox.Table}.Sanitize(), state: pgx.Identifier{shape.Schema, shape.State.Table}.Sanitize()}
	if err := s.Wait(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	if _, err = s.Check(ctx); err != nil {
		return nil, errors.Join(err, s.Close(context.WithoutCancel(ctx)))
	}
	return s, nil
}

func (s *Source) Close(ctx context.Context) error {
	err := s.listener.Close(ctx)
	s.pool.Close()
	return err
}

func (s *Source) Check(ctx context.Context) (time.Time, error) {
	var mismatch string
	if err := s.pool.QueryRow(ctx, verifySQL, functionBody, identity.KratosCaptureShapeJSON()).Scan(&mismatch); err != nil {
		return time.Time{}, logging.Diagnostic("inspect capture presence").Wrap(err)
	}
	if mismatch != "" {
		return time.Time{}, logging.Diagnostic("capture is missing or mismatched").Wrap(errors.New(mismatch))
	}
	var installed time.Time
	var version string
	if err := s.pool.QueryRow(ctx, `SELECT value::timestamptz,(SELECT value FROM `+s.state+` WHERE key='shape') FROM `+s.state+` WHERE key='installed_at' AND isfinite(value::timestamptz)`).Scan(&installed, &version); err != nil {
		return time.Time{}, logging.Diagnostic("inspect capture state").Wrap(err)
	}
	if version != s.shape.Version {
		return time.Time{}, logging.Diagnostic("capture shape version is mismatched")
	}
	return installed, nil
}

func (s *Source) Next(ctx context.Context) (*app.IdentityCaptureHint, error) {
	query := `WITH hint AS (
		SELECT id,identity_id,source,op,changed_at FROM ` + s.outbox + ` ORDER BY id LIMIT 1
	)
	SELECT hint.id,hint.identity_id,hint.source,hint.op,hint.changed_at,batch.ids,batch.identity_deleted
	FROM hint CROSS JOIN LATERAL (
		SELECT array_agg(id) AS ids,bool_or(source='identities' AND op='DELETE') AS identity_deleted
		FROM ` + s.outbox + ` WHERE identity_id=hint.identity_id
	) batch`
	var hint app.IdentityCaptureHint
	err := s.pool.QueryRow(ctx, query).Scan(&hint.ID, &hint.IdentityID, &hint.Source, &hint.Op, &hint.ChangedAt,
		&hint.BatchIDs, &hint.IdentityDeleted)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read capture hint: %w", err)
	}
	hint.SecondFactors, err = s.secondFactorTransitions(ctx, hint.IdentityID, hint.BatchIDs)
	if err != nil {
		return nil, fmt.Errorf("read capture second factors: %w", err)
	}
	return &hint, nil
}

// secondFactorTransitions groups the batch's second-factor credential notices by the Kratos transaction that wrote them:
// Kratos replaces a changed credential row (a delete and an insert), so a transaction's rows hold its before and after.
func (s *Source) secondFactorTransitions(ctx context.Context, id uuid.UUID, batch []int64) ([]app.SecondFactorTransition, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,tx::text,changed_at,credential_type,old_created_at,new_created_at,old_keys,new_keys
		FROM `+s.outbox+` WHERE identity_id=$1 AND id=ANY($2) AND credential_type=ANY($3) ORDER BY id`, id, batch,
		[]string{string(identity.SecondFactorTOTP), string(identity.SecondFactorWebAuthn), string(identity.SecondFactorRecovery)})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stamps := func(kind identity.SecondFactorCredential, created *time.Time, keys []identity.WebAuthnKey) []string {
		var at []time.Time
		switch {
		case kind == identity.SecondFactorWebAuthn:
			at = identity.WebAuthnSecondFactors(keys)
		case created != nil:
			at = []time.Time{*created}
		}
		out := make([]string, 0, len(at))
		for _, t := range at {
			out = append(out, string(kind)+":"+t.UTC().Format(time.RFC3339Nano)) // a replaced factor reads as changed
		}
		return out
	}
	var transitions []app.SecondFactorTransition
	index := map[string]int{}
	for rows.Next() {
		var row struct {
			id                     int64
			tx, kind               string
			changedAt              time.Time
			oldCreated, newCreated *time.Time
			oldKeys, newKeys       []identity.WebAuthnKey
		}
		if err := rows.Scan(&row.id, &row.tx, &row.changedAt, &row.kind, &row.oldCreated, &row.newCreated, &row.oldKeys, &row.newKeys); err != nil {
			return nil, err
		}
		i, seen := index[row.tx]
		if !seen {
			i, index[row.tx] = len(transitions), len(transitions)
			transitions = append(transitions, app.SecondFactorTransition{Before: []string{}, After: []string{}})
		}
		t, kind := &transitions[i], identity.SecondFactorCredential(row.kind)
		t.Before = append(t.Before, stamps(kind, row.oldCreated, row.oldKeys)...)
		t.After = append(t.After, stamps(kind, row.newCreated, row.newKeys)...)
		t.At, t.Last = row.changedAt, row.id
	}
	for i := range transitions {
		slices.Sort(transitions[i].Before)
		slices.Sort(transitions[i].After)
	}
	return transitions, rows.Err()
}

func (s *Source) Ack(ctx context.Context, identityID uuid.UUID, ids []int64) (int64, error) {
	if identityID == uuid.Nil || len(ids) == 0 {
		return 0, domain.ErrInvalid
	}
	result, err := s.pool.Exec(ctx, `DELETE FROM `+s.outbox+` WHERE identity_id=$1 AND id=ANY($2)`, identityID, ids)
	if err != nil {
		return 0, fmt.Errorf("ack capture hints: %w", err)
	}
	return result.RowsAffected(), nil
}

// Wait establishes the subscription on its first call and after a disconnect, then returns so the caller re-reads durable hints.
func (s *Source) Wait(ctx context.Context) error {
	if s.listener != nil && !s.listener.IsClosed() {
		_, err := s.listener.WaitForNotification(ctx)
		return err
	}
	listener, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig.Copy())
	if err != nil {
		return fmt.Errorf("capture listener: %w", err)
	}
	if _, err := listener.Exec(ctx, "LISTEN "+pgx.Identifier{s.shape.NotificationChannel}.Sanitize()); err != nil {
		return errors.Join(fmt.Errorf("capture subscribe: %w", err), listener.Close(ctx))
	}
	s.listener = listener
	return nil
}
