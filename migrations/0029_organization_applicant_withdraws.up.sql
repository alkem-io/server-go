-- An organization's applicant withdraws, and otherwise answers, their own application as a Space's applicant does
-- (application.service.authorization.ts:43-60, #198): the Space rows ask a Space root, which an organization request lacks.
INSERT INTO public.grant_rule (id,target_type,target_kind,target_id,criterion,privilege,cascade,condition) VALUES
 (412,'membership_request','membership_application',DEFAULT,34,'UPDATE','true',1),
 (413,'membership_request','membership_application',DEFAULT,34,'DELETE','true',1);
