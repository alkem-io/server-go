-- rule: innovation-pack-no-account
-- class: orphaned
-- why: closure only (D1 counts 0 orphaned): a pack is hosted by one account (ManyToOne account, ON DELETE CASCADE); a pack whose account is not admitted is a dependent of a skipped host
-- cite: S:library/innovation-pack/innovation.pack.entity.ts:25-34
SELECT p.id FROM innovation_pack p
WHERE NOT EXISTS (SELECT 1 FROM admitted.account a WHERE a.id = p."accountId")

-- rule: innovation-pack-duplicate-nameid
-- class: bug-heritage
-- why: legacy reserves pack nameIDs globally (NamingService reservation list over all packs), so of each group of admitted packs sharing a nameID it admits the earliest by (createdDate, id) and refuses the later ones
-- cite: S:services/infrastructure/naming/naming.service.ts:115-121
SELECT p.id FROM admitted.innovation_pack p
WHERE EXISTS (
  SELECT 1 FROM admitted.innovation_pack q
  WHERE q."nameID" = p."nameID" AND (q."createdDate", q.id) < (p."createdDate", p.id))
