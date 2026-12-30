-- An admitted event can still lack an owner-specific media placement. Publish its caption as
-- text and leave the unavailable locator unreferenced before inserting the append-only message.
CREATE TEMP TABLE import_removed_message_media ON COMMIT DROP AS
 SELECT h.id,h.event_id
 FROM import_history_admitted h
 LEFT JOIN import_file_destinations d ON (d.source_id,d.owner_id)=(h.file_id,h.scope_id)
 LEFT JOIN file f ON f.id=d.file_id
 LEFT JOIN import_uri_values r
  ON r.family='link' AND (r.owner,r.id)=(h.scope_id,h.locator_id) AND r.value=''
 WHERE h.locator_id IS NOT NULL AND (f.id IS NULL OR r.id IS NOT NULL);
UPDATE import_history_admitted h
 SET kind='text',file_id=NULL,locator_id=NULL,
  content=(h.content-'format'-'formatted_body')||jsonb_build_object('body',COALESCE(h.content->>'body',''))
 FROM import_removed_message_media removed WHERE h.id=removed.id;

UPDATE import_history_admitted h SET file_id=d.file_id
 FROM import_file_destinations d WHERE h.locator_id IS NOT NULL
 AND (d.source_id,d.owner_id)=(h.file_id,h.scope_id);

INSERT INTO link(id,owner_entity_id,role,uri,file_id,created_by,created_at)
 SELECT h.locator_id,h.scope_id,t.id,h.content->>'url',h.file_id,h.actor_id,to_timestamp(h.ts/1000.0)
 FROM import_history_admitted h CROSS JOIN attribute_type t
 WHERE h.locator_id IS NOT NULL AND t.link_role_key='mxc';

