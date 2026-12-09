package spine

import (
	"context"
	_ "embed"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

//go:embed park_missing_users.sql
var ParkMissingUsersSQL string

func MaterializeActors(ctx context.Context, tx pgx.Tx) (map[string]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `WITH seeds AS MATERIALIZED (
 SELECT handle,source_type,uuidv7() id,(SELECT id FROM entity WHERE entity_type='service_actor' AND handle='core') core
 FROM platform_actor_seed WHERE handle LIKE 'legacy-unrecorded-%'
 ), entities AS (INSERT INTO entity(id,entity_type,parent_id,created_by)
 SELECT id,'parked_actor',platform_id(),core FROM seeds RETURNING id), parked AS (
 INSERT INTO parked_actor(id,parked_from,mode,parked_at,parked_by,reason)
 SELECT s.id,source_type,'scrub',now(),core,'legacy attribution unrecorded' FROM seeds s JOIN entities e USING(id))
 INSERT INTO entity_marker(name,entity_id) SELECT handle,id FROM seeds RETURNING name,entity_id`)
	if err != nil {
		return nil, err
	}
	markers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Name string
		ID   uuid.UUID
	}])
	result := map[string]uuid.UUID{}
	for _, marker := range markers {
		result[marker.Name] = marker.ID
	}
	return result, err
}
