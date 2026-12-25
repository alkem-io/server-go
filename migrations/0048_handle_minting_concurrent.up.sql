-- Handle minting (server-go#236): two entities with the same display name created at the same moment no longer refuse
-- the second one. mint_handle reads each window of candidates as one keyed set and doubles the window past earlier
-- collisions, where it probed one candidate per statement (250 same-title posts under one parent took 5.4 s, the next 250
-- 17 s). create_entity_with_profile inserts a minted handle with ON CONFLICT DO NOTHING on uq_entity_handle and mints
-- again when a concurrent creation committed that handle after it was read; a supplied handle that is taken still fails
-- on uq_entity_handle. Same answers otherwise: the first free candidate in the same order.
CREATE OR REPLACE FUNCTION mint_handle(p_type public.authz_entity_type,p_parent uuid,p_display_name text) RETURNS text LANGUAGE plpgsql AS $$
DECLARE candidates text[]; taken text[]; candidate text; n integer:=0;
BEGIN
 IF current_setting('transaction_isolation')<>'read committed' THEN RAISE EXCEPTION 'handle minting requires read committed' USING ERRCODE='AKN04'; END IF;
 IF p_parent IS NULL THEN RAISE EXCEPTION 'handle parent required' USING ERRCODE='AKN03'; END IF;
 IF NOT EXISTS(SELECT FROM entity WHERE id=p_parent) THEN RAISE EXCEPTION 'handle parent context missing' USING ERRCODE='AKN03'; END IF;
 LOOP -- each window of candidates is read as one keyed set, and the window doubles past earlier collisions
  candidates:=ARRAY(SELECT handle_candidate(p_display_name,i) FROM generate_series(n,2*n+15) i); n:=2*n+16;
  taken:=ARRAY(SELECT handle FROM entity WHERE entity_type=p_type AND parent_id=p_parent AND handle=ANY(candidates) UNION ALL
   SELECT handle FROM entity WHERE entity_type=p_type AND handle=ANY(candidates) AND p_type IN ('virtual_contributor','innovation_pack','innovation_hub'));
  FOREACH candidate IN ARRAY candidates LOOP
   IF candidate<>ALL(taken) AND handle_allowed(p_type,p_parent,candidate) THEN RETURN candidate; END IF; END LOOP;
 END LOOP;
END $$;

CREATE OR REPLACE FUNCTION create_entity_with_profile(p_type public.authz_entity_type, p_parent uuid, p_handle text, p_display_name text, p_tagline text DEFAULT NULL, p_description text DEFAULT NULL, p_created_by uuid DEFAULT NULL, p_doc_type public.authz_entity_kind DEFAULT NULL, p_id uuid DEFAULT NULL, p_detail jsonb DEFAULT NULL, p_created_at timestamptz DEFAULT now())
RETURNS uuid LANGUAGE plpgsql SECURITY INVOKER SET search_path=pg_catalog,public,pg_temp AS $$
DECLARE v_id uuid := COALESCE(p_id,uuidv7()); detail_table text; detail_columns text; detail_value jsonb;
BEGIN
  LOOP -- a minted handle that a concurrent creation committed after this mint read it is minted again, not refused
    INSERT INTO entity(id,entity_type,parent_id,handle,created_by,created_at)
      VALUES(v_id,p_type,p_parent,mint_entity_handle(p_type,p_parent,p_display_name,
        CASE WHEN p_detail IS NULL THEN p_doc_type ELSE (p_detail->>'doc_type')::public.authz_entity_kind END,p_handle),
        p_created_by,p_created_at) ON CONFLICT (entity_type,parent_id,handle) WHERE handle IS NOT NULL DO NOTHING;
    EXIT WHEN FOUND; IF p_handle IS NOT NULL THEN RAISE unique_violation USING CONSTRAINT='uq_entity_handle', TABLE='entity'; END IF; END LOOP;
  -- entity creation writes its fact rows from the fact_type defaults.
  INSERT INTO entity_fact(entity_id,entity_type,fact_id,machine,value)
    SELECT v_id,p_type,f.fact_id,f.machine,f.default_value FROM fact_type f
    WHERE f.entity_type=p_type AND NOT (f.default_value IS NULL);
  INSERT INTO profile (entity_id, entity_type, display_name, tagline, description) SELECT v_id, p_type, p_display_name, p_tagline, p_description
  FROM entity_type_config WHERE entity_type = p_type AND (requires_profile OR num_nonnulls(p_display_name, p_tagline, p_description) > 0);
  -- an entity of a type with a default bucket gets its own bucket,
  -- its limits copied from that default.
  INSERT INTO storage_bucket(entity_id,allowed_mime,max_file_size)
    SELECT v_id,c.default_allowed_mime,(c.options#>>'{storage,default_bucket,max_file_size}')::bigint
    FROM entity_type_config c WHERE c.entity_type=p_type AND c.options#>'{storage,default_bucket}' IS NOT NULL;
  IF p_detail IS NOT NULL THEN
    SELECT c.specialization_table INTO STRICT detail_table FROM entity_type_config c WHERE c.entity_type=p_type;
    IF detail_table IS NOT NULL THEN
      detail_value:=p_detail||jsonb_build_object('id',v_id,'entity_type',p_type);
      SELECT string_agg(quote_ident(key),',' ORDER BY key) INTO detail_columns FROM jsonb_object_keys(detail_value) key;
      EXECUTE format('INSERT INTO public.%1$I (%2$s) SELECT %2$s FROM jsonb_populate_record(NULL::public.%1$I,$1)',
        detail_table,detail_columns) USING detail_value;
    END IF;
  END IF;
  RETURN v_id;
END $$;
