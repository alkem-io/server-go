CREATE TEMP TABLE import_partition_bounds ON COMMIT DROP AS
 SELECT key AS parent,date_trunc('month',value::timestamptz)::date AS first_month FROM jsonb_each_text($1::jsonb);
DO $$
DECLARE item record; m date; part text;
BEGIN
 FOR item IN SELECT parent,first_month FROM import_partition_bounds LOOP
  PERFORM ensure_partitions(item.parent,3);
  FOR m IN SELECT generate_series(item.first_month::timestamp,date_trunc('month',transaction_timestamp())-interval '1 month',interval '1 month')::date LOOP
   part:=format('%s_%s',item.parent,to_char(m,'YYYY_MM'));
   EXECUTE format('CREATE TABLE %I (LIKE %I INCLUDING ALL EXCLUDING IDENTITY)',part,item.parent);
   EXECUTE format('ALTER TABLE %I ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)',item.parent,part,m,m+interval '1 month');
   EXECUTE format('CREATE TRIGGER reject_truncate BEFORE TRUNCATE ON %I FOR EACH STATEMENT EXECUTE FUNCTION reject_truncate()',part);
  END LOOP;
 END LOOP;
END $$;
DECLARE import_partition_report CURSOR FOR SELECT '{}'::jsonb;
