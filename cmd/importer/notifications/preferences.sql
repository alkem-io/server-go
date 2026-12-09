-- Exact editable-purpose correspondence, without sound.
-- One notification_preference row per user and purpose, only where the legacy
-- choice differs from the purpose defaults; a channel the purpose does not declare has no choice and is stored off.
WITH correspondence(purpose,leaf) AS (VALUES
 ('organization_message','organization.adminMessageReceived'),
 ('organization_mention','organization.adminMentioned'),
 ('organization_invited_to_space','organization.adminSpaceCommunityInvitation'),
 ('organization_admin_associate_invitation_response','organization.adminAssociateInvitationResponse'),
 ('organization_associate_application','organization.adminAssociateApplicationReceived'),
 ('organization_admin_associate_joined','organization.adminAssociateJoined'),
 ('forum_discussion','platform.forumDiscussionCreated'),
 ('platform_forum_discussion_comment','platform.forumDiscussionComment'),
 ('platform_admin_user_profile_created','platform.admin.userProfileCreated'),
 ('platform_admin_user_profile_removed','platform.admin.userProfileRemoved'),
 ('platform_admin_space_created','platform.admin.spaceCreated'),
 ('platform_admin_user_global_role_changed','platform.admin.userGlobalRoleChanged'),
 ('platform_admin_user_email_changed','platform.admin.userEmailChanged'),
 ('membership_requested','space.admin.communityApplicationReceived'),
 ('organization_message_sender','space.admin.communityApplicationReceived'),
 ('member_joined','space.admin.communityNewMember'),
 ('space_admin_community_invitation_response','space.admin.communityInvitationResponse'),
 ('space_admin_collaboration_callout_contribution_created','space.admin.collaborationCalloutContributionCreated'),
 ('space_admin_user_email_changed','space.admin.userEmailChanged'),
 ('space_admin_collaboration_callout_form_response_received','space.admin.collaborationCalloutFormResponseReceived'),
 ('space_communication_updates','space.communicationUpdates'),
 ('response_received','space.collaborationCalloutContributionCreated'),
 ('space_collaboration_callout_post_contribution_comment','space.collaborationCalloutPostContributionComment'),
 ('space_collaboration_callout_comment','space.collaborationCalloutComment'),
 ('post_published','space.collaborationCalloutPublished'),
 ('space_community_calendar_events','space.communityCalendarEvents'),
 ('space_collaboration_poll_vote_cast_on_own_poll','space.collaborationPollVoteCastOnOwnPoll'),
 ('space_collaboration_poll_vote_cast_on_poll_i_voted_on','space.collaborationPollVoteCastOnPollIVotedOn'),
 ('space_collaboration_poll_modified_on_poll_i_voted_on','space.collaborationPollModifiedOnPollIVotedOn'),
 ('space_collaboration_poll_vote_affected_by_option_change','space.collaborationPollVoteAffectedByOptionChange'),
 ('space_collaboration_callout_reaction','space.collaborationCalloutReaction'),
 ('mention','user.mentioned'),
 ('comment_reply','user.commentReply'),
 ('message_received','user.messageReceived'),
 ('user_conversation_message_direct','user.conversationMessageDirect'),
 ('user_conversation_message_group','user.conversationMessageGroup'),
 ('invitation_received','user.membership.spaceCommunityInvitationReceived'),
 ('user_membership_space_community_joined','user.membership.spaceCommunityJoined'),
 ('user_membership_organization_associate_invitation_received','user.membership.organizationAssociateInvitationReceived'),
 ('user_membership_organization_associate_application_decided','user.membership.organizationAssociateApplicationDecided'),
 ('vc_invited','virtualContributor.adminSpaceCommunityInvitation')), choices AS (
 SELECT u."ID" user_id,p.id purpose_id,c.channel,COALESCE((p.options->'defaults'->>c.channel)::boolean,false) default_value,
 CASE WHEN p.options->'channels' ? c.channel
 THEN COALESCE(((u."Notification" #> string_to_array(m.leaf,'.'))->>c.legacy)::boolean,(p.options->'defaults'->>c.channel)::boolean)
 ELSE false END chosen
 FROM import_users u CROSS JOIN correspondence m
 JOIN attribute_type p ON p.namespace='core' AND p.kind='notification' AND p.name=m.purpose
 CROSS JOIN (VALUES('inapp','inApp'),('email','email'),('push','push')) c(channel,legacy))
INSERT INTO notification_preference(user_id,purpose_id,in_app,email,push)
SELECT user_id,purpose_id,bool_or(chosen) FILTER(WHERE channel='inapp'),bool_or(chosen) FILTER(WHERE channel='email'),
 bool_or(chosen) FILTER(WHERE channel='push') FROM choices GROUP BY user_id,purpose_id HAVING bool_or(chosen<>default_value);
