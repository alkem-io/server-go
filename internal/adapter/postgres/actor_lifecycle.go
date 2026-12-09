package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	pgscope "github.com/alkem-io/server-go/internal/adapter/postgres/scope"
	"github.com/alkem-io/server-go/internal/adapter/postgres/sqlc"
	"github.com/alkem-io/server-go/internal/app"
	"github.com/alkem-io/server-go/internal/domain"
	"github.com/alkem-io/server-go/internal/domain/audit"
	"github.com/alkem-io/server-go/internal/domain/entity"
)

func (s *Store) WithActorLifecycle(ctx context.Context, work func(context.Context, app.ActorLifecycleTx) error) error {
	return mapErr(s.inTx(ctx, s.source, func(ctx context.Context, view *pgscope.View) error {
		return work(ctx, &transaction{BoundStore: s.BindView(view)})
	}))
}

func (t *transaction) LifecycleState(ctx context.Context, id uuid.UUID, mode app.ParkMode) (app.ActorLifecycleState, error) {
	state, err := t.q.ReadActorLifecycleState(ctx, sqlc.ReadActorLifecycleStateParams{Actor: id, Mode: string(mode)})
	return app.ActorLifecycleState{
		From: app.AuthorizationEntityType(state.ParkedFrom), Mode: app.ParkMode(state.Mode), AllowsMode: state.AllowsMode,
	}, mapErr(err)
}

func (t *transaction) ParkingBlockers(ctx context.Context, id uuid.UUID, platformAdmin bool) (app.DeleteBlockerRows, error) {
	return t.readDeleteBlockers(ctx, sqlc.DeletePreflightRowsParams{Node: id, PlatformParkingAdmin: platformAdmin})
}

func (t *transaction) CanRestoreActor(ctx context.Context) (bool, error) {
	return t.Credentials().HasPrivilege(ctx, app.VerdictActor(ctx), entity.PlatformID, "PLATFORM_USERS_ADMIN")
}

func (t *transaction) ParkActor(ctx context.Context, id uuid.UUID, state app.ActorLifecycleState, mode app.ParkMode, contributor uuid.UUID, reason *string) (*uuid.UUID, error) {
	external, err := t.lifecycleIdentity(ctx, id)
	if err != nil {
		return nil, err
	}
	var address string
	if mode == app.ParkScrub {
		address, err = t.q.ReadScrubbedActorAddress(ctx, id)
		if err != nil {
			return nil, err
		}
	}
	if state.Mode == app.ParkKept {
		rows, err := t.q.ScrubKeptActor(ctx, sqlc.ScrubKeptActorParams{Actor: id, ParkedBy: contributor})
		if err := lifecycleRowChanged(rows, err); err != nil {
			return nil, err
		}
	} else if err := t.parkLiveActor(ctx, id, state.From, mode, contributor, reason); err != nil {
		return nil, err
	}
	if err := t.q.RevokeParkedActorSessions(ctx, id); err != nil {
		return nil, err
	}
	if mode == app.ParkScrub {
		if err := t.q.RetireScrubbedIdentity(ctx, id); err != nil {
			return nil, err
		}
		if err := t.scrubParkedActor(ctx, id, address); err != nil {
			return nil, err
		}
	}
	return external, nil
}

func (t *transaction) parkLiveActor(ctx context.Context, id uuid.UUID, from app.AuthorizationEntityType, mode app.ParkMode, contributor uuid.UUID, reason *string) error {
	source, err := t.q.ReadActorLifecycleSource(ctx, id)
	if err != nil {
		return err
	}
	if source.SpecializationTable == nil {
		return domain.ErrInvalid
	}
	table := pgx.Identifier{*source.SpecializationTable}.Sanitize()
	parked := sqlc.InsertParkedActorParams{Actor: id, ParkedFrom: sqlc.AuthzEntityType(from),
		Mode: string(mode), ParkedBy: contributor, Reason: reason, Retained: []byte("{}")}
	if mode == app.ParkKept {
		parked.Retained, err = t.parkingSnapshot(ctx, table, id, source.Handle)
		if err != nil {
			return err
		}
		if err := t.validateParkingSnapshot(from, parked.Retained); err != nil {
			return err
		}
		parked.VerifiedBy = source.VerifiedBy
	}
	if err := t.q.DropPreParkingRows(ctx, id); err != nil {
		return err
	}
	if err := t.q.InsertParkedActor(ctx, parked); err != nil {
		return err
	}
	rows, err := t.q.FlipActorToParked(ctx, sqlc.FlipActorToParkedParams{Actor: id, SourceKind: parked.ParkedFrom})
	if err := lifecycleRowChanged(rows, err); err != nil {
		return err
	}
	if err := t.q.DropParkedActorRows(ctx, id); err != nil {
		return err
	}
	if err := t.retireParkingState(ctx, id); err != nil {
		return err
	}
	_, err = t.db.Exec(ctx, "DELETE FROM "+table+" WHERE id=$1", id) // #nosec G202 -- quoted identifier from the type declaration.
	return err
}

