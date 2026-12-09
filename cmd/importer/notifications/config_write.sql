UPDATE entity_attribute a SET value=a.value
 || CASE WHEN ($1::jsonb->>'read')::bigint>0 THEN jsonb_build_object('iframe_allowlist',$1::jsonb->'values') ELSE '{}' END
 || CASE WHEN jsonb_array_length($1::jsonb->'notification_email_blacklist')>0
      THEN jsonb_build_object('notificationEmailBlacklist',$1::jsonb->'notification_email_blacklist') ELSE '{}' END
 || CASE WHEN $1::jsonb->>'security' IS NOT NULL
      THEN jsonb_build_object('security',$1::jsonb->'security') ELSE '{}' END
FROM attribute_type t WHERE a.attribute_type_id=t.id AND a.entity_id=platform_id()
 AND t.namespace='core' AND t.name='platform_settings'
 AND (($1::jsonb->>'read')::bigint>0 OR jsonb_array_length($1::jsonb->'notification_email_blacklist')>0
      OR $1::jsonb->>'security' IS NOT NULL);

CREATE TEMP TABLE import_config_roots ON COMMIT DROP AS
 WITH stamps(entity_type,created_at,updated_at) AS (VALUES
   ('platform'::authz_entity_type,($1::jsonb->>'created')::timestamptz,($1::jsonb->>'updated')::timestamptz),
   ('licensing',($1::jsonb->>'licensing_created')::timestamptz,($1::jsonb->>'licensing_updated')::timestamptz)),
 written AS (
   UPDATE entity e SET created_at=s.created_at,updated_at=s.updated_at
   FROM stamps s WHERE e.entity_type=s.entity_type AND e.parent_id=platform_id() AND s.created_at IS NOT NULL
   RETURNING e.entity_type)
 SELECT * FROM written;

CREATE TEMP TABLE import_config_markers ON COMMIT DROP AS
 SELECT m."wellKnown" name,m."virtualContributorID" id,
   CASE WHEN m."wellKnown" NOT IN ('CHAT_GUIDANCE','STEWARD_OWNERSHIP_EXPERT') OR m."wellKnown" IS NULL THEN 'unknown_key'
        WHEN count(*) OVER (PARTITION BY m."wellKnown")>1 THEN 'duplicate_key'
        WHEN e.id IS NULL THEN 'missing_virtual_contributor' END reason
 FROM jsonb_to_recordset($1::jsonb->'markers') m("wellKnown" text,"virtualContributorID" uuid)
 LEFT JOIN entity e ON e.id=m."virtualContributorID" AND e.entity_type='virtual_contributor';

INSERT INTO entity_marker(name,entity_id)
 SELECT name,id FROM import_config_markers WHERE reason IS NULL;

DECLARE import_config_report CURSOR FOR SELECT jsonb_build_object(
 'iframe_allowlist',jsonb_build_object('Read',($1::jsonb->>'read')::bigint,'Written',jsonb_array_length($1::jsonb->'values')),
 'platform/notification_email_blacklist',jsonb_build_object(
  'Read',($1::jsonb->>'blacklist_read')::bigint,
  'Written',jsonb_array_length($1::jsonb->'notification_email_blacklist'),
  'Skipped',($1::jsonb->>'blacklist_read')::bigint-jsonb_array_length($1::jsonb->'notification_email_blacklist')),
 'platform/legacy_timestamps',jsonb_build_object('Read',1,'Written',(SELECT count(*) FROM import_config_roots WHERE entity_type='platform')),
 'licensing/legacy_timestamps',jsonb_build_object('Read',CASE WHEN $1::jsonb->>'licensing_created' IS NULL THEN 0 ELSE 1 END,
  'Written',(SELECT count(*) FROM import_config_roots WHERE entity_type='licensing')),
 'tagset_template_set/source_only',jsonb_build_object('Read',($1::jsonb->>'tagset_containers')::bigint),
 'platform/vc_markers', (SELECT jsonb_build_object('Read',count(*),'Written',count(*) FILTER(WHERE reason IS NULL),
  'Skipped',count(*) FILTER(WHERE reason IS NOT NULL)) FROM import_config_markers))
 || COALESCE((SELECT jsonb_object_agg('platform/vc_markers/'||reason,jsonb_build_object('Skipped',n,'SkippedIDs',ids))
  FROM (SELECT reason,count(*) n,COALESCE(jsonb_agg(id ORDER BY id) FILTER(WHERE id IS NOT NULL),'[]') ids
        FROM import_config_markers WHERE reason IS NOT NULL GROUP BY reason) refusals),'{}');
