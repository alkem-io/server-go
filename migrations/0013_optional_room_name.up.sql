-- A room's name is optional: clients name an unnamed room from its other members, so its topic and photo can stay
-- when its name is cleared. Every other profile keeps a name. The profile carries its entity's type, held equal to the
-- entity's by a composite foreign key, as entity_fact does; it cascades updates because parking and restoring an actor
-- change the entity's type and keep its profile. The entity factory writes the type.
ALTER TABLE public.profile ADD COLUMN entity_type public.authz_entity_type;
UPDATE public.profile p SET entity_type=e.entity_type,updated_at=p.updated_at FROM public.entity e WHERE e.id=p.entity_id;
ALTER TABLE public.profile
  ALTER COLUMN entity_type SET NOT NULL,
  ALTER COLUMN display_name DROP NOT NULL,
  DROP CONSTRAINT profile_entity_id_fkey,
  ADD CONSTRAINT ck_profile_display_name_required CHECK (display_name IS NOT NULL OR entity_type = 'room'),
  ADD CONSTRAINT profile_entity_id_entity_type_fkey FOREIGN KEY (entity_id, entity_type)
    REFERENCES public.entity(id, entity_type) ON UPDATE CASCADE ON DELETE CASCADE;
CREATE OR REPLACE FUNCTION public.create_entity_with_profile(p_type public.authz_entity_type, p_parent uuid, p_handle text, p_display_name text, p_tagline text DEFAULT NULL, p_description text DEFAULT NULL, p_created_by uuid DEFAULT NULL, p_doc_type public.authz_entity_kind DEFAULT NULL, p_id uuid DEFAULT NULL, p_detail jsonb DEFAULT NULL, p_created_at timestamptz DEFAULT now())
RETURNS uuid LANGUAGE plpgsql SECURITY INVOKER SET search_path=pg_catalog,public,pg_temp AS $$
DECLARE v_id uuid := COALESCE(p_id,uuidv7()); detail_table text; detail_columns text; detail_value jsonb;
BEGIN
  INSERT INTO entity(id,entity_type,parent_id,handle,created_by,created_at)
    VALUES(v_id,p_type,p_parent,mint_entity_handle(p_type,p_parent,p_display_name,
      CASE WHEN p_detail IS NULL THEN p_doc_type ELSE (p_detail->>'doc_type')::public.authz_entity_kind END,p_handle),
      p_created_by,p_created_at);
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