// Retain declared terminal state for Matrix families so restoring the actor does not revive devices.
func (t *transaction) retireParkingState(ctx context.Context, id uuid.UUID) error {
	rows, err := t.q.ReadRetainedParkingState(ctx, id)
	if err != nil {
		return err
	}
	for _, row := range rows {
		var value, patch map[string]json.RawMessage
		if err := json.Unmarshal(row.Value, &value); err != nil {
			return err
		}
		if err := json.Unmarshal(row.Patch, &patch); err != nil {
			return err
		}
		maps.Copy(value, patch)
		payload, err := json.Marshal(value)
		if err != nil {
			return err
		}
		affected, err := t.q.UpdateRetainedParkingState(ctx, sqlc.UpdateRetainedParkingStateParams{
			EntityID: row.EntityID, ActorID: row.ActorID, AttributeTypeID: row.AttributeTypeID,
			StateKey: row.StateKey, Value: payload, Previous: row.Value,
		})
		if err := lifecycleRowChanged(affected, err); err != nil {
			return err
		}
	}
	return nil
}

func (t *transaction) scrubParkedActor(ctx context.Context, id uuid.UUID, address string) error {
	for _, erase := range []func(context.Context, uuid.UUID) error{
		t.q.ScrubParkedActorProfile, t.q.ClearActorInvitationDetails,
		t.q.DropScrubbedActorPush, t.q.EraseActorProfileAttributes,
	} {
		if err := erase(ctx, id); err != nil {
			return err
		}
	}
	if address != "" {
		if err := t.q.DropAnonymousInvitationAddress(ctx, strings.ToLower(address)); err != nil {
			return err
		}
	}
	if err := t.scrubActorMessageBodies(ctx, id); err != nil {
		return err
	}
	if err := t.q.EraseActorProfileAttachments(ctx, id); err != nil {
		return err
	}
	refs, _ := json.Marshal([]uuid.UUID{id})
	if err := t.q.RemoveFrozenActorFacts(ctx, sqlc.RemoveFrozenActorFactsParams{Actor: id, Refs: refs}); err != nil {
		return err
	}
	return t.scrubActorAuditEntries(ctx, id)
}

func (t *transaction) scrubActorMessageBodies(ctx context.Context, id uuid.UUID) error {
	messages, err := t.q.ReadActorMessageBodies(ctx, id)
	if err != nil || len(messages) == 0 {
		return err
	}
	if err := t.q.PermitActorMessageScrub(ctx, id); err != nil {
		return err
	}
	for _, message := range messages {
		scrubbed, err := json.Marshal(struct {
			Refs json.RawMessage `json:"refs"`
		}{Refs: message.Refs})
		if err != nil {
			return err
		}
		count, err := t.q.ScrubActorMessageBody(ctx, sqlc.ScrubActorMessageBodyParams{
			ID: message.ID, Previous: message.Payload, Scrubbed: scrubbed,
		})
		if err := lifecycleRowChanged(count, err); err != nil {
			return err
		}
	}
	return nil
}

func (t *transaction) scrubActorAuditEntries(ctx context.Context, id uuid.UUID) error {
	entries, err := t.q.ReadActorScrubAuditEntries(ctx, id)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		var details map[string]json.RawMessage
		if err := json.Unmarshal(entry.Payload, &details); err != nil {
			return err
		}
		for _, key := range entry.PiiKeys {
			value, present := details[key]
			if !present {
				continue
			}
			delete(details, key)
			if key == "email" || strings.HasSuffix(key, "_email") {
				var address string
				if err := json.Unmarshal(value, &address); err != nil {
					return err
				}
				if address != "" {
					digest := sha256.Sum256([]byte(strings.ToLower(address)))
					details[key], _ = json.Marshal(hex.EncodeToString(digest[:]))
				}
			}
		}
		scrubbed, err := json.Marshal(details)
		if err != nil {
			return err
		}
		count, err := t.q.ScrubActorAuditEntry(ctx, sqlc.ScrubActorAuditEntryParams{
			ID: entry.ID, Previous: entry.Payload, Scrubbed: scrubbed,
		})
		if err := lifecycleRowChanged(count, err); err != nil {
			return err
		}
	}
	return nil
}

