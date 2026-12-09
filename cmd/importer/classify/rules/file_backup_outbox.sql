-- rule: file-backup-outbox-file-gone
-- class: orphaned
-- why: an outbox row is the file-service's replication intent for one file row ("fileId", no FK); one whose file is not an admitted file has nothing to replicate
-- cite: none recorded
SELECT o.id FROM file_backup_outbox o
WHERE NOT EXISTS (SELECT 1 FROM admitted.file f WHERE f.id = o."fileId")
