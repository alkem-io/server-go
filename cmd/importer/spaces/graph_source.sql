WITH source_spaces AS (
 SELECT 'space' source_table,s.id,s."rowId" row_id,s."parentSpaceId" parent_id,s.level,s."accountId" account_id,
        a."createdDate" created_at,a."updatedDate" updated_at,a."nameID" handle,
        s.settings,s.visibility,s."sortOrder" sort_order,s.pinned,s."storageAggregatorId" storage_id,
        s."aboutId" about_id,s."collaborationId" collaboration_id,a."profileId" actor_profile_id,
        (to_jsonb(s)->>'promote')::boolean promote,NULL::uuid template_id
 FROM admitted.space s LEFT JOIN admitted.actor a ON a.id=s.id
 WHERE NOT $1::boolean
 UNION ALL
 SELECT 'template_content_space',s.id,s."rowId",s."parentSpaceId",s.level,NULL,
        s."createdDate",s."updatedDate",t."nameID",s.settings,NULL,0,false,NULL,s."aboutId",s."collaborationId",NULL,NULL,t.id
 FROM admitted.template_content_space s LEFT JOIN admitted.template t ON t."contentSpaceId"=s.id
 WHERE $1::boolean
), first_sidebars AS (
 SELECT DISTINCT ON (st."innovationFlowId") st."innovationFlowId" flow_id,st.settings->'sidebar' sidebar
 FROM admitted.innovation_flow_state st ORDER BY st."innovationFlowId",st."sortOrder",st.id
), projected AS (
 SELECT s.source_table,s.id,s.row_id,s.parent_id,s.account_id,s.created_at,s.updated_at,
        CASE WHEN s.source_table='template_content_space' AND p."displayName" ~ '[^[:space:]]' THEN btrim(p."displayName") ELSE s.handle END handle,
        s.sort_order,s.pinned,p.id profile_id,s.promote,s.template_id,
        ap.id IS NOT NULL AND p."displayName" IS DISTINCT FROM ap."displayName" title_changed,
        jsonb_build_object(
          'parent_rights_policy',CASE s.settings#>>'{privacy,mode}'
            WHEN 'public' THEN 'inherit' WHEN 'private' THEN 'closed' WHEN 'registered' THEN 'registered' END,
          'membership_policy',s.settings#>>'{membership,policy}',
          'allow_subspaces',s.settings#>'{collaboration,allowMembersToCreateSubspaces}',
          'allow_callouts',s.settings#>'{collaboration,allowMembersToCreateCallouts}',
          'inherit_membership',s.settings#>'{collaboration,inheritMembershipRights}',
          'allow_platform_support_as_admin',s.settings#>'{privacy,allowPlatformSupportAsAdmin}',
          'subspace_invites',s.settings#>'{membership,allowSubspaceAdminsToInviteMembers}',
          'allow_guests',s.settings#>'{collaboration,allowGuestContributions}','promote',s.promote)
        || CASE WHEN s.source_table='space' AND s.parent_id IS NULL THEN jsonb_build_object('visibility',s.visibility) ELSE '{}' END facts,
        jsonb_strip_nulls(jsonb_build_object(
          'events_from_subspaces',s.settings#>'{collaboration,allowEventsFromSubspaces}',
          'permissions',CASE WHEN s.settings#>'{collaboration,allowMembersToVideoCall}' IS NOT NULL THEN
            jsonb_build_object('members_video_call',s.settings#>'{collaboration,allowMembersToVideoCall}') END,
          'user_information_visibility',CASE s.settings#>>'{privacy,userInformationVisibility}'
           WHEN 'members-only' THEN 'members' WHEN 'follow-space-visibility' THEN 'space' END,
          'sort_mode',s.settings->'sortMode','video_call_room_id',s.storage_id,
          'subspace_sidebar',sidebar.sidebar)) settings,
        s.settings#>'{membership,trustedOrganizations}' trusted_orgs,
        b."allowedMimeTypes" source_mime,b."maxFileSize" source_max_file_size
 FROM source_spaces s LEFT JOIN admitted.space_about a ON a.id=s.about_id
 LEFT JOIN admitted.profile p ON p.id=a."profileId"
 LEFT JOIN admitted.profile ap ON ap.id=s.actor_profile_id
 LEFT JOIN admitted.collaboration c ON c.id=s.collaboration_id
 LEFT JOIN first_sidebars sidebar ON sidebar.flow_id=c."innovationFlowId"
  AND (s.parent_id IS NOT NULL OR (s.source_table='template_content_space' AND s.level IN (1,2)))
 LEFT JOIN admitted.storage_aggregator ag ON ag.id=s.storage_id
 LEFT JOIN admitted.storage_bucket b ON b.id=coalesce(ag."directStorageId",p."storageBucketId")
)
SELECT coalesce(jsonb_agg(to_jsonb(projected) ORDER BY created_at,row_id,id),'[]') FROM projected
