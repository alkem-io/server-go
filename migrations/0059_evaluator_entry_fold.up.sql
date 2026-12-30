-- Resolve the bound subject once and let the native evaluator normalize its demands.
CREATE OR REPLACE FUNCTION public.authz_subject_of(p_requester uuid,p_effective uuid)
RETURNS public.authz_subject LANGUAGE plpgsql STABLE AS $$
DECLARE result_ public.authz_subject; mask_ public.authz_delegation_mask;
BEGIN
  IF p_requester IS NULL OR p_effective IS NULL THEN
    RAISE EXCEPTION 'bound acting identity required' USING ERRCODE='AKZ01';
  END IF;
  result_ := public.authz_subject_row(p_effective);
  IF result_.actor IS NULL THEN
    RAISE EXCEPTION 'authorization requires a declared evaluated actor' USING ERRCODE='AKZ01';
  END IF;
  IF p_requester<>p_effective OR NOT result_.live THEN
    IF NOT EXISTS (
      SELECT FROM public.entity e JOIN public.entity_type_config c USING(entity_type)
      WHERE e.id=p_requester AND c.is_actor
    ) THEN
      RAISE EXCEPTION 'authorization requires a declared requester actor' USING ERRCODE='AKZ01';
    END IF;
    IF NOT public.actor_acts_for(p_requester,p_effective) THEN
      mask_ := public.delegation_grant_for(p_requester,p_effective);
      IF mask_ IS NOT DISTINCT FROM NULL THEN
        RAISE EXCEPTION 'bound acting identity is not admitted'
          USING ERRCODE='42501',DETAIL='authz_acting_admission_denied';
      END IF;
      result_.mask := mask_;
    END IF;
  END IF;
  RETURN result_;
END $$;

CREATE OR REPLACE FUNCTION public.authz_evaluate(p_demands public.authz_demand[],
  p_proofs boolean DEFAULT false) RETURNS SETOF public.authz_decision
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path=pg_catalog,public AS $$
BEGIN
  IF p_proofs IS NOT FALSE THEN
    RAISE EXCEPTION USING ERRCODE=CASE WHEN p_proofs THEN '0A000' ELSE '22023' END,
      MESSAGE=CASE WHEN p_proofs THEN 'authorization proofs require access inspection'
        ELSE 'authorization evaluation mode is required' END;
  END IF;
  RETURN QUERY SELECT r.* FROM public.authz_native_check(
    public.authz_subject_of(public.bound_requester(),public.bound_actor()),p_demands,false) r;
END $$;

CREATE OR REPLACE FUNCTION public.authz_file_access(p_files uuid[],p_admin boolean,
  p_owner uuid DEFAULT NULL,p_slot text DEFAULT NULL)
RETURNS TABLE(accesses public.authz_file_access_row[],owner_readable boolean,matches bigint)
LANGUAGE plpgsql STABLE SECURITY INVOKER SET search_path=pg_catalog,public SET plan_cache_mode=force_generic_plan AS $$
DECLARE
  binding_ public.authz_binding := ROW(public.bound_requester(),public.bound_actor(),NULL)::public.authz_binding;
  face_ boolean := p_slot IN ('avatar','banner','banner_wide','card');
