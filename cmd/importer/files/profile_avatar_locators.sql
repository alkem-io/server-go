-- Locators identify the live avatar slot. The public MXC URI uses the runtime server name.
WITH avatars AS MATERIALIZED (
 SELECT uuidv7() id,p.entity_id,p.avatar_file_id,f.created_by,f.created_at
 FROM profile p JOIN file f ON f.id=p.avatar_file_id
 JOIN entity e ON e.id=p.entity_id JOIN entity_type_config c ON c.entity_type=e.entity_type
 WHERE NOT face_is_fixed(c.options)
   AND (c.is_actor OR e.entity_type='room' OR c.options#>'{messaging,matrix_space}'='true'::jsonb)
), locators AS (
 INSERT INTO link(id,owner_entity_id,role,uri,file_id,created_by,created_at)
 SELECT id,entity_id,link_protocol_role('mxc_avatar'),'mxc://core/'||id,avatar_file_id,created_by,created_at FROM avatars
 RETURNING owner_entity_id
)
SELECT e.entity_type::text,count(*) FROM locators l JOIN entity e ON e.id=l.owner_entity_id GROUP BY e.entity_type;
