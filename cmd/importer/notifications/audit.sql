DO $body$ BEGIN
 IF EXISTS(SELECT FROM import_audits a WHERE NOT EXISTS(SELECT FROM entity e WHERE e.id=a.subject)) THEN
  RAISE EXCEPTION 'audit subject has no loaded canonical entity' USING ERRCODE='23503';
 END IF;
END $body$;
INSERT INTO audit_entry(id,category,action,initiator_id,effective_actor_id,subject_id,initiator_role,outcome,payload,correlation_id,created_at)
 SELECT id,'email_change','email_change',initiator,initiator,subject,initiator_role,outcome,payload,correlation,created_at FROM import_audits;

UPDATE import_audit_history h SET reason='unmapped_actor'
 WHERE h.reason IS NULL AND (
  (h.initiator IS NOT NULL AND NOT EXISTS(SELECT FROM entity e WHERE e.id=h.initiator)) OR
  (h.subject IS NOT NULL AND NOT EXISTS(SELECT FROM entity e WHERE e.id=h.subject)));
INSERT INTO audit_entry(id,category,action,initiator_id,effective_actor_id,subject_id,initiator_role,outcome,payload,correlation_id,created_at)
 SELECT id,target_category,action,initiator,initiator,subject,initiator_role,outcome,COALESCE(payload,'{}')
 ||CASE WHEN org_subject IS NOT NULL AND user_subject IS NOT NULL THEN jsonb_build_object('subjectUserId',user_subject) ELSE '{}' END,
 correlation,created_at
 FROM import_audit_history WHERE reason IS NULL;

DECLARE import_audit_report CURSOR FOR WITH
 email AS (SELECT count(*) n,COALESCE(jsonb_object_agg(id,failure_reason ORDER BY id) FILTER(WHERE failure_reason IS NOT NULL),'{}') failures FROM import_audits),
 history AS (SELECT count(*) n,count(*) FILTER(WHERE reason IS NULL) written,count(*) FILTER(WHERE reason IS NOT NULL) skipped,
  COALESCE(jsonb_agg(id ORDER BY id) FILTER(WHERE reason IS NOT NULL),'[]') skipped_ids FROM import_audit_history),
 refused AS (SELECT reason,count(*) n,jsonb_agg(id ORDER BY id) ids FROM import_audit_history WHERE reason IS NOT NULL GROUP BY reason)
 SELECT jsonb_build_object('audit_entry',jsonb_build_object('Read',email.n+history.n,'Written',email.n+history.written,
  'Skipped',history.skipped,'SkippedIDs',history.skipped_ids,'FailureReasons',email.failures))
 ||COALESCE((SELECT jsonb_object_agg('audit/source_outcome/'||source_outcome,jsonb_build_object('Read',n,'Written',n,'AlteredIDs',ids))
  FROM (SELECT source_outcome,count(*) n,jsonb_agg(id ORDER BY id) ids FROM import_audits GROUP BY source_outcome) o),'{}')
 ||COALESCE((SELECT jsonb_object_agg('audit/source_category/'||kind,jsonb_build_object('Skipped',n,'SkippedIDs',ids))
  FROM (SELECT CASE WHEN category='platform_operations' THEN category ELSE 'other' END kind,count(*) n,
   jsonb_agg(id ORDER BY id) ids FROM import_audit_history WHERE reason IS NOT NULL GROUP BY 1) c),'{}')
 ||COALESCE((SELECT jsonb_object_agg('audit/category/'||category,jsonb_build_object('Read',n,'Written',written,'Skipped',skipped,'SkippedIDs',ids))
  FROM (SELECT category,count(*) n,count(*) FILTER(WHERE reason IS NULL) written,count(*) FILTER(WHERE reason IS NOT NULL) skipped,
   COALESCE(jsonb_agg(id ORDER BY id) FILTER(WHERE reason IS NOT NULL),'[]') ids FROM import_audit_history GROUP BY category) c),'{}')
 ||COALESCE((SELECT jsonb_object_agg('audit/refused/'||reason,jsonb_build_object('Skipped',n,'SkippedIDs',ids)) FROM refused),'{}')
 FROM email,history;
