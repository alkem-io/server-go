WITH personas AS (
 SELECT id,"aiServerId" server_id,"createdDate" created_at,"updatedDate" updated_at,
        CASE engine WHEN 'generic-openai' THEN 'generic' ELSE engine END engine,
        CASE WHEN pg_input_is_valid(prompt,'jsonb') THEN prompt::jsonb END prompts,"promptGraph" prompt_graph,
        "bodyOfKnowledgeLastUpdated" AT TIME ZONE 'UTC' ingested_at,
        CASE WHEN pg_input_is_valid("externalConfig",'jsonb') THEN "externalConfig"::jsonb END external,
        CASE WHEN NOT pg_input_is_valid(prompt,'jsonb') THEN 'invalid_persona_prompt'
             WHEN nullif("externalConfig",'') IS NOT NULL AND NOT pg_input_is_valid("externalConfig",'jsonb')
              THEN 'invalid_persona_external_config' END refusal
 FROM admitted.ai_persona
)
