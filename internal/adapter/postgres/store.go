// Package postgres implements the domain repository ports on PostgreSQL via
// pgx/v5 + sqlc. Generated code lives in the sqlc subpackage and never
// leaks outside this package.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"

	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/config"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/credential"
	"github.com/alkem-io/server-go/internal/domain/entity"
	"github.com/alkem-io/server-go/internal/domain/profile"
	"github.com/alkem-io/server-go/internal/kind"
)

// Store wires one pgx pool to all repository implementations.
type Store struct {
	fileOrigin          string
	deployment          config.CorePolicy
	source              *pgscope.Source
	view                *pgscope.View
	offerSweepAt        *atomic.Pointer[time.Time]
	accessChanges       map[accessChange]struct{}
	registry            RegistryData
	producerKinds       map[string]struct{} // set at startup from registry; nil = all kinds rejected
	schemas             *kind.Schemas       // set at startup from registry; nil = every schema validation fails closed
	meta                *metaCatalog        // set at startup from registry (ReadMeta's definitions); nil = every meta read fails closed
	transactionBound    time.Duration
	nativeRosterHolders NativeRosterHolders
	syncSlots           chan struct{} // the sync reads holding a connection (MATRIX_SYNC_DB_SLOTS); nil bounds none
	matrixCalls         bool
	live                app.LiveEvents
}

func NewStore(source *pgscope.Source, deployment config.CorePolicy) *Store {
	return &Store{source: source, transactionBound: source.TransactionBound(), deployment: deployment, offerSweepAt: new(atomic.Pointer[time.Time])}
}

func (s *Store) SetFileOrigin(origin string) { s.fileOrigin = origin }
func (s *Store) FileOrigin() string          { return s.fileOrigin }

func (s *Store) Entities() entity.Repository        { return &entityRepo{s} }
func (s *Store) Profiles() profile.Repository       { return &profileRepo{s} }
func (s *Store) Credentials() credential.Repository { return &credentialRepo{s} }
func (s *Store) Audit() audit.Repository            { return &auditRepo{s} }

// Actors returns the actor-profile write repository; it satisfies
// app.ActorRepository (structural, wired in cmd/core).
func (s *Store) Actors() *actorRepo { return &actorRepo{s: s} }

// endedByTimeout reports that the intent deadline or the server's transaction_timeout (SQLSTATE 25P04) ended the unit of
// work: nothing it wrote is admitted.
func endedByTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &pgErr) && pgErr.Code == "25P04")
}

// mapErr translates driver errors into domain sentinels.
func mapErr(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %w", domain.ErrNotFound, err)
	}
	if endedByTimeout(err) {
		return fmt.Errorf("%w: %w", domain.ErrUnavailable, err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "AKZ01":
			return fmt.Errorf("unbound SQL viewer identity: %w", err)
		case "AKV04", "AKV05", "AKV06", "AKV07", "AKV08":
			return fmt.Errorf("SQL model invariant violated: %w", err)
		case "AKL01", "AKX06", "AKE06":
			return fmt.Errorf("%w: %w", domain.ErrForbidden, err)
		case "22003", "22021", "22P05", "23502", "23514": // out of range, unstorable character (a NUL), not_null, check
			return fmt.Errorf("%w: %w", domain.ErrInvalid, err)
		case "23505": // unique_violation
			return fmt.Errorf("%w: %w", domain.ErrConflict, err)
		case "23503", "AKN01":
			switch pgErr.ConstraintName {
			case "entity_fact_machine_state_fkey", "membership_request_machine_state_fkey":
				return fmt.Errorf("%w: %w", domain.ErrInvalid, err)
			}
			return fmt.Errorf("%w: %w", domain.ErrNotFound, err)
		// Standard 15 guard/factory SQLSTATEs (migrations 0050/0051).
		case "AKN03", "AKB02", "AKB03", "AKH01", "AKH02", "AKH04", "AKC01", "AKC02", "AKS01", "AKS02", // guard rejections
			"AKL02", "AKM01", "AKM02", "AKM03":
			return fmt.Errorf("%w: %w", domain.ErrInvalid, err)
		case "AKL03":
			return fmt.Errorf("%w: %w", domain.ErrEntitlement, err)
		}
		if strings.HasPrefix(pgErr.Code, "AK") {
			return fmt.Errorf("%w: %w", domain.ErrInvalid, err)
		}
	}
	return err
}