func (t *transaction) parkingSnapshot(ctx context.Context, table string, id uuid.UUID, handle *string) ([]byte, error) {
	rows, err := t.db.Query(ctx, "SELECT *, current_setting('TimeZone') AS snapshot_timezone FROM "+table+" WHERE id=$1", id) // #nosec G202 -- quoted identifier from the type declaration.
	if err != nil {
		return nil, err
	}
	values, err := pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (map[string]any, error) {
		values, err := row.Values()
		if err != nil {
			return nil, err
		}
		zone, err := time.LoadLocation(values[len(values)-1].(string))
		if err != nil {
			return nil, err
		}
		data := make(map[string]any, len(values))
		for i, column := range row.FieldDescriptions() {
			switch column.Name {
			case "id", "verified_by", "snapshot_timezone":
				continue
			}
			value := values[i]
			if stamp, ok := value.(time.Time); ok {
				if column.DataTypeOID == pgtype.TimestamptzOID {
					value = stamp.In(zone).Format("2006-01-02T15:04:05.999999-07:00")
				} else {
					value = stamp.Format("2006-01-02T15:04:05.999999")
				}
			}
			data[column.Name] = value
		}
		return data, nil
	})
	if err != nil {
		return nil, err
	}
	values["handle"] = handle
	return json.Marshal(values)
}

func (t *transaction) RestoreActor(ctx context.Context, id uuid.UUID, state app.ActorLifecycleState) (*uuid.UUID, error) {
	kind := sqlc.AuthzEntityType(state.From)
	snapshot, err := t.q.ReadActorRestoreSnapshot(ctx, sqlc.ReadActorRestoreSnapshotParams{Actor: id, ParkedFrom: kind})
	if err != nil {
		return nil, err
	}
	if snapshot.SpecializationTable == nil {
		return nil, domain.ErrInvalid
	}
	if err := t.validateParkingSnapshot(state.From, snapshot.Retained); err != nil {
		return nil, err
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(snapshot.Retained, &data); err != nil {
		return nil, err
	}
	var handle *string
	if err := json.Unmarshal(data["handle"], &handle); err != nil {
		return nil, err
	}
	data["id"], _ = json.Marshal(id)
	if snapshot.VerifiedBy != nil {
		data["verified_by"], _ = json.Marshal(snapshot.VerifiedBy)
	}
	payload, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	rows, err := t.q.FlipActorFromParked(ctx, sqlc.FlipActorFromParkedParams{Actor: id, ParkedFrom: kind, Handle: handle})
	if err := lifecycleRowChanged(rows, err); err != nil {
		return nil, err
	}
	table := pgx.Identifier{*snapshot.SpecializationTable}.Sanitize()
	_, err = t.db.Exec(ctx, "INSERT INTO "+table+" SELECT (jsonb_populate_record(NULL::"+table+", $1::jsonb)).*", payload) // #nosec G202 -- quoted identifier from the type declaration.
	if err != nil {
		return nil, err
	}
	if err := t.q.DeleteParkedActor(ctx, id); err != nil {
		return nil, err
	}
	return t.lifecycleIdentity(ctx, id)
}

func (t *transaction) validateParkingSnapshot(from app.AuthorizationEntityType, retained []byte) error {
	var data map[string]json.RawMessage
	if err := json.Unmarshal(retained, &data); err != nil {
		return err
	}
	// The snapshot guard compares the full specialization, including its type and machine columns.
	// The retained declaration describes the actor data and handle.
	for _, column := range []string{"entity_type", "machine", "status_machine", "verification_machine"} {
		delete(data, column)
	}
	payload, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return t.schemas.Validate("parking", string(from)+".retained", payload)
}

func (t *transaction) lifecycleIdentity(ctx context.Context, id uuid.UUID) (*uuid.UUID, error) {
	external, err := t.q.ReadActorLifecycleIdentity(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	identity, err := uuid.Parse(external)
	return &identity, err
}

func lifecycleRowChanged(count int64, err error) error {
	if err == nil && count != 1 {
		return domain.ErrConflict
	}
	return err
}

func (s *Store) IsCurrentLifecycleCommand(ctx context.Context, actor, auditID uuid.UUID) (bool, error) {
	return unboundQueries(s.source).CurrentActorLifecycleIntent(ctx, sqlc.CurrentActorLifecycleIntentParams{
		Actor: actor, AuditID: auditID,
	})
}

func (s *Store) CompleteLifecycleCommand(ctx context.Context, actor, intent, contributor uuid.UUID) error {
	return mapErr(s.source.PlatformWrite(ctx, s.transactionBound, func(ctx context.Context, view *pgscope.View) error {
		tx := s.BindView(view)
		entry, err := tx.q.AuditEntryByID(ctx, intent)
		if err != nil {
			return err
		}
		if entry.SubjectID == nil || *entry.SubjectID != actor || entry.Action != entry.Category {
			return domain.ErrInvalid
		}
		completed, err := tx.q.AuditHasOutcome(ctx, sqlc.AuditHasOutcomeParams{
			Category: entry.Category, Action: entry.Action, Correlation: intent, Outcome: string(audit.OutcomeCompleted),
		})
		if err != nil || completed {
			return err
		}
		return appendAudit(ctx, tx.q, &audit.Write{Category: audit.Category(entry.Category), Action: entry.Action,
			SubjectID: &actor, InitiatorRole: audit.InitiatorSystem, Outcome: audit.OutcomeCompleted,
			CorrelationID: &intent, Payload: entry.Payload},
			app.ActingIdentity{Requester: contributor, Effective: contributor})
	}))
}
