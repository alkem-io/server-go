package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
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
	return writeOnly(ctx, s, func(ctx context.Context, bound *BoundStore) error {
		return work(ctx, &transaction{BoundStore: bound})
	})
}

func (t *transaction) LifecycleState(ctx context.Context, id uuid.UUID, mode app.ParkMode) (app.ActorLifecycleState, error) {
	state, err := t.q.ReadActorLifecycleState(ctx, sqlc.ReadActorLifecycleStateParams{Actor: id, Mode: string(mode)})
	return app.ActorLifecycleState{
		From: app.AuthorizationEntityType(state.ParkedFrom), Mode: app.ParkMode(state.Mode), AllowsMode: state.AllowsMode,
		AdminPrivilege: app.AuthorizationPrivilege(state.AdminPrivilege), ParkedParent: state.ParkedParent,
		LiveAccount: state.LiveAccount, PairedAccount: state.PairedAccount,
	}, mapErr(err)
}

func (t *transaction) ParkingBlockers(ctx context.Context, id uuid.UUID, platformAdmin bool) (app.DeleteBlockerRows, error) {
	return t.readDeleteBlockers(ctx, sqlc.DeletePreflightRowsParams{Node: id, PlatformParkingAdmin: platformAdmin, ParkIntent: true})
}

func (t *transaction) CanRestoreActor(ctx context.Context, privilege app.AuthorizationPrivilege) (bool, error) {
	if privilege == "" {
		return false, nil
	}
	return t.Credentials().HasPrivilege(ctx, app.VerdictActor(ctx), entity.PlatformID, string(privilege))
}

func (t *transaction) ParkActor(ctx context.Context, id uuid.UUID, state app.ActorLifecycleState, mode app.ParkMode, contributor uuid.UUID, reason *string) (*uuid.UUID, error) {
	return t.parkActor(ctx, id, state, mode, contributor, reason, true)
}

func (t *transaction) parkActor(ctx context.Context, id uuid.UUID, state app.ActorLifecycleState, mode app.ParkMode, contributor uuid.UUID, reason *string, retireIdentity bool) (*uuid.UUID, error) {
	external, err := t.lifecycleIdentity(ctx, id, state.Mode == app.ParkKept && mode == app.ParkScrub)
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
	ids, err := t.parkOwnedAccount(ctx, id, state, mode, contributor)
	if err != nil {
		return nil, err
	}
	if err := t.parkActorState(ctx, id, state, mode, contributor, reason); err != nil {
		return nil, err
	}
	if state.Mode == "" {
		if err := t.retireParkingState(ctx, id); err != nil {
			return nil, err
		}
	}
	if err := t.finishParkingRequests(ctx, ids, contributor); err != nil {
		return nil, err
	}
	if err := t.q.RevokeParkedActorSessions(ctx, id); err != nil {
		return nil, err
	}
	if external != nil && retireIdentity {
		if err := t.q.RetireParkedIdentity(ctx, id); err != nil {
			return nil, err
		}
	}
	if mode == app.ParkScrub {
		return external, t.scrubParkedActors(ctx, ids, address)
	}
	return external, nil
}

// Park the paired account while its owner's live kind still admits the child.
func (t *transaction) parkOwnedAccount(ctx context.Context, id uuid.UUID, state app.ActorLifecycleState, mode app.ParkMode, contributor uuid.UUID) ([]uuid.UUID, error) {
	pair := app.ActorLifecycleState{From: "account"}
	switch {
	case state.LiveAccount != nil:
		reason := "owner_park"
		return []uuid.UUID{id, *state.LiveAccount}, t.parkActorState(ctx, *state.LiveAccount, pair, mode, contributor, &reason)
	case state.PairedAccount != uuid.Nil && mode == app.ParkScrub:
		pair.Mode = app.ParkKept
		return []uuid.UUID{id, state.PairedAccount}, t.parkActorState(ctx, state.PairedAccount, pair, mode, contributor, nil)
	default:
		return []uuid.UUID{id}, nil
	}
}

func (t *transaction) parkActorState(ctx context.Context, id uuid.UUID, state app.ActorLifecycleState, mode app.ParkMode, contributor uuid.UUID, reason *string) error {
	// A repeat, or a KEPT request for an actor that is already parked, changes nothing and never scrubs retained data.
	if state.Mode != "" && (mode == app.ParkKept || state.Mode == mode) {
		return nil
	}
	if state.Mode != app.ParkKept {
		return t.parkLiveActors(ctx, []uuid.UUID{id}, state.From, mode, contributor, reason, nil)
	}
	if state.From == "virtual_contributor" {
		if err := t.scrubKeptVC(ctx, id); err != nil {
			return err
		}
	}
	rows, err := t.q.ScrubKeptActor(ctx, sqlc.ScrubKeptActorParams{Actor: id, ParkedBy: contributor})
	return lifecycleRowChanged(rows, err)
}

