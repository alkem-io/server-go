-- 034 T002: preserve ordinary admission and the existing CONTENT slot on all boards.
-- A failed version retains the old scalar data. Once mixed lists are authored, use a compatible server.
ALTER TABLE public.post ADD COLUMN allowed_response_types text[] NOT NULL DEFAULT '{}';
INSERT INTO public.fact_type(fact_id,entity_type,value_kind) VALUES ('board_framing','post','string');
UPDATE public.attribute_type SET allowed_post_kinds=ARRAY['poll','task_board']::public.authz_entity_kind[]
WHERE namespace='core' AND name='poll_option';
UPDATE public.attribute_type SET value_schema=jsonb_set(value_schema,'{properties,framing_kind}','{"type":"string"}')
WHERE namespace='post' AND name='published.v1';
UPDATE public.attribute_type SET value_schema=jsonb_set(value_schema,'{properties,ordinary}',
  '{"type":"object","properties":{"display_name":{"type":"string"},"description":{"type":"string"}},"additionalProperties":false}')
WHERE namespace='post_kind' AND name='form_response_defaults';

DO $$
DECLARE invalid_policies bigint; invalid_boards bigint; bad_facts bigint; board_count bigint;
BEGIN
  WITH policies AS (
    SELECT content_kind,response_kind,response_policy->'allowed_document_types' AS subtypes FROM public.post
  )
  SELECT count(*) INTO invalid_policies
  FROM policies p CROSS JOIN public.entity_type_config config
  WHERE config.entity_type='document' AND (
    p.response_kind NOT IN ('text','link','task','document','form_response') OR
    (p.response_kind='form_response' AND p.content_kind<>'form') OR
    (p.content_kind='form' AND p.response_kind IS DISTINCT FROM 'form_response') OR
    (p.response_kind IS DISTINCT FROM 'document' AND p.subtypes IS NOT NULL) OR
    (p.response_kind='document' AND CASE WHEN jsonb_typeof(p.subtypes)='array' THEN
      jsonb_array_length(p.subtypes)=0 OR EXISTS (
        SELECT FROM jsonb_array_elements(p.subtypes) v
        WHERE jsonb_typeof(v)<>'string' OR NOT COALESCE(config.options->'document_types' ? (v#>>'{}'),false)
          OR (v#>>'{}') NOT IN ('excalidraw','richtext','office_text','office_sheet','office_slides','office_drawing','pdf')
      ) OR jsonb_array_length(p.subtypes)<>(SELECT count(DISTINCT v) FROM jsonb_array_elements(p.subtypes) v)
    ELSE true END)
  );

  WITH boards AS (
    SELECT p.id,p.response_kind,p.settings,p.response_defaults,
      (SELECT count(*) FROM public.document d JOIN public.entity e USING(id)
       WHERE e.parent_id=p.id AND d.role='content') AS content_documents,
      (SELECT count(*) FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id
       WHERE s.owner_entity_id=p.id AND a.namespace='core' AND a.name='stage') AS column_sets
    FROM public.post p WHERE p.content_kind='task_board'
  )
  SELECT count(*), count(*) FILTER (WHERE
    b.content_documents>1 OR b.column_sets<>1 OR b.response_kind IS NULL OR b.response_kind NOT IN ('text','task') OR
    b.settings<>'{}'::jsonb OR b.response_defaults ? 'questions' OR
    EXISTS (SELECT FROM public.entity_reference r WHERE r.owner_entity_id=b.id AND r.role='item') OR
    EXISTS (SELECT FROM public.gallery_item g WHERE g.owner_entity_id=b.id) OR
    EXISTS (SELECT FROM public.link l JOIN public.attribute_type a ON a.id=l.role WHERE l.owner_entity_id=b.id
            AND a.namespace='core.link_role' AND a.name IN ('cta','item')) OR
    EXISTS (SELECT FROM public.choice_set s JOIN public.attribute_type a ON a.id=s.attribute_type_id
            WHERE s.owner_entity_id=b.id AND a.namespace='core' AND a.name='poll_option') OR
    EXISTS (SELECT FROM public.entity e JOIN public.post c USING(id) JOIN public.choice ch ON ch.id=c.stage_id
            JOIN public.choice_set cs ON cs.id=ch.choice_set_id JOIN public.attribute_type a ON a.id=cs.attribute_type_id
            WHERE e.parent_id=b.id
              AND (cs.owner_entity_id IS DISTINCT FROM b.id OR (a.namespace,a.name)<>('core','stage')))
  ) INTO board_count, invalid_boards FROM boards b;
  IF invalid_policies<>0 OR invalid_boards<>0 THEN
    RAISE EXCEPTION '034 upgrade preimages invalid: policies %, boards %',invalid_policies,invalid_boards;
  END IF;

  INSERT INTO public.entity_fact(entity_id,entity_type,fact_id,value)
  SELECT p.id,'post','board_framing',ROW('string',NULL,NULL,
    CASE WHEN EXISTS (SELECT FROM public.document d JOIN public.entity e USING(id)
                      WHERE e.parent_id=p.id AND d.role='content')
      THEN 'document' ELSE 'text' END)::public.authz_scalar
  FROM public.post p WHERE p.content_kind='task_board';
  SELECT count(*) INTO bad_facts
  FROM public.post p
  FULL JOIN (SELECT entity_id,state FROM public.entity_fact WHERE fact_id='board_framing') f ON f.entity_id=p.id
  WHERE CASE WHEN p.content_kind='task_board' THEN f.state IS DISTINCT FROM
    CASE WHEN EXISTS (SELECT FROM public.document d JOIN public.entity e USING(id)
                      WHERE e.parent_id=p.id AND d.role='content')
      THEN 'document' ELSE 'text' END
    ELSE f.entity_id IS NOT NULL END;
  IF bad_facts<>0 THEN
    RAISE EXCEPTION '034 board framing mismatch: expected % boards, % mismatches',board_count,bad_facts;
  END IF;

END $$;

-- 034 T002 itemized AC20 removals. Go's admitted create/reparent paths now own AKP01–04.
DROP TRIGGER post_response ON public.post;
DROP TRIGGER post_document_policy ON public.post;
DROP FUNCTION public.trg_post_response();
DROP FUNCTION public.trg_post_document_policy();

UPDATE public.post p
SET allowed_response_types=CASE p.response_kind
    WHEN 'text' THEN ARRAY['post']
    WHEN 'link' THEN ARRAY['link']
    WHEN 'task' THEN ARRAY['task']
    WHEN 'document' THEN ARRAY(
      SELECT CASE subtype WHEN 'excalidraw' THEN 'whiteboard' WHEN 'richtext' THEN 'memo'
                          ELSE 'collabora_document' END
      FROM jsonb_array_elements_text(p.response_policy->'allowed_document_types') WITH ORDINALITY AS d(subtype,position)
      ORDER BY position)
  END,
  response_policy=CASE WHEN p.response_kind='document' THEN
    (p.response_policy-'allowed_document_types') || COALESCE((
      SELECT jsonb_build_object('allowed_document_types',office.subtypes)
      FROM (SELECT array_agg(subtype ORDER BY position) AS subtypes
        FROM jsonb_array_elements_text(p.response_policy->'allowed_document_types') WITH ORDINALITY AS d(subtype,position)
        WHERE subtype NOT IN ('excalidraw','richtext')) office
      WHERE office.subtypes<>ARRAY['office_text','office_sheet','office_slides','office_drawing','pdf']
    ),'{}'::jsonb) ELSE p.response_policy END
WHERE p.response_kind IS NOT NULL AND p.response_kind<>'form_response';

CREATE OR REPLACE FUNCTION public.post_subtree_check(p_root uuid) RETURNS void LANGUAGE plpgsql AS $$
DECLARE n record; maxd integer; d integer;
BEGIN
  SELECT h.max_depth INTO maxd FROM entity_type_allowed_hierarchy h WHERE h.parent_type = 'post' AND h.child_type = 'post';
  FOR n IN SELECT p.id, p.stage_id FROM entity_subtree(p_root) x JOIN post p ON p.id = x.id LOOP
    PERFORM post_stage_check(n.id, n.stage_id);
    IF maxd IS NOT NULL THEN
      WITH RECURSIVE up AS (
        SELECT e.id, e.parent_id, e.entity_type, 1 AS depth FROM entity e WHERE e.id = (SELECT parent_id FROM entity WHERE id = n.id)
        UNION ALL
        SELECT e.id, e.parent_id, e.entity_type, up.depth + 1 FROM entity e JOIN up ON e.id = up.parent_id
        WHERE up.entity_type = 'post' AND up.parent_id <> up.id -- walks stop where parent_id = id
      ) SELECT count(*) INTO d FROM up WHERE entity_type = 'post';
      IF d > maxd THEN RAISE EXCEPTION 'max nesting depth % for post % after move', maxd, n.id USING ERRCODE='AKH04'; END IF;
    END IF;
  END LOOP;
END $$;
DROP FUNCTION public.post_response_check(uuid,public.authz_entity_kind);
ALTER TABLE public.post DROP COLUMN response_kind;

-- 034 authorization: the creator grants 293-296 (stamped #297-#300) lose task_board from their kind list (predicate 107).
-- A board keeps them through its board_framing unless that is form (grants 415-418, condition 104 on post/task_board),
-- as legacy drops a FORM callout creator's rights (callout.service.authorization.ts:283-309). A form-framed board takes
-- its own withdrawal (419, condition 105) and READ_RESPONSES rows (420-422, conditions 106-108). These rows read
-- board_framing, written above.
UPDATE public.predicate SET "values"=ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar] WHERE id=107;
INSERT INTO public.condition_group (id) VALUES (104),(105),(106),(107),(108);
INSERT INTO public.predicate (id,group_id,node,edge,fact,"values") VALUES
 (240,104,'edge','auth_source','entity_type',ARRAY[ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'knowledge_base')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar]),
 (241,104,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (242,104,'self',DEFAULT,'board_framing',ARRAY[ROW('string',NULL,NULL,'text')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'cta')::public.authz_scalar,ROW('string',NULL,NULL,'gallery')::public.authz_scalar,ROW('string',NULL,NULL,'poll')::public.authz_scalar,ROW('string',NULL,NULL,'contributors')::public.authz_scalar,ROW('string',NULL,NULL,'spaces')::public.authz_scalar]),
 (243,105,'edge','auth_source','board_framing',ARRAY[ROW('string',NULL,NULL,'form')::public.authz_scalar]),
 (244,105,'edge','auth_source','entity_kind',ARRAY[ROW('string',NULL,NULL,'task_board')::public.authz_scalar]),
 (245,105,'edge','platform_child','entity_type',ARRAY[ROW('string',NULL,NULL,'user')::public.authz_scalar,ROW('string',NULL,NULL,'organization')::public.authz_scalar,ROW('string',NULL,NULL,'service_actor')::public.authz_scalar,ROW('string',NULL,NULL,'guest')::public.authz_scalar,ROW('string',NULL,NULL,'parked_actor')::public.authz_scalar,ROW('string',NULL,NULL,'space')::public.authz_scalar,ROW('string',NULL,NULL,'document')::public.authz_scalar,ROW('string',NULL,NULL,'template')::public.authz_scalar,ROW('string',NULL,NULL,'membership_request')::public.authz_scalar,ROW('string',NULL,NULL,'forum')::public.authz_scalar,ROW('string',NULL,NULL,'messaging')::public.authz_scalar,ROW('string',NULL,NULL,'ai_server')::public.authz_scalar,ROW('string',NULL,NULL,'licensing')::public.authz_scalar,ROW('string',NULL,NULL,'anonymous')::public.authz_scalar]),
 (246,106,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (247,106,'self',DEFAULT,'board_framing',ARRAY[ROW('string',NULL,NULL,'form')::public.authz_scalar]),
 (248,106,'self',DEFAULT,'response_readers',ARRAY[ROW('string',NULL,NULL,'admin')::public.authz_scalar,ROW('string',NULL,NULL,'member')::public.authz_scalar]),
 (249,107,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (250,107,'self',DEFAULT,'board_framing',ARRAY[ROW('string',NULL,NULL,'form')::public.authz_scalar]),
 (251,107,'self',DEFAULT,'response_readers',ARRAY[ROW('string',NULL,NULL,'member')::public.authz_scalar]),
 (252,108,'edge','root','allow_platform_support_as_admin',ARRAY[ROW('boolean','true',NULL,NULL)::public.authz_scalar]),
 (253,108,'edge','root','visibility',ARRAY[ROW('string',NULL,NULL,'active')::public.authz_scalar,ROW('string',NULL,NULL,'demo')::public.authz_scalar,ROW('string',NULL,NULL,'inactive')::public.authz_scalar]),
 (254,108,'self',DEFAULT,'board_framing',ARRAY[ROW('string',NULL,NULL,'form')::public.authz_scalar]),
 (255,108,'self',DEFAULT,'response_readers',ARRAY[ROW('string',NULL,NULL,'admin')::public.authz_scalar,ROW('string',NULL,NULL,'member')::public.authz_scalar]);
INSERT INTO public.grant_rule (id,target_type,target_kind,target_id,criterion,privilege,cascade,condition) VALUES
 (415,'post','task_board',DEFAULT,38,'CREATE','true',104),
 (416,'post','task_board',DEFAULT,38,'READ','true',104),
 (417,'post','task_board',DEFAULT,38,'UPDATE','true',104),
 (418,'post','task_board',DEFAULT,38,'DELETE','true',104),
 (419,'post','form_response',DEFAULT,38,'DELETE','false',105),
 (420,'post','task_board',DEFAULT,52,'READ_RESPONSES','false',106),
 (421,'post','task_board',DEFAULT,43,'READ_RESPONSES','false',107),
 (422,'post','task_board',DEFAULT,7,'READ_RESPONSES','false',108);
