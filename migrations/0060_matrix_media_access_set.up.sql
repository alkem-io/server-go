-- matrix_media_access answered one locator per call, found by its URI through a scan of every Matrix media link (the
-- partial unique index on the URI cannot serve a role read through a function). A statement that checks many avatars,
-- such as the native space projection, ran one evaluator call per row: on the largest space, 305 calls and about half
-- of the statement's buffers. It now takes the statement's locator ids, which every caller already holds, reads them
-- by primary key and answers the set with one evaluator call; each locator's answer is unchanged.
DROP FUNCTION public.matrix_media_access(uuid,text);
CREATE OR REPLACE FUNCTION public.matrix_media_access(p_actor uuid,p_locators uuid[])
RETURNS TABLE(locator uuid,file_id uuid,can_read boolean)
LANGUAGE plpgsql STABLE SECURITY INVOKER SET search_path=pg_catalog,public AS $$
DECLARE binding_ public.authz_binding := public.authz_bound_identity();
BEGIN
 IF p_actor IS DISTINCT FROM binding_.effective THEN
  RAISE EXCEPTION 'alternate media-read identity is not admitted' USING ERRCODE='0A000';
 END IF;
 RETURN QUERY WITH locators AS MATERIALIZED (
  SELECT l.id,l.file_id,l.owner_entity_id AS owner,t.id AS room_id,
   l.role=public.link_protocol_role('mxc_avatar') AS is_avatar,
   public.face_is_fixed(c.options) AS fixed_face,c.read_field_privileges AS fields
  FROM (SELECT k.id,k.file_id,k.owner_entity_id,k.role FROM public.link k WHERE k.id=ANY(p_locators) OFFSET 0) l -- by id alone
  LEFT JOIN public.room t ON t.id=l.owner_entity_id
  LEFT JOIN public.entity e ON e.id=l.owner_entity_id
  LEFT JOIN public.entity_type_config c ON c.entity_type=e.entity_type
  WHERE l.role IN (public.link_protocol_role('mxc'),public.link_protocol_role('mxc_avatar'))
 ), occurrences AS MATERIALIZED ( -- a room locator's messages, read as one set by locator
  SELECT DISTINCT m.media_locator_id AS id,m.scope_id,m.media_file_id FROM public.message m
  WHERE m.media_locator_id=ANY(ARRAY(SELECT l.id FROM locators l WHERE NOT l.is_avatar AND l.room_id IS NOT NULL))
 ), demands AS MATERIALIZED ( -- an avatar: READ or READ_META, and every avatar read-field privilege (gate); a room: READ
  SELECT l.id,l.owner AS target,w.privilege,w.gate FROM locators l
  CROSS JOIN LATERAL (VALUES('READ'::public.authz_privilege,false),('READ_META',false)
   UNION ALL SELECT r.privilege,true FROM unnest(l.fields) r WHERE r.field='avatar') w(privilege,gate)
  WHERE l.is_avatar
  UNION ALL SELECT l.id,l.room_id,'READ',false FROM locators l WHERE NOT l.is_avatar AND l.room_id IS NOT NULL
 ), answers AS ( -- evaluated first, even for no demand: the call admits the bound acting identity
  SELECT COALESCE(array_agg(ROW(d.target,d.privilege)::public.authz_demand) FILTER (WHERE d.allowed),'{}') AS allowed
  FROM public.authz_evaluate(ARRAY(SELECT ROW(d.target,d.privilege)::public.authz_demand FROM demands d),false) d
 )
 SELECT r.* FROM answers a CROSS JOIN LATERAL (
  SELECT l.id,l.file_id,COALESCE(v.ok AND CASE WHEN l.is_avatar THEN NOT l.fixed_face AND l.file_id=p.avatar_file_id
    ELSE o.id IS NOT NULL END,false)
   OR COALESCE(f.created_by=binding_.effective AND (SELECT binding_.requester=binding_.effective
    OR public.actor_acts_for(binding_.requester,binding_.effective)),false) -- the binding's fact, once
  FROM locators l LEFT JOIN (
   SELECT d.id,bool_or(x.target IS NOT NULL AND NOT d.gate) AND bool_and(x.target IS NOT NULL OR NOT d.gate) AS ok
   FROM demands d LEFT JOIN unnest(a.allowed) x ON x.target=d.target AND x.privilege=d.privilege GROUP BY d.id
  ) v ON v.id=l.id
  LEFT JOIN occurrences o ON o.id=l.id AND o.scope_id=l.room_id AND o.media_file_id=l.file_id
  LEFT JOIN public.profile p ON p.entity_id=l.owner LEFT JOIN public.file f ON f.id=l.file_id OFFSET 0
 ) r;
END $$;
REVOKE ALL ON FUNCTION public.matrix_media_access(uuid,uuid[]) FROM PUBLIC;