BEGIN
  IF p_admin IS NULL THEN
    RAISE EXCEPTION 'file access mode is required' USING ERRCODE='22023';
  END IF;
  -- one keyed owner/slot read for both checks.
  -- The plan is reused across file IDs. The same statement resolves the scoped name and byte proofs.
  RETURN QUERY WITH files AS MATERIALIZED (
    SELECT id,bucket_id,created_by,owner_entity_id FROM public.file WHERE id=ANY(p_files)
  ), refs AS MATERIALIZED (
    -- the file's one owner is the owner the file read permission reads.
    SELECT f.id AS file_id,f.owner_entity_id AS owner_id FROM files f WHERE f.owner_entity_id IS NOT NULL
  ), faces AS MATERIALIZED (
    SELECT p.entity_id AS owner_id,v.slot,v.file_id
    FROM (SELECT r.owner_id FROM refs r UNION SELECT p_owner WHERE face_) s
    JOIN LATERAL (SELECT p.entity_id,p.avatar_file_id,p.banner_file_id,p.banner_wide_file_id,p.card_file_id
      FROM public.profile p WHERE p.entity_id=s.owner_id OFFSET 0) p ON true
    CROSS JOIN LATERAL (VALUES ('avatar',p.avatar_file_id),('banner',p.banner_file_id),
      ('banner_wide',p.banner_wide_file_id),('card',p.card_file_id)) v(slot,file_id)
    WHERE v.file_id=ANY(p_files)
  ), owner_proofs AS MATERIALIZED (
    SELECT r.file_id,r.owner_id,v.privilege FROM refs r
    CROSS JOIN LATERAL (SELECT 'READ'::public.authz_privilege privilege
      UNION ALL SELECT 'READ_META' WHERE EXISTS (
        SELECT FROM faces p WHERE p.owner_id=r.owner_id AND p.file_id=r.file_id)) v
  ), scope AS (
    SELECT 'READ'::public.authz_privilege privilege WHERE p_owner IS NOT NULL
    UNION ALL SELECT 'READ_META' WHERE p_owner IS NOT NULL AND face_
  ), demands AS (
    SELECT o.owner_id AS target,o.privilege FROM owner_proofs o
    UNION ALL SELECT f.bucket_id,'FILE_DELETE' FROM files f WHERE p_admin
    UNION ALL SELECT p_owner,s.privilege FROM scope s
  ), answers AS MATERIALIZED (
    SELECT d.* FROM public.authz_evaluate(ARRAY(
      SELECT ROW(d.target,d.privilege)::public.authz_demand FROM demands d),false) d
  ), occurrences AS (
    SELECT p.owner_id FROM faces p WHERE p.owner_id=p_owner AND p.file_id=p_files[1] AND p.slot=p_slot
    UNION ALL SELECT d.id FROM public.document d WHERE d.id=p_owner AND p_slot='preview' AND d.preview_file_id=p_files[1]
    UNION ALL SELECT g.id FROM public.gallery_item g WHERE g.owner_entity_id=p_owner AND g.file_id=p_files[1] AND p_slot='gallery'
    UNION ALL SELECT r.owner_id FROM refs r WHERE r.owner_id=p_owner AND r.file_id=p_files[1] AND p_slot='attachment'
    UNION ALL SELECT m.id FROM public.message m WHERE m.scope_id=p_owner AND m.media_file_id=p_files[1] AND p_slot='media'
    UNION ALL SELECT d.id FROM public.document d WHERE d.id=p_owner AND p_slot='content' AND d.content_file_id=p_files[1]
    UNION ALL SELECT l.id FROM public.link l WHERE l.owner_entity_id=p_owner AND l.file_id=p_files[1] AND p_slot='link'
    UNION ALL SELECT a.id FROM public.attestation a WHERE a.subject_entity_id=p_owner AND a.payload_file_id=p_files[1] AND p_slot='payload'
  ), readable_files AS (
    SELECT DISTINCT o.file_id FROM owner_proofs o JOIN answers d
      ON d.target=o.owner_id AND d.privilege=o.privilege AND d.allowed
  ), access_rows AS (
    SELECT f.id,
      -- the creator reads their own live file, owned or not, after any grace, as themself or
      -- fully delegated (no act-as mask; the evaluator call above admits the pair). Only a creator match tests delegation.
      rf.file_id IS NOT NULL OR COALESCE(binding_.effective=f.created_by AND (binding_.requester=binding_.effective
        OR public.actor_acts_for(binding_.requester,binding_.effective)),false) AS can_read,
      COALESCE(binding_.effective=f.created_by,false) OR adm.target IS NOT NULL AS can_metadata,
      adm.target IS NOT NULL AS can_admin
    FROM files f LEFT JOIN readable_files rf ON rf.file_id=f.id
    LEFT JOIN answers adm ON adm.target=f.bucket_id AND adm.privilege='FILE_DELETE' AND adm.allowed
  )
  SELECT ARRAY(SELECT ROW(r.id,r.can_read,r.can_metadata,r.can_admin)::public.authz_file_access_row
    FROM access_rows r ORDER BY r.id),
    COALESCE((SELECT bool_or(d.allowed AND d.target=p_owner AND d.privilege IN(SELECT s.privilege FROM scope s))
      FROM answers d),false),
    (SELECT count(*) FROM occurrences);
