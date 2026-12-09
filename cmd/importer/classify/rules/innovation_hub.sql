-- rule: innovation-hub-no-account
-- class: orphaned
-- why: closure only: a hub is hosted by one account (ManyToOne Account; created only by createInnovationHubOnAccount, and account deletion deletes its hubs); a hub whose account is NULL or not admitted is a dependent of a skipped host. FKs: accountId (the host), profileId and authorizationId (its own one-to-one children); none into innovation_hub
-- cite: S:domain/innovation-hub/innovation.hub.entity.ts:12-20; S:domain/space/account/account.service.ts:326-327; S:domain/space/account/account.service.ts:496-498
SELECT h.id FROM innovation_hub h
WHERE NOT EXISTS (SELECT 1 FROM admitted.account a WHERE a.id = h."accountId")
