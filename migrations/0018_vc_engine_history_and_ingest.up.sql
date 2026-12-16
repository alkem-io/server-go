-- Declare what Core sends each engine: every routed engine receives the prior turns of the conversation with
-- a question, and Libra Flow is admitted for knowledge refresh. The assistant engine has no knowledge refresh.
UPDATE public.ai_engine SET capabilities = capabilities || '{"history": true}'::jsonb
WHERE name = 'openai-assistant';
UPDATE public.ai_engine SET capabilities = capabilities || '{"ingest": true, "history": true}'::jsonb
WHERE name = 'libra-flow';