END $$;

CREATE OR REPLACE FUNCTION public.authz_public_read(p_targets uuid[])
RETURNS TABLE(target uuid,allowed boolean)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public AS $$
DECLARE
  binding_ public.authz_binding := ROW(public.bound_requester(),public.bound_actor(),NULL)::public.authz_binding;
  demands_ public.authz_demand[];
  privilege_ public.authz_privilege;
BEGIN
  IF p_targets IS NULL OR (cardinality(p_targets)>0 AND array_ndims(p_targets)<>1) THEN
    RAISE EXCEPTION 'invalid public-read targets' USING ERRCODE='22023';
  END IF;
  SELECT (array_agg(e.id))[1],c.authz_public_annotation INTO binding_.evaluated,privilege_
  FROM public.entity_type_config c
  CROSS JOIN LATERAL (
    SELECT n.id FROM public.entity n WHERE n.entity_type=c.entity_type LIMIT 2
  ) e
  WHERE c.is_actor AND c.authz_public_annotation IS NOT NULL
  GROUP BY c.authz_public_annotation HAVING count(*)=1;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'public authorization annotation is not declared' USING ERRCODE='0A000';
  END IF;
  SELECT COALESCE(array_agg(ROW(t.id,privilege_)::public.authz_demand),
    '{}'::public.authz_demand[]) INTO demands_ FROM unnest(p_targets) t(id);
  PERFORM public.authz_subject_of(binding_.requester,binding_.effective);
  RETURN QUERY SELECT r.target,r.allowed FROM public.authz_native_check(
    public.authz_subject_row(binding_.evaluated),demands_,false) r;
END $$;

CREATE OR REPLACE FUNCTION public.file_read_set(p_actor uuid,p_files uuid[])
RETURNS TABLE(id uuid,can_read boolean) LANGUAGE plpgsql STABLE SECURITY INVOKER
SET search_path=pg_catalog,public AS $$
BEGIN
  IF p_actor IS DISTINCT FROM public.bound_actor() THEN
    RAISE EXCEPTION 'alternate file-read identity is not admitted' USING ERRCODE='0A000';
  END IF;
  RETURN QUERY SELECT r.id,r.can_read
  FROM public.authz_file_access(p_files,false) a
  CROSS JOIN LATERAL unnest(a.accesses) r;
END $$;

CREATE OR REPLACE FUNCTION public.file_access_set(p_actor uuid,p_files uuid[])
RETURNS TABLE(id uuid,can_read boolean,can_read_upload_metadata boolean,can_admin boolean)
LANGUAGE plpgsql STABLE SECURITY INVOKER SET search_path=pg_catalog,public AS $$
BEGIN
  IF p_actor IS DISTINCT FROM public.bound_actor() THEN
    RAISE EXCEPTION 'alternate file-access identity is not admitted' USING ERRCODE='0A000';
  END IF;
  RETURN QUERY SELECT r.id,r.can_read,r.can_read_upload_metadata,r.can_admin
  FROM public.authz_file_access(p_files,true) a
  CROSS JOIN LATERAL unnest(a.accesses) r;
END $$;

REVOKE ALL ON FUNCTION public.authz_subject_of(uuid,uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.authz_evaluate(public.authz_demand[],boolean) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.authz_file_access(uuid[],boolean,uuid,text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.authz_public_read(uuid[]) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.file_read_set(uuid,uuid[]) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.file_access_set(uuid,uuid[]) FROM PUBLIC;

DROP FUNCTION public.authz_evaluate_bound(public.authz_binding,public.authz_demand[],boolean);
DROP FUNCTION public.authz_demands(public.authz_demand[]);
