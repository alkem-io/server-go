-- Migration-owned staging/provenance only; never loaded by core migrations.
CREATE TABLE etl.legacy_event (
  event_id text COLLATE "C" PRIMARY KEY CHECK (event_id <> ''),
  origin_server_ts bigint NOT NULL
);
CREATE TABLE etl.event_crosswalk (
  legacy_event_id text COLLATE "C" PRIMARY KEY,
  origin_server_ts bigint NOT NULL,
  message_id uuid UNIQUE NOT NULL CHECK (uuid_extract_version(message_id) IS NOT DISTINCT FROM 7)
);

CREATE FUNCTION etl.mint_event_ids() RETURNS uuid LANGUAGE plpgsql AS $$
DECLARE event_ record; import_run_id uuid := pg_catalog.uuidv7();
BEGIN
  LOCK TABLE etl.legacy_event IN SHARE MODE;
  LOCK TABLE etl.event_crosswalk IN EXCLUSIVE MODE;
  FOR event_ IN
    SELECT s.event_id,s.origin_server_ts,c.message_id,c.origin_server_ts AS recorded_ts
    FROM etl.legacy_event s LEFT JOIN etl.event_crosswalk c ON c.legacy_event_id=s.event_id
    ORDER BY s.origin_server_ts,s.event_id COLLATE "C"
  LOOP
    IF event_.message_id IS NULL THEN
      INSERT INTO etl.event_crosswalk VALUES(event_.event_id,event_.origin_server_ts,pg_catalog.uuidv7());
    ELSIF event_.origin_server_ts <> event_.recorded_ts THEN
      RAISE EXCEPTION 'E2 source timestamp changed; retain the original export and crosswalk' USING ERRCODE='22023';
    END IF;
  END LOOP;
  -- Version 7 alone is not a proof of allocation order, including across replays.
  IF EXISTS(SELECT 1 FROM (
    SELECT message_id,lag(message_id) OVER(ORDER BY origin_server_ts,legacy_event_id COLLATE "C") AS previous_id
    FROM etl.event_crosswalk
  ) ordered WHERE message_id <= previous_id) THEN
    RAISE EXCEPTION 'E2 UUID order differs from legacy order; crosswalk cannot be reordered' USING ERRCODE='22023';
  END IF;
  RETURN import_run_id;
END $$;
