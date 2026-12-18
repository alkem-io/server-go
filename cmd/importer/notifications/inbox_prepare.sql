CREATE TEMP TABLE import_inbox ON COMMIT DROP AS
 WITH correspondence(events,purpose) AS (VALUES
 ('ORGANIZATION_ADMIN_MESSAGE','organization_message'),
 ('ORGANIZATION_ADMIN_MENTIONED','organization_mention'),
 ('ORGANIZATION_ADMIN_SPACE_COMMUNITY_INVITATION,ORGANIZATION_ADMIN_SPACE_COMMUNITY_JOINED','organization_invited_to_space'),
 ('ORGANIZATION_ADMIN_ASSOCIATE_INVITATION_ACCEPTED,ORGANIZATION_ADMIN_ASSOCIATE_INVITATION_DECLINED','organization_admin_associate_invitation_response'),
 ('ORGANIZATION_ADMIN_ASSOCIATE_APPLICATION','organization_associate_application'),
 ('ORGANIZATION_ADMIN_ASSOCIATE_JOINED','organization_admin_associate_joined'),
 ('PLATFORM_FORUM_DISCUSSION_CREATED','forum_discussion'),
 ('PLATFORM_FORUM_DISCUSSION_COMMENT','platform_forum_discussion_comment'),
 ('PLATFORM_ADMIN_USER_PROFILE_CREATED','platform_admin_user_profile_created'),
 ('PLATFORM_ADMIN_USER_PROFILE_REMOVED','platform_admin_user_profile_removed'),
 ('PLATFORM_ADMIN_SPACE_CREATED','platform_admin_space_created'),
 ('PLATFORM_ADMIN_GLOBAL_ROLE_CHANGED','platform_admin_user_global_role_changed'),
 ('USER_EMAIL_CHANGE_GLOBAL_ADMIN_NOTIFICATION','platform_admin_user_email_changed'),
 ('SPACE_ADMIN_COMMUNITY_APPLICATION','membership_requested'),
 ('ORGANIZATION_MESSAGE_SENDER','organization_message_sender'),
 ('SPACE_ADMIN_COMMUNITY_NEW_MEMBER','member_joined'),
 ('SPACE_ADMIN_ORGANIZATION_COMMUNITY_INVITATION_ACCEPTED,SPACE_ADMIN_ORGANIZATION_COMMUNITY_INVITATION_DECLINED,SPACE_ADMIN_USER_COMMUNITY_INVITATION_ACCEPTED,SPACE_ADMIN_USER_COMMUNITY_INVITATION_DECLINED,SPACE_ADMIN_VIRTUAL_COMMUNITY_INVITATION_DECLINED','space_admin_community_invitation_response'),
 ('SPACE_ADMIN_COLLABORATION_CALLOUT_CONTRIBUTION','space_admin_collaboration_callout_contribution_created'),
 ('USER_EMAIL_CHANGE_SPACE_ADMIN_NOTIFICATION','space_admin_user_email_changed'),
 ('SPACE_ADMIN_COLLABORATION_CALLOUT_FORM_RESPONSE','space_admin_collaboration_callout_form_response_received'),
 ('SPACE_COMMUNICATION_UPDATE','space_communication_updates'),
 ('SPACE_COLLABORATION_CALLOUT_CONTRIBUTION','response_received'),
 ('SPACE_COLLABORATION_CALLOUT_POST_CONTRIBUTION_COMMENT','space_collaboration_callout_post_contribution_comment'),
 ('SPACE_COLLABORATION_CALLOUT_COMMENT','space_collaboration_callout_comment'),
 ('SPACE_COLLABORATION_CALLOUT_PUBLISHED','post_published'),
 ('SPACE_COMMUNITY_CALENDAR_EVENT_COMMENT,SPACE_COMMUNITY_CALENDAR_EVENT_CREATED','space_community_calendar_events'),
 ('SPACE_COLLABORATION_POLL_VOTE_CAST_ON_OWN_POLL','space_collaboration_poll_vote_cast_on_own_poll'),
 ('SPACE_COLLABORATION_POLL_VOTE_CAST_ON_POLL_I_VOTED_ON','space_collaboration_poll_vote_cast_on_poll_i_voted_on'),
 ('SPACE_COLLABORATION_POLL_MODIFIED_ON_POLL_I_VOTED_ON','space_collaboration_poll_modified_on_poll_i_voted_on'),
 ('SPACE_COLLABORATION_POLL_VOTE_AFFECTED_BY_OPTION_CHANGE','space_collaboration_poll_vote_affected_by_option_change'),
 ('SPACE_COLLABORATION_CALLOUT_REACTION','space_collaboration_callout_reaction'),
 ('USER_MENTIONED','mention'),
 ('USER_COMMENT_REPLY','comment_reply'),
 ('USER_MESSAGE','message_received'),
 ('USER_CONVERSATION_MESSAGE_DIRECT','user_conversation_message_direct'),
 ('USER_CONVERSATION_MESSAGE_GROUP','user_conversation_message_group'),
 ('USER_SPACE_COMMUNITY_INVITATION','invitation_received'),
 ('USER_SPACE_COMMUNITY_APPLICATION_DECLINED,USER_SPACE_COMMUNITY_JOINED','user_membership_space_community_joined'),
 ('USER_ORGANIZATION_ASSOCIATE_INVITATION','user_membership_organization_associate_invitation_received'),
 ('USER_ORGANIZATION_ASSOCIATE_APPLICATION_APPROVED,USER_ORGANIZATION_ASSOCIATE_APPLICATION_DECLINED','user_membership_organization_associate_application_decided'),
 ('VIRTUAL_ADMIN_SPACE_COMMUNITY_INVITATION','vc_invited'))
 SELECT n.*,p.name purpose,p.id type_id,
  CASE WHEN n.type='USER_ORGANIZATION_ASSOCIATE_APPLICATION_APPROVED' THEN 'accepted'
   WHEN c.purpose IN ('organization_admin_associate_invitation_response','space_admin_community_invitation_response',
                      'user_membership_organization_associate_application_decided')
    OR n.type='USER_SPACE_COMMUNITY_APPLICATION_DECLINED' THEN lower(right(n.type,8)) END outcome,
  CASE WHEN n.type='SPACE_LEAD_COMMUNICATION_MESSAGE' THEN 'space_lead_message_dropped'
   WHEN p.id IS NULL THEN 'unmapped_purpose'
   WHEN n.state NOT IN ('unread','read','archived') THEN 'unknown_state'
   WHEN u.id IS NULL THEN 'unmapped_recipient' END refusal
 FROM jsonb_to_recordset($1::jsonb) n(id uuid,type text,state text,created_at timestamptz,recipient uuid,message_event text,refs jsonb)
 LEFT JOIN correspondence c ON n.type=ANY(string_to_array(c.events,','))
 LEFT JOIN attribute_type p ON p.kind='notification' AND p.namespace='core' AND p.name=c.purpose
 LEFT JOIN "user" u ON u.id=n.recipient;

CREATE TEMP TABLE import_missing_users ON COMMIT DROP AS
 SELECT DISTINCT r.id,'legacy inbox actor absent'::text reason
 FROM import_inbox n CROSS JOIN LATERAL jsonb_to_recordset(n.refs) r(id uuid,absent boolean)
 WHERE n.refusal IS NULL AND r.absent;
