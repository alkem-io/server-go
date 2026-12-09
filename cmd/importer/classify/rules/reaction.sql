-- rule: reaction-callout-missing
-- class: orphaned
-- why: closure only: a reaction targets one entity by the FK-less polymorphic entityID, and ReactionType has the one value POST = a callout, whose delete flow removes its reactions in the same transaction; a reaction whose callout is not admitted has no target. createdBy (FK to user) is attribution
-- cite: S:domain/collaboration/reaction/reaction.entity.ts:7-22; S:common/enums/reaction.type.ts:14; S:domain/collaboration/callout/callout.service.ts:904-917
SELECT r.id FROM reaction r
WHERE NOT EXISTS (SELECT 1 FROM admitted.callout c WHERE c.id = r."entityID")