func (t *transaction) parkLiveActors(ctx context.Context, ids []uuid.UUID, from app.AuthorizationEntityType, mode app.ParkMode, contributor uuid.UUID, reason *string, expectedSource *uuid.UUID) error {
	source, err := t.q.ReadActorLifecycleSource(ctx, ids[0])
	if err != nil {
		return err
	}
	if source.SpecializationTable == nil {
		return domain.ErrInvalid
	}
	table := pgx.Identifier{*source.SpecializationTable}.Sanitize()
	parked := sqlc.InsertParkedActorParams{Actors: ids, ParkedFrom: sqlc.AuthzEntityType(from),
		Mode: string(mode), ParkedBy: contributor, Reason: reason, VerifiedBy: source.VerifiedBy}
	if mode == app.ParkKept {
		snapshots, err := t.parkingSnapshots(ctx, table, ids, from)
		if err != nil {
			return err
		}
		if err := lifecycleRowsChanged(int64(len(snapshots)), len(ids), nil); err != nil {
			return err
		}
		parked.Actors, parked.Retained = make([]uuid.UUID, 0, len(ids)), make([][]byte, 0, len(ids))
		for _, snapshot := range snapshots {
			parked.Actors = append(parked.Actors, snapshot.id)
			parked.Retained = append(parked.Retained, snapshot.retained)
		}
	} else {
		parked.VerifiedBy = nil
		parked.Retained = slices.Repeat([][]byte{[]byte("{}")}, len(ids))
	}
	if err := t.q.DropPreParkingRows(ctx, ids); err != nil {
		return err
	}
	if err := t.q.InsertParkedActor(ctx, parked); err != nil {
		return err
	}
	rows, err := t.q.FlipActorToParked(ctx, sqlc.FlipActorToParkedParams{Actors: ids, SourceKind: parked.ParkedFrom})
	if err := lifecycleRowsChanged(rows, len(ids), err); err != nil {
		return err
	}
	if err := t.q.DropParkedActorRows(ctx, ids); err != nil {
		return err
	}
	// Parking retires the credentials the actors hold and the credentials on them. What changes is each actor's own access
	// and the access under it, so the facts name them; a type whose credentials lend reach to others names the platform.
	for _, id := range ids {
		t.recordCredentialLoss(id, string(from))
		t.recordAccessChange(accessSubtree, id)
	}
	if from == "virtual_contributor" {
		rows, err := t.q.DeleteParkedVCAgents(ctx, sqlc.DeleteParkedVCAgentsParams{Actors: ids, ExpectedSource: expectedSource})
		return lifecycleRowsChanged(rows, len(ids), err)
	}
	_, err = t.db.Exec(ctx, "DELETE FROM "+table+" WHERE id=ANY($1::uuid[])", ids) // #nosec G202 -- quoted identifier from the type declaration.
	return err
}

// Retain declared terminal state for Matrix families so restoring the actor does not revive devices.
func (t *transaction) retireParkingState(ctx context.Context, id uuid.UUID) error {
	rows, err := t.q.ReadRetainedParkingState(ctx, id)
	if err != nil || len(rows) == 0 {
		return err
	}
	var update sqlc.UpdateRetainedParkingStateParams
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
		update.Entities, update.Actors = append(update.Entities, row.EntityID), append(update.Actors, row.ActorID)
		update.Types, update.Keys = append(update.Types, row.AttributeTypeID), append(update.Keys, row.StateKey)
		update.Values, update.Previous = append(update.Values, payload), append(update.Previous, row.Value)
	}
	affected, err := t.q.UpdateRetainedParkingState(ctx, update)
	return lifecycleRowsChanged(affected, len(rows), err)
}

func (t *transaction) finishParkingRequests(ctx context.Context, ids []uuid.UUID, contributor uuid.UUID) error {
	requests := sqlc.FinishParkingRequestsParams{Actors: ids, Contributor: contributor}
	for _, archive := range []bool{false, true} {
		requests.Archive = archive
		rows, err := t.q.FinishParkingRequests(ctx, requests)
		if err != nil {
			return err
		}
		for _, row := range rows {
			t.recordInvitedSpace(row.Resource, row.AccountInvitation)
		}
	}
	return nil
}

