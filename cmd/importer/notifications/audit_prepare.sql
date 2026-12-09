-- OPS-ANON-AUDIT-DETAILS: keep the original admission checks on rows considered for import.
CREATE TEMP TABLE import_audit_refusals ON COMMIT DROP AS
 SELECT id,refusal FROM jsonb_to_recordset($1::jsonb->'audit') a(id uuid,refusal text) WHERE refusal IS NOT NULL;
CREATE TEMP TABLE import_audits(id uuid PRIMARY KEY,created_at timestamptz NOT NULL,initiator uuid,subject uuid NOT NULL,
 initiator_role text NOT NULL,source_outcome text NOT NULL,failure_reason text,source_correlation uuid,payload jsonb NOT NULL,
 outcome text NOT NULL,correlation uuid,partners bigint,partner_subject uuid,initiator_absent boolean NOT NULL,subject_absent boolean NOT NULL,
 CHECK(outcome<>'completed' OR (partners=1 AND partner_subject IS NOT DISTINCT FROM subject)),
 CHECK(jsonb_typeof(payload)='object' AND payload-ARRAY['old_email','new_email','reason','approver']='{}')) ON COMMIT DROP;
INSERT INTO import_audits SELECT * FROM jsonb_to_recordset($1::jsonb->'audit') a(id uuid,created_at timestamptz,initiator uuid,subject uuid,
 initiator_role text,source_outcome text,failure_reason text,source_correlation uuid,payload jsonb,outcome text,correlation uuid,
 partners bigint,partner_subject uuid,initiator_absent boolean,subject_absent boolean)
 WHERE NOT EXISTS(SELECT FROM import_audit_refusals r WHERE r.id=a.id);
-- A legacy writer that records no details.action (role, resource,
-- configuration, account deletion, MCP, Matrix session, second factor) records the action as its outcome;
-- the password writer records only that the password changed.
CREATE TEMP TABLE import_audit_history ON COMMIT DROP AS
 WITH source_rows AS (
  SELECT h.*,CASE WHEN h.category='account_deletion' THEN 'actor_parked' ELSE h.category END target_category,
   COALESCE(NULLIF(h.payload->>'action',''),CASE
    WHEN h.category<>'password_change' THEN h.outcome
    WHEN h.outcome='observed' AND h.user_subject IS NOT NULL THEN h.category
   END) action
  FROM jsonb_to_recordset($1::jsonb->'history') h(id uuid,category text,created_at timestamptz,initiator uuid,
   user_subject uuid,org_subject uuid,initiator_role text,outcome text,correlation uuid,payload jsonb,
   initiator_absent boolean,user_subject_absent boolean))
 -- An organisation-subject row has the
 -- organisation as subject_id; a row that also names a user (organization_administration) keeps it in the payload.
 SELECT h.*,COALESCE(org_subject,user_subject) subject,CASE
  WHEN NOT (c.options->'audit_categories' ? h.target_category) THEN 'undeclared_category'
  WHEN action IS NULL THEN 'unmapped_action' END reason
 FROM source_rows h CROSS JOIN entity_type_config c WHERE c.entity_type='platform';

CREATE TEMP TABLE import_missing_users ON COMMIT DROP AS
 SELECT DISTINCT r.id,'legacy audit actor absent'::text reason FROM (
  SELECT a.initiator,a.initiator_absent,a.subject,a.subject_absent FROM import_audits a
  UNION ALL
  SELECT a.initiator,a.initiator_absent,a.subject,a.user_subject_absent AND a.org_subject IS NULL FROM import_audit_history a WHERE reason IS NULL
 ) a CROSS JOIN LATERAL (VALUES(a.initiator,a.initiator_absent),(a.subject,a.subject_absent)) r(id,absent)
 WHERE r.absent AND r.id IS NOT NULL;
