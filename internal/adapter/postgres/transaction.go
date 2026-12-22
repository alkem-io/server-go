package postgres

import (
	"context"
	"errors"
	"fmt"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/kind"
	"github.com/alkem-io/server-go/internal/logging"
	"github.com/alkem-io/server-go/internal/reporting"
)

type transaction struct{ *BoundStore }

// SetRegistry installs the verified startup declarations before serving requests.
func (s *Store) SetRegistry(registry RegistryData) {
	s.registry = registry
	s.producerKinds = make(map[string]struct{}, len(registry.ProducerKinds))
	for _, name := range registry.ProducerKinds {
		s.producerKinds[name] = struct{}{}
	}

	s.schemas = registry.Schemas
	s.meta = registry.meta
}

// BoundStore carries query access only for an existing transaction.
type BoundStore struct {
	*Store
	db             *pgscope.View
	q              *sqlc.Queries
	sourceRead     map[uuid.UUID]bool
	textFileCopies map[textFileCopyKey]uuid.UUID
	subspaceAdmins adminChanges // the creators of the subspaces a creation wrote: their inviter credentials follow once, at its end
}

func (s *Store) BindView(view *pgscope.View) *BoundStore {
	scoped := *s
	scoped.view = view
	return &BoundStore{Store: &scoped, db: view, q: sqlc.New(view)}
}

func (s *Store) WithTx(ctx context.Context, fn func(context.Context, app.Transaction) error) error {
	for attempt := 0; attempt < 2; attempt++ {
		err := s.inTx(ctx, s.source, func(ctx context.Context, view *pgscope.View) error {
			return s.BindView(view).writeAccessChanges(ctx, func(ctx context.Context, scoped *BoundStore) error {
				return fn(ctx, &transaction{BoundStore: scoped})
			})
		})
		var pgErr *pgconn.PgError
		if attempt == 0 && errors.As(err, &pgErr) && pgErr.Code == "40P01" {
			continue
		}
		if err != nil {
			return fmt.Errorf("transaction: %w", mapErr(err))
		}
		return nil
	}
	return nil
}

func (t *transaction) Exec(ctx context.Context, query string, args ...any) error {
	_, err := t.db.Exec(ctx, query, args...)
	return mapErr(err)
}

func (t *transaction) Enqueue(ctx context.Context, events []kind.OutboxEvent) error {
	return t.enqueue(ctx, events, nil, nil)
}

func (t *transaction) enqueue(ctx context.Context, events []kind.OutboxEvent, authoring *bool, observed *reporting.Snapshot) error {
	if len(events) == 0 {
		return nil
	}
	subjects := make([]uuid.UUID, len(events))
	payloads := make([][]byte, len(events))
	kinds := make([]string, len(events))
	for i, event := range events {
		if _, declared := t.producerKinds[event.Kind]; !declared {
			return fmt.Errorf("enqueue %s: %w", event.Kind, domain.ErrKindUnbound)
		}
		subjects[i], payloads[i], kinds[i] = event.AggregateID, event.Payload, event.Kind
	}
	// One observation query stamps the entire batch in this transaction before admission.
	stamped, err := t.q.StampOutboxAuthoring(ctx, sqlc.StampOutboxAuthoringParams{Subjects: subjects, Payloads: payloads, Kinds: kinds, Authoring: authoring})
	if err != nil {
		return fmt.Errorf("outbox event facts: %w", mapErr(err))
	}
	if err := t.freezeReporting(ctx, events, stamped, observed); err != nil {
		return fmt.Errorf("freeze reporting operands: %w", err)
	}
	if err := t.q.InsertOutbox(ctx, sqlc.InsertOutboxParams{
		Kinds: kinds, Subjects: subjects, Payloads: stamped, CorrelationID: logging.CorrelationID(ctx),
		TraceParent: logging.TraceParent(ctx),
	}); err != nil {
		return fmt.Errorf("enqueue outbox: %w", mapErr(err))
	}
	return nil
}