func (t *transaction) scrubParkedActors(ctx context.Context, ids []uuid.UUID, address string) error {
	for _, erase := range []func(context.Context, []uuid.UUID) error{
		t.q.ScrubParkedActorProfile, t.q.ClearActorInvitationDetails, t.q.DropScrubbedActorPush,
		t.q.EraseActorProfileAttributes, t.q.EraseActorProfileAttachments,
	} {
		if err := erase(ctx, ids); err != nil {
			return err
		}
	}
	if address != "" {
		if err := t.q.DropAnonymousInvitationAddress(ctx, strings.ToLower(address)); err != nil {
			return err
		}
	}
	if err := t.scrubActorMessageBodies(ctx, ids); err != nil {
		return err
	}
	keys, refs := make([]string, len(ids)), make([][]byte, len(ids))
	for i, id := range ids {
		keys[i] = id.String()
		refs[i] = []byte(`["` + keys[i] + `"]`)
	}
	if err := t.q.DropErasedActorNotifications(ctx, sqlc.DropErasedActorNotificationsParams{Actors: ids, Refs: refs}); err != nil {
		return err
	}
	if err := t.removeFrozenActorFacts(ctx, ids, keys, refs); err != nil {
		return err
	}
	return t.scrubActorAuditEntries(ctx, ids)
}

// frozenPayload keys a frozen outbox, activity or notification payload row.
type frozenPayload struct {
	source  string
	created int64 // Unix microseconds, the partition key
	row     int64
	id      uuid.UUID
}

// removeFrozenActorFacts removes the erased actors' facts from the frozen payloads that carry them, the one change their
// trigger admits; a payload another erasure scrubbed after the read is read and scrubbed again.
func (t *transaction) removeFrozenActorFacts(ctx context.Context, actors []uuid.UUID, keys []string, refs [][]byte) error {
	_, err := rewriteStoredJSON(ctx, func(ctx context.Context, _ []frozenPayload) ([]frozenPayload, [][]byte, error) {
		rows, err := t.q.FrozenActorFactPayloads(ctx, sqlc.FrozenActorFactPayloadsParams{Refs: refs, Keys: keys, Actors: actors})
		found, payloads := make([]frozenPayload, len(rows)), make([][]byte, len(rows))
		for i, row := range rows {
			found[i], payloads[i] = frozenPayload{row.Source, row.CreatedAt.UnixMicro(), row.RowID, row.ID}, row.Payload
		}
		return found, payloads, err
	}, func(_ frozenPayload, payload map[string]json.RawMessage) (bool, error) {
		var facts map[string]json.RawMessage
		if err := json.Unmarshal(payload["actor_facts"], &facts); err != nil {
			return false, err
		}
		for _, key := range keys {
			delete(facts, key)
		}
		var err error
		payload["actor_facts"], err = json.Marshal(facts)
		return true, err
	}, func(ctx context.Context, rows []frozenPayload, observed, next [][]byte) ([]frozenPayload, error) {
		var params sqlc.RemoveFrozenActorFactsParams
		for i, row := range rows {
			switch created := time.UnixMicro(row.created); row.source {
			case "outbox":
				params.OutboxIds, params.OutboxObserved = append(params.OutboxIds, row.row), append(params.OutboxObserved, observed[i])
				params.OutboxNext = append(params.OutboxNext, next[i])
			case "activity":
				params.FeedRows, params.FeedCreated = append(params.FeedRows, row.row), append(params.FeedCreated, created)
				params.FeedObserved, params.FeedNext = append(params.FeedObserved, observed[i]), append(params.FeedNext, next[i])
			default:
				params.InboxIds, params.InboxCreated = append(params.InboxIds, row.id), append(params.InboxCreated, created)
				params.InboxObserved, params.InboxNext = append(params.InboxObserved, observed[i]), append(params.InboxNext, next[i])
			}
		}
		written, err := t.q.RemoveFrozenActorFacts(ctx, params)
		done := make([]frozenPayload, len(written))
		for i, row := range written {
			done[i] = frozenPayload{row.Source, row.CreatedAt.UnixMicro(), row.RowID, row.ID}
		}
		return done, err
	})
	return err
}

func (t *transaction) scrubActorMessageBodies(ctx context.Context, ids []uuid.UUID) error {
	messages, err := t.q.ReadActorMessageBodies(ctx, ids)
	if err != nil || len(messages) == 0 {
		return err
	}
	keys := make([]uuid.UUID, len(messages))
	versions, scrubbed := make([]string, len(messages)), make([][]byte, len(messages))
	for i, message := range messages {
		payload, err := json.Marshal(struct {
			Refs json.RawMessage `json:"refs"`
		}{Refs: message.Refs})
		if err != nil {
			return err
		}
		keys[i], versions[i], scrubbed[i] = message.ID, message.Version, payload
	}
	count, err := t.q.ScrubActorMessageBody(ctx, sqlc.ScrubActorMessageBodyParams{Ids: keys, Versions: versions, Scrubbed: scrubbed, Actors: ids})
	return lifecycleRowsChanged(count, len(messages), err)
}

