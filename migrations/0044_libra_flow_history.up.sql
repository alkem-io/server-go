-- libra-flow reads the conversation history, as legacy's history-enabled engines did (ai.server.service.ts:188-202):
-- its declared capabilities.history matches expert, generic and guidance (S24-VC-ENGINE-HISTORY).
UPDATE public.ai_engine SET capabilities=jsonb_set(capabilities,'{history}','true') WHERE name='libra-flow';
