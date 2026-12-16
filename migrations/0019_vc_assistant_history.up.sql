-- Declare what Core sends the assistant engine: like every routed engine it receives the earlier turns of the
-- conversation with a question. It has no knowledge refresh.
UPDATE public.ai_engine SET capabilities = capabilities || '{"history": true}'::jsonb
WHERE name = 'openai-assistant';