func (t *transaction) scrubActorAuditEntries(ctx context.Context, ids []uuid.UUID) error {
	entries, err := t.q.ReadActorScrubAuditEntries(ctx, ids)
	if err != nil || len(entries) == 0 {
		return err
	}
	var update sqlc.ScrubActorAuditEntryParams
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
		update.Ids, update.Previous, update.Scrubbed = append(update.Ids, entry.ID), append(update.Previous, entry.Payload), append(update.Scrubbed, scrubbed)
	}
	count, err := t.q.ScrubActorAuditEntry(ctx, update)
	return lifecycleRowsChanged(count, len(entries), err)
}

type parkingSnapshot struct {
	id       uuid.UUID
	retained []byte
}

func (t *transaction) parkingSnapshots(ctx context.Context, table string, ids []uuid.UUID, from app.AuthorizationEntityType) ([]parkingSnapshot, error) {
	rows, err := t.db.Query(ctx, "SELECT s.*, e.handle, current_setting('TimeZone') AS snapshot_timezone FROM "+table+
		" s JOIN entity e USING(id) WHERE s.id=ANY($1::uuid[])", ids) // #nosec G202 -- quoted identifier from the type declaration.
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (parkingSnapshot, error) {
		id, values, err := retainedParkingValues(row)
		if err != nil {
			return parkingSnapshot{}, err
		}
		payload, err := json.Marshal(values)
		if err != nil {
			return parkingSnapshot{}, err
		}
		return parkingSnapshot{id: id, retained: payload}, t.validateParkingSnapshot(from, payload)
	})
}

func retainedParkingValues(row pgx.CollectableRow) (uuid.UUID, map[string]any, error) {
	values, err := row.Values()
	if err != nil {
		return uuid.Nil, nil, err
	}
	zone, err := time.LoadLocation(values[len(values)-1].(string))
	if err != nil {
		return uuid.Nil, nil, err
	}
	var actor uuid.UUID
	data := make(map[string]any, len(values))
	for i, column := range row.FieldDescriptions() {
		value := values[i]
		switch column.Name {
		case "id":
			actor = uuid.UUID(value.([16]byte))
			continue
		case "verified_by", "snapshot_timezone":
			continue
		}
		if id, ok := value.([16]byte); ok {
			value = uuid.UUID(id)
		}
		if stamp, ok := value.(time.Time); ok {
			if column.DataTypeOID == pgtype.TimestamptzOID {
				value = stamp.In(zone).Format("2006-01-02T15:04:05.999999-07:00")
			} else {
				value = stamp.Format("2006-01-02T15:04:05.999999")
			}
		}
		data[column.Name] = value
	}
	return actor, data, nil
}

func (t *transaction) RestoreActor(ctx context.Context, id uuid.UUID, state app.ActorLifecycleState) (*uuid.UUID, error) {
	if state.ParkedParent {
		return nil, &app.ParkingRefusal{Code: "PARKED_PARENT", Message: "restore the parked parent first"}
	}
	external, err := t.restoreActor(ctx, id, state.From)
	if err != nil || state.PairedAccount == uuid.Nil {
		return external, err
	}
	_, err = t.restoreActor(ctx, state.PairedAccount, "account")
	return external, err
}

func (t *transaction) restoreActor(ctx context.Context, id uuid.UUID, from app.AuthorizationEntityType) (*uuid.UUID, error) {
	kind := sqlc.AuthzEntityType(from)
	snapshot, err := t.q.ReadActorRestoreSnapshot(ctx, sqlc.ReadActorRestoreSnapshotParams{Actor: id, ParkedFrom: kind})
	if err != nil {
		return nil, err
	}
	if snapshot.SpecializationTable == nil {
		return nil, domain.ErrInvalid
	}
	if err := t.validateParkingSnapshot(from, snapshot.Retained); err != nil {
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
	return t.lifecycleIdentity(ctx, id, false)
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

func (t *transaction) lifecycleIdentity(ctx context.Context, id uuid.UUID, carryPendingDeletion bool) (*uuid.UUID, error) {
	external, err := t.q.ReadActorLifecycleIdentity(ctx, id)
	if carryPendingDeletion && errors.Is(err, pgx.ErrNoRows) {
		external, err = t.q.ReadPendingParkedIdentityDeletion(ctx, id)
	}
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
	return lifecycleRowsChanged(count, 1, err)
}

func lifecycleRowsChanged(count int64, expected int, err error) error {
	if err == nil && count != int64(expected) {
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
