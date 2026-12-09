, contributors AS (
 SELECT v.id,v."accountId" parent_id,a."profileId" profile_id,a."nameID" handle,
        a."createdDate" created_at,a."updatedDate" updated_at,
        v."aiPersonaID" persona_id,v."knowledgeBaseId" kb_id,v."bodyOfKnowledgeType" knowledge_type,
        v."bodyOfKnowledgeID" knowledge_id,v."bodyOfKnowledgeDescription" knowledge_description,
        v."listedInStore" listed,v."searchVisibility" visibility,
        (to_jsonb(v)->>'promote')::boolean promote,
        v."dataAccessMode" data_access_mode,string_to_array(v."interactionModes",',') interaction_modes,
        v."platformSettings"->'promptGraphEditingEnabled' prompt_graph_editing_enabled,
        v.settings#>'{privacy,knowledgeBaseContentVisible}' contents_visible
 FROM admitted.virtual_contributor v LEFT JOIN admitted.actor a ON a.id=v.id
), knowledge_bases AS (
 SELECT id,"profileId" profile_id,"createdDate" created_at,"updatedDate" updated_at FROM admitted.knowledge_base
), assistants AS (
 SELECT v.id,v."createdDate" AT TIME ZONE 'UTC' created_at,v."updatedDate" AT TIME ZONE 'UTC' updated_at,
        a."profileId" profile_id,a."nameID" handle,v."capabilityGrant" capabilities
 FROM admitted.virtual_assistant v LEFT JOIN admitted.actor a ON a.id=v.id
), servers AS (
 SELECT id,"createdDate" created_at,"updatedDate" updated_at FROM admitted.ai_server
)
SELECT jsonb_build_object(
 'contributors',(SELECT coalesce(jsonb_agg(to_jsonb(contributors) ORDER BY id),'[]') FROM contributors),
 'knowledge_bases',(SELECT coalesce(jsonb_agg(to_jsonb(knowledge_bases) ORDER BY id),'[]') FROM knowledge_bases),
 'personas',(SELECT coalesce(jsonb_agg(to_jsonb(personas) ORDER BY id),'[]') FROM personas),
 'assistants',(SELECT coalesce(jsonb_agg(to_jsonb(assistants) ORDER BY id),'[]') FROM assistants),
 'servers',(SELECT coalesce(jsonb_agg(to_jsonb(servers) ORDER BY id),'[]') FROM servers))
