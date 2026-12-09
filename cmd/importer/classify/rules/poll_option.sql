-- rule: poll-option-poll-missing
-- class: orphaned
-- why: closure only: an option belongs to one poll (ManyToOne Poll, nullable false, ON DELETE CASCADE; the table's only FK); one whose poll is not admitted has no parent
-- cite: S:domain/collaboration/poll-option/poll.option.entity.ts:18-24
SELECT o.id FROM poll_option o
WHERE NOT EXISTS (SELECT 1 FROM admitted.poll p WHERE p.id = o."pollId")
