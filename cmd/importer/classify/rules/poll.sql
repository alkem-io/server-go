-- rule: poll-framing-missing
-- class: orphaned
-- why: closure only: a poll exists as the one-to-one poll of a callout framing (callout_framing.pollId, OneToOne JoinColumn on CalloutFraming); the restore's 3 FKs into poll = this owner column + poll_option.pollId, poll_vote.pollId (its children); a poll held by no admitted framing has no owner
-- cite: S:domain/collaboration/callout-framing/callout.framing.entity.ts:78-89; S:domain/collaboration/poll/poll.entity.ts:46-47
SELECT p.id FROM poll p
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout_framing f WHERE f."pollId" = p.id)
