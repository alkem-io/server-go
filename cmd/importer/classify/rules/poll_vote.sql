-- rule: poll-vote-poll-missing
-- class: orphaned
-- why: closure only: a vote belongs to one poll (ManyToOne Poll, nullable false, ON DELETE CASCADE); one whose poll is not admitted has no parent. createdBy (FK to user, CASCADE) is the voter's attribution, not the owner
-- cite: S:domain/collaboration/poll-vote/poll.vote.entity.ts:11-36
SELECT v.id FROM poll_vote v
WHERE NOT EXISTS (SELECT 1 FROM admitted.poll p WHERE p.id = v."pollId")
