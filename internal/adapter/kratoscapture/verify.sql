WITH tables AS (
 SELECT $2::jsonb->'outbox' AS definition UNION ALL SELECT $2::jsonb->'state'
), expected AS (
 SELECT definition->>'table' AS table_name,c->>'name' AS column_name,c->>'type' AS type_name,
 NOT (c->>'nullable')::boolean AS required, CASE WHEN c->>'identity'='ALWAYS' THEN 'a' ELSE '' END AS identity_kind,
 c->>'default' AS default_expr FROM tables CROSS JOIN LATERAL jsonb_array_elements(definition->'columns') c
), actual AS (
 SELECT c.relname AS table_name,a.attname AS column_name,format_type(a.atttypid,a.atttypmod) AS type_name,
 a.attnotnull AS required,a.attidentity::text AS identity_kind,pg_get_expr(d.adbin,d.adrelid) AS default_expr
 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
 JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped
 LEFT JOIN pg_attrdef d ON d.adrelid=c.oid AND d.adnum=a.attnum
 WHERE n.nspname='public' AND c.relname IN ('kratos_outbox','kratos_capture_state') AND c.relkind='r'
), sources AS (
 SELECT s->>'table' AS table_name,s->>'identity_column' AS column_name,s->>'trigger' AS trigger_name,'uuid'::regtype AS type_id
 FROM jsonb_array_elements($2::jsonb->'sources') s
 UNION ALL SELECT t,c,NULL,y::regtype FROM (VALUES ('identity_credentials','updated_at','timestamp without time zone'),
 ('identity_credentials','created_at','timestamp without time zone'),('identity_credentials','config','jsonb'),
 ('identity_credentials','identity_credential_type_id','uuid'),('identity_credential_types','id','uuid'),
 ('identity_credential_types','name','character varying')) read(t,c,y)
), expected_constraints AS (
 SELECT definition->>'table' AS table_name, CASE WHEN (c->>'primary_key')::boolean THEN
 format('PRIMARY KEY (%I)',c->>'name') ELSE
 format('CHECK ((%I = ANY (ARRAY[%s])))',c->>'name',
 (SELECT string_agg(quote_literal(v)||'::text',', ') FROM jsonb_array_elements_text(c->'allowed') v)) END AS definition
 FROM tables CROSS JOIN LATERAL jsonb_array_elements(definition->'columns') c
 WHERE (c->>'primary_key')::boolean OR c ? 'allowed'
), actual_constraints AS (
 SELECT t.relname AS table_name,pg_get_constraintdef(c.oid) AS definition
 FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid
 WHERE c.contype<>'n' AND c.conrelid IN (to_regclass('public.kratos_outbox'),to_regclass('public.kratos_capture_state'))
), checks AS (
 SELECT 'capture table columns' AS name, NOT EXISTS (
 (SELECT * FROM expected EXCEPT SELECT * FROM actual) UNION ALL (SELECT * FROM actual EXCEPT SELECT * FROM expected)
 ) AS ok
 UNION ALL
 SELECT 'source columns', NOT EXISTS (
 SELECT FROM sources s WHERE NOT EXISTS (
 SELECT FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_attribute a ON a.attrelid=c.oid
 WHERE n.nspname='public' AND c.relname=s.table_name AND c.relkind='r' AND a.attname=s.column_name AND a.attnum>0 AND NOT a.attisdropped
 AND a.atttypid=s.type_id))
 UNION ALL
 SELECT 'capture function', EXISTS (
 SELECT FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace JOIN pg_language l ON l.oid=p.prolang
 WHERE n.nspname='public' AND p.proname='capture_identity_change' AND p.pronargs=0 AND p.prorettype='trigger'::regtype
 AND l.lanname='plpgsql' AND p.prosrc=$1 AND NOT p.prosecdef AND p.proconfig=ARRAY['search_path=pg_catalog, public'])
 UNION ALL
 SELECT 'capture triggers', NOT EXISTS (
 SELECT FROM sources s WHERE s.trigger_name IS NOT NULL AND NOT EXISTS (
 SELECT FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace
 JOIN pg_proc p ON p.oid=t.tgfoid JOIN pg_namespace pn ON pn.oid=p.pronamespace
 WHERE n.nspname='public' AND c.relname=s.table_name AND t.tgname=s.trigger_name AND t.tgtype=29
 AND t.tgenabled='O' AND NOT t.tgisinternal AND t.tgqual IS NULL AND t.tgnargs=0
 AND pn.nspname='public' AND p.proname='capture_identity_change'))
 UNION ALL
 SELECT 'capture constraints',NOT EXISTS (
 (SELECT * FROM expected_constraints EXCEPT SELECT * FROM actual_constraints)
 UNION ALL (SELECT * FROM actual_constraints EXCEPT SELECT * FROM expected_constraints))
)
SELECT coalesce(string_agg(name,', ' ORDER BY name) FILTER(WHERE NOT coalesce(ok,false)),'') FROM checks;
