-- name: UnfinishedEmailChange :one
SELECT requested.id FROM audit_entry requested
WHERE requested.category='email_change' AND requested.action='email_change'
 AND requested.outcome='requested' AND requested.subject_id=sqlc.arg(subject)::uuid
 AND NOT EXISTS (SELECT 1 FROM audit_entry terminal
  WHERE terminal.category=requested.category AND terminal.action=requested.action
   AND terminal.correlation_id=requested.id AND terminal.outcome IN ('completed','failed'))
ORDER BY requested.created_at DESC,requested.id DESC LIMIT 1;