-- A reaction or edit names the root of its chain: its target's root, else the target's thread root, else the target.
-- Every target is an admitted event of this batch (history_admit.sql).
WITH RECURSIVE chain(id,root) AS (
 SELECT h.id,COALESCE(target.reply_root_id,target.id) FROM import_history_admitted h
 JOIN import_history_admitted target ON target.id=h.relation_id
 WHERE h.relation_kind IN ('reaction','replace')
  AND target.relation_kind IS DISTINCT FROM 'reaction' AND target.relation_kind IS DISTINCT FROM 'replace'
 UNION ALL
 SELECT h.id,chain.root FROM chain JOIN import_history_admitted h ON h.relation_id=chain.id AND h.relation_kind IN ('reaction','replace')
)
INSERT INTO message(id,scope_id,origin_server_ts,kind_id,sender_id,relation_id,relation_kind,reply_root_id,relation_root_id,
  media_file_id,media_locator_id,payload,created_at)
 SELECT h.id,h.scope_id,h.native_ts,t.id,h.actor_id,h.relation_id,h.relation_kind,h.reply_root_id,chain.root,
  CASE WHEN h.locator_id IS NOT NULL THEN h.file_id END,h.locator_id,
  jsonb_build_object('refs',jsonb_build_object('actors',jsonb_build_array(h.actor_id),'subjects','[]'::jsonb))
  ||CASE WHEN h.redacted THEN '{}' ELSE jsonb_strip_nulls(CASE h.kind
   WHEN 'reaction' THEN jsonb_build_object('key',h.content#>>'{m.relates_to,key}')
   WHEN 'redaction' THEN jsonb_build_object('reason',h.content->>'reason')
   WHEN 'media' THEN jsonb_build_object('body',COALESCE(body.value,h.content->>'body'),'file_id',h.file_id,'locator_id',h.locator_id,
     'media_type',CASE WHEN h.type='m.sticker' THEN 'image' ELSE split_part(h.content->>'msgtype','.',2) END)
   ELSE jsonb_build_object(
     'body',COALESCE(body.value,text_content.value->>'body'),
     'format',CASE WHEN text_content.value->>'format'='org.matrix.custom.html' THEN 'html' END,
     'formatted_body',COALESCE(html.value,text_content.value->>'formatted_body'))
  END)||CASE WHEN h.kind IN ('text','media','replace') THEN mention.values ELSE '{}' END
  ||CASE WHEN h.kind IN ('text','media') AND h.falling_back IS NOT NULL THEN jsonb_build_object('is_falling_back',h.falling_back) ELSE '{}' END
  END,to_timestamp(h.ts/1000.0)
 FROM import_history_admitted h JOIN attribute_type t ON t.namespace='native' AND t.kind='message' AND t.name=h.kind
 LEFT JOIN chain ON chain.id=h.id
 CROSS JOIN LATERAL (SELECT CASE WHEN h.kind='replace' THEN h.content->'m.new_content' ELSE h.content END value) text_content
 LEFT JOIN import_uri_values body ON body.family='matrix_body' AND (body.owner,body.id)=(h.scope_id,h.id)
 LEFT JOIN import_uri_values html ON html.family='matrix_html' AND (html.owner,html.id)=(h.scope_id,h.id)
 CROSS JOIN LATERAL (
  SELECT COALESCE(jsonb_object_agg(m.field,jsonb_strip_nulls(jsonb_build_object('room',m.value->'room','actors',keys.actors))),'{}') values
  FROM (VALUES ('mentions',h.content->'m.mentions'),('new_mentions',h.content#>'{m.new_content,m.mentions}')) m(field,value)
  CROSS JOIN LATERAL (
   SELECT jsonb_agg(DISTINCT a.id ORDER BY a.id) FILTER(WHERE a.id IS NOT NULL) actors
   FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(m.value->'user_ids')='array' THEN m.value->'user_ids' ELSE '[]' END) u(id)
   CROSS JOIN LATERAL (SELECT substring(u.id FROM '^@([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}):')::uuid id) a
  ) keys WHERE jsonb_typeof(m.value)='object' AND (m.field='mentions' OR h.kind='replace')
 ) mention;

INSERT INTO import_message_ids(event_id,message_id,room_id)
 SELECT h.event_id,h.id,h.scope_id FROM import_history_admitted h JOIN message m ON m.id=h.id;

INSERT INTO import_file_owners(owner_id,file_id)
 SELECT scope_id,file_id FROM import_history_admitted WHERE locator_id IS NOT NULL ON CONFLICT DO NOTHING;

UPDATE room r SET message_count=h.n,last_message_at=h.latest
 FROM (SELECT scope_id,count(*) n,max(to_timestamp(native_ts/1000.0)) latest FROM import_history_admitted
  WHERE kind IN ('text','media') AND NOT redacted GROUP BY scope_id) h WHERE r.id=h.scope_id;

-- A group room's creator is
-- the sender of its same-capture m.room.create. A sender resolved to an imported actor becomes the room's created_by whether or
-- not it is still a participant; only an admitted current member becomes admin. Missing create event, unresolvable sender and
-- resolved creator not a current member are counted apart.
CREATE TEMP TABLE import_room_creators ON COMMIT DROP AS
 SELECT r.id room_id,e.id creator,k.id credential_id,
  CASE WHEN c.room_id IS NULL THEN 'missing_create_event' WHEN e.id IS NULL THEN 'unresolvable_sender' END refusal
 FROM import_entity_ids b JOIN room r ON r.id=b.target_id AND r.kind='group'
 LEFT JOIN jsonb_to_recordset($1::jsonb->'creators') c(room_id uuid,creator uuid) ON c.room_id=b.source_id
 LEFT JOIN entity e ON e.id=c.creator AND e.entity_type IN ('user','virtual_contributor','service_actor')
 LEFT JOIN credential k ON k.resource_id=r.id AND k.actor_id=e.id AND k.role::text='member'
 WHERE b.source_table='room';
UPDATE entity e SET created_by=c.creator FROM import_room_creators c WHERE e.id=c.room_id AND c.creator IS NOT NULL;
UPDATE credential k SET role='admin' FROM import_room_creators c WHERE k.id=c.credential_id;
