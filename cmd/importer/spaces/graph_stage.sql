DROP TABLE IF EXISTS pg_temp.import_b_space;
CREATE TEMP TABLE import_b_space ON COMMIT DROP AS
 SELECT s.*,NULL::uuid target_id,NULL::uuid target_parent_id,NULL::uuid authoring_scope_id,
 CASE WHEN s.profile_id IS NULL THEN 'missing_profile'
      WHEN s.created_at IS NULL OR s.updated_at IS NULL OR nullif(btrim(s.handle),'') IS NULL THEN 'missing_space_core'
      WHEN s.source_table='space' AND s.parent_id IS NULL AND a.id IS NULL THEN 'missing_host_account'
      WHEN s.source_table='template_content_space' AND s.parent_id IS NULL AND t.id IS NULL THEN 'missing_body_template'
      WHEN s.facts->>'parent_rights_policy' IS NULL OR s.facts->>'membership_policy' IS NULL OR
           s.facts->>'allow_subspaces' IS NULL OR s.facts->>'allow_callouts' IS NULL OR
           s.facts->>'inherit_membership' IS NULL THEN 'missing_space_facts' END refusal
 FROM jsonb_to_recordset($1::jsonb) s(source_table text,id uuid,row_id integer,parent_id uuid,account_id uuid,created_at timestamptz,
  updated_at timestamptz,handle text,sort_order integer,pinned boolean,profile_id uuid,promote boolean,template_id uuid,title_changed boolean,
  facts jsonb,settings jsonb,trusted_orgs jsonb,source_mime text,source_max_file_size bigint)
 LEFT JOIN account a ON a.id=s.account_id LEFT JOIN template t ON t.id=s.template_id;
