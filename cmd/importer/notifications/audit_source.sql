WITH history AS MATERIALIZED (
 SELECT id,"createdDate" created_at,"initiatorUserId" initiator,"subjectUserId" subject,
 "initiatorRole"::text initiator_role,outcome::text source_outcome,"failureReason" failure_reason,"correlationId" source_correlation,
 (NULLIF(details,'null'::jsonb)-'oldEmail'-'newEmail')||CASE WHEN details?'oldEmail' THEN jsonb_build_object('old_email',details->'oldEmail') ELSE '{}' END
 ||CASE WHEN details?'newEmail' THEN jsonb_build_object('new_email',details->'newEmail') ELSE '{}' END payload
 FROM admitted.platform_audit_entry WHERE category::text='email_change'
), lowered AS (
 SELECT h.*,CASE source_outcome WHEN 'commit_started' THEN 'requested' WHEN 'committed' THEN 'completed'
 WHEN 'rejected_validation' THEN 'failed' WHEN 'rejected_conflict' THEN 'failed' END outcome,
 CASE source_outcome WHEN 'commit_started' THEN h.id WHEN 'committed' THEN p.id ELSE source_correlation END correlation,
 CASE WHEN h.payload IS NULL THEN 'source_details_absent'
  WHEN h.source_outcome='committed' AND p.partners=1 AND p.subject IS NOT DISTINCT FROM h.subject
   AND p.details_absent THEN 'source_request_details_absent' END refusal,
 p.partners,p.subject partner_subject,NOT EXISTS(SELECT FROM public.actor a WHERE a.id=h.initiator) initiator_absent,
 NOT EXISTS(SELECT FROM public.actor a WHERE a.id=h.subject) subject_absent
 FROM history h CROSS JOIN LATERAL (
 SELECT count(*) partners,(array_agg(r.id))[1] id,(array_agg(r.subject))[1] subject,
  bool_or(r.payload IS NULL) details_absent FROM history r
 WHERE r.source_outcome='commit_started' AND r.source_correlation=h.source_correlation) p
), history_other AS (
 SELECT a.id,a.category::text,a."createdDate" created_at,a."initiatorUserId" initiator,
 a."subjectUserId" user_subject,a."subjectOrganizationId" org_subject,a."initiatorRole"::text initiator_role,
 a.outcome::text,a."correlationId" correlation,a.details payload,
 NOT EXISTS(SELECT FROM public.actor actor WHERE actor.id=a."initiatorUserId") initiator_absent,
 NOT EXISTS(SELECT FROM public.actor actor WHERE actor.id=a."subjectUserId") user_subject_absent
 FROM admitted.platform_audit_entry a WHERE a.category::text<>'email_change'
)
SELECT jsonb_build_object('audit',COALESCE((SELECT jsonb_agg(to_jsonb(a) ORDER BY id) FROM lowered a),'[]'),
 'history',COALESCE((SELECT jsonb_agg(to_jsonb(a) ORDER BY id) FROM history_other a),'[]'));
