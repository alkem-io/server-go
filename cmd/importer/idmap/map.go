// Package idmap holds the admitted legacy identities shared inside one import.
package idmap

import (
	"context"

	"github.com/jackc/pgx/v5"
)

const entityColumns = `(
 source_table text NOT NULL, source_id uuid NOT NULL, target_id uuid NOT NULL,
 owner_id uuid, PRIMARY KEY (source_table, source_id)
)`

const messageColumns = `(
 event_id text PRIMARY KEY, message_id uuid NOT NULL, room_id uuid NOT NULL
)`

const PrepareSQL = `
CREATE TEMP TABLE import_entity_ids` + entityColumns + ` ON COMMIT DROP;
CREATE TEMP TABLE import_profile_source(
 entity_id uuid PRIMARY KEY, profile_id uuid NOT NULL
) ON COMMIT DROP;
CREATE TEMP TABLE import_message_ids` + messageColumns + ` ON COMMIT DROP;`

// Save retains regenerated identities in the separate migration database (001, shared offline load).
func Save(ctx context.Context, target, migration pgx.Tx) error {
	if _, err := migration.Exec(ctx, `
CREATE SCHEMA import_mapping;
CREATE TABLE import_mapping.entity_ids`+entityColumns+`;
CREATE TABLE import_mapping.message_ids`+messageColumns); err != nil {
		return err
	}
	for _, mapping := range []struct {
		table, query string
		columns      []string
	}{
		{"entity_ids", `SELECT source_table,source_id,target_id,owner_id FROM pg_temp.import_entity_ids WHERE target_id<>source_id`,
			[]string{"source_table", "source_id", "target_id", "owner_id"}},
		{"message_ids", `SELECT event_id,message_id,room_id FROM pg_temp.import_message_ids`,
			[]string{"event_id", "message_id", "room_id"}},
	} {
		rows, err := target.Query(ctx, mapping.query)
		if err != nil {
			return err
		}
		_, err = migration.CopyFrom(ctx, pgx.Identifier{"import_mapping", mapping.table}, mapping.columns, rows)
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
