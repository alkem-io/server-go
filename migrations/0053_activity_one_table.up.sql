-- activity becomes one table (S25-ACTIVITY-ONE-TABLE; user 2026-12-25, verbatim: "go with S for 424"): no partitions,
-- the same columns, keys, indexes and trigger, and every row with its row_id, which notification.activity_row_id names.
-- The partitioned parent moves aside, its rows are copied in time order before the trigger exists (their payloads are
-- frozen already), and it is dropped with its partitions before the keys and indexes take their names.
ALTER TABLE activity RENAME TO activity_by_month;
CREATE TABLE activity (
  row_id       bigint,
  id           uuid DEFAULT uuidv7(),
  type         text,
  actor_id     uuid,
  subject_id   uuid,
  scope_id     uuid,
  root_id      uuid,
  payload      jsonb DEFAULT '{}',
  visibility   boolean DEFAULT true,
  created_at   timestamptz DEFAULT now()
);
INSERT INTO activity(row_id,id,type,actor_id,subject_id,scope_id,root_id,payload,visibility,created_at)
SELECT row_id,id,type,actor_id,subject_id,scope_id,root_id,payload,visibility,created_at FROM activity_by_month
ORDER BY created_at,row_id;
-- the highest row_id the old identity issued, a deleted row's included, read before its sequence goes with the old table
CREATE TEMP TABLE activity_row_issued AS
 SELECT GREATEST((SELECT COALESCE(max(row_id),0) FROM activity),
  (SELECT CASE WHEN is_called THEN last_value ELSE last_value-1 END FROM activity_row_id_seq)) AS row_id;
DROP TABLE activity_by_month;
ALTER TABLE activity ALTER COLUMN row_id SET NOT NULL, ALTER COLUMN id SET NOT NULL, ALTER COLUMN type SET NOT NULL,
  ALTER COLUMN actor_id SET NOT NULL, ALTER COLUMN subject_id SET NOT NULL, ALTER COLUMN scope_id SET NOT NULL,
  ALTER COLUMN root_id SET NOT NULL, ALTER COLUMN payload SET NOT NULL, ALTER COLUMN visibility SET NOT NULL,
  ALTER COLUMN created_at SET NOT NULL;
-- the identity goes on after the copy, and new rows continue above every row_id the old identity issued: a deleted row's
-- id is never issued again, as before
ALTER TABLE activity ALTER COLUMN row_id ADD GENERATED ALWAYS AS IDENTITY;
SELECT setval(pg_get_serial_sequence('public.activity','row_id'),row_id+1,false) FROM activity_row_issued;
DROP TABLE activity_row_issued;
ALTER TABLE activity ADD PRIMARY KEY (created_at, row_id), ADD UNIQUE (id, created_at),
  ADD FOREIGN KEY (actor_id) REFERENCES entity(id),
  ADD FOREIGN KEY (subject_id) REFERENCES entity(id) ON DELETE CASCADE,
  ADD FOREIGN KEY (scope_id) REFERENCES entity(id) ON DELETE CASCADE,
  ADD FOREIGN KEY (root_id) REFERENCES entity(id) ON DELETE CASCADE;
CREATE INDEX idx_activity_actor_refs ON activity USING gin ((payload #> '{refs,actors}') jsonb_path_ops);
CREATE INDEX idx_activity_scope ON activity(scope_id, row_id DESC);
CREATE INDEX idx_activity_scope_time ON activity(scope_id, created_at DESC, row_id DESC) INCLUDE (type, actor_id, subject_id) WHERE visibility;
CREATE INDEX idx_activity_actor ON activity(actor_id, row_id DESC);
CREATE INDEX idx_activity_subject ON activity(subject_id, row_id DESC);
CREATE INDEX idx_activity_root ON activity(root_id, row_id DESC);
-- its two triggers as they were: the frozen actor facts, and the truncation refusal every table with a row trigger has
CREATE TRIGGER activity_actor_facts BEFORE INSERT OR UPDATE OF payload ON activity FOR EACH ROW EXECUTE FUNCTION trg_frozen_actor_facts();
CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON activity FOR EACH STATEMENT EXECUTE FUNCTION reject_truncate();
-- notification is the one partitioned table left; its maintenance comment no longer names activity
CREATE OR REPLACE FUNCTION ensure_partitions(p_table text, p_months_ahead integer) RETURNS integer LANGUAGE plpgsql AS $$
DECLARE m date; part text; created integer := 0;
BEGIN
  FOR i IN 0..p_months_ahead LOOP
    m := date_trunc('month', now())::date + (i || ' months')::interval;
    part := format('%s_%s', p_table, to_char(m, 'YYYY_MM'));
    CONTINUE WHEN EXISTS (SELECT 1 FROM pg_class WHERE relname = part);
    EXECUTE format('CREATE TABLE %I (LIKE %I INCLUDING ALL EXCLUDING IDENTITY)', part, p_table);
    -- Preserve a GENERATED ALWAYS identity's values on the rows moved out of the default partition.
    EXECUTE format('WITH mv AS (DELETE FROM %I WHERE created_at >= %L AND created_at < %L RETURNING *) INSERT INTO %I OVERRIDING SYSTEM VALUE SELECT * FROM mv', p_table || '_default', m, m + interval '1 month', part);
    EXECUTE format('ALTER TABLE %I ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)', p_table, part, m, m + interval '1 month');
    -- PostgreSQL CREATE TRIGGER: statement triggers are not cloned to partitions.
    -- https://www.postgresql.org/docs/18/sql-createtrigger.html
    -- Match the parent's installed structural protection; there is no table-name list.
    IF EXISTS (SELECT 1 FROM pg_trigger t JOIN pg_proc f ON f.oid=t.tgfoid
      WHERE t.tgrelid=to_regclass(format('public.%I',p_table))
        AND f.pronamespace='public'::regnamespace AND f.proname='reject_truncate'
        AND NOT t.tgisinternal AND t.tgtype=34 AND t.tgnargs=0) THEN
      EXECUTE format('CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON %I FOR EACH STATEMENT EXECUTE FUNCTION reject_truncate()',part);
    END IF;
    created := created + 1;
  END LOOP;
  RETURN created;
END $$;
