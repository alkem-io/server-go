-- The engines declare the conversation history they read (S24-VC-ENGINE-HISTORY). history: legacy's history-enabled
-- engines, expert, generic, guidance and libra-flow (ai.server.service.ts:188-202). entity_contents: the commented
-- post's description leads the history, for expert and libra-flow (ai.server.service.ts:212-216).
UPDATE public.ai_engine SET capabilities=capabilities||'{"history": true, "entity_contents": true}'::jsonb WHERE name='libra-flow';
UPDATE public.ai_engine SET capabilities=capabilities||'{"entity_contents": true}'::jsonb WHERE name='expert';
