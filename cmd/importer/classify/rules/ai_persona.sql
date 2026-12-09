-- rule: ai-persona-refused-virtual-contributors
-- class: orphaned
-- why: standalone personas remain AI-server children; a persona referenced exclusively by refused VCs is skipped with them
-- cite: none recorded
SELECT p.id FROM public.ai_persona p
WHERE NOT EXISTS (SELECT 1 FROM admitted.virtual_contributor v WHERE v."aiPersonaID" = p.id)
  AND EXISTS (SELECT 1 FROM public.virtual_contributor v WHERE v."aiPersonaID" = p.id)
